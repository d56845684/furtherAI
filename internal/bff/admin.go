package bff

import (
	"net/http"
	"net/http/httputil"
	"net/url"

	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/otelx"
)

// AdminProxy forwards /v1/admin/*, /v1/audit/*, /v1/concepts and /v1/me/* to authz with the user's
// own token (docs/openapi/bff.yaml: 管理後台 轉發 authz). authz does the
// role checks and audit writes; bff only swaps cookie for bearer.
// ponytail: plain ReverseProxy; the ingest-failures admin routes are not
// forwarded (ingest uses a static token, add when the UI needs them).
func AdminProxy(mux *http.ServeMux, authzURL string, requireUser func(http.Handler) http.Handler) {
	target, err := url.Parse(authzURL)
	if err != nil {
		panic(err)
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Set("Authorization", "Bearer "+auth.TokenFrom(pr.In.Context()))
			pr.Out.Header.Set("X-Request-ID", httpx.RequestIDFrom(pr.In.Context()))
			pr.SetXForwarded()
		},
		Transport: otelx.Transport(nil),
	}
	mux.Handle("/v1/admin/", requireUser(rp))
	mux.Handle("/v1/audit/", requireUser(rp))
	mux.Handle("/v1/concepts", requireUser(rp))
	mux.Handle("/v1/me/", requireUser(rp)) // ontology labels; GET /v1/me itself stays local
}

// GatewayProxy forwards /v1/approvals* to gateway (P16 second-approver inbox).
// Same cookie→bearer swap; the service token / client cert marks the call as
// coming from a human in the web UI (X-Channel: web), never from the agent.
func GatewayProxy(mux *http.ServeMux, gatewayURL, serviceToken string, requireUser func(http.Handler) http.Handler) {
	target, err := url.Parse(gatewayURL)
	if err != nil {
		panic(err)
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Set("Authorization", "Bearer "+auth.TokenFrom(pr.In.Context()))
			pr.Out.Header.Set("X-Request-ID", httpx.RequestIDFrom(pr.In.Context()))
			pr.Out.Header.Set("X-Service-Token", serviceToken)
			pr.Out.Header.Set("X-Channel", "web")
			if cl := clientFrom(pr.In.Context()); cl.IP != "" {
				pr.Out.Header.Set("X-Client-IP", cl.IP)
				pr.Out.Header.Set("X-Client-User-Agent", cl.UserAgent)
			}
		},
		Transport: otelx.Transport(nil),
	}
	mux.Handle("/v1/approvals", requireUser(rp))
	mux.Handle("/v1/approvals/", requireUser(rp))
}
