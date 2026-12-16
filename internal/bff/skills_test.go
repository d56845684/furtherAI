package bff

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"google.golang.org/adk/v2/tool/skilltoolset/skill"

	"github.com/ikala/agent-platform/internal/auth"
)

// An agent gets the skills linked to it and the unlinked ones; anything else is "not found".
func TestSkillSource(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"skills": []SkillDef{
			{ID: "leave", Description: "請假", Body: "作法", Agents: []string{"hr"}}, {ID: "tone", Description: "語氣", Body: "b"}, {ID: "refunds", Description: "退款", Body: "b", Agents: []string{"ops"}}}})
	}))
	defer srv.Close()
	ctx := auth.WithClaims(t.Context(), auth.Claims{}, "tok")
	var loaded []string
	src := skillSource{&Clients{AuthzURL: srv.URL, HTTP: srv.Client(), OnSkillLoad: func(_ context.Context, agent, skill string) { loaded = append(loaded, agent+"/"+skill) }}, "hr"}
	fms, err := src.ListFrontmatters(ctx)
	if err != nil || len(fms) != 2 || fms[0].Name != "leave" || fms[1].Name != "tone" {
		t.Fatalf("frontmatters = %v, err = %v", fms, err)
	}
	if body, err := src.LoadInstructions(ctx, "leave"); err != nil || body != "作法" {
		t.Fatalf("body = %q, err = %v", body, err)
	}
	if _, err := src.LoadInstructions(ctx, "refunds"); !errors.Is(err, skill.ErrSkillNotFound) {
		t.Fatalf("another agent's skill: err = %v", err)
	}
	if len(loaded) != 1 || loaded[0] != "hr/leave" { // the refused load is not reported
		t.Fatalf("reported loads = %v", loaded)
	}
	if _, err := src.ListFrontmatters(t.Context()); err == nil {
		t.Fatal("no token, yet skills were listed")
	}
}
