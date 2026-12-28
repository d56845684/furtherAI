package sources

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// mysqlSource: MySQL, MariaDB and what speaks their protocol. Isolation none.
type mysqlSource struct {
	cfg Config
	db  *sql.DB
}

func openMySQL(_ context.Context, cfg Config, raw string) (Source, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "mysql" || u.Host == "" || len(u.Path) < 2 {
		return nil, errors.New("not a MySQL connection string (mysql://user:password@host:3306/dbname)")
	}
	c := mysql.NewConfig()
	c.User = u.User.Username()
	c.Passwd, _ = u.User.Password()
	c.Net, c.Addr, c.DBName = "tcp", u.Host, strings.TrimPrefix(u.Path, "/")
	if u.Port() == "" {
		c.Addr += ":3306"
	}
	c.ParseTime, c.Loc = true, time.UTC
	c.Timeout, c.ReadTimeout = 5*time.Second, 30*time.Second
	switch tls := u.Query().Get("tls"); tls {
	case "", "false", "true", "skip-verify", "preferred":
		c.TLSConfig = tls
	default:
		return nil, errors.New("tls must be true, false, preferred or skip-verify")
	}
	conn, err := mysql.NewConnector(c)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(conn)
	db.SetMaxOpenConns(4)
	db.SetConnMaxIdleTime(5 * time.Minute)
	return &mysqlSource{cfg, db}, nil
}

func (m *mysqlSource) Config() Config                 { return m.cfg }
func (m *mysqlSource) Isolation() string              { return IsolationNone }
func (m *mysqlSource) Placeholder(int) string         { return "?" }
func (m *mysqlSource) Ping(ctx context.Context) error { return m.db.PingContext(ctx) }
func (m *mysqlSource) Close()                         { m.db.Close() }

func (m *mysqlSource) Query(ctx context.Context, q Query) (Result, error) {
	// the deadline is the timeout: the driver drops the connection when it passes.
	// ponytail: the server may keep working on the abandoned query for a while;
	// MAX_EXECUTION_TIME (MySQL) / max_statement_time (MariaDB) per dialect if it matters.
	ctx, cancel := context.WithTimeout(ctx, q.Timeout)
	defer cancel()
	tx, err := m.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Result{}, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, fmt.Sprintf("SELECT * FROM (%s) metric LIMIT %d", q.SQL, q.Limit+1), q.Args...)
	if err != nil {
		return Result{}, err
	}
	var res Result
	if res.Columns, err = rows.Columns(); err != nil {
		rows.Close()
		return Result{}, err
	}
	for rows.Next() {
		vals := make([]any, len(res.Columns))
		ptrs := make([]any, len(vals))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			rows.Close()
			return Result{}, err
		}
		row := make(map[string]any, len(vals))
		for i, c := range res.Columns {
			if b, ok := vals[i].([]byte); ok { // text and decimals arrive as bytes
				vals[i] = string(b)
			}
			row[c] = vals[i]
		}
		res.Rows = append(res.Rows, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return Result{}, err
	}
	if q.FreshnessSQL != "" {
		var t sql.NullTime
		if err := tx.QueryRowContext(ctx, fmt.Sprintf("SELECT (%s)", q.FreshnessSQL)).Scan(&t); err != nil {
			return Result{}, fmt.Errorf("freshness_sql: %w", err)
		}
		if t.Valid {
			res.AsOf = &t.Time
		}
	}
	return res, nil
}

func (m *mysqlSource) Tables(ctx context.Context, q string, _ []any) ([]string, error) {
	// a server-side PREPARE resolves every table and column without running anything
	stmt, err := m.db.PrepareContext(ctx, q)
	if err != nil {
		var me *mysql.MySQLError
		if errors.As(err, &me) {
			return nil, &InvalidSQL{me.Message}
		}
		return nil, err
	}
	stmt.Close()
	var out []string
	for _, c := range tableCandidates(q) {
		var name string
		err := m.db.QueryRowContext(ctx, `SELECT concat(table_schema, '.', table_name) FROM information_schema.tables
			WHERE table_name = ? AND table_schema = coalesce(nullif(?, ''), database())`, c[1], c[0]).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
