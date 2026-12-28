package tools

import (
	"encoding/json"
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
	q, args, err := BindMetric(sql, map[string]string{"status": "paid", "dept": "sales", "min": "100"}, nil, PostgresPlaceholder)
	if err != nil {
		t.Fatal(err)
	}
	if q != "SELECT * FROM o WHERE status = $1::text AND dept = $2::text::text AND amount > $3::text AND status <> $4::text" {
		t.Fatalf("bound: %s", q)
	}
	if !reflect.DeepEqual(args, []any{"paid", "sales", "100", "paid"}) {
		t.Fatalf("args %v", args)
	}
	if _, _, err := BindMetric(sql, map[string]string{"status": "paid", "dept": "sales"}, nil, PostgresPlaceholder); err == nil {
		t.Fatal("missing param accepted")
	}
	if _, _, err := BindMetric("SELECT 1", map[string]string{"x": "1"}, nil, PostgresPlaceholder); err == nil {
		t.Fatal("unknown param accepted")
	}
	// caller parameters (P65): filled by the platform, positional dialects get one argument per use
	csql := "SELECT 1 FROM o WHERE tenant = :caller_tenant AND s = :status AND t2 = :caller_tenant"
	if MetricParams(csql)[0] != "status" || len(MetricParams(csql)) != 1 || CallerParams(csql)[0] != "caller_tenant" {
		t.Fatal("caller params not separated from the model's")
	}
	q, args, err = BindMetric(csql, map[string]string{"status": "paid"}, map[string]string{"caller_tenant": "t1"}, func(int) string { return "?" })
	if err != nil || q != "SELECT 1 FROM o WHERE tenant = ? AND s = ? AND t2 = ?" || !reflect.DeepEqual(args, []any{"t1", "paid", "t1"}) {
		t.Fatalf("caller bind: %s %v %v", q, args, err)
	}
	if _, _, err := BindMetric(csql, map[string]string{"status": "paid", "caller_tenant": "evil"}, map[string]string{"caller_tenant": "t1"}, PostgresPlaceholder); err == nil {
		t.Fatal("the model supplied a caller parameter")
	}
	if _, err := ParseMetricSpec([]byte(`{"sql":"SELECT 1 FROM o WHERE x = :caller_role"}`)); err == nil {
		t.Fatal("unknown caller parameter accepted")
	}
	plain := MetricSpec{SQL: "SELECT count(*) FROM o"}
	if plain.CheckIsolation(true) != nil || plain.CheckIsolation(false) == nil || (MetricSpec{SQL: plain.SQL, Shared: true}).CheckIsolation(false) != nil ||
		(MetricSpec{SQL: csql}).CheckIsolation(false) != nil {
		t.Fatal("isolation check")
	}
	// a :: cast is not a placeholder
	if got := MetricParams("SELECT '1'::int"); got != nil {
		t.Fatalf("cast parsed as param: %v", got)
	}
}

func TestMetricSpec(t *testing.T) {
	ok := `{"sql":"SELECT count(*) FROM o WHERE status = :status AND dept = :dept",
	        "params":{"status":{"description":"訂單狀態","values":{"paid":"已付款","open":"未付款"},"default":"paid"}},
	        "columns":{"count":{"unit":"筆"}},"examples":["已付款訂單有幾筆"]}`
	s, err := ParseMetricSpec([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	// default fills in, free-text param passes through
	got, err := s.Resolve(map[string]string{"dept": "sales"})
	if err != nil || got["status"] != "paid" || got["dept"] != "sales" {
		t.Fatalf("resolve: %v %v", got, err)
	}
	// errors carry what the model needs to retry
	for given, want := range map[string]string{
		`{"status":"shipped","dept":"x"}`: "one of: open（未付款）, paid（已付款）",
		`{"status":"paid"}`:               `missing parameter "dept"`,
		`{"dept":"x","region":"tw"}`:      "this metric takes: status, dept",
	} {
		var g map[string]string
		_ = json.Unmarshal([]byte(given), &g)
		if _, err := s.Resolve(g); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: want %q in error, got %v", given, want, err)
		}
	}
	for _, bad := range []string{
		`{"sql":"SELECT 1","param":{}}`,                                        // typo'd key
		`{"sql":"SELECT 1","params":{"status":{}}}`,                            // no such placeholder
		`{"sql":"SELECT :s","params":{"s":{"values":{"a":""},"default":"b"}}}`, // default outside values
		`{"sql":"DELETE FROM o"}`,                                              // sql check still applies
		`{"sql":"SELECT 1","examples":[""]}`,
	} {
		if _, err := ParseMetricSpec([]byte(bad)); err == nil {
			t.Fatalf("accepted: %s", bad)
		}
	}
}
