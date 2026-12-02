// Package auth verifies user JWTs (OIDC/JWKS) and carries the verified
// Claims through context. It is the ONLY place identity enters a request;
// nothing reads user_id from headers or bodies (DESIGN §4).
package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"

	"github.com/ikala/agent-platform/internal/httpx"
)

// Claims are the token claims the platform reads. They identify the user;
// roles/depts are hints only — authz re-reads them from authz.subjects.
type Claims struct {
	Subject         string   `json:"sub"`
	Tenant          string   `json:"tenant"`
	Depts           []string `json:"dept"`
	Roles           []string `json:"roles"`
	Username        string   `json:"preferred_username"`
	Email           string   `json:"email"`
	AuthorizedParty string   `json:"azp"`
	// Scopes limits the tools a token may use (API keys with scopes); empty = no
	// limit. Carried as the `tool_scope` claim, never the OIDC `scope`.
	Scopes []string `json:"tool_scope"`
	Expiry time.Time
	// Provider is the configured provider name the token came from ("" for single-issuer setups).
	Provider string
}

type Config struct {
	// Issuer is the value tokens carry in `iss`.
	Issuer string
	// DiscoveryURL overrides where .well-known/openid-configuration is fetched
	// from when it differs from Issuer (e.g. in-cluster hostname). Optional.
	DiscoveryURL string
	// ClientID, when set, must appear in `aud` or `azp`.
	ClientID string
}

// Reason codes (docs/02-api.md §8).
const (
	CodeUnauthenticated = "auth.unauthenticated"
	CodeTokenInvalid    = "auth.token_invalid"
	CodeTokenExpired    = "auth.token_expired"
	CodeTokenAudience   = "auth.token_audience"
)

// Error is a verification failure with a stable reason code.
type Error struct {
	Code string
	Err  error
}

func (e *Error) Error() string { return e.Code + ": " + e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

type Verifier struct {
	v        *oidc.IDTokenVerifier
	clientID string
}

func NewVerifier(ctx context.Context, cfg Config) (*Verifier, error) {
	if cfg.Issuer == "" {
		return nil, errors.New("auth: Issuer is required")
	}
	url := cfg.DiscoveryURL
	if url == "" {
		url = cfg.Issuer
	} else if url != cfg.Issuer {
		ctx = oidc.InsecureIssuerURLContext(ctx, cfg.Issuer)
	}
	p, err := oidc.NewProvider(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("auth: discovery %s: %w", url, err)
	}
	// SkipClientIDCheck: access tokens from Keycloak carry aud=account; we
	// check azp/aud against ClientID ourselves in Verify.
	return &Verifier{v: p.Verifier(&oidc.Config{SkipClientIDCheck: true}), clientID: cfg.ClientID}, nil
}

// verifyToken checks signature, issuer and expiry, then audience/azp.
func (v *Verifier) verifyToken(ctx context.Context, raw string) (*oidc.IDToken, error) {
	tok, err := v.v.Verify(ctx, raw)
	if err != nil {
		var exp *oidc.TokenExpiredError
		if errors.As(err, &exp) {
			return nil, &Error{Code: CodeTokenExpired, Err: err}
		}
		return nil, &Error{Code: CodeTokenInvalid, Err: err}
	}
	if v.clientID != "" && !slices.Contains(tok.Audience, v.clientID) {
		var azp struct {
			AZP string `json:"azp"`
		}
		if _ = tok.Claims(&azp); azp.AZP != v.clientID {
			return nil, &Error{Code: CodeTokenAudience, Err: fmt.Errorf("token not issued for %s", v.clientID)}
		}
	}
	return tok, nil
}

// Verify is the single-issuer path with keycloak-style claim names
// (tenant / dept / roles). Multi-IdP deployments use MultiVerifier.
func (v *Verifier) Verify(ctx context.Context, raw string) (Claims, error) {
	tok, err := v.verifyToken(ctx, raw)
	if err != nil {
		return Claims{}, err
	}
	return claimsFor(tok, Provider{}, presets["keycloak"])
}

type ctxKey int

const (
	claimsKey ctxKey = iota
	tokenKey
)

// WithClaims is exported for tests and in-process callers; HTTP requests get
// it from Require.
func WithClaims(ctx context.Context, c Claims, rawToken string) context.Context {
	ctx = context.WithValue(ctx, claimsKey, c)
	return context.WithValue(ctx, tokenKey, rawToken)
}

func ClaimsFrom(ctx context.Context) (Claims, bool) {
	c, ok := ctx.Value(claimsKey).(Claims)
	return c, ok
}

// TokenFrom returns the raw bearer token, for forwarding to downstream
// services that verify it themselves. Never log it or put it in LLM state.
func TokenFrom(ctx context.Context) string {
	t, _ := ctx.Value(tokenKey).(string)
	return t
}

// Require is middleware that rejects requests without a valid bearer token.
func Require(v TokenVerifier) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !ok || raw == "" {
				w.Header().Set("WWW-Authenticate", `Bearer realm="agent-platform"`)
				httpx.WriteProblem(w, r, http.StatusUnauthorized, CodeUnauthenticated, "missing bearer token")
				return
			}
			c, err := v.Verify(r.Context(), raw)
			if err != nil {
				code := CodeTokenInvalid
				var ae *Error
				if errors.As(err, &ae) {
					code = ae.Code
				}
				w.Header().Set("WWW-Authenticate", `Bearer realm="agent-platform", error="invalid_token"`)
				httpx.WriteProblem(w, r, http.StatusUnauthorized, code, "token rejected")
				return
			}
			next.ServeHTTP(w, r.WithContext(WithClaims(r.Context(), c, raw)))
		})
	}
}
