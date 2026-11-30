package archive

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Partition lifecycle: detach refused until every day of the month is
// verified, then detach, then drop only after the keep window.
func TestIntegrationPrune(t *testing.T) {
	arURL, adminURL := os.Getenv("TEST_ARCHIVER_DATABASE_URL"), os.Getenv("TEST_ADMIN_DATABASE_URL")
	if arURL == "" || adminURL == "" {
		t.Skip("TEST_ARCHIVER_DATABASE_URL / TEST_ADMIN_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, arURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(context.Background()) })

	// a month in 1980–1999 (the archive test uses 2001–2009); real partitions created as superuser
	var month time.Time
	for used := true; used; { // archive_manifests / partition_lifecycle are append-only: pick a month no run has touched
		month = time.Date(1980+rand.IntN(20), time.Month(1+rand.IntN(12)), 1, 0, 0, 0, 0, time.UTC)
		if err := admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM audit.partition_lifecycle WHERE month = $1) OR EXISTS (SELECT 1 FROM audit.archive_manifests WHERE archive_date >= $1 AND archive_date < $1 + interval '1 month')`, month).Scan(&used); err != nil {
			t.Fatal(err)
		}
	}
	ym := month.Format("200601")
	for _, tbl := range []string{"events", "record_changes"} {
		if _, err := admin.Exec(ctx, fmt.Sprintf(`CREATE TABLE audit.%s_%s PARTITION OF audit.%s FOR VALUES FROM ('%s') TO ('%s')`,
			tbl, ym, tbl, month.Format(time.DateOnly), month.AddDate(0, 1, 0).Format(time.DateOnly))); err != nil {
			t.Skipf("partition exists from an earlier run: %v", err)
		}
		if _, err := admin.Exec(ctx, fmt.Sprintf(`ALTER TABLE audit.%s_%s OWNER TO audit_owner`, tbl, ym)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := admin.Exec(ctx, `INSERT INTO audit.events (occurred_at, actor_id, actor_type, tenant_id, channel, category, action, outcome, service, service_version)
		VALUES ($1, 'service:test', 'service', 'platform', 'batch', 'system', 'test.seed', 'success', 'test', 'x')`, month.AddDate(0, 0, 10)); err != nil {
		t.Fatal(err)
	}

	a := &Archiver{DB: pool, Store: &memStore{m: map[string][]byte{}}, Prefix: "prune", Retention: time.Hour, Version: "test", Log: slog.Default()}
	minAge, keep := 13*30*24*time.Hour, 7*24*time.Hour

	// 1. nothing archived → refused, partition still attached, failed event
	res, err := a.Prune(ctx, minAge, keep)
	if err != nil || len(res.Detached) != 0 || res.Skipped["events_"+ym] == "" {
		t.Fatalf("prune before archive: %+v %v", res, err)
	}
	var attached bool
	_ = admin.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_inherits WHERE inhrelid = ('audit.events_' || $1)::regclass)`, ym).Scan(&attached)
	if !attached {
		t.Fatal("partition detached without verification")
	}

	// 2. archive + verify every day of the month, except one → still refused
	last := month.AddDate(0, 1, -1)
	for d := month; d.Before(last); d = d.AddDate(0, 0, 1) {
		if _, err := a.Export(ctx, d); err != nil {
			t.Fatalf("export %s: %v", d.Format(time.DateOnly), err)
		}
	}
	if _, err := a.Verify(ctx, month, last.AddDate(0, 0, -1)); err != nil {
		t.Fatal(err)
	}
	res, _ = a.Prune(ctx, minAge, keep)
	if len(res.Detached) != 0 {
		t.Fatalf("detached with one unverified day: %+v", res)
	}

	// 3. last day archived + verified → detached; rows no longer in the parent
	if _, err := a.Export(ctx, last); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Verify(ctx, last, last); err != nil {
		t.Fatal(err)
	}
	res, err = a.Prune(ctx, minAge, keep)
	if err != nil || len(res.Detached) != 2 || len(res.Dropped) != 0 {
		t.Fatalf("prune: %+v %v", res, err)
	}
	var n int
	_ = admin.QueryRow(ctx, `SELECT count(*) FROM audit.events WHERE occurred_at >= $1 AND occurred_at < $2`, month, month.AddDate(0, 1, 0)).Scan(&n)
	if n != 0 {
		t.Fatalf("rows still visible via parent after detach: %d", n)
	}
	_ = admin.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM audit.events_%s`, ym)).Scan(&n)
	if n != 1 {
		t.Fatalf("detached table lost rows: %d", n)
	}

	// 4. keep window not over → not dropped; keep=0 → dropped, lifecycle stamped
	res, _ = a.Prune(ctx, minAge, keep)
	if len(res.Dropped) != 0 {
		t.Fatalf("dropped inside keep window: %+v", res)
	}
	res, err = a.Prune(ctx, minAge, 0)
	if err != nil || len(res.Dropped) != 2 {
		t.Fatalf("drop: %+v %v", res, err)
	}
	var exists bool
	_ = admin.QueryRow(ctx, `SELECT to_regclass('audit.events_' || $1) IS NOT NULL`, ym).Scan(&exists)
	_ = admin.QueryRow(ctx, `SELECT count(*) FROM audit.partition_lifecycle WHERE month = $1 AND dropped_at IS NOT NULL`, month).Scan(&n)
	if exists || n != 2 {
		t.Fatalf("after drop: exists=%v lifecycle=%d", exists, n)
	}
	_ = admin.QueryRow(ctx, `SELECT count(*) FROM audit.events WHERE service='archiver' AND action IN ('audit.partition.detach','audit.partition.drop') AND resource_ids && ARRAY['events_' || $1::text]`, ym).Scan(&n)
	if n < 2 {
		t.Fatalf("lifecycle events: %d", n)
	}
}
