package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/tusharbhardwaj/toolyard/internal/guidance"
	"github.com/tusharbhardwaj/toolyard/internal/toolsearch"
)

// TestGuidanceOrdersAndExplainsSearch: two servers with the same tool are
// one entry of the default answer, the admin's preferred one first, with
// the notes an agent needs to choose.
func TestGuidanceOrdersAndExplainsSearch(t *testing.T) {
	gw := newReplayGateway(t, &recorder{})
	ctx := context.Background()
	search := func(args map[string]any) map[string]any {
		t.Helper()
		args[ReasonField] = outerReason
		res := route(t, gw, ctx, MetaSearchTool, args)
		if res.IsError {
			t.Fatalf("tools.search %v: %s", args, textOf(res))
		}
		return structured(t, res)
	}
	entries := func(body map[string]any, tool string) (names []string, byName map[string]map[string]any) {
		byName = map[string]map[string]any{}
		for _, r := range body["results"].([]any) {
			m := r.(map[string]any)
			if n := m["name"].(string); strings.HasSuffix(n, "."+tool) {
				names = append(names, n)
				byName[n] = m
			}
		}
		return names, byName
	}
	// The query names the personal server, so ranking alone puts it first.
	const query = "save issue LinearForUsers"
	names, byName := entries(search(map[string]any{"query": query}), "save_issue")
	if !reflect.DeepEqual(names, []string{"LinearForUsers.save_issue"}) || !reflect.DeepEqual(byName[names[0]]["also_on"], []any{"LinearForT3Code.save_issue"}) {
		t.Fatalf("twins without guidance: %v %v", names, byName)
	}

	gw.SetServerGuidance("LinearForUsers", &guidance.Set{Note: "A person's own login: agents do not write here."})
	gw.SetServerGuidance("LinearForT3Code", &guidance.Set{Note: " Agents write here.\x1b ", Preferred: true, Tools: map[string]string{"save_issue": "Read the issue before you change it.", "gone": "\x00"}})
	body := search(map[string]any{"query": query})
	names, byName = entries(body, "save_issue")
	if !reflect.DeepEqual(names, []string{"LinearForT3Code.save_issue"}) {
		t.Fatalf("with a preferred server: %v", names)
	}
	if e := byName[names[0]]; e["note"] != "Read the issue before you change it." || !reflect.DeepEqual(e["also_on"], []any{"LinearForUsers.save_issue"}) {
		t.Errorf("entry = %v", e)
	}
	servers, _ := body["servers"].(map[string]any)
	if !reflect.DeepEqual(servers["LinearForT3Code"], map[string]any{"note": "Agents write here.", "preferred": true}) ||
		!reflect.DeepEqual(servers["LinearForUsers"], map[string]any{"note": "A person's own login: agents do not write here."}) {
		t.Errorf("servers = %v", servers)
	}
	// The text is the same answer on one line, as most clients show it.
	res := route(t, gw, ctx, MetaSearchTool, map[string]any{"query": query, ReasonField: outerReason})
	var text map[string]any
	if err := json.Unmarshal([]byte(textOf(res)), &text); err != nil || strings.Contains(textOf(res), "\n") || !reflect.DeepEqual(text, body) {
		t.Errorf("text (%v):\n%s", err, textOf(res))
	}

	// The long forms keep both tools, in that order, each with its notes.
	for _, detail := range []string{"summary", "full"} {
		names, byName = entries(search(map[string]any{"query": query, "detail": detail}), "save_issue")
		if !reflect.DeepEqual(names, []string{"LinearForT3Code.save_issue", "LinearForUsers.save_issue"}) {
			t.Fatalf("%s: %v", detail, names)
		}
		if byName[names[1]]["server_note"] != "A person's own login: agents do not write here." || byName[names[0]]["note"] == nil {
			t.Errorf("%s: %v", detail, byName)
		}
	}
	// Asking for one server gives that server.
	if names, _ = entries(search(map[string]any{"query": query, "upstream": "LinearForUsers"}), "save_issue"); !reflect.DeepEqual(names, []string{"LinearForUsers.save_issue"}) {
		t.Errorf("one server: %v", names)
	}
	// So does the documentation.
	docs := textOf(route(t, gw, ctx, CodeModeGetToolDocs, map[string]any{"server": "LinearForT3Code", "tool": "save_issue"}))
	if !strings.Contains(docs, "Note from the toolyard admin (this server): Agents write here.") || !strings.Contains(docs, "Note from the toolyard admin (this tool): Read the issue before you change it.") {
		t.Errorf("docs:\n%s", docs)
	}

	gw.SetServerGuidance("LinearForT3Code", nil)
	gw.SetServerGuidance("LinearForUsers", &guidance.Set{})
	if body := search(map[string]any{"query": query}); body["servers"] != nil {
		t.Errorf("after clearing: servers = %v", body["servers"])
	}
}

// TestSearchFindsThePreferredTwinAnywhere: the preferred server's tool is
// the answer however many other servers have it, and however low it ranks.
func TestSearchFindsThePreferredTwinAnywhere(t *testing.T) {
	gw := newReplayGateway(t, &recorder{})
	add := func(server string) {
		gw.registerEntry(toolEntry{
			tool: mcp.Tool{Name: server + ".find_invoice", Description: descriptionBanner + "Find an invoice",
				InputSchema: mcp.ToolInputSchema{Type: "object", Properties: addMetaProps(map[string]any{"id": map[string]any{"type": "string"}})}},
			upstream: server, originalName: "find_invoice", reasonField: ReasonField, forcedAction: &actionAllow,
			handle: func(context.Context, map[string]any) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("found"), nil
			},
		})
	}
	for i := range 3*searchOverread + 1 {
		add(fmt.Sprintf("billing%02d", i))
	}
	add("zz_agents")
	gw.SetServerGuidance("zz_agents", &guidance.Set{Preferred: true, Note: "Agents use this one."})
	for _, detail := range []string{"compact", "summary"} {
		body, err := gw.SearchTools(context.Background(), SearchRequest{Query: "find invoice billing", Limit: 1, Detail: detail})
		if err != nil {
			t.Fatal(err)
		}
		results, _ := body["results"].([]toolsearch.Entry)
		if len(results) != 1 || results[0].Name != "zz_agents.find_invoice" {
			t.Errorf("%s: %+v", detail, body["results"])
		}
	}
	// A search of one server stays there.
	body, err := gw.SearchTools(context.Background(), SearchRequest{Query: "find invoice", Limit: 1, Upstream: "billing03"})
	if results, _ := body["results"].([]toolsearch.Entry); err != nil || len(results) != 1 || results[0].Name != "billing03.find_invoice" {
		t.Errorf("one server: %v %+v", err, body["results"])
	}
}

// TestServersListShowsGuidance: servers.list carries the admin's notes.
func TestServersListShowsGuidance(t *testing.T) {
	f := newAccessFixture(t, nil)
	f.gw.SetServersProvider(&fakeServers{rows: []ServerInfo{
		{Name: "alpha", Transport: "http", Enabled: true, Status: "ok", AuthMode: "shared"},
		{Name: "beta", Transport: "http", Enabled: true, Status: "ok", AuthMode: "shared"},
	}})
	want := guidance.Set{Note: "Production.", Preferred: true, Tools: map[string]string{"run": "Takes a minute."}}
	f.gw.SetServerGuidance("alpha", &want)
	var out struct {
		Servers []ServerInfo `json:"servers"`
	}
	if err := json.Unmarshal([]byte(textOf(f.call(t, f.admin, "servers.list", nil))), &out); err != nil || len(out.Servers) != 2 {
		t.Fatalf("servers.list: %v %+v", err, out)
	}
	for _, s := range out.Servers {
		if s.Name == "alpha" && (s.Guidance == nil || !reflect.DeepEqual(*s.Guidance, want)) || s.Name == "beta" && s.Guidance != nil {
			t.Errorf("%s guidance = %+v", s.Name, s.Guidance)
		}
	}
}

// TestExecuteToolSaysWhatTheToolTakes: an error that blames the arguments
// of a tools.execute call comes with the tool's parameters and the admin's
// note; any other answer comes as it is.
func TestExecuteToolSaysWhatTheToolTakes(t *testing.T) {
	gw := newReplayGateway(t, &recorder{})
	for short, answer := range map[string]string{"get_bad": "Invalid arguments: id is required", "get_down": "the service is down"} {
		gw.registerEntry(toolEntry{
			tool: mcp.Tool{Name: "alpha." + short, InputSchema: mcp.ToolInputSchema{Type: "object", Required: []string{"id"},
				Properties: addMetaProps(map[string]any{"id": map[string]any{"type": "string", "description": "The key"}})}},
			upstream: "alpha", originalName: short, reasonField: ReasonField, forcedAction: &actionAllow,
			handle: func(context.Context, map[string]any) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultError(answer), nil
			},
		})
	}
	gw.SetServerGuidance("alpha", &guidance.Set{Tools: map[string]string{"get_bad": "Keys look like ABC-1."}, Note: "Production."})
	all := func(res *mcp.CallToolResult) string {
		var b strings.Builder
		for _, c := range res.Content {
			if text, ok := c.(mcp.TextContent); ok {
				b.WriteString(text.Text + "\n")
			}
		}
		return b.String()
	}
	run := func(tool string) *mcp.CallToolResult {
		return route(t, gw, context.Background(), MetaExecuteTool, map[string]any{"tool": tool, "arguments": map[string]any{}, ReasonField: outerReason})
	}
	if res := run("alpha.get_bad"); !res.IsError || !strings.HasPrefix(textOf(res), "Invalid arguments: id is required") ||
		!strings.Contains(all(res), "alpha.get_bad takes { id: string /* The key */ }\nNote from the toolyard admin (this server): Production.\nNote from the toolyard admin (this tool): Keys look like ABC-1.") {
		t.Errorf("a refused argument: %s", all(res))
	}
	if res := run("alpha.get_down"); !res.IsError || strings.Contains(all(res), " takes ") {
		t.Errorf("another error: %s", all(res))
	}
}
