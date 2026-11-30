package gateway

import (
	"context"
	"errors"
	"fmt"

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
		var sql, label string
		err := platform.QueryRow(ctx, `SELECT mapping->>'sql', label FROM kb.concepts WHERE tenant_id = $1 AND id = $2 AND kind = 'metric' AND status = 'certified'`,
			in.Subject.TenantID, id).Scan(&sql, &label)
		if errors.Is(err, pgx.ErrNoRows) {
			return Result{}, fmt.Errorf("metric %q not found or not certified", id)
		}
		if err != nil {
			return Result{}, err
		}
		if err := tools.CheckMetricSQL(sql); err != nil { // re-check: the DB row could have been edited by hand
			return Result{}, fmt.Errorf("metric %q rejected: %w", id, err)
		}
		q, args, err := tools.BindMetric(sql, params)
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
		return Result{
			Data:        map[string]any{"metric": id, "label": label, "columns": cols, "rows": orEmptyRows(out), "truncated": truncated},
			ResourceIDs: []string{id},
		}, nil
	}
}

func orEmptyRows(r []map[string]any) []map[string]any {
	if r == nil {
		return []map[string]any{}
	}
	return r
}
