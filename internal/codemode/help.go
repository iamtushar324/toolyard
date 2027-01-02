package codemode

import (
	"fmt"
	"sort"
	"strings"
)

// What an error tells an agent besides what went wrong: the parameters the
// tool takes, and the tools a wrong name may have meant. Without it an
// agent needs one more call (getToolDocs, tools_search) for each mistake,
// or repeats the mistake.

const (
	// maxHelpBytes caps the parameters one error shows.
	maxHelpBytes = 2 << 10
	// maxSuggestions caps the tools a wrong name is answered with.
	maxSuggestions = 5
	// executeTool is the target of the tool that runs the one it is given.
	executeTool = "tools.execute"
)

// paramType is a tool's parameters as one line of TypeScript: required ones
// first, each group by name, nested objects written out, and what each
// parameter means as a comment. It is far shorter than the JSON Schema and
// says the same about the shape. Past max bytes the comments go first (the
// required parameters' last), then the nested parts, then the types.
func paramType(t Tool, max int) string {
	schema := map[string]any{"type": "object", "properties": t.Properties, "required": toAnySlice(t.Required)}
	if len(t.Properties) == 0 {
		return "no parameters"
	}
	for _, v := range []struct{ open, docs int }{{4, docsAll}, {4, docsRequired}, {4, docsNone}, {2, docsNone}, {1, docsNone}, {0, docsNone}} {
		if s := flatObject(schema, t.Defs, v.open, 0, v.docs); len(s) <= max {
			return s
		}
	}
	names, _ := orderedProps(t.Properties, stringSet(schema["required"]))
	s := "{ " + strings.Join(names, "; ") + " }"
	if len(s) > max {
		s = cut(s, max, "… }")
	}
	return s
}

// ParamType is paramType for a tool described by its schema parts.
func ParamType(props map[string]any, required []string, defs map[string]any, max int) string {
	return paramType(Tool{Properties: props, Required: required, Defs: defs}, max)
}

// orderedProps are an object's fields, required first; n says how many are
// required. An optional name ends in '?'.
func orderedProps(props map[string]any, required map[string]bool) (names []string, n int) {
	var req, opt []string
	for name := range props {
		if required[name] {
			req = append(req, tsKey(name))
		} else {
			opt = append(opt, tsKey(name)+"?")
		}
	}
	sort.Strings(req)
	sort.Strings(opt)
	return append(req, opt...), len(req)
}

// flatType is a schema's TypeScript type on one line. open is how many
// levels of nested objects are written out; level bounds a cyclic schema.
func flatType(v any, defs map[string]any, open, level int) string {
	p, ok := v.(map[string]any)
	if !ok || level > maxSchemaDepth {
		return "unknown"
	}
	if enum := enumValues(p); len(enum) > 0 {
		if len(enum) > maxInlineEnum {
			if len(typeNames(p)) == 0 {
				return tsEnumBaseType(enum)
			}
		} else {
			parts := make([]string, len(enum))
			for i, e := range enum {
				parts[i] = tsLiteral(e)
			}
			return tsUnion(parts)
		}
	}
	if c, ok := p["const"]; ok {
		return tsLiteral(c)
	}
	if _, ok := p["$ref"]; ok {
		if r := resolveRef(p, defs); r != nil {
			return flatType(r, defs, open, level+1)
		}
		return "unknown"
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if alts, ok := p[key].([]any); ok && len(alts) > 0 {
			parts := make([]string, 0, len(alts))
			for _, a := range alts {
				parts = appendDistinct(parts, flatType(a, defs, open, level+1))
			}
			return tsUnion(parts)
		}
	}
	types := typeNames(p)
	if len(types) == 0 {
		switch {
		case p["properties"] != nil:
			types = []string{"object"}
		case p["items"] != nil:
			types = []string{"array"}
		default:
			return "unknown"
		}
	}
	parts := make([]string, 0, len(types))
	for _, t := range types {
		switch t {
		case "string", "boolean", "null":
			parts = appendDistinct(parts, t)
		case "number", "integer":
			parts = appendDistinct(parts, "number")
		case "array":
			if items, ok := p["items"].(map[string]any); ok {
				parts = appendDistinct(parts, tsParen(flatType(items, defs, open, level+1))+"[]")
			} else {
				parts = appendDistinct(parts, "unknown[]")
			}
		case "object":
			parts = appendDistinct(parts, flatObject(p, defs, open, level, docsNone))
		default:
			parts = appendDistinct(parts, "unknown")
		}
	}
	return tsUnion(parts)
}

// Which fields of an object flatObject explains.
const (
	docsNone = iota
	docsRequired
	docsAll
)

// maxParamDoc caps one parameter's comment.
const maxParamDoc = 90

// paramDoc is a parameter's description as a comment, "" for none.
func paramDoc(prop any, defs map[string]any) string {
	d := strings.Join(strings.Fields(schemaDescription(prop, defs)), " ")
	if d = strings.ReplaceAll(d, "*/", "* /"); d == "" {
		return ""
	}
	return " /* " + cut(d, maxParamDoc, "…") + " */"
}

// flatObject is flatType for an object schema; docs says which fields carry
// a comment.
func flatObject(p, defs map[string]any, open, level, docs int) string {
	props, _ := p["properties"].(map[string]any)
	if len(props) == 0 || (open <= 0 && level > 0) {
		return "object"
	}
	required := stringSet(p["required"])
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if required[names[i]] != required[names[j]] {
			return required[names[i]]
		}
		return names[i] < names[j]
	})
	parts := make([]string, len(names))
	for i, name := range names {
		mark := "?"
		if required[name] {
			mark = ""
		}
		parts[i] = tsKey(name) + mark + ": " + flatType(props[name], defs, open-1, level+1)
		if docs == docsAll || docs == docsRequired && required[name] {
			parts[i] += paramDoc(props[name], defs)
		}
	}
	return "{ " + strings.Join(parts, "; ") + " }"
}

// argumentErrors are what servers say when a call's arguments do not fit:
// the MCP SDKs' wording, JSON-RPC's invalid-params code, and the decoders
// behind them.
var argumentErrors = []string{
	"-32602", "invalid argument", "invalid param", "invalid input", "input validation", "validation error",
	"is required", "are required", "missing required", "required parameter", "required property", "field required",
	"unrecognized key", "unknown argument", "unknown parameter", "unknown field", "unexpected argument",
	"unexpected keyword", "unexpected parameter", "unexpected property", "additional properties",
	"cannot unmarshal", "expected object", "expected string", "expected array", "expected number",
}

// IsArgumentError reports whether a failed call's text blames the call's
// arguments.
func IsArgumentError(text string) bool {
	if len(text) > 4<<10 {
		text = text[:4<<10]
	}
	text = strings.ToLower(text)
	for _, s := range argumentErrors {
		if strings.Contains(text, s) {
			return true
		}
	}
	return false
}

// argumentHelp is the line a failure that blames the arguments ends with:
// what the tool takes, once per tool and run. A structured run records the
// server's text for its replay, so its failures stay as they came.
//
// A failure of tools.execute is about the tool it ran.
func (s *session) argumentHelp(t Tool, label, text string, args map[string]any) string {
	if s.record || !IsArgumentError(text) {
		return ""
	}
	if name, _ := args["tool"].(string); t.Target == executeTool && name != "" {
		srv, b := s.cat.byTarget(name)
		if b == nil {
			return ""
		}
		t, label = b.tool, srv.ident+"."+b.tool.Name
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.helped == nil {
		s.helped = map[string]bool{}
	}
	if s.helped[t.Target] {
		return ""
	}
	s.helped[t.Target] = true
	return "\n" + ArgumentHelp(label, t)
}

// ArgumentHelp says what a tool takes, and the admin's notes on its server
// and on it: every error about a call's arguments ends with this.
func ArgumentHelp(label string, t Tool) string {
	return strings.Join(append([]string{label + " takes " + paramType(t, maxHelpBytes)}, noteLines(t.ServerNote, t.Note)...), "\n")
}

// serverKeysLine names the servers a script may call.
func (c *catalog) serverKeysLine() string {
	if len(c.servers) == 0 {
		return "No servers are available to you."
	}
	return "Available server keys: " + strings.Join(c.idents(), ", ")
}

// unknownTool explains a member name srv does not have: the closest tools
// it does have, and a server that has a tool of exactly that name.
func (c *catalog) unknownTool(srv *server, member string) string {
	msg := fmt.Sprintf("%s has no tool %q", srv.ident, member)
	var elsewhere []string
	for _, o := range c.servers {
		if o == srv {
			continue
		}
		if b := o.find(member); b != nil {
			elsewhere = append(elsewhere, o.ident+"."+o.callName(*b))
		}
	}
	if near := srv.nearest(member, maxSuggestions); len(near) > 0 {
		names := make([]string, len(near))
		for i, b := range near {
			names[i] = srv.callName(b)
		}
		msg += "; closest: " + strings.Join(names, ", ")
	}
	if len(elsewhere) > 0 && len(elsewhere) <= 3 {
		msg += "; there is " + strings.Join(elsewhere, " and ")
	}
	msg += ". Find tools with tools_search"
	if srv.note() != "" {
		msg += ". Note from the toolyard admin on " + srv.ident + ": " + srv.note()
	}
	return msg
}

// note is the admin's note on the server, the same on each of its tools.
func (s *server) note() string {
	if len(s.bound) == 0 {
		return ""
	}
	return s.bound[0].tool.ServerNote
}

// callName is the name to show for a tool: its own spelling when a script
// can call it so, else its identifier.
func (s *server) callName(b binding) string {
	if a := aliasName(b.tool.Name); a != "" && s.byIdent[a] != nil {
		return a
	}
	return b.ident
}

// verbClass groups the verbs tools use for one thing, so get_issue finds
// RetrieveEntities and save_issue finds UpdateIssue.
var verbClass = map[string]string{
	"get": "read", "read": "read", "retrieve": "read", "fetch": "read", "show": "read", "view": "read", "describe": "read",
	"list": "find", "search": "find", "find": "find", "query": "find", "lookup": "find",
	"create": "write", "add": "write", "new": "write", "save": "write", "insert": "write", "post": "write",
	"update": "write", "edit": "write", "modify": "write", "set": "write", "patch": "write", "upsert": "write", "change": "write",
	"delete": "remove", "remove": "remove", "archive": "remove", "drop": "remove",
	"run": "run", "execute": "run", "call": "run", "invoke": "run", "start": "run",
}

// stem drops a plural ending, so issue and issues are one word.
func stem(w string) string {
	switch {
	case len(w) > 4 && strings.HasSuffix(w, "ies"):
		return w[:len(w)-3] + "y"
	case len(w) > 3 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss"):
		return w[:len(w)-1]
	}
	return w
}

// verbOf is the class of a name's first verb, "" when it has none.
func verbOf(words []string) string {
	for _, w := range words {
		if c := verbClass[w]; c != "" {
			return c
		}
	}
	return ""
}

// similarity scores how likely a wrong name meant a tool, 0 to 1: shared
// words, verbs of one class counting half (get and list a little less), and
// shared letter pairs for misspellings. A name that asks for one thing is a
// poor match for a tool that does another: get_issue is not DeleteIssue.
func similarity(a, b string) float64 {
	wa, wb := nameWords(a), nameWords(b)
	if len(wa) == 0 || len(wb) == 0 {
		return 0
	}
	shared := 0.0
	for _, x := range wa {
		best := 0.0
		for _, y := range wb {
			switch {
			case stem(x) == stem(y):
				best = 1
			case best < 0.5 && verbClass[x] != "" && verbClass[x] == verbClass[y]:
				best = 0.5
			}
		}
		shared += best
	}
	fit := 1.0
	if va, vb := verbOf(wa), verbOf(wb); va != "" && vb != "" && va != vb {
		if looks := map[string]bool{"read": true, "find": true}; looks[va] && looks[vb] {
			shared += 0.4
		} else {
			fit = 0.6
		}
	}
	words := 2 * shared / float64(len(wa)+len(wb))
	return fit * (0.65*words + 0.35*pairSimilarity(strings.Join(wa, ""), strings.Join(wb, "")))
}

// pairSimilarity is the Dice coefficient of two words' letter pairs.
func pairSimilarity(a, b string) float64 {
	if len(a) < 2 || len(b) < 2 {
		return 0
	}
	pairs := map[string]int{}
	for i := 0; i+2 <= len(a); i++ {
		pairs[a[i:i+2]]++
	}
	shared := 0
	for i := 0; i+2 <= len(b); i++ {
		if pairs[b[i:i+2]] > 0 {
			pairs[b[i:i+2]]--
			shared++
		}
	}
	return 2 * float64(shared) / float64(len(a)+len(b)-2)
}

// nearest are up to n tools a wrong name may have meant, likeliest first.
func (s *server) nearest(member string, n int) []binding {
	type scored struct {
		b binding
		v float64
	}
	var all []scored
	for _, b := range s.bound {
		if v := similarity(member, b.tool.Name); v >= 0.3 {
			all = append(all, scored{b, v})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].v != all[j].v {
			return all[i].v > all[j].v
		}
		return all[i].b.ident < all[j].b.ident
	})
	if len(all) > n {
		all = all[:n]
	}
	out := make([]binding, len(all))
	for i, x := range all {
		out[i] = x.b
	}
	return out
}

// meant names the tool an undefined name in a script most likely was:
// getToolDocs or tools_search written without its server.
func (c *catalog) meant(name string) string {
	for _, s := range c.servers {
		if s.name == "toolyard" {
			if b := s.find(name); b != nil {
				return s.ident + "." + s.callName(*b)
			}
		}
	}
	return ""
}
