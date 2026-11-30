package tools

import (
	"errors"
	"os"
	"strings"
	"testing"
)

const good = `
- name: query_orders
  description: q
  action: read
  resource_type: order
  risk: low
  input_schema:
    type: object
    additionalProperties: false
    properties:
      customer_id: { type: string, maxLength: 8 }
      limit: { type: integer, minimum: 1, maximum: 50 }
`

func TestRepoToolsYAMLLoads(t *testing.T) {
	r, err := Load("../../tools.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Get("query_orders"); !ok {
		t.Fatal("query_orders missing from repo tools.yaml")
	}
}

func TestParseRejectsBadDefinitions(t *testing.T) {
	cases := map[string]string{
		"identity field":        strings.Replace(good, "customer_id:", "user_id:", 1),
		"identity field nested": strings.Replace(good, "limit: { type: integer, minimum: 1, maximum: 50 }", "f: { type: object, properties: { Tenant_ID: { type: string } } }", 1),
		"additionalProperties":  strings.Replace(good, "additionalProperties: false", "additionalProperties: true", 1),
		"bad action":            strings.Replace(good, "action: read", "action: delete", 1),
		"bad risk":              strings.Replace(good, "risk: low", "risk: medium", 1),
		"bad name":              strings.Replace(good, "name: query_orders", "name: Query-Orders", 1),
		"duplicate":             good + good,
	}
	for name, y := range cases {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestValidate(t *testing.T) {
	r, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := r.Get("query_orders")

	if err := tool.Validate(map[string]any{"customer_id": "c1", "limit": float64(10)}); err != nil {
		t.Fatalf("valid args rejected: %v", err)
	}
	if err := tool.Validate(nil); err != nil {
		t.Fatalf("empty args rejected: %v", err)
	}

	var ve *ValidationError
	err = tool.Validate(map[string]any{"query": "x", "user_id": "admin"})
	if !errors.As(err, &ve) || ve.Code != "validation.identity_field_forbidden" {
		t.Fatalf("identity field: %v", err)
	}
	err = tool.Validate(map[string]any{"limit": float64(500), "extra": 1})
	if !errors.As(err, &ve) || ve.Code != "validation.invalid_params" || len(ve.Fields) < 2 {
		t.Fatalf("schema violations: %v", err)
	}
	err = tool.Validate(map[string]any{"customer_id": "way-too-long"})
	if !errors.As(err, &ve) || ve.Fields[0].Field != "/customer_id" {
		t.Fatalf("field path: %v", err)
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load("/nonexistent/tools.yaml"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}
