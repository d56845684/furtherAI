package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/ikala/agent-platform/internal/llm"
)

// suggestLabels asks the model to pick up to three certified concepts for the
// document and stores them as source='suggested' (kb.doc_labels). Users accept
// them in 我的文件; retrieval ignores suggestions until then. Any failure is
// logged and swallowed — labelling must never fail an ingest.
func (s *Service) suggestLabels(ctx context.Context, tx pgx.Tx, docID, tenant, title, text string) {
	if s.LLM == nil {
		return
	}
	if err := s.doSuggest(ctx, tx, docID, tenant, title, text); err != nil {
		s.Log.Warn("ingest: label suggestion skipped", "doc_id", docID, "err", err)
	}
}

func (s *Service) doSuggest(ctx context.Context, tx pgx.Tx, docID, tenant, title, text string) error {
	rows, _ := tx.Query(ctx, `SELECT id, label, synonyms, description FROM kb.concepts WHERE tenant_id = $1 AND status = 'certified' ORDER BY path`, tenant)
	type concept struct {
		ID, Label   string
		Synonyms    []string
		Description string
	}
	concepts, err := pgx.CollectRows(rows, pgx.RowToStructByPos[concept])
	if err != nil || len(concepts) == 0 {
		return err
	}
	var sb strings.Builder
	sb.WriteString("你是文件分類器。從下列概念清單中挑出最適合這份文件的 1 到 3 個概念 id，只回傳 JSON 字串陣列（例如 [\"hr_leave\"]），不要其他文字。沒有合適的就回傳 []。\n\n概念清單：\n")
	ids := make([]string, 0, len(concepts))
	for _, c := range concepts {
		ids = append(ids, c.ID)
		fmt.Fprintf(&sb, "- %s：%s", c.ID, c.Label)
		if len(c.Synonyms) > 0 {
			fmt.Fprintf(&sb, "（%s）", strings.Join(c.Synonyms, "、"))
		}
		if c.Description != "" {
			fmt.Fprintf(&sb, " — %s", c.Description)
		}
		sb.WriteString("\n")
	}
	excerpt := []rune(text)
	if len(excerpt) > 3000 {
		excerpt = excerpt[:3000]
	}
	fmt.Fprintf(&sb, "\n文件標題：%s\n文件內容（節錄）：\n%s\n", title, string(excerpt))

	out, err := llm.Complete(ctx, s.LLM, sb.String())
	if err != nil {
		return err
	}
	picked := parseIDs(out)
	picked = slices.DeleteFunc(picked, func(id string) bool { return !slices.Contains(ids, id) })
	if len(picked) > 3 {
		picked = picked[:3]
	}
	if _, err := tx.Exec(ctx, `DELETE FROM kb.doc_labels WHERE doc_id = $1 AND source = 'suggested'`, docID); err != nil {
		return err
	}
	if len(picked) == 0 {
		return nil
	}
	// manual labels win: ON CONFLICT DO NOTHING keeps a user's choice
	_, err = tx.Exec(ctx, `INSERT INTO kb.doc_labels (doc_id, tenant_id, concept_id, source) SELECT $1, $2, c, 'suggested' FROM unnest($3::text[]) c ON CONFLICT DO NOTHING`,
		docID, tenant, picked)
	return err
}

// parseIDs pulls the first JSON array out of a model reply (tolerates prose or ``` fences around it).
func parseIDs(s string) []string {
	i, j := strings.Index(s, "["), strings.LastIndex(s, "]")
	if i < 0 || j <= i {
		return nil
	}
	var ids []string
	if json.Unmarshal([]byte(s[i:j+1]), &ids) != nil {
		return nil
	}
	return ids
}
