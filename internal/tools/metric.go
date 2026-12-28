package tools

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Metric SQL (DESIGN §19 P11): a certified concept of kind=metric carries one
// SELECT in mapping.sql. People write and certify it; the LLM can only pick it
// and fill named parameters (:name → $n::text). These checks are the first
// gate; the gateway also runs it in a READ ONLY transaction with a statement
// timeout, so the static check is defence in depth, not the only wall.

var (
	metricParamRe = regexp.MustCompile(`(^|[^:]):([a-z][a-z0-9_]*)\b`)
	metricStartRe = regexp.MustCompile(`(?is)^\s*(select|with)\b`)
	// ponytail: keyword blocklist, not a parser. READ ONLY + RLS + grants are the real guard.
	metricDenyRe = regexp.MustCompile(`(?i)\b(insert|update|delete|merge|drop|alter|create|grant|revoke|truncate|copy|vacuum|analyze|call|do|set|reset|lock|refresh|cluster|reindex|listen|notify|pg_sleep|pg_read_file|pg_ls_dir|dblink|lo_import|lo_export|current_setting|set_config)\b`)
)

var metricSourceRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

const MaxMetricSQL = 4000

// CheckMetricSQL rejects anything that is not a single plain SELECT.
func CheckMetricSQL(sql string) error {
	s := strings.TrimSpace(sql)
	switch {
	case s == "":
		return errors.New("sql is required")
	case len(s) > MaxMetricSQL:
		return fmt.Errorf("sql longer than %d chars", MaxMetricSQL)
	case strings.ContainsAny(s, ";\x00"):
		return errors.New("sql must be a single statement (no ';')")
	case strings.Contains(s, "--") || strings.Contains(s, "/*"):
		return errors.New("sql must not contain comments")
	case !metricStartRe.MatchString(s):
		return errors.New("sql must start with SELECT or WITH")
	}
	if m := metricDenyRe.FindString(s); m != "" {
		return fmt.Errorf("sql must not contain %q", strings.ToUpper(m))
	}
	return nil
}

// MetricSpec is a metric concept's mapping: the SQL plus the contract the
// model reads before calling it (P19, after Wren AI's MDL: say what the data
// means — allowed values and their meaning, defaults, units, example
// questions — instead of letting the model guess from names).
type MetricSpec struct {
	SQL string `json:"sql"`
	// Source: which registered data source runs the SQL (internal/sources, P63); "" = default.
	Source string `json:"source,omitempty"`
	// Tables the SQL reads, as the source's planner reports them (P64). Filled in
	// when the metric is certified; whatever a person writes here is overwritten.
	Tables []string `json:"tables,omitempty"`
	// FreshnessSQL, optional: one SELECT returning one timestamp — how current the
	// data is (e.g. SELECT max(loaded_at) FROM dw.orders). Answers carry it as data_as_of.
	FreshnessSQL string `json:"freshness_sql,omitempty"`
	// Shared: the result is the same for every caller (see CheckIsolation).
	Shared   bool                    `json:"shared,omitempty"`
	Params   map[string]MetricParam  `json:"params,omitempty"`
	Columns  map[string]MetricColumn `json:"columns,omitempty"`
	Examples []string                `json:"examples,omitempty"` // questions this metric answers; search_terms matches on them
	// Suggested are questions users asked that ran this metric (P20). Never shown
	// to the model or matched on until an admin moves one into Examples.
	Suggested []string `json:"suggested_examples,omitempty"`
}

const MaxSuggestedExamples = 20

type MetricParam struct {
	Description string            `json:"description,omitempty"`
	Values      map[string]string `json:"values,omitempty"` // allowed value → meaning; empty = free text
	Default     *string           `json:"default,omitempty"`
}

type MetricColumn struct {
	Description string `json:"description,omitempty"`
	Unit        string `json:"unit,omitempty"`
}

// ParseMetricSpec decodes and checks a metric mapping. Unknown keys are
// rejected so a typo ("param:") is an error, not a silently ignored contract.
func ParseMetricSpec(raw []byte) (MetricSpec, error) {
	var s MetricSpec
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return s, fmt.Errorf("mapping: %w (allowed keys: sql, source, shared, freshness_sql, params, columns, examples, suggested_examples, tables)", err)
	}
	if err := CheckMetricSQL(s.SQL); err != nil {
		return s, fmt.Errorf("mapping.sql: %w", err)
	}
	if s.Source != "" && !metricSourceRe.MatchString(s.Source) {
		return s, fmt.Errorf("mapping.source: %q is not a source id", s.Source)
	}
	if s.FreshnessSQL != "" {
		if err := CheckMetricSQL(s.FreshnessSQL); err != nil {
			return s, fmt.Errorf("mapping.freshness_sql: %w", err)
		}
		if len(MetricParams(s.FreshnessSQL))+len(CallerParams(s.FreshnessSQL)) > 0 {
			return s, errors.New("mapping.freshness_sql: takes no parameters")
		}
	}
	for _, n := range CallerParams(s.SQL) {
		if !slices.Contains(callerParams, n) {
			return s, fmt.Errorf("mapping.sql: :%s is not a caller parameter (%s)", n, strings.Join(callerParams, ", "))
		}
	}
	if len(s.Tables) > 100 {
		return s, errors.New("mapping.tables: at most 100")
	}
	declared := MetricParams(s.SQL)
	for name, p := range s.Params {
		if !slices.Contains(declared, name) {
			return s, fmt.Errorf("mapping.params.%s: no :%s placeholder in the sql (placeholders: %s)", name, name, strings.Join(declared, ", "))
		}
		if _, ok := p.Values[deref(p.Default)]; p.Default != nil && len(p.Values) > 0 && !ok {
			return s, fmt.Errorf("mapping.params.%s: default %q is not one of its values", name, *p.Default)
		}
	}
	for key, list := range map[string][]string{"examples": s.Examples, "suggested_examples": s.Suggested} {
		if len(list) > MaxSuggestedExamples || slices.ContainsFunc(list, func(e string) bool { return strings.TrimSpace(e) == "" || len(e) > 300 }) {
			return s, fmt.Errorf("mapping.%s: at most %d, each 1..300 chars", key, MaxSuggestedExamples)
		}
	}
	return s, nil
}

// SourceID is the source the metric runs on.
func (s MetricSpec) SourceID() string {
	if s.Source == "" {
		return "default"
	}
	return s.Source
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// Resolve fills defaults and checks declared values. Errors are written for
// the model to act on: they name what is allowed, so the retry can be right.
func (s MetricSpec) Resolve(given map[string]string) (map[string]string, error) {
	declared := MetricParams(s.SQL)
	out := map[string]string{}
	for n, v := range given {
		if !slices.Contains(declared, n) {
			return nil, fmt.Errorf("unknown parameter %q; this metric takes: %s", n, orNone(declared))
		}
		out[n] = v
	}
	for _, n := range declared {
		p := s.Params[n]
		v, ok := out[n]
		if !ok && p.Default != nil {
			v, ok = *p.Default, true
			out[n] = v
		}
		if !ok {
			return nil, fmt.Errorf("missing parameter %q%s", n, p.hint())
		}
		if _, allowed := p.Values[v]; len(p.Values) > 0 && !allowed {
			return nil, fmt.Errorf("parameter %q = %q is not allowed%s", n, v, p.hint())
		}
	}
	return out, nil
}

func (p MetricParam) hint() string {
	var parts []string
	if p.Description != "" {
		parts = append(parts, p.Description)
	}
	if len(p.Values) > 0 {
		vals := make([]string, 0, len(p.Values))
		for v, meaning := range p.Values {
			if meaning != "" {
				v += "（" + meaning + "）"
			}
			vals = append(vals, v)
		}
		sort.Strings(vals)
		parts = append(parts, "one of: "+strings.Join(vals, ", "))
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, "; ") + ")"
}

func orNone(names []string) string {
	if len(names) == 0 {
		return "no parameters"
	}
	return strings.Join(names, ", ")
}

// Caller parameters (P65): :caller_tenant, :caller_user and :caller_depts
// (comma-separated) are filled from the verified identity of whoever asks,
// never by the model. They are how a metric filters rows on a source that has
// no row-level policies of its own.
var callerParams = []string{"caller_tenant", "caller_user", "caller_depts"}

func isCaller(name string) bool { return strings.HasPrefix(name, "caller_") }

func metricNames(sql string, caller bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range metricParamRe.FindAllStringSubmatch(sql, -1) {
		if !seen[m[2]] && isCaller(m[2]) == caller {
			seen[m[2]] = true
			out = append(out, m[2])
		}
	}
	return out
}

// MetricParams lists the :name placeholders the model fills, in order of first use.
func MetricParams(sql string) []string { return metricNames(sql, false) }

// CallerParams lists the :caller_* placeholders the platform fills.
func CallerParams(sql string) []string { return metricNames(sql, true) }

// PostgresPlaceholder is the default dialect: $n, cast to text so the planner
// never has to guess a type.
func PostgresPlaceholder(n int) string { return fmt.Sprintf("$%d::text", n) }

// BindMetric turns :name placeholders into the source's own (ph) and returns
// the arguments in order. Every occurrence gets its own argument, so
// positional dialects (MySQL's ?) work the same as numbered ones. params are
// the model's, caller the platform's; a name missing from both is an error.
func BindMetric(sql string, params, caller map[string]string, ph func(n int) string) (string, []any, error) {
	for n := range params {
		if isCaller(n) || !slices.Contains(MetricParams(sql), n) {
			return "", nil, fmt.Errorf("unknown parameter %q", n)
		}
	}
	var args []any
	var missing string
	q := metricParamRe.ReplaceAllStringFunc(sql, func(m string) string {
		sub := metricParamRe.FindStringSubmatch(m)
		v, ok := params[sub[2]]
		if isCaller(sub[2]) {
			v, ok = caller[sub[2]]
		}
		if !ok {
			missing = sub[2]
		}
		args = append(args, v)
		return sub[1] + ph(len(args))
	})
	if missing != "" {
		return "", nil, fmt.Errorf("missing parameter %q", missing)
	}
	return q, args, nil
}

// CheckIsolation refuses a metric that would show every caller the same rows
// without anyone having decided that: on a source that does not filter rows by
// identity, the SQL must use a :caller_* parameter, or the mapping must say
// shared: true — "this result is the same for everyone allowed to run it".
func (s MetricSpec) CheckIsolation(sourceFiltersRows bool) error {
	if sourceFiltersRows || s.Shared || len(CallerParams(s.SQL)) > 0 {
		return nil
	}
	return errors.New("this data source does not filter rows by user: use :caller_tenant, :caller_user or :caller_depts in the sql, or set \"shared\": true to state that everyone who may run the metric sees the same result")
}
