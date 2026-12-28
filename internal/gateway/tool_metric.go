package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/sources"
	"github.com/ikala/agent-platform/internal/tools"
)

const metricRowCap = 200

// RunMetric implements tools.yaml `run_metric`: look up a certified
// kind=metric concept (platform PG), bind its named parameters, and hand the
// SQL to the data source the metric names (internal/sources, P63). The source
// runs it as the caller — read only, 5 s, row cap — and how the caller's
// identity reaches the rows is the connector's business, not this handler's.
// The LLM chooses a metric; it never supplies SQL (DESIGN §19 P11).
//
// Every result says where it came from (P64): the source, the tables the SQL
// reads (recorded when the metric was certified), when it was queried and, if
// the metric declares freshness_sql, how current the data is. The same facts
// go to the audit event, so "which tables fed this answer" has an answer.
//
// ponytail: the handler's own transaction (opened by Invoke on BizDB) sits idle
// while the source runs its own; a handler kind without one when that costs.
func RunMetric(platform *pgxpool.Pool, srcs *sources.Manager) Handler {
	return func(ctx context.Context, _ pgx.Tx, in Invocation) (Result, error) {
		id, _ := in.Args["metric"].(string)
		params := map[string]string{}
		if raw, ok := in.Args["params"].([]any); ok {
			for _, p := range raw {
				m, _ := p.(map[string]any)
				n, _ := m["name"].(string)
				v, _ := m["value"].(string)
				params[n] = v
			}
		}
		// hint is a caller mistake the model can fix: it travels back as the tool
		// result's detail instead of the generic "tool execution failed" (P19).
		hint := func(format string, a ...any) error {
			return &Failure{"validation.invalid_params", fmt.Sprintf(format, a...), http.StatusBadRequest, nil}
		}
		var mapping, label string
		err := platform.QueryRow(ctx, `SELECT mapping::text, label FROM kb.concepts WHERE tenant_id = $1 AND id = $2 AND kind = 'metric' AND status = 'certified'`,
			in.Subject.TenantID, id).Scan(&mapping, &label)
		if errors.Is(err, pgx.ErrNoRows) {
			return Result{}, hint("metric %q not found or not certified; call search_terms to list the metrics (kind=metric)", id)
		}
		if err != nil {
			return Result{}, err
		}
		spec, err := tools.ParseMetricSpec([]byte(mapping)) // re-check: the DB row could have been edited by hand
		if err != nil {
			return Result{}, fmt.Errorf("metric %q rejected: %w", id, err)
		}
		src, err := srcs.Get(ctx, in.Subject.TenantID, spec.SourceID())
		if err != nil { // removed, disabled or unreachable: not something the model can fix by retrying
			return Result{}, fmt.Errorf("metric %q: source %q: %w", id, spec.SourceID(), err)
		}
		// certification checked this already; the row could have been edited since
		if err := spec.CheckIsolation(src.Isolation() == sources.IsolationRLS); err != nil {
			return Result{}, fmt.Errorf("metric %q rejected: %w", id, err)
		}
		if params, err = spec.Resolve(params); err != nil {
			return Result{}, hint("metric %q: %v", id, err)
		}
		// who is asking, from the verified token — the model has no say in these
		caller := map[string]string{"caller_tenant": in.Subject.TenantID, "caller_user": in.Subject.ID, "caller_depts": strings.Join(in.Subject.DeptIDs, ",")}
		q, args, err := tools.BindMetric(spec.SQL, params, caller, src.Placeholder)
		if err != nil {
			return Result{}, err
		}
		queried := time.Now().UTC()
		res, err := src.Query(ctx, sources.Query{Audit: in.Audit, SQL: q, Args: args, Limit: metricRowCap, Timeout: 5 * time.Second, FreshnessSQL: spec.FreshnessSQL})
		switch {
		case errors.Is(err, sources.ErrBusy): // the model can say so; retrying in a loop would not help
			return Result{}, &Failure{"source.busy", "the data source " + src.Config().Label + " is busy with other queries; try again in a moment", http.StatusTooManyRequests, nil}
		case errors.Is(err, sources.ErrQuota):
			return Result{}, &Failure{"source.quota_exceeded", "the data source " + src.Config().Label + " has reached its daily query limit; it resets at 00:00 UTC", http.StatusTooManyRequests, nil}
		case err != nil:
			return Result{}, fmt.Errorf("metric %q: %w", id, err)
		}
		truncated := len(res.Rows) > metricRowCap
		if truncated {
			res.Rows = res.Rows[:metricRowCap]
		}
		cfg := src.Config()
		lineage := map[string]any{"source": cfg.ID, "source_label": cfg.Label, "tables": orEmpty(spec.Tables), "queried_at": queried}
		if res.AsOf != nil {
			lineage["data_as_of"] = res.AsOf.UTC()
		}
		data := map[string]any{"metric": id, "label": label, "params": params, "columns": res.Columns, "rows": orEmptyRows(res.Rows), "truncated": truncated, "lineage": lineage}
		if len(spec.Columns) > 0 {
			data["column_info"] = spec.Columns // units and meaning, so the answer does not guess them
		}
		return Result{Data: data, ResourceIDs: []string{id}, Details: map[string]any{"lineage": lineage, "source_kind": cfg.Kind, "isolation": src.Isolation(), "rows": len(res.Rows)}}, nil
	}
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func orEmptyRows(r []map[string]any) []map[string]any {
	if r == nil {
		return []map[string]any{}
	}
	return r
}
