package tools

import (
	"errors"
	"fmt"
	"regexp"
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

// MetricParams lists the :name placeholders in order of first appearance.
func MetricParams(sql string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range metricParamRe.FindAllStringSubmatch(sql, -1) {
		if !seen[m[2]] {
			seen[m[2]] = true
			out = append(out, m[2])
		}
	}
	return out
}

// BindMetric rewrites :name placeholders to $n::text and returns the args in
// that order. Every placeholder must be supplied; extra params are rejected so
// a typo cannot silently widen a filter.
func BindMetric(sql string, params map[string]string) (string, []any, error) {
	names := MetricParams(sql)
	idx := map[string]int{}
	args := make([]any, 0, len(names))
	for i, n := range names {
		v, ok := params[n]
		if !ok {
			return "", nil, fmt.Errorf("missing parameter %q", n)
		}
		idx[n] = i + 1
		args = append(args, v)
	}
	for n := range params {
		if _, ok := idx[n]; !ok {
			return "", nil, fmt.Errorf("unknown parameter %q", n)
		}
	}
	q := metricParamRe.ReplaceAllStringFunc(sql, func(m string) string {
		sub := metricParamRe.FindStringSubmatch(m)
		return fmt.Sprintf("%s$%d::text", sub[1], idx[sub[2]])
	})
	return q, args, nil
}
