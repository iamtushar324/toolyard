package codemode

import (
	"fmt"
	"sort"
	"strings"
)

// The check before the first call. A script that names a tool wrongly used
// to run every call before the mistake and then stop, so an agent repaired
// one mistake per run, sometimes after a write. Now the worker reads the
// calls written out in the script (plan_starlark.go, plan_javascript.go) and sends
// them as one plan; the parent, which alone knows the schemas, checks them
// against the caller's catalog and answers with every mistake at once, each
// with the shape the tool takes. Nothing has run by then.
//
// The plan is a hint from a process that is not trusted: it can only make
// the parent refuse to start that same script. Access, policy, approval and
// audit see every real call as before, whatever the plan said.
//
// A problem is certain when every run that goes well makes the call
// (plan_reach.go), the call, as written, can only fail, and the script does
// not catch it: those refuse the script. Anything less (a call in a branch,
// a failure the script catches, an unknown parameter, a string where an
// object belongs, which some servers parse) never stops a script; it is
// shown only when the run fails. An unknown parameter is never certain, whatever the
// schema says: common MCP servers publish "additionalProperties": false and
// then drop what they do not know.

const (
	// maxPlannedCalls caps the calls one plan carries; later ones are not
	// checked.
	maxPlannedCalls = 200
	// maxShapeDepth, maxShapeFields and maxShapeElems bound the arguments a
	// plan describes; what is past them is unknown.
	maxShapeDepth  = 6
	maxShapeFields = 100
	maxShapeElems  = 20
	// maxProblems caps the mistakes one answer lists.
	maxProblems = 12
	// foundBefore is in every refusal plan returns.
	foundBefore = "found before its first tool call"
)

// plannedCall is one tool call (or tool name) written out in a script.
type plannedCall struct {
	Line   int    `json:"line,omitempty"`
	Server string `json:"server,omitempty"`
	Member string `json:"member,omitempty"`
	// Name is a call by name ("Server.tool"), with Server and Member empty.
	Name string `json:"name,omitempty"`
	// NameCaught and ArgsCaught say that a run may go well although the tool
	// does not exist, or although the call fails: try_call, a try block, a
	// call the script may never make.
	NameCaught bool `json:"nameCaught,omitempty"`
	ArgsCaught bool `json:"argsCaught,omitempty"`
	// Args is the argument object as written, nil when the script builds it
	// elsewhere.
	Args *shape `json:"args,omitempty"`
}

// shape is what the source says about a value: its JSON kind, and for an
// object or array written out in place, its parts. K "" is a value only
// running the script gives.
type shape struct {
	K string           `json:"k,omitempty"`
	F map[string]shape `json:"f,omitempty"`
	// Open marks an object that may have more fields than F.
	Open bool    `json:"o,omitempty"`
	E    []shape `json:"e,omitempty"`
}

// planProblem is one mistake the plan showed.
type planProblem struct {
	line    int
	text    string
	help    string
	certain bool
}

// plan checks the calls a script spells out, once, before it starts. It
// returns why the script must not start, or "".
func (s *session) plan(calls []plannedCall, lang string) string {
	s.mu.Lock()
	if s.planned || s.calls > 0 {
		s.mu.Unlock()
		return ""
	}
	s.planned = true
	if s.lang == LanguageAuto {
		s.lang = LanguageStarlark
		if lang == LanguageJavaScript {
			s.lang = LanguageJavaScript
		}
	}
	js := s.lang == LanguageJavaScript
	s.mu.Unlock()
	if len(calls) > maxPlannedCalls {
		calls = calls[:maxPlannedCalls]
	}
	var problems []planProblem
	seen := map[string]bool{}
	certain := false
	for _, c := range calls {
		for _, p := range s.cat.problems(c, js) {
			key := p.text
			if seen[key] {
				continue
			}
			seen[key] = true
			problems = append(problems, p)
			certain = certain || p.certain
		}
	}
	if len(problems) == 0 {
		return ""
	}
	sort.SliceStable(problems, func(i, j int) bool {
		if problems[i].certain != problems[j].certain {
			return problems[i].certain
		}
		return problems[i].line < problems[j].line
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.problems = problems
	if !certain {
		return ""
	}
	n := 0
	for _, p := range problems {
		if p.certain {
			n++
		}
	}
	s.refused = true
	head := "the script has a mistake, " + foundBefore + ": no tool was called"
	if n > 1 {
		head = fmt.Sprintf("the script has %d mistakes, %s: no tool was called", n, foundBefore)
	}
	return head + "\n\n" + problemText(problems)
}

// problemText lists problems, each tool's help once.
func problemText(problems []planProblem) string {
	var b strings.Builder
	shown := map[string]bool{}
	for i, p := range problems {
		if i == maxProblems {
			fmt.Fprintf(&b, "... and %d more\n", len(problems)-i)
			break
		}
		fmt.Fprintf(&b, "%d. ", i+1)
		if p.line > 0 {
			fmt.Fprintf(&b, "line %d: ", p.line)
		}
		b.WriteString(p.text + "\n")
		if p.help != "" && !shown[p.help] {
			shown[p.help] = true
			b.WriteString("   " + strings.ReplaceAll(p.help, "\n", "\n   ") + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// problems checks one planned call.
func (c *catalog) problems(call plannedCall, js bool) []planProblem {
	var srv *server
	var b *binding
	if call.Name != "" {
		var msg string
		if srv, b, msg = c.resolveName(call.Name); msg != "" {
			return []planProblem{{line: call.Line, text: strings.TrimPrefix(msg, "tool call failed: "), certain: !call.NameCaught}}
		}
	} else {
		if srv = c.byIdent(call.Server); srv == nil {
			return []planProblem{{line: call.Line, text: fmt.Sprintf("there is no server %q", call.Server), help: c.serverKeysLine(), certain: !call.NameCaught}}
		}
		if b = srv.find(call.Member); b == nil {
			if names, amb := srv.ambiguous[canonicalName(call.Member)]; amb {
				return []planProblem{{line: call.Line, text: ambiguityError(srv.ident, call.Member, names).Error(), certain: !call.NameCaught}}
			}
			return []planProblem{{line: call.Line, text: c.unknownTool(srv, call.Member), certain: !call.NameCaught}}
		}
	}
	if call.Args == nil {
		return nil
	}
	if _, resumes := call.Args.F[approvalIDArg]; resumes {
		// The call runs with the arguments the human approved.
		return nil
	}
	schema := map[string]any{"type": "object", "properties": b.tool.Properties, "required": toAnySlice(b.tool.Required)}
	ck := shapeCheck{defs: b.tool.Defs, js: js}
	ck.object("", *call.Args, schema, 0)
	if len(ck.found) == 0 {
		return nil
	}
	label := srv.ident + "." + b.tool.Name
	help := ArgumentHelp(label, b.tool)
	out := make([]planProblem, 0, len(ck.found))
	for _, f := range ck.found {
		out = append(out, planProblem{line: call.Line, text: label + ": " + f.text, help: help, certain: f.certain && !call.ArgsCaught})
	}
	return out
}

func toAnySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// shapeCheck compares written-out arguments with a JSON Schema.
type shapeCheck struct {
	defs  map[string]any
	js    bool
	found []shapeProblem
}

type shapeProblem struct {
	text    string
	certain bool
}

func (c *shapeCheck) add(certain bool, format string, args ...any) {
	if len(c.found) < maxProblems {
		c.found = append(c.found, shapeProblem{text: fmt.Sprintf(format, args...), certain: certain})
	}
}

// object checks an object's fields: required ones present, known ones of
// the right kind, unknown ones noted. path is "" for the arguments
// themselves.
func (c *shapeCheck) object(path string, sh shape, schema map[string]any, depth int) {
	props, _ := schema["properties"].(map[string]any)
	prefix := ""
	if path != "" {
		prefix = path + "."
	}
	// Some servers take a parameter in another spelling than their schema's
	// (spreadsheet_id for spreadsheetId), so one is never certain to fail.
	respelled := map[string]string{} // the schema's name -> the script's
	spelled := map[string]string{}   // the script's name -> the schema's
	for given := range sh.F {
		if _, known := props[given]; known {
			continue
		}
		for name := range props {
			if _, both := sh.F[name]; !both && sameWords(given, name) {
				respelled[name], spelled[given] = given, name
			}
		}
	}
	if !sh.Open {
		var missing []string
		for name := range stringSet(schema["required"]) {
			if _, ok := sh.F[name]; ok || respelled[name] != "" {
				continue
			}
			if p, ok := props[name].(map[string]any); ok {
				if _, has := p["default"]; has {
					continue
				}
			}
			missing = append(missing, prefix+name)
		}
		sort.Strings(missing)
		switch len(missing) {
		case 0:
		case 1:
			c.add(true, "the required parameter %s is missing", missing[0])
		default:
			c.add(true, "the required parameters %s are missing", strings.Join(missing, ", "))
		}
	}
	names := make([]string, 0, len(sh.F))
	for name := range sh.F {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		prop, known := props[name]
		switch {
		case known:
			c.value(prefix+name, sh.F[name], prop, depth+1)
		case path == "" && strings.HasPrefix(name, "_"):
			// The gateway's own fields: _reason, _grant and the rest.
		case len(props) == 0:
			// The schema says nothing about its fields.
		case spelled[name] != "":
			c.add(false, "there is no parameter %s: it is spelled %s", prefix+name, spelled[name])
		default:
			c.add(false, "there is no parameter %s", prefix+name)
		}
	}
}

// value checks one written-out value against its schema.
func (c *shapeCheck) value(path string, sh shape, prop any, depth int) {
	if sh.K == "" || depth > maxShapeDepth {
		return
	}
	p, ok := prop.(map[string]any)
	if !ok {
		return
	}
	// One schema behind a $ref or a nullable branch is checked inside;
	// several alternatives only by kind.
	target := p
	for d := 0; target != nil && d <= maxSchemaDepth && len(typeNames(target)) == 0 && target["properties"] == nil && target["items"] == nil; d++ {
		target = innerSchema(target, c.defs)
	}
	kinds := map[string]bool{}
	if !c.kinds(p, kinds, 0) || len(kinds) == 0 {
		return
	}
	if sh.K == "null" {
		// Many servers read null as "not given".
		return
	}
	if !kinds[sh.K] && !(sh.K == "number" && kinds["integer"]) {
		c.mismatch(path, sh.K, kinds, depth)
		return
	}
	if target == nil {
		return
	}
	switch sh.K {
	case "object":
		if target["properties"] != nil {
			c.object(path, sh, target, depth)
		}
	case "array":
		items, ok := target["items"].(map[string]any)
		if !ok {
			return
		}
		for i, e := range sh.E {
			c.value(fmt.Sprintf("%s[%d]", path, i), e, items, depth+1)
		}
	}
}

// mismatch reports a value of the wrong kind. It is certain when no server
// converts it: an object or array where only plain values go, and a plain
// value inside the arguments where an object or array goes. A string in
// place of a whole object parameter may be JSON text, which some servers
// parse, and plain values are converted among themselves.
func (c *shapeCheck) mismatch(path, got string, kinds map[string]bool, depth int) {
	structured := kinds["object"] || kinds["array"]
	certain := false
	switch got {
	case "object", "array":
		certain = true
	default:
		certain = structured && (depth > 1 || got != "string")
	}
	want := make([]string, 0, len(kinds))
	for k := range kinds {
		want = append(want, withArticle(k))
	}
	sort.Strings(want)
	note := ""
	if (got == "object" || got == "array") && kinds["string"] && !structured {
		note = ": send it as JSON text, with json.encode(...)"
		if c.js {
			note = ": send it as JSON text, with JSON.stringify(...)"
		}
	}
	c.add(certain, "%s must be %s, and the script passes %s%s", path, strings.Join(want, " or "), withArticle(got), note)
}

// sameWords reports whether two names differ only in case and separators.
func sameWords(a, b string) bool {
	separators := strings.NewReplacer("_", "", "-", "", ".", "")
	return strings.EqualFold(separators.Replace(a), separators.Replace(b))
}

func withArticle(kind string) string {
	switch kind {
	case "object", "array", "integer":
		return "an " + kind
	case "null":
		return "null"
	}
	return "a " + kind
}

// kinds collects the JSON kinds a schema admits. It returns false when the
// schema does not say.
func (c *shapeCheck) kinds(p map[string]any, out map[string]bool, depth int) bool {
	if p == nil || depth > maxSchemaDepth {
		return false
	}
	if _, ok := p["$ref"]; ok {
		return c.kinds(resolveRef(p, c.defs), out, depth+1)
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if alts, ok := p[key].([]any); ok && len(alts) > 0 {
			for _, a := range alts {
				m, ok := a.(map[string]any)
				if !ok || !c.kinds(m, out, depth+1) {
					return false
				}
			}
			return true
		}
	}
	if _, ok := p["allOf"]; ok {
		return false
	}
	types := typeNames(p)
	if len(types) == 0 {
		return false
	}
	for _, t := range types {
		switch t {
		case "object", "array", "string", "number", "integer", "boolean", "null":
			out[t] = true
		default:
			return false
		}
	}
	return true
}
