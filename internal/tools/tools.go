// Package tools loads tools.yaml, validates tool input against JSON Schema,
// and rejects schemas that carry identity fields (DESIGN §4, §10). Shared by
// gateway (enforcement) and bff (tool declarations for ADK).
package tools

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"
)

type Tool struct {
	Name         string         `yaml:"name" json:"name"`
	Description  string         `yaml:"description" json:"description"`
	Action       string         `yaml:"action" json:"action"`               // read | write
	ResourceType string         `yaml:"resource_type" json:"resource_type"` // document | order | ...
	Risk         string         `yaml:"risk" json:"risk"`                   // low | high (user confirmation) | critical (confirmation + an individual grant)
	InputSchema  map[string]any `yaml:"input_schema" json:"input_schema"`
	Limits       *Limits        `yaml:"limits,omitempty" json:"limits,omitempty"`
	// Versions are implementations of the same tool under one name and one
	// input schema; the first is the default. A caller pins one as name@id
	// (an agent's tool list, an MCP call). Not a permission: whoever may use
	// the tool may use any version.
	Versions []Version `yaml:"versions,omitempty" json:"versions,omitempty"`
	// I18n is what people see (P54), by locale ("zh-TW", "en"): a display name and a
	// description written for them. Description above stays what the model reads.
	I18n map[string]Text `yaml:"i18n,omitempty" json:"i18n,omitempty"`

	schema *jsonschema.Schema
}

type Version struct {
	ID          string `yaml:"id" json:"id"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"` // replaces the tool's description for the model when set
}

// SplitName cuts "search_docs@v2" into name and version ("" = default).
func SplitName(s string) (name, version string) {
	name, version, _ = strings.Cut(s, "@")
	return
}

// ResolveVersion returns the version a call runs: the default when none is
// asked for, and false when the asked one does not exist.
func (t *Tool) ResolveVersion(v string) (Version, bool) {
	if v == "" {
		if len(t.Versions) == 0 {
			return Version{}, true
		}
		return t.Versions[0], true
	}
	for _, x := range t.Versions {
		if x.ID == v {
			return x, true
		}
	}
	return Version{}, false
}

// Limits bound a high-risk tool by the amount carried in one of its arguments
// (P16, DESIGN §19.2 #1). Enforced by gateway before the confirmation card is
// even shown; the daily cap is a rolling 24 h window per user.
type Limits struct {
	AmountField         string   `yaml:"amount_field" json:"amount_field"`
	MaxPerCall          float64  `yaml:"max_per_call" json:"max_per_call,omitempty"`
	MaxPerDay           float64  `yaml:"max_per_day" json:"max_per_day,omitempty"`
	SecondApproverAbove *float64 `yaml:"second_approver_above" json:"second_approver_above,omitempty"` // nil = never; 0 = always
	ApproverRoles       []string `yaml:"approver_roles" json:"approver_roles,omitempty"`
}

// Text is a tool's display name, description and category in one language.
type Text struct {
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Category    string `yaml:"category,omitempty" json:"category,omitempty"` // what the catalog groups by, e.g. 知識庫 / Knowledge
}

var localeRe = regexp.MustCompile(`^[a-z]{2}(-[A-Z]{2})?$`)

// NeedsConfirmation: the user confirms each call on screen before it runs.
func (t *Tool) NeedsConfirmation() bool { return t.Risk == "high" || t.Risk == "critical" }

// Amount reads the limited argument; missing or non-numeric → 0.
func (t *Tool) Amount(args map[string]any) float64 {
	if t.Limits == nil {
		return 0
	}
	switch v := args[t.Limits.AmountField].(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	}
	return 0
}

// NeedsSecondApprover: another user with one of ApproverRoles must approve
// after the requester confirmed.
func (t *Tool) NeedsSecondApprover(amount float64) bool {
	return t.Limits != nil && t.Limits.SecondApproverAbove != nil && amount > *t.Limits.SecondApproverAbove
}

type Registry struct {
	byName map[string]*Tool
	order  []string
}

var (
	nameRe    = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	versionRe = regexp.MustCompile(`^v[0-9]+$`)
	// IdentityFields may never appear as a tool parameter (DESIGN §19.1).
	IdentityFields = []string{"user_id", "uid", "sub", "subject", "owner", "owner_id",
		"dept", "dept_id", "dept_ids", "role", "roles", "tenant", "tenant_id", "actor"}
)

func IsIdentityField(name string) bool {
	return slices.Contains(IdentityFields, strings.ToLower(name))
}

func Load(path string) (*Registry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse validates every tool definition up front so a bad tools.yaml fails
// deployment, not the first request.
func Parse(b []byte) (*Registry, error) {
	var list []*Tool
	if err := yaml.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("tools.yaml: %w", err)
	}
	r := &Registry{byName: make(map[string]*Tool, len(list))}
	for _, t := range list {
		if err := t.validateDefinition(); err != nil {
			return nil, fmt.Errorf("tool %q: %w", t.Name, err)
		}
		if _, dup := r.byName[t.Name]; dup {
			return nil, fmt.Errorf("tool %q: duplicate name", t.Name)
		}
		r.byName[t.Name] = t
		r.order = append(r.order, t.Name)
	}
	return r, nil
}

func (t *Tool) validateDefinition() error {
	switch {
	case !nameRe.MatchString(t.Name):
		return errors.New("name must match ^[a-z][a-z0-9_]{0,63}$")
	case t.Description == "":
		return errors.New("description required")
	case t.Action != "read" && t.Action != "write":
		return errors.New("action must be read or write")
	case t.ResourceType == "":
		return errors.New("resource_type required")
	case t.Risk != "low" && t.Risk != "high" && t.Risk != "critical":
		return errors.New("risk must be low, high or critical")
	case t.InputSchema == nil:
		return errors.New("input_schema required")
	case slices.ContainsFunc(slices.Collect(maps.Keys(t.I18n)), func(l string) bool {
		x := t.I18n[l]
		return !localeRe.MatchString(l) || x.Name == "" || utf8.RuneCountInString(x.Name) > 40 || utf8.RuneCountInString(x.Description) > 300 || utf8.RuneCountInString(x.Category) > 20
	}):
		return errors.New("i18n: keys are locales like zh-TW or en; each needs a name (≤ 40 characters) and may have a description (≤ 300) and a category (≤ 20)")
	case t.InputSchema["type"] != "object":
		return errors.New("input_schema.type must be object")
	case t.InputSchema["additionalProperties"] != false:
		return errors.New("input_schema.additionalProperties must be false")
	}
	if f := findIdentityField(t.InputSchema); f != "" {
		return fmt.Errorf("input_schema declares identity field %q; identity comes from the token only", f)
	}
	for i, v := range t.Versions {
		if !versionRe.MatchString(v.ID) || slices.ContainsFunc(t.Versions[:i], func(x Version) bool { return x.ID == v.ID }) {
			return fmt.Errorf("versions: id %q must match ^v[0-9]+$ and be unique", v.ID)
		}
	}
	if l := t.Limits; l != nil {
		props, _ := t.InputSchema["properties"].(map[string]any)
		prop, _ := props[l.AmountField].(map[string]any)
		switch {
		case !t.NeedsConfirmation():
			return errors.New("limits only apply to risk: high / critical tools")
		case prop["type"] != "number" && prop["type"] != "integer":
			return fmt.Errorf("limits.amount_field %q must be a number/integer property", l.AmountField)
		case l.MaxPerCall < 0 || l.MaxPerDay < 0 || (l.SecondApproverAbove != nil && *l.SecondApproverAbove < 0):
			return errors.New("limits must not be negative")
		case l.SecondApproverAbove != nil && len(l.ApproverRoles) == 0:
			return errors.New("limits.approver_roles required with second_approver_above")
		}
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource(t.Name+".json", t.InputSchema); err != nil {
		return err
	}
	s, err := c.Compile(t.Name + ".json")
	if err != nil {
		return fmt.Errorf("input_schema: %w", err)
	}
	t.schema = s
	return nil
}

// findIdentityField walks every `properties` map in the schema (nested
// objects, arrays, allOf/oneOf/anyOf) and returns the first forbidden name.
func findIdentityField(node any) string {
	switch n := node.(type) {
	case map[string]any:
		if props, ok := n["properties"].(map[string]any); ok {
			for name, sub := range props {
				if IsIdentityField(name) {
					return name
				}
				if f := findIdentityField(sub); f != "" {
					return name + "." + f
				}
			}
		}
		for _, k := range []string{"items", "allOf", "anyOf", "oneOf", "not", "if", "then", "else"} {
			if f := findIdentityField(n[k]); f != "" {
				return f
			}
		}
	case []any:
		for _, x := range n {
			if f := findIdentityField(x); f != "" {
				return f
			}
		}
	}
	return ""
}

func (r *Registry) Get(name string) (*Tool, bool) {
	t, ok := r.byName[name]
	return t, ok
}

func (r *Registry) List() []*Tool {
	out := make([]*Tool, 0, len(r.order))
	for _, n := range r.order {
		out = append(out, r.byName[n])
	}
	return out
}

// ValidationError lists offending fields for a validation.* problem.
type ValidationError struct {
	Code   string // validation.identity_field_forbidden | validation.invalid_params
	Fields []Field
}

type Field struct {
	Field   string
	Message string
}

func (e *ValidationError) Error() string {
	var b strings.Builder
	b.WriteString(e.Code)
	for _, f := range e.Fields {
		fmt.Fprintf(&b, "; %s: %s", f.Field, f.Message)
	}
	return b.String()
}

// Validate checks args (decoded JSON) against the tool schema. Identity
// fields are reported with their own code even though additionalProperties
// would also reject them, so the attempt is auditable as security-relevant.
func (t *Tool) Validate(args map[string]any) error {
	for k := range args {
		if IsIdentityField(k) {
			return &ValidationError{Code: "validation.identity_field_forbidden", Fields: []Field{{k, "identity fields are not accepted as parameters"}}}
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	err := t.schema.Validate(args)
	if err == nil {
		return nil
	}
	ve := &ValidationError{Code: "validation.invalid_params"}
	var jv *jsonschema.ValidationError
	if errors.As(err, &jv) {
		for _, leaf := range leaves(jv) {
			ve.Fields = append(ve.Fields, Field{Field: "/" + strings.Join(leaf.InstanceLocation, "/"), Message: leaf.ErrorKind.KeywordPath()[0] + ": " + leaf.Error()})
		}
	} else {
		ve.Fields = []Field{{"/", err.Error()}}
	}
	return ve
}

func leaves(e *jsonschema.ValidationError) []*jsonschema.ValidationError {
	if len(e.Causes) == 0 {
		return []*jsonschema.ValidationError{e}
	}
	var out []*jsonschema.ValidationError
	for _, c := range e.Causes {
		out = append(out, leaves(c)...)
	}
	return out
}
