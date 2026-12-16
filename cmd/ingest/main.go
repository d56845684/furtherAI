// Command ingest receives SFTPGo events and indexes documents into pgvector.
package main

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/adk/v2/model"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/ingest"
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
	otelShutdown, err := otelx.Setup(ctx, "ingest", version())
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

	s3c, err := ingest.NewS3Client(ctx, "")
	if err != nil {
		fatal(log, "s3", err)
	}
	dim, _ := strconv.Atoi(envOr("EMBED_DIM", "1024"))
	var emb llm.Embedder = llm.FakeEmbedder{D: dim}
	var m model.LLM = llm.Fake{}
	if envOr("LLM_PROVIDER", "litellm") == "litellm" {
		cfg := llm.Config{BaseURL: mustEnv("LITELLM_URL"), APIKey: httpx.Getenv("LITELLM_API_KEY")}
		cfg.Model = envOr("EMBED_MODEL", "embedding")
		emb = llm.NewLiteLLMEmbedder(cfg, dim)
		cfg.Model = envOr("LLM_MODEL", "agent-default")
		m = llm.NewLiteLLM(cfg)
	}

	svc := &ingest.Service{
		DB: pool, Store: &ingest.S3Store{Client: s3c, Bucket: mustEnv("S3_BUCKET")},
		Embedder: emb, LLM: m, Audit: audit.Logger{Service: "ingest", Version: version()}, Log: log,
	}
	h := &ingest.HTTP{Svc: svc, Token: mustEnv("INGEST_TOKEN")}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h.Routes(mux)

	srv := &http.Server{Addr: envOr("ADDR", ":8080"), Handler: httpx.RequestID(otelx.Middleware("ingest", mux)), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Info("listening", "service", "ingest", "addr", srv.Addr, "version", version(), "embedder", emb.Dim())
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
