package authz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/dlp"
	"github.com/ikala/agent-platform/internal/httpx"
	"github.com/ikala/agent-platform/internal/sources"
	"github.com/ikala/agent-platform/internal/tools"
)

// Ontology (P10, DESIGN §19): one concept tree per tenant (kb.concepts, ltree
// path) and document labels (kb.doc_labels). Borrowed from NVIDIA
// auto-ontology: machines suggest, people certify — only certified concepts
// are offered to users and agents, only manual labels narrow retrieval.
// Labels are never permissions: kb.chunks RLS does not look at them.
//
// Admin (platform_admin, reason required): CRUD + certify + YAML export/import.
// User: list certified concepts, list readable documents with labels, set the
// labels on documents they uploaded ({tenant}/users/{sub}/...).

var conceptIDRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

type Concept struct {
	ID          string         `json:"id" yaml:"id"`
	ParentID    *string        `json:"parent_id" yaml:"parent,omitempty"`
	Path        string         `json:"path" yaml:"-"`
	Label       string         `json:"label" yaml:"label"`
	Synonyms    []string       `json:"synonyms" yaml:"synonyms,omitempty"`
	Description string         `json:"description" yaml:"description,omitempty"`
	Kind        string         `json:"kind" yaml:"kind,omitempty"`
	Mapping     map[string]any `json:"mapping" yaml:"mapping,omitempty"`
	Status      string         `json:"status" yaml:"status,omitempty"`
	CertifiedBy *string        `json:"certified_by" yaml:"-"`
	CertifiedAt *time.Time     `json:"certified_at" yaml:"-"`
	Docs        int            `json:"docs" yaml:"-"` // manual labels on this exact concept
	Stamp       `yaml:"-"`
}

type conceptBody struct {
	ID          *string         `json:"id"`
	ParentID    *string         `json:"parent_id"`
	Label       *string         `json:"label"`
	Synonyms    *[]string       `json:"synonyms"`
	Description *string         `json:"description"`
	Kind        *string         `json:"kind"`
	Mapping     *map[string]any `json:"mapping"`
	Status      *string         `json:"status"`
	Reason      string          `json:"reason"`
}

var conceptKinds = []string{"topic", "entity", "metric", "rule"}

func (s *Service) ontologyRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	adm := func(f func(http.ResponseWriter, *http.Request, Subject, pgx.Tx) error) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.admin(w, r, RoleAdmin, f) }))
	}
	usr := func(f func(http.ResponseWriter, *http.Request, Subject, pgx.Tx) error) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.admin(w, r, "", f) }))
	}
	mux.Handle("GET /v1/admin/concepts", adm(s.listConcepts(false)))
	mux.Handle("POST /v1/admin/concepts", adm(s.createConcept))
	mux.Handle("PATCH /v1/admin/concepts/{id}", adm(s.patchConcept))
	mux.Handle("DELETE /v1/admin/concepts/{id}", adm(s.deleteConcept))
	mux.Handle("GET /v1/admin/ontology/export", adm(s.exportOntology))
	mux.Handle("PUT /v1/admin/ontology/import", adm(s.importOntology))

	mux.Handle("GET /v1/concepts", usr(s.listConcepts(true)))
	mux.Handle("GET /v1/me/documents", usr(s.myDocuments))
	mux.Handle("PUT /v1/me/documents/{doc_id}/labels", usr(s.putLabels))
	mux.Handle("POST /v1/me/metrics/{id}/examples", usr(s.suggestExample))
}

const conceptCols = `k.id, k.parent_id, k.path::text, k.label, k.synonyms, k.description, k.kind, k.mapping, k.status, k.certified_by, k.certified_at,
	(SELECT count(*) FROM kb.doc_labels l WHERE l.tenant_id = k.tenant_id AND l.concept_id = k.id AND l.source = 'manual'),
	k.created_at, k.created_by, k.updated_at, k.updated_by, k.row_version FROM kb.concepts k`

func scanConcept(row pgx.CollectableRow) (Concept, error) {
	var x Concept
	err := row.Scan(&x.ID, &x.ParentID, &x.Path, &x.Label, &x.Synonyms, &x.Description, &x.Kind, &x.Mapping, &x.Status, &x.CertifiedBy, &x.CertifiedAt,
		&x.Docs, &x.CreatedAt, &x.CreatedBy, &x.UpdatedAt, &x.UpdatedBy, &x.RowVersion)
	return x, err
}

func (s *Service) loadConcept(ctx context.Context, tx pgx.Tx, tenant, id string) (Concept, error) {
	rows, _ := tx.Query(ctx, `SELECT `+conceptCols+` WHERE k.tenant_id = $1 AND k.id = $2`, tenant, id)
	x, err := pgx.CollectExactlyOneRow(rows, scanConcept)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, bad(http.StatusNotFound, CodeNotFound, "concept not found")
	}
	return x, err
}

func (s *Service) concepts(ctx context.Context, tx pgx.Tx, tenant string, certifiedOnly bool) ([]Concept, error) {
	rows, _ := tx.Query(ctx, `SELECT `+conceptCols+` WHERE k.tenant_id = $1 AND (NOT $2 OR k.status = 'certified') ORDER BY k.path`, tenant, certifiedOnly)
	return pgx.CollectRows(rows, scanConcept)
}

// listConcepts: admins see the whole tree; users only certified nodes.
func (s *Service) listConcepts(certifiedOnly bool) func(http.ResponseWriter, *http.Request, Subject, pgx.Tx) error {
	return func(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
		items, err := s.concepts(r.Context(), tx, sub.TenantID, certifiedOnly)
		if err != nil {
			return err
		}
		httpx.WriteJSON(w, 200, map[string]any{"items": orEmpty(items)})
		return nil
	}
}

func validConcept(b conceptBody) error {
	if b.ID != nil && !conceptIDRe.MatchString(*b.ID) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "id must match ^[a-z][a-z0-9_]{0,63}$")
	}
	if b.ParentID != nil && *b.ParentID != "" && !conceptIDRe.MatchString(*b.ParentID) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "bad parent_id")
	}
	if b.Label != nil && (strings.TrimSpace(*b.Label) == "" || len(*b.Label) > 120) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "label is required (1..120 chars)")
	}
	if b.Synonyms != nil && (len(*b.Synonyms) > 50 || slices.ContainsFunc(*b.Synonyms, func(x string) bool { return x == "" || len(x) > 80 })) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "synonyms: at most 50, each 1..80 chars")
	}
	if b.Description != nil && len(*b.Description) > 2000 {
		return bad(http.StatusBadRequest, "validation.invalid_params", "description too long")
	}
	if b.Kind != nil && !slices.Contains(conceptKinds, *b.Kind) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "kind must be topic|entity|metric|rule")
	}
	if b.Status != nil && *b.Status != "suggested" && *b.Status != "certified" {
		return bad(http.StatusBadRequest, "validation.invalid_params", "status must be suggested|certified")
	}
	// rule: the description is the rule
	if b.Kind != nil && *b.Kind == "rule" && b.ID != nil && (b.Description == nil || strings.TrimSpace(*b.Description) == "") {
		return bad(http.StatusBadRequest, "validation.invalid_params", "rule needs a description (the rule text)")
	}
	// metric: mapping.sql is the one thing the agent will run — check it here so a bad one never gets certified
	if b.Kind != nil && *b.Kind == "metric" {
		if b.Mapping == nil {
			return bad(http.StatusBadRequest, "validation.invalid_params", "metric needs mapping.sql")
		}
		raw, _ := json.Marshal(*b.Mapping)
		if _, err := tools.ParseMetricSpec(raw); err != nil { // sql + its contract (params / columns / examples)
			return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
		}
	}
	return nil
}

// metricTables plans a certified metric's SQL on its source (P20, Wren's
// dry-plan; P64): parse and analysis only, so a misspelled column or table
// fails here with the database's own message instead of the first time a user
// asks, and the plan names the tables the metric reads. Nothing is executed and
// no row is read. ok=false: not a certified metric, or its source is not
// connected from authz — nothing was checked.
func (s *Service) metricTables(ctx context.Context, tenant string, c Concept) (tables []string, ok bool, err error) {
	if c.Kind != "metric" || c.Status != "certified" {
		return nil, false, nil
	}
	raw, _ := json.Marshal(c.Mapping)
	spec, err := tools.ParseMetricSpec(raw)
	if err != nil {
		return nil, false, bad(http.StatusBadRequest, "validation.invalid_params", c.ID+": "+err.Error())
	}
	src, err := s.Sources.Get(ctx, tenant, spec.SourceID())
	switch {
	case errors.Is(err, sources.ErrUnknown) && spec.SourceID() == sources.Default:
		return nil, false, nil // authz deployed without access to the business database
	case errors.Is(err, sources.ErrUnknown):
		return nil, false, bad(http.StatusBadRequest, "validation.invalid_params", c.ID+": mapping.source "+strconv.Quote(spec.SourceID())+" is not an enabled data source")
	case err != nil:
		return nil, false, bad(http.StatusBadRequest, "source.unreachable", c.ID+": "+err.Error())
	}
	if err := spec.CheckIsolation(src.Isolation() == sources.IsolationRLS); err != nil {
		return nil, false, bad(http.StatusBadRequest, "validation.invalid_params", c.ID+": "+err.Error())
	}
	blank := map[string]string{}
	for _, n := range tools.MetricParams(spec.SQL) {
		blank[n] = ""
	}
	q, args, err := tools.BindMetric(spec.SQL, blank, map[string]string{"caller_tenant": "", "caller_user": "", "caller_depts": ""}, src.Placeholder)
	if err != nil {
		return nil, false, err
	}
	invalid := func(what string, err error) error {
		var inv *sources.InvalidSQL
		if errors.As(err, &inv) {
			return bad(http.StatusBadRequest, "validation.invalid_params", c.ID+": mapping."+what+" is not accepted by source "+spec.SourceID()+": "+inv.Message)
		}
		return fmt.Errorf("source %s: %w", spec.SourceID(), err)
	}
	if tables, err = src.Tables(ctx, q, args); err != nil {
		return nil, false, invalid("sql", err)
	}
	if spec.FreshnessSQL != "" { // checked, but not lineage: it says how fresh, not what was read
		if _, err := src.Tables(ctx, spec.FreshnessSQL, nil); err != nil {
			return nil, false, invalid("freshness_sql", err)
		}
	}
	return tables, true, nil
}

// planMetric checks a certified metric and records its lineage in mapping.tables.
func (s *Service) planMetric(ctx context.Context, tx pgx.Tx, tenant string, c Concept) error {
	tables, ok, err := s.metricTables(ctx, tenant, c)
	if err != nil || !ok {
		return err
	}
	js, _ := json.Marshal(tables)
	_, err = tx.Exec(ctx, `UPDATE kb.concepts SET mapping = jsonb_set(mapping, '{tables}', $3::jsonb)
		WHERE tenant_id = $1 AND id = $2 AND mapping->'tables' IS DISTINCT FROM $3::jsonb`, tenant, c.ID, string(js))
	return err
}

// suggestExample: bff posts the user's question after a chat turn in which
// run_metric succeeded. It lands in mapping.suggested_examples — invisible to
// the model until an admin accepts it (machine suggests, a person certifies).
// ponytail: any signed-in user of the tenant can call this; it is capped, masked
// and admin-only to read. A dismissed question can be suggested again — keep a
// dismissed list if that gets noisy.
func (s *Service) suggestExample(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b struct {
		Question string `json:"question"`
	}
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	q, _ := dlp.MaskText(strings.TrimSpace(b.Question), dlp.Confidential)
	if q == "" || len(q) > 300 {
		httpx.WriteJSON(w, 200, map[string]any{"added": false}) // too long to be a reusable example
		return nil
	}
	tag, err := tx.Exec(r.Context(), `
		UPDATE kb.concepts SET mapping = jsonb_set(mapping, '{suggested_examples}', coalesce(mapping->'suggested_examples', '[]') || to_jsonb($3::text))
		 WHERE tenant_id = $1 AND id = $2 AND kind = 'metric' AND status = 'certified'
		   AND NOT coalesce(mapping->'examples', '[]') ? $3 AND NOT coalesce(mapping->'suggested_examples', '[]') ? $3
		   AND jsonb_array_length(coalesce(mapping->'suggested_examples', '[]')) < $4`, sub.TenantID, r.PathValue("id"), q, tools.MaxSuggestedExamples)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"added": tag.RowsAffected() == 1})
	return nil
}

func (s *Service) ontologyEvent(ctx context.Context, tx pgx.Tx, sub Subject, action, resourceType string, ids []string, details map[string]any, justification string) error {
	_, err := s.Audit.Log(ctx, tx, audit.Event{
		Category: audit.CategoryChange, Action: action, Outcome: audit.OutcomeSuccess,
		ResourceType: resourceType, ResourceIDs: ids, Details: details, Justification: justification,
		ActorRoles: sub.Roles, ActorDepts: sub.DeptIDs, TenantID: sub.TenantID,
	})
	return err
}

// upsertConcept inserts or updates one node; path derives from the parent.
func upsertConcept(ctx context.Context, tx pgx.Tx, tenant, actor string, c Concept) error {
	parent := ""
	if c.ParentID != nil {
		parent = *c.ParentID
	}
	if c.Kind == "" {
		c.Kind = "topic"
	}
	if c.Status == "" {
		c.Status = "suggested"
	}
	if c.Synonyms == nil {
		c.Synonyms = []string{}
	}
	if c.Mapping == nil {
		c.Mapping = map[string]any{}
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO kb.concepts (tenant_id, id, parent_id, path, label, synonyms, description, kind, mapping, status, certified_by, certified_at)
		SELECT $1, $2::text, nullif($3::text, ''), coalesce((SELECT path FROM kb.concepts WHERE tenant_id = $1 AND id = $3), ''::ltree) || text2ltree($2),
		       $4, $5, $6, $7, $8, $9::text, CASE WHEN $9::text = 'certified' THEN $10::text END, CASE WHEN $9::text = 'certified' THEN clock_timestamp() END
		 WHERE $3::text = '' OR EXISTS (SELECT 1 FROM kb.concepts WHERE tenant_id = $1 AND id = $3)
		ON CONFLICT (tenant_id, id) DO UPDATE SET
		       label = EXCLUDED.label, synonyms = EXCLUDED.synonyms, description = EXCLUDED.description, kind = EXCLUDED.kind, mapping = EXCLUDED.mapping,
		       status = EXCLUDED.status,
		       certified_by = CASE WHEN EXCLUDED.status = 'certified' THEN coalesce(kb.concepts.certified_by, EXCLUDED.certified_by) END,
		       certified_at = CASE WHEN EXCLUDED.status = 'certified' THEN coalesce(kb.concepts.certified_at, EXCLUDED.certified_at) END
		 WHERE kb.concepts.parent_id IS NOT DISTINCT FROM EXCLUDED.parent_id`,
		tenant, c.ID, parent, strings.TrimSpace(c.Label), c.Synonyms, c.Description, c.Kind, c.Mapping, c.Status, actor)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// ponytail: moving a node (new parent) is not supported — delete and recreate; the path of the whole subtree would need rewriting
		return bad(http.StatusConflict, "validation.invalid_params", "parent_id not found, or concept exists under a different parent (re-parenting is not supported)")
	}
	return nil
}

func (s *Service) createConcept(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b conceptBody
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	if b.ID == nil || b.Label == nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", "id and label are required")
	}
	if err := validConcept(b); err != nil {
		return err
	}
	if err := reason(r.Context(), tx, b.Reason); err != nil {
		return err
	}
	if _, err := s.loadConcept(r.Context(), tx, sub.TenantID, *b.ID); err == nil {
		return bad(http.StatusConflict, CodeExists, "concept already exists")
	}
	c := Concept{ID: *b.ID, ParentID: b.ParentID, Label: *b.Label}
	if b.Synonyms != nil {
		c.Synonyms = *b.Synonyms
	}
	if b.Description != nil {
		c.Description = *b.Description
	}
	if b.Kind != nil {
		c.Kind = *b.Kind
	}
	if b.Mapping != nil {
		c.Mapping = *b.Mapping
	}
	if b.Status != nil {
		c.Status = *b.Status
	}
	if err := upsertConcept(r.Context(), tx, sub.TenantID, "user:"+sub.ID, c); err != nil {
		return err
	}
	if err := s.ontologyEvent(r.Context(), tx, sub, "concept.create", "concept", []string{c.ID}, map[string]any{"status": c.Status, "parent_id": c.ParentID}, b.Reason); err != nil {
		return err
	}
	x, err := s.loadConcept(r.Context(), tx, sub.TenantID, c.ID)
	if err != nil {
		return err
	}
	if err := s.planMetric(r.Context(), tx, sub.TenantID, x); err != nil {
		return err
	}
	if x, err = s.loadConcept(r.Context(), tx, sub.TenantID, c.ID); err != nil { // with the lineage just recorded
		return err
	}
	etag(w, x.RowVersion)
	httpx.WriteJSON(w, http.StatusCreated, x)
	return nil
}

func (s *Service) patchConcept(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b conceptBody
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	b.ID, b.ParentID = nil, nil // not patchable
	if err := validConcept(b); err != nil {
		return err
	}
	x, err := s.loadConcept(r.Context(), tx, sub.TenantID, r.PathValue("id"))
	if err != nil {
		return err
	}
	if b.Mapping != nil && b.Kind == nil && x.Kind == "metric" {
		k := x.Kind
		if err := validConcept(conceptBody{Kind: &k, Mapping: b.Mapping}); err != nil {
			return err
		}
	}
	if err := ifMatch(r, x.RowVersion); err != nil {
		return err
	}
	if err := reason(r.Context(), tx, b.Reason); err != nil {
		return err
	}
	action := "concept.update"
	if b.Status != nil && *b.Status != x.Status {
		action = map[string]string{"certified": "concept.certify", "suggested": "concept.uncertify"}[*b.Status]
	}
	if _, err := tx.Exec(r.Context(), `UPDATE kb.concepts SET
			label = coalesce($3, label), synonyms = coalesce($4, synonyms), description = coalesce($5, description), kind = coalesce($6, kind),
			mapping = coalesce($7, mapping), status = coalesce($8, status),
			certified_by = CASE WHEN coalesce($8, status) = 'certified' THEN coalesce(certified_by, $9) END,
			certified_at = CASE WHEN coalesce($8, status) = 'certified' THEN coalesce(certified_at, clock_timestamp()) END
		WHERE tenant_id = $1 AND id = $2`,
		sub.TenantID, x.ID, b.Label, b.Synonyms, b.Description, b.Kind, b.Mapping, b.Status, "user:"+sub.ID); err != nil {
		return err
	}
	if err := s.ontologyEvent(r.Context(), tx, sub, action, "concept", []string{x.ID}, map[string]any{"status_before": x.Status}, b.Reason); err != nil {
		return err
	}
	after, err := s.loadConcept(r.Context(), tx, sub.TenantID, x.ID)
	if err != nil {
		return err
	}
	if err := s.planMetric(r.Context(), tx, sub.TenantID, after); err != nil { // certifying, or editing a certified metric
		return err
	}
	if after, err = s.loadConcept(r.Context(), tx, sub.TenantID, x.ID); err != nil {
		return err
	}
	etag(w, after.RowVersion)
	httpx.WriteJSON(w, 200, after)
	return nil
}

func (s *Service) deleteConcept(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	x, err := s.loadConcept(r.Context(), tx, sub.TenantID, r.PathValue("id"))
	if err != nil {
		return err
	}
	if err := ifMatch(r, x.RowVersion); err != nil {
		return err
	}
	if err := reason(r.Context(), tx, httpx.ChangeReason(r)); err != nil {
		return err
	}
	// cascades to children (FK) and labels; every row lands in record_changes
	if _, err := tx.Exec(r.Context(), `DELETE FROM kb.concepts WHERE tenant_id = $1 AND id = $2`, sub.TenantID, x.ID); err != nil {
		return err
	}
	if err := s.ontologyEvent(r.Context(), tx, sub, "concept.delete", "concept", []string{x.ID}, map[string]any{"path": x.Path}, ""); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// ───────────────────────── YAML import / export ─────────────────────────
// ponytail: flat list ordered by path (parents first), our own field names.
// Map to Apache Ossie when another tool needs to read it.

type ontologyFile struct {
	Version  int       `yaml:"version"`
	Concepts []Concept `yaml:"concepts"`
}

func (s *Service) exportOntology(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	items, err := s.concepts(r.Context(), tx, sub.TenantID, false)
	if err != nil {
		return err
	}
	for i := range items {
		if len(items[i].Mapping) == 0 {
			items[i].Mapping = nil
		}
	}
	if err := s.ontologyEvent(r.Context(), tx, sub, "ontology.export", "concept", nil, map[string]any{"count": len(items)}, ""); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="ontology-`+sub.TenantID+`.yaml"`)
	return yaml.NewEncoder(w).Encode(ontologyFile{Version: 1, Concepts: items})
}

func (s *Service) importOntology(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	var f ontologyFile
	if err := yaml.Unmarshal(raw, &f); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", "yaml: "+err.Error())
	}
	if len(f.Concepts) == 0 || len(f.Concepts) > 2000 {
		return bad(http.StatusBadRequest, "validation.invalid_params", "concepts: 1..2000 entries")
	}
	if err := reason(r.Context(), tx, httpx.ChangeReason(r)); err != nil {
		return err
	}
	ids := make([]string, 0, len(f.Concepts))
	for _, c := range f.Concepts {
		id, label := c.ID, c.Label
		b := conceptBody{ID: &id, ParentID: c.ParentID, Label: &label, Synonyms: &c.Synonyms, Description: &c.Description, Mapping: &c.Mapping}
		if c.Kind != "" {
			b.Kind = &c.Kind
		}
		if c.Status != "" {
			b.Status = &c.Status
		}
		if err := validConcept(b); err != nil {
			return bad(http.StatusBadRequest, "validation.invalid_params", c.ID+": "+err.Error())
		}
		if err := upsertConcept(r.Context(), tx, sub.TenantID, "user:"+sub.ID, c); err != nil {
			var d *Denied
			if errors.As(err, &d) {
				return bad(d.Status, d.Code, c.ID+": "+d.Detail) // say which entry failed; the whole import rolls back
			}
			return err
		}
		if err := s.planMetric(r.Context(), tx, sub.TenantID, c); err != nil {
			return err
		}
		ids = append(ids, c.ID)
	}
	if err := s.ontologyEvent(r.Context(), tx, sub, "ontology.import", "concept", ids, map[string]any{"count": len(ids)}, httpx.ChangeReason(r)); err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"imported": len(ids)})
	return nil
}

// ───────────────────────── user: my documents + labels ─────────────────────────

type Label struct {
	ConceptID string `json:"concept_id"`
	Source    string `json:"source"`
}

type MyDocument struct {
	DocID      string   `json:"doc_id"`
	Title      *string  `json:"title"`
	S3Key      string   `json:"s3_key"`
	AllowDepts []string `json:"allow_depts"`
	AllowUsers []string `json:"allow_users"`
	Class      string   `json:"classification"`
	Labels     []Label  `json:"labels"`
	UpdatedAt  string   `json:"updated_at"`
}

// readable is the kb.chunks RLS predicate; who can read a document may label it
// (labels are retrieval hints, not permissions, and every change is audited).
// ponytail: no separate "owner" notion — dept documents have none.
const readable = `($2 = ANY (a.allow_users) OR a.allow_depts && $3::text[])`

// myDocuments: what the caller can read, with labels.
func (s *Service) myDocuments(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	limit, cursor, err := limitCursor(r) // keyset over s3_key
	if err != nil {
		return err
	}
	rows, _ := tx.Query(r.Context(), `
		SELECT a.doc_id::text, a.title, a.s3_key, a.allow_depts, a.allow_users, a.classification, a.updated_at::text,
		       coalesce((SELECT json_agg(json_build_object('concept_id', l.concept_id, 'source', l.source) ORDER BY l.source, l.concept_id)
		                   FROM kb.doc_labels l WHERE l.doc_id = a.doc_id), '[]'::json)
		  FROM authz.document_acl a
		 WHERE a.tenant_id = $1 AND `+readable+` AND a.s3_key > $4
		 ORDER BY a.s3_key LIMIT $5`, sub.TenantID, sub.ID, orEmpty(sub.DeptIDs), cursor, limit)
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (MyDocument, error) {
		var x MyDocument
		var labels []byte
		err := row.Scan(&x.DocID, &x.Title, &x.S3Key, &x.AllowDepts, &x.AllowUsers, &x.Class, &x.UpdatedAt, &labels)
		if err == nil {
			err = json.Unmarshal(labels, &x.Labels)
		}
		return x, err
	})
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, page[MyDocument]{Items: orEmpty(items), NextCursor: next(items, limit, func(x MyDocument) string { return x.S3Key })})
	return nil
}

// putLabels replaces the document's *manual* labels with the given certified
// concepts. Model suggestions are left alone unless listed in concept_ids
// (accepted → manual) or in dismiss (deleted), so accepting one suggestion
// never wipes the others. Readers only.
func (s *Service) putLabels(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var req struct {
		ConceptIDs []string `json:"concept_ids"`
		Dismiss    []string `json:"dismiss"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	if !allMatch(req.ConceptIDs, conceptIDRe, 20) || !allMatch(req.Dismiss, conceptIDRe, 20) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "concept_ids / dismiss: at most 20 ids")
	}
	want := dedupe(req.ConceptIDs)
	doc, err := s.loadDoc(r.Context(), tx, sub.TenantID, r.PathValue("doc_id"))
	if err != nil {
		return err
	}
	var ok bool
	if err := tx.QueryRow(r.Context(), `SELECT `+readable+` FROM authz.document_acl a WHERE a.tenant_id = $1 AND a.doc_id = $4`,
		sub.TenantID, sub.ID, orEmpty(sub.DeptIDs), doc.DocID).Scan(&ok); err != nil {
		return err
	}
	if !ok && !slices.Contains(sub.Roles, RoleAdmin) {
		return bad(http.StatusNotFound, CodeNotFound, "document not found") // never confirm existence
	}
	var n int
	if err := tx.QueryRow(r.Context(), `SELECT count(*) FROM kb.concepts WHERE tenant_id = $1 AND status = 'certified' AND id = ANY ($2)`, sub.TenantID, want).Scan(&n); err != nil {
		return err
	}
	if n != len(want) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "unknown or uncertified concept in concept_ids")
	}
	if _, err := tx.Exec(r.Context(), `DELETE FROM kb.doc_labels WHERE doc_id = $1 AND ((source = 'manual' AND NOT (concept_id = ANY ($2))) OR (source = 'suggested' AND concept_id = ANY ($3)))`,
		doc.DocID, want, orEmpty(req.Dismiss)); err != nil {
		return err
	}
	if _, err := tx.Exec(r.Context(), `
		INSERT INTO kb.doc_labels (doc_id, tenant_id, concept_id, source) SELECT $1, $2, c, 'manual' FROM unnest($3::text[]) c
		ON CONFLICT (doc_id, concept_id) DO UPDATE SET source = 'manual' WHERE kb.doc_labels.source <> 'manual'`, doc.DocID, sub.TenantID, want); err != nil {
		return err
	}
	if err := s.ontologyEvent(r.Context(), tx, sub, "document.label", "document", []string{doc.DocID}, map[string]any{"concept_ids": want, "dismissed": orEmpty(req.Dismiss)}, ""); err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"doc_id": doc.DocID, "concept_ids": want})
	return nil
}
