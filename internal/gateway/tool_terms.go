package gateway

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/tools"
)

// SearchTerms implements tools.yaml `search_terms`: certified concepts of the
// caller's tenant matching the query (label / id / synonyms / description), with
// how many documents *visible to the caller* carry each one. The doc count goes
// through kb.chunks, so RLS applies and no hidden document is confirmed.
// Empty query, or a query that matches nothing, → the whole certified tree
// (≤ 100 nodes) with matched=false so the model picks from the list. Metrics
// also list their parameter names.
func SearchTerms(ctx context.Context, tx pgx.Tx, in Invocation) (Result, error) {
	q, _ := in.Args["query"].(string)
	q = strings.TrimSpace(q)
	terms, err := searchTerms(ctx, tx, in.Subject.TenantID, q)
	if err != nil {
		return Result{}, err
	}
	matched := true
	if len(terms) == 0 && q != "" {
		// ponytail: substring match misses most natural-language queries ("已付款訂單總金額");
		// fall back to the whole certified tree so the model can pick. Embedding match if the tree outgrows a prompt.
		matched = false
		if terms, err = searchTerms(ctx, tx, in.Subject.TenantID, ""); err != nil {
			return Result{}, err
		}
	}
	ids := make([]string, len(terms))
	for i, t := range terms {
		ids[i] = t.ID
	}
	return Result{Data: map[string]any{"query": q, "matched": matched, "terms": terms}, ResourceIDs: ids}, nil
}

type term struct {
	ID          string   `json:"id"`
	Path        string   `json:"path"`
	Label       string   `json:"label"`
	Synonyms    []string `json:"synonyms"`
	Description string   `json:"description"`
	Kind        string   `json:"kind"`
	Params      []string `json:"params,omitempty"` // metric placeholders the caller must fill
	Documents   int      `json:"documents"`
}

func searchTerms(ctx context.Context, tx pgx.Tx, tenant, q string) ([]term, error) {
	rows, err := tx.Query(ctx, `
		SELECT k.id, k.path::text, k.label, k.synonyms, k.description, k.kind, coalesce(k.mapping->>'sql', ''),
		       (SELECT count(DISTINCT c.doc_id) FROM kb.doc_labels l JOIN kb.chunks c ON c.doc_id = l.doc_id
		         WHERE l.tenant_id = k.tenant_id AND l.concept_id = k.id AND l.source = 'manual')
		  FROM kb.concepts k
		 WHERE k.tenant_id = $1 AND k.status = 'certified'
		   AND ($2 = '' OR k.id ILIKE '%' || $2 || '%' OR k.label ILIKE '%' || $2 || '%' OR k.description ILIKE '%' || $2 || '%'
		        OR EXISTS (SELECT 1 FROM unnest(k.synonyms) s WHERE s ILIKE '%' || $2 || '%'))
		 ORDER BY k.path LIMIT 100`, tenant, q)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (term, error) {
		var t term
		var sql string
		err := row.Scan(&t.ID, &t.Path, &t.Label, &t.Synonyms, &t.Description, &t.Kind, &sql, &t.Documents)
		if t.Kind == "metric" {
			t.Params = tools.MetricParams(sql)
		}
		return t, err
	})
}
