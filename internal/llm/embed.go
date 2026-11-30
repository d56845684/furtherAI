package llm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
)

// Embedder turns texts into vectors. Dimension must match kb.chunks.embedding.
type Embedder interface {
	Embed(ctx context.Context, texts []string) ([][]float32, error)
	Dim() int
}

// LiteLLMEmbedder calls the OpenAI-compatible /v1/embeddings on LiteLLM
// (alias `embedding`, DESIGN §17).
type LiteLLMEmbedder struct {
	cfg Config
	dim int
}

func NewLiteLLMEmbedder(cfg Config, dim int) *LiteLLMEmbedder {
	if cfg.HTTP == nil {
		cfg.HTTP = (NewLiteLLM(cfg)).cfg.HTTP
	}
	return &LiteLLMEmbedder{cfg: cfg, dim: dim}
}

func (e *LiteLLMEmbedder) Dim() int { return e.dim }

func (e *LiteLLMEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	const batch = 32
	out := make([][]float32, 0, len(texts))
	for i := 0; i < len(texts); i += batch {
		j := min(i+batch, len(texts))
		vecs, err := e.embedBatch(ctx, texts[i:j])
		if err != nil {
			return nil, err
		}
		out = append(out, vecs...)
	}
	return out, nil
}

func (e *LiteLLMEmbedder) embedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	body, _ := json.Marshal(map[string]any{"model": e.cfg.Model, "input": texts})
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, e.cfg.BaseURL+"/v1/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hr.Header.Set("Content-Type", "application/json")
	if e.cfg.APIKey != "" {
		hr.Header.Set("Authorization", "Bearer "+e.cfg.APIKey)
	}
	resp, err := e.cfg.HTTP.Do(hr)
	if err != nil {
		return nil, fmt.Errorf("embeddings: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("embeddings: status %d: %s", resp.StatusCode, snippet(raw))
	}
	var out struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("embeddings: decode: %w", err)
	}
	if len(out.Data) != len(texts) {
		return nil, fmt.Errorf("embeddings: got %d vectors for %d inputs", len(out.Data), len(texts))
	}
	vecs := make([][]float32, len(texts))
	for _, d := range out.Data {
		if d.Index < 0 || d.Index >= len(texts) || len(d.Embedding) != e.dim {
			return nil, fmt.Errorf("embeddings: bad vector (index %d, dim %d, want %d)", d.Index, len(d.Embedding), e.dim)
		}
		vecs[d.Index] = d.Embedding
	}
	return vecs, nil
}

// FakeEmbedder is deterministic and cheap: texts sharing words land near each
// other, which is enough for tests and offline bring-up (LLM_PROVIDER=fake).
type FakeEmbedder struct{ D int }

func (f FakeEmbedder) Dim() int { return f.D }

func (f FakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v := make([]float32, f.D)
		for _, w := range bytes.Fields([]byte(t)) {
			h := sha256.Sum256(w)
			for k := 0; k+4 <= 32; k += 4 {
				idx := int(binary.LittleEndian.Uint32(h[k:k+4]) % uint32(f.D))
				v[idx] += 1
			}
		}
		var n float64
		for _, x := range v {
			n += float64(x * x)
		}
		if n == 0 {
			v[0] = 1
			n = 1
		}
		for k := range v {
			v[k] = float32(float64(v[k]) / math.Sqrt(n))
		}
		out[i] = v
	}
	return out, nil
}
