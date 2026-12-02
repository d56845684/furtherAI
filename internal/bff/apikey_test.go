package bff

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-jose/go-jose/v4"

	"github.com/ikala/agent-platform/internal/auth"
)

// Key rotation: two PEM blocks → both in JWKS, the last one signs.
func TestIssuerRotation(t *testing.T) {
	var pemText string
	for range 2 {
		k, _ := rsa.GenerateKey(rand.Reader, 2048)
		pemText += string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
	}
	iss, err := NewIssuer("https://bff.example", pemText, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	iss.Routes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/jwks", nil))
	var set jose.JSONWebKeySet
	_ = json.Unmarshal(rec.Body.Bytes(), &set)
	if len(set.Keys) != 2 {
		t.Fatalf("jwks keys = %d", len(set.Keys))
	}
	tok, _, err := iss.Mint(auth.Claims{Subject: "alice", Tenant: "t1", Scopes: []string{"search_terms"}}, "apikey:k1")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := jose.ParseSigned(tok, []jose.SignatureAlgorithm{jose.RS256})
	if err != nil {
		t.Fatal(err)
	}
	if kid := parsed.Signatures[0].Header.KeyID; kid != set.Keys[1].KeyID {
		t.Fatalf("signed with %s, want last key %s", kid, set.Keys[1].KeyID)
	}
	if _, err := parsed.Verify(set.Keys[1].Key); err != nil {
		t.Fatal("verify with published key:", err)
	}
	if _, err := NewIssuer("x", "not pem", slog.Default()); err == nil {
		t.Fatal("garbage PEM accepted")
	}
}
