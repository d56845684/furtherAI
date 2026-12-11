package gateway

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"github.com/ikala/agent-platform/internal/dlp"
	"github.com/ikala/agent-platform/internal/llm"
)

// conceptBoost is subtracted from the cosine distance of chunks whose document
// carries one of the requested concepts. ponytail: one constant; make it a
// tools.yaml knob if a tenant's labels prove more or less trustworthy.
const conceptBoost = 0.05

// LexWeight is how much a full lexical match pulls a chunk forward, in cosine-
// distance units (P23 hybrid retrieval): the question is cut into character
// bigrams (kb.bigrams, the same function that indexes chunks), each weighted
// by how rare it is, and a chunk's score is the weighted share it contains.
// Vectors miss exact terms (form names, 「中秋禮金」); bigrams catch them. Set
// from SEARCH_LEX_WEIGHT; 0 turns the lexical pool off. Tune it with
// scripts/eval.py --retrieval — it is a calibration knob, not a constant of nature.
var LexWeight = 0.1

// withheldNote replaces the content of restricted chunks: the user may open the
// document, the (external) model never sees it (P17).
const withheldNote = "（限閱文件：內容不提供給模型，請使用者由來源連結自行開啟）"

// SearchDocs implements tools.yaml `search_docs`. v2 is searchLexical below;
// v1 (default): embed the query, nearest
// chunks by cosine distance. No ACL predicate in the SQL — kb.chunks RLS
// joins authz.document_acl against app.user_id (DESIGN §8). Optional
// `concepts` boosts documents carrying a manual label under any of those
// concept subtrees (ltree <@); unknown ids boost nothing. Each hit carries the
// document's classification: confidential content is masked (phone, email,
// id, card), restricted content is withheld (P17).
func SearchDocs(emb llm.Embedder) Handler {
	return func(ctx context.Context, tx pgx.Tx, in Invocation) (Result, error) {
		if in.Version == "v2" {
			return searchLexical(ctx, tx, in)
		}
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
		// Concepts are a ranking boost, not a filter (DESIGN P10: 標了主題的文件
		// 「優先」檢索). Two index-backed candidate pools — the best labeled chunks
		// and the best overall — then one order with the boost, so a governing
		// document the LLM's concept guess missed still surfaces.
		// ponytail: lexical scores are computed for every chunk sharing a bigram with
		// the question and document frequencies are counted per query — fine for a few
		// thousand chunks; move to pg_bigm / a BM25 index (pg_search) when that shows up in latency.
		rows, err := tx.Query(ctx, `
			WITH q AS (
			  SELECT b, ln(1 + (SELECT count(*) FROM kb.chunks)::float8 / (1 + (SELECT count(*) FROM kb.chunks d WHERE d.bigrams @> ARRAY[b]))) AS w
			    FROM unnest(kb.bigrams($5)) b WHERE $6::float8 > 0
			), lex AS (
			  SELECT c.id, sum(q.w) / (SELECT sum(w) FROM q) AS score
			    FROM q JOIN kb.chunks c ON c.bigrams @> ARRAY[q.b] GROUP BY c.id
			), hits AS (
			  (SELECT c.id, (c.embedding <=> $1::vector)::float8 AS distance, true AS labeled
			     FROM kb.chunks c
			    WHERE $3::text[] IS NOT NULL AND EXISTS (
			          SELECT 1 FROM kb.doc_labels l JOIN kb.concepts k ON k.tenant_id = l.tenant_id AND k.id = l.concept_id
			           WHERE l.doc_id = c.doc_id AND l.source = 'manual'
			             AND k.path <@ (SELECT coalesce(array_agg(path), '{}') FROM kb.concepts WHERE tenant_id = c.tenant_id AND id = ANY ($3)))
			    ORDER BY c.embedding <=> $1::vector LIMIT $2)
			  UNION ALL
			  (SELECT c.id, (c.embedding <=> $1::vector)::float8, false
			     FROM kb.chunks c ORDER BY c.embedding <=> $1::vector LIMIT $2)
			  UNION ALL
			  (SELECT c.id, (c.embedding <=> $1::vector)::float8, false
			     FROM lex JOIN kb.chunks c ON c.id = lex.id ORDER BY lex.score DESC LIMIT $2)
			), best AS (SELECT id, min(distance) AS distance, bool_or(labeled) AS labeled FROM hits GROUP BY id)
			SELECT c.doc_id::text, coalesce(a.title, a.s3_key), c.seq, c.content, b.distance, a.classification
			  FROM best b JOIN kb.chunks c ON c.id = b.id JOIN authz.document_acl a ON a.doc_id = c.doc_id
			  LEFT JOIN lex ON lex.id = b.id
			 ORDER BY b.distance - CASE WHEN b.labeled THEN $4::float8 ELSE 0 END - $6::float8 * coalesce(lex.score, 0), b.distance
			 LIMIT $2`, pgvector.NewVector(vecs[0]), topK, concepts, conceptBoost, query, LexWeight)
		if err != nil {
			return Result{}, err
		}
		return hitsResult(rows)
	}
}

// searchLexical is search_docs v2: the lexical half on its own — no embedding
// call, no model at all. The caller (an agent) does what SAG2 does with a
// scoring model: read the passages, pick the terms that matter, search again.
// Same RLS, masking and withholding as v1; `concepts` is ignored.
// ponytail: score = idf-weighted share of the query's bigrams a chunk contains;
// no term frequency or length normalisation (BM25) — add when measurement asks.
func searchLexical(ctx context.Context, tx pgx.Tx, in Invocation) (Result, error) {
	query, _ := in.Args["query"].(string)
	topK := 8
	if v, ok := in.Args["top_k"].(float64); ok && v > 0 {
		topK = int(v)
	}
	rows, err := tx.Query(ctx, `
		WITH q AS (
		  SELECT b, ln(1 + (SELECT count(*) FROM kb.chunks)::float8 / (1 + (SELECT count(*) FROM kb.chunks d WHERE d.bigrams @> ARRAY[b]))) AS w
		    FROM unnest(kb.bigrams($1)) b
		), lex AS (
		  SELECT c.id, sum(q.w) / (SELECT sum(w) FROM q) AS score
		    FROM q JOIN kb.chunks c ON c.bigrams @> ARRAY[q.b] GROUP BY c.id ORDER BY 2 DESC, c.id LIMIT $2
		)
		SELECT c.doc_id::text, coalesce(a.title, a.s3_key), c.seq, c.content, 1 - lex.score, a.classification
		  FROM lex JOIN kb.chunks c ON c.id = lex.id JOIN authz.document_acl a ON a.doc_id = c.doc_id
		 ORDER BY lex.score DESC, c.id`, query, topK)
	if err != nil {
		return Result{}, err
	}
	return hitsResult(rows)
}

// hitsResult turns chunk rows into a tool result, applying the classification rules (P17).
func hitsResult(rows pgx.Rows) (Result, error) {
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
