// Package ingest turns uploaded documents into RLS-protected chunks: SFTPGo
// event → fetch object from S3 → extract text → chunk → embed → write
// authz.document_acl (ACL derived from the folder convention on first sight)
// + kb.chunks in one transaction (DESIGN §7).
package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
	"google.golang.org/adk/v2/model"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/dlp"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/llm"
)

// ACL is what the folder convention says about a key:
//
//	{tenant}/dept/{dept_id}/...  → allow_depts = [dept_id]
//	{tenant}/users/{sub}/...     → allow_users = [sub]
//
// A folder named public / confidential / restricted anywhere below that sets
// the initial classification (P17); otherwise internal. Admin edits win later.
type ACL struct {
	Tenant string
	Depts  []string
	Users  []string
	Title  string
	Class  string
}

var ErrBadKey = errors.New("key does not follow {tenant}/dept/{dept}/... or {tenant}/users/{sub}/...")

func ACLFromKey(key string) (ACL, error) {
	parts := strings.Split(strings.Trim(key, "/"), "/")
	if len(parts) < 4 || parts[0] == "" || parts[2] == "" {
		return ACL{}, ErrBadKey
	}
	a := ACL{Tenant: parts[0], Title: parts[len(parts)-1], Depts: []string{}, Users: []string{}, Class: dlp.Internal} // non-nil: columns are NOT NULL
	for _, seg := range parts[3 : len(parts)-1] {
		if l := strings.ToLower(seg); dlp.ValidLevel(l) {
			a.Class = l
		}
	}
	switch parts[1] {
	case "dept":
		a.Depts = []string{parts[2]}
	case "users":
		a.Users = []string{parts[2]}
	default:
		return ACL{}, ErrBadKey
	}
	return a, nil
}

// Chunk splits text into ~size-rune pieces on paragraph/line boundaries with
// `overlap` runes carried over. ponytail: no sentence model; tune later.
func Chunk(text string, size, overlap int) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var out []string
	var cur strings.Builder
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		tail := lastRunes(cur.String(), overlap)
		cur.Reset()
		cur.WriteString(tail)
	}
	for _, para := range strings.Split(text, "\n") {
		para = strings.TrimRight(para, " \t")
		for utf8.RuneCountInString(para) > size { // very long line: hard split
			r := []rune(para)
			cur.WriteString(string(r[:size]))
			flush()
			para = string(r[size:])
		}
		if utf8.RuneCountInString(cur.String())+utf8.RuneCountInString(para)+1 > size && cur.Len() > 0 {
			flush()
		}
		cur.WriteString(para)
		cur.WriteByte('\n')
	}
	if s := strings.TrimSpace(cur.String()); s != "" && (len(out) == 0 || s != strings.TrimSpace(out[len(out)-1])) {
		out = append(out, s)
	}
	return out
}

func lastRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[len(r)-n:])
}

// ObjectStore is the slice of S3 ingest needs.
type ObjectStore interface {
	Get(ctx context.Context, key string) (io.ReadCloser, ObjectMeta, error)
}

type ObjectMeta struct {
	ETag        string
	Size        int64
	ContentType string
}

var ErrNotFound = errors.New("object not found")

// Event is the normalised SFTPGo filesystem event.
type Event struct {
	Type      string          `json:"event"` // upload | delete | rename
	Key       string          `json:"key"`   // object key (SFTPGo FsPath)
	TargetKey string          `json:"target_key,omitempty"`
	Username  string          `json:"username,omitempty"`
	Size      int64           `json:"size,omitempty"`
	Raw       json.RawMessage `json:"-"`
}

type Service struct {
	DB       *pgxpool.Pool // ingest_svc
	Store    ObjectStore
	Embedder llm.Embedder
	LLM      model.LLM // optional: label suggestions (nil = off)
	Audit    audit.Logger
	Log      *slog.Logger

	ChunkSize, Overlap int
}

func (s *Service) chunkParams() (int, int) {
	size, ov := s.ChunkSize, s.Overlap
	if size <= 0 {
		size = 800
	}
	if ov < 0 || ov >= size {
		ov = 100
	}
	return size, ov
}

func (s *Service) auditCtx(ev Event) audit.Context {
	ac := audit.ForService("ingest", httpx.NewUUID())
	ac.Channel = audit.ChannelSFTP
	if a, err := ACLFromKey(ev.Key); err == nil {
		ac.TenantID = a.Tenant
	}
	return ac
}

// Handle routes one event and records failures in kb.ingest_failures.
func (s *Service) Handle(ctx context.Context, ev Event) error {
	var err error
	switch ev.Type {
	case "upload":
		_, err = s.Ingest(ctx, ev)
	case "delete":
		err = s.Delete(ctx, ev.Key, ev)
	case "rename":
		if err = s.Delete(ctx, ev.Key, ev); err == nil && ev.TargetKey != "" {
			_, err = s.Ingest(ctx, Event{Type: "upload", Key: ev.TargetKey, Username: ev.Username, Raw: ev.Raw})
		}
	default:
		err = fmt.Errorf("unknown event type %q", ev.Type)
	}
	if err != nil {
		s.recordFailure(ctx, ev, err)
	}
	return err
}

// Ingest (re)indexes one object. Idempotent on (s3_key, etag).
func (s *Service) Ingest(ctx context.Context, ev Event) (docID string, err error) {
	key := ev.Key
	acl, err := ACLFromKey(key)
	if err != nil {
		return "", err
	}
	rc, meta, err := s.Store.Get(ctx, key)
	if err != nil {
		return "", fmt.Errorf("get %s: %w", key, err)
	}
	defer rc.Close()

	ac := s.auditCtx(ev)
	// skip unchanged
	var existing string
	var existingEtag *string
	_ = s.DB.QueryRow(ctx, `SELECT doc_id::text, etag FROM authz.document_acl WHERE s3_key = $1`, key).Scan(&existing, &existingEtag)
	if existing != "" && existingEtag != nil && *existingEtag == meta.ETag && meta.ETag != "" {
		s.Log.Info("ingest: unchanged, skipping", "key", key, "etag", meta.ETag)
		return existing, nil
	}

	text, err := Extract(meta.ContentType, key, rc)
	if err != nil {
		return "", err
	}
	size, ov := s.chunkParams()
	chunks := Chunk(text, size, ov)
	if len(chunks) == 0 {
		return "", errors.New("document has no text")
	}
	vecs, err := s.Embedder.Embed(ctx, chunks)
	if err != nil {
		return "", fmt.Errorf("embed: %w", err)
	}

	err = audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		// ACL only on first sight; later edits in the admin UI win (DESIGN §7)
		if err := tx.QueryRow(ctx, `
			INSERT INTO authz.document_acl (tenant_id, s3_key, title, allow_depts, allow_users, etag, size_bytes, content_type, ingested_at, classification)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, clock_timestamp(), $9)
			ON CONFLICT (s3_key) DO UPDATE
			   SET etag = EXCLUDED.etag, size_bytes = EXCLUDED.size_bytes, content_type = EXCLUDED.content_type,
			       ingested_at = EXCLUDED.ingested_at, title = coalesce(authz.document_acl.title, EXCLUDED.title)
			RETURNING doc_id::text`,
			acl.Tenant, key, acl.Title, acl.Depts, acl.Users, nullIfEmpty(meta.ETag), meta.Size, nullIfEmpty(meta.ContentType), acl.Class,
		).Scan(&docID); err != nil {
			return fmt.Errorf("document_acl: %w", err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM kb.chunks WHERE doc_id = $1`, docID); err != nil {
			return err
		}
		for i, c := range chunks {
			if _, err := tx.Exec(ctx, `INSERT INTO kb.chunks (doc_id, tenant_id, seq, content, embedding) VALUES ($1, $2, $3, $4, $5::vector)`,
				docID, acl.Tenant, i, c, pgvector.NewVector(vecs[i])); err != nil {
				return fmt.Errorf("chunk %d: %w", i, err)
			}
		}
		s.suggestLabels(ctx, tx, docID, acl.Tenant, acl.Title, text)
		_, err := s.Audit.Log(ctx, tx, audit.Event{
			Category: audit.CategoryChange, Action: "document.ingest", Outcome: audit.OutcomeSuccess,
			ResourceType: "document", ResourceIDs: []string{docID}, TenantID: acl.Tenant,
			Details: map[string]any{"s3_key": key, "chunks": len(chunks), "bytes": meta.Size, "content_type": meta.ContentType, "uploaded_by": ev.Username},
		})
		return err
	})
	if err != nil {
		return "", err
	}
	s.Log.Info("ingested", "key", key, "doc_id", docID, "chunks", len(chunks))
	return docID, nil
}

// Delete removes the document (chunks cascade). Missing is not an error.
func (s *Service) Delete(ctx context.Context, key string, ev Event) error {
	ac := s.auditCtx(Event{Key: key})
	return audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		var docID, tenant string
		err := tx.QueryRow(ctx, `DELETE FROM authz.document_acl WHERE s3_key = $1 RETURNING doc_id::text, tenant_id`, key).Scan(&docID, &tenant)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = s.Audit.Log(ctx, tx, audit.Event{
			Category: audit.CategoryChange, Action: "document.delete", Outcome: audit.OutcomeSuccess,
			ResourceType: "document", ResourceIDs: []string{docID}, TenantID: tenant,
			Details: map[string]any{"s3_key": key, "deleted_by": ev.Username},
		})
		return err
	})
}

func (s *Service) recordFailure(ctx context.Context, ev Event, cause error) {
	ac := s.auditCtx(ev)
	raw := ev.Raw
	if raw == nil {
		raw, _ = json.Marshal(ev)
	}
	err := audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO kb.ingest_failures (tenant_id, s3_key, event_type, payload, error) VALUES (nullif($1,''), $2, $3, $4::jsonb, $5)`,
			ac.TenantID, ev.Key, normaliseType(ev.Type), string(raw), truncate(cause.Error(), 2000))
		if err != nil {
			return err
		}
		_, err = s.Audit.Log(ctx, tx, audit.Event{
			Category: audit.CategoryChange, Action: "document.ingest", Outcome: audit.OutcomeFailed, ReasonCode: "ingest.failed",
			ResourceType: "document", TenantID: nvl(ac.TenantID, "unknown"), Details: map[string]any{"s3_key": ev.Key, "error": truncate(cause.Error(), 300)},
		})
		return err
	})
	if err != nil {
		s.Log.Error("ingest: could not record failure", "key", ev.Key, "err", err, "cause", cause)
	} else {
		s.Log.Warn("ingest failed", "key", ev.Key, "err", cause)
	}
}

// Retry re-runs a recorded failure and marks it resolved on success.
func (s *Service) Retry(ctx context.Context, id int64) error {
	var ev Event
	var raw []byte
	err := s.DB.QueryRow(ctx, `SELECT s3_key, event_type, payload FROM kb.ingest_failures WHERE id = $1 AND resolved_at IS NULL`, id).Scan(&ev.Key, &ev.Type, &raw)
	if err != nil {
		return err
	}
	ev.Raw = raw
	ac := s.auditCtx(ev)
	if err := s.Handle(ctx, ev); err != nil {
		_ = audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE kb.ingest_failures SET attempts = attempts + 1, last_attempt_at = clock_timestamp(), error = $2 WHERE id = $1`, id, truncate(err.Error(), 2000))
			return err
		})
		return err
	}
	return audit.WithContext(ctx, s.DB, ac, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE kb.ingest_failures SET resolved_at = clock_timestamp(), resolved_by = $2 WHERE id = $1`, id, ac.ActorID)
		return err
	})
}

func normaliseType(t string) string {
	switch t {
	case "upload", "delete", "rename":
		return t
	}
	return "upload"
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nvl(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

var _ = time.Now
