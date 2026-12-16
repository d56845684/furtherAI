package authz

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/dlp"
	"github.com/ikala/agent-platform/internal/httpx"
)

// Observability (P24): the 「可觀測性」 page is our own front end over Langfuse.
// Nothing is recorded here — bff, LiteLLM and gateway already export every
// turn as one OTel trace (docs/06) — this endpoint reads it back through
// Langfuse's public API and shapes it per turn: LLM and tool steps with time,
// tokens and cost. RoleDeveloper or RoleAdmin: rows cross users.
//
// What Langfuse has is what you get: question text and tool arguments exist
// only when OTEL_CAPTURE_CONTENT is on; cost needs a Langfuse model definition
// for the alias (scripts/langfuse-models.sh). Questions and arguments are
// masked here before they leave; tool output is reduced to its length.
// ponytail: three list calls per page load (turns, generations, tools), no
// cache; narrow the window or cache when the page gets slow.
const RoleDeveloper = "developer"

// Langfuse is the read side of the trace store. Zero value = not configured.
type Langfuse struct {
	URL, PublicKey, SecretKey string
	PublicURL                 string // browser-facing base for "open in Langfuse"; optional
	HTTP                      *http.Client
}

type lfObs struct {
	ID        string          `json:"id"`
	ParentID  string          `json:"parentObservationId"`
	Metadata  map[string]any  `json:"metadata"`
	TraceID   string          `json:"traceId"`
	ProjectID string          `json:"projectId"`
	Type      string          `json:"type"`
	Name      string          `json:"name"`
	Start     time.Time       `json:"startTime"`
	Latency   float64         `json:"latency"` // seconds
	SessionID string          `json:"sessionId"`
	UserID    string          `json:"userId"`
	Level     string          `json:"level"`
	Model     string          `json:"model"`
	Input     json.RawMessage `json:"input"`
	Output    json.RawMessage `json:"output"`
	InTok     float64         `json:"inputUsage"`
	OutTok    float64         `json:"outputUsage"`
	Cost      *float64        `json:"totalCost"`
}

// list pages through /api/public/v2/observations until it has `max` rows or runs out.
func (l Langfuse) list(ctx context.Context, q url.Values, max int) ([]lfObs, error) {
	hc := l.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	var out []lfObs
	for page := 0; page < 10 && len(out) < max; page++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.URL+"/api/public/v2/observations?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.SetBasicAuth(l.PublicKey, l.SecretKey)
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		var body struct {
			Data []lfObs `json:"data"`
			Meta struct {
				Cursor string `json:"cursor"`
			} `json:"meta"`
			Message string `json:"message"`
		}
		err = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("langfuse: status %d %s", resp.StatusCode, body.Message)
		}
		out = append(out, body.Data...)
		if body.Meta.Cursor == "" || len(body.Data) == 0 {
			break
		}
		q.Set("cursor", body.Meta.Cursor)
	}
	return out, nil
}

type traceStep struct {
	ID          string   `json:"id"`   // Langfuse observation id; key into GET /v1/admin/traces/{trace_id}
	Type        string   `json:"type"` // llm | tool
	Name        string   `json:"name,omitempty"`
	At          int64    `json:"at_ms"` // offset from the turn's start
	Ms          int64    `json:"ms"`
	TokensIn    int      `json:"tokens_in,omitempty"`
	TokensOut   int      `json:"tokens_out,omitempty"`
	CostUSD     *float64 `json:"cost_usd,omitempty"`
	Calls       []string `json:"calls,omitempty"` // llm: the tools that ran right after it
	Args        string   `json:"args,omitempty"`
	Status      string   `json:"status,omitempty"`
	ResultChars int      `json:"result_chars,omitempty"`
	Version     string   `json:"version,omitempty"` // tool: the version that ran, when it was not the default (from the audit log)
}

// mergedTools is the span ADK v2 wraps around tool calls the model asked for in one
// go; the calls themselves have their own spans, so it is not a step.
const mergedTools = "(merged tools)"

// toolStatus reads the status the gateway (or bff, for a refusal) put in a tool
// span's output: "" when the output is not that shape or says ok.
func toolStatus(out json.RawMessage) string {
	var text string
	if json.Unmarshal(out, &text) == nil { // Langfuse hands the output back as a JSON string
		out = json.RawMessage(text)
	}
	var v struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(out, &v)
	switch v.Status {
	case "", "ok":
		return ""
	case "confirmation_required", "awaiting_approver":
		return "awaiting_confirmation"
	}
	return v.Status
}

// toolRun is what the audit log knows about one tool call that the trace does not (P37).
type toolRun struct {
	tool, version, outcome string
	cost                   *float64 // models the tool itself called (search_evidence's scorer)
}

type turnTrace struct {
	TraceID    string      `json:"trace_id"`
	TraceURL   string      `json:"trace_url,omitempty"`
	UserID     string      `json:"user_id"`
	UserName   *string     `json:"user_name"`
	ChatID     string      `json:"chat_id"`
	AgentID    string      `json:"agent_id"`
	AgentVer   int         `json:"agent_version,omitempty"`    // turns before P37 have none
	Echo       bool        `json:"instruction_echo,omitempty"` // the answer repeated the agent's prompt (P32)
	ToolCost   *float64    `json:"tool_cost_usd,omitempty"`    // part of cost_usd spent inside tools
	StartedAt  time.Time   `json:"started_at"`
	DurationMs int64       `json:"duration_ms"`
	Model      string      `json:"model"`
	TokensIn   int         `json:"tokens_in"`
	TokensOut  int         `json:"tokens_out"`
	CostUSD    *float64    `json:"cost_usd"` // nil = Langfuse has no price for the model
	Failed     bool        `json:"failed"`
	Question   string      `json:"question"`
	Steps      []traceStep `json:"steps"`
}

func (s *Service) traceRoutes(mux *http.ServeMux, requireUser func(http.Handler) http.Handler) {
	mux.Handle("GET /v1/admin/traces", requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.admin(w, r, RoleAdmin+"|"+RoleDeveloper, s.listTraces)
	})))
	mux.Handle("GET /v1/admin/traces/{trace_id}", requireUser(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.admin(w, r, RoleAdmin+"|"+RoleDeveloper, s.traceDetail)
	})))
}

// text unwraps a JSON string (Langfuse stores span input as one) and masks it.
func traceText(raw json.RawMessage, n int) string {
	var v string
	if json.Unmarshal(raw, &v) != nil {
		v = string(raw)
	}
	if v == "null" {
		return ""
	}
	if utf8.RuneCountInString(v) > n {
		v = string([]rune(v)[:n]) + "…"
	}
	v, _ = dlp.MaskText(v, dlp.Confidential)
	return v
}

// listTraces: the latest chat turns (?limit=, default 50, max 200; ?chat_id= one session; ?agent= ?user_id= ?from= ?to= filters).
func (s *Service) listTraces(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	if s.Langfuse.URL == "" {
		return bad(http.StatusServiceUnavailable, "observability.not_configured", "LANGFUSE_URL is not set")
	}
	limit, cursor, err := limitCursor(r)
	if err != nil {
		return err
	}
	var before time.Time // cursor = start time of the oldest turn already shown
	if cursor != "" {
		if before, err = time.Parse(time.RFC3339Nano, cursor); err != nil {
			return bad(http.StatusBadRequest, "validation.invalid_params", "cursor is not one this endpoint returned")
		}
	}
	if r.URL.Query().Get("limit") == "" || limit > 200 {
		limit = 50
	}
	ctx := r.Context()
	q := url.Values{"type": {"SPAN"}, "name": {"chat turn"}, "fields": {"core,basic,io,metadata"}, "limit": {fmt.Sprint(limit)}}
	if c := r.URL.Query().Get("chat_id"); c != "" {
		q.Set("sessionId", c)
	}
	// filters (P40): ?agent= ?user_id= ?from= ?to= (RFC 3339), all applied by Langfuse so pages stay full
	agent, user := r.URL.Query().Get("agent"), r.URL.Query().Get("user_id")
	if (agent != "" && !toolNameRe.MatchString(agent)) || (user != "" && !idRe.MatchString(user)) {
		return bad(http.StatusBadRequest, "validation.invalid_params", "agent: an agent id; user_id: a subject id")
	}
	if agent != "" {
		f, _ := json.Marshal([]map[string]any{{"type": "stringObject", "column": "metadata", "key": "attributes.agent.id", "operator": "=", "value": agent}})
		q.Set("filter", string(f))
	}
	if user != "" {
		q.Set("userId", user)
	}
	for k, name := range map[string]string{"from": "fromStartTime", "to": "toStartTime"} {
		if v := r.URL.Query().Get(k); v != "" {
			at, err := time.Parse(time.RFC3339, v)
			if err != nil {
				return bad(http.StatusBadRequest, "validation.invalid_params", k+" must be an RFC 3339 time")
			}
			if k == "to" && cursor != "" && before.Before(at) {
				continue // the cursor is already further back than `to`
			}
			q.Set(name, at.UTC().Format(time.RFC3339Nano))
		}
	}
	if cursor != "" && q.Get("toStartTime") == "" {
		q.Set("toStartTime", before.UTC().Format(time.RFC3339Nano))
	}
	turns, err := s.Langfuse.list(ctx, q, limit)
	if err != nil {
		return bad(http.StatusBadGateway, "observability.unavailable", err.Error())
	}
	if len(turns) > limit {
		turns = turns[:limit]
	}
	if cursor != "" { // whether Langfuse's upper bound is inclusive or not, a turn is never shown twice
		turns = slices.DeleteFunc(turns, func(t lfObs) bool { return !t.Start.Before(before) })
	}
	var nextCursor *string
	items := make([]turnTrace, 0, len(turns))
	if len(turns) > 0 {
		oldest, newest := turns[0].Start, turns[0].Start
		for _, t := range turns {
			if t.Start.Before(oldest) {
				oldest = t.Start
			}
			if t.Start.After(newest) {
				newest = t.Start
			}
		}
		if len(turns) >= limit {
			c := oldest.UTC().Format(time.RFC3339Nano)
			nextCursor = &c
		}
		// every LLM and tool span since the oldest turn shown, grouped by trace
		steps := map[string][]lfObs{}
		for _, typ := range []string{"GENERATION", "TOOL", "AGENT"} {
			obs, err := s.Langfuse.list(ctx, url.Values{"type": {typ}, "fields": {"core,basic,io,usage,model"}, "limit": {"1000"},
				"fromStartTime": {oldest.Add(-time.Second).UTC().Format(time.RFC3339)},
				// ponytail: a turn's steps are assumed to start within 15 minutes of it; this keeps an old page from reading everything since
				"toStartTime": {newest.Add(15 * time.Minute).UTC().Format(time.RFC3339)}}, 5000)
			if err != nil {
				return bad(http.StatusBadGateway, "observability.unavailable", err.Error())
			}
			for _, o := range obs {
				steps[o.TraceID] = append(steps[o.TraceID], o)
			}
		}
		// tool versions and tool-side model cost live in the audit log, joined by the turn's request id
		reqID := func(t lfObs) string { v, _ := t.Metadata["attributes.request.id"].(string); return v }
		runs := map[string][]toolRun{}
		if s.AuditDB != nil {
			ids := []string{}
			for _, t := range turns {
				if uuidRe.MatchString(reqID(t)) {
					ids = append(ids, reqID(t))
				}
			}
			rows, err := s.AuditDB.Query(ctx, `SELECT request_id::text, tool, COALESCE(details->>'version', ''), CASE action WHEN 'tool.confirm_required' THEN 'awaiting_confirmation' ELSE outcome END, (details->'run'->>'cost_usd')::float8
				FROM audit.events WHERE request_id = ANY($1::uuid[]) AND action IN ('tool.invoke', 'authz.denied', 'tool.limit', 'tool.confirm_required') AND tool IS NOT NULL AND tenant_id = $2 ORDER BY occurred_at, id`, ids, sub.TenantID)
			if err != nil {
				return err
			}
			var id string
			var tr toolRun
			if _, err := pgx.ForEachRow(rows, []any{&id, &tr.tool, &tr.version, &tr.outcome, &tr.cost}, func() error { runs[id] = append(runs[id], tr); return nil }); err != nil {
				return err
			}
		}
		names, foreign := map[string]*string{}, map[string]bool{}
		for _, t := range turns {
			tt := turnTrace{TraceID: t.TraceID, UserID: t.UserID, ChatID: t.SessionID, StartedAt: t.Start, DurationMs: int64(t.Latency * 1000),
				Failed: t.Level == "ERROR", Question: traceText(t.Input, 500), Steps: []traceStep{}}
			if s.Langfuse.PublicURL != "" {
				tt.TraceURL = s.Langfuse.PublicURL + "/project/" + t.ProjectID + "/traces/" + t.TraceID
			}
			// Langfuse has no notion of our tenants: only turns of users in the caller's tenant are shown
			if _, ok := names[t.UserID]; !ok {
				var n *string
				if tx.QueryRow(ctx, `SELECT display_name FROM authz.subjects WHERE id = $1 AND tenant_id = $2`, t.UserID, sub.TenantID).Scan(&n) == nil {
					names[t.UserID] = n
				} else {
					foreign[t.UserID] = true
				}
			}
			if foreign[t.UserID] {
				continue
			}
			tt.UserName = names[t.UserID]
			if v, ok := t.Metadata["attributes.agent.version"].(float64); ok {
				tt.AgentVer = int(v)
			}
			tt.Echo, _ = t.Metadata["attributes.instruction_echo"].(bool)
			left := runs[reqID(t)]
			obs := steps[t.TraceID]
			sort.Slice(obs, func(i, j int) bool { return obs[i].Start.Before(obs[j].Start) })
			var cost float64
			priced := false
			for _, o := range obs {
				st := traceStep{ID: o.ID, At: o.Start.Sub(t.Start).Milliseconds(), Ms: int64(o.Latency * 1000)}
				if o.Type == "AGENT" {
					tt.AgentID = strings.TrimPrefix(o.Name, "invoke_agent ")
					continue
				}
				if o.Name == mergedTools {
					continue
				}
				if o.Type == "GENERATION" {
					st.Type, st.TokensIn, st.TokensOut, st.CostUSD = "llm", int(o.InTok), int(o.OutTok), o.Cost
					tt.TokensIn, tt.TokensOut, tt.Model = tt.TokensIn+st.TokensIn, tt.TokensOut+st.TokensOut, o.Model
					if o.Cost != nil {
						cost, priced = cost+*o.Cost, true
					}
				} else {
					st.Type, st.Name, st.Args, st.Status = "tool", o.Name, traceText(o.Input, 600), "ok"
					st.ResultChars = utf8.RuneCount(o.Output)
					if o.Level == "ERROR" {
						st.Status = "error"
					}
					if own := toolStatus(o.Output); own != "" { // what the gateway answered this very call
						st.Status = own
					}
					// ponytail: the k-th audit row of a tool (ran, refused by policy or a limit, or held for the
					// user's confirmation) is taken as its k-th span; a call refused before authz (bad arguments,
					// unknown tool) has a span and no row, which shifts version / cost of later calls of that tool
					// in the same turn. The status does not shift: it comes from the span's own output first.
					if i := slices.IndexFunc(left, func(x toolRun) bool { return x.tool == o.Name }); i >= 0 {
						st.Version, st.CostUSD = left[i].version, left[i].cost
						// the tool span is "ok" whenever the HTTP call returned; what happened is in the audit log
						if oc := left[i].outcome; st.Status == "ok" && oc != "" && oc != audit.OutcomeSuccess {
							st.Status = oc
						}
						if c := left[i].cost; c != nil {
							cost, priced = cost+*c, true
							if tt.ToolCost == nil {
								tt.ToolCost = new(float64)
							}
							*tt.ToolCost += *c
						}
						left = slices.Delete(left, i, i+1)
					}
					// the LLM step just before a run of tools is the one that asked for them
					for i := len(tt.Steps) - 1; i >= 0; i-- {
						if tt.Steps[i].Type == "llm" {
							tt.Steps[i].Calls = append(tt.Steps[i].Calls, o.Name)
							break
						}
					}
				}
				tt.Steps = append(tt.Steps, st)
			}
			if priced {
				tt.CostUSD = &cost
			}
			items = append(items, tt)
		}
	}
	httpx.WriteJSON(w, 200, map[string]any{"items": items, "next_cursor": nextCursor, "langfuse_url": s.Langfuse.PublicURL})
	return nil
}

// traceChild is one span underneath an LLM or tool step: the HTTP calls it made
// and the handlers that served them (authorize, embeddings, the tool itself).
type traceChild struct {
	Depth   int    `json:"depth"`
	Label   string `json:"label"`
	Service string `json:"service,omitempty"`
	At      int64  `json:"at_ms"`
	Ms      int64  `json:"ms"`
	SelfMs  int64  `json:"self_ms"` // its own time: duration minus its direct children (e.g. the DB query inside a tool handler)
}

// traceDetail: what happened inside each step of one turn, keyed by step id.
// Loaded when someone unfolds a step, so the list stays three calls.
// ponytail: only what the services export — HTTP client/server spans. PG
// queries are not instrumented, so database time shows up as a handler's self time.
func (s *Service) traceDetail(w http.ResponseWriter, r *http.Request, sub Subject, tx pgx.Tx) error {
	if s.Langfuse.URL == "" {
		return bad(http.StatusServiceUnavailable, "observability.not_configured", "LANGFUSE_URL is not set")
	}
	obs, err := s.Langfuse.list(r.Context(), url.Values{"traceId": {r.PathValue("trace_id")}, "fields": {"core,basic,metadata"}, "limit": {"100"}}, 500)
	if err != nil {
		return bad(http.StatusBadGateway, "observability.unavailable", err.Error())
	}
	var start time.Time
	owner := ""
	kids := map[string][]lfObs{}
	for _, o := range obs {
		if o.Name == "chat turn" {
			start, owner = o.Start, o.UserID
		}
		kids[o.ParentID] = append(kids[o.ParentID], o)
	}
	var inTenant bool
	if err := tx.QueryRow(r.Context(), `SELECT EXISTS (SELECT 1 FROM authz.subjects WHERE id = $1 AND tenant_id = $2)`, owner, sub.TenantID).Scan(&inTenant); err != nil {
		return err
	}
	if !inTenant {
		return bad(http.StatusNotFound, "observability.not_found", "no such trace")
	}
	str := func(o lfObs, k string) string { v, _ := o.Metadata[k].(string); return v }
	steps := map[string][]traceChild{}
	var walk func(step string, o lfObs, depth int)
	walk = func(step string, o lfObs, depth int) {
		cs := kids[o.ID]
		sort.Slice(cs, func(i, j int) bool { return cs[i].Start.Before(cs[j].Start) })
		for _, c := range cs {
			ms := int64(c.Latency * 1000)
			self := ms
			for _, g := range kids[c.ID] {
				self -= int64(g.Latency * 1000)
			}
			label := c.Name
			if u := str(c, "attributes.url.full"); u != "" { // outgoing call: say where to
				if p, err := url.Parse(u); err == nil {
					label = strings.TrimPrefix(c.Name, "HTTP ") + " → " + p.Host + p.Path
				}
			}
			steps[step] = append(steps[step], traceChild{Depth: depth, Label: label, Service: str(c, "resourceAttributes.service.name"),
				At: c.Start.Sub(start).Milliseconds(), Ms: ms, SelfMs: max(self, 0)})
			walk(step, c, depth+1)
		}
	}
	for _, o := range obs {
		if (o.Type == "GENERATION" || o.Type == "TOOL") && o.Name != mergedTools {
			steps[o.ID] = []traceChild{}
			walk(o.ID, o, 0)
		}
	}
	httpx.WriteJSON(w, 200, map[string]any{"steps": steps})
	return nil
}
