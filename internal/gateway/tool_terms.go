package gateway

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/tools"
)

// SearchTerms implements tools.yaml `search_terms`: certified concepts of the
// caller's tenant matching the query, with their subtrees — a match on 訂單
// brings its metrics along. Matching goes both ways: the query is part of a
// label / id / synonym / description / example question, or one of those is
// part of the query, so a whole sentence still finds its concept. Each has
// how many documents *visible to the caller* carry each one. The doc count goes
// through kb.chunks, so RLS applies and no hidden document is confirmed.
// Empty query, or a query that matches nothing, → the whole certified tree
// (≤ 100 nodes) with matched=false so the model picks from the list. Metrics
// Rules (kind=rule, P20) are business rules in the description: they come with
// the subtree they hang under, and root-level rules with every match. Metrics
// carry their contract: parameters (meaning, allowed values, default),
// result columns (meaning, unit) and example questions (P19).
func SearchTerms(ctx context.Context, tx pgx.Tx, in Invocation) (Result, error) {
	q, _ := in.Args["query"].(string)
	q = strings.TrimSpace(q)
	terms, err := searchTerms(ctx, tx, in.Subject.TenantID, q)
	if err != nil {
		return Result{}, err
	}
	matched := true
	if len(terms) == 0 && q != "" {
		// ponytail: two-way substring match, no embeddings; a sentence that shares no
		// label/synonym/example falls back to the whole certified tree so the model
		// can pick. Embedding match if the tree outgrows a prompt.
		matched = false
		if terms, err = searchTerms(ctx, tx, in.Subject.TenantID, ""); err != nil {
			return Result{}, err
		}
	}
	ids := make([]string, len(terms))
	out := make([]any, len(terms))
	for i, t := range terms {
		ids[i], out[i] = t.ID, t
		// The no-match fallback is a pick-list, and the whole tree with synonyms and
		// descriptions was ~20k chars that the model then carried through every
		// following call of the turn. Topics and entities shrink to id + label; the
		// few metrics and rules keep their contract and text.
		if !matched && (t.Kind == "topic" || t.Kind == "entity") {
			out[i] = map[string]string{"id": t.ID, "label": t.Label, "kind": t.Kind}
		}
	}
	return Result{Data: map[string]any{"query": q, "matched": matched, "terms": out}, ResourceIDs: ids}, nil
}

type term struct {
	ID          string                        `json:"id"`
	Path        string                        `json:"path"`
	Label       string                        `json:"label"`
	Synonyms    []string                      `json:"synonyms"`
	Description string                        `json:"description"`
	Kind        string                        `json:"kind"`
	Params      []termParam                   `json:"params,omitempty"` // metric placeholders, in SQL order
	Columns     map[string]tools.MetricColumn `json:"columns,omitempty"`
	Examples    []string                      `json:"examples,omitempty"`
	Documents   int                           `json:"documents"`
}

type termParam struct {
	Name string `json:"name"`
	tools.MetricParam
	Required bool `json:"required"` // false = has a default, may be omitted
}

func searchTerms(ctx context.Context, tx pgx.Tx, tenant, q string) ([]term, error) {
	rows, err := tx.Query(ctx, `
		WITH hit AS (
		  -- a rule governs the concept it hangs under, so a hit on a rule brings that concept's subtree
		  SELECT CASE WHEN k.kind = 'rule' AND nlevel(k.path) > 1 THEN subpath(k.path, 0, -1) ELSE k.path END AS path FROM kb.concepts k
		   WHERE k.tenant_id = $1 AND k.status = 'certified' AND $2 <> ''
		     AND (k.id ILIKE '%' || $2 || '%' OR k.description ILIKE '%' || $2 || '%'
		          OR EXISTS (SELECT 1 FROM unnest(k.label || k.synonyms || ARRAY(
		                       SELECT jsonb_array_elements_text(CASE WHEN jsonb_typeof(k.mapping->'examples') = 'array' THEN k.mapping->'examples' ELSE '[]' END))) s
		                      WHERE s ILIKE '%' || $2 || '%' OR strpos(lower($2), lower(s)) > 0)))
		SELECT k.id, k.path::text, k.label, k.synonyms, k.description, k.kind, k.mapping::text,
		       (SELECT count(DISTINCT c.doc_id) FROM kb.doc_labels l JOIN kb.chunks c ON c.doc_id = l.doc_id
		         WHERE l.tenant_id = k.tenant_id AND l.concept_id = k.id AND l.source = 'manual')
		  FROM kb.concepts k
		 WHERE k.tenant_id = $1 AND k.status = 'certified'
		   AND ($2 = '' OR EXISTS (SELECT 1 FROM hit h WHERE k.path <@ h.path)
		        OR (k.kind = 'rule' AND k.parent_id IS NULL AND EXISTS (SELECT 1 FROM hit)))   -- root rules apply to everything
		 ORDER BY k.path LIMIT 100`, tenant, q)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (term, error) {
		var t term
		var mapping string
		err := row.Scan(&t.ID, &t.Path, &t.Label, &t.Synonyms, &t.Description, &t.Kind, &mapping, &t.Documents)
		if t.Kind == "metric" {
			// a mapping that no longer parses lists no contract; run_metric rejects it with the reason
			if spec, perr := tools.ParseMetricSpec([]byte(mapping)); perr == nil {
				for _, n := range tools.MetricParams(spec.SQL) {
					p := spec.Params[n]
					t.Params = append(t.Params, termParam{Name: n, MetricParam: p, Required: p.Default == nil})
				}
				t.Columns, t.Examples = spec.Columns, spec.Examples
			}
		}
		return t, err
	})
}
