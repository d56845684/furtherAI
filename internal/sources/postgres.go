package sources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ikala/agent-platform/internal/audit"
)

// postgres speaks to PostgreSQL in one of two ways.
//
// rls: the platform's own database, which carries the RLS contract — the
// audit.set_context function and policies reading app.user_id / app.tenant_id /
// app.dept_ids (migrations/). The identity is set per transaction, so a pooled
// connection never carries one caller's identity into the next query.
//
// plain: any other PostgreSQL. No identity is set; isolation is the metric's
// job (:caller_* parameters).
type postgres struct {
	cfg  Config
	pool *pgxpool.Pool
	rls  bool
}

func openPostgres(ctx context.Context, cfg Config, url string, rls bool) (Source, error) {
	pc, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, errors.New("not a PostgreSQL connection string (postgres://user:password@host:5432/dbname)")
	}
	if !rls {
		pc.MaxConns = 4 // someone else's database: stay a small client
	}
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, err
	}
	return &postgres{cfg, pool, rls}, nil
}

func (p *postgres) Config() Config                 { return p.cfg }
func (p *postgres) Placeholder(n int) string       { return fmt.Sprintf("$%d::text", n) }
func (p *postgres) Ping(ctx context.Context) error { return p.pool.Ping(ctx) }
func (p *postgres) Close()                         { p.pool.Close() }

func (p *postgres) Isolation() string {
	if p.rls {
		return IsolationRLS
	}
	return IsolationNone
}

func (p *postgres) tx(ctx context.Context, ac audit.Context, fn func(pgx.Tx) error) error {
	if p.rls {
		return audit.WithContext(ctx, p.pool, ac, fn)
	}
	return pgx.BeginFunc(ctx, p.pool, fn)
}

func (p *postgres) Query(ctx context.Context, q Query) (Result, error) {
	var res Result
	err := p.tx(ctx, q.Audit, func(tx pgx.Tx) error {
		// ponytail: READ COMMITTED, so the freshness query sees a snapshot a moment
		// later than the rows. The isolation level cannot change after set_context
		// ran; begin REPEATABLE READ in audit.WithContext if the gap ever matters.
		for _, stmt := range []string{`SET TRANSACTION READ ONLY`, fmt.Sprintf(`SET LOCAL statement_timeout = %d`, q.Timeout.Milliseconds())} {
			if _, err := tx.Exec(ctx, stmt); err != nil {
				return err
			}
		}
		rows, err := tx.Query(ctx, fmt.Sprintf(`SELECT * FROM (%s) metric LIMIT %d`, q.SQL, q.Limit+1), q.Args...)
		if err != nil {
			return err
		}
		for _, fd := range rows.FieldDescriptions() {
			res.Columns = append(res.Columns, fd.Name)
		}
		for rows.Next() {
			vals, err := rows.Values()
			if err != nil {
				rows.Close()
				return err
			}
			row := make(map[string]any, len(vals))
			for i, c := range res.Columns {
				row[c] = vals[i]
			}
			res.Rows = append(res.Rows, row)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if q.FreshnessSQL != "" {
			if err := tx.QueryRow(ctx, fmt.Sprintf(`SELECT (%s)::timestamptz`, q.FreshnessSQL)).Scan(&res.AsOf); err != nil {
				return fmt.Errorf("freshness_sql: %w", err)
			}
		}
		return nil
	})
	return res, err
}

func (p *postgres) Tables(ctx context.Context, sql string, _ []any) ([]string, error) {
	// The planner is the parser: views, CTEs and quoting are resolved by the same
	// code that will run the query. GENERIC_PLAN (PG 16+) plans with the $n
	// placeholders unbound; nothing is executed and no row is read.
	// ponytail: what a function reads inside its body is invisible here, and a view
	// shows up as the tables under it. A SQL parser if either matters.
	conn, err := p.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	// the raw simple-query path: pgx's own would try to substitute the $n itself
	results, err := conn.Conn().PgConn().Exec(ctx, `EXPLAIN (GENERIC_PLAN, VERBOSE, FORMAT JSON) `+sql).ReadAll()
	if err != nil {
		var pe *pgconn.PgError
		if !errors.As(err, &pe) {
			return nil, err
		}
		msg := pe.Message
		if pe.Hint != "" {
			msg += " — " + pe.Hint
		}
		return nil, &InvalidSQL{msg}
	}
	if len(results) != 1 || len(results[0].Rows) != 1 {
		return nil, errors.New("explain: unexpected result shape")
	}
	raw := results[0].Rows[0][0]
	var plan any
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var walk func(any)
	walk = func(n any) {
		switch v := n.(type) {
		case []any:
			for _, x := range v {
				walk(x)
			}
		case map[string]any:
			if rel, ok := v["Relation Name"].(string); ok {
				schema, _ := v["Schema"].(string)
				seen[schema+"."+rel] = true
			}
			for _, x := range v {
				walk(x)
			}
		}
	}
	walk(plan)
	out := make([]string, 0, len(seen))
	for t := range seen {
		out = append(out, t)
	}
	slices.Sort(out)
	return out, nil
}
