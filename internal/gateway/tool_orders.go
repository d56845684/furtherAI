package gateway

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// QueryOrders implements tools.yaml `query_orders`. Note there is no tenant /
// dept / owner predicate: RLS on business.orders (migration 0009) applies it
// from the app.* variables set by audit.set_context. A handler that forgot a
// WHERE clause would still be safe — that is the point (DESIGN §3 line 3).
func QueryOrders(ctx context.Context, tx pgx.Tx, in Invocation) (Result, error) {
	limit := 20
	if v, ok := in.Args["limit"].(float64); ok {
		limit = int(v)
	}
	customer, _ := in.Args["customer_id"].(string)
	status, _ := in.Args["status"].(string)

	rows, err := tx.Query(ctx, `
		SELECT id::text, customer_id, dept_id, amount::float8, currency, status, card_last4, created_at
		  FROM business.orders
		 WHERE ($1 = '' OR customer_id = $1)
		   AND ($2 = '' OR status = $2)
		 ORDER BY created_at DESC
		 LIMIT $3`, customer, status, limit)
	if err != nil {
		return Result{}, err
	}
	type order struct {
		ID         string    `json:"id"`
		CustomerID string    `json:"customer_id"`
		DeptID     string    `json:"dept_id"`
		Amount     float64   `json:"amount"`
		Currency   string    `json:"currency"`
		Status     string    `json:"status"`
		CardLast4  *string   `json:"card_last4,omitempty"`
		CreatedAt  time.Time `json:"created_at"`
	}
	orders, err := pgx.CollectRows(rows, pgx.RowToStructByPos[order])
	if err != nil {
		return Result{}, err
	}
	out := make([]any, len(orders))
	ids := make([]string, len(orders))
	for i, o := range orders {
		out[i], ids[i] = o, o.ID
	}
	return Result{Data: out, ResourceIDs: ids}, nil
}
