package bff

// Integration test for PGSessions against the compose PG as bff_svc.
//   TEST_BFF_DATABASE_URL=postgres://bff_svc:dev@localhost:55432/postgres \
//   TEST_ADMIN_DATABASE_URL=postgres://postgres:pg@localhost:55432/postgres go test ./internal/bff/ -run PGSessions

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
)

func TestIntegrationPGSessions(t *testing.T) {
	bffURL, adminURL := os.Getenv("TEST_BFF_DATABASE_URL"), os.Getenv("TEST_ADMIN_DATABASE_URL")
	if bffURL == "" || adminURL == "" {
		t.Skip("TEST_BFF_DATABASE_URL / TEST_ADMIN_DATABASE_URL not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := pgxpool.New(ctx, bffURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(context.Background()) })

	run := httpx.NewUUID()[:8]
	tenant, alice, bob := "t_"+run, "alice_"+run, "bob_"+run
	seed := audit.ForService("test", httpx.NewUUID())
	if err := audit.WithContext(ctx, admin, seed, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO authz.subjects (id, tenant_id) VALUES ($1, $2), ($3, $2)`, alice, tenant, bob)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = audit.WithContext(context.Background(), admin, seed, func(tx pgx.Tx) error {
			_, _ = tx.Exec(context.Background(), `DELETE FROM chat.events WHERE user_id = ANY($1)`, []string{alice, bob})
			_, _ = tx.Exec(context.Background(), `DELETE FROM chat.chats WHERE user_id = ANY($1)`, []string{alice, bob})
			_, _ = tx.Exec(context.Background(), `DELETE FROM chat.user_state WHERE user_id = ANY($1)`, []string{alice, bob})
			_, _ = tx.Exec(context.Background(), `DELETE FROM authz.subjects WHERE id = ANY($1)`, []string{alice, bob})
			return nil
		})
	})

	svc := NewPGSessions(pool)
	as := func(sub string) context.Context {
		return auth.WithClaims(ctx, auth.Claims{Subject: sub, Tenant: tenant}, "tok")
	}

	// create with session + user state
	cr, err := svc.Create(as(alice), &session.CreateRequest{AppName: appName, UserID: alice, State: map[string]any{"agent_id": "ops_assistant", "user:lang": "zh-TW"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	chatID := cr.Session.ID()
	if v, _ := cr.Session.State().Get("agent_id"); v != "ops_assistant" {
		t.Fatalf("session state: %v", v)
	}
	if v, _ := cr.Session.State().Get("user:lang"); v != "zh-TW" {
		t.Fatalf("user state: %v", v)
	}

	// identity in UserID must match the request identity
	if _, err := svc.Create(as(alice), &session.CreateRequest{AppName: appName, UserID: bob}); err == nil {
		t.Fatal("created a chat for another user")
	}

	// append user + model events (ADK-style ids are not uuids)
	userEv := session.NewEvent(ctx, "inv-1")
	userEv.Author, userEv.Content = "user", genai.NewContentFromText("幫我查訂單\n第二行不進標題", genai.RoleUser)
	modelEv := session.NewEvent(ctx, "inv-1")
	modelEv.Author = "ops_assistant"
	modelEv.Content = &genai.Content{Role: genai.RoleModel, Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "c1", Name: "query_orders", Args: map[string]any{"status": "paid"}}}}}
	modelEv.UsageMetadata = &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 11, CandidatesTokenCount: 3}
	modelEv.Actions.StateDelta = map[string]any{"last_tool": "query_orders", "temp:scratch": 1, "user:seen": true}
	for _, ev := range []*session.Event{userEv, modelEv} {
		if err := svc.AppendEvent(as(alice), cr.Session, ev); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	// get: events in order, state merged, temp dropped, title set
	gr, err := svc.Get(as(alice), &session.GetRequest{AppName: appName, UserID: alice, SessionID: chatID})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	evs := gr.Session.Events()
	if evs.Len() != 2 || evs.At(0).Author != "user" || evs.At(1).Content.Parts[0].FunctionCall.Name != "query_orders" || evs.At(1).UsageMetadata.PromptTokenCount != 11 {
		t.Fatalf("events: len=%d %+v", evs.Len(), evs.At(1))
	}
	st := gr.Session.State()
	if v, _ := st.Get("last_tool"); v != "query_orders" {
		t.Fatalf("state delta not applied: %v", v)
	}
	if _, err := st.Get("temp:scratch"); err == nil {
		t.Fatal("temp key persisted")
	}
	if v, _ := st.Get("user:seen"); v != true {
		t.Fatalf("user delta: %v", v)
	}
	if v, _ := st.Get(StateKeyTitle); v != "幫我查訂單" {
		t.Fatalf("title: %v", v)
	}

	// list for alice has it; bob sees nothing (RLS) and cannot get it
	lr, err := svc.List(as(alice), &session.ListRequest{AppName: appName, UserID: alice})
	if err != nil || len(lr.Sessions) != 1 || lr.Sessions[0].ID() != chatID {
		t.Fatalf("list alice: %v %v", lr, err)
	}
	lb, err := svc.List(as(bob), &session.ListRequest{AppName: appName, UserID: bob})
	if err != nil || len(lb.Sessions) != 0 {
		t.Fatalf("list bob: %v %v", lb, err)
	}
	if _, err := svc.Get(as(bob), &session.GetRequest{AppName: appName, UserID: bob, SessionID: chatID}); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("bob get alice chat: %v", err)
	}

	// audit trail: event insert is recorded with the user as actor; content redacted
	var actor, content string
	if err := admin.QueryRow(ctx, `SELECT actor_id, coalesce(new_row->>'content','') FROM audit.record_changes
	                                WHERE table_name='chat.events' AND new_row->>'chat_id'=$1 ORDER BY id LIMIT 1`, chatID).Scan(&actor, &content); err != nil {
		t.Fatal(err)
	}
	if actor != "user:"+alice || content != "***" {
		t.Fatalf("audit row: actor=%q content=%q", actor, content)
	}

	// soft delete hides it from get/list
	if err := svc.Delete(as(alice), &session.DeleteRequest{AppName: appName, UserID: alice, SessionID: chatID}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Get(as(alice), &session.GetRequest{AppName: appName, UserID: alice, SessionID: chatID}); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("deleted chat still readable: %v", err)
	}
}
