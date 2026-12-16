package llm

import (
	"context"
	"strings"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// Complete is the one-shot "prompt in, text out" call for background jobs
// (ingest label suggestions). No tools, no history.
func Complete(ctx context.Context, m model.LLM, prompt string) (string, error) {
	req := &model.LLMRequest{Contents: []*genai.Content{genai.NewContentFromText(prompt, genai.RoleUser)}}
	var sb strings.Builder
	for resp, err := range m.GenerateContent(ctx, req, false) {
		if err != nil {
			return "", err
		}
		if resp != nil && resp.Content != nil {
			for _, p := range resp.Content.Parts {
				if p != nil {
					sb.WriteString(p.Text)
				}
			}
		}
	}
	return sb.String(), nil
}
