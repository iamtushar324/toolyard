package inbox

import (
	"encoding/json"
	"testing"
)

// Exact is true only when the owner approved this very call: one value for
// each argument, and no argument, or approved parameter, beyond them.
func TestGrantExact(t *testing.T) {
	eq := func(v any) Constraint { return Constraint{Op: "eq", Eq: v} }
	three := json.Number("3")
	for _, tc := range []struct {
		name   string
		params map[string]Constraint
		args   map[string]any
		want   bool
	}{
		{"every argument pinned", map[string]Constraint{"service": eq("web"), "replicas": eq(2.0)}, map[string]any{"service": "web", "replicas": 2.0}, true},
		{"a list pinned as a whole", map[string]Constraint{"ids": eq([]any{"a", "b"})}, map[string]any{"ids": []any{"a", "b"}}, true},
		{"no arguments at all", nil, map[string]any{}, true},
		{"another value", map[string]Constraint{"service": eq("web")}, map[string]any{"service": "api"}, false},
		{"another order", map[string]Constraint{"ids": eq([]any{"a", "b"})}, map[string]any{"ids": []any{"b", "a"}}, false},
		{"an argument nobody approved", map[string]Constraint{"service": eq("web")}, map[string]any{"service": "web", "force": true}, false},
		{"an approved parameter left out", map[string]Constraint{"service": eq("web"), "dry_run": eq(true)}, map[string]any{"service": "web"}, false},
		{"one of a set", map[string]Constraint{"service": {Op: "in", In: []any{"web", "api"}}}, map[string]any{"service": "web"}, false},
		{"a set of one", map[string]Constraint{"service": {Op: "in", In: []any{"web"}}}, map[string]any{"service": "web"}, false},
		{"a prefix", map[string]Constraint{"service": {Op: "prefix", Prefix: "web"}}, map[string]any{"service": "web"}, false},
		{"a range", map[string]Constraint{"replicas": {Op: "range", Lte: &three}}, map[string]any{"replicas": 2.0}, false},
		{"any value", map[string]Constraint{"service": {Op: "any"}}, map[string]any{"service": "web"}, false},
		{"one argument of two is bounded", map[string]Constraint{"service": eq("web"), "replicas": {Op: "any"}}, map[string]any{"service": "web", "replicas": 2.0}, false},
	} {
		g := &Grant{Params: tc.params}
		if got := g.Exact(tc.args); got != tc.want {
			t.Errorf("%s: Exact = %v, want %v", tc.name, got, tc.want)
		}
	}
}
