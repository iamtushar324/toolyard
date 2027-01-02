package codemode

import (
	"strconv"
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
	// parts are the streams of a template's ${} parts.
	parts []int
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
			out = append(out, jsToken{kind: jsString, text: text, line: line})
		case c == '`':
			line := s.line
			parts, ok := s.template(depth)
			if !ok {
				return nil, false
			}
			out = append(out, jsToken{kind: jsTemplate, line: line, parts: parts})
		case c >= '0' && c <= '9':
			start := s.pos
			for s.pos < len(s.src) && (isJSWord(rune(s.src[s.pos])) || s.src[s.pos] == '.') {
				s.pos++
			}
			out = append(out, jsToken{kind: jsNumber, text: s.src[start:s.pos], line: s.line})
		case c == '/' && regexStarts(out):
			if !s.regex() {
				return nil, false
			}
			out = append(out, jsToken{kind: jsRegex, line: s.line})
		case c == '\\':
			return nil, false // a name written with an escape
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
				out = append(out, jsToken{kind: jsIdent, text: s.src[start:s.pos], line: s.line})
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
			out = append(out, jsToken{kind: jsPunct, text: p, line: s.line})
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

// quoted reads a string literal, escapes included.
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
			text, size, ok := jsEscape(s.src[s.pos+1:])
			if !ok {
				return "", false
			}
			s.line += strings.Count(s.src[s.pos+1:s.pos+1+size], "\n")
			s.pos += size
			b.WriteString(text)
		default:
			b.WriteByte(c)
		}
	}
	return "", false
}

// jsEscape is what the escape after a backslash stands for, and its length.
// ok is false for one the language refuses. Half of a surrogate pair, which
// no Go string holds, is U+FFFD.
func jsEscape(src string) (text string, size int, ok bool) {
	if src == "" {
		return "", 0, false
	}
	hex := func(digits string, size int) (string, int, bool) {
		n, err := strconv.ParseUint(digits, 16, 32)
		if err != nil || n > unicode.MaxRune {
			return "", 0, false
		}
		return string(rune(n)), size, true
	}
	switch c := src[0]; c {
	case 'n':
		return "\n", 1, true
	case 't':
		return "\t", 1, true
	case 'r':
		return "\r", 1, true
	case 'b':
		return "\b", 1, true
	case 'f':
		return "\f", 1, true
	case 'v':
		return "\v", 1, true
	case '\n':
		return "", 1, true // the line goes on
	case '\r':
		if strings.HasPrefix(src, "\r\n") {
			return "", 2, true
		}
		return "", 1, true
	case 'x':
		if len(src) < 3 {
			return "", 0, false
		}
		return hex(src[1:3], 3)
	case 'u':
		if strings.HasPrefix(src, "u{") {
			end := strings.IndexByte(src, '}')
			if end < 0 {
				return "", 0, false
			}
			return hex(src[2:end], end+1)
		}
		if len(src) < 5 {
			return "", 0, false
		}
		return hex(src[1:5], 5)
	case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		if c != '0' || len(src) > 1 && src[1] >= '0' && src[1] <= '9' {
			return "", 0, false
		}
		return "\x00", 1, true
	}
	r, size := utf8.DecodeRuneInString(src)
	if r == '\u2028' || r == '\u2029' {
		return "", size, true
	}
	return src[:size], size, true
}

// template skips a template literal and scans its ${} parts, whose streams
// it returns.
func (s *jsScanner) template(depth int) (parts []int, ok bool) {
	if depth >= maxTemplateDepth {
		return nil, false
	}
	for s.pos++; s.pos < len(s.src); {
		switch c := s.src[s.pos]; {
		case c == '`':
			s.pos++
			return parts, true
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
				return nil, false
			}
			s.streams = append(s.streams, toks)
			parts = append(parts, len(s.streams)) // the script itself is stream 0
		default:
			s.pos++
		}
	}
	return nil, false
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
			}
		}
	}
	aliases := jsAliases(streams)
	reached := jsReached(streams)
	var plan []plannedCall
	add := func(pc plannedCall, reach jsReach) {
		// A call by name is a promise from the start; a member that does
		// not exist fails at once.
		pc.NameCaught = pc.NameCaught || caught || reach == jsMaybe || pc.Name != "" && reach != jsAwaited
		pc.ArgsCaught = pc.ArgsCaught || caught || reach != jsAwaited
		if len(plan) < maxPlannedCalls {
			plan = append(plan, pc)
		}
	}
	// probed are the servers and tools the script also uses as values
	// (if (tools.A.b), Object.keys(tools.A)): it may be asking whether they
	// exist, so a wrong name there is not certain to fail.
	probed := map[string]bool{}
	for k, toks := range streams {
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
						add(pc, reached[k][i])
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
			add(plannedCall{Line: t.line, Server: server, Member: member, Args: jsArgs(toks, next+1)}, reached[k][i])
		}
	}
	for i, pc := range plan {
		if probed[pc.Server] || probed[pc.Server+"."+pc.Member] {
			plan[i].NameCaught = true
		}
	}
	return plan
}

// jsAliases are the constants that stand for a server, as in
// const L = tools.LinearForAgent; by name. Only a name that is used in no
// other way counts: a parameter, a second constant or a loop variable of
// that name would be something else.
func jsAliases(streams [][]jsToken) map[string]string {
	out := map[string]string{}
	made := map[string]*jsToken{}
	for _, toks := range streams {
		for i, t := range toks {
			if t.kind != jsIdent || t.text != "const" || jsAt(toks, i+1).kind != jsIdent || jsAt(toks, i+2).text != "=" ||
				jsAt(toks, i+3).kind != jsIdent || jsAt(toks, i+3).text != "tools" || jsAt(toks, i+4).text != "." {
				continue
			}
			srv, after := jsAt(toks, i+5), jsAt(toks, i+6)
			ends := after.kind == jsPunct && (after.text == ";" || after.text == "," || after.text == "}" || after.text == "") ||
				after.kind == jsIdent && after.line > srv.line && after.text != "in" && after.text != "instanceof"
			if srv.kind == jsIdent && !jsHelpers[srv.text] && ends {
				out[toks[i+1].text] = srv.text
				made[toks[i+1].text] = &toks[i+1]
			}
		}
	}
	for _, toks := range streams {
		for i := range toks {
			t := &toks[i]
			if t.kind != jsIdent || out[t.text] == "" || made[t.text] == t || i > 0 && isMemberDot(toks[i-1]) {
				continue
			}
			if next := jsAt(toks, i+1); next.kind != jsPunct || next.text != "." && next.text != "?." && next.text != "[" {
				out[t.text] = ""
			}
		}
	}
	return out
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
			// A spread, a computed key, a method: more fields than named,
			// or another value for one named before.
			out.Open = true
			for name := range out.F {
				out.F[name] = shape{}
			}
			at := i
			if _, i, ok = jsShape(toks, i, maxShapeDepth+1); !ok || i == at {
				return out, i, false
			}
			continue
		}
		if _, again := out.F[t.text]; again || len(out.F) < maxShapeFields {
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
