// Package sources is the seam between certified metrics and the databases they
// run on (P63, P65). A metric names a source; gateway asks that source to run
// the SQL as the caller, authz asks it which tables the SQL reads (lineage, P64).
//
// What differs between databases is less how to send SQL than how the caller's
// identity reaches the rows. A connector declares its Isolation:
//
//   - rls: the database filters rows itself from the identity the connector
//     sets on the session. Only the platform's own PostgreSQL does (the
//     built-in "default" source).
//   - none: the database returns whatever the SQL asks for. Everything an
//     administrator adds is of this kind, and a metric on it must either filter
//     with the :caller_* parameters the platform binds from the verified
//     identity, or be declared shared (tools.MetricSpec.CheckIsolation).
//
// The default source is deployment configuration (BUSINESS_DATABASE_URL). The
// others are rows in authz.sources, managed by platform_admin, with the
// connection string sealed (internal/secretbox) and never returned by any API.
package sources

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
	"github.com/ikala/agent-platform/internal/secretbox"
)

const (
	Default       = "default"
	IsolationRLS  = "rls"
	IsolationNone = "none"
)

type Config struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Label string `json:"label"`
}

var IDRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// Kind describes a connector to administrators.
type Kind struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Example string `json:"example"` // connection string shape, no real credentials
	open    func(ctx context.Context, cfg Config, url string) (Source, error)
}

// Kinds an administrator can add. ponytail: three wire protocols cover most of
// what speaks them (Aurora, Redshift-like, MariaDB, TiDB, Doris/StarRocks);
// BigQuery and Snowflake need their own auth flows and are not here.
var Kinds = []Kind{
	{ID: "postgres", Label: "PostgreSQL", Example: "postgres://user:password@host:5432/dbname?sslmode=require", open: func(ctx context.Context, c Config, u string) (Source, error) { return openPostgres(ctx, c, u, false) }},
	{ID: "mysql", Label: "MySQL / MariaDB", Example: "mysql://user:password@host:3306/dbname", open: openMySQL},
	{ID: "clickhouse", Label: "ClickHouse", Example: "https://user:password@host:8443/dbname", open: openClickHouse},
}

func kind(id string) *Kind {
	if i := slices.IndexFunc(Kinds, func(k Kind) bool { return k.ID == id }); i >= 0 {
		return &Kinds[i]
	}
	return nil
}

// Query is one certified SELECT to run as the caller.
type Query struct {
	Audit   audit.Context // who is asking; an rls connector turns it into the session's identity
	SQL     string        // placeholders already in the source's dialect (Placeholder)
	Args    []any
	Limit   int // rows wanted; the connector fetches one more so the caller can tell "there was more"
	Timeout time.Duration
	// FreshnessSQL, optional: a SELECT returning one timestamp — how current the
	// data is. Runs right after SQL.
	FreshnessSQL string
}

type Result struct {
	Columns []string
	Rows    []map[string]any
	AsOf    *time.Time // from FreshnessSQL; nil when the metric declares none
}

// InvalidSQL is a problem with the statement itself (unknown column, table,
// syntax): the author can fix it, so its message is shown to them.
type InvalidSQL struct{ Message string }

func (e *InvalidSQL) Error() string { return e.Message }

type Source interface {
	Config() Config
	Isolation() string
	// Placeholder is the n-th (1-based) bind parameter in this source's SQL.
	Placeholder(n int) string
	Query(ctx context.Context, q Query) (Result, error)
	// Tables checks sql without running it and lists the tables it reads, as
	// schema.table, sorted. args are blanks, one per placeholder. A statement
	// the source rejects is an *InvalidSQL.
	Tables(ctx context.Context, sql string, args []any) ([]string, error)
	Ping(ctx context.Context) error
	Close()
}

// Open connects one administrator-defined source and proves it answers.
func Open(ctx context.Context, cfg Config, url string) (Source, error) {
	k := kind(cfg.Kind)
	if k == nil {
		return nil, fmt.Errorf("unknown kind %q", cfg.Kind)
	}
	s, err := k.open(ctx, cfg, url)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.Ping(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// OpenPlatform connects the built-in default source: a PostgreSQL carrying the
// platform's RLS contract.
func OpenPlatform(ctx context.Context, url string) (Source, error) {
	return openPostgres(ctx, Config{ID: Default, Kind: "postgres", Label: "業務資料庫"}, url, true)
}

var (
	ErrUnknown = errors.New("no such data source")
	// ErrBusy: the source is already running as many queries as it is allowed (P67).
	ErrBusy = errors.New("data source is busy")
	// ErrQuota: the source's daily query allowance is used up (P67).
	ErrQuota = errors.New("data source reached its daily query limit")
)

// limited keeps the platform a modest client of someone else's database (P67):
// a cap on queries in flight, a ceiling on how long one may run, and a daily
// allowance counted in the platform PG so every gateway shares it. Only
// administrator-defined sources are wrapped; the business database is the
// platform's own.
type limited struct {
	Source
	db      *pgxpool.Pool
	tenant  string
	slots   chan struct{} // ponytail: per gateway process, so n replicas allow n × max_concurrent; a shared semaphore (Valkey) if that is too many
	timeout time.Duration
	daily   int // 0 = unlimited
}

// how long a query waits for a free slot before the caller is told to retry
const slotWait = 2 * time.Second

func (l *limited) Query(ctx context.Context, q Query) (Result, error) {
	wait, cancel := context.WithTimeout(ctx, slotWait)
	defer cancel()
	select {
	case l.slots <- struct{}{}:
		defer func() { <-l.slots }()
	case <-wait.Done():
		return Result{}, ErrBusy
	}
	if l.daily > 0 {
		// one statement increments and checks: no row back means the day is used up.
		// A query that then fails still counts — it reached the source.
		var n int
		err := l.db.QueryRow(ctx, `INSERT INTO gw.source_usage AS u (tenant_id, source_id, day, queries) VALUES ($1, $2, (now() AT TIME ZONE 'utc')::date, 1)
			ON CONFLICT (tenant_id, source_id, day) DO UPDATE SET queries = u.queries + 1 WHERE u.queries < $3 RETURNING queries`,
			l.tenant, l.Config().ID, l.daily).Scan(&n)
		if errors.Is(err, pgx.ErrNoRows) {
			return Result{}, ErrQuota
		}
		if err != nil {
			return Result{}, err
		}
	}
	q.Timeout = l.timeout // the source's own setting, shorter or longer than the caller's default
	return l.Source.Query(ctx, q)
}

// Manager resolves a metric's source for a tenant: the built-in default, or a
// row of authz.sources opened on first use and reopened when the row changes.
type Manager struct {
	Default Source            // nil where the business database is not reachable (authz without METRIC_CHECK_DATABASE_URL)
	DB      *pgxpool.Pool     // platform PG; needs SELECT on authz.sources
	Box     *secretbox.Sealer // nil: administrator-defined sources are switched off

	mu    sync.Mutex
	cache map[string]*entry
}

type entry struct {
	src     Source
	version int64
	checked time.Time
}

// how long a changed or deleted row keeps being served from the cache
const recheck = 15 * time.Second

// AAD ties a sealed connection string to its row.
func AAD(tenant, id string) string { return "source:" + tenant + ":" + id }

func (m *Manager) Get(ctx context.Context, tenant, id string) (Source, error) {
	if id == Default {
		if m.Default == nil {
			return nil, ErrUnknown
		}
		return m.Default, nil
	}
	if m.Box == nil || m.DB == nil {
		return nil, ErrUnknown
	}
	key := tenant + "\x00" + id
	m.mu.Lock()
	defer m.mu.Unlock() // ponytail: one lock, so a slow connect holds up other lookups for ≤ 5 s; per-key locks if sources multiply
	e := m.cache[key]
	if e != nil && time.Since(e.checked) < recheck {
		return e.src, nil
	}
	var cfg Config
	var sealed string
	var version int64
	var concurrent, timeoutS int
	var daily *int
	err := m.DB.QueryRow(ctx, `SELECT kind, label, url_sealed, row_version, max_concurrent, timeout_s, daily_queries FROM authz.sources WHERE tenant_id = $1 AND id = $2 AND enabled`, tenant, id).
		Scan(&cfg.Kind, &cfg.Label, &sealed, &version, &concurrent, &timeoutS, &daily)
	if errors.Is(err, pgx.ErrNoRows) {
		m.drop(key)
		return nil, ErrUnknown
	}
	if err != nil {
		return nil, err
	}
	if e != nil && e.version == version {
		e.checked = time.Now()
		return e.src, nil
	}
	url, err := m.Box.Open(sealed, AAD(tenant, id))
	if err != nil {
		return nil, fmt.Errorf("source %s: %w", id, err)
	}
	cfg.ID = id
	src, err := Open(ctx, cfg, string(url))
	if err != nil {
		return nil, fmt.Errorf("source %s: %w", id, err)
	}
	m.drop(key)
	if m.cache == nil {
		m.cache = map[string]*entry{}
	}
	lim := &limited{Source: src, db: m.DB, tenant: tenant, slots: make(chan struct{}, concurrent), timeout: time.Duration(timeoutS) * time.Second}
	if daily != nil {
		lim.daily = *daily
	}
	m.cache[key] = &entry{src: lim, version: version, checked: time.Now()}
	return lim, nil
}

func (m *Manager) drop(key string) {
	if e := m.cache[key]; e != nil {
		delete(m.cache, key)
		go e.src.Close() // waits for queries in flight
	}
}

func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.cache {
		m.drop(k)
	}
	if m.Default != nil {
		m.Default.Close()
	}
}

// --- lineage without a planner

var fromRe = regexp.MustCompile("(?i)\\b(?:from|join)\\s+((?:[`\"]?[A-Za-z_][A-Za-z0-9_$]*[`\"]?\\.)?[`\"]?[A-Za-z_][A-Za-z0-9_$]*[`\"]?)")

// tableCandidates lists what follows FROM / JOIN in sql as (schema, table),
// schema "" when unqualified. The caller keeps the ones its catalog knows,
// which drops CTE names and anything else that only looked like a table.
// ponytail: a regex, for sources whose plan output names aliases instead of
// tables (MySQL) or needs a newer server (ClickHouse). It misses tables listed
// with commas (FROM a, b) and table functions; a SQL parser when that matters.
func tableCandidates(sql string) [][2]string {
	var out [][2]string
	for _, m := range fromRe.FindAllStringSubmatch(sql, -1) {
		name := strings.NewReplacer("`", "", `"`, "").Replace(m[1])
		schema, table, ok := strings.Cut(name, ".")
		if !ok {
			schema, table = "", name
		}
		if c := [2]string{schema, table}; !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out
}
