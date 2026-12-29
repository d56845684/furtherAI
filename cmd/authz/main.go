// Command authz is the authorization service. main only wires config →
// dependencies → server; all logic lives in internal/authz.
package main

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/authz"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/otelx"
	"github.com/ikala/agent-platform/internal/secretbox"
	"github.com/ikala/agent-platform/internal/sources"
	"github.com/ikala/agent-platform/internal/tools"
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
	otelShutdown, err := otelx.Setup(ctx, "authz", version())
	if err != nil {
		fatal(log, "otel", err)
	}
	defer func() { _ = otelShutdown(context.Background()) }()

	pool, err := pgxpool.New(ctx, mustEnv("DATABASE_URL"))
	if err != nil {
		fatal(log, "db", err)
	}
	defer pool.Close()
	if err := retry(ctx, 60*time.Second, func() error { return pool.Ping(ctx) }); err != nil {
		fatal(log, "db ping", err)
	}

	providers, err := auth.ProvidersFromEnv()
	if err != nil {
		fatal(log, "oidc config", err)
	}
	var verifier *auth.MultiVerifier
	if err := retry(ctx, 120*time.Second, func() (err error) { verifier, err = auth.NewMultiVerifier(ctx, providers); return }); err != nil {
		fatal(log, "oidc discovery", err)
	}

	svc := &authz.Service{DB: pool, Audit: audit.Logger{Service: "authz", Version: version()}, DeptsManagedByIdP: httpx.Getenv("SCIM_MANAGES_DEPTS") == "true"}
	if svc.Tools, err = tools.Load(cmp.Or(httpx.Getenv("TOOLS_PATH"), "/etc/agent-platform/tools.yaml")); err != nil {
		log.Warn("tool catalog not loaded: the tools a skill declares are not checked against it", "err", err)
		svc.Tools = nil
	}
	svc.Langfuse = authz.Langfuse{URL: httpx.Getenv("LANGFUSE_URL"), PublicKey: httpx.Getenv("LANGFUSE_PUBLIC_KEY"),
		SecretKey: httpx.Getenv("LANGFUSE_SECRET_KEY"), PublicURL: httpx.Getenv("LANGFUSE_PUBLIC_URL")}
	if v := httpx.Getenv("EVAL_MONTHLY_BUDGET_USD"); v != "" {
		if svc.EvalBudgetUSD, err = strconv.ParseFloat(v, 64); err != nil || svc.EvalBudgetUSD < 0 {
			fatal(log, "EVAL_MONTHLY_BUDGET_USD", errors.New("must be a non-negative number"))
		}
	}
	// P63/P65: the data sources metrics run on. authz plans a metric's SQL on its
	// source when it is certified, and seals the connection strings administrators enter.
	svc.Sources = &sources.Manager{DB: pool}
	if u := httpx.Getenv("METRIC_CHECK_DATABASE_URL"); u != "" { // business PG with gateway's role; unset = default-source metrics are not checked
		if svc.Sources.Default, err = sources.OpenPlatform(ctx, u); err != nil {
			fatal(log, "metric check db", err)
		}
	}
	if k := httpx.Getenv("SOURCE_ENC_KEYS"); k != "" {
		if svc.Sources.Box, err = secretbox.New("SOURCE_ENC_KEYS", k); err != nil {
			fatal(log, "sources", err)
		}
	}
	defer svc.Sources.Close()
	if u := httpx.Getenv("AUDIT_DATABASE_URL"); u != "" { // auditor role: the only one with SELECT on audit.*
		if svc.AuditDB, err = pgxpool.New(ctx, u); err != nil {
			fatal(log, "audit db", err)
		}
		defer svc.AuditDB.Close()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	svc.Routes(mux, auth.Require(verifier))
	svc.AdminRoutes(mux, auth.Require(verifier))
	if tok := httpx.Getenv("SCIM_TOKEN"); tok != "" { // IdP provisioning; authz is exposed to the IdP directly
		(&authz.SCIM{Svc: svc, Token: tok, Tenant: envOr("SCIM_TENANT", "t1"), Base: envOr("SCIM_BASE_URL", "http://localhost:20082/scim/v2")}).Routes(mux)
	}

	every, err := time.ParseDuration(envOr("METRIC_CHECK_EVERY", "24h")) // "0" turns the scheduled check off
	if err != nil {
		fatal(log, "METRIC_CHECK_EVERY", err)
	}
	if every > 0 {
		go svc.RunMetricChecks(ctx, every)
	}

	srv := &http.Server{Addr: envOr("ADDR", ":8080"), Handler: httpx.RequestID(otelx.Middleware("authz", mux)), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Info("listening", "service", "authz", "addr", srv.Addr, "version", version())
		if err := httpx.ListenAndServe(srv); err != nil && err != http.ErrServerClosed {
			fatal(log, "server", err)
		}
	}()
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

// retry keeps calling fn until it succeeds or the deadline passes (startup
// ordering: PG / Keycloak may still be booting).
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
