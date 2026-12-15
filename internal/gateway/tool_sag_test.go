package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/ikala/agent-platform/internal/dlp"
)

func TestPickTerms(t *testing.T) {
	original := map[string]bool{}
	for _, b := range sagBigrams("團保怎麼申請") {
		original[b] = true
	}
	seeds := []sagPassage{
		{Content: "團保理賠請填寫醫療理賠申請書。常見用語常見用語。", Score: 0.9, Class: dlp.Internal},
		{Content: "機密名冊內含薪資", Score: 0.9, Class: dlp.Restricted},
	}
	df := map[string]float64{}
	for _, s := range seeds {
		for _, b := range sagBigrams(s.Content) {
			df[b] = 2
		}
	}
	df["常見"], df["見用"], df["用語"] = 400, 400, 400 // everywhere in the corpus
	got := pickTerms(original, seeds, df, 500, 5)
	if len(got) != 5 {
		t.Fatalf("terms = %v", got)
	}
	for _, b := range got {
		switch {
		case original[b]:
			t.Errorf("%q is already in the question", b)
		case strings.Contains("機密名冊內含薪資", b):
			t.Errorf("%q comes from a restricted passage", b)
		case b == "常見" || b == "見用" || b == "用語":
			t.Errorf("%q is common and far from the question's terms, yet picked: %v", b, got)
		}
	}
	if !slices.Contains(got, "理賠") { // rare, twice, in the sentence that carries 團保 / 申請
		t.Errorf("理賠 missing: %v", got)
	}
}

func TestScoreLLM(t *testing.T) {
	var sent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		sent = req.Messages[1].Content
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": `{"scores":[{"id":2,"score":0.9},{"id":1,"score":7}]}`}}},
			"usage":   map[string]int{"prompt_tokens": 100, "completion_tokens": 10},
		})
	}))
	defer srv.Close()
	g := SAG{BaseURL: srv.URL, ScoreModel: "m", HTTP: srv.Client()}
	cands := []sagPassage{{Title: "a", Content: "電話 0912345678", Class: dlp.Confidential}, {Title: "b", Content: "x", Class: dlp.Internal}}
	scores, u, err := g.scoreLLM(context.Background(), "q", nil, cands)
	if err != nil || scores[0] != 1 || scores[1] != 0.9 || u.In != 100 || u.Requests != 1 {
		t.Fatalf("scores = %v, usage = %+v, err = %v", scores, u, err)
	}
	if strings.Contains(sent, "0912345678") {
		t.Error("confidential text reached the scorer unmasked")
	}
}

// JEV out of credit (402): the chat model scores instead, and the usage says so.
func TestScoreJEVFallsBack(t *testing.T) {
	jev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusPaymentRequired) }))
	defer jev.Close()
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": `{"scores":[{"id":1,"score":0.7}]}`}}},
			"usage":   map[string]int{"prompt_tokens": 10, "completion_tokens": 1},
		})
	}))
	defer llm.Close()
	g := SAG{JevURL: jev.URL, JevKey: "k", JevModel: "j", BaseURL: llm.URL, ScoreModel: "m", HTTP: llm.Client()}
	scores, u, err := g.scoreJEVOrLLM(context.Background(), "q", nil, []sagPassage{{Title: "a", Content: "x", Class: dlp.Internal}})
	if err != nil || scores[0] != 0.7 || u.Fallbacks != 1 {
		t.Fatalf("scores = %v, usage = %+v, err = %v", scores, u, err)
	}
	g.ScoreModel = "" // nothing to fall back to: the JEV error stands
	if _, _, err := g.scoreJEVOrLLM(context.Background(), "q", nil, []sagPassage{{Title: "a", Content: "x", Class: dlp.Internal}}); err == nil {
		t.Fatal("no fallback model, yet no error")
	}
}

func TestScoreJEV(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Questions map[string]json.RawMessage `json:"questions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		answers := map[string]any{}
		for k := range req.Questions {
			answers[k] = map[string]any{"type": "noul", "noul": 0.25}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"answers": answers, "usage": map[string]any{"input_tokens": 50, "cost": 0.001}})
	}))
	defer srv.Close()
	g := SAG{JevURL: srv.URL, JevKey: "k", JevModel: "m", HTTP: srv.Client()}
	cands := make([]sagPassage, jevBatch+1) // two requests
	scores, u, err := g.scoreJEV(context.Background(), "q", nil, cands)
	if err != nil || len(scores) != jevBatch+1 || scores[0] != 0.25 || scores[jevBatch] != 0.25 || u.Requests != 2 || u.Cost != 0.002 {
		t.Fatalf("scores[0] = %v, usage = %+v, err = %v", scores[0], u, err)
	}
}
