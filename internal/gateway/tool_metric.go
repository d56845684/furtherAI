package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/tools"
)

const metricRowCap = 200

// RunMetric implements tools.yaml `run_metric`: look up a certified
// kind=metric concept (platform PG), bind its named parameters, and run it on
// BizDB inside the caller's audited transaction — READ ONLY, 5s timeout, row
// cap, RLS from app.* as for every other tool. The LLM chooses a metric; it
// never supplies SQL (DESIGN §19 P11). The platform lookup is a plain SELECT
// outside the audited tx: concepts are not user data and carry no RLS.
func RunMetric(platform *pgxpool.Pool) Handler {
	return func(ctx context.Context, tx pgx.Tx, in Invocation) (Result, error) {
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
		if params, err = spec.Resolve(params); err != nil {
			return Result{}, hint("metric %q: %v", id, err)
		}
		q, args, err := tools.BindMetric(spec.SQL, params)
		if err != nil {
			return Result{}, err
		}
		for _, stmt := range []string{`SET TRANSACTION READ ONLY`, `SET LOCAL statement_timeout = '5s'`} {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				return Result{}, err
			}
		}
		rows, err := tx.Query(ctx, fmt.Sprintf(`SELECT * FROM (%s) metric LIMIT %d`, q, metricRowCap+1), args...)
		if err != nil {
			return Result{}, fmt.Errorf("metric %q: %w", id, err)
		}
		defer rows.Close()
		cols := make([]string, 0, len(rows.FieldDescriptions()))
		for _, fd := range rows.FieldDescriptions() {
			cols = append(cols, fd.Name)
		}
		var out []map[string]any
		for rows.Next() {
			vals, err := rows.Values()
			if err != nil {
				return Result{}, err
			}
			row := make(map[string]any, len(cols))
			for i, c := range cols {
				row[c] = vals[i]
			}
			out = append(out, row)
		}
		if err := rows.Err(); err != nil {
			return Result{}, fmt.Errorf("metric %q: %w", id, err)
		}
		truncated := len(out) > metricRowCap
		if truncated {
			out = out[:metricRowCap]
		}
		data := map[string]any{"metric": id, "label": label, "params": params, "columns": cols, "rows": orEmptyRows(out), "truncated": truncated}
		if len(spec.Columns) > 0 {
			data["column_info"] = spec.Columns // units and meaning, so the answer does not guess them
		}
		return Result{Data: data, ResourceIDs: []string{id}}, nil
	}
}

func orEmptyRows(r []map[string]any) []map[string]any {
	if r == nil {
		return []map[string]any{}
	}
	return r
}
