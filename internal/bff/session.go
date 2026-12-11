package bff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/valkey-io/valkey-go"
	"golang.org/x/oauth2"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
)

const (
	CookieName   = "ap_session"
	loginTTL     = 10 * time.Minute
	refreshAhead = 60 * time.Second
)

// Session is the server-side login state; the browser only holds its id.
// Stored in Valkey under sess:<sha256(id)> as an AES-GCM blob (crypto.go), so
// neither the cookie value nor the tokens are readable from a Valkey dump.
type Session struct {
	ID           string    `json:"id"`
	Sub          string    `json:"sub"`
	Provider     string    `json:"provider"`
	Username     string    `json:"username"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	IDToken      string    `json:"id_token,omitempty"`
	Expiry       time.Time `json:"expiry"`
	// PlatformToken says which token downstream services verify: "access"
	// (JWT access tokens, e.g. Keycloak/Entra) or "id" (opaque access tokens, e.g. Google).
	PlatformToken string    `json:"platform_token"`
	CreatedAt     time.Time `json:"created_at"`
	LastSeen      time.Time `json:"last_seen"` // idle timeout (IdleTTL); refreshed at most once a minute
}

func (s *Session) Token() string {
	if s.PlatformToken == "id" {
		return s.IDToken
	}
	return s.AccessToken
}

type Store struct {
	V      valkey.Client
	TTL    time.Duration // absolute session lifetime
	Sealer *Sealer       // required: session blobs are never stored in clear
}

var errNoSession = errors.New("no session")

func (st *Store) Save(ctx context.Context, s *Session) error {
	b, _ := json.Marshal(s)
	ttl := time.Until(s.CreatedAt.Add(st.TTL))
	if ttl <= 0 {
		return errNoSession
	}
	blob, err := st.Sealer.Seal(b, s.ID)
	if err != nil {
		return err
	}
	return st.V.Do(ctx, st.V.B().Set().Key(sessKey(s.ID)).Value(blob).Ex(ttl).Build()).Error()
}

func (st *Store) Get(ctx context.Context, id string) (*Session, error) {
	raw, err := st.V.Do(ctx, st.V.B().Get().Key(sessKey(id)).Build()).ToString()
	if err != nil {
		if valkey.IsValkeyNil(err) {
			return nil, errNoSession
		}
		return nil, err
	}
	b, err := st.Sealer.Open(raw, id)
	if err != nil {
		return nil, err // wrong/rotated-out key or tampered blob → treated as no session by callers
	}
	var s Session
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func (st *Store) Delete(ctx context.Context, id string) error {
	return st.V.Do(ctx, st.V.B().Del().Key(sessKey(id)).Build()).Error()
}

func (st *Store) putLogin(ctx context.Context, state string, v loginState) error {
	b, _ := json.Marshal(v)
	return st.V.Do(ctx, st.V.B().Set().Key("login:"+state).Value(string(b)).Ex(loginTTL).Build()).Error()
}

func (st *Store) takeLogin(ctx context.Context, state string) (loginState, error) {
	raw, err := st.V.Do(ctx, st.V.B().Getdel().Key("login:"+state).Build()).ToString()
	var v loginState
	if err != nil {
		return v, err
	}
	err = json.Unmarshal([]byte(raw), &v)
	return v, err
}

type loginState struct {
	Verifier string `json:"verifier"`
	Next     string `json:"next"`
}

// OIDC runs Authorization Code + PKCE for one login provider.
type OIDC struct {
	APIKeys    *APIKeys      // optional: Bearer ak_… → minted JWT (apikey.go)
	IdleTTL    time.Duration // 0 = only the absolute Store.TTL applies
	EndSession string        // OIDC end_session_endpoint; empty when the provider has none
	Name       string
	OAuth      oauth2.Config
	Verifier   auth.TokenVerifier
	Store      *Store
	DB         *pgxpool.Pool // audit login events (bff_svc)
	Audit      audit.Logger
	Secure     bool // cookie Secure flag (false for http://localhost)
	Public     string
	// AllowedNextOrigins may receive post-login redirects besides relative paths (dev: the Vite origin).
	AllowedNextOrigins []string
	// Options are the sign-in choices our own login screen offers besides the
	// default account form: each ID is an identity-provider alias at the broker
	// (Keycloak), sent as kc_idp_hint so the browser goes straight to that
	// provider. Credentials are still only ever typed at the provider.
	Options []LoginOption
}

// LoginOption is one button on the login screen (LOGIN_OPTIONS).
type LoginOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

func NewOIDC(ctx context.Context, p auth.Provider, clientSecret, publicURL string, v auth.TokenVerifier, st *Store) (*OIDC, error) {
	disc := p.DiscoveryURL
	if disc == "" {
		disc = p.Issuer
	} else if disc != p.Issuer {
		ctx = oidc.InsecureIssuerURLContext(ctx, p.Issuer)
	}
	prov, err := oidc.NewProvider(ctx, disc)
	if err != nil {
		return nil, err
	}
	var extra struct {
		EndSession string `json:"end_session_endpoint"`
	}
	_ = prov.Claims(&extra)
	return &OIDC{
		EndSession: extra.EndSession,
		Name:       p.Name, Verifier: v, Store: st, Public: publicURL,
		OAuth: oauth2.Config{
			ClientID: p.ClientID, ClientSecret: clientSecret, Endpoint: prov.Endpoint(),
			RedirectURL: publicURL + "/auth/callback", Scopes: []string{oidc.ScopeOpenID, "profile", "email"},
		},
	}, nil
}

func (o *OIDC) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/login", o.login)
	mux.HandleFunc("GET /auth/providers", func(w http.ResponseWriter, _ *http.Request) { // public: the login screen is shown before any session exists
		opts := o.Options
		if opts == nil {
			opts = []LoginOption{}
		}
		httpx.WriteJSON(w, 200, map[string]any{"providers": opts})
	})
	mux.HandleFunc("GET /auth/callback", o.callback)
	mux.HandleFunc("POST /auth/logout", o.logout)
}

func (o *OIDC) login(w http.ResponseWriter, r *http.Request) {
	state, verifier := httpx.NewUUID(), oauth2.GenerateVerifier()
	opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier)}
	// only a configured alias is forwarded: the value comes from the browser
	if p := r.URL.Query().Get("provider"); p != "" {
		if !slices.ContainsFunc(o.Options, func(x LoginOption) bool { return x.ID == p }) {
			httpx.WriteProblem(w, r, http.StatusBadRequest, "auth.unknown_provider", "unknown login provider")
			return
		}
		opts = append(opts, oauth2.SetAuthURLParam("kc_idp_hint", p))
	}
	next := o.safeNext(r.URL.Query().Get("next"))
	if err := o.Store.putLogin(r.Context(), state, loginState{Verifier: verifier, Next: next}); err != nil {
		httpx.WriteProblem(w, r, http.StatusServiceUnavailable, "upstream.cache_unavailable", "login temporarily unavailable")
		return
	}
	http.Redirect(w, r, o.OAuth.AuthCodeURL(state, opts...), http.StatusFound)
}

func (o *OIDC) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ls, err := o.Store.takeLogin(r.Context(), q.Get("state"))
	if err != nil || q.Get("code") == "" {
		o.auditLogin(r, "", "login.failure", audit.OutcomeFailed, "auth.invalid_state")
		httpx.WriteProblem(w, r, http.StatusBadRequest, "auth.invalid_state", "login state missing or expired")
		return
	}
	tok, err := o.OAuth.Exchange(r.Context(), q.Get("code"), oauth2.VerifierOption(ls.Verifier))
	if err != nil {
		o.auditLogin(r, "", "login.failure", audit.OutcomeFailed, "auth.invalid_credentials")
		httpx.WriteProblem(w, r, http.StatusUnauthorized, "auth.invalid_credentials", "code exchange failed")
		return
	}
	s := &Session{ID: httpx.NewUUID(), Provider: o.Name, CreatedAt: time.Now(), LastSeen: time.Now()}
	claims, err := o.adopt(r.Context(), s, tok)
	if err != nil {
		o.auditLogin(r, "", "login.failure", audit.OutcomeFailed, auth.CodeTokenInvalid)
		httpx.WriteProblem(w, r, http.StatusUnauthorized, auth.CodeTokenInvalid, "token rejected")
		return
	}
	s.Sub, s.Username = claims.Subject, claims.Username
	if err := o.Store.Save(r.Context(), s); err != nil {
		httpx.WriteProblem(w, r, http.StatusServiceUnavailable, "upstream.cache_unavailable", "session store unavailable")
		return
	}
	http.SetCookie(w, o.cookie(s.ID, int(o.Store.TTL.Seconds())))
	o.auditLogin(r, s.Sub, "login.success", audit.OutcomeSuccess, "")
	http.Redirect(w, r, ls.Next, http.StatusFound)
}

// adopt stores the tokens and decides which one downstream services verify.
func (o *OIDC) adopt(ctx context.Context, s *Session, tok *oauth2.Token) (auth.Claims, error) {
	s.AccessToken, s.Expiry = tok.AccessToken, tok.Expiry
	if tok.RefreshToken != "" {
		s.RefreshToken = tok.RefreshToken
	}
	if id, _ := tok.Extra("id_token").(string); id != "" {
		s.IDToken = id
	}
	if c, err := o.Verifier.Verify(ctx, s.AccessToken); err == nil {
		s.PlatformToken = "access"
		return c, nil
	}
	c, err := o.Verifier.Verify(ctx, s.IDToken) // opaque access token (Google): use the ID token
	if err != nil {
		return auth.Claims{}, err
	}
	s.PlatformToken = "id"
	return c, nil
}

// refresh renews tokens when the platform token is about to expire.
func (o *OIDC) refresh(ctx context.Context, s *Session) error {
	if time.Until(s.Expiry) > refreshAhead || s.RefreshToken == "" {
		return nil
	}
	tok, err := o.OAuth.TokenSource(ctx, &oauth2.Token{RefreshToken: s.RefreshToken, Expiry: time.Now().Add(-time.Minute)}).Token()
	if err != nil {
		return err
	}
	if _, err := o.adopt(ctx, s, tok); err != nil {
		return err
	}
	return o.Store.Save(ctx, s)
}

// logout ends the bff session and hands the browser the provider's
// RP-initiated logout URL, so the IdP's own SSO session ends too; without
// that, the next /auth/login silently signs the same person back in.
func (o *OIDC) logout(w http.ResponseWriter, r *http.Request) {
	next := o.Public + "/"
	if c, err := r.Cookie(CookieName); err == nil {
		if s, err := o.Store.Get(r.Context(), c.Value); err == nil {
			o.auditLogin(r, s.Sub, "logout", audit.OutcomeSuccess, "")
			if o.EndSession != "" && s.IDToken != "" {
				next = o.EndSession + "?" + url.Values{"id_token_hint": {s.IDToken}, "post_logout_redirect_uri": {o.Public + "/"}, "client_id": {o.OAuth.ClientID}}.Encode()
			}
		}
		_ = o.Store.Delete(r.Context(), c.Value)
	}
	http.SetCookie(w, o.cookie("", -1))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"logout_url": next})
}

func (o *OIDC) cookie(v string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: CookieName, Value: v, Path: "/", HttpOnly: true, Secure: o.Secure, SameSite: http.SameSiteLaxMode, MaxAge: maxAge}
}

func (o *OIDC) auditLogin(r *http.Request, sub, action, outcome, reason string) {
	if o.DB == nil {
		return
	}
	actor := "user:" + sub
	if sub == "" {
		actor, sub = "user:unknown", "unknown"
	}
	ac := audit.Context{ActorID: actor, ActorType: audit.ActorUser, Channel: audit.ChannelWeb, RequestID: httpx.RequestIDFrom(r.Context()), UserID: sub, UserAgent: r.UserAgent()}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		ac.ClientIP = host
	}
	err := audit.WithContext(r.Context(), o.DB, ac, func(tx pgx.Tx) error {
		_, err := o.Audit.Log(r.Context(), tx, audit.Event{
			Category: audit.CategoryAuth, Action: action, Outcome: outcome, ReasonCode: reason,
			TenantID: "unknown", AuthMethod: "oidc:" + o.Name,
		})
		return err
	})
	if err != nil {
		// login audit is best-effort for the redirect flow; surfaced in logs, alert on rate (docs/06)
		fmt.Printf(`{"level":"ERROR","msg":"audit login","err":%q}`+"\n", err.Error())
	}
}

// RequireUser accepts either a bearer token (API clients, tests) or the
// session cookie (browser). Either way the request context ends up with the
// verified claims and the raw platform token for downstream calls.
func RequireUser(v auth.TokenVerifier, o *OIDC) func(http.Handler) http.Handler {
	bearer := auth.Require(v)
	return func(next http.Handler) http.Handler {
		withClient := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip, _, _ := net.SplitHostPort(r.RemoteAddr)
			next.ServeHTTP(w, r.WithContext(withClient(r.Context(), ip, r.UserAgent())))
		})
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && o != nil && o.APIKeys != nil && auth.IsAPIKey(raw) {
				claims, tok, err := o.APIKeys.Authenticate(r.Context(), raw, r)
				if err != nil {
					httpx.WriteProblem(w, r, http.StatusUnauthorized, "auth.apikey_rejected", "api key unknown, expired or revoked")
					return
				}
				withClient.ServeHTTP(w, r.WithContext(auth.WithClaims(r.Context(), claims, tok)))
				return
			}
			if r.Header.Get("Authorization") != "" || o == nil {
				bearer(withClient).ServeHTTP(w, r)
				return
			}
			c, err := r.Cookie(CookieName)
			if err != nil {
				httpx.WriteProblem(w, r, http.StatusUnauthorized, auth.CodeUnauthenticated, "login required")
				return
			}
			s, err := o.Store.Get(r.Context(), c.Value)
			if err != nil {
				http.SetCookie(w, o.cookie("", -1))
				httpx.WriteProblem(w, r, http.StatusUnauthorized, "auth.session_expired", "session expired")
				return
			}
			if o.IdleTTL > 0 && !s.LastSeen.IsZero() && time.Since(s.LastSeen) > o.IdleTTL {
				_ = o.Store.Delete(r.Context(), s.ID)
				http.SetCookie(w, o.cookie("", -1))
				httpx.WriteProblem(w, r, http.StatusUnauthorized, "auth.session_idle", "session idle too long, please sign in again")
				return
			}
			if time.Since(s.LastSeen) > time.Minute {
				s.LastSeen = time.Now()
				_ = o.Store.Save(r.Context(), s) // best effort; absolute TTL still bounds the session
			}
			if err := o.refresh(r.Context(), s); err != nil {
				_ = o.Store.Delete(r.Context(), s.ID)
				http.SetCookie(w, o.cookie("", -1))
				httpx.WriteProblem(w, r, http.StatusUnauthorized, "auth.session_expired", "session refresh failed")
				return
			}
			claims, err := v.Verify(r.Context(), s.Token())
			if err != nil {
				httpx.WriteProblem(w, r, http.StatusUnauthorized, auth.CodeTokenInvalid, "session token rejected")
				return
			}
			withClient.ServeHTTP(w, r.WithContext(auth.WithClaims(r.Context(), claims, s.Token())))
		})
	}
}

// safeNext keeps post-login redirects on-site: relative paths, or absolute
// URLs whose origin is explicitly allowed (open-redirect guard).
func (o *OIDC) safeNext(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || raw == "" {
		return "/"
	}
	if u.IsAbs() || u.Host != "" {
		origin := u.Scheme + "://" + u.Host
		for _, a := range o.AllowedNextOrigins {
			if origin == a {
				return raw
			}
		}
		return "/"
	}
	if raw[0] != '/' || strings.HasPrefix(raw, "//") {
		return "/"
	}
	return raw
}
