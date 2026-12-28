package sources

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// clickhouse talks to ClickHouse's HTTP interface: no driver, one request per
// statement, readonly=2 so nothing can be written and only settings may be set.
// Isolation none.
type clickhouse struct {
	cfg        Config
	base       string // scheme://host[:port]
	user, pass string
	database   string
	http       *http.Client
}

func openClickHouse(_ context.Context, cfg Config, raw string) (Source, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("not a ClickHouse HTTP address (https://user:password@host:8443/dbname)")
	}
	c := &clickhouse{cfg: cfg, base: u.Scheme + "://" + u.Host, user: u.User.Username(), database: strings.Trim(u.Path, "/"), http: &http.Client{Timeout: 30 * time.Second}}
	c.pass, _ = u.User.Password()
	if c.database == "" {
		c.database = "default"
	}
	return c, nil
}

func (c *clickhouse) Config() Config           { return c.cfg }
func (c *clickhouse) Isolation() string        { return IsolationNone }
func (c *clickhouse) Placeholder(n int) string { return fmt.Sprintf("{p%d:String}", n) }
func (c *clickhouse) Close()                   { c.http.CloseIdleConnections() }

func (c *clickhouse) Ping(ctx context.Context) error {
	_, err := c.exec(ctx, "SELECT 1", nil, time.Second*5)
	return err
}

type chResult struct {
	Meta []struct{ Name string } `json:"meta"`
	Data []map[string]any        `json:"data"`
}

func (c *clickhouse) exec(ctx context.Context, sql string, args []any, timeout time.Duration) (chResult, error) {
	v := url.Values{"database": {c.database}, "readonly": {"2"}, "default_format": {"JSON"},
		"max_execution_time":                      {strconv.Itoa(max(1, int(timeout.Seconds())))},
		"output_format_json_quote_64bit_integers": {"0"}}
	for i, a := range args {
		v.Set(fmt.Sprintf("param_p%d", i+1), fmt.Sprint(a))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/?"+v.Encode(), strings.NewReader(sql))
	if err != nil {
		return chResult{}, err
	}
	req.Header.Set("X-ClickHouse-User", c.user)
	req.Header.Set("X-ClickHouse-Key", c.pass)
	resp, err := c.http.Do(req)
	if err != nil {
		return chResult{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return chResult{}, err
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 400 {
			msg = msg[:400]
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return chResult{}, fmt.Errorf("clickhouse: %s", msg)
		}
		return chResult{}, &InvalidSQL{msg} // 4xx/5xx with a body is ClickHouse describing what is wrong with the statement
	}
	var out chResult
	if len(body) > 0 {
		if err := json.Unmarshal(body, &out); err != nil {
			return chResult{}, fmt.Errorf("clickhouse: unexpected response: %w", err)
		}
	}
	return out, nil
}

func (c *clickhouse) Query(ctx context.Context, q Query) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, q.Timeout+time.Second)
	defer cancel()
	out, err := c.exec(ctx, fmt.Sprintf("SELECT * FROM (%s) LIMIT %d", q.SQL, q.Limit+1), q.Args, q.Timeout)
	if err != nil {
		return Result{}, err
	}
	res := Result{Rows: out.Data}
	for _, m := range out.Meta {
		res.Columns = append(res.Columns, m.Name)
	}
	if q.FreshnessSQL != "" {
		f, err := c.exec(ctx, fmt.Sprintf("SELECT toUnixTimestamp((%s)) AS t", q.FreshnessSQL), nil, q.Timeout)
		if err != nil {
			return Result{}, fmt.Errorf("freshness_sql: %w", err)
		}
		if len(f.Data) == 1 {
			if secs, ok := f.Data[0]["t"].(float64); ok && secs > 0 {
				t := time.Unix(int64(secs), 0).UTC()
				res.AsOf = &t
			}
		}
	}
	return res, nil
}

func (c *clickhouse) Tables(ctx context.Context, sql string, args []any) ([]string, error) {
	if _, err := c.exec(ctx, "EXPLAIN PLAN "+sql, args, 5*time.Second); err != nil { // analysis only
		return nil, err
	}
	var out []string
	for _, cand := range tableCandidates(sql) {
		db := cand[0]
		if db == "" {
			db = c.database
		}
		r, err := c.exec(ctx, "SELECT concat(database, '.', name) AS t FROM system.tables WHERE database = {p1:String} AND name = {p2:String}", []any{db, cand[1]}, 5*time.Second)
		if err != nil {
			return nil, err
		}
		for _, row := range r.Data {
			if t, ok := row["t"].(string); ok {
				out = append(out, t)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}
