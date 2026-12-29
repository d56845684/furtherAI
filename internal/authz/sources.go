package authz

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/sources"
)

// Data sources (P63/P65) and their lineage (P64) for platform_admin.
//
//	GET    /v1/admin/sources         every source with the tables that feed its metrics
//	POST   /v1/admin/sources         add one   {id, kind, label, url, reason}
//	PUT    /v1/admin/sources/{id}    change it {label, enabled, url?, reason} — url omitted keeps the stored one
//	DELETE /v1/admin/sources/{id}    refused while a metric still names it
//
// The connection string is write-only: sealed before it is stored, returned by
// nothing. A source is saved only after it answered, so a typo is found here
// and not by the first user who asks. The built-in default is listed but
// cannot be changed from here.
// ponytail: an administrator can point a source at any host gateway can reach,
// the platform's own network included; that is theirs to do (they hold the
// credentials either way). An egress allow-list for gateway if that is not acceptable.

type sourceMetric struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Status string `json:"status"`
}

type sourceTable struct {
	Table   string         `json:"table"`
	Metrics []sourceMetric `json:"metrics"`
}

type sourceView struct {
	sources.Config
	Builtin   bool   `json:"builtin"`
	Enabled   bool   `json:"enabled"`
	Isolation string `json:"isolation,omitempty"`
	// P67 limits; zero values on the built-in source, which has none
	MaxConcurrent int           `json:"max_concurrent,omitempty"`
	TimeoutS      int           `json:"timeout_s,omitempty"`
	DailyQueries  *int          `json:"daily_queries,omitempty"` // nil = unlimited
	UsedToday     int           `json:"used_today"`
	Connected     bool          `json:"connected"`       // it answered just now
	Error         string        `json:"error,omitempty"` // why not
	UpdatedAt     *time.Time    `json:"updated_at,omitempty"`
	UpdatedBy     string        `json:"updated_by,omitempty"`
	Tables        []sourceTable `json:"tables"`
	// Untraced: metrics on this source with no recorded tables — drafts, or
	// certified while the source could not be reached. Re-save to record lineage.
	Untraced []sourceMetric `json:"untraced"`
}

func (s *Service) probe(ctx context.Context, tenant string, v *sourceView) {
	if !v.Enabled {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	src, err := s.Sources.Get(ctx, tenant, v.ID)
	if err == nil {
		v.Isolation = src.Isolation()
		err = src.Ping(ctx)
	}
	if err != nil {
		v.Error = err.Error()
		if errors.Is(err, sources.ErrUnknown) {
			v.Error = "this service has no connection to it: metrics are certified without the SQL check and without lineage"
		}
		return
	}
	v.Connected = true
}

func (s *Service) listSources(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	views := []sourceView{{Config: sources.Config{ID: sources.Default, Kind: "postgres", Label: "業務資料庫"}, Builtin: true, Enabled: true}}
	rows, err := tx.Query(r.Context(), `SELECT s.id, s.kind, s.label, s.enabled, s.updated_at, s.updated_by, s.max_concurrent, s.timeout_s, s.daily_queries, coalesce(u.queries, 0)
		  FROM authz.sources s LEFT JOIN gw.source_usage u ON u.tenant_id = s.tenant_id AND u.source_id = s.id AND u.day = (now() AT TIME ZONE 'utc')::date
		 WHERE s.tenant_id = $1 ORDER BY s.id`, sub.TenantID)
	if err != nil {
		return err
	}
	var v sourceView
	if _, err := pgx.ForEachRow(rows, []any{&v.ID, &v.Kind, &v.Label, &v.Enabled, &v.UpdatedAt, &v.UpdatedBy, &v.MaxConcurrent, &v.TimeoutS, &v.DailyQueries, &v.UsedToday}, func() error {
		views = append(views, v)
		return nil
	}); err != nil {
		return err
	}
	at := map[string]int{}
	for i := range views {
		views[i].Tables, views[i].Untraced = []sourceTable{}, []sourceMetric{}
		at[views[i].ID] = i
		s.probe(r.Context(), sub.TenantID, &views[i]) // ponytail: one after another, ≤ 3 s each; in parallel when there are many
	}
	rows, err = tx.Query(r.Context(), `SELECT id, label, status, coalesce(nullif(mapping->>'source', ''), $2),
		       coalesce(ARRAY(SELECT jsonb_array_elements_text(mapping->'tables')), '{}')
		  FROM kb.concepts WHERE tenant_id = $1 AND kind = 'metric' AND jsonb_typeof(coalesce(mapping->'tables', '[]')) = 'array' ORDER BY id`, sub.TenantID, sources.Default)
	if err != nil {
		return err
	}
	var m sourceMetric
	var src string
	var tables []string
	if _, err := pgx.ForEachRow(rows, []any{&m.ID, &m.Label, &m.Status, &src, &tables}, func() error {
		i, ok := at[src]
		if !ok { // names a source that no longer exists: it cannot run, show it nowhere rather than under the wrong one
			return nil
		}
		v := &views[i]
		if len(tables) == 0 {
			v.Untraced = append(v.Untraced, m)
		}
		for _, t := range tables {
			k := slices.IndexFunc(v.Tables, func(x sourceTable) bool { return x.Table == t })
			if k < 0 {
				v.Tables, k = append(v.Tables, sourceTable{Table: t}), len(v.Tables)
			}
			v.Tables[k].Metrics = append(v.Tables[k].Metrics, m)
		}
		return nil
	}); err != nil {
		return err
	}
	for i := range views {
		slices.SortFunc(views[i].Tables, func(a, b sourceTable) int { return strings.Compare(a.Table, b.Table) })
	}
	httpx.WriteJSON(w, 200, map[string]any{"sources": views, "kinds": sources.Kinds, "editable": s.Sources.Box != nil})
	return nil
}

type sourceBody struct {
	ID      string  `json:"id"`
	Kind    string  `json:"kind"`
	Label   string  `json:"label"`
	URL     *string `json:"url"`
	Enabled *bool   `json:"enabled"`
	Reason  string  `json:"reason"`
	// P67, on update; omitted keeps the stored value. daily_queries 0 = unlimited.
	MaxConcurrent *int `json:"max_concurrent"`
	TimeoutS      *int `json:"timeout_s"`
	DailyQueries  *int `json:"daily_queries"`
}

// seal checks that the source answers and returns its connection string sealed.
func (s *Service) seal(ctx context.Context, tenant string, cfg sources.Config, url string) (string, error) {
	if len(url) > 2000 {
		return "", bad(http.StatusBadRequest, "validation.invalid_params", "url too long")
	}
	src, err := sources.Open(ctx, cfg, url)
	if err != nil {
		// the driver's message names the host and the reason, never the password
		return "", bad(http.StatusBadRequest, "source.unreachable", "could not connect: "+err.Error())
	}
	src.Close()
	return s.Sources.Box.Seal([]byte(url), sources.AAD(tenant, cfg.ID))
}

func (s *Service) editable() error {
	if s.Sources.Box == nil {
		return bad(http.StatusServiceUnavailable, "source.not_configured", "SOURCE_ENC_KEYS is not set: data sources cannot be stored")
	}
	return nil
}

func (s *Service) createSource(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b sourceBody
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	b.Label = strings.TrimSpace(b.Label)
	switch {
	case !sources.IDRe.MatchString(b.ID) || b.ID == sources.Default:
		return bad(http.StatusBadRequest, "validation.invalid_params", "id: lowercase letters, digits and _, starting with a letter; \"default\" is taken")
	case !slices.ContainsFunc(sources.Kinds, func(k sources.Kind) bool { return k.ID == b.Kind }):
		return bad(http.StatusBadRequest, "validation.invalid_params", "unknown kind")
	case b.Label == "" || len(b.Label) > 100:
		return bad(http.StatusBadRequest, "validation.invalid_params", "label required (≤ 100 chars)")
	case b.URL == nil || *b.URL == "":
		return bad(http.StatusBadRequest, "validation.invalid_params", "url required")
	}
	if err := s.editable(); err != nil {
		return err
	}
	if err := reason(r.Context(), tx, b.Reason); err != nil {
		return err
	}
	sealed, err := s.seal(r.Context(), sub.TenantID, sources.Config{ID: b.ID, Kind: b.Kind, Label: b.Label}, *b.URL)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(r.Context(), `INSERT INTO authz.sources (tenant_id, id, kind, label, url_sealed) VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`,
		sub.TenantID, b.ID, b.Kind, b.Label, sealed)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return bad(http.StatusConflict, "source.exists", "a data source with this id already exists")
	}
	if err := s.event(r.Context(), tx, sub, "source.create", "source", []string{b.ID}, map[string]any{"kind": b.Kind, "label": b.Label}, b.Reason); err != nil {
		return err
	}
	w.WriteHeader(http.StatusCreated)
	return nil
}

func (s *Service) putSource(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b sourceBody
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	id := r.PathValue("id")
	b.Label = strings.TrimSpace(b.Label)
	if b.Label == "" || len(b.Label) > 100 || b.Enabled == nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", "label (≤ 100 chars) and enabled required")
	}
	between := func(v *int, lo, hi int) bool { return v == nil || (*v >= lo && *v <= hi) }
	if !between(b.MaxConcurrent, 1, 16) || !between(b.TimeoutS, 1, 30) || !between(b.DailyQueries, 0, 1000000) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "max_concurrent 1..16, timeout_s 1..30, daily_queries 0 (unlimited)..1000000")
	}
	if err := s.editable(); err != nil {
		return err
	}
	var kind string
	if err := tx.QueryRow(r.Context(), `SELECT kind FROM authz.sources WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, sub.TenantID, id).Scan(&kind); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return bad(http.StatusNotFound, "source.not_found", "no such data source")
		}
		return err
	}
	if err := reason(r.Context(), tx, b.Reason); err != nil {
		return err
	}
	var sealed *string // nil keeps the stored connection string
	if b.URL != nil && *b.URL != "" {
		v, err := s.seal(r.Context(), sub.TenantID, sources.Config{ID: id, Kind: kind, Label: b.Label}, *b.URL)
		if err != nil {
			return err
		}
		sealed = &v
	}
	if _, err := tx.Exec(r.Context(), `UPDATE authz.sources SET label = $3, enabled = $4, url_sealed = coalesce($5, url_sealed),
			max_concurrent = coalesce($6, max_concurrent), timeout_s = coalesce($7, timeout_s),
			daily_queries = CASE WHEN $8::int IS NULL THEN daily_queries ELSE nullif($8::int, 0) END
		WHERE tenant_id = $1 AND id = $2`,
		sub.TenantID, id, b.Label, *b.Enabled, sealed, b.MaxConcurrent, b.TimeoutS, b.DailyQueries); err != nil {
		return err
	}
	if err := s.event(r.Context(), tx, sub, "source.update", "source", []string{id}, map[string]any{"label": b.Label, "enabled": *b.Enabled, "url_changed": sealed != nil, "max_concurrent": b.MaxConcurrent, "timeout_s": b.TimeoutS, "daily_queries": b.DailyQueries}, b.Reason); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) deleteSource(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	id := r.PathValue("id")
	why := httpx.ChangeReason(r)
	if err := reason(r.Context(), tx, why); err != nil {
		return err
	}
	var used []string
	rows, err := tx.Query(r.Context(), `SELECT id FROM kb.concepts WHERE tenant_id = $1 AND kind = 'metric' AND mapping->>'source' = $2 ORDER BY id LIMIT 5`, sub.TenantID, id)
	if err != nil {
		return err
	}
	if used, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return err
	}
	if len(used) > 0 {
		return bad(http.StatusConflict, "source.in_use", "metrics still use this data source: "+strings.Join(used, ", "))
	}
	tag, err := tx.Exec(r.Context(), `DELETE FROM authz.sources WHERE tenant_id = $1 AND id = $2`, sub.TenantID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return bad(http.StatusNotFound, "source.not_found", "no such data source")
	}
	if err := s.event(r.Context(), tx, sub, "source.delete", "source", []string{id}, nil, why); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

type brokenMetric struct {
	sourceMetric
	Source string `json:"source"`
	Error  string `json:"error"`
}

// metricHealth is the last health check of one tenant's certified metrics.
type metricHealth struct {
	CheckedAt time.Time      `json:"checked_at"`
	Checked   int            `json:"checked"`
	Skipped   int            `json:"skipped"` // the source is not connected from this service
	Broken    []brokenMetric `json:"broken"`
}

// checkMetrics re-plans every certified metric against its source as it is now
// (P68): a column renamed or a table dropped after certification shows up here,
// not the first time a user asks. Same dry plan as certification — nothing is
// executed, no row is read, nothing is written. The result is kept for
// /v1/admin/sources/health.
func (s *Service) checkMetrics(ctx context.Context, tx pgx.Tx, tenant string) (metricHealth, error) {
	h := metricHealth{Broken: []brokenMetric{}}
	items, err := s.concepts(ctx, tx, tenant, true)
	if err != nil {
		return h, err
	}
	for _, c := range items {
		if c.Kind != "metric" {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, ok, err := s.metricTables(cctx, tenant, c)
		cancel()
		switch {
		case err != nil:
			msg := err.Error()
			var d *Denied
			if errors.As(err, &d) {
				msg = strings.TrimPrefix(d.Detail, c.ID+": ")
			}
			src, _ := c.Mapping["source"].(string)
			if src == "" {
				src = sources.Default
			}
			h.Broken = append(h.Broken, brokenMetric{sourceMetric{ID: c.ID, Label: c.Label, Status: c.Status}, src, msg})
			h.Checked++
		case ok:
			h.Checked++
		default:
			h.Skipped++
		}
	}
	h.CheckedAt = time.Now().UTC()
	s.health.Store(tenant, h)
	return h, nil
}

func (s *Service) checkSources(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	h, err := s.checkMetrics(r.Context(), tx, sub.TenantID)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, h)
	return nil
}

// sourcesHealth returns the last check without running one; checked_at is
// absent until the first run.
func (s *Service) sourcesHealth(w http.ResponseWriter, _ *http.Request, sub Subject, _ pgx.Tx) error {
	if h, ok := s.health.Load(sub.TenantID); ok {
		httpx.WriteJSON(w, 200, h)
		return nil
	}
	httpx.WriteJSON(w, 200, map[string]any{"checked": 0, "skipped": 0, "broken": []brokenMetric{}})
	return nil
}

// RunMetricChecks checks every tenant's certified metrics now and then once
// per interval, until ctx ends (P69). A broken metric is one WARN line per run
// — the hook for log-based alerting — and a badge in the admin console.
// ponytail: results live in this process's memory, so each authz replica runs
// its own check and a restart re-checks; a table plus a notification channel
// (mail, chat) when the set of broken metrics changes is the upgrade.
func (s *Service) RunMetricChecks(ctx context.Context, every time.Duration) {
	for {
		rows, _ := s.DB.Query(ctx, `SELECT DISTINCT tenant_id FROM kb.concepts WHERE kind = 'metric' AND status = 'certified'`)
		tenants, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			slog.ErrorContext(ctx, "metric check: list tenants", "err", err)
		}
		for _, t := range tenants {
			var h metricHealth
			err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) (err error) { h, err = s.checkMetrics(ctx, tx, t); return })
			if err != nil {
				slog.ErrorContext(ctx, "metric check", "tenant", t, "err", err)
				continue
			}
			for _, b := range h.Broken {
				slog.WarnContext(ctx, "certified metric is broken", "tenant", t, "metric", b.ID, "source", b.Source, "error", b.Error)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}
