package gateway

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"github.com/ikala/agent-platform/internal/dlp"
	"github.com/ikala/agent-platform/internal/llm"
)

// withheldNote replaces the content of restricted chunks: the user may open the
// document, the (external) model never sees it (P17).
const withheldNote = "（限閱文件：內容不提供給模型，請使用者由來源連結自行開啟）"

// SearchDocs implements tools.yaml `search_docs`: embed the query, nearest
// chunks by cosine distance. No ACL predicate in the SQL — kb.chunks RLS
// joins authz.document_acl against app.user_id (DESIGN §8). Optional
// `concepts` narrows to documents carrying a manual label under any of those
// concept subtrees (ltree <@); unknown ids match nothing. Each hit carries the
// document's classification: confidential content is masked (phone, email,
// id, card), restricted content is withheld (P17).
func SearchDocs(emb llm.Embedder) Handler {
	return func(ctx context.Context, tx pgx.Tx, in Invocation) (Result, error) {
		query, _ := in.Args["query"].(string)
		topK := 8
		if v, ok := in.Args["top_k"].(float64); ok && v > 0 {
			topK = int(v)
		}
		var concepts []string
		if raw, ok := in.Args["concepts"].([]any); ok {
			for _, c := range raw {
				if s, ok := c.(string); ok {
					concepts = append(concepts, s)
				}
			}
		}
		vecs, err := emb.Embed(ctx, []string{query})
		if err != nil {
			return Result{}, fmt.Errorf("embed query: %w", err)
		}
		// pgvector ≥ 0.8: keep scanning the HNSW graph when RLS filters most candidates out
		if _, err := tx.Exec(ctx, `SET LOCAL hnsw.iterative_scan = relaxed_order`); err != nil {
			return Result{}, err
		}
		rows, err := tx.Query(ctx, `
			SELECT c.doc_id::text, coalesce(a.title, a.s3_key), c.seq, c.content, (c.embedding <=> $1::vector)::float8 AS distance, a.classification
			  FROM kb.chunks c
			  JOIN authz.document_acl a ON a.doc_id = c.doc_id
			 WHERE $3::text[] IS NULL OR EXISTS (
			        SELECT 1 FROM kb.doc_labels l JOIN kb.concepts k ON k.tenant_id = l.tenant_id AND k.id = l.concept_id
			         WHERE l.doc_id = c.doc_id AND l.source = 'manual'
			           AND k.path <@ (SELECT coalesce(array_agg(path), '{}') FROM kb.concepts WHERE tenant_id = c.tenant_id AND id = ANY ($3)))
			 ORDER BY c.embedding <=> $1::vector
			 LIMIT $2`, pgvector.NewVector(vecs[0]), topK, concepts)
		if err != nil {
			return Result{}, err
		}
		type hit struct {
			DocID    string  `json:"doc_id"`
			Title    string  `json:"title"`
			Seq      int     `json:"seq"`
			Content  string  `json:"content"`
			Distance float64 `json:"distance"`
			Class    string  `json:"classification"`
		}
		hits, err := pgx.CollectRows(rows, pgx.RowToStructByPos[hit])
		if err != nil {
			return Result{}, err
		}
		out := make([]any, len(hits))
		seen := map[string]bool{}
		var ids []string
		var masked, withheld int
		for i, h := range hits {
			switch h.Class {
			case dlp.Restricted:
				h.Content, withheld = withheldNote, withheld+1
			case dlp.Confidential:
				var n int
				h.Content, n = dlp.MaskText(h.Content, h.Class)
				masked += n
			}
			out[i] = h
			if !seen[h.DocID] {
				seen[h.DocID] = true
				ids = append(ids, h.DocID)
			}
		}
		return Result{Data: out, ResourceIDs: ids, Masked: masked, Withheld: withheld}, nil
	}
}
