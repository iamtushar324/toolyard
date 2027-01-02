package codemode

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Reading the tool calls off a JavaScript script. This is no parser: it
// splits the source into tokens and looks for tools.Server.tool({...}) and
// its relatives. Whatever it cannot read for certain it leaves out, and a
// script it cannot split is not checked at all: a missed mistake costs what
// it cost before, a wrong refusal would cost a working script.

type jsTokenKind int

const (
	jsPunct jsTokenKind = iota
	jsIdent
	jsString
	jsTemplate // a template literal; its ${} parts are streams of their own
	jsNumber
	jsRegex
)

type jsToken struct {
	kind jsTokenKind
	// text is the identifier or punctuation, or a string's value.
	text string
	line int
}

const (
	// maxJSTokens bounds the work on one script.
	maxJSTokens = 200_000
	// maxTemplateDepth bounds templates nested in templates.
	maxTemplateDepth = 20
)

// jsScanner splits source into token streams: the script itself, and one
// for each ${} part of a template literal.
type jsScanner struct {
	src     string
	pos     int
	line    int
	n       int
	streams [][]jsToken
}

// jsTokens is the streams of a script; ok is false when it cannot be split.
func jsTokens(src string) (streams [][]jsToken, ok bool) {
	sc := &jsScanner{src: src, line: 1}
	toks, ok := sc.scan(false, 0)
	if !ok {
		return nil, false
	}
	return append([][]jsToken{toks}, sc.streams...), true
}

// regexAfter are the keywords a '/' after which starts a regex literal.
var regexAfter = map[string]bool{
	"return": true, "typeof": true, "case": true, "in": true, "of": true, "delete": true, "void": true,
	"throw": true, "new": true, "do": true, "else": true, "await": true, "yield": true, "instanceof": true,
}

// scan reads tokens to the end of the source, or, inside a template's ${},
// to the brace that closes it.
func (s *jsScanner) scan(inTemplate bool, depth int) ([]jsToken, bool) {
	var out []jsToken
	braces := 0
	for s.pos < len(s.src) {
		if s.n++; s.n > maxJSTokens {
			return nil, false
		}
		c := s.src[s.pos]
		switch {
		case c == '\n':
			s.line++
			s.pos++
		case c == ' ' || c == '\t' || c == '\r':
			s.pos++
		case strings.HasPrefix(s.src[s.pos:], "//"):
			if i := strings.IndexByte(s.src[s.pos:], '\n'); i >= 0 {
				s.pos += i
			} else {
				s.pos = len(s.src)
			}
		case strings.HasPrefix(s.src[s.pos:], "/*"):
			i := strings.Index(s.src[s.pos+2:], "*/")
			if i < 0 {
				return nil, false
			}
			s.line += strings.Count(s.src[s.pos:s.pos+2+i], "\n")
			s.pos += i + 4
		case c == '"' || c == '\'':
			line := s.line
			text, ok := s.quoted(c)
			if !ok {
				return nil, false
			}
			out = append(out, jsToken{jsString, text, line})
		case c == '`':
			line := s.line
			if !s.template(depth) {
				return nil, false
			}
			out = append(out, jsToken{jsTemplate, "", line})
		case c >= '0' && c <= '9':
			start := s.pos
			for s.pos < len(s.src) && (isJSWord(rune(s.src[s.pos])) || s.src[s.pos] == '.') {
				s.pos++
			}
			out = append(out, jsToken{jsNumber, s.src[start:s.pos], s.line})
		case c == '/' && regexStarts(out):
			if !s.regex() {
				return nil, false
			}
			out = append(out, jsToken{jsRegex, "", s.line})
		default:
			r, size := utf8.DecodeRuneInString(s.src[s.pos:])
			if isJSWord(r) || r == '#' {
				start := s.pos
				for s.pos < len(s.src) {
					r, size = utf8.DecodeRuneInString(s.src[s.pos:])
					if !isJSWord(r) && !(s.pos == start && r == '#') {
						break
					}
					s.pos += size
				}
				out = append(out, jsToken{jsIdent, s.src[start:s.pos], s.line})
				continue
			}
			if unicode.IsSpace(r) || r == '\uFEFF' {
				s.pos += size
				continue
			}
			p := s.punct()
			switch p {
			case "{":
				braces++
			case "}":
				if braces == 0 {
					return out, inTemplate
				}
				braces--
			}
			out = append(out, jsToken{jsPunct, p, s.line})
		}
	}
	return out, !inTemplate
}

func isJSWord(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// punct reads one punctuation token. Only those the reader must not
// confuse are longer than a character.
func (s *jsScanner) punct() string {
	for _, p := range []string{"...", "===", "!==", "=>", "==", "!=", "<=", ">=", "?.", "??", "&&", "||"} {
		if strings.HasPrefix(s.src[s.pos:], p) {
			if p == "?." && s.pos+2 < len(s.src) && s.src[s.pos+2] >= '0' && s.src[s.pos+2] <= '9' {
				continue // a ? .5 : 1
			}
			s.pos += len(p)
			return p
		}
	}
	_, size := utf8.DecodeRuneInString(s.src[s.pos:])
	p := s.src[s.pos : s.pos+size]
	s.pos += size
	return p
}

// quoted reads a string literal. Its value is exact unless it has escapes
// other than quotes and backslashes, which no tool name has.
func (s *jsScanner) quoted(q byte) (string, bool) {
	var b strings.Builder
	for s.pos++; s.pos < len(s.src); s.pos++ {
		switch c := s.src[s.pos]; c {
		case q:
			s.pos++
			return b.String(), true
		case '\n':
			return "", false
		case '\\':
			if s.pos++; s.pos >= len(s.src) {
				return "", false
			}
			if s.src[s.pos] == '\n' {
				s.line++
				continue
			}
			b.WriteByte(s.src[s.pos])
		default:
			b.WriteByte(c)
		}
	}
	return "", false
}

// template skips a template literal, scanning its ${} parts.
func (s *jsScanner) template(depth int) bool {
	if depth >= maxTemplateDepth {
		return false
	}
	for s.pos++; s.pos < len(s.src); {
		switch c := s.src[s.pos]; {
		case c == '`':
			s.pos++
			return true
		case c == '\\':
			if s.pos+1 < len(s.src) && s.src[s.pos+1] == '\n' {
				s.line++
			}
			s.pos += 2
		case c == '\n':
			s.line++
			s.pos++
		case strings.HasPrefix(s.src[s.pos:], "${"):
			s.pos += 2
			toks, ok := s.scan(true, depth+1)
			if !ok {
				return false
			}
			s.streams = append(s.streams, toks)
		default:
			s.pos++
		}
	}
	return false
}

// regexStarts reports whether a '/' after these tokens starts a regex
// rather than dividing.
func regexStarts(before []jsToken) bool {
	if len(before) == 0 {
		return true
	}
	switch last := before[len(before)-1]; last.kind {
	case jsPunct:
		return last.text != ")" && last.text != "]" && last.text != "}"
	case jsIdent:
		return regexAfter[last.text]
	}
	return false
}

func (s *jsScanner) regex() bool {
	class := false
	for s.pos++; s.pos < len(s.src); s.pos++ {
		switch s.src[s.pos] {
		case '\n':
			return false
		case '\\':
			s.pos++
		case '[':
			class = true
		case ']':
			class = false
		case '/':
			if class {
				continue
			}
			for s.pos++; s.pos < len(s.src) && isJSWord(rune(s.src[s.pos])); s.pos++ {
			}
			return true
		}
	}
	return false
}

// jsHelpers are the members of tools that are no server.
var jsHelpers = map[string]bool{"call": true, "tryCall": true, "parallel": true, "search": true, "sleep": true}

// jsPlan lists the tool calls written out in a script.
func jsPlan(code string) []plannedCall {
	streams, ok := jsTokens(code)
	if !ok {
		return nil
	}
	// One catch anywhere, and a failure may be handled: a helper called
	// inside a try block, a promise with a handler. Then the plan only
	// reports.
	caught := false
	aliases := map[string]string{}
	for _, toks := range streams {
		for i, t := range toks {
			if t.kind != jsIdent {
				continue
			}
			member := i > 0 && isMemberDot(toks[i-1])
			next := jsAt(toks, i+1)
			switch {
			case t.text == "catch" || t.text == "allSettled" || t.text == "then" || t.text == "finally":
				caught = true
			case t.text == "tools" && !member:
				prev := jsAt(toks, i-1)
				if prev.kind == jsIdent && (prev.text == "const" || prev.text == "let" || prev.text == "var" || prev.text == "function" || prev.text == "class") {
					return nil // another object of that name
				}
				if next.kind == jsPunct {
					switch next.text {
					case ".", "?.", "[", ";", ":", "===", "!==", "==", "!=":
					default:
						caught = true // passed on, a parameter, reassigned
					}
				}
			case t.text == "const" && next.kind == jsIdent:
				// const L = tools.LinearForAgent;
				if name, srv := next.text, jsAt(toks, i+5); jsAt(toks, i+2).text == "=" && jsAt(toks, i+3).text == "tools" &&
					jsAt(toks, i+4).text == "." && srv.kind == jsIdent && !jsHelpers[srv.text] {
					after := jsAt(toks, i+6)
					if after.kind == jsPunct && (after.text == ";" || after.text == ",") || after.line > srv.line {
						if _, twice := aliases[name]; twice {
							aliases[name] = ""
						} else {
							aliases[name] = srv.text
						}
					}
				}
			}
		}
	}
	var plan []plannedCall
	add := func(pc plannedCall) {
		pc.NameCaught = pc.NameCaught || caught
		pc.ArgsCaught = pc.ArgsCaught || caught
		if len(plan) < maxPlannedCalls {
			plan = append(plan, pc)
		}
	}
	// probed are the servers and tools the script also uses as values
	// (if (tools.A.b), Object.keys(tools.A)): it may be asking whether they
	// exist, so a wrong name there is not certain to fail.
	probed := map[string]bool{}
	for _, toks := range streams {
		for i, t := range toks {
			if len(plan) == maxPlannedCalls {
				break
			}
			if t.kind != jsIdent || (i > 0 && isMemberDot(toks[i-1])) {
				continue
			}
			server, at := "", 0
			if t.text == "tools" {
				name, next := jsMember(toks, i+1)
				if name == "" {
					continue
				}
				if jsHelpers[name] {
					if (name == "call" || name == "tryCall") && jsAt(toks, next).text == "(" && jsAt(toks, next+1).kind == jsString {
						sep := jsAt(toks, next+2)
						if sep.kind != jsPunct || (sep.text != "," && sep.text != ")") {
							continue
						}
						pc := plannedCall{Line: t.line, Name: jsAt(toks, next+1).text, Args: &shape{K: "object"}}
						if sep.text == "," {
							pc.Args = jsArgs(toks, next+3)
						}
						pc.NameCaught, pc.ArgsCaught = name == "tryCall", name == "tryCall"
						add(pc)
					}
					continue
				}
				server, at = name, next
			} else if srv := aliases[t.text]; srv != "" {
				server, at = srv, i+1
			} else {
				continue
			}
			member, next := jsMember(toks, at)
			if member == "" {
				if before := jsAt(toks, i-1); t.text != "tools" && before.kind == jsIdent && before.text == "const" {
					continue // where the variable is made
				}
				if def := jsAt(toks, i-2); t.text != "tools" || def.kind != jsIdent || aliases[def.text] != server {
					probed[server] = true
				}
				continue
			}
			if open := jsAt(toks, next); open.kind != jsPunct || open.text != "(" {
				probed[server+"."+member] = true
				continue
			}
			add(plannedCall{Line: t.line, Server: server, Member: member, Args: jsArgs(toks, next+1)})
		}
	}
	for i, pc := range plan {
		if probed[pc.Server] || probed[pc.Server+"."+pc.Member] {
			plan[i].NameCaught = true
		}
	}
	return plan
}

func isMemberDot(t jsToken) bool { return t.kind == jsPunct && (t.text == "." || t.text == "?.") }

// jsAt is a token, or an empty one past either end.
func jsAt(toks []jsToken, i int) jsToken {
	if i < 0 || i >= len(toks) {
		return jsToken{kind: jsPunct}
	}
	return toks[i]
}

// jsMember reads .name or ["name"] at i, and returns the index after it.
func jsMember(toks []jsToken, i int) (string, int) {
	switch t := jsAt(toks, i); {
	case t.kind == jsPunct && t.text == "." && jsAt(toks, i+1).kind == jsIdent:
		return toks[i+1].text, i + 2
	case t.kind == jsPunct && t.text == "[" && jsAt(toks, i+1).kind == jsString && jsAt(toks, i+2).text == "]":
		return toks[i+1].text, i + 3
	}
	return "", i
}

// jsArgs is the argument object of the call whose first argument starts at
// i: {} when there is none, nil when it is not written out.
func jsArgs(toks []jsToken, i int) *shape {
	t := jsAt(toks, i)
	if t.kind == jsPunct && t.text == ")" {
		return &shape{K: "object"}
	}
	if t.kind != jsPunct || t.text != "{" {
		return nil
	}
	sh, next, ok := jsShape(toks, i, 0)
	if !ok {
		return nil
	}
	if end := jsAt(toks, next); end.kind != jsPunct || (end.text != ")" && end.text != ",") {
		return nil
	}
	return &sh
}

// jsShape describes the value that starts at i and returns the index after
// it, where a ',', '}', ']' or ')' must follow for the value to be known. ok
// is false when the tokens end first.
func jsShape(toks []jsToken, i, depth int) (shape, int, bool) {
	t := jsAt(toks, i)
	sh, next := shape{}, i
	if depth <= maxShapeDepth {
		switch {
		case t.kind == jsPunct && t.text == "{":
			var ok bool
			if sh, next, ok = jsObject(toks, i, depth); !ok {
				return shape{}, i, false
			}
		case t.kind == jsPunct && t.text == "[":
			var ok bool
			if sh, next, ok = jsArray(toks, i, depth); !ok {
				return shape{}, i, false
			}
		case t.kind == jsString || t.kind == jsTemplate:
			sh, next = shape{K: "string"}, i+1
		case t.kind == jsNumber:
			sh, next = shape{K: "number"}, i+1
		case t.kind == jsIdent && (t.text == "true" || t.text == "false"):
			sh, next = shape{K: "boolean"}, i+1
		case t.kind == jsIdent && t.text == "null":
			sh, next = shape{K: "null"}, i+1
		}
	}
	if next > i && jsEnds(jsAt(toks, next)) {
		return sh, next, true
	}
	// Part of a longer expression: skip to its end.
	nest := 0
	for next = i; next < len(toks); next++ {
		t := toks[next]
		if t.kind != jsPunct {
			continue
		}
		if nest == 0 && jsEnds(t) {
			return shape{}, next, true
		}
		switch t.text {
		case "(", "[", "{":
			nest++
		case ")", "]", "}":
			nest--
		}
	}
	return shape{}, next, false
}

// jsEnds reports the tokens a value inside brackets ends before.
func jsEnds(t jsToken) bool {
	return t.kind == jsPunct && (t.text == "," || t.text == "}" || t.text == "]" || t.text == ")")
}

// jsObject reads an object literal at i.
func jsObject(toks []jsToken, i, depth int) (shape, int, bool) {
	out := shape{K: "object", F: map[string]shape{}}
	for i++; i < len(toks); {
		t := toks[i]
		if t.kind == jsPunct && t.text == "}" {
			return out, i + 1, true
		}
		if t.kind == jsPunct && t.text == "," {
			i++
			continue
		}
		next := jsAt(toks, i+1)
		named := t.kind == jsIdent || t.kind == jsString || t.kind == jsNumber
		var sh shape
		var ok bool
		switch {
		case named && next.kind == jsPunct && next.text == ":":
			if sh, i, ok = jsShape(toks, i+2, depth+1); !ok {
				return out, i, false
			}
			// undefined is not sent: the field may be missing.
			if v := jsAt(toks, i-1); v.kind == jsIdent && v.text == "undefined" {
				out.Open = true
			}
		case t.kind == jsIdent && next.kind == jsPunct && (next.text == "," || next.text == "}"):
			i++ // shorthand: its value is a variable
		default:
			// A spread, a computed key, a method: more fields than named.
			out.Open = true
			at := i
			if _, i, ok = jsShape(toks, i, maxShapeDepth+1); !ok || i == at {
				return out, i, false
			}
			continue
		}
		if len(out.F) < maxShapeFields {
			out.F[t.text] = sh
		} else {
			out.Open = true
		}
	}
	return out, i, false
}

// jsArray reads an array literal at i.
func jsArray(toks []jsToken, i, depth int) (shape, int, bool) {
	out := shape{K: "array"}
	for i++; i < len(toks); {
		t := toks[i]
		if t.kind == jsPunct && t.text == "]" {
			return out, i + 1, true
		}
		if t.kind == jsPunct && t.text == "," {
			i++
			continue
		}
		sh, next, ok := jsShape(toks, i, depth+1)
		if !ok || next == i {
			return out, next, false
		}
		if len(out.E) < maxShapeElems {
			out.E = append(out.E, sh)
		}
		i = next
	}
	return out, i, false
}
