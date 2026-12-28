// Command gateway is the tool gateway: the only service holding data
// credentials. main wires config → dependencies → server; logic is in
// internal/gateway.
package main

import (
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

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/gateway"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/ingest"
	"github.com/ikala/agent-platform/internal/llm"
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
	otelShutdown, err := otelx.Setup(ctx, "gateway", version())
	if err != nil {
		fatal(log, "otel", err)
	}
	defer func() { _ = otelShutdown(context.Background()) }()

	reg, err := tools.Load(envOr("TOOLS_PATH", "/etc/agent-platform/tools.yaml"))
	if err != nil {
		fatal(log, "tools.yaml", err)
	}

	db := mustPool(ctx, log, mustEnv("DATABASE_URL"))
	defer db.Close()
	biz := db
	if u := httpx.Getenv("BUSINESS_DATABASE_URL"); u != "" && u != httpx.Getenv("DATABASE_URL") {
		biz = mustPool(ctx, log, u)
		defer biz.Close()
	}

	providers, err := auth.ProvidersFromEnv()
	if err != nil {
		fatal(log, "oidc config", err)
	}
	var verifier *auth.MultiVerifier
	if err := retry(ctx, 120*time.Second, func() (err error) { verifier, err = auth.NewMultiVerifier(ctx, providers); return }); err != nil {
		fatal(log, "oidc discovery", err)
	}

	svc := &gateway.Service{
		DB: db, BizDB: biz, Tools: reg,
		Authz: gateway.NewAuthzClient(mustEnv("AUTHZ_URL")),
		Audit: audit.Logger{Service: "gateway", Version: version()},
	}
	svc.Register("query_orders", gateway.QueryOrders)
	svc.Register("refund_order", gateway.RefundOrder)
	// P63/P65: the data sources metrics run on — the business database, plus what
	// administrators added (authz.sources, connection strings sealed with SOURCE_ENC_KEYS)
	srcs := &sources.Manager{DB: db}
	if srcs.Default, err = sources.OpenPlatform(ctx, envOr("BUSINESS_DATABASE_URL", mustEnv("DATABASE_URL"))); err != nil {
		fatal(log, "business database", err)
	}
	if k := httpx.Getenv("SOURCE_ENC_KEYS"); k != "" {
		if srcs.Box, err = secretbox.New("SOURCE_ENC_KEYS", k); err != nil {
			fatal(log, "sources", err)
		}
	}
	defer srcs.Close()
	svc.Register("run_metric", gateway.RunMetric(db, srcs)) // definition from platform PG, runs on the metric's source
	dim, _ := strconv.Atoi(envOr("EMBED_DIM", "1024"))
	var emb llm.Embedder = llm.FakeEmbedder{D: dim}
	if envOr("LLM_PROVIDER", "litellm") == "litellm" {
		emb = llm.NewLiteLLMEmbedder(llm.Config{BaseURL: mustEnv("LITELLM_URL"), APIKey: httpx.Getenv("LITELLM_API_KEY"), Model: envOr("EMBED_MODEL", "embedding")}, dim)
	}
	if v := httpx.Getenv("SEARCH_LEX_WEIGHT"); v != "" { // hybrid retrieval knob; 0 = vectors only
		w, err := strconv.ParseFloat(v, 64)
		if err != nil || w < 0 {
			fatal(log, "SEARCH_LEX_WEIGHT", errors.New("must be a non-negative number"))
		}
		gateway.LexWeight = w
	}
	svc.RegisterPlatform("search_docs", gateway.SearchDocs(emb))
	svc.RegisterPlatform("search_terms", gateway.SearchTerms)
	sag := gateway.SAG{BaseURL: httpx.Getenv("LITELLM_URL"), APIKey: httpx.Getenv("LITELLM_API_KEY"), ScoreModel: envOr("SAG_SCORE_MODEL", "agent-fast"),
		Candidates: envInt(log, "SAG_CANDIDATES", 60), Seeds: envInt(log, "SAG_SEEDS", 6), Hops: envInt(log, "SAG_HOPS", 1), Terms: envInt(log, "SAG_TERMS", 12),
		JevURL: envOr("JEV_BASE_URL", "https://openrouter.ai/api/alpha/decisions"), JevKey: httpx.Getenv("OPENROUTER_API_KEY"), JevModel: envOr("JEV_MODEL", "typesafe/jev-1.13")}
	svc.RegisterPlatform("search_evidence", sag.SearchEvidence())
	if u := httpx.Getenv("SANDBOX_URL"); u != "" { // unset: run_python stays declared and answers 501
		svc.Register("run_python", gateway.RunPython(u))
	}
	if err := svc.Check(); err != nil {
		fatal(log, "tool registry", err)
	}
	h := &gateway.HTTP{Svc: svc, ServiceToken: httpx.Getenv("SERVICE_TOKEN")}
	if bucket := httpx.Getenv("S3_BUCKET"); bucket != "" {
		// presign with the endpoint browsers can reach (MinIO locally), not the in-cluster one
		s3c, err := ingest.NewS3Client(ctx, httpx.Getenv("S3_PUBLIC_ENDPOINT"))
		if err != nil {
			fatal(log, "s3", err)
		}
		h.Presign = s3Presigner{client: s3c, bucket: bucket}
	}
	if h.ServiceToken == "" && httpx.Getenv("TLS_CLIENT_CA_FILE") == "" {
		log.Warn("neither SERVICE_TOKEN nor mTLS (TLS_CLIENT_CA_FILE) set: bff context headers (channel/agent/chat) will be ignored")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h.Routes(mux, auth.Require(verifier))

	srv := &http.Server{Addr: envOr("ADDR", ":8080"), Handler: httpx.RequestID(otelx.Middleware("gateway", mux)), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Info("listening", "service", "gateway", "addr", srv.Addr, "version", version(), "tools", len(reg.List()))
		if err := httpx.ListenAndServe(srv); err != nil && err != http.ErrServerClosed {
			fatal(log, "server", err)
		}
	}()
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

type s3Presigner struct {
	client *s3.Client
	bucket string
}

func (p s3Presigner) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, time.Time, error) {
	return ingest.PresignGet(ctx, p.client, p.bucket, key, ttl)
}

func mustPool(ctx context.Context, log *slog.Logger, url string) *pgxpool.Pool {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		fatal(log, "db", err)
	}
	if err := retry(ctx, 60*time.Second, func() error { return pool.Ping(ctx) }); err != nil {
		fatal(log, "db ping", err)
	}
	return pool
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

// envInt reads a non-negative integer knob; a bad value stops the deployment.
func envInt(log *slog.Logger, name string, def int) int {
	v := httpx.Getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		fatal(log, name, errors.New("must be a non-negative integer"))
	}
	return n
}
