package bff

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
)

// API keys for machine clients (MCP, skills, scripts). bff verifies the key
// and then acts as a small OIDC issuer: it signs a 5-minute JWT whose sub is
// the key's owner, and downstream services verify that JWT like any other
// provider (OIDC_PROVIDERS entry "bff" with discovery at PUBLIC_URL). Identity
// still travels only as a verified JWT; authz still decides roles from the DB.

const (
	minted      = 5 * time.Minute
	issuerAud   = "agent-platform"
	authzAPIKey = "apikey:"
)

type Issuer struct {
	iss  string
	keys []signingKey // all published in JWKS; the last one signs
}

type signingKey struct {
	key *rsa.PrivateKey
	kid string
}

// NewIssuer loads RSA private keys from PEM (PKCS1 or PKCS8, one or more
// blocks). Every key is published so tokens signed by the previous key keep
// verifying; the last block signs — rotation is appending a key, redeploying
// all replicas, and dropping the old block after `minted` has passed. With an
// empty PEM a key is generated for this process (dev only: tokens stop
// verifying after a restart, and replicas would not share it).
func NewIssuer(iss, pemText string, log *slog.Logger) (*Issuer, error) {
	i := &Issuer{iss: iss}
	if pemText == "" {
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return nil, err
		}
		log.Warn("BFF_SIGNING_KEY_PEM not set: generated an ephemeral signing key (dev only)")
		return i.add(k), nil
	}
	rest := []byte(pemText)
	for {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
			i.add(k)
		} else if any, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
			rk, ok := any.(*rsa.PrivateKey)
			if !ok {
				return nil, errors.New("BFF_SIGNING_KEY_PEM: not an RSA key")
			}
			i.add(rk)
		} else {
			return nil, fmt.Errorf("BFF_SIGNING_KEY_PEM: %w", err)
		}
	}
	if len(i.keys) == 0 {
		return nil, errors.New("BFF_SIGNING_KEY_PEM: no PEM private key")
	}
	return i, nil
}

func (i *Issuer) add(k *rsa.PrivateKey) *Issuer {
	pub, _ := x509.MarshalPKIXPublicKey(&k.PublicKey)
	sum := sha256.Sum256(pub)
	i.keys = append(i.keys, signingKey{key: k, kid: hex.EncodeToString(sum[:6])})
	return i
}

type mintClaims struct {
	jwt.Claims
	Tenant     string   `json:"tenant"`
	Depts      []string `json:"dept,omitempty"`
	Username   string   `json:"preferred_username,omitempty"`
	AuthMethod string   `json:"auth_method"`
	AZP        string   `json:"azp"`
	Scope      string   `json:"tool_scope,omitempty"` // not OIDC `scope`: IdP tokens carry "profile email" there
}

func (i *Issuer) Mint(c auth.Claims, authMethod string) (string, time.Time, error) {
	active := i.keys[len(i.keys)-1]
	sig, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: active.key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", active.kid))
	if err != nil {
		return "", time.Time{}, err
	}
	now := time.Now()
	exp := now.Add(minted)
	cl := mintClaims{
		Claims:     jwt.Claims{Issuer: i.iss, Subject: c.Subject, Audience: jwt.Audience{issuerAud}, IssuedAt: jwt.NewNumericDate(now), Expiry: jwt.NewNumericDate(exp)},
		Tenant:     c.Tenant,
		Depts:      c.Depts,
		Username:   c.Username,
		AuthMethod: authMethod,
		AZP:        "bff",
		Scope:      strings.Join(c.Scopes, " "),
	}
	tok, err := jwt.Signed(sig).Claims(cl).Serialize()
	return tok, exp, err
}

// Routes serves discovery + JWKS so authz/gateway can verify minted tokens.
// jwks_uri is built from the request host, so an in-network fetch
// (http://bff:8080) gets an in-network URL while `issuer` stays PUBLIC_URL.
func (i *Issuer) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		scheme := "http"
		if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
			scheme = "https"
		}
		httpx.WriteJSON(w, 200, map[string]any{
			"issuer": i.iss, "jwks_uri": scheme + "://" + r.Host + "/auth/jwks",
			"authorization_endpoint": i.iss + "/auth/login", "token_endpoint": i.iss + "/auth/token",
			"response_types_supported": []string{"id_token"}, "subject_types_supported": []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("GET /auth/jwks", func(w http.ResponseWriter, r *http.Request) {
		set := jose.JSONWebKeySet{}
		for _, k := range i.keys {
			set.Keys = append(set.Keys, jose.JSONWebKey{Key: &k.key.PublicKey, KeyID: k.kid, Algorithm: "RS256", Use: "sig"})
		}
		httpx.WriteJSON(w, 200, set)
	})
}

// APIKeys verifies presented keys against authz.api_keys and mints tokens.
type APIKeys struct {
	DB     *pgxpool.Pool // bff_svc: SELECT on authz.api_keys / authz.subjects
	Issuer *Issuer
	Audit  audit.Logger
}

var ErrAPIKeyRejected = errors.New("api key rejected")

// Authenticate turns "ak_…" into verified claims plus a minted token for
// downstream calls, and writes one auth event per use (that is the usage log).
func (k *APIKeys) Authenticate(ctx context.Context, raw string, r *http.Request) (auth.Claims, string, error) {
	keyID, hash, err := auth.ParseAPIKey(raw)
	if err != nil {
		return auth.Claims{}, "", ErrAPIKeyRejected
	}
	var tenant, sub string
	var stored []byte
	var expires, revoked *time.Time
	var username *string
	var scopes, ipAllow []string
	err = k.DB.QueryRow(ctx, `
		SELECT k.tenant_id, k.subject_id, k.secret_sha256, k.expires_at, k.revoked_at, s.display_name, k.scopes, k.ip_allow
		  FROM authz.api_keys k JOIN authz.subjects s ON s.id = k.subject_id
		 WHERE k.key_id = $1`, keyID).Scan(&tenant, &sub, &stored, &expires, &revoked, &username, &scopes, &ipAllow)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return auth.Claims{}, "", ErrAPIKeyRejected
	case err != nil:
		return auth.Claims{}, "", err
	case subtle.ConstantTimeCompare(stored, hash) != 1, revoked != nil, expires != nil && expires.Before(time.Now()):
		return auth.Claims{}, "", ErrAPIKeyRejected
	}
	if len(ipAllow) > 0 && !ipAllowed(r, ipAllow) {
		return auth.Claims{}, "", ErrAPIKeyRejected
	}
	c := auth.Claims{Subject: sub, Tenant: tenant, Provider: "apikey", Scopes: scopes}
	if username != nil {
		c.Username = *username
	}
	method := authzAPIKey + keyID
	tok, exp, err := k.Issuer.Mint(c, method)
	if err != nil {
		return auth.Claims{}, "", err
	}
	c.Expiry = exp
	ac := audit.ForUser(sub, tenant, nil, httpx.RequestIDFrom(ctx))
	ac.Channel = audit.ChannelAPI
	ac.UserAgent = r.UserAgent()
	_ = audit.WithContext(ctx, k.DB, ac, func(tx pgx.Tx) error {
		_, err := k.Audit.Log(ctx, tx, audit.Event{Category: audit.CategoryAuth, Action: "apikey.use", Outcome: audit.OutcomeSuccess,
			AuthMethod: method, TenantID: tenant, ResourceType: "api_key", ResourceIDs: []string{keyID},
			Details: map[string]any{"method": r.Method, "path": r.URL.Path}})
		return err
	})
	return c, tok, nil
}

// ipAllowed matches the direct peer address (bff is the edge; put a trusted
// proxy's X-Forwarded-For handling here if one is ever in front).
func ipAllowed(r *http.Request, cidrs []string) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	for _, c := range cidrs {
		if p, err := netip.ParsePrefix(c); err == nil && p.Contains(ip) {
			return true
		}
	}
	return false
}
