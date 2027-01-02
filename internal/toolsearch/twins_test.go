package toolsearch

import (
	"reflect"
	"testing"
)

func twin(server, name string, preferred bool) Hit {
	return Hit{Tool: Tool{Name: server + "." + name, Server: server, CodeName: server + "." + name, Preferred: preferred,
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string"}}}}}
}

func hitNames(hits []Hit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.Tool.Name
	}
	return out
}

func TestPreferTwins(t *testing.T) {
	other := twin("c", "get", true)
	other.Tool.InputSchema = map[string]any{"type": "object"}
	hits := []Hit{twin("a", "get", false), twin("x", "list", false), twin("b", "get", true), other, twin("d", "get", false)}
	got := PreferTwins(hits, nil)
	// b takes the first of the twins' places, a and d the next two; the
	// tool of the same name with other parameters is no twin.
	if want := []string{"b.get", "x.list", "a.get", "c.get", "d.get"}; !reflect.DeepEqual(hitNames(got), want) {
		t.Errorf("PreferTwins = %v, want %v", hitNames(got), want)
	}
	if hitNames(hits)[0] != "a.get" {
		t.Error("PreferTwins changed its input")
	}
	// A server the caller may not call comes after one it may, preferred or
	// not.
	blocked := func(t Tool) bool { return t.Server == "b" }
	if want := []string{"a.get", "x.list", "d.get", "c.get", "b.get"}; !reflect.DeepEqual(hitNames(PreferTwins(hits, blocked)), want) {
		t.Errorf("with b blocked = %v, want %v", hitNames(PreferTwins(hits, blocked)), want)
	}

	folded := Fold(got, func(t Tool) bool { return t.Server == "d" })
	if want := []string{"b.get", "x.list", "c.get"}; !reflect.DeepEqual(hitNames(folded), want) || !reflect.DeepEqual(folded[0].AlsoOn, []string{"a.get"}) ||
		folded[1].AlsoOn != nil || folded[2].AlsoOn != nil {
		t.Errorf("Fold = %v %v", hitNames(folded), folded)
	}
}

func TestWithTwins(t *testing.T) {
	a, x, b := twin("a", "get", false), twin("x", "list", false), twin("b", "get", true)
	a.Score = 0.7
	other := twin("c", "get", false)
	other.Tool.InputSchema = map[string]any{"type": "object"}
	hits := []Hit{a, x}
	got := WithTwins(hits, []Tool{a.Tool, other.Tool, b.Tool, twin("d", "read", false).Tool, x.Tool})
	if want := []string{"a.get", "x.list", "b.get"}; !reflect.DeepEqual(hitNames(got), want) || got[2].Score != 0.7 || len(hits) != 2 {
		t.Errorf("WithTwins = %+v, want %v", got, want)
	}
	if got := WithTwins(nil, []Tool{a.Tool}); len(got) != 0 {
		t.Errorf("WithTwins of nothing = %+v", got)
	}
}

func TestServersSaysEachOnce(t *testing.T) {
	a, b, c := twin("a", "get", false), twin("b", "get", true), twin("c", "list", false)
	a.Tool.ServerNote = "personal"
	b.Tool.ServerDescription, b.Tool.ServerDescriptionSource = "the agents' account", "admin"
	c.Tool.ServerDescription, c.Tool.ServerDescriptionSource = "says who it is", "upstream"
	all := PreferTwins([]Hit{a, b, c, twin("d", "other", false)}, nil)
	shown := Fold(all, nil)
	want := map[string]ServerNote{
		"a": {Note: "personal"},
		"b": {Description: "the agents' account", Preferred: true},
		"c": {Description: "says who it is", Source: "upstream"},
	}
	if got := Servers(shown, all); !reflect.DeepEqual(got, want) {
		t.Errorf("Servers = %+v, want %+v", got, want)
	}
	// Servers of results the limit cut are left out.
	if got := Servers(shown[:1], all); len(got) != 2 || got["c"] != (ServerNote{}) {
		t.Errorf("Servers of the first result = %+v", got)
	}
}
