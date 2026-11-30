// Command archiver is the daily audit archive job (docs/07-operations §6):
//
//	archiver export [-date YYYY-MM-DD]   # default: yesterday (UTC)
//	archiver verify [-days N]            # default: last 8 days
//
// Run once per invocation (K8s CronJob / EventBridge; locally
// `docker compose run --rm archiver export`). Exit code 1 on any failure;
// the failure is also an audit.events row (audit.archive / audit.verify failed).
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/archive"
	"github.com/ikala/agent-platform/internal/ingest"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(log)
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: archiver export [-date YYYY-MM-DD] | verify [-days N] | prune [-min-age-months N] [-keep-days N]")
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()

	pool, err := pgxpool.New(ctx, mustEnv("DATABASE_URL"))
	if err != nil {
		fatal(log, "db", err)
	}
	defer pool.Close()
	client, err := ingest.NewS3Client(ctx, "") // same S3_* / AWS_* env as ingest
	if err != nil {
		fatal(log, "s3", err)
	}
	store := &archive.S3Store{Client: client, Bucket: envOr("ARCHIVE_BUCKET", "audit-archive")}
	switch m := envOr("ARCHIVE_OBJECT_LOCK", "COMPLIANCE"); m {
	case "COMPLIANCE":
		store.Lock = types.ObjectLockModeCompliance
	case "GOVERNANCE":
		store.Lock = types.ObjectLockModeGovernance
	case "off":
	default:
		fatal(log, "ARCHIVE_OBJECT_LOCK", fmt.Errorf("must be COMPLIANCE, GOVERNANCE or off, got %q", m))
	}
	if err := store.EnsureBucket(ctx); err != nil {
		fatal(log, "bucket", err)
	}
	years, _ := strconv.Atoi(envOr("ARCHIVE_RETENTION_YEARS", "7"))
	a := &archive.Archiver{DB: pool, Store: store, Prefix: envOr("ARCHIVE_PREFIX", envOr("ENV", "local")),
		Retention: time.Duration(years) * 365 * 24 * time.Hour, Version: version(), Log: log}

	today := time.Now().UTC().Truncate(24 * time.Hour)
	switch os.Args[1] {
	case "export":
		fs := flag.NewFlagSet("export", flag.ExitOnError)
		dateStr := fs.String("date", today.AddDate(0, 0, -1).Format(time.DateOnly), "UTC day to archive")
		_ = fs.Parse(os.Args[2:])
		date, err := time.Parse(time.DateOnly, *dateStr)
		if err != nil {
			fatal(log, "date", err)
		}
		if !date.Before(today) {
			fatal(log, "date", fmt.Errorf("%s is not a completed UTC day", *dateStr))
		}
		m, err := a.Export(ctx, date)
		if err != nil {
			fatal(log, "export", err)
		}
		log.Info("export ok", "date", m.Date, "manifest_sha256", m.ManifestSHA256, "rows_events", m.Files[0].Rows, "rows_changes", m.Files[1].Rows)
	case "verify":
		fs := flag.NewFlagSet("verify", flag.ExitOnError)
		days := fs.Int("days", 8, "verify the last N completed days")
		_ = fs.Parse(os.Args[2:])
		res, err := a.Verify(ctx, today.AddDate(0, 0, -*days), today.AddDate(0, 0, -1))
		log.Info("verify", "checked_days", res.CheckedDays, "missing_days", res.MissingDays, "mismatches", res.Mismatches)
		if err != nil {
			fatal(log, "verify", err)
		}
	case "prune":
		fs := flag.NewFlagSet("prune", flag.ExitOnError)
		minAge := fs.Int("min-age-months", 13, "detach month partitions older than this, if every day is verified")
		keep := fs.Int("keep-days", 7, "drop partitions detached more than this many days ago")
		_ = fs.Parse(os.Args[2:])
		res, err := a.Prune(ctx, time.Duration(*minAge)*30*24*time.Hour, time.Duration(*keep)*24*time.Hour)
		if err != nil {
			fatal(log, "prune", err)
		}
		if len(res.Skipped) > 0 {
			os.Exit(1) // a partition past its hot retention is still not fully verified → alert
		}
	default:
		fatal(log, "usage", fmt.Errorf("unknown subcommand %q (export | verify | prune)", os.Args[1]))
	}
}

func version() string {
	if v := os.Getenv("SERVICE_VERSION"); v != "" {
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
	v := os.Getenv(k)
	if v == "" {
		slog.Error("missing required env", "key", k)
		os.Exit(2)
	}
	return v
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
