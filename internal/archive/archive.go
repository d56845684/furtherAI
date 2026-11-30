// Package archive is the daily audit archive job (DESIGN §12.6, docs/05-audit-trail §8.2):
// one UTC day of audit.events and audit.record_changes → jsonl.gz in S3 with
// Object Lock, plus a manifest whose SHA-256 chains to the previous day's.
// Everything is recomputed from bytes read back from S3 — object metadata is
// never trusted.
package archive

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/httpx"
)

var ErrNotFound = errors.New("object not found")

// Store is the archive bucket. Put must refuse to overwrite (Object Lock);
// Get returns ErrNotFound for missing keys.
type Store interface {
	Put(ctx context.Context, key string, body []byte, retainUntil time.Time) error
	Get(ctx context.Context, key string) ([]byte, error)
}

var tables = []string{"events", "record_changes"}

type Archiver struct {
	DB        *pgxpool.Pool // archiver role
	Store     Store
	Prefix    string        // e.g. "prod" → prod/data/events/2026-11-24.jsonl.gz
	Retention time.Duration // Object Lock retain-until = date + Retention
	Version   string
	Log       *slog.Logger
}

type FileEntry struct {
	Path   string `json:"path"`
	Table  string `json:"table"`
	Rows   int64  `json:"rows"`
	IDMin  *int64 `json:"id_min"`
	IDMax  *int64 `json:"id_max"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type PrevRef struct {
	Date   string `json:"date"`
	SHA256 string `json:"sha256"`
}

// Manifest is manifest/{date}.json. ManifestSHA256 = sha256 of this struct
// marshalled with ManifestSHA256 empty (Go field order, no whitespace).
type Manifest struct {
	SchemaVersion   int         `json:"schema_version"`
	Date            string      `json:"date"`
	GeneratedAt     time.Time   `json:"generated_at"`
	ArchiverVersion string      `json:"archiver_version"`
	Files           []FileEntry `json:"files"`
	PrevManifest    *PrevRef    `json:"prev_manifest"`
	ManifestSHA256  string      `json:"manifest_sha256,omitempty"`
}

func (m Manifest) sum() string {
	m.ManifestSHA256 = ""
	b, _ := json.Marshal(m)
	return sha(b)
}

func sha(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func day(t time.Time) string { return t.UTC().Format(time.DateOnly) }

func (a *Archiver) key(parts ...string) string {
	k := a.Prefix
	for _, p := range parts {
		k += "/" + p
	}
	return k
}
func (a *Archiver) dataKey(table, date string) string { return a.key("data", table, date+".jsonl.gz") }
func (a *Archiver) manifestKey(date string) string    { return a.key("manifest", date+".json") }

// export dumps one table for [date, date+1) ordered by id as gzip'd JSON lines.
// ponytail: whole file in memory; stream to a temp file + multipart upload
// when a single day passes ~1GB.
func (a *Archiver) export(ctx context.Context, table string, date time.Time) (FileEntry, []byte, error) {
	fe := FileEntry{Table: "audit." + table, Path: a.dataKey(table, day(date))}
	rows, err := a.DB.Query(ctx, fmt.Sprintf(`SELECT id, to_jsonb(t) FROM audit.%s t WHERE occurred_at >= $1 AND occurred_at < $2 ORDER BY id`, table), date, date.Add(24*time.Hour))
	if err != nil {
		return fe, nil, err
	}
	defer rows.Close()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf) // no name/mtime → deterministic bytes for identical rows
	for rows.Next() {
		var id int64
		var raw json.RawMessage
		if err := rows.Scan(&id, &raw); err != nil {
			return fe, nil, err
		}
		if fe.Rows == 0 {
			fe.IDMin = &id
		}
		idCopy := id
		fe.IDMax = &idCopy
		fe.Rows++
		gz.Write(raw)
		gz.Write([]byte{'\n'})
	}
	if err := rows.Err(); err != nil {
		return fe, nil, err
	}
	if err := gz.Close(); err != nil {
		return fe, nil, err
	}
	fe.SHA256, fe.Bytes = sha(buf.Bytes()), int64(buf.Len())
	return fe, buf.Bytes(), nil
}

// readManifest fetches and re-verifies a stored manifest (its own hash).
func (a *Archiver) readManifest(ctx context.Context, date string) (*Manifest, error) {
	b, err := a.Store.Get(ctx, a.manifestKey(date))
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("manifest %s: %w", date, err)
	}
	if m.sum() != m.ManifestSHA256 {
		return nil, fmt.Errorf("manifest %s: stored manifest_sha256 does not match content", date)
	}
	return &m, nil
}

// Export archives one UTC day. Idempotent: if the day is already in
// audit.archive_manifests the export is recomputed and must match byte for
// byte; a difference means the database or the archive changed → error.
func (a *Archiver) Export(ctx context.Context, date time.Time) (*Manifest, error) {
	date = time.Date(date.UTC().Year(), date.UTC().Month(), date.UTC().Day(), 0, 0, 0, 0, time.UTC)
	m, err := a.doExport(ctx, date)
	outcome, details := audit.OutcomeSuccess, map[string]any{"date": day(date)}
	if err != nil {
		outcome, details["error"] = audit.OutcomeFailed, err.Error()
	} else {
		details["files"], details["manifest_sha256"] = m.Files, m.ManifestSHA256
		if m.PrevManifest != nil {
			details["prev_manifest_sha256"] = m.PrevManifest.SHA256
		}
	}
	if lerr := a.event(ctx, "audit.archive", outcome, details); lerr != nil {
		a.Log.Error("audit.archive event", "err", lerr)
	}
	return m, err
}

func (a *Archiver) doExport(ctx context.Context, date time.Time) (*Manifest, error) {
	d := day(date)
	m := &Manifest{SchemaVersion: 1, Date: d, GeneratedAt: time.Now().UTC(), ArchiverVersion: a.Version}
	bodies := map[string][]byte{}
	for _, t := range tables {
		fe, body, err := a.export(ctx, t, date)
		if err != nil {
			return nil, fmt.Errorf("export %s: %w", t, err)
		}
		m.Files = append(m.Files, fe)
		bodies[fe.Path] = body
	}

	// already archived? then only verify we still agree
	existing, err := a.manifestRows(ctx, d)
	if err != nil {
		return nil, err
	}
	if len(existing) > 0 {
		stored, err := a.readManifest(ctx, d)
		if err != nil {
			return nil, fmt.Errorf("day %s is in archive_manifests but S3 manifest unreadable: %w", d, err)
		}
		for _, fe := range m.Files {
			if existing[fe.Table] != fe.SHA256 || stored.file(fe.Table) != fe.SHA256 {
				return nil, fmt.Errorf("day %s already archived with different content for %s (db=%s s3=%s now=%s)", d, fe.Table, existing[fe.Table], stored.file(fe.Table), fe.SHA256)
			}
		}
		a.Log.Info("already archived, verified", "date", d)
		return stored, nil
	}

	// previous day's manifest → chain
	prevDay := day(date.AddDate(0, 0, -1))
	prevRows, err := a.manifestRows(ctx, prevDay)
	if err != nil {
		return nil, err
	}
	prev, err := a.readManifest(ctx, prevDay)
	switch {
	case errors.Is(err, ErrNotFound) && len(prevRows) == 0:
		// chain start (first run) — or a gap; gaps are caught by Verify
	case errors.Is(err, ErrNotFound):
		return nil, fmt.Errorf("previous day %s is in archive_manifests but missing from S3", prevDay)
	case err != nil:
		return nil, err
	default:
		m.PrevManifest = &PrevRef{Date: prevDay, SHA256: prev.ManifestSHA256}
	}
	m.ManifestSHA256 = m.sum()

	retain := date.Add(a.Retention)
	for _, fe := range m.Files {
		if err := a.Store.Put(ctx, fe.Path, bodies[fe.Path], retain); err != nil {
			return nil, fmt.Errorf("put %s: %w", fe.Path, err)
		}
	}
	mb, _ := json.Marshal(m)
	if err := a.Store.Put(ctx, a.manifestKey(d), mb, retain); err != nil {
		return nil, fmt.Errorf("put manifest: %w", err)
	}

	// read back and recompute before recording anything
	for _, fe := range m.Files {
		b, err := a.Store.Get(ctx, fe.Path)
		if err != nil || sha(b) != fe.SHA256 {
			return nil, fmt.Errorf("read-back %s: sha mismatch or error %v", fe.Path, err)
		}
	}
	if back, err := a.readManifest(ctx, d); err != nil || back.ManifestSHA256 != m.ManifestSHA256 {
		return nil, fmt.Errorf("read-back manifest: %v", err)
	}

	err = audit.WithContext(ctx, a.DB, a.auditCtx(), func(tx pgx.Tx) error {
		for _, fe := range m.Files {
			var prevSHA *string
			if m.PrevManifest != nil {
				prevSHA = &m.PrevManifest.SHA256
			}
			if _, err := tx.Exec(ctx, `INSERT INTO audit.archive_manifests
				(table_name, archive_date, partition_name, s3_key, file_sha256, row_count, id_min, id_max, prev_sha256, manifest_sha256)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
				fe.Table[len("audit."):], date, fe.Table[len("audit."):]+"_"+date.Format("200601"), fe.Path, fe.SHA256, fe.Rows, fe.IDMin, fe.IDMax, prevSHA, m.ManifestSHA256); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("record manifest: %w", err)
	}
	a.Log.Info("archived", "date", d, "manifest_sha256", m.ManifestSHA256, "files", len(m.Files))
	return m, nil
}

func (m *Manifest) file(table string) string {
	for _, f := range m.Files {
		if f.Table == table {
			return f.SHA256
		}
	}
	return ""
}

// manifestRows returns table → file_sha256 recorded in PG for a day.
func (a *Archiver) manifestRows(ctx context.Context, date string) (map[string]string, error) {
	rows, err := a.DB.Query(ctx, `SELECT 'audit.' || table_name, file_sha256 FROM audit.archive_manifests WHERE archive_date = $1::date`, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var t, s string
		if err := rows.Scan(&t, &s); err != nil {
			return nil, err
		}
		out[t] = s
	}
	return out, rows.Err()
}

type VerifyResult struct {
	From        string   `json:"from"`
	To          string   `json:"to"`
	CheckedDays int      `json:"checked_days"`
	MissingDays []string `json:"missing_days,omitempty"`
	Mismatches  []string `json:"mismatches,omitempty"`
}

// Verify re-reads manifests and data files for every day in [from, to],
// recomputes every hash, checks the prev-manifest chain and the PG rows, and
// stamps verified_at. Days without a manifest in either PG or S3 are reported
// as missing (a gap), not as a mismatch.
// ponytail: does not re-export hot PG rows for a row-level diff (§6.2 step 2);
// Export's idempotent re-run on a past day gives the same signal on demand.
func (a *Archiver) Verify(ctx context.Context, from, to time.Time) (*VerifyResult, error) {
	res := &VerifyResult{From: day(from), To: day(to)}
	var prevSHA string
	var prevDate string
	for d := from; !d.After(to); d = d.AddDate(0, 0, 1) {
		ds := day(d)
		pgRows, err := a.manifestRows(ctx, ds)
		if err != nil {
			return res, err
		}
		m, err := a.readManifest(ctx, ds)
		switch {
		case errors.Is(err, ErrNotFound) && len(pgRows) == 0:
			res.MissingDays = append(res.MissingDays, ds)
			prevSHA, prevDate = "", ""
			continue
		case errors.Is(err, ErrNotFound):
			res.Mismatches = append(res.Mismatches, ds+": in PG but missing from S3")
			continue
		case err != nil:
			res.Mismatches = append(res.Mismatches, ds+": "+err.Error())
			continue
		}
		res.CheckedDays++
		if prevSHA != "" && (m.PrevManifest == nil || m.PrevManifest.SHA256 != prevSHA || m.PrevManifest.Date != prevDate) {
			res.Mismatches = append(res.Mismatches, ds+": prev_manifest chain broken")
		}
		ok := true
		for _, fe := range m.Files {
			b, err := a.Store.Get(ctx, fe.Path)
			if err != nil || sha(b) != fe.SHA256 {
				res.Mismatches = append(res.Mismatches, fmt.Sprintf("%s: %s data sha mismatch", ds, fe.Table))
				ok = false
			}
			if pgRows[fe.Table] != fe.SHA256 {
				res.Mismatches = append(res.Mismatches, fmt.Sprintf("%s: %s PG archive_manifests disagrees with S3 manifest", ds, fe.Table))
				ok = false
			}
		}
		if ok {
			if _, err := a.DB.Exec(ctx, `UPDATE audit.archive_manifests SET verified_at = now() WHERE archive_date = $1::date`, ds); err != nil {
				return res, err
			}
		}
		prevSHA, prevDate = m.ManifestSHA256, ds
	}
	outcome := audit.OutcomeSuccess
	var err error
	if len(res.Mismatches) > 0 {
		outcome, err = audit.OutcomeFailed, fmt.Errorf("archive verification failed: %v", res.Mismatches)
	}
	details := map[string]any{"range": res.From + ".." + res.To, "checked_days": res.CheckedDays, "mismatches": res.Mismatches, "missing_days": res.MissingDays}
	if lerr := a.event(ctx, "audit.verify", outcome, details); lerr != nil {
		a.Log.Error("audit.verify event", "err", lerr)
	}
	return res, err
}

type PruneResult struct {
	Detached []string          `json:"detached"`
	Skipped  map[string]string `json:"skipped"` // partition → reason (not verified, too young, …)
	Dropped  []string          `json:"dropped"`
}

// Prune is the monthly partition lifecycle (docs/07-operations §6.3): detach
// every month partition older than minAge whose every day has a verified
// archive (audit.detach_partition enforces it), then drop partitions detached
// more than keep ago. One transaction per partition so a refusal on one does
// not block the rest; every decision is an audit event.
func (a *Archiver) Prune(ctx context.Context, minAge, keep time.Duration) (*PruneResult, error) {
	res := &PruneResult{Skipped: map[string]string{}}
	rows, err := a.DB.Query(ctx, `
		SELECT p.relname, parent.relname
		  FROM pg_inherits i
		  JOIN pg_class p ON p.oid = i.inhrelid
		  JOIN pg_class parent ON parent.oid = i.inhparent
		  JOIN pg_namespace n ON n.oid = parent.relnamespace
		 WHERE n.nspname = 'audit' AND parent.relname IN ('events','record_changes') AND p.relname ~ '_[0-9]{6}$'
		 ORDER BY 1`)
	if err != nil {
		return res, err
	}
	type part struct{ name, table string }
	var parts []part
	for rows.Next() {
		var p part
		if err := rows.Scan(&p.name, &p.table); err != nil {
			return res, err
		}
		parts = append(parts, p)
	}
	rows.Close()
	for _, p := range parts {
		month, err := time.Parse("200601", p.name[len(p.name)-6:])
		if err != nil {
			continue
		}
		if month.AddDate(0, 1, 0).After(time.Now().Add(-minAge)) {
			continue // hot; not even worth an event
		}
		err = audit.WithContext(ctx, a.DB, a.auditCtx(), func(tx pgx.Tx) error {
			var name string
			if err := tx.QueryRow(ctx, `SELECT audit.detach_partition($1, $2::date, $3::interval)`, p.table, month, pgInterval(minAge)).Scan(&name); err != nil {
				return err
			}
			_, err := audit.Logger{Service: "archiver", Version: a.Version}.Log(ctx, tx, audit.Event{
				Category: audit.CategorySystem, Action: "audit.partition.detach", Outcome: audit.OutcomeSuccess,
				TenantID: "platform", ResourceType: "partition", ResourceIDs: []string{name}, Details: map[string]any{"partition": name, "month": month.Format("2006-01")},
			})
			return err
		})
		if err != nil {
			res.Skipped[p.name] = err.Error()
			_ = a.event(ctx, "audit.partition.detach", audit.OutcomeFailed, map[string]any{"partition": p.name, "error": err.Error()})
			continue
		}
		res.Detached = append(res.Detached, p.name)
	}
	err = audit.WithContext(ctx, a.DB, a.auditCtx(), func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT audit.drop_detached($1::interval)`, pgInterval(keep))
		if err != nil {
			return err
		}
		res.Dropped, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(res.Dropped) == 0 {
			return err
		}
		_, err = audit.Logger{Service: "archiver", Version: a.Version}.Log(ctx, tx, audit.Event{
			Category: audit.CategorySystem, Action: "audit.partition.drop", Outcome: audit.OutcomeSuccess,
			TenantID: "platform", ResourceType: "partition", ResourceIDs: res.Dropped, Details: map[string]any{"partitions": res.Dropped},
		})
		return err
	})
	a.Log.Info("prune", "detached", res.Detached, "dropped", res.Dropped, "skipped", res.Skipped)
	return res, err
}

func pgInterval(d time.Duration) string { return fmt.Sprintf("%d seconds", int64(d.Seconds())) }

func (a *Archiver) auditCtx() audit.Context { return audit.ForService("archiver", httpx.NewUUID()) }

func (a *Archiver) event(ctx context.Context, action, outcome string, details map[string]any) error {
	return audit.WithContext(ctx, a.DB, a.auditCtx(), func(tx pgx.Tx) error {
		reason := ""
		if outcome == audit.OutcomeFailed {
			reason = map[string]string{"audit.archive": "archive.failed", "audit.verify": "archive.hash_mismatch"}[action]
		}
		_, err := audit.Logger{Service: "archiver", Version: a.Version}.Log(ctx, tx, audit.Event{
			Category: audit.CategorySystem, Action: action, Outcome: outcome, ReasonCode: reason,
			TenantID: "platform", ResourceType: "audit", Details: details,
		})
		return err
	})
}
