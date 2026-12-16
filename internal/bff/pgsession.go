package bff

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/auth"
	"github.com/ikala/agent-platform/internal/httpx"
)

// PGSessions implements adk-go session.Service over the chat schema
// (migration 0006): chats are RLS-scoped to their owner, events are
// append-only, every write carries the audit context, and tokens never enter
// state. The identity used for RLS/audit comes from the request context, not
// from the UserID argument — the two must agree.
//
// State: session keys live in chat.chats.state, "user:" keys in
// chat.user_state. ponytail: "app:" keys are kept in session state (no app
// table) — add chat.app_state if an agent ever needs cross-user state.
type PGSessions struct {
	DB *pgxpool.Pool // bff_svc
}

func NewPGSessions(db *pgxpool.Pool) *PGSessions { return &PGSessions{DB: db} }

var uuidShape = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)

// auditCtx builds the per-call audit/RLS context from the verified claims.
func (p *PGSessions) auditCtx(ctx context.Context, userID string) (audit.Context, error) {
	c, ok := auth.ClaimsFrom(ctx)
	if !ok || c.Subject == "" {
		return audit.Context{}, errors.New("pgsessions: no verified user in context")
	}
	if userID != "" && userID != c.Subject {
		return audit.Context{}, fmt.Errorf("pgsessions: user %q does not match request identity", userID)
	}
	rid := httpx.RequestIDFrom(ctx)
	if rid == "" {
		rid = httpx.NewUUID()
	}
	ac := audit.ForUser(c.Subject, c.Tenant, c.Depts, rid)
	ac.Channel = audit.ChannelAgent
	if sc := trace.SpanContextFromContext(ctx); sc.HasTraceID() {
		ac.TraceID = sc.TraceID().String()
	}
	return ac, nil
}

func (p *PGSessions) Create(ctx context.Context, req *session.CreateRequest) (*session.CreateResponse, error) {
	ac, err := p.auditCtx(ctx, req.UserID)
	if err != nil {
		return nil, err
	}
	if req.AppName == "" {
		return nil, errors.New("app_name required")
	}
	userDelta, sessState := splitState(req.State)
	agentID, _ := sessState["agent_id"].(string)
	s := &pgSession{appName: req.AppName, userID: ac.UserID, state: map[string]any{}}
	err = audit.WithContext(ctx, p.DB, ac, func(tx pgx.Tx) error {
		stateJSON, _ := json.Marshal(sessState)
		id := req.SessionID
		if id == "" {
			id = httpx.NewUUID()
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO chat.chats (id, tenant_id, user_id, app_name, agent_id, state)
			VALUES ($1, $2, $3, $4, $5, $6::jsonb)
			RETURNING id::text, updated_at`, id, nvl(ac.TenantID, "unknown"), ac.UserID, req.AppName, nvl(agentID, "unknown"), string(stateJSON),
		).Scan(&s.id, &s.updatedAt); err != nil {
			return fmt.Errorf("insert chat: %w", err)
		}
		userState, err := p.mergeUserState(ctx, tx, ac, req.AppName, userDelta)
		if err != nil {
			return err
		}
		s.state = mergeStates(userState, sessState)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &session.CreateResponse{Session: s}, nil
}

func (p *PGSessions) Get(ctx context.Context, req *session.GetRequest) (*session.GetResponse, error) {
	ac, err := p.auditCtx(ctx, req.UserID)
	if err != nil {
		return nil, err
	}
	if req.AppName == "" || req.SessionID == "" || !uuidShape.MatchString(req.SessionID) {
		return nil, fmt.Errorf("%w: %q", session.ErrNotFound, req.SessionID)
	}
	var s *pgSession
	err = audit.WithContext(ctx, p.DB, ac, func(tx pgx.Tx) error {
		var err error
		if s, err = p.loadChat(ctx, tx, req.AppName, req.SessionID); err != nil {
			return err
		}
		q := `SELECT id::text, invocation_id, author, coalesce(branch,''), event_time, content, actions, partial,
		             coalesce(turn_complete,false), coalesce(error_code,''), coalesce(error_message,''), usage
		        FROM chat.events WHERE chat_id = $1 ORDER BY event_time DESC, created_at DESC`
		args := []any{s.id}
		if req.NumRecentEvents > 0 {
			q += " LIMIT $2"
			args = append(args, req.NumRecentEvents)
		}
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return err
		}
		evs, err := pgx.CollectRows(rows, scanEvent)
		if err != nil {
			return err
		}
		slices.Reverse(evs)
		s.events = evs
		userState, err := p.mergeUserState(ctx, tx, ac, req.AppName, nil)
		if err != nil {
			return err
		}
		s.state = mergeStates(userState, s.state)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &session.GetResponse{Session: s}, nil
}

func (p *PGSessions) List(ctx context.Context, req *session.ListRequest) (*session.ListResponse, error) {
	ac, err := p.auditCtx(ctx, req.UserID)
	if err != nil {
		return nil, err
	}
	var out []session.Session
	err = audit.WithContext(ctx, p.DB, ac, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, app_name, state, coalesce(title,''), coalesce(last_event_at, updated_at)
			  FROM chat.chats
			 WHERE app_name = $1 AND deleted_at IS NULL
			 ORDER BY coalesce(last_event_at, updated_at) ASC, id ASC`, req.AppName) // RLS limits to the caller
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			s := &pgSession{appName: req.AppName, userID: ac.UserID}
			var stateJSON []byte
			var title string
			if err := rows.Scan(&s.id, &s.appName, &stateJSON, &title, &s.updatedAt); err != nil {
				return err
			}
			_ = json.Unmarshal(stateJSON, &s.state)
			if s.state == nil {
				s.state = map[string]any{}
			}
			if title != "" {
				s.state[StateKeyTitle] = title
			}
			out = append(out, s)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []session.Session{}
	}
	return &session.ListResponse{Sessions: out}, nil
}

// StateKeyTitle is a read-only, bff-maintained state key (first user message).
const StateKeyTitle = "_title"

// Rename sets the user-visible title (RLS: only the owner's rows match; the
// stamp trigger records who/when in chat.chats + audit.record_changes).
func (p *PGSessions) Rename(ctx context.Context, userID, chatID, title string) error {
	ac, err := p.auditCtx(ctx, userID)
	if err != nil {
		return err
	}
	if !uuidShape.MatchString(chatID) {
		return fmt.Errorf("%w: %q", session.ErrNotFound, chatID)
	}
	return audit.WithContext(ctx, p.DB, ac, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE chat.chats SET title = $2 WHERE id = $1 AND deleted_at IS NULL`, chatID, title)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: %q", session.ErrNotFound, chatID)
		}
		return nil
	})
}

// Delete soft-deletes (DESIGN: user deletion is reversible; events remain for audit).
func (p *PGSessions) Delete(ctx context.Context, req *session.DeleteRequest) error {
	ac, err := p.auditCtx(ctx, req.UserID)
	if err != nil {
		return err
	}
	if !uuidShape.MatchString(req.SessionID) {
		return fmt.Errorf("%w: %q", session.ErrNotFound, req.SessionID)
	}
	return audit.WithContext(ctx, p.DB, ac, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE chat.chats SET deleted_at = clock_timestamp(), deleted_by = $3
		                          WHERE id = $1 AND app_name = $2 AND deleted_at IS NULL`, req.SessionID, req.AppName, ac.ActorID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("%w: %q", session.ErrNotFound, req.SessionID)
		}
		return nil
	})
}

func (p *PGSessions) AppendEvent(ctx context.Context, cur session.Session, ev *session.Event) error {
	if cur == nil || ev == nil {
		return errors.New("session and event required")
	}
	if ev.Partial {
		return nil
	}
	s, ok := cur.(*pgSession)
	if !ok {
		return fmt.Errorf("unexpected session type %T", cur)
	}
	ac, err := p.auditCtx(ctx, s.userID)
	if err != nil {
		return err
	}
	if !uuidShape.MatchString(ev.ID) {
		ev.ID = httpx.NewUUID() // chat.events.id is uuid; ADK ids are opaque strings
	}
	ev.Timestamp = ev.Timestamp.Truncate(time.Microsecond)
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now()
	}
	userDelta, sessDelta := splitState(ev.Actions.StateDelta)
	s.mu.Lock()
	maps.Copy(s.state, stripTemp(ev.Actions.StateDelta))
	s.events = append(s.events, ev)
	s.updatedAt = ev.Timestamp
	s.mu.Unlock()

	content, _ := json.Marshal(ev.Content)
	actions, _ := json.Marshal(ev.Actions)
	var usage []byte
	if ev.UsageMetadata != nil {
		usage, _ = json.Marshal(ev.UsageMetadata)
	}
	return audit.WithContext(ctx, p.DB, ac, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO chat.events (id, chat_id, tenant_id, user_id, invocation_id, author, branch, event_time,
			                         content, actions, partial, turn_complete, error_code, error_message, usage, request_id, trace_id)
			VALUES ($1, $2, $3, $4, $5, $6, nullif($7,''), $8, $9::jsonb, $10::jsonb, false, $11, nullif($12,''), nullif($13,''), $14::jsonb, $15, nullif($16,''))`,
			ev.ID, s.id, nvl(ac.TenantID, "unknown"), s.userID, ev.InvocationID, ev.Author, ev.Branch, ev.Timestamp,
			nullIfEmpty(content), string(actions), ev.TurnComplete, ev.ErrorCode, ev.ErrorMessage, nullIfEmpty(usage), ac.RequestID, ac.TraceID,
		); err != nil {
			return fmt.Errorf("insert event: %w", err)
		}
		// session state + last_event_at (+ title from the first user message)
		title := ""
		if ev.Author == "user" && ev.Content != nil {
			for _, p := range ev.Content.Parts {
				if p != nil && p.Text != "" {
					title = firstLine(p.Text, 80)
					break
				}
			}
		}
		stateJSON, _ := json.Marshal(sessDelta)
		if _, err := tx.Exec(ctx, `
			UPDATE chat.chats SET state = state || $2::jsonb, last_event_at = $3, title = coalesce(title, nullif($4,''))
			 WHERE id = $1 AND app_name = $5`, s.id, string(stateJSON), ev.Timestamp, title, s.appName); err != nil {
			return fmt.Errorf("update chat: %w", err)
		}
		_, err := p.mergeUserState(ctx, tx, ac, s.appName, userDelta)
		return err
	})
}

func (p *PGSessions) loadChat(ctx context.Context, tx pgx.Tx, appName, id string) (*pgSession, error) {
	s := &pgSession{appName: appName}
	var stateJSON []byte
	var title string
	err := tx.QueryRow(ctx, `SELECT id::text, user_id, state, coalesce(title,''), coalesce(last_event_at, updated_at)
	                           FROM chat.chats WHERE id = $1 AND app_name = $2 AND deleted_at IS NULL`, id, appName).
		Scan(&s.id, &s.userID, &stateJSON, &title, &s.updatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("%w: %q", session.ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal(stateJSON, &s.state)
	if s.state == nil {
		s.state = map[string]any{}
	}
	if title != "" {
		s.state[StateKeyTitle] = title
	}
	return s, nil
}

// mergeUserState applies delta (if any) to chat.user_state and returns the
// resulting "user:"-prefixed map.
func (p *PGSessions) mergeUserState(ctx context.Context, tx pgx.Tx, ac audit.Context, appName string, delta map[string]any) (map[string]any, error) {
	var raw []byte
	if len(delta) > 0 {
		b, _ := json.Marshal(delta)
		err := tx.QueryRow(ctx, `
			INSERT INTO chat.user_state (tenant_id, user_id, app_name, state) VALUES ($1, $2, $3, $4::jsonb)
			ON CONFLICT (user_id, app_name) DO UPDATE SET state = chat.user_state.state || EXCLUDED.state
			RETURNING state`, nvl(ac.TenantID, "unknown"), ac.UserID, appName, string(b)).Scan(&raw)
		if err != nil {
			return nil, fmt.Errorf("user state: %w", err)
		}
	} else {
		err := tx.QueryRow(ctx, `SELECT state FROM chat.user_state WHERE user_id = $1 AND app_name = $2`, ac.UserID, appName).Scan(&raw)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	m := map[string]any{}
	if raw != nil {
		_ = json.Unmarshal(raw, &m)
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[session.KeyPrefixUser+k] = v
	}
	return out, nil
}

// --- state helpers (same semantics as adk-go's database service) ---

func splitState(delta map[string]any) (userDelta, sessDelta map[string]any) {
	userDelta, sessDelta = map[string]any{}, map[string]any{}
	for k, v := range delta {
		switch {
		case strings.HasPrefix(k, session.KeyPrefixUser):
			userDelta[strings.TrimPrefix(k, session.KeyPrefixUser)] = v
		case strings.HasPrefix(k, session.KeyPrefixTemp):
		default:
			sessDelta[k] = v
		}
	}
	return
}

func stripTemp(delta map[string]any) map[string]any {
	out := make(map[string]any, len(delta))
	for k, v := range delta {
		if !strings.HasPrefix(k, session.KeyPrefixTemp) {
			out[k] = v
		}
	}
	return out
}

func mergeStates(userState, sessState map[string]any) map[string]any {
	out := make(map[string]any, len(userState)+len(sessState))
	maps.Copy(out, sessState)
	maps.Copy(out, userState)
	return out
}

func scanEvent(row pgx.CollectableRow) (*session.Event, error) {
	var ev session.Event
	var content, actions, usage []byte
	if err := row.Scan(&ev.ID, &ev.InvocationID, &ev.Author, &ev.Branch, &ev.Timestamp, &content, &actions, &ev.Partial,
		&ev.TurnComplete, &ev.ErrorCode, &ev.ErrorMessage, &usage); err != nil {
		return nil, err
	}
	if content != nil {
		ev.Content = &genai.Content{}
		if err := json.Unmarshal(content, ev.Content); err != nil {
			return nil, fmt.Errorf("event %s content: %w", ev.ID, err)
		}
	}
	if actions != nil {
		_ = json.Unmarshal(actions, &ev.Actions)
	}
	if usage != nil {
		ev.UsageMetadata = &genai.GenerateContentResponseUsageMetadata{}
		_ = json.Unmarshal(usage, ev.UsageMetadata)
	}
	return &ev, nil
}

func nvl(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func nullIfEmpty(b []byte) any {
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	return string(b)
}

func firstLine(s string, max int) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	r := []rune(strings.TrimSpace(s))
	if len(r) > max {
		r = r[:max]
	}
	return string(r)
}

// --- session.Session implementation ---

type pgSession struct {
	appName, userID, id string
	mu                  sync.RWMutex
	state               map[string]any
	events              []*session.Event
	updatedAt           time.Time
}

func (s *pgSession) ID() string           { return s.id }
func (s *pgSession) AppName() string      { return s.appName }
func (s *pgSession) UserID() string       { return s.userID }
func (s *pgSession) State() session.State { return &pgState{s} }
func (s *pgSession) LastUpdateTime() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.updatedAt
}
func (s *pgSession) Events() session.Events {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return pgEvents(slices.Clone(s.events))
}

type pgState struct{ s *pgSession }

func (st *pgState) Get(k string) (any, error) {
	st.s.mu.RLock()
	defer st.s.mu.RUnlock()
	v, ok := st.s.state[k]
	if !ok {
		return nil, session.ErrStateKeyNotExist
	}
	return v, nil
}

func (st *pgState) Set(k string, v any) error {
	st.s.mu.Lock()
	defer st.s.mu.Unlock()
	st.s.state[k] = v
	return nil
}

func (st *pgState) All() iter.Seq2[string, any] {
	st.s.mu.RLock()
	cp := maps.Clone(st.s.state)
	st.s.mu.RUnlock()
	return func(yield func(string, any) bool) {
		for k, v := range cp {
			if !yield(k, v) {
				return
			}
		}
	}
}

type pgEvents []*session.Event

func (e pgEvents) All() iter.Seq[*session.Event] {
	return func(yield func(*session.Event) bool) {
		for _, ev := range e {
			if !yield(ev) {
				return
			}
		}
	}
}
func (e pgEvents) Len() int { return len(e) }
func (e pgEvents) At(i int) *session.Event {
	if i < 0 || i >= len(e) {
		return nil
	}
	return e[i]
}

var (
	_ session.Service = (*PGSessions)(nil)
	_ session.Session = (*pgSession)(nil)
	_                 = model.LLMResponse{} // keep import explicit: Event embeds it
)
