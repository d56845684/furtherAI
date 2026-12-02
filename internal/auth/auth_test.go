package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// fakeIdP serves discovery + JWKS and mints tokens, like Keycloak would.
type fakeIdP struct {
	srv    *httptest.Server
	signer jose.Signer
}

func newFakeIdP(t *testing.T) *fakeIdP {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: priv},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeIdP{signer: signer}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": f.srv.URL, "jwks_uri": f.srv.URL + "/jwks",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &priv.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIdP) token(t *testing.T, override map[string]any) string {
	t.Helper()
	claims := map[string]any{
		"iss": f.srv.URL, "sub": "u_alice", "aud": "account", "azp": "bff",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(),
		"tenant": "t1", "dept": []string{"sales"}, "roles": []string{"sales_rep"},
		"preferred_username": "alice",
	}
	for k, v := range override {
		claims[k] = v
	}
	raw, err := jwt.Signed(f.signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestVerifier(t *testing.T) {
	idp := newFakeIdP(t)
	v, err := NewVerifier(context.Background(), Config{Issuer: idp.srv.URL, ClientID: "bff"})
	if err != nil {
		t.Fatal(err)
	}

	c, err := v.Verify(context.Background(), idp.token(t, nil))
	if err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
	if c.Subject != "u_alice" || c.Tenant != "t1" || len(c.Depts) != 1 || c.Depts[0] != "sales" || c.Roles[0] != "sales_rep" {
		t.Fatalf("claims not parsed: %+v", c)
	}

	cases := map[string]struct {
		override map[string]any
		code     string
	}{
		"expired":   {map[string]any{"exp": time.Now().Add(-time.Minute).Unix()}, CodeTokenExpired},
		"wrong azp": {map[string]any{"azp": "other-client"}, CodeTokenAudience},
		"wrong iss": {map[string]any{"iss": "https://evil.example"}, CodeTokenInvalid},
	}
	for name, tc := range cases {
		_, err := v.Verify(context.Background(), idp.token(t, tc.override))
		var ae *Error
		if !errors.As(err, &ae) || ae.Code != tc.code {
			t.Errorf("%s: want %s, got %v", name, tc.code, err)
		}
	}

	// tampered payload
	raw := idp.token(t, nil)
	if _, err := v.Verify(context.Background(), raw[:len(raw)-4]+"AAAA"); err == nil {
		t.Error("tampered signature accepted")
	}
}

func TestVerifierDiscoveryOverride(t *testing.T) {
	// Issuer in tokens differs from the URL we fetch discovery from (localhost vs in-cluster).
	idp := newFakeIdP(t)
	_, err := NewVerifier(context.Background(), Config{Issuer: "http://localhost:20180/realms/x", DiscoveryURL: idp.srv.URL})
	// Discovery document says issuer=idp.srv.URL, which must NOT match our declared issuer → error is expected
	// only when the document disagrees; go-oidc with InsecureIssuerURLContext skips that check.
	if err != nil {
		t.Fatalf("override should skip issuer check at discovery: %v", err)
	}
}

func TestRequireMiddleware(t *testing.T) {
	idp := newFakeIdP(t)
	v, _ := NewVerifier(context.Background(), Config{Issuer: idp.srv.URL})
	var seen Claims
	h := Require(v)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, _ = ClaimsFrom(r.Context())
		if TokenFrom(r.Context()) == "" {
			t.Error("raw token missing from context")
		}
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusUnauthorized || rec.Header().Get("Content-Type") != "application/problem+json" {
		t.Fatalf("no token: got %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Authorization", "Bearer "+idp.token(t, nil))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || seen.Subject != "u_alice" {
		t.Fatalf("valid token: got %d, claims %+v", rec.Code, seen)
	}
}

func TestMultiVerifierRoutesByIssuerAndMapsClaims(t *testing.T) {
	kc := newFakeIdP(t)    // keycloak-style: tenant/dept/roles
	entra := newFakeIdP(t) // entra-style: tid/groups/roles
	mv, err := NewMultiVerifier(context.Background(), []Provider{
		{Name: "corp-keycloak", Type: "keycloak", Issuer: kc.srv.URL, ClientID: "bff"},
		{Name: "corp-entra", Type: "entra", Issuer: entra.srv.URL, ClientID: "bff"},
	})
	if err != nil {
		t.Fatal(err)
	}

	c, err := mv.Verify(context.Background(), kc.token(t, nil))
	if err != nil || c.Provider != "corp-keycloak" || c.Tenant != "t1" || c.Depts[0] != "sales" {
		t.Fatalf("keycloak token: %+v %v", c, err)
	}
	// OIDC `scope` ("profile email") is not a tool scope; only bff's `tool_scope` is
	c, _ = mv.Verify(context.Background(), kc.token(t, map[string]any{"scope": "openid profile email"}))
	if len(c.Scopes) != 0 {
		t.Fatalf("oidc scope read as tool scope: %v", c.Scopes)
	}
	c, _ = mv.Verify(context.Background(), kc.token(t, map[string]any{"tool_scope": "search_terms run_metric"}))
	if len(c.Scopes) != 2 || c.Scopes[1] != "run_metric" {
		t.Fatalf("tool_scope: %v", c.Scopes)
	}

	raw := entra.token(t, map[string]any{
		"tid": "11111111-2222-3333-4444-555555555555", "groups": []string{"g-sales", "g-apac"}, "roles": []string{"Agent.User"},
		"tenant": nil, "dept": nil, "aud": "bff", "azp": nil, "preferred_username": "alice@corp.example",
	})
	c, err = mv.Verify(context.Background(), raw)
	if err != nil || c.Provider != "corp-entra" || c.Tenant != "11111111-2222-3333-4444-555555555555" ||
		len(c.Depts) != 2 || c.Depts[1] != "g-apac" || c.Roles[0] != "Agent.User" || c.Username != "alice@corp.example" {
		t.Fatalf("entra token: %+v %v", c, err)
	}

	// token from a provider we never configured, even if well-formed
	rogue := newFakeIdP(t)
	_, err = mv.Verify(context.Background(), rogue.token(t, nil))
	var ae *Error
	if !errors.As(err, &ae) || ae.Code != CodeTokenInvalid {
		t.Fatalf("unknown issuer must be rejected: %v", err)
	}

	// keycloak-signed token claiming to be from entra: routed to entra keys → signature fails
	spoof := kc.token(t, map[string]any{"iss": entra.srv.URL})
	if _, err := mv.Verify(context.Background(), spoof); err == nil {
		t.Fatal("cross-issuer spoof accepted")
	}

	// static tenant + custom claim path
	mv2, _ := NewMultiVerifier(context.Background(), []Provider{{
		Name: "x", Type: "generic", Issuer: kc.srv.URL,
		Claims: ClaimMap{StaticTenant: "acme", Roles: "realm_access.roles", Depts: "dept"},
	}})
	c, err = mv2.Verify(context.Background(), kc.token(t, map[string]any{"realm_access": map[string]any{"roles": []string{"r1"}}}))
	if err != nil || c.Tenant != "acme" || c.Roles[0] != "r1" || c.Depts[0] != "sales" {
		t.Fatalf("custom map: %+v %v", c, err)
	}
}

func TestProvidersFromEnv(t *testing.T) {
	t.Setenv("OIDC_PROVIDERS", `[{"name":"g","type":"google","issuer":"https://accounts.google.com","client_id":"x.apps.googleusercontent.com"}]`)
	ps, err := ProvidersFromEnv()
	if err != nil || len(ps) != 1 || ps[0].claimMap().Tenant != "hd" {
		t.Fatalf("%+v %v", ps, err)
	}
	t.Setenv("OIDC_PROVIDERS", "")
	t.Setenv("OIDC_ISSUER", "http://kc/realms/x")
	ps, err = ProvidersFromEnv()
	if err != nil || ps[0].Type != "keycloak" {
		t.Fatalf("%+v %v", ps, err)
	}
}
