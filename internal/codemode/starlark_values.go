package codemode

import (
	"fmt"
	"strings"

	starlarkjson "go.starlark.net/lib/json"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
)

// serverValue is one server as a Starlark script sees it: its tools as
// attributes. dir() and the spelling hint list the real names; the loose
// spellings work but are not shown.
type serverValue struct {
	ident   string
	members starlark.StringDict
	loose   starlark.StringDict
}

var _ starlark.HasAttrs = (*serverValue)(nil)

func (v *serverValue) String() string {
	return fmt.Sprintf("<server %s: %d names; dir(%s) lists them>", v.ident, len(v.members), v.ident)
}
func (v *serverValue) Type() string         { return "struct" }
func (v *serverValue) Freeze()              {}
func (v *serverValue) Truth() starlark.Bool { return starlark.True }

// Hash is the identifier's: a run binds one value to each.
func (v *serverValue) Hash() (uint32, error) { return starlark.String(v.ident).Hash() }

func (v *serverValue) AttrNames() []string { return v.members.Keys() }

func (v *serverValue) Attr(name string) (starlark.Value, error) {
	if m, ok := v.members[name]; ok {
		return m, nil
	}
	if m, ok := v.loose[name]; ok {
		return m, nil
	}
	return nil, starlark.NoSuchAttrError(fmt.Sprintf("%s struct has no .%s attribute", v.ident, name))
}

// jsonModule is Starlark's json module (encode, decode, indent,
// encode_indent) with Python's two names beside them, which is what agents
// write: json.loads(text) and json.dumps(value, indent=2).
var jsonModule = func() *starlarkstruct.Module {
	members := starlark.StringDict{}
	for k, v := range starlarkjson.Module.Members {
		members[k] = v
	}
	members["loads"] = members["decode"]
	members["dumps"] = starlark.NewBuiltin("json.dumps", jsonDumps)
	return &starlarkstruct.Module{Name: "json", Members: members}
}()

// jsonDumps is json.dumps(value, indent=None). Python's other options
// (sort_keys, ensure_ascii, default, separators) are accepted and change
// nothing that matters to a reader of the JSON.
func jsonDumps(_ *starlark.Thread, fn *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var value, indent, sortKeys, ascii, dflt, separators starlark.Value
	if err := starlark.UnpackArgs(fn.Name(), args, kwargs, "obj", &value, "indent?", &indent,
		"sort_keys?", &sortKeys, "ensure_ascii?", &ascii, "default?", &dflt, "separators?", &separators); err != nil {
		return nil, err
	}
	v, err := toGo(value)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", fn.Name(), err)
	}
	pad := ""
	switch in := indent.(type) {
	case starlark.Int:
		if n, ok := in.Int64(); ok && n > 0 {
			pad = strings.Repeat(" ", int(min(n, 8)))
		}
	case starlark.String:
		pad = cut(string(in), 8, "")
	}
	text, err := jsonText(v, pad)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", fn.Name(), err)
	}
	return starlark.String(text), nil
}
