package sources

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ikala/agent-platform/internal/audit"
)

const rid = "00000000-0000-4000-8000-000000000063"

func TestTableCandidates(t *testing.T) {
	got := tableCandidates("WITH o AS (SELECT * FROM `shop`.`orders` x JOIN customers c ON c.id = x.cid) SELECT count(*) FROM o join \"dw\".facts f on true")
	want := [][2]string{{"shop", "orders"}, {"", "customers"}, {"", "o"}, {"dw", "facts"}}
	if !slices.Equal(got, want) {
		t.Fatalf("%v", got)
	}
}

func TestOpenRejectsBadAddresses(t *testing.T) {
	for kind, url := range map[string]string{"postgres": "mysql://u:p@h/db", "mysql": "postgres://u:p@h/db", "clickhouse": "tcp://h:9000", "oracle": "x"} {
		if _, err := Open(context.Background(), Config{ID: "x", Kind: kind}, url); err == nil {
			t.Fatalf("%s accepted %s", kind, url)
		}
	}
}

// The platform's own database: lineage from the planner, RLS through the connector.
func TestIntegrationPlatformPostgres(t *testing.T) {
	url := os.Getenv("TEST_GATEWAY_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_GATEWAY_DATABASE_URL not set")
	}
	ctx := context.Background()
	src, err := OpenPlatform(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	got, err := src.Tables(ctx, `WITH o AS (SELECT status, amount FROM business.orders WHERE status = $1::text) SELECT count(*) FROM o`, nil)
	if err != nil || !slices.Equal(got, []string{"business.orders"}) {
		t.Fatalf("tables: %v %v", got, err)
	}
	var inv *InvalidSQL
	if _, err := src.Tables(ctx, `SELECT sum(amout) FROM business.orders`, nil); !errors.As(err, &inv) || !strings.Contains(inv.Message, "amout") {
		t.Fatalf("misspelled column: %v", err)
	}
	count := func(tenant string) int64 {
		res, err := src.Query(ctx, Query{Audit: audit.ForUser("lineage-test", tenant, []string{"sales"}, rid), SQL: `SELECT count(*) AS n FROM business.orders`, Limit: 10, Timeout: 5 * time.Second,
			FreshnessSQL: `SELECT max(created_at) FROM business.orders`})
		if err != nil {
			t.Fatal(err)
		}
		if tenant == "t1" && res.AsOf == nil {
			t.Fatal("no freshness timestamp")
		}
		return res.Rows[0]["n"].(int64)
	}
	if t1, other := count("t1"), count("no-such-tenant"); t1 == 0 || other != 0 {
		t.Fatalf("RLS through the connector: t1=%d other=%d", t1, other)
	}
	if _, err := src.Query(ctx, Query{Audit: audit.ForUser("u", "t1", nil, rid), SQL: `SELECT pg_sleep(2)`, Limit: 1, Timeout: 200 * time.Millisecond}); err == nil {
		t.Fatal("timeout not enforced")
	}
}

// One contract for every administrator-defined kind. Each needs a table
// conn_test(tenant text, amount int, loaded_at <timestamp>) holding (t1, 10), (t1, 20), (t2, 5);
// scripts/sources-testdata.sh creates it. Skipped per kind when its URL is unset.
func TestIntegrationKinds(t *testing.T) {
	for kind, env := range map[string]string{"postgres": "TEST_SRC_POSTGRES_URL", "mysql": "TEST_SRC_MYSQL_URL", "clickhouse": "TEST_SRC_CLICKHOUSE_URL"} {
		t.Run(kind, func(t *testing.T) {
			url := os.Getenv(env)
			if url == "" {
				t.Skip(env + " not set")
			}
			ctx := context.Background()
			src, err := Open(ctx, Config{ID: "x", Kind: kind, Label: kind}, url)
			if err != nil {
				t.Fatal(err)
			}
			defer src.Close()
			if src.Isolation() != IsolationNone {
				t.Fatal("an administrator-defined source claims row-level isolation")
			}
			sql := "SELECT sum(amount) AS total FROM conn_test WHERE tenant = " + src.Placeholder(1)
			tables, err := src.Tables(ctx, sql, []any{""})
			if err != nil || len(tables) != 1 || !strings.HasSuffix(tables[0], ".conn_test") {
				t.Fatalf("tables: %v %v", tables, err)
			}
			var inv *InvalidSQL
			if _, err := src.Tables(ctx, "SELECT sum(amout) FROM conn_test", nil); !errors.As(err, &inv) {
				t.Fatalf("misspelled column: %v", err)
			}
			res, err := src.Query(ctx, Query{SQL: sql, Args: []any{"t1"}, Limit: 10, Timeout: 5 * time.Second, FreshnessSQL: "SELECT max(loaded_at) FROM conn_test"})
			if err != nil || len(res.Rows) != 1 || res.Columns[0] != "total" {
				t.Fatalf("query: %+v %v", res, err)
			}
			if got := strings.TrimSuffix(strings.TrimSuffix(toString(res.Rows[0]["total"]), ".0"), ".00"); got != "30" {
				t.Fatalf("the caller's rows only: total = %v", res.Rows[0]["total"])
			}
			if res.AsOf == nil || time.Since(*res.AsOf) > 24*time.Hour {
				t.Fatalf("freshness: %v", res.AsOf)
			}
			all, err := src.Query(ctx, Query{SQL: "SELECT tenant, amount FROM conn_test", Limit: 2, Timeout: 5 * time.Second})
			if err != nil || len(all.Rows) != 3 {
				t.Fatalf("limit+1 rows expected: %d %v", len(all.Rows), err)
			}
			// read only
			for _, w := range []string{"DELETE FROM conn_test", "INSERT INTO conn_test (tenant, amount) VALUES ('x', 1)"} {
				_, _ = src.Query(ctx, Query{SQL: w, Limit: 1, Timeout: 5 * time.Second})
			}
			after, _ := src.Query(ctx, Query{SQL: "SELECT count(*) AS n FROM conn_test", Limit: 1, Timeout: 5 * time.Second})
			if len(after.Rows) != 1 || toString(after.Rows[0]["n"]) != "3" {
				t.Fatalf("a write got through: %+v", after.Rows)
			}
		})
	}
}

func toString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strings.TrimSuffix(strings.TrimSuffix(strconvF(x), "0"), ".")
	}
	return strings.TrimSpace(strings.Trim(strings.Fields(sprint(v))[0], "{}"))
}

func strconvF(f float64) string { return strconv.FormatFloat(f, 'f', 1, 64) }
func sprint(v any) string       { return fmt.Sprint(v) }

// fake counts and can stall, to test the wrapper without a database
type fake struct {
	Source
	hold    chan struct{}
	timeout time.Duration
}

func (f *fake) Config() Config { return Config{ID: "f"} }
func (f *fake) Query(_ context.Context, q Query) (Result, error) {
	f.timeout = q.Timeout
	if f.hold != nil {
		<-f.hold
	}
	return Result{}, nil
}

func TestLimitedConcurrencyAndTimeout(t *testing.T) {
	f := &fake{hold: make(chan struct{})}
	l := &limited{Source: f, slots: make(chan struct{}, 1), timeout: 3 * time.Second}
	done := make(chan error)
	go func() { _, err := l.Query(context.Background(), Query{Timeout: 5 * time.Second}); done <- err }()
	for len(l.slots) == 0 { // the first query holds the only slot
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond) // do not sit out slotWait in a test
	defer cancel()
	if _, err := l.Query(ctx, Query{Timeout: time.Second}); !errors.Is(err, ErrBusy) {
		t.Fatalf("second query: %v", err)
	}
	close(f.hold)
	if err := <-done; err != nil || f.timeout != 3*time.Second { // the source's setting replaces the caller's 5 s
		t.Fatalf("first query: %v, timeout passed down %v", err, f.timeout)
	}
	if _, err := l.Query(context.Background(), Query{Timeout: time.Second}); err != nil {
		t.Fatalf("slot not released: %v", err)
	}
}
