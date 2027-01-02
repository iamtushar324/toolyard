package codemode

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// newPlanFake is a gateway with the shapes the check reads: a tool with
// nested arguments, one with a single optional parameter, and names agents
// spell in several ways. Every call works.
func newPlanFake() *fakeCaller {
	f := &fakeCaller{handlers: map[string]func(map[string]any) (*mcp.CallToolResult, error){}}
	ref := map[string]any{"type": "object", "required": []any{"id"}, "properties": map[string]any{
		"id": prop("string", "The issue's key, such as ABC-1"), "depth": prop("integer", ""),
	}}
	f.tools = []Tool{
		{Server: "demo", Name: "get", Target: "demo.get", Properties: map[string]any{}, ReasonField: "_reason"},
		{Server: "demo", Name: "one", Target: "demo.one", Properties: map[string]any{"a": prop("string", "")}, ReasonField: "_reason"},
		{Server: "Tracker", Name: "ListIssues", Target: "Tracker.ListIssues", ReasonField: "_reason", ServerNote: "Ids are keys.",
			Properties: map[string]any{"team": prop("string", "The team's key"), "limit": prop("integer", ""), "filter": map[string]any{"type": "object"}}},
		{Server: "Tracker", Name: "QueryIssue", Target: "Tracker.QueryIssue", ReasonField: "_reason", ServerNote: "Ids are keys.", Note: "One call reads many issues.",
			Properties: map[string]any{"issues": map[string]any{"type": "array", "items": ref, "description": "The issues to read"}}, Required: []string{"issues"}},
	}
	for _, t := range f.tools {
		f.handlers[t.Target] = func(map[string]any) (*mcp.CallToolResult, error) { return jsonResult(map[string]any{"ok": true}) }
	}
	return f
}

const queryIssueTakes = "Tracker.QueryIssue takes { issues: { id: string; depth?: number }[] /* The issues to read */ }"

// TestPlanRefusesBeforeTheFirstCall: a script with a call that can only
// fail does not start, and its author reads every such mistake at once,
// with what the tool takes.
func TestPlanRefusesBeforeTheFirstCall(t *testing.T) {
	cases := []struct {
		name, code string
		want       []string
	}{
		{"starlark unknown tool", "demo.get()\nresult = Tracker.nope()",
			[]string{"the script has a mistake, found before its first tool call: no tool was called", `1. line 2: Tracker has no tool "nope"`, "Note from the toolyard admin on Tracker: Ids are keys."}},
		{"starlark close name", "demo.get()\nresult = Tracker.get_issue(id=\"ABC-1\")",
			[]string{`Tracker has no tool "get_issue"; closest: ListIssues, QueryIssue`}},
		{"starlark missing parameter", "demo.get()\nresult = Tracker.QueryIssue(id=\"ABC-1\")",
			[]string{"line 2: Tracker.QueryIssue: the required parameter issues is missing", queryIssueTakes, "Tracker.QueryIssue: there is no parameter id"}},
		{"starlark in a dict", "demo.get()\nresult = Tracker.QueryIssue({\"issues\": [{\"depth\": 2}]})",
			[]string{"the required parameter issues[0].id is missing"}},
		{"starlark wrong kind inside", "demo.get()\nresult = Tracker.QueryIssue(issues=[\"ABC-1\"])",
			[]string{"issues[0] must be an object, and the script passes a string"}},
		{"starlark object for text", "demo.get()\nresult = Tracker.ListIssues(team={\"key\": \"ABC\"})",
			[]string{"team must be a string, and the script passes an object: send it as JSON text, with json.encode(...)"}},
		{"starlark try_call of a missing member", "demo.get()\nresult = try_call(Tracker.nope, id=1)",
			[]string{`Tracker has no tool "nope"`}},
		{"javascript every mistake", "await tools.demo.get({});\nawait tools.Tracker.QueryIssue({ id: \"ABC-1\" });\nawait tools.Trackr.ListIssues({});\nawait tools.call(\"demo.gone\", {});",
			[]string{"the script has 3 mistakes, found before its first tool call", "line 2: Tracker.QueryIssue: the required parameter issues is missing", queryIssueTakes,
				`line 3: there is no server "Trackr"`, "Available server keys: Tracker, demo", `line 4: demo has no tool "gone"`}},
		{"javascript through a variable", "const T = tools.Tracker;\nawait tools.demo.get({});\nreturn await T.nope({});",
			[]string{`line 3: Tracker has no tool "nope"`}},
		{"javascript by key", "await tools.demo.get({});\nreturn await tools[\"Tracker\"][\"nope\"]({});",
			[]string{`line 2: Tracker has no tool "nope"`}},
		{"javascript in a template", "await tools.demo.get({});\nreturn `got ${await tools.Tracker.nope({})}`;",
			[]string{`Tracker has no tool "nope"`}},
		{"javascript in parallel", "await tools.demo.get({});\nreturn await tools.parallel([() => tools.demo.get({}), () => tools.Tracker.QueryIssue({ issues: [7] })]);",
			[]string{"issues[0] must be an object, and the script passes a number"}},
		{"javascript object for text", "return await tools.Tracker.ListIssues({ team: { key: \"ABC\" } });",
			[]string{"send it as JSON text, with JSON.stringify(...)"}},
		{"starlark over a list", "demo.get()\nfor i in [\"ABC-1\", \"ABC-2\"]:\n  r = Tracker.QueryIssue(id=i)\n  if not r:\n    break\nresult = [demo.nope(a=x) for x in (1, 2)]",
			[]string{"the script has 2 mistakes", "line 3: Tracker.QueryIssue: the required parameter issues is missing", `line 6: demo has no tool "nope"`}},
		{"starlark in a condition", "demo.get()\nif Tracker.nope() and demo.get():\n  result = 1",
			[]string{`line 2: Tracker has no tool "nope"`}},
		{"javascript in a loop's list", "await tools.demo.get({});\nfor (const i of (await tools.Tracker.nope({})).items) { console.log(i); }",
			[]string{`line 2: Tracker has no tool "nope"`}},
		{"javascript after a branch, a loop and a function", "const f = async (i) => { if (!i) return 1; await tools.demo.get({}); };\nfunction g() { return 2 }\nif (f) console.log(1)\nelse console.log(2)\nfor (const x of [1]) console.log(x)\nconst o = { a: 1, run() { return 3; } }\nlet n = f ? 1 : 2, r = await tools.Tracker.nope({})\nreturn [n, r, g(), o]",
			[]string{`line 7: Tracker has no tool "nope"`}},
		{"javascript escapes", "await tools.demo.get({});\nreturn await tools.call(\"Tracker.\\x6e\\u006F\\u{70}e\", {});",
			[]string{`line 2: Tracker has no tool "nope"`}},
	}
	// The notes come with the parameters, as in every error about them.
	cases[2].want = append(cases[2].want, queryIssueTakes+"\n   Note from the toolyard admin (this server): Ids are keys.\n   Note from the toolyard admin (this tool): One call reads many issues.")
	f := newPlanFake()
	bothWays(t, f, Limits{}, func(t *testing.T, rt *Runtime) {
		for _, c := range cases {
			f.reset()
			out := rt.Execute(context.Background(), c.code, ExecOptions{Language: LanguageAuto, Echo: EchoAuto})
			if !out.Failed || out.Status != StatusFailed {
				t.Errorf("%s: started:\n%s", c.name, out.Text)
			}
			for _, w := range c.want {
				if !strings.Contains(out.Text, w) {
					t.Errorf("%s: missing %q:\n%s", c.name, w, out.Text)
				}
			}
			if n := len(f.seen()); n != 0 {
				t.Errorf("%s: %d calls ran", c.name, n)
			}
		}
	})
}

// TestPlanLetsTheRestRun: a mistake the script handles, a value only the
// running script knows, and text that merely looks like a call stop
// nothing.
func TestPlanLetsTheRestRun(t *testing.T) {
	cases := []struct {
		name, code string
		calls      int
	}{
		{"starlark try_call by name", "r = try_call(\"Tracker.nope\", {})\ndemo.get()\nresult = r[\"ok\"]", 1},
		{"starlark try_call with wrong arguments", "r = try_call(Tracker.QueryIssue, id=1)\nresult = demo.get()", 2},
		{"starlark asks first", "result = demo.get()\nif hasattr(Tracker, \"nope\"):\n  Tracker.nope()", 1},
		{"starlark keyword dict", "args = {\"issues\": [{\"id\": \"ABC-1\"}]}\nresult = Tracker.QueryIssue(**args)", 1},
		{"starlark variable", "args = {\"issues\": [{\"id\": \"ABC-1\"}]}\nresult = Tracker.QueryIssue(args)", 1},
		{"starlark name hides the server", "def keys(Tracker):\n  return Tracker.keys()\nresult = [keys({\"a\": 1}), demo.get()]", 1},
		{"starlark comment and string", "# Tracker.nope()\nresult = [\"Tracker.nope()\", demo.get()]", 1},
		{"starlark null for optional", "result = Tracker.ListIssues(team=None, limit=5)", 1},
		{"starlark text for an object", "result = Tracker.ListIssues(filter=\"{}\")", 1},
		{"starlark unknown parameter", "result = [Tracker.ListIssues(teem=\"ABC\"), demo.one(b=1)]", 2},
		{"starlark switched off", "a = Tracker.nope() if False else 1\nif False:\n  Tracker.QueryIssue()\nif True:\n  demo.get()\nelse:\n  Tracker.gone()\nresult = a", 1},
		{"javascript try", "try { await tools.Tracker.nope({}); } catch (e) { console.log(\"caught\"); }\nreturn await tools.demo.get({});", 1},
		{"javascript handler", "await tools.Tracker.QueryIssue({}).catch(() => 0);\nreturn await tools.demo.get({});", 2},
		{"javascript tryCall", "await tools.tryCall(\"Tracker.nope\", {});\nreturn await tools.demo.get({});", 1},
		{"javascript asks first", "if (tools.Tracker.nope) await tools.Tracker.nope({});\nreturn await tools.demo.get({});", 1},
		{"javascript spread", "const a = { issues: [{ id: \"ABC-1\" }] };\nreturn await tools.Tracker.QueryIssue({ ...a });", 1},
		{"javascript variable", "const a = { issues: [{ id: \"ABC-1\" }] };\nreturn await tools.Tracker.QueryIssue(a);", 1},
		{"javascript shorthand", "const issues = [{ id: \"ABC-1\" }];\nreturn await tools.Tracker.QueryIssue({ issues });", 1},
		{"javascript expression", "const one = true;\nreturn await tools.Tracker.QueryIssue({ issues: one ? [{ id: \"ABC-1\" }] : [] });", 1},
		{"javascript comment, string, regex", "// tools.Tracker.nope()\n/* tools.Tracker.nope() */\nconst s = \"tools.Tracker.nope()\".replace(/tools.Tracker.nope\\(/, '');\nreturn [s, await tools.demo.get({})];", 1},
		{"javascript a parameter in another spelling", "return await tools.Tracker.QueryIssue({ Issues: [{ id: \"ABC-1\" }] });", 1},
		{"javascript a variable for a server", "const T = tools.Tracker;\nif (T.nope) await T.nope({});\nreturn await tools.demo.get({});", 1},
		{"javascript number for text", "return await tools.Tracker.ListIssues({ team: 7 });", 1},
		// A mistake the run never reaches.
		{"starlark a branch not taken", "r = demo.get()\nif not r[\"ok\"]:\n  Tracker.nope()\n  Tracker.QueryIssue()\nresult = 1", 1},
		{"starlark a function not called", "def f(x):\n  return Tracker.nope(x)\ng = lambda: Tracker.QueryIssue()\nresult = demo.get()", 1},
		{"starlark nothing to loop over", "for x in []:\n  Tracker.nope()\nwhile False:\n  Tracker.nope()\nresult = [demo.get()] + [Tracker.nope() for y in []]", 1},
		{"starlark a round cut short", "for x in [1, 2]:\n  if x:\n    continue\n  Tracker.nope()\nresult = [demo.get()] + [Tracker.nope() for y in [1] if y > 1]", 1},
		{"starlark a shortcut", "r = demo.get()\nresult = [r[\"ok\"] or Tracker.nope(), not r[\"ok\"] and Tracker.QueryIssue()]", 1},
		{"starlark asks with dir", "result = demo.get()\nif \"nope\" in dir(Tracker):\n  result = 2\nx = [n for n in dir(Tracker)]", 1},
		{"javascript a branch not taken", "const r = await tools.demo.get({});\nif (!r.ok) { await tools.Tracker.nope({}); }\nif (!r.ok) await tools.Tracker.QueryIssue({})\nelse if (!r) await tools.Tracker.nope({});\nreturn 1;", 1},
		{"javascript after a return", "const r = await tools.demo.get({});\nif (r.ok) return 1;\nreturn await tools.Tracker.nope({});", 1},
		{"javascript after a return with no semicolon", "const r = await tools.demo.get({})\nif (r.ok)\n  return 1\nawait tools.Tracker.nope({})", 1},
		{"javascript after a return in a loop", "for (const x of [1, 2]) {\n  const r = await tools.demo.get({})\n  if (r.ok) { return 1 }\n}\nawait tools.Tracker.nope({})", 1},
		{"javascript a bare return", "await tools.demo.get({})\nreturn\ntools.Tracker.nope({})", 1},
		{"javascript a function not called", "const f = async () => await tools.Tracker.nope({});\nasync function g(x = tools.Tracker.nope({})) { await tools.Tracker.nope({}); }\nclass C { run() { return tools.Tracker.nope({}); } }\nconst o = { run() { return tools.Tracker.nope({}); }, f: function () { return tools.Tracker.nope({}); } };\nreturn await tools.demo.get({});", 1},
		{"javascript nothing to loop over", "for (const x of []) await tools.Tracker.nope({});\nfor (let i = 0; i < 0; i += tools.Tracker.nope({})) { await tools.Tracker.nope({}); }\nwhile (false) { await tools.Tracker.nope({}) }\nawait tools.parallel([].map((x) => () => tools.Tracker.nope({ x })));\nreturn await tools.demo.get({});", 1},
		{"javascript a shortcut", "const r = await tools.demo.get({});\nconst a = r.ok || await tools.Tracker.nope({}), b = r.nope?.(tools.Tracker.nope({})), c = r.ok ? 1 : await tools.Tracker.nope({}), d = r.ok ?? `${await tools.Tracker.nope({})}`;\nconst { e = await tools.Tracker.nope({}) } = { e: 1 };\nreturn [a, b, c, d, e];", 1},
		{"javascript a case not taken", "switch ((await tools.demo.get({})).ok) {\n  case false: await tools.Tracker.nope({}); break;\n  default: break;\n}\nreturn 1;", 1},
		{"javascript a call nobody waits for", "const p = tools.Tracker.QueryIssue({});\nconst r = await tools.demo.get({});\nreturn [r, (await p).ok];", 2},
		// A value written later wins.
		{"javascript a spread after a literal", "const more = { issues: [{ id: \"ABC-1\" }] };\nreturn await tools.Tracker.QueryIssue({ issues: \"ABC-1\", ...more });", 1},
		{"javascript a computed key after a literal", "const key = \"issues\";\nreturn await tools.Tracker.QueryIssue({ issues: 7, [key]: [{ id: \"ABC-1\" }] });", 1},
		{"javascript the same key twice", "return await tools.Tracker.QueryIssue({ issues: 7, issues: [{ id: \"ABC-1\" }] });", 1},
		// A variable that is not the server.
		{"javascript a name used twice", "const T = tools.Tracker;\nconst names = [{ nope: () => 1 }].map((T) => T.nope());\nreturn [names, await T.ListIssues({})];", 1},
		{"javascript an inner constant", "const T = tools.Tracker;\n{ const T = { nope: () => 1 }; T.nope(); }\nreturn await T.ListIssues({});", 1},
		{"javascript a longer initializer", "const get = tools.demo\n  .get;\nconst n = [tools.demo].length\nconst D = tools.demo\n  ?? null;\nreturn [n, await get({}), Object.keys(D).length > 0];", 1},
		// An escape is the character it stands for.
		{"javascript escapes", "return [await tools.call(\"Tracker.\\x4cistIssues\", {}), await tools.call(\"Tracker.\\u{4c}ist\\\nIssues\", {}), \"\\t\\0\\ud83d\\ude00\"];", 2},
		// The arguments the human approved are the ones that count.
		{"starlark an approval to resume", "result = [Tracker.QueryIssue(_approval_id=\"ap-1\"), try_call(Tracker.QueryIssue, {\"_approval_id\": \"ap-1\"})[\"ok\"]]", 2},
		{"javascript an approval to resume", "return await tools.Tracker.QueryIssue({ _approval_id: \"ap-1\" });", 1},
	}
	f := newPlanFake()
	rt := inProcess(f, Limits{})
	for _, c := range cases {
		f.reset()
		out := rt.Execute(context.Background(), c.code, ExecOptions{Language: LanguageAuto, Echo: EchoAuto})
		if out.Failed || strings.Contains(out.Text, foundBefore) {
			t.Errorf("%s: refused:\n%s", c.name, out.Text)
		}
		if n := len(f.seen()); n != c.calls {
			t.Errorf("%s: %d calls ran, want %d:\n%s", c.name, n, c.calls, out.Text)
		}
	}
}

// TestPlanExplainsALaterFailure: what the check saw and could not be sure
// of is shown when the run fails.
func TestPlanExplainsALaterFailure(t *testing.T) {
	f := newPlanFake()
	f.handlers["Tracker.ListIssues"] = func(map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("internal error"), nil
	}
	out := inProcess(f, Limits{}).Execute(context.Background(), `return await tools.Tracker.ListIssues({ teem: "ABC" });`, ExecOptions{Language: LanguageAuto})
	if !out.Failed || !strings.Contains(out.Text, "Also seen in the script:\n1. line 1: Tracker.ListIssues: there is no parameter teem\n   Tracker.ListIssues takes { filter?: object; limit?: number; team?: string") {
		t.Fatalf("a failure with a doubtful parameter:\n%s", out.Text)
	}
}

// TestAnErrorThatQuotesARefusal: only the check itself can say that no
// tool was called.
func TestAnErrorThatQuotesARefusal(t *testing.T) {
	f := newPlanFake()
	f.handlers["demo.one"] = func(map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("the other script has a mistake, " + foundBefore), nil
	}
	bothWays(t, f, Limits{}, func(t *testing.T, rt *Runtime) {
		for _, code := range []string{"demo.get()\ndemo.one()", "await tools.demo.get({});\nawait tools.demo.one({});"} {
			out := rt.Execute(context.Background(), code, ExecOptions{Language: LanguageAuto, Echo: EchoNone})
			if !out.Failed || strings.Contains(out.Text, "nothing to undo") || !strings.Contains(out.Text, "Tool calls: 2\n    1. demo.get succeeded") {
				t.Errorf("%s:\n%s", code, out.Text)
			}
		}
	})
}

// TestFailureShowsWhatTheToolTakes: a server's answer that blames the
// arguments comes with the tool's parameters and the admin's note, once in
// a run; any other failure comes as it is.
func TestFailureShowsWhatTheToolTakes(t *testing.T) {
	f := newPlanFake()
	f.handlers["Tracker.QueryIssue"] = func(map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("Invalid arguments: issues is required"), nil
	}
	f.handlers["demo.get"] = func(map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("the service is down"), nil
	}
	rt := inProcess(f, Limits{})
	code := `args = {"issue": "ABC-1"}
a = try_call(Tracker.QueryIssue, args)
b = try_call(Tracker.QueryIssue, args)
result = [a["error"], b["error"]]`
	out := rt.Execute(context.Background(), code, ExecOptions{Echo: EchoNone})
	// The script returns the errors, so they are JSON strings here.
	notes := `\nNote from the toolyard admin (this server): Ids are keys.\nNote from the toolyard admin (this tool): One call reads many issues."`
	if out.Failed || strings.Count(out.Text, queryIssueTakes) != 1 || strings.Count(out.Text, notes) != 1 {
		t.Fatalf("argument failures:\n%s", out.Text)
	}
	if out := rt.Execute(context.Background(), `result = demo.get()`, ExecOptions{Echo: EchoNone}); !out.Failed || strings.Contains(out.Text, " takes ") {
		t.Fatalf("another failure:\n%s", out.Text)
	}
	// Through tools.execute the failure is about the tool it ran, by any
	// name it takes; only its own arguments are about itself.
	f.tools = append(f.tools, Tool{Server: "toolyard", Name: "tools_execute", Target: "tools.execute", ReasonField: "_reason",
		Properties: map[string]any{"tool": prop("string", ""), "arguments": map[string]any{"type": "object"}}, Required: []string{"tool"}})
	f.handlers["tools.execute"] = func(map[string]any) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultError("Invalid arguments: issues is required"), nil
	}
	for name, want := range map[string]string{
		"Tracker.QueryIssue": queryIssueTakes, "Tracker_QueryIssue": queryIssueTakes, "Tracker.query_issue": queryIssueTakes,
		"": "toolyard.tools_execute takes { tool: string; arguments?: object }", "Tracker.Gone": "",
	} {
		out := rt.Execute(context.Background(), `result = toolyard.tools_execute(tool="`+name+`", arguments={})`, ExecOptions{Echo: EchoNone})
		if !out.Failed || want == "" && strings.Contains(out.Text, " takes ") || strings.Count(out.Text, " takes ") > 1 || !strings.Contains(out.Text, want) {
			t.Errorf("tools.execute of %q:\n%s", name, out.Text)
		}
	}
}

// TestUndefinedNamesAreAllReported: every undefined name of a Starlark
// script comes in one answer, and a toolyard tool written without its
// server is named.
func TestUndefinedNamesAreAllReported(t *testing.T) {
	f := newPlanFake()
	f.tools = append(f.tools, Tool{Server: "toolyard", Name: "getToolDocs", Target: "getToolDocs", Properties: map[string]any{}, ReasonField: "_reason"})
	rt := inProcess(f, Limits{})
	out := rt.Execute(context.Background(), "a = Trackr.get()\nb = other\nresult = 1", ExecOptions{})
	if !out.Failed || !strings.Contains(out.Text, "undefined: Trackr") || !strings.Contains(out.Text, "undefined: other") {
		t.Fatalf("undefined names:\n%s", out.Text)
	}
	out = rt.Execute(context.Background(), `result = getToolDocs(server="demo", tool="get")`, ExecOptions{})
	if !out.Failed || !strings.Contains(out.Text, "toolyard.getToolDocs(...)") {
		t.Fatalf("a tool without its server:\n%s", out.Text)
	}
	out = rt.Execute(context.Background(), `return await getToolDocs({ server: "demo", tool: "get" });`, ExecOptions{Language: LanguageAuto})
	if !out.Failed || !strings.Contains(out.Text, "await tools.toolyard.getToolDocs({...})") {
		t.Fatalf("a tool without its server, in JavaScript:\n%s", out.Text)
	}
}

// TestLooseNames: the spellings agents guess for a tool's name call it.
func TestLooseNames(t *testing.T) {
	f := newPlanFake()
	bothWays(t, f, Limits{}, func(t *testing.T, rt *Runtime) {
		f.reset()
		for _, code := range []string{
			"result = [Tracker.ListIssues(), Tracker.list_issues(), Tracker.listIssues(), Tracker.listissues()]",
			"return [await tools.Tracker.ListIssues({}), await tools.Tracker.list_issues({}), await tools.Tracker.listIssues({}), await tools.call(\"Tracker.list_issues\", {})];",
		} {
			if out := rt.Execute(context.Background(), code, ExecOptions{Language: LanguageAuto}); out.Failed {
				t.Errorf("%s:\n%s", code, out.Text)
			}
		}
		calls := f.seen()
		if len(calls) != 8 {
			t.Errorf("%d calls, want 8", len(calls))
		}
		for _, c := range calls {
			if c.target != "Tracker.ListIssues" {
				t.Errorf("called %s", c.target)
			}
		}
	})
	// The worker is sent only the spellings the script holds.
	cat := buildCatalog(f.tools)
	for code, want := range map[string][]string{"Tracker.list_issues()": {"list_issues"}, "Tracker.ListIssues()": nil} {
		for _, ws := range cat.wire(code) {
			if ws.Ident == "Tracker" && !reflect.DeepEqual(ws.Loose, want) {
				t.Errorf("%s: sent the spellings %q, want %q", code, ws.Loose, want)
			}
		}
	}
	// A spelling two tools share belongs to neither.
	cat = buildCatalog([]Tool{{Server: "s", Name: "getItem"}, {Server: "s", Name: "GetItem"}, {Server: "s", Name: "get_item"}})
	if b := cat.byIdent("s").find("get_item"); b == nil || b.tool.Name != "get_item" {
		t.Errorf("get_item finds %+v", b)
	}
}

func TestDetectLanguage(t *testing.T) {
	servers := []wireServer{{Ident: "demo"}}
	for code, want := range map[string]string{
		"result = demo.get()":                                            LanguageStarlark,
		"x = \"await foo => const y\"\nresult = x":                       LanguageStarlark,
		"result = json.loads(\"{}\")":                                    LanguageStarlark,
		"def broken(:\n  pass":                                           LanguageStarlark,
		"try:\n  x = await tools.demo.get()\nexcept:\n  pass":            LanguageStarlark,
		"import json\nconst = 1":                                         LanguageStarlark,
		"result = undefined_name":                                        LanguageStarlark,
		"const r = await tools.demo.get({});\nreturn r;":                 LanguageJavaScript,
		"let n = 0;\nfor (const x of [1, 2]) { n += x; }\nreturn n;":     LanguageJavaScript,
		"[1, 2].map((x) => x + 1)":                                       LanguageJavaScript,
		"tools.demo.get()":                                               LanguageJavaScript,
		"console.log(\"hi\")":                                            LanguageJavaScript,
		"// a comment\nreturn await tools.demo.get({ q: \"if x:\" });":   LanguageJavaScript,
		"async function main() { return 1; }\nreturn await main();":      LanguageJavaScript,
		"return (await tools.demo.get({})).items.filter((i) => i.ok);\n": LanguageJavaScript,
		"return 42;":                           LanguageJavaScript,
		"return { a: 1, b: [true] };":          LanguageJavaScript,
		"return 42; // the answer":             LanguageJavaScript,
		"// a comment\nreturn 42":              LanguageJavaScript,
		"return demo.get()":                    LanguageStarlark,
		"return len([1, 2])":                   LanguageStarlark,
		"return None":                          LanguageStarlark,
		"x = 42\nreturn x":                     LanguageStarlark,
		"def f():\n  return 1\nreturn f()":     LanguageStarlark,
		"for x in [1]:\n  print(x)\nreturn 42": LanguageStarlark,
	} {
		if got := detectLanguage(code, servers); got != want {
			t.Errorf("detectLanguage(%q) = %s, want %s", code, got, want)
		}
	}
	// A server named tools keeps the name in Starlark.
	if got := detectLanguage("tools.get()", []wireServer{{Ident: "tools"}}); got != LanguageStarlark {
		t.Errorf("a server named tools: %s", got)
	}
}

// TestJSPlanReadsAnything: the reader ends, and never panics, on every cut
// of a script and with every character left out.
func TestJSPlanReadsAnything(t *testing.T) {
	code := "const T = tools.Tracker; // note\nconst re = /[/'\"]+/g, half = 4 / 2;\n" +
		"const all = await tools.parallel([1, 2].map((i) => () => T.QueryIssue({ issues: [{ id: `A-${i + `${half}`}`, depth: -1 }, ...more], [key]: 1, get x() { return {}; }, async run() {} })), { limit: 2 });\n" +
		"try { await tools?.[\"demo\"]?.get({ a: { b: [[], [{}, ]] }, 'c-d': null, e: undefined, f, }); } catch { /* skip */ }\n" +
		"return tools.call('Tracker.ListIssues', { team: \"it\\'s\\\n\", filter: { \"and\": [x ? { y: 1 } : z] } });"
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i <= len(code); i++ {
			jsPlan(code[:i])
			jsPlan(code[i:])
			if i < len(code) {
				jsPlan(code[:i] + code[i+1:])
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("the reader does not end")
	}
	plan := jsPlan(code)
	var names []string
	for _, c := range plan {
		if c.Name != "" {
			names = append(names, c.Name)
		} else {
			names = append(names, c.Server+"."+c.Member)
		}
	}
	if !reflect.DeepEqual(names, []string{"Tracker.QueryIssue", "Tracker.ListIssues"}) && !reflect.DeepEqual(names, []string{"Tracker.QueryIssue", "demo.get", "Tracker.ListIssues"}) {
		t.Errorf("plan = %v", names)
	}
}

// TestPlanIsBounded: a script with very many calls is checked as far as
// the cap, and one that is mostly brackets does not slow the check.
func TestPlanIsBounded(t *testing.T) {
	if n := len(jsPlan(strings.Repeat("await tools.demo.get({});\n", 5000))); n != maxPlannedCalls {
		t.Errorf("%d planned calls, want %d", n, maxPlannedCalls)
	}
	start := time.Now()
	jsPlan("await tools.demo.get(" + strings.Repeat("{a:[", 20_000) + strings.Repeat("]}", 20_000) + ");")
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("deep nesting took %s", took)
	}
}

func TestStarlarkJSONModule(t *testing.T) {
	rt := inProcess(newFake(), Limits{})
	out := rt.Execute(context.Background(), `text = json.dumps({"a": [1, 2], "b": None}, indent=2, sort_keys=True)
result = [json.loads(text)["a"], json.decode(json.encode({"c": "<d>"}))["c"], "\n" in text]`, ExecOptions{})
	if out.Failed || !strings.Contains(out.Text, `Return value: [[1, 2], "<d>", true]`) {
		t.Fatalf("json:\n%s", out.Text)
	}
}

func TestJavaScriptTimers(t *testing.T) {
	bothWays(t, newJSFake(), Limits{}, func(t *testing.T, rt *Runtime) {
		rr := jsRun(t, rt, `const order = [];
setTimeout((x) => order.push(x), 30, "late");
const gone = setTimeout(() => order.push("never"), 1);
clearTimeout(gone);
setTimeout(() => order.push("early"), 5);
await tools.sleep(80);
const r = await Promise.race([tools.sleep(5000).then(() => "slow"), tools.demo.read({ q: "x" }).then((v) => v.q)]);
return { order, r };`, RunOptions{})
		if rr.Status != StatusSucceeded || canonical(t, rr.Result) != `{"order":["early","late"],"r":"x"}` {
			t.Fatalf("timers = %+v (result %s)", rr, rr.Result)
		}
		// A timer does not keep a script that has returned.
		start := time.Now()
		if rr := jsRun(t, rt, `setTimeout(() => {}, 60000); return 1;`, RunOptions{}); rr.Status != StatusSucceeded {
			t.Fatalf("a timer left running = %+v", rr)
		}
		if took := time.Since(start); took > 20*time.Second {
			t.Fatalf("the script waited %s for a timer", took)
		}
		if rr := jsRun(t, rt, `for (let i = 0; i < 2000; i++) setTimeout(() => {}, 1000); return 1;`, RunOptions{}); rr.Status != StatusFailed {
			t.Fatalf("2000 timers = %+v", rr)
		}
	})
}

// TestEchoAuto: without an echo setting a JavaScript run that returns or
// prints something shows large answers short, one that does not shows them
// whole, and Starlark keeps the whole answers it always showed.
func TestEchoAuto(t *testing.T) {
	rt := inProcess(newJSFake(), Limits{})
	run := func(code string) string {
		t.Helper()
		out := rt.Execute(context.Background(), code, ExecOptions{Language: LanguageAuto, Echo: EchoAuto})
		if out.Failed {
			t.Fatalf("%s:\n%.2000s", code, out.Text)
		}
		return out.Text
	}
	if text := run(`const r = await tools.demo.big({}); return r.blob.length;`); len(text) > 5<<10 || !strings.Contains(text, "[TOOL] demo.big preview (200011 bytes): {") {
		t.Errorf("with a returned value (len %d):\n%.1000s", len(text), text)
	}
	if text := run(`await tools.demo.big({});`); len(text) < 200_000 {
		t.Errorf("with no output of its own (len %d):\n%.1000s", len(text), text)
	}
	if text := run(`const r = await tools.demo.read({ q: "x" }); return r.q;`); !strings.Contains(text, `[TOOL] demo.read raw response: `) {
		t.Errorf("a short answer:\n%s", text)
	}
	if text := run("r = demo.big()\nresult = 1"); len(text) < 200_000 || !strings.Contains(text, "Tool calls: 1, all") {
		t.Errorf("Starlark (len %d):\n%.1000s", len(text), text)
	}
}

func TestCompactJSON(t *testing.T) {
	long := strings.Repeat("x", 130)
	for in, want := range map[string]string{
		`{"a":1,"b":[true,null,2.5]}`:            `{"a": 1, "b": [true, null, 2.5]}`,
		`{}`:                                     `{}`,
		`[[],{}]`:                                `[[], {}]`,
		`"a\u003cb\u003e\u0026\u0027"`:           `"a<b>&\u0027"`,
		`"\\u003c"`:                              `"\\u003c"`,
		`{"k":"a: b, [c] {d} \" e"}`:             `{"k": "a: b, [c] {d} \" e"}`,
		`not json`:                               `not json`,
		`[{"id":1,"t":"` + long + `"},{"id":2}]`: "[\n  {\n    \"id\": 1,\n    \"t\": \"" + long + "\"\n  },\n  {\"id\": 2}\n]",
	} {
		if got := compactJSON([]byte(in)); got != want {
			t.Errorf("compactJSON(%s)\n got %s\nwant %s", in, got, want)
		}
	}
}

func TestParamType(t *testing.T) {
	props := map[string]any{
		"id":    map[string]any{"type": "string", "description": "The key,\n  such as ABC-1"},
		"state": map[string]any{"enum": []any{"open", "done"}},
		"where": map[string]any{"type": "object", "required": []any{"team"}, "properties": map[string]any{"team": prop("string", "x"), "max": prop("integer", "")}},
		"tags":  map[string]any{"type": "array", "items": prop("string", "")},
		"any":   map[string]any{},
	}
	full := `{ id: string /* The key, such as ABC-1 */; any?: unknown; state?: "open" | "done"; tags?: string[]; where?: { team: string; max?: number } }`
	if got := ParamType(props, []string{"id"}, nil, 1000); got != full {
		t.Errorf("ParamType\n got %s\nwant %s", got, full)
	}
	// With less room the comments go first, then what is nested, then the
	// types.
	if got := ParamType(props, []string{"id"}, nil, len(full)-10); got != strings.Replace(full, " /* The key, such as ABC-1 */", "", 1) {
		t.Errorf("without comments: %s", got)
	}
	if got := ParamType(props, []string{"id"}, nil, 60); got != "{ id; any?; state?; tags?; where? }" {
		t.Errorf("names only: %s", got)
	}
	if got := ParamType(nil, nil, nil, 100); got != "no parameters" {
		t.Errorf("none: %s", got)
	}
	if got := ParamType(props, []string{"id"}, nil, 12); len(got) > 20 {
		t.Errorf("hardly any room: %s", got)
	}
}

// TestNearestTools: a wrong name is answered with tools that do what it
// asks for, not with ones that share its noun and do the opposite.
func TestNearestTools(t *testing.T) {
	var tools []Tool
	for _, n := range []string{"DeleteIssue", "DeleteIssueView", "ListIssues", "CreateIssue", "UpdateIssue", "PostComment", "DeleteComment", "ListTeams"} {
		tools = append(tools, Tool{Server: "Tracker", Name: n})
	}
	srv := buildCatalog(tools).byIdent("Tracker")
	for member, want := range map[string]string{"get_issue": "ListIssues", "save_issue": "CreateIssue", "save_comment": "PostComment", "list_team": "ListTeams", "remove_issue": "DeleteIssue"} {
		near := srv.nearest(member, maxSuggestions)
		if len(near) == 0 || near[0].tool.Name != want {
			t.Errorf("%s: nearest is %+v, want %s first", member, near, want)
		}
	}
}
