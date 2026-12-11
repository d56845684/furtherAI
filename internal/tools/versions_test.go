package tools

import "testing"

func TestVersions(t *testing.T) {
	const head = "- {name: s, description: d, action: read, resource_type: x, risk: low, input_schema: {type: object, additionalProperties: false}"
	r, err := Parse([]byte(head + ", versions: [{id: v1}, {id: v2, description: lexical}]}\n" + "- {name: plain, description: d, action: read, resource_type: x, risk: low, input_schema: {type: object, additionalProperties: false}}"))
	if err != nil {
		t.Fatal(err)
	}
	s, _ := r.Get("s")
	plain, _ := r.Get("plain")
	for _, c := range []struct {
		tool *Tool
		ask  string
		want string
		ok   bool
	}{{s, "", "v1", true}, {s, "v2", "v2", true}, {s, "v9", "", false}, {plain, "", "", true}, {plain, "v1", "", false}} {
		if v, ok := c.tool.ResolveVersion(c.ask); v.ID != c.want || ok != c.ok {
			t.Errorf("%s@%q = %q, %v; want %q, %v", c.tool.Name, c.ask, v.ID, ok, c.want, c.ok)
		}
	}
	if n, v := SplitName("s@v2"); n != "s" || v != "v2" {
		t.Errorf("SplitName = %q, %q", n, v)
	}
	for _, bad := range []string{"[{id: v1}, {id: v1}]", "[{id: latest}]"} {
		if _, err := Parse([]byte(head + ", versions: " + bad + "}")); err == nil {
			t.Errorf("versions %s accepted", bad)
		}
	}
}
