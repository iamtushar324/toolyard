package guidance

import (
	"errors"
	"strings"
	"testing"
)

func TestValidate(t *testing.T) {
	long := strings.Repeat("é", MaxNote+1)
	many := map[string]string{}
	for i := range MaxTools + 1 {
		many[strings.Repeat("t", i+1)] = "x"
	}
	for name, c := range map[string]struct {
		set Set
		ok  bool
	}{
		"empty":          {Set{}, true},
		"full":           {Set{Note: strings.Repeat("é", MaxNote), Preferred: true, Tools: map[string]string{"get-client": "ids are numbers"}}, true},
		"long note":      {Set{Note: long}, false},
		"long tool note": {Set{Tools: map[string]string{"a": long}}, false},
		"empty name":     {Set{Tools: map[string]string{" ": "x"}}, false},
		"spaced name":    {Set{Tools: map[string]string{"get client": "x"}}, false},
		"too many tools": {Set{Tools: many}, false},
	} {
		err := c.set.Validate()
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok %v", name, err, c.ok)
		}
		if err != nil && !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v does not wrap ErrInvalid", name, err)
		}
	}
}

func TestNormalized(t *testing.T) {
	n := Set{Note: "  hi ", Tools: map[string]string{" a ": " x ", "b": "  "}}.Normalized()
	if n.Note != "hi" || len(n.Tools) != 1 || n.Tools["a"] != "x" {
		t.Fatalf("normalized = %+v", n)
	}
	if !(Set{Note: " ", Tools: map[string]string{"b": ""}}).Normalized().IsZero() {
		t.Error("a set of blanks is not zero")
	}
	if (Set{Preferred: true}).IsZero() {
		t.Error("preferred alone is zero")
	}
}
