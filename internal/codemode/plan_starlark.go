package codemode

import (
	"regexp"
	"strings"

	"go.starlark.net/resolve"
	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

// starlarkOptions are the dialect options scripts run with.
var starlarkOptions = &syntax.FileOptions{
	TopLevelControl: true,
	While:           true,
	Set:             true,
	GlobalReassign:  true,
	Recursion:       true,
}

// starlarkPlan lists the tool calls written out in a parsed script.
// servers are the identifiers bound to servers; f has been through the
// resolver, so a variable that hides a server's name is told apart.
func starlarkPlan(f *syntax.File, servers map[string]bool) []plannedCall {
	// A script that asks whether a tool exists handles the answer.
	asks := false
	syntax.Walk(f, func(n syntax.Node) bool {
		if id, ok := n.(*syntax.Ident); ok && (id.Name == "hasattr" || id.Name == "getattr" || id.Name == "dir") {
			asks = true
		}
		return !asks
	})
	var plan []plannedCall
	done := map[*syntax.DotExpr]bool{}
	// A run may go well without the parts in maybe: branches, function
	// bodies, loops. sure says, for each node Walk is inside, that every run
	// that goes well evaluates it.
	maybe := map[syntax.Node]bool{}
	var sure []bool
	here := true
	add := func(pc plannedCall) {
		pc.NameCaught = pc.NameCaught || asks || !here
		pc.ArgsCaught = pc.ArgsCaught || !here
		if len(plan) < maxPlannedCalls {
			plan = append(plan, pc)
		}
	}
	serverOf := func(e syntax.Expr) (*syntax.DotExpr, string) {
		dot, ok := unparen(e).(*syntax.DotExpr)
		if !ok {
			return nil, ""
		}
		id, ok := unparen(dot.X).(*syntax.Ident)
		if !ok || !servers[id.Name] {
			return nil, ""
		}
		if b, ok := id.Binding.(*resolve.Binding); ok && b.Scope != resolve.Predeclared {
			return nil, ""
		}
		return dot, id.Name
	}
	unsure := func(stmts []syntax.Stmt) {
		for _, s := range stmts {
			maybe[s] = true
		}
	}
	line := func(n syntax.Node) int {
		start, _ := n.Span()
		return int(start.Line)
	}
	syntax.Walk(f, func(n syntax.Node) bool {
		if n == nil { // the end of the last one
			sure = sure[:len(sure)-1]
			return true
		}
		here = (len(sure) == 0 || sure[len(sure)-1]) && !maybe[n]
		sure = append(sure, here)
		switch n := n.(type) {
		case *syntax.CondExpr:
			maybe[n.True], maybe[n.False] = true, true
		case *syntax.BinaryExpr:
			if n.Op == syntax.AND || n.Op == syntax.OR {
				maybe[n.Y] = true
			}
		case *syntax.LambdaExpr:
			maybe[n.Body] = true
		case *syntax.Comprehension:
			each, ok := n.Clauses[0].(*syntax.ForClause)
			maybe[n.Body] = !ok || len(n.Clauses) > 1 || !hasElements(each.X)
			for _, c := range n.Clauses[1:] {
				maybe[c] = true
			}
		case *syntax.DefStmt:
			unsure(n.Body)
		case *syntax.IfStmt:
			unsure(n.True)
			unsure(n.False)
		case *syntax.WhileStmt:
			unsure(n.Body)
		case *syntax.ForStmt:
			// Over a list written in place, the first round surely runs, up
			// to where it may end.
			runs := 0
			if hasElements(n.X) {
				for runs < len(n.Body) && !mayLeave(n.Body[runs]) {
					runs++
				}
			}
			unsure(n.Body[runs:])
		case *syntax.CallExpr:
			if dot, srv := serverOf(n.Fn); dot != nil {
				done[dot] = true
				add(plannedCall{Line: line(n), Server: srv, Member: dot.Name.Name, Args: starlarkArgs(n.Args)})
				return true
			}
			fn, ok := unparen(n.Fn).(*syntax.Ident)
			if !ok || fn.Name != "try_call" || len(n.Args) == 0 {
				return true
			}
			// The failure of a try_call comes back as data, but a member the
			// server does not have stops the script before try_call runs.
			if dot, srv := serverOf(n.Args[0]); dot != nil {
				done[dot] = true
				add(plannedCall{Line: line(n), Server: srv, Member: dot.Name.Name, ArgsCaught: true, Args: starlarkArgs(n.Args[1:])})
			} else if lit, ok := unparen(n.Args[0]).(*syntax.Literal); ok {
				if name, ok := lit.Value.(string); ok && lit.Token == syntax.STRING {
					add(plannedCall{Line: line(n), Name: name, NameCaught: true, ArgsCaught: true, Args: starlarkArgs(n.Args[1:])})
				}
			}
		case *syntax.DotExpr:
			// A tool named without a call: in parallel([...]), or bound to a
			// variable.
			if dot, srv := serverOf(n); dot != nil && !done[dot] {
				done[dot] = true
				add(plannedCall{Line: line(n), Server: srv, Member: dot.Name.Name, ArgsCaught: true})
			}
		}
		return true
	})
	return plan
}

// hasElements reports a list or tuple written in place that is not empty.
func hasElements(e syntax.Expr) bool {
	switch e := unparen(e).(type) {
	case *syntax.ListExpr:
		return len(e.List) > 0
	case *syntax.TupleExpr:
		return len(e.List) > 0
	}
	return false
}

// mayLeave reports whether a statement of a loop's body can end the round.
func mayLeave(s syntax.Stmt) bool {
	leaves := false
	syntax.Walk(s, func(n syntax.Node) bool {
		switch n := n.(type) {
		case *syntax.BranchStmt:
			leaves = leaves || n.Token != syntax.PASS
		case *syntax.ReturnStmt:
			leaves = true
		}
		return !leaves
	})
	return leaves
}

func unparen(e syntax.Expr) syntax.Expr {
	for {
		p, ok := e.(*syntax.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

// starlarkArgs is the argument object of a call: its keyword arguments, or
// its one dict. nil when the script builds it elsewhere.
func starlarkArgs(args []syntax.Expr) *shape {
	out := shape{K: "object", F: map[string]shape{}}
	positional := 0
	for _, a := range args {
		switch a := a.(type) {
		case *syntax.BinaryExpr:
			if a.Op == syntax.EQ {
				if id, ok := a.X.(*syntax.Ident); ok && len(out.F) < maxShapeFields {
					out.F[id.Name] = starlarkShape(a.Y, 1)
					continue
				}
				out.Open = true
				continue
			}
			positional++
		case *syntax.UnaryExpr:
			if a.Op == syntax.STAR || a.Op == syntax.STARSTAR {
				out.Open = true
				continue
			}
			positional++
		default:
			positional++
		}
	}
	if positional == 0 {
		return &out
	}
	if len(args) == 1 {
		if d, ok := unparen(args[0]).(*syntax.DictExpr); ok {
			sh := starlarkShape(d, 0)
			return &sh
		}
	}
	return nil
}

// starlarkShape describes one expression.
func starlarkShape(e syntax.Expr, depth int) shape {
	if depth > maxShapeDepth {
		return shape{}
	}
	switch e := unparen(e).(type) {
	case *syntax.Literal:
		switch e.Token {
		case syntax.STRING:
			return shape{K: "string"}
		case syntax.INT, syntax.FLOAT:
			return shape{K: "number"}
		}
	case *syntax.Ident:
		if b, ok := e.Binding.(*resolve.Binding); ok && b.Scope == resolve.Universal {
			switch e.Name {
			case "True", "False":
				return shape{K: "boolean"}
			case "None":
				return shape{K: "null"}
			}
		}
	case *syntax.DictExpr:
		out := shape{K: "object", F: map[string]shape{}}
		for _, x := range e.List {
			entry, ok := x.(*syntax.DictEntry)
			if !ok {
				out.Open = true
				continue
			}
			key, ok := unparen(entry.Key).(*syntax.Literal)
			name, isString := "", false
			if ok {
				name, isString = key.Value.(string)
			}
			if !isString || len(out.F) >= maxShapeFields {
				out.Open = true
				continue
			}
			out.F[name] = starlarkShape(entry.Value, depth+1)
		}
		return out
	case *syntax.ListExpr:
		out := shape{K: "array"}
		for _, x := range e.List {
			if len(out.E) == maxShapeElems {
				break
			}
			out.E = append(out.E, starlarkShape(x, depth+1))
		}
		return out
	case *syntax.Comprehension:
		if e.Curly {
			return shape{K: "object", Open: true}
		}
		return shape{K: "array"}
	}
	return shape{}
}

// resolveErrors is every undefined name of a script the resolver refused,
// one line each: an agent that fixes only the first meets the next one in
// its next run.
func resolveErrors(list resolve.ErrorList) string {
	lines := make([]string, 0, len(list))
	seen := map[string]bool{}
	for _, e := range list {
		if seen[e.Msg] {
			continue
		}
		seen[e.Msg] = true
		if len(lines) == maxProblems {
			lines = append(lines, "... and more")
			break
		}
		lines = append(lines, e.Error())
	}
	return strings.Join(lines, "\n")
}

var (
	// jsMarks are spellings no Starlark script has outside a string.
	// (quoted is blanked out first).
	jsMarks = regexp.MustCompile(`\bawait\s|=>|(?m)^\s*(?:const|let|var)\s+[\w{\[$]|^\s*//|^return\b.*;|\bfunction\s*[\w$]*\s*\(|\bconsole\.log\s*\(`)
	quoted  = regexp.MustCompile(`"(?:\\.|[^"\\\n])*"|'(?:\\.|[^'\\\n])*'`)
	// pythonMarks are lines only Python has: a script with one is Python
	// that Starlark refused, and its error should say so.
	pythonMarks = regexp.MustCompile(`(?m)^\s*(?:def\s+\w+\s*\(.*|async\s+def\s.*|(?:el)?if\s.*|else\s*|for\s+[\w, ()]+\s+in\s.*|while\s.*|try\s*|except\b.*|with\s.*|class\s.*):\s*(?:#.*)?$|^\s*(?:import|from)\s+\w+`)
)

// detectLanguage picks the language of a script whose caller named none.
// Code that Starlark can run is Starlark, as it always was. Code that could
// only fail there is JavaScript when it reads as such: it uses the
// JavaScript tools object, returns from the top level with nothing of
// Starlark's in it, or does not parse.
func detectLanguage(code string, servers []wireServer) string {
	f, err := starlarkOptions.Parse(scriptName, code, 0)
	if err != nil {
		bare := quoted.ReplaceAllString(code, `""`)
		if jsMarks.MatchString(bare) && !pythonMarks.MatchString(bare) {
			return LanguageJavaScript
		}
		return LanguageStarlark
	}
	known := map[string]bool{"try_call": true, "parallel": true, "json": true}
	for _, s := range servers {
		known[s.Ident] = true
	}
	if known["tools"] {
		return LanguageStarlark
	}
	err = resolve.File(f, func(name string) bool { return known[name] }, starlark.Universe.Has)
	if list, ok := err.(resolve.ErrorList); ok {
		for _, e := range list {
			// The message may end in a spelling hint.
			if name, _, _ := strings.Cut(strings.TrimPrefix(e.Msg, "undefined: "), " "); name == "tools" || name == "console" {
				return LanguageJavaScript
			}
			if strings.HasPrefix(e.Msg, "return statement not within a function") && !readsAsStarlark(f) {
				return LanguageJavaScript
			}
		}
	}
	return LanguageStarlark
}

// readsAsStarlark reports whether a resolved script has something only
// Starlark has: a name of its own or of a server, an assignment with no
// const or let, a statement with an indented body.
func readsAsStarlark(f *syntax.File) bool {
	found := false
	for _, s := range f.Stmts {
		switch s.(type) {
		case *syntax.ExprStmt, *syntax.ReturnStmt:
		default:
			return true
		}
	}
	syntax.Walk(f, func(n syntax.Node) bool {
		if id, ok := n.(*syntax.Ident); ok {
			b, ok := id.Binding.(*resolve.Binding)
			found = found || ok && (b.Scope == resolve.Predeclared || b.Scope == resolve.Universal)
		}
		return !found
	})
	return found
}
