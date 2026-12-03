package ingest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/llm"
)

func TestACLFromKey(t *testing.T) {
	a, err := ACLFromKey("t1/dept/sales/policies/travel.md")
	if err != nil || a.Tenant != "t1" || a.Depts[0] != "sales" || len(a.Users) != 0 || a.Title != "travel.md" {
		t.Fatalf("%+v %v", a, err)
	}
	a, err = ACLFromKey("/t1/users/u_1/notes.txt")
	if err != nil || a.Users[0] != "u_1" || len(a.Depts) != 0 || a.Class != "internal" {
		t.Fatalf("%+v %v", a, err)
	}
	if a, _ = ACLFromKey("t1/dept/hr/Restricted/salary.xlsx"); a.Class != "restricted" {
		t.Fatalf("folder level: %+v", a)
	}
	if a, _ = ACLFromKey("t1/dept/hr/restricted.md"); a.Class != "internal" { // file name is not a folder
		t.Fatalf("file name treated as level: %+v", a)
	}
	for _, bad := range []string{"t1/sales/x.md", "t1/dept/x.md", "x.md", "t1/other/sales/x.md"} {
		if _, err := ACLFromKey(bad); !errors.Is(err, ErrBadKey) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestChunk(t *testing.T) {
	para := strings.Repeat("中文字詞 ", 60) // 300 runes
	text := strings.Join([]string{para, para, para, "短段落"}, "\n\n")
	chunks := Chunk(text, 700, 50)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if n := len([]rune(c)); n > 760 {
			t.Fatalf("chunk %d too long: %d runes", i, n)
		}
	}
	if !strings.Contains(chunks[len(chunks)-1], "短段落") {
		t.Fatal("tail lost")
	}
	if got := Chunk("", 100, 10); len(got) != 0 {
		t.Fatal("empty text should yield no chunks")
	}
	if got := Chunk(strings.Repeat("x", 250), 100, 10); len(got) != 3 {
		t.Fatalf("hard split: %d", len(got))
	}
}

type memStore map[string]struct {
	body, ct, etag string
}

func (m memStore) Get(_ context.Context, key string) (io.ReadCloser, ObjectMeta, error) {
	o, ok := m[key]
	if !ok {
		return nil, ObjectMeta{}, ErrNotFound
	}
	return io.NopCloser(bytes.NewReader([]byte(o.body))), ObjectMeta{ETag: o.etag, Size: int64(len(o.body)), ContentType: o.ct}, nil
}

func TestIntegrationIngest(t *testing.T) {
	url, adminURL := os.Getenv("TEST_INGEST_DATABASE_URL"), os.Getenv("TEST_ADMIN_DATABASE_URL")
	if url == "" || adminURL == "" {
		t.Skip("TEST_INGEST_DATABASE_URL / TEST_ADMIN_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(context.Background()) })

	run := httpx.NewUUID()[:8]
	tenant := "t_" + run
	key := tenant + "/dept/sales/travel-policy.md"
	store := memStore{
		key:                         {body: "# 出差報支規定\n\n高鐵可報支商務艙。\n\n" + strings.Repeat("每日住宿上限 3000 元。\n", 80), ct: "text/markdown", etag: "v1"},
		tenant + "/dept/hr/bin.pdf": {body: "%PDF-1.4 binary", ct: "application/pdf", etag: "p1"},
	}
	svc := &Service{DB: pool, Store: store, Embedder: llm.FakeEmbedder{D: 1024}, Audit: audit.Logger{Service: "ingest", Version: "test"}, Log: slog.Default()}
	t.Cleanup(func() {
		seed := audit.ForService("test", httpx.NewUUID())
		_ = audit.WithContext(context.Background(), admin, seed, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.document_acl WHERE tenant_id = $1`, tenant)
			_, _ = tx.Exec(context.Background(), `DELETE FROM kb.ingest_failures WHERE tenant_id = $1`, tenant)
			return nil
		})
	})

	docID, err := svc.Ingest(ctx, Event{Type: "upload", Key: key, Username: "alice"})
	if err != nil {
		t.Fatalf("ingest: %v", err)
	}
	var n int
	var depts []string
	if err := admin.QueryRow(ctx, `SELECT count(*), (SELECT allow_depts FROM authz.document_acl WHERE doc_id=$1) FROM kb.chunks WHERE doc_id = $1`, docID).Scan(&n, &depts); err != nil {
		t.Fatal(err)
	}
	if n < 2 || len(depts) != 1 || depts[0] != "sales" {
		t.Fatalf("chunks=%d depts=%v", n, depts)
	}

	// same etag → no re-index; new etag → re-index with new chunk count
	if id2, err := svc.Ingest(ctx, Event{Type: "upload", Key: key}); err != nil || id2 != docID {
		t.Fatalf("idempotent re-ingest: %s %v", id2, err)
	}
	o := store[key]
	o.body, o.etag = "短文件。", "v2"
	store[key] = o
	if _, err := svc.Ingest(ctx, Event{Type: "upload", Key: key}); err != nil {
		t.Fatal(err)
	}
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM kb.chunks WHERE doc_id = $1`, docID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("re-index chunks=%d err=%v", n, err)
	}

	// audit: chunk content redacted, embedding excluded
	var redacted string
	var hasEmb bool
	if err := admin.QueryRow(ctx, `SELECT new_row->>'content', new_row ? 'embedding' FROM audit.record_changes WHERE table_name='kb.chunks' AND new_row->>'doc_id'=$1 ORDER BY id DESC LIMIT 1`, docID).Scan(&redacted, &hasEmb); err != nil {
		t.Fatal(err)
	}
	if redacted != "***" || hasEmb {
		t.Fatalf("audit leak: content=%q embedding=%v", redacted, hasEmb)
	}

	// unsupported type → failure recorded, no acl row
	if err := svc.Handle(ctx, Event{Type: "upload", Key: tenant + "/dept/hr/bin.pdf"}); err == nil {
		t.Fatal("pdf should fail in P1")
	}
	var failures int
	_ = admin.QueryRow(ctx, `SELECT count(*) FROM kb.ingest_failures WHERE tenant_id=$1 AND resolved_at IS NULL`, tenant).Scan(&failures)
	if failures != 1 {
		t.Fatalf("failures=%d", failures)
	}

	// delete cascades
	if err := svc.Handle(ctx, Event{Type: "delete", Key: key}); err != nil {
		t.Fatal(err)
	}
	_ = admin.QueryRow(ctx, `SELECT count(*) FROM kb.chunks WHERE doc_id = $1`, docID).Scan(&n)
	if n != 0 {
		t.Fatalf("chunks after delete: %d", n)
	}
}
