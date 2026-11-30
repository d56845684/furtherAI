package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/ikala/agent-platform/internal/authz"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/otelx"
)

// Authorizer is what the gateway needs from authz; the HTTP client below is
// the production implementation, tests use a fake.
type Authorizer interface {
	Authorize(ctx context.Context, token, requestID string, req authz.AuthorizeRequest) (*authz.AuthorizeResponse, error)
}

type AuthzClient struct {
	BaseURL string
	HTTP    *http.Client
}

func NewAuthzClient(baseURL string) *AuthzClient {
	return &AuthzClient{BaseURL: baseURL, HTTP: &http.Client{Timeout: 5 * time.Second, Transport: otelx.Transport(nil)}}
}

// Check asks authz which of the document ids the user may read (S3 objects
// are not PG-enforced). Denied ids are simply absent from Allowed.
func (c *AuthzClient) Check(ctx context.Context, token, requestID string, req authz.CheckRequest) (*authz.CheckResponse, error) {
	body, _ := json.Marshal(req)
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/check", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Authorization", "Bearer "+token)
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set(httpx.HeaderRequestID, requestID)
	resp, err := c.HTTP.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("authz: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		var cr authz.CheckResponse
		if err := json.NewDecoder(resp.Body).Decode(&cr); err != nil {
			return nil, fmt.Errorf("authz: bad check response: %w", err)
		}
		return &cr, nil
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		var p httpx.Problem
		_ = json.NewDecoder(resp.Body).Decode(&p)
		return nil, &authz.Denied{Code: p.ReasonCode, Detail: p.Detail, Status: resp.StatusCode}
	}
	return nil, fmt.Errorf("authz: status %d", resp.StatusCode)
}

// Authorize forwards the user's bearer token (authz verifies it itself) and
// the request id so both services' audit rows share it. A policy denial comes
// back as *authz.Denied carrying authz's reason code; anything else is an
// infrastructure error and the caller fails closed.
func (c *AuthzClient) Authorize(ctx context.Context, token, requestID string, req authz.AuthorizeRequest) (*authz.AuthorizeResponse, error) {
	body, _ := json.Marshal(req)
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/v1/authorize", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Authorization", "Bearer "+token)
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set(httpx.HeaderRequestID, requestID)
	resp, err := c.HTTP.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("authz: %w", err)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
		var ar authz.AuthorizeResponse
		if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil || !ar.Allow {
			return nil, fmt.Errorf("authz: bad allow response: %v", err)
		}
		return &ar, nil
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusNotFound:
		var p httpx.Problem
		_ = json.NewDecoder(resp.Body).Decode(&p)
		if p.ReasonCode == "" {
			p.ReasonCode = "authz.denied"
		}
		return nil, &authz.Denied{Code: p.ReasonCode, Detail: p.Detail, Status: resp.StatusCode}
	default:
		return nil, fmt.Errorf("authz: status %d", resp.StatusCode)
	}
}
