// Command bff is the browser-facing service: OIDC login, cookie session,
// ADK runner and the SSE chat API. It holds no data credentials.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/valkey-io/valkey-go"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/adk/v2/telemetry"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/bff"
	"github.com/ikala/agent-platform/internal/dlp"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/llm"
	"github.com/ikala/agent-platform/internal/otelx"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if t, err := httpx.Transport(); err != nil { // internal CA + client cert for every outbound call (mTLS, P14)
		fatal(log, "tls", err)
	} else {
		http.DefaultTransport = t
	}
	otelShutdown, err := otelx.Setup(ctx, "bff", version())
	if err != nil {
		fatal(log, "otel", err)
	}
	defer func() { _ = otelShutdown(context.Background()) }()
	// ponytail: ADK v2's default span format (GenAI semconv 1.44) reaches Langfuse as raw OTLP
	// kvlist JSON for tool arguments and messages, and names the model without its provider, so
	// neither Langfuse nor the observability page (authz/traces.go) can read arguments, tool status
	// or cost. Stay on the earlier format, which ADK keeps until at least 2027-03-31; before then,
	// either Langfuse reads the new format or traces.go decodes kvlist and the prices are re-registered.
	if httpx.Getenv("ADK_TELEMETRY_SCHEMA_VERSION_OPT_IN") == "" {
		_ = os.Setenv("ADK_TELEMETRY_SCHEMA_VERSION_OPT_IN", "otel_semconv_1_36")
	}
	// adk-go records prompt/response text on generate_content spans only when its
	// own telemetry package is told to. Hand it our provider; hide the OTLP env so
	// it does not build a second exporter (fail-soft: tracing still works without it).
	if httpx.Getenv("OTEL_CAPTURE_CONTENT") == "true" && otelx.Provider() != nil {
		saved := httpx.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
		_ = os.Unsetenv("OTEL_EXPORTER_OTLP_ENDPOINT")
		// ADK v2 reads where message content may go from this variable (once, at the first span); spans only — nothing here reads log events
		if httpx.Getenv("OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT") == "" {
			_ = os.Setenv("OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT", "SPAN_ONLY")
		}
		if _, err := telemetry.New(ctx, telemetry.WithOtelToCloud(false), telemetry.WithTracerProvider(otelx.Provider())); err != nil {
			log.Warn("adk telemetry content capture not enabled", "err", err)
		}
		_ = os.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", saved)
	}

	// identity
	providers, err := auth.ProvidersFromEnv()
	if err != nil {
		fatal(log, "oidc config", err)
	}
	var verifier *auth.MultiVerifier
	if err := retry(ctx, 120*time.Second, func() (err error) { verifier, err = auth.NewMultiVerifier(ctx, providers); return }); err != nil {
		fatal(log, "oidc discovery", err)
	}

	// session store
	vk, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{mustEnv("VALKEY_ADDR")}, Password: httpx.Getenv("VALKEY_PASSWORD")})
	if err != nil {
		fatal(log, "valkey", err)
	}
	defer vk.Close()
	sealer, err := bff.NewSealer(mustEnv("SESSION_ENC_KEYS")) // "v1:<base64 32B>[,v2:…]"; last = active
	if err != nil {
		fatal(log, "session keys", err)
	}
	store := &bff.Store{V: vk, TTL: 12 * time.Hour, Sealer: sealer} // absolute session lifetime (DESIGN §19.1)

	// audit (login events) — bff_svc role, platform PG
	var db *pgxpool.Pool
	if u := httpx.Getenv("DATABASE_URL"); u != "" {
		if db, err = pgxpool.New(ctx, u); err != nil {
			fatal(log, "db", err)
		}
		defer db.Close()
	}

	// login provider = first configured provider (login picker for several comes with the web UI)
	public := strings.TrimRight(envOr("PUBLIC_URL", "http://localhost:8080"), "/")
	var oidcLogin *bff.OIDC
	if err := retry(ctx, 60*time.Second, func() (err error) {
		oidcLogin, err = bff.NewOIDC(ctx, providers[0], httpx.Getenv("OIDC_CLIENT_SECRET"), public, verifier, store)
		return
	}); err != nil {
		fatal(log, "oidc login provider", err)
	}
	oidcLogin.Secure = strings.HasPrefix(public, "https://")
	if v := httpx.Getenv("LOGIN_OPTIONS"); v != "" { // [{"id":"google","label":"Google"}]: broker IdP aliases shown on our login screen
		if err := json.Unmarshal([]byte(v), &oidcLogin.Options); err != nil {
			fatal(log, "LOGIN_OPTIONS", err)
		}
		for _, o := range oidcLogin.Options {
			if o.ID == "" || o.Label == "" {
				fatal(log, "LOGIN_OPTIONS", errors.New("every entry needs id and label"))
			}
		}
	}
	if d, err := time.ParseDuration(envOr("SESSION_IDLE_TTL", "2h")); err == nil {
		oidcLogin.IdleTTL = d
	}
	if o := httpx.Getenv("ALLOWED_NEXT_ORIGINS"); o != "" {
		oidcLogin.AllowedNextOrigins = strings.Split(o, ",")
	}
	oidcLogin.DB, oidcLogin.Audit = db, audit.Logger{Service: "bff", Version: version()}

	// model: fake for bring-up, LiteLLM otherwise (DESIGN §17)
	newModel := func(string) model.LLM { return llm.Fake{} } // per agent: alias "" = the platform default
	drafter := &bff.Drafter{HTTP: &http.Client{Timeout: 90 * time.Second, Transport: otelx.Transport(nil)}}
	if envOr("LLM_PROVIDER", "litellm") == "litellm" {
		cfg := llm.Config{BaseURL: mustEnv("LITELLM_URL"), APIKey: httpx.Getenv("LITELLM_API_KEY"), Model: envOr("LLM_MODEL", "agent-default")}
		// P18: cross-provider fallback is off unless an external alias is named,
		// and then only for listed tenants and data up to LLM_EXTERNAL_MAX_CLASS.
		// ponytail: tenant list in env; a table when tenants get an admin page.
		if cfg.External = httpx.Getenv("LLM_EXTERNAL_MODEL"); cfg.External != "" {
			cfg.ExternalTenants = strings.Split(httpx.Getenv("LLM_EXTERNAL_TENANTS"), ",")
			cfg.ExternalMaxClass = envOr("LLM_EXTERNAL_MAX_CLASS", dlp.Internal)
			if !dlp.ValidLevel(cfg.ExternalMaxClass) {
				fatal(log, "LLM_EXTERNAL_MAX_CLASS", errors.New("must be one of public, internal, confidential, restricted"))
			}
			al := audit.Logger{Service: "bff", Version: version()}
			cfg.OnExternal = func(ctx context.Context, d llm.ExternalDecision) error {
				log.Warn("llm external fallback", "to", d.To, "tenant", d.Tenant, "class", d.Class, "allowed", d.Allowed, "reason", d.Reason)
				c, ok := auth.ClaimsFrom(ctx)
				if db == nil || !ok {
					return nil
				}
				ev := audit.Event{Category: audit.CategorySystem, Action: "llm.call", Outcome: audit.OutcomeSuccess, ModelAlias: d.To, TenantID: c.Tenant,
					Details: map[string]any{"fallback": true, "external": true, "data_class": d.Class}}
				if !d.Allowed {
					ev.Outcome, ev.ReasonCode = audit.OutcomeDenied, "llm.external_"+d.Reason
				}
				return audit.WithContext(ctx, db, audit.ForUser(c.Subject, c.Tenant, c.Depts, httpx.RequestIDFrom(ctx)), func(tx pgx.Tx) error {
					_, err := al.Log(ctx, tx, ev)
					return err
				})
			}
		}
		drafter.BaseURL, drafter.APIKey, drafter.Model = cfg.BaseURL, cfg.APIKey, envOr("AGENT_DRAFT_MODEL", cfg.Model)
		newModel = func(alias string) model.LLM {
			c := cfg
			if alias != "" {
				c.Model = alias
			}
			return llm.NewLiteLLM(c)
		}
	}
	log.Info("model", "name", newModel("").Name())

	clients := bff.NewClients(mustEnv("GATEWAY_URL"), mustEnv("AUTHZ_URL"), httpx.Getenv("SERVICE_TOKEN"))
	if db != nil { // who read which skill, in which chat turn (P49); best effort — the answer does not wait on it failing
		al := audit.Logger{Service: "bff", Version: version()}
		clients.OnSkillLoad = func(ctx context.Context, agentID, skill string) {
			c, ok := auth.ClaimsFrom(ctx)
			if !ok {
				return
			}
			ac := audit.ForUser(c.Subject, c.Tenant, c.Depts, httpx.RequestIDFrom(ctx))
			ac.Channel, ac.AgentID = audit.ChannelAgent, agentID
			if err := audit.WithContext(ctx, db, ac, func(tx pgx.Tx) error {
				_, err := al.Log(ctx, tx, audit.Event{Category: audit.CategoryAccess, Action: "skill.load", Outcome: audit.OutcomeSuccess, TenantID: c.Tenant,
					ResourceType: "skill", ResourceIDs: []string{skill}, Details: map[string]any{"skill_id": skill, "agent_id": agentID}})
				return err
			}); err != nil {
				log.Warn("skill.load audit event not written", "skill", skill, "err", err)
			}
		}
	}
	var sessions session.Service = session.InMemoryService() // tests / no DB
	if db != nil {
		sessions = bff.NewPGSessions(db) // chat schema: RLS-owned, append-only, audited
	}
	chat := bff.NewChat(newModel, clients, sessions)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	signingPEM := httpx.Getenv("BFF_SIGNING_KEY_PEM") // or BFF_SIGNING_KEY_PEM_FILE; several PEM blocks = rotation
	if signingPEM == "" && oidcLogin.Secure {
		fatal(log, "signing key", errors.New("BFF_SIGNING_KEY_PEM required when PUBLIC_URL is https (replicas must share one key)"))
	}
	issuer, err := bff.NewIssuer(public, signingPEM, log)
	if err != nil {
		fatal(log, "signing key", err)
	}
	if db != nil { // API keys need the platform PG (authz.api_keys)
		oidcLogin.APIKeys = &bff.APIKeys{DB: db, Issuer: issuer, Audit: audit.Logger{Service: "bff", Version: version()}}
	}
	issuer.Routes(mux)
	oidcLogin.Routes(mux)
	chat.Routes(mux, bff.RequireUser(verifier, oidcLogin))
	drafter.Routes(mux, clients, bff.RequireUser(verifier, oidcLogin))
	(&bff.MCP{Chat: chat}).Routes(mux, bff.RequireUser(verifier, oidcLogin))
	bff.AdminProxy(mux, mustEnv("AUTHZ_URL"), bff.RequireUser(verifier, oidcLogin))
	bff.GatewayProxy(mux, mustEnv("GATEWAY_URL"), httpx.Getenv("SERVICE_TOKEN"), bff.RequireUser(verifier, oidcLogin))
	if dir := httpx.Getenv("WEB_DIR"); dir != "" {
		mux.Handle("/", bff.SPA(dir)) // built React app; API/auth routes above take precedence
	}

	srv := &http.Server{Addr: envOr("ADDR", ":8080"), Handler: httpx.RequestID(otelx.Middleware("bff", mux)), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Info("listening", "service", "bff", "addr", srv.Addr, "version", version(), "public_url", public)
		if err := httpx.ListenAndServe(srv); err != nil && err != http.ErrServerClosed {
			fatal(log, "server", err)
		}
	}()
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

func retry(ctx context.Context, max time.Duration, fn func() error) error {
	deadline := time.Now().Add(max)
	for {
		err := fn()
		if err == nil || time.Now().After(deadline) || ctx.Err() != nil {
			return err
		}
		slog.Warn("retrying", "err", err)
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func version() string {
	if v := httpx.Getenv("SERVICE_VERSION"); v != "" {
		return v
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" && len(s.Value) >= 12 {
				return s.Value[:12]
			}
		}
	}
	return "dev"
}

func fatal(log *slog.Logger, msg string, err error) {
	log.Error(msg, "err", err)
	os.Exit(1)
}

func mustEnv(k string) string {
	v := httpx.Getenv(k)
	if v == "" {
		slog.Error("missing required env", "key", k)
		os.Exit(2)
	}
	return v
}

func envOr(k, def string) string {
	if v := httpx.Getenv(k); v != "" {
		return v
	}
	return def
}
