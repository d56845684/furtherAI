package archive

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// memStore behaves like an Object Lock bucket: no overwrites.
type memStore struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (s *memStore) Put(_ context.Context, key string, body []byte, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[key]; ok {
		return fmt.Errorf("%s: object exists (locked)", key)
	}
	s.m[key] = append([]byte(nil), body...)
	return nil
}
func (s *memStore) Get(_ context.Context, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.m[key]
	if !ok {
		return nil, ErrNotFound
	}
	return b, nil
}

// Export → idempotent re-run → chain to next day → Verify → tamper → Verify fails.
// Needs TEST_ARCHIVER_DATABASE_URL (archiver role) and TEST_ADMIN_DATABASE_URL
// (superuser, to back-date seed events into a day nothing else writes to).
func TestIntegrationArchive(t *testing.T) {
	arURL, adminURL := os.Getenv("TEST_ARCHIVER_DATABASE_URL"), os.Getenv("TEST_ADMIN_DATABASE_URL")
	if arURL == "" || adminURL == "" {
		t.Skip("TEST_ARCHIVER_DATABASE_URL / TEST_ADMIN_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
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

	// a random day in 2001–2009: unique per run, lands in the DEFAULT partition
	date := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, rand.IntN(3000))
	tenant := "t_arch_" + date.Format("20060102")
	for i := range 3 {
		if _, err := admin.Exec(ctx, `INSERT INTO audit.events (occurred_at, actor_id, actor_type, tenant_id, channel, category, action, outcome, service, service_version)
			VALUES ($1, 'service:test', 'service', $2, 'batch', 'system', 'test.seed', 'success', 'test', 'x')`, date.Add(time.Duration(i)*time.Hour), tenant); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	store := &memStore{m: map[string][]byte{}}
	a := &Archiver{DB: pool, Store: store, Prefix: "test", Retention: 7 * 365 * 24 * time.Hour, Version: "test", Log: slog.Default()}

	m, err := a.Export(ctx, date)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	if m.PrevManifest != nil || len(m.Files) != 2 || m.Files[0].Rows != 3 || *m.Files[0].IDMin > *m.Files[0].IDMax || m.Files[1].Rows != 0 {
		t.Fatalf("manifest: %+v", m)
	}
	if len(store.m) != 3 {
		t.Fatalf("objects: %d", len(store.m))
	}
	// data file really holds the 3 rows
	gz, _ := gzip.NewReader(bytes.NewReader(store.m[m.Files[0].Path]))
	raw, _ := io.ReadAll(gz)
	if n := strings.Count(string(raw), "\n"); n != 3 || !strings.Contains(string(raw), tenant) {
		t.Fatalf("jsonl lines=%d", n)
	}
	var n int
	var verified *time.Time
	if err := pool.QueryRow(ctx, `SELECT count(*), max(verified_at) FROM audit.archive_manifests WHERE archive_date = $1`, date).Scan(&n, &verified); err != nil || n != 2 || verified != nil {
		t.Fatalf("archive_manifests: n=%d verified=%v err=%v", n, verified, err)
	}

	// idempotent re-run: same content → no new objects, same manifest
	m2, err := a.Export(ctx, date)
	if err != nil || m2.ManifestSHA256 != m.ManifestSHA256 || len(store.m) != 3 {
		t.Fatalf("re-run: %v objects=%d", err, len(store.m))
	}

	// next day chains to this one
	next := date.AddDate(0, 0, 1)
	m3, err := a.Export(ctx, next)
	if err != nil || m3.PrevManifest == nil || m3.PrevManifest.SHA256 != m.ManifestSHA256 || m3.PrevManifest.Date != m.Date {
		t.Fatalf("chain: %+v %v", m3, err)
	}

	res, err := a.Verify(ctx, date.AddDate(0, 0, -1), next)
	if err != nil || res.CheckedDays != 2 || len(res.MissingDays) != 1 || len(res.Mismatches) != 0 {
		t.Fatalf("verify: %+v %v", res, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit.archive_manifests WHERE archive_date IN ($1, $2) AND verified_at IS NOT NULL`, date, next).Scan(&n); err != nil || n != 4 {
		t.Fatalf("verified_at: n=%d err=%v", n, err)
	}

	// tamper with the archived data → verify fails, export re-run refuses
	store.m[m.Files[0].Path] = append(store.m[m.Files[0].Path], 0)
	res, err = a.Verify(ctx, date, next)
	if err == nil || len(res.Mismatches) != 1 || !strings.Contains(res.Mismatches[0], "data sha mismatch") {
		t.Fatalf("tampered verify: %+v %v", res, err)
	}
	// tamper with the manifest itself → chain + self-hash both caught
	store.m[a.manifestKey(m.Date)] = bytes.Replace(store.m[a.manifestKey(m.Date)], []byte(`"schema_version":1`), []byte(`"schema_version":2`), 1)
	res, _ = a.Verify(ctx, date, next)
	if len(res.Mismatches) < 1 || !strings.Contains(res.Mismatches[0], "does not match content") {
		t.Fatalf("tampered manifest: %+v", res)
	}

	// both runs left audit events behind
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM audit.events WHERE service = 'archiver' AND action IN ('audit.archive','audit.verify') AND details->>'date' = $1 OR (service='archiver' AND details->>'range' LIKE $1 || '%')`, m.Date).Scan(&n); err != nil || n < 3 {
		t.Fatalf("archiver events: %d %v", n, err)
	}
}
