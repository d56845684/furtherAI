package authz

import (
	"encoding/csv"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/httpx"
)

// Evaluation (P21/P22). Suites (question sets) live in authz.eval_suites; a run
// is queued from the admin 「問答品質」 tab, claimed and executed by the eval
// worker (scripts/eval.py --worker — the same code as the CLI) and stored in
// authz.eval_runs with its token usage and cost.
//
// Who may do what: RoleEvaluator or RoleAdmin for everything here. The worker
// is just another caller with that role; the questions are asked under the
// worker's identity, so a run shows what *that account* can retrieve — and
// everyone with the role can read those answers.
// ponytail: one role for view / run / worker; split when someone should see
// scores without being able to spend the budget.
//
// Budget: EvalBudgetUSD (EVAL_MONTHLY_BUDGET_USD) caps the tenant's recorded
// eval cost per calendar month; queueing is refused once it is reached.

const RoleEvaluator = "evaluator"

var suiteNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,120}$`)

type evalRun struct {
	ID          string          `json:"id"`
	Suite       string          `json:"suite"`
	Kind        string          `json:"kind"`
	RanAt       time.Time       `json:"ran_at"`
	Baseline    bool            `json:"baseline"`
	Status      string          `json:"status"`
	Error       *string         `json:"error,omitempty"`
	Params      json.RawMessage `json:"params"`
	Meta        json.RawMessage `json:"meta"`
	Summary     json.RawMessage `json:"summary"`
	Results     json.RawMessage `json:"results,omitempty"` // only on GET /{id}
	RequestedBy string          `json:"requested_by"`
	By          string          `json:"created_by"`
}

const evalCols = `id::text, suite, kind, ran_at, baseline, status, error, params, meta, summary, requested_by, created_by`

func scanEval(row pgx.Row, withResults bool) (evalRun, error) {
	var e evalRun
	var params, meta, summary, results []byte
	dst := []any{&e.ID, &e.Suite, &e.Kind, &e.RanAt, &e.Baseline, &e.Status, &e.Error, &params, &meta, &summary, &e.RequestedBy, &e.By}
	if withResults {
		dst = append(dst, &results)
	}
	err := row.Scan(dst...)
	e.Params, e.Meta, e.Summary, e.Results = params, meta, summary, results
	return e, err
}

func (s *Service) evalRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	ev := func(f func(http.ResponseWriter, *http.Request, Subject, pgx.Tx) error) http.Handler {
		return requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.admin(w, r, RoleAdmin+"|"+RoleEvaluator, f) }))
	}
	mux.Handle("GET /v1/admin/evals", ev(s.listEvals))
	mux.Handle("GET /v1/admin/evals/{id}", ev(s.getEval))
	mux.Handle("POST /v1/admin/evals", ev(s.publishEval))                // CLI: a finished run
	mux.Handle("POST /v1/admin/evals/queue", ev(s.queueEval))            // UI: run this suite
	mux.Handle("POST /v1/admin/evals/claim", ev(s.claimEval))            // worker: next queued run
	mux.Handle("POST /v1/admin/evals/{id}/result", ev(s.finishEval))     // worker: done / failed
	mux.Handle("POST /v1/admin/evals/{id}/cancel", ev(s.cancelEval))     // UI: give up on a queued / stuck run
	mux.Handle("POST /v1/admin/evals/{id}/baseline", ev(s.markBaseline)) // UI: this finished run is (no longer) the reference
	mux.Handle("GET /v1/admin/eval-suites", ev(s.listSuites))
	mux.Handle("GET /v1/admin/eval-suites/{name}", ev(s.getSuite))
	mux.Handle("PUT /v1/admin/eval-suites/{name}", ev(s.putSuite))
	mux.Handle("DELETE /v1/admin/eval-suites/{name}", ev(s.deleteSuite))
}

func isJSON(m json.RawMessage, open byte) bool { return len(m) > 0 && m[0] == open }

// monthCost is what this tenant's runs recorded since the 1st (UTC). Runs
// without a known price (retrieval, unknown alias) count as 0.
func monthCost(r *http.Request, tx pgx.Tx, tenant string) (float64, error) {
	var c float64
	err := tx.QueryRow(r.Context(), `SELECT coalesce(sum((summary->>'cost_usd')::float8), 0) FROM authz.eval_runs
		WHERE tenant_id = $1 AND ran_at >= date_trunc('month', now() AT TIME ZONE 'utc') AT TIME ZONE 'utc'`, tenant).Scan(&c)
	return c, err
}

func (s *Service) publishEval(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b struct {
		Suite    string          `json:"suite"`
		Kind     string          `json:"kind"`
		RanAt    time.Time       `json:"ran_at"`
		Baseline bool            `json:"baseline"`
		Meta     json.RawMessage `json:"meta"`
		Summary  json.RawMessage `json:"summary"`
		Results  json.RawMessage `json:"results"`
	}
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	switch {
	case !suiteNameRe.MatchString(b.Suite):
		return bad(http.StatusBadRequest, "validation.invalid_params", "suite: letters, digits, . _ - (1..120)")
	case b.Kind != "answer" && b.Kind != "retrieval":
		return bad(http.StatusBadRequest, "validation.invalid_params", "kind must be answer|retrieval")
	case b.RanAt.IsZero() || !isJSON(b.Summary, '{') || !isJSON(b.Results, '['):
		return bad(http.StatusBadRequest, "validation.invalid_params", "ran_at, summary (object) and results (array) are required")
	}
	if !isJSON(b.Meta, '{') {
		b.Meta = json.RawMessage(`{}`)
	}
	var id string
	if err := tx.QueryRow(r.Context(), `INSERT INTO authz.eval_runs (tenant_id, suite, kind, ran_at, baseline, meta, summary, results, requested_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) RETURNING id::text`,
		sub.TenantID, b.Suite, b.Kind, b.RanAt, b.Baseline, []byte(b.Meta), []byte(b.Summary), []byte(b.Results), "user:"+sub.ID).Scan(&id); err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"id": id})
	return nil
}

func (s *Service) queueEval(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b struct {
		Suite    string `json:"suite"`
		Kind     string `json:"kind"`
		Repeat   int    `json:"repeat"`
		Baseline bool   `json:"baseline"`
		Agent    string `json:"agent"` // answer runs: which agent is asked; empty = the worker's default
	}
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	if b.Repeat == 0 {
		b.Repeat = 1
	}
	if (b.Kind != "answer" && b.Kind != "retrieval") || b.Repeat < 1 || b.Repeat > 5 || (b.Agent != "" && !toolNameRe.MatchString(b.Agent)) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "kind must be answer|retrieval, repeat 1..5, agent an agent id")
	}
	var linked []string
	err := tx.QueryRow(r.Context(), `SELECT agents FROM authz.eval_suites WHERE tenant_id = $1 AND name = $4 AND `+suiteVisible, sub.TenantID, suiteAdmin(sub), orEmpty(sub.Roles), b.Suite).Scan(&linked)
	if err == pgx.ErrNoRows {
		return bad(http.StatusNotFound, "eval.suite_not_found", "upload the suite first")
	}
	if err != nil {
		return err
	}
	if b.Agent != "" && len(linked) > 0 && !slices.Contains(linked, b.Agent) {
		return bad(http.StatusBadRequest, "eval.suite_not_for_agent", "this suite is linked to other agents: "+strings.Join(linked, ", "))
	}
	if s.EvalBudgetUSD > 0 && b.Kind == "answer" {
		spent, err := monthCost(r, tx, sub.TenantID)
		if err != nil {
			return err
		}
		if spent >= s.EvalBudgetUSD {
			return bad(http.StatusConflict, "eval.budget_exceeded", "this month's evaluation budget is used up")
		}
	}
	var id string
	if err := tx.QueryRow(r.Context(), `INSERT INTO authz.eval_runs (tenant_id, suite, kind, ran_at, baseline, status, params, requested_by)
		VALUES ($1, $2, $3, now(), $4, 'queued', jsonb_strip_nulls(jsonb_build_object('repeat', $5::int, 'agent', nullif($7, ''))), $6) RETURNING id::text`,
		sub.TenantID, b.Suite, b.Kind, b.Baseline, b.Repeat, "user:"+sub.ID, b.Agent).Scan(&id); err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusCreated, map[string]any{"id": id})
	return nil
}

// claimEval hands the oldest queued run (and its suite CSV) to the worker.
func (s *Service) claimEval(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var id, suite, kind string
	var baseline bool
	var params []byte
	err := tx.QueryRow(r.Context(), `
		UPDATE authz.eval_runs SET status = 'running', ran_at = now(), meta = meta || jsonb_build_object('run_as', $2::text)
		 WHERE id = (SELECT id FROM authz.eval_runs WHERE tenant_id = $1 AND status = 'queued' ORDER BY created_at LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING id::text, suite, kind, baseline, params`, sub.TenantID, sub.ID).Scan(&id, &suite, &kind, &baseline, &params)
	if err == pgx.ErrNoRows {
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	if err != nil {
		return err
	}
	var body string
	if err := tx.QueryRow(r.Context(), `SELECT csv FROM authz.eval_suites WHERE tenant_id = $1 AND name = $2`, sub.TenantID, suite).Scan(&body); err != nil && err != pgx.ErrNoRows {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"id": id, "suite": suite, "kind": kind, "baseline": baseline, "params": json.RawMessage(params), "csv": body})
	return nil
}

func (s *Service) finishEval(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b struct {
		Error   string          `json:"error"`
		Meta    json.RawMessage `json:"meta"`
		Summary json.RawMessage `json:"summary"`
		Results json.RawMessage `json:"results"`
	}
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	status := "done"
	if b.Error != "" {
		status, b.Summary, b.Results = "failed", json.RawMessage(`{}`), json.RawMessage(`[]`)
	} else if !isJSON(b.Summary, '{') || !isJSON(b.Results, '[') {
		return bad(http.StatusBadRequest, "validation.invalid_params", "summary (object) and results (array), or error, required")
	}
	if !isJSON(b.Meta, '{') {
		b.Meta = json.RawMessage(`{}`)
	}
	var suite, agent string
	var from *int
	var score *float64
	err := tx.QueryRow(r.Context(), `UPDATE authz.eval_runs SET status = $3, error = nullif($4, ''), meta = meta || $5::jsonb, summary = $6, results = $7
		WHERE tenant_id = $1 AND id::text = $2 AND status = 'running'
		RETURNING suite, COALESCE(params->>'agent', ''), (params->'guard'->>'from_version')::int, (summary->>'mean_score')::float8`,
		sub.TenantID, r.PathValue("id"), status, b.Error, []byte(b.Meta), []byte(b.Summary), []byte(b.Results)).Scan(&suite, &agent, &from, &score)
	if err == pgx.ErrNoRows {
		return bad(http.StatusConflict, "eval.not_running", "run is not running (cancelled?)")
	}
	if err != nil {
		return err
	}
	if from != nil && status == "done" && score != nil { // a guarded save (P46): keep the new version or go back
		g, err := s.settleGuard(r.Context(), tx, sub, suite, agent, *from, *score)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `UPDATE authz.eval_runs SET meta = meta || jsonb_build_object('guard', $3::jsonb) WHERE tenant_id = $1 AND id::text = $2`, sub.TenantID, r.PathValue("id"), g); err != nil {
			return err
		}
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) cancelEval(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	tag, err := tx.Exec(r.Context(), `UPDATE authz.eval_runs SET status = 'failed', error = 'cancelled by ' || $3
		WHERE tenant_id = $1 AND id::text = $2 AND status IN ('queued', 'running')`, sub.TenantID, r.PathValue("id"), "user:"+sub.ID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return bad(http.StatusConflict, "eval.not_running", "run already finished")
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// markBaseline flags a finished run as the baseline later runs of the same
// suite and kind are compared with (the UI takes the latest flagged one), or
// clears the flag. No re-run needed to move the reference.
func (s *Service) markBaseline(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b struct {
		Baseline bool `json:"baseline"`
	}
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	tag, err := tx.Exec(r.Context(), `UPDATE authz.eval_runs SET baseline = $3 WHERE tenant_id = $1 AND id::text = $2 AND status = 'done'`,
		sub.TenantID, r.PathValue("id"), b.Baseline)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return bad(http.StatusConflict, "eval.not_done", "only a finished run can be a baseline")
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// listEvals: runs, newest first, paged (?limit=&cursor=; ?agent= only that agent's runs).
func (s *Service) listEvals(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	limit, cursor, err := limitCursor(r)
	if err != nil {
		return err
	}
	at, id, _ := strings.Cut(cursor, "|") // keyset over (ran_at, id)
	if cursor != "" {
		if _, err := time.Parse(time.RFC3339Nano, at); err != nil || !uuidRe.MatchString(id) {
			return bad(http.StatusBadRequest, "validation.invalid_params", "cursor is not one this endpoint returned")
		}
	}
	rows, _ := tx.Query(r.Context(), `SELECT `+evalCols+` FROM authz.eval_runs r WHERE tenant_id = $1 AND `+runVisible+`
		AND ($4 = '' OR (ran_at, id) < ($4::timestamptz, $5::uuid)) AND ($7 = '' OR COALESCE(meta->>'agent', params->>'agent') = $7)
		ORDER BY ran_at DESC, id DESC LIMIT $6`, sub.TenantID, suiteAdmin(sub), orEmpty(sub.Roles), at, nullUUID(id), limit, r.URL.Query().Get("agent"))
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (evalRun, error) { return scanEval(row, false) })
	if err != nil {
		return err
	}
	spent, err := monthCost(r, tx, sub.TenantID)
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"items": orEmpty(items), "month_cost_usd": spent, "budget_usd": s.EvalBudgetUSD,
		"next_cursor": next(items, limit, func(e evalRun) string { return e.RanAt.UTC().Format(time.RFC3339Nano) + "|" + e.ID })})
	return nil
}

func nullUUID(id string) *string {
	if id == "" {
		return nil
	}
	return &id
}

// listSuites: the question sets the caller may see, by name, paged.
func (s *Service) listSuites(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	limit, cursor, err := limitCursor(r)
	if err != nil {
		return err
	}
	type suite struct {
		Name        string    `json:"name"`
		Cases       int       `json:"cases"`
		UpdatedAt   time.Time `json:"updated_at"`
		Description string    `json:"description"`
		Agents      []string  `json:"agents"`      // empty = any agent
		AllowRoles  []string  `json:"allow_roles"` // empty = everyone who may open this page
	}
	rows, _ := tx.Query(r.Context(), `SELECT name, cases, updated_at, description, agents, allow_roles FROM authz.eval_suites
		WHERE tenant_id = $1 AND `+suiteVisible+` AND name > $4 ORDER BY name LIMIT $5`, sub.TenantID, suiteAdmin(sub), orEmpty(sub.Roles), cursor, limit)
	suites, err := pgx.CollectRows(rows, pgx.RowToStructByPos[suite])
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, page[suite]{Items: orEmpty(suites), NextCursor: next(suites, limit, func(x suite) string { return x.Name })})
	return nil
}

func (s *Service) getEval(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	e, err := scanEval(tx.QueryRow(r.Context(), `SELECT `+evalCols+`, results FROM authz.eval_runs r WHERE tenant_id = $1 AND id::text = $4 AND `+runVisible, sub.TenantID, suiteAdmin(sub), orEmpty(sub.Roles), r.PathValue("id")), true)
	if err == pgx.ErrNoRows {
		return bad(http.StatusNotFound, "eval.not_found", "no such eval run")
	}
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, e)
	return nil
}

// A suite with allow_roles is seen, run and changed only by holders of one of those roles and by
// platform_admin (P38); its runs follow it. $2 = caller is platform_admin, $3 = caller's roles.
// The worker's claim/result calls are not filtered: it has to run whatever was queued.
// ponytail: cancel and baseline go by run id alone — ids are random UUIDs a hidden list never shows.
const suiteVisible = `($2 OR allow_roles = '{}' OR allow_roles && $3)`
const runVisible = `NOT EXISTS (SELECT 1 FROM authz.eval_suites s WHERE s.tenant_id = r.tenant_id AND s.name = r.suite AND NOT ($2 OR s.allow_roles = '{}' OR s.allow_roles && $3))`

func suiteAdmin(sub Subject) bool { return slices.Contains(sub.Roles, RoleAdmin) }

// getSuite returns the questions themselves, for download.
func (s *Service) getSuite(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var csv string
	err := tx.QueryRow(r.Context(), `SELECT csv FROM authz.eval_suites WHERE tenant_id = $1 AND name = $4 AND `+suiteVisible, sub.TenantID, suiteAdmin(sub), orEmpty(sub.Roles), r.PathValue("name")).Scan(&csv)
	if err == pgx.ErrNoRows {
		return bad(http.StatusNotFound, "eval.suite_not_found", "no such suite")
	}
	if err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"name": r.PathValue("name"), "csv": csv})
	return nil
}

// putSuite stores a question set (same two CSV shapes scripts/eval.py reads) and/or its settings.
// Every field is optional on an existing suite: what is left out stays as it is.
func (s *Service) putSuite(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	var b struct {
		CSV         string   `json:"csv"`
		Description *string  `json:"description"`
		Agents      []string `json:"agents"`
		AllowRoles  []string `json:"allow_roles"`
	}
	if err := httpx.DecodeJSON(r, &b); err != nil {
		return bad(http.StatusBadRequest, "validation.invalid_params", err.Error())
	}
	name := r.PathValue("name")
	if !suiteNameRe.MatchString(name) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "name: letters, digits, . _ - (1..120)")
	}
	long := func(xs []string) bool {
		return len(xs) > 50 || slices.ContainsFunc(xs, func(x string) bool { return x == "" || len(x) > 100 })
	}
	if long(b.Agents) || long(b.AllowRoles) || (b.Description != nil && len(*b.Description) > 500) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "agents / allow_roles: at most 50 ids; description ≤ 500 bytes")
	}
	// a restricted suite can only be changed by someone who can see it; and nobody locks themselves out of it
	var visible bool
	err := tx.QueryRow(r.Context(), `SELECT `+suiteVisible+` FROM authz.eval_suites WHERE tenant_id = $1 AND name = $4 FOR UPDATE`, sub.TenantID, suiteAdmin(sub), orEmpty(sub.Roles), name).Scan(&visible)
	exists := err == nil
	switch {
	case err != nil && err != pgx.ErrNoRows:
		return err
	case exists && !visible:
		return bad(http.StatusNotFound, "eval.suite_not_found", "no such suite")
	case !exists && b.CSV == "":
		return bad(http.StatusNotFound, "eval.suite_not_found", "no such suite; upload its csv to create it")
	case len(b.AllowRoles) > 0 && !suiteAdmin(sub) && !slices.ContainsFunc(b.AllowRoles, func(x string) bool { return slices.Contains(sub.Roles, x) }):
		return bad(http.StatusBadRequest, "validation.invalid_params", "allow_roles must include one of your own roles")
	}
	cases := 0
	if b.CSV != "" {
		rd := csv.NewReader(strings.NewReader(strings.TrimPrefix(b.CSV, "\xef\xbb\xbf")))
		rd.FieldsPerRecord, rd.LazyQuotes = -1, true
		recs, err := rd.ReadAll()
		if err != nil || len(recs) < 2 {
			return bad(http.StatusBadRequest, "validation.invalid_params", "csv: a header row and at least one case are required")
		}
		if h := recs[0]; !slices.Contains(h, "question") && !(slices.Contains(h, "TITLE") && slices.Contains(h, "EXPECTED_ANSWER")) {
			return bad(http.StatusBadRequest, "validation.invalid_params", "csv header needs question,答案 or TITLE,EXPECTED_ANSWER")
		}
		cases = len(recs) - 1
	}
	if err := tx.QueryRow(r.Context(), `INSERT INTO authz.eval_suites AS e (tenant_id, name, csv, cases, description, agents, allow_roles)
		VALUES ($1, $2, $3, $4, COALESCE($5, ''), COALESCE($6::text[], '{}'), COALESCE($7::text[], '{}'))
		ON CONFLICT (tenant_id, name) DO UPDATE SET csv = CASE WHEN $3 = '' THEN e.csv ELSE $3 END, cases = CASE WHEN $3 = '' THEN e.cases ELSE $4 END,
			description = COALESCE($5, e.description), agents = COALESCE($6::text[], e.agents), allow_roles = COALESCE($7::text[], e.allow_roles)
		RETURNING cases`, sub.TenantID, name, b.CSV, cases, b.Description, b.Agents, b.AllowRoles).Scan(&cases); err != nil {
		return err
	}
	httpx.WriteJSON(w, 200, map[string]any{"name": name, "cases": cases})
	return nil
}

func (s *Service) deleteSuite(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	if _, err := tx.Exec(r.Context(), `DELETE FROM authz.eval_suites WHERE tenant_id = $1 AND name = $4 AND `+suiteVisible, sub.TenantID, suiteAdmin(sub), orEmpty(sub.Roles), r.PathValue("name")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent) // past runs keep their results
	return nil
}
