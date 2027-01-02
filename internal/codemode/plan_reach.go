package codemode

// Which parts of a JavaScript script surely run. Only a call that does can
// stop the script before it starts: one in a branch, a loop, a helper
// function, or after a place where the script may have returned, may never
// be made, and a mistake there is only reported when the run fails.
//
// This reads statements and brackets, not the language: what it does not
// know for certain, it calls unsure.

// jsReach is how surely a token is evaluated.
type jsReach uint8

const (
	// jsMaybe: a run may go well without it.
	jsMaybe jsReach = iota
	// jsRuns: evaluated in every run that goes well.
	jsRuns
	// jsAwaited: and the script waits for it, so that its failure ends the
	// run.
	jsAwaited
)

// waitedFor is the reach of what a statement of that reach returns or
// throws.
func waitedFor(reach jsReach) jsReach {
	if reach == jsRuns {
		return jsAwaited
	}
	return reach
}

// maxReachDepth bounds statements and brackets inside each other.
const maxReachDepth = 200

// jsReached gives the reach of every token of every stream.
func jsReached(streams [][]jsToken) [][]jsReach {
	out := make([][]jsReach, len(streams))
	for i, toks := range streams {
		out[i] = make([]jsReach, len(toks))
	}
	if r, ok := newJSReader(streams[0], out[0]); ok {
		r.statements(0, len(r.toks), jsRuns, 0)
	}
	// A template's ${} parts run where the template does.
	for work := []int{0}; len(work) > 0; work = work[1:] {
		for k, t := range streams[work[0]] {
			if t.kind != jsTemplate || out[work[0]][k] == jsMaybe {
				continue
			}
			for _, p := range t.parts {
				if r, ok := newJSReader(streams[p], out[p]); ok {
					r.expression(0, len(r.toks), jsRuns, jsInBrackets, 0)
				}
				work = append(work, p)
			}
		}
	}
	return out
}

// jsReader reads one stream.
type jsReader struct {
	toks  []jsToken
	reach []jsReach
	// match is the index of the bracket that closes the one at an index.
	match []int
	// left is set once the script may have returned.
	left bool
}

// newJSReader pairs the brackets; ok is false when they do not pair.
func newJSReader(toks []jsToken, reach []jsReach) (r *jsReader, ok bool) {
	r = &jsReader{toks: toks, reach: reach, match: make([]int, len(toks))}
	closes := map[string]string{"(": ")", "[": "]", "{": "}"}
	var open []int
	for i, t := range toks {
		if t.kind != jsPunct {
			continue
		}
		switch t.text {
		case "(", "[", "{":
			open = append(open, i)
		case ")", "]", "}":
			if len(open) == 0 {
				return nil, false
			}
			o := open[len(open)-1]
			if closes[toks[o].text] != t.text {
				return nil, false
			}
			r.match[o] = i
			open = open[:len(open)-1]
		}
	}
	return r, len(open) == 0
}

// punct reports whether token i is the punctuation p.
func (r *jsReader) punct(i int, p string) bool {
	t := jsAt(r.toks, i)
	return t.kind == jsPunct && t.text == p
}

// word reports whether token i is the word w.
func (r *jsReader) word(i int, w string) bool {
	t := jsAt(r.toks, i)
	return t.kind == jsIdent && t.text == w
}

// statements reads the statements from i up to to.
func (r *jsReader) statements(i, to int, reach jsReach, depth int) {
	for i < to {
		i = max(i+1, r.statement(i, to, reach, depth))
	}
}

// statement reads the statement at i and returns the index after it.
func (r *jsReader) statement(i, to int, reach jsReach, depth int) int {
	if i >= to {
		return to
	}
	if depth > maxReachDepth {
		r.left = true
		return to
	}
	if r.left {
		reach = jsMaybe
	}
	if r.punct(i, ";") {
		return i + 1
	}
	if r.punct(i, "{") {
		r.statements(i+1, r.match[i], reach, depth+1)
		return r.match[i] + 1
	}
	t := r.toks[i]
	if t.kind != jsIdent {
		return r.expression(i, to, reach, jsInStatement, depth)
	}
	if r.punct(i+1, ":") {
		// A label: a break may leave what it names.
		return r.statement(i+2, to, jsMaybe, depth+1)
	}
	switch t.text {
	case "if":
		next := r.statement(r.header(i+1, reach, depth), to, jsMaybe, depth+1)
		if next < to && r.word(next, "else") {
			next = r.statement(next+1, to, jsMaybe, depth+1)
		}
		return next
	case "while", "with", "switch":
		return r.statement(r.header(i+1, reach, depth), to, jsMaybe, depth+1)
	case "for":
		if r.word(i+1, "await") {
			i++
		}
		return r.statement(r.header(i+1, reach, depth), to, jsMaybe, depth+1)
	case "do":
		next := r.statement(i+1, to, jsMaybe, depth+1)
		if next < to && r.word(next, "while") {
			next = r.header(next+1, jsMaybe, depth)
		}
		return next
	case "else", "try", "finally":
		return r.statement(i+1, to, jsMaybe, depth+1)
	case "catch":
		return r.statement(r.header(i+1, jsMaybe, depth), to, jsMaybe, depth+1)
	case "case":
		for i++; i < to && !r.punct(i, ":"); i++ {
			i = max(i, r.match[i])
		}
		return i + 1
	case "async":
		if r.word(i+1, "function") {
			return r.declaration(i, to)
		}
	case "function", "class":
		return r.declaration(i, to)
	case "throw":
		// It ends the run as a failure, as a mistake after it would.
		return r.expression(i+1, to, waitedFor(reach), jsInStatement, depth)
	case "return":
		next := i + 1
		if next < to && r.toks[next].line == t.line {
			next = r.expression(next, to, waitedFor(reach), jsInStatement, depth)
		}
		r.left = true
		return next
	}
	return r.expression(i, to, reach, jsInStatement, depth)
}

// header reads the (...) of an if, a loop or a switch, when there is one,
// and returns the index after it.
func (r *jsReader) header(i int, reach jsReach, depth int) int {
	if !r.punct(i, "(") {
		return i
	}
	r.expression(i+1, r.match[i], reach, jsInBrackets, depth+1)
	return r.match[i] + 1
}

// declaration passes over a function or a class: its body runs when it is
// called, if it is.
func (r *jsReader) declaration(i, to int) int {
	for ; i < to; i++ {
		if r.punct(i, "{") {
			return r.match[i] + 1
		}
		i = max(i, r.match[i])
	}
	return to
}

// Where an expression stands.
const (
	jsInStatement = iota
	jsInBrackets
	// jsInLanes is the list tools.parallel takes: it calls each function.
	jsInLanes
)

// expression reads the expressions from i: in a statement up to its end,
// else up to to. It returns the index after them.
func (r *jsReader) expression(i, to int, reach jsReach, where, depth int) int {
	if depth > maxReachDepth {
		return to
	}
	now := reach
	body := false // the next '{' is a function's or a class's
	for start := i; i < to; i++ {
		if where == jsInStatement && i > start && !body && r.startsStatement(i) {
			return i
		}
		t := r.toks[i]
		r.reach[i] = now
		if t.kind == jsIdent {
			switch {
			case isMemberDot(jsAt(r.toks, i-1)) || r.punct(i+1, ":"):
			case t.text == "await" && now == jsRuns:
				now = jsAwaited
			case t.text == "function" || t.text == "class":
				body = true
			}
			continue
		}
		if t.kind != jsPunct {
			continue
		}
		switch t.text {
		case ";":
			if where == jsInStatement {
				return i + 1
			}
			// The condition and the step of a for loop.
			reach, now = jsMaybe, jsMaybe
		case ",":
			now = reach
		case "?", "??", "&&", "||", "?.":
			now = jsMaybe
		case "=>":
			if where != jsInLanes {
				now = jsMaybe
			}
		case "=":
			// Inside brackets: the default of a parameter or of a pattern.
			if where != jsInStatement {
				now = jsMaybe
			}
		case "(":
			in := now
			if body {
				in = jsMaybe
			}
			r.expression(i+1, r.match[i], in, jsInBrackets, depth+1)
			i = r.match[i]
		case "[":
			in := jsInBrackets
			if r.punct(i-1, "(") && r.word(i-2, "parallel") && r.punct(i-3, ".") && r.word(i-4, "tools") {
				in = jsInLanes
			}
			r.expression(i+1, r.match[i], now, in, depth+1)
			i = r.match[i]
		case "{":
			if !body && !r.punct(i-1, "=>") && !r.punct(i-1, ")") {
				r.expression(i+1, r.match[i], now, jsInBrackets, depth+1)
			}
			body = false
			i = r.match[i]
		}
	}
	return to
}

// jsReserved are the words that only a statement starts with.
var jsReserved = map[string]bool{
	"if": true, "else": true, "for": true, "while": true, "do": true, "switch": true, "case": true, "with": true,
	"return": true, "throw": true, "try": true, "catch": true, "finally": true, "break": true, "continue": true,
	"const": true, "let": true, "var": true,
}

// startsStatement reports whether a new statement starts at token i, which
// follows another with no ';' between them.
func (r *jsReader) startsStatement(i int) bool {
	t, prev := r.toks[i], r.toks[i-1]
	if isMemberDot(prev) {
		return false
	}
	ended := true // the expression may end with prev
	switch prev.kind {
	case jsPunct:
		ended = prev.text == ")" || prev.text == "]" || prev.text == "}"
	case jsIdent:
		ended = !regexAfter[prev.text] && !jsReserved[prev.text]
	}
	switch t.kind {
	case jsIdent:
		return jsReserved[t.text] || ended && t.line > prev.line && t.text != "in" && t.text != "instanceof"
	case jsPunct:
		return ended && t.text == "{"
	case jsTemplate:
		return false
	}
	return ended && t.line > prev.line
}
