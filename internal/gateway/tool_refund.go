package gateway

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// RefundOrder implements tools.yaml `refund_order` (risk: high). It only ever
// runs from Confirm, so the tx carries app.approval_id — which the
// business.orders UPDATE policy's WITH CHECK demands (migration 0009). The
// USING clause limits it to the user's own department. ponytail: full-amount
// status flip only; partial refunds / ledger entries are the business system's job.
func RefundOrder(ctx context.Context, tx pgx.Tx, in Invocation) (Result, error) {
	orderID, _ := in.Args["order_id"].(string)
	amount, _ := in.Args["amount"].(float64)
	reason, _ := in.Args["reason"].(string)

	var id, customer, status string
	var orderAmount float64
	err := tx.QueryRow(ctx, `
		UPDATE business.orders SET status = 'refunded'
		 WHERE id = $1 AND status = 'paid' AND amount >= $2
		 RETURNING id::text, customer_id, amount::float8, status`, orderID, amount).Scan(&id, &customer, &orderAmount, &status)
	if err == nil {
		return Result{Data: map[string]any{"refunded": true, "order_id": id, "customer_id": customer, "amount": amount, "order_amount": orderAmount, "reason": reason}, ResourceIDs: []string{id}}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Result{}, err
	}
	// explain why, within what RLS lets this user see
	var cur string
	switch err := tx.QueryRow(ctx, `SELECT status, amount::float8 FROM business.orders WHERE id = $1`, orderID).Scan(&cur, &orderAmount); {
	case errors.Is(err, pgx.ErrNoRows):
		return Result{Data: map[string]any{"refunded": false, "order_id": orderID, "reason": "order not found or not accessible"}}, nil
	case err != nil:
		return Result{}, err
	case cur != "paid":
		return Result{Data: map[string]any{"refunded": false, "order_id": orderID, "reason": fmt.Sprintf("order status is %s, only paid orders can be refunded", cur)}, ResourceIDs: []string{orderID}}, nil
	default:
		return Result{Data: map[string]any{"refunded": false, "order_id": orderID, "reason": fmt.Sprintf("amount %.2f exceeds order amount %.2f", amount, orderAmount)}, ResourceIDs: []string{orderID}}, nil
	}
}
