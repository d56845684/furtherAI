package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/coreos/go-oidc/v3/oidc"
)

// Provider is one OIDC issuer the platform accepts (docs/11-sso.md).
// Several providers can be active at once; tokens are routed by `iss`.
type Provider struct {
	// Name is used in audit (auth_method = "oidc:<name>") and bff's login picker.
	Name string `json:"name"`
	// Type selects default claim mappings: keycloak | entra | google | cognito | okta | generic.
	Type         string `json:"type"`
	Issuer       string `json:"issuer"`
	DiscoveryURL string `json:"discovery_url,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	// Claims overrides the Type defaults field-by-field.
	Claims ClaimMap `json:"claims"`
}

// ClaimMap says which claim carries each platform attribute. A value is a
// dotted path into the token ("realm_access.roles"); empty means "not
// provided by this IdP". StaticTenant is used when Tenant is empty.
type ClaimMap struct {
	Tenant       string `json:"tenant,omitempty"`
	StaticTenant string `json:"static_tenant,omitempty"`
	Depts        string `json:"depts,omitempty"`
	Roles        string `json:"roles,omitempty"`
	Username     string `json:"username,omitempty"`
}

var presets = map[string]ClaimMap{
	"keycloak": {Tenant: "tenant", Depts: "dept", Roles: "roles", Username: "preferred_username"},
	// Entra ID: tid = directory (tenant) id; groups needs the "groups" optional claim; roles = app roles.
	"entra": {Tenant: "tid", Depts: "groups", Roles: "roles", Username: "preferred_username"},
	// Google: no groups in ID tokens; hd = Workspace domain. Roles/depts come from authz.* only.
	"google": {Tenant: "hd", Username: "email"},
	// Cognito user pool: groups in cognito:groups; custom attributes are "custom:<name>".
	"cognito": {Roles: "cognito:groups", Depts: "custom:dept", Username: "cognito:username"},
	// Okta: groups claim must be added to the authorization server; department is a profile attribute.
	"okta":    {Roles: "groups", Depts: "department", Username: "preferred_username"},
	"generic": {Username: "preferred_username"},
}

func (p Provider) claimMap() ClaimMap {
	m := presets[p.Type]
	if p.Type == "" {
		m = presets["generic"]
	}
	o := p.Claims
	if o.Tenant != "" {
		m.Tenant = o.Tenant
	}
	if o.StaticTenant != "" {
		m.StaticTenant = o.StaticTenant
	}
	if o.Depts != "" {
		m.Depts = o.Depts
	}
	if o.Roles != "" {
		m.Roles = o.Roles
	}
	if o.Username != "" {
		m.Username = o.Username
	}
	return m
}

// TokenVerifier is what Require needs; *Verifier and *MultiVerifier satisfy it.
type TokenVerifier interface {
	Verify(ctx context.Context, raw string) (Claims, error)
}

// MultiVerifier routes a token to the Provider whose issuer matches its
// (unverified) `iss`, then verifies it there. Unknown issuers are rejected.
type MultiVerifier struct {
	mu   sync.RWMutex
	byIs map[string]*providerVerifier
}

type providerVerifier struct {
	p   Provider
	v   *Verifier
	cm  ClaimMap
	ctx context.Context
}

// NewMultiVerifier performs discovery for every provider up front; a provider
// that cannot be reached fails startup (fail closed, no silent partial SSO).
func NewMultiVerifier(ctx context.Context, providers []Provider) (*MultiVerifier, error) {
	if len(providers) == 0 {
		return nil, errors.New("auth: no OIDC providers configured")
	}
	m := &MultiVerifier{byIs: make(map[string]*providerVerifier, len(providers))}
	for _, p := range providers {
		if p.Name == "" || p.Issuer == "" {
			return nil, fmt.Errorf("auth: provider needs name and issuer: %+v", p)
		}
		if _, dup := m.byIs[p.Issuer]; dup {
			return nil, fmt.Errorf("auth: duplicate issuer %s", p.Issuer)
		}
		v, err := NewVerifier(ctx, Config{Issuer: p.Issuer, DiscoveryURL: p.DiscoveryURL, ClientID: p.ClientID})
		if err != nil {
			return nil, fmt.Errorf("auth: provider %s: %w", p.Name, err)
		}
		m.byIs[p.Issuer] = &providerVerifier{p: p, v: v, cm: p.claimMap()}
	}
	return m, nil
}

func (m *MultiVerifier) Verify(ctx context.Context, raw string) (Claims, error) {
	iss, err := unverifiedIssuer(raw)
	if err != nil {
		return Claims{}, &Error{Code: CodeTokenInvalid, Err: err}
	}
	m.mu.RLock()
	pv := m.byIs[iss]
	m.mu.RUnlock()
	if pv == nil {
		return Claims{}, &Error{Code: CodeTokenInvalid, Err: fmt.Errorf("unknown issuer %q", iss)}
	}
	// Signature/issuer/expiry/audience are checked here against THIS provider's keys;
	// the unverified iss only chose which key set to try.
	tok, err := pv.v.verifyToken(ctx, raw)
	if err != nil {
		return Claims{}, err
	}
	return claimsFor(tok, pv.p, pv.cm)
}

// Providers lists configured providers (for bff's login picker / diagnostics).
func (m *MultiVerifier) Providers() []Provider {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Provider, 0, len(m.byIs))
	for _, pv := range m.byIs {
		out = append(out, pv.p)
	}
	return out
}

func unverifiedIssuer(raw string) (string, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return "", errors.New("malformed jwt")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("malformed jwt payload")
	}
	var c struct {
		Iss string `json:"iss"`
	}
	if err := json.Unmarshal(payload, &c); err != nil || c.Iss == "" {
		return "", errors.New("jwt without iss")
	}
	return c.Iss, nil
}

// claimsFor maps raw token claims to Claims using the provider's ClaimMap.
func claimsFor(tok *oidc.IDToken, p Provider, cm ClaimMap) (Claims, error) {
	var raw map[string]any
	if err := tok.Claims(&raw); err != nil {
		return Claims{}, &Error{Code: CodeTokenInvalid, Err: err}
	}
	c := Claims{Subject: tok.Subject, Expiry: tok.Expiry, Provider: p.Name}
	c.AuthorizedParty, _ = lookup(raw, "azp").(string)
	c.Email, _ = lookup(raw, "email").(string)
	c.Username = str(lookup(raw, cm.Username))
	if c.Username == "" {
		c.Username = c.Email
	}
	c.Tenant = cm.StaticTenant
	if cm.Tenant != "" {
		if t := str(lookup(raw, cm.Tenant)); t != "" {
			c.Tenant = t
		}
	}
	c.Depts = strs(lookup(raw, cm.Depts))
	c.Roles = strs(lookup(raw, cm.Roles))
	// tool_scope is bff's own claim on API-key tokens. Deliberately not the
	// OIDC `scope` claim: Keycloak puts "profile email" there and that must not
	// read as "no tool allowed".
	if sc, ok := lookup(raw, "tool_scope").(string); ok && sc != "" {
		c.Scopes = strings.Fields(sc)
	} else {
		c.Scopes = strs(lookup(raw, "tool_scope"))
	}
	if c.Subject == "" {
		return Claims{}, &Error{Code: CodeTokenInvalid, Err: errors.New("missing sub")}
	}
	return c, nil
}

// lookup resolves a dotted path; claim names containing ':' (cognito:groups,
// custom:dept) are single segments.
func lookup(m map[string]any, path string) any {
	if path == "" {
		return nil
	}
	var cur any = m
	for _, seg := range strings.Split(path, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = obj[seg]
	}
	return cur
}

func str(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		if len(t) == 1 {
			if s, ok := t[0].(string); ok {
				return s
			}
		}
	}
	return ""
}

func strs(v any) []string {
	switch t := v.(type) {
	case string:
		if t == "" {
			return nil
		}
		return strings.Split(t, ",") // some IdPs emit comma-joined strings
	case []any:
		out := make([]string, 0, len(t))
		for _, x := range t {
			if s, ok := x.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// ProvidersFromEnv reads OIDC_PROVIDERS (JSON array of Provider) or, when
// absent, builds a single keycloak-style provider from OIDC_ISSUER /
// OIDC_DISCOVERY_URL / OIDC_CLIENT_ID.
func ProvidersFromEnv() ([]Provider, error) {
	if raw := os.Getenv("OIDC_PROVIDERS"); raw != "" {
		var ps []Provider
		if err := json.Unmarshal([]byte(raw), &ps); err != nil {
			return nil, fmt.Errorf("OIDC_PROVIDERS: %w", err)
		}
		return ps, nil
	}
	iss := os.Getenv("OIDC_ISSUER")
	if iss == "" {
		return nil, errors.New("set OIDC_PROVIDERS or OIDC_ISSUER")
	}
	return []Provider{{
		Name: "default", Type: "keycloak", Issuer: iss,
		DiscoveryURL: os.Getenv("OIDC_DISCOVERY_URL"), ClientID: os.Getenv("OIDC_CLIENT_ID"),
	}}, nil
}
