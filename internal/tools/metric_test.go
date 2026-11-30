package tools

import (
	"reflect"
	"strings"
	"testing"
)

func TestCheckMetricSQL(t *testing.T) {
	ok := []string{
		"SELECT status, count(*) FROM business.orders GROUP BY status",
		"  with x as (select 1) select * from x",
		"SELECT sum(amount) FROM business.orders WHERE status = :status AND created_at > now() - interval '30 days'",
	}
	for _, s := range ok {
		if err := CheckMetricSQL(s); err != nil {
			t.Errorf("%q: %v", s, err)
		}
	}
	bad := map[string]string{
		"":                            "required",
		"DELETE FROM business.orders": "SELECT",
		"SELECT 1; DROP TABLE x":      "';'",
		"SELECT 1 -- comment":         "comments",
		"SELECT pg_sleep(10)":         "PG_SLEEP",
		"SELECT * FROM t WHERE x = 1 UNION SELECT set_config('a','b',false)": "SET_CONFIG",
		"SELECT current_setting('app.user_id')":                              "CURRENT_SETTING",
		"WITH w AS (INSERT INTO t VALUES (1) RETURNING *) SELECT * FROM w":   "INSERT",
	}
	for s, want := range bad {
		err := CheckMetricSQL(s)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want error containing %q", s, err, want)
		}
	}
}

func TestBindMetric(t *testing.T) {
	sql := "SELECT * FROM o WHERE status = :status AND dept = :dept::text AND amount > :min AND status <> :status"
	if got := MetricParams(sql); !reflect.DeepEqual(got, []string{"status", "dept", "min"}) {
		t.Fatalf("params %v", got)
	}
	q, args, err := BindMetric(sql, map[string]string{"status": "paid", "dept": "sales", "min": "100"})
	if err != nil {
		t.Fatal(err)
	}
	if q != "SELECT * FROM o WHERE status = $1::text AND dept = $2::text::text AND amount > $3::text AND status <> $1::text" {
		t.Fatalf("bound: %s", q)
	}
	if !reflect.DeepEqual(args, []any{"paid", "sales", "100"}) {
		t.Fatalf("args %v", args)
	}
	if _, _, err := BindMetric(sql, map[string]string{"status": "paid", "dept": "sales"}); err == nil {
		t.Fatal("missing param accepted")
	}
	if _, _, err := BindMetric("SELECT 1", map[string]string{"x": "1"}); err == nil {
		t.Fatal("unknown param accepted")
	}
	// a :: cast is not a placeholder
	if got := MetricParams("SELECT '1'::int"); got != nil {
		t.Fatalf("cast parsed as param: %v", got)
	}
}
