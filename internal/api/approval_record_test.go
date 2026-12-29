package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/tusharbhardwaj/toolyard/internal/actor"
	"github.com/tusharbhardwaj/toolyard/internal/approval"
	"github.com/tusharbhardwaj/toolyard/internal/audit"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
)

// An operator token is a program with a person's key: every route of the
// approval bus records it as itself, never as the person in the dashboard or
// at their phone.
func TestApprovalRoutesRecordTheOperatorToken(t *testing.T) {
	e := newActorEnv(t)
	tok, op, err := e.id.CreateOperatorToken(context.Background(), e.admin.ID, "automation", []string{"owner"}, 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		path func(*approval.Request) string
		body func(*approval.Request) string
		ref  string // a prefix
	}{
		{"decide", func(r *approval.Request) string { return "/v1/approvals/" + r.ID + "/decide" },
			func(*approval.Request) string { return `{"action":"denied"}` }, "operator:" + op.ID},
		{"decide-batch", func(*approval.Request) string { return "/v1/approvals/decide-batch" },
			func(r *approval.Request) string { return `{"ids":["` + r.ID + `"],"action":"denied"}` }, "batch_"},
		{"decide-by-token", func(*approval.Request) string { return "/v1/approvals/decide-by-token" },
			func(r *approval.Request) string {
				return `{"token":"` + e.bus.DecisionTokenFor(r.ID, e.admin.ID) + `","action":"denied"}`
			}, "operator:" + op.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held := e.hold(t, "operator-"+tc.name)
			req := httptest.NewRequest(http.MethodPost, tc.path(held), strings.NewReader(tc.body(held)))
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			e.handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			got := e.get(t, held.ID)
			d := got.Decider()
			if got.Status != approval.StatusDenied || d.Via != actor.ViaOperator || d.UserID != e.admin.ID || !strings.HasPrefix(d.Ref, tc.ref) {
				t.Fatalf("status %s decider %+v", got.Status, d)
			}
			checkAuditDecider(t, e.waitEvent(t, audit.EventApprovalDecide, held.ID, ""), d)
		})
	}
}

// The record of a decision on a call held by the approval bus is its one
// approval.decide row, whichever route decided it, the Inbox included: the
// call with its arguments, the agent, its owner, the session it claimed, and
// who decided with what.
func TestApprovalDecideRowIsTheRecordOfAHeldCall(t *testing.T) {
	e := newActorEnv(t)
	ctx := context.Background()
	// The bus and the Inbox as cmd/gateway wires them.
	svc, err := inbox.New(ctx, inbox.Options{DB: e.db, Catalog: e.gw, LegacyDecided: e.bus.DispatchCommitted})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Flush)
	e.srv.inbox = svc
	e.bus.LegacyDecision = func(ctx context.Context, id, action string, d actor.Decider) (*approval.Request, error) {
		if _, err := svc.DecideLegacy(ctx, id, action, d); err != nil {
			return nil, err
		}
		return e.bus.Get(ctx, id)
	}
	for _, tc := range []struct {
		name   string
		path   func(id string) string
		body   func(id string) string
		status string
		via    string
	}{
		{"approvals", func(id string) string { return "/v1/approvals/" + id + "/decide" },
			func(string) string { return `{"action":"denied"}` }, approval.StatusDenied, actor.ViaDashboard},
		{"approvals batch", func(string) string { return "/v1/approvals/decide-batch" },
			func(id string) string { return `{"ids":["` + id + `"],"action":"allowed"}` }, approval.StatusAllowed, actor.ViaDashboardBatch},
		{"inbox rejects", func(id string) string { return "/v1/inbox/" + id + "/decide" },
			func(string) string {
				return `{"action":"submit","request_revision":1,"submission_id":"s1","verdicts":{"call_1":{"verdict":"rejected"}}}`
			}, approval.StatusDenied, actor.ViaDashboard},
		{"inbox accepts", func(id string) string { return "/v1/inbox/" + id + "/decide" },
			func(string) string {
				return `{"action":"submit","request_revision":1,"submission_id":"s2","verdicts":{"call_1":{"verdict":"accepted"}}}`
			}, approval.StatusAllowed, actor.ViaDashboard},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raiser := e.agentRaiser()
			raiser.ClientSessionClaimed = true
			held, err := e.bus.Hold(ctx, approval.NewRequest{
				AgentID: e.agent.ID, UpstreamName: "builtin", ToolName: "memory.set",
				Arguments: map[string]any{"key": tc.name, "value": json.Number("9007199254740993")},
				Reason:    actorReason, RequireHuman: true, RaisedBy: raiser,
			}, 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := svc.SyncLegacy(ctx); err != nil {
				t.Fatal(err)
			}
			if rec := e.do(t, e.cookie, http.MethodPost, tc.path(held.ID), tc.body(held.ID)); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body.String())
			}
			ev := e.waitEvent(t, audit.EventApprovalDecide, held.ID, "")
			checkAuditRaiser(t, ev, e)
			if !ev.ClientSessionClaimed {
				t.Error("the row does not say that the session is the agent's claim")
			}
			if ev.Decision != tc.status || ev.DecidedVia != tc.via || ev.DecidedByUserID != e.admin.ID || ev.DecidedByEmail != e.admin.Email || ev.DecidedByName == "" {
				t.Errorf("decision %q via %q by %q %q %q", ev.Decision, ev.DecidedVia, ev.DecidedByUserID, ev.DecidedByEmail, ev.DecidedByName)
			}
			var args map[string]json.RawMessage
			if err := json.Unmarshal(ev.Arguments, &args); err != nil || string(args["key"]) != `"`+tc.name+`"` || string(args["value"]) != "9007199254740993" {
				t.Errorf("arguments %s (%v)", ev.Arguments, err)
			}
			evs, err := e.audit.Query(ctx, audit.Filter{EventType: audit.EventApprovalDecide, Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, r := range evs {
				if r.ApprovalID == held.ID {
					n++
				}
			}
			if n != 1 {
				t.Errorf("%d approval.decide rows, want 1", n)
			}
		})
	}
}

// The decision is saved when its row is written, so the row is written also
// when the person's browser is gone.
func TestInboxDecideRowOutlivesTheRequest(t *testing.T) {
	f := newInboxAPIFixture(t)
	r := f.twoCalls(t, "Replace the marker", "gone", inbox.UrgencySoon)
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	f.srv.auditInboxDecision(gone, r, "submit", "")
	if ev := f.decideRow(t, r.ID); ev.OwnerUserID == "" || ev.ClientSessionID != "thread-7" {
		t.Errorf("row = %+v", ev)
	}
}

// An opened request says in toolyard's own words how the tool of each call is
// protected and what its values are; the agent's words stay as they are.
func TestOpenedRequestShowsTheValuesOfItsCalls(t *testing.T) {
	f := newInboxAPIFixture(t)
	releaseServer(t, f.srv.gateway)
	call := func(id, tool string, params map[string]any) inbox.SubmissionTool {
		return inbox.SubmissionTool{CallID: id, Target: "The release of the test service", Operation: "write", ExpectedEffects: "The release changes.",
			AffectedScope: "One test service", MaterialRisks: "The service can stop.", Undo: "Start the release before this one.",
			Tool: tool, Required: true, Summary: "Change the release.", Params: params}
	}
	res, err := f.svc.Submit(context.Background(), f.agent, &inbox.Submission{
		Task: &inbox.TaskContext{Objective: "Replace the release of the test service."}, Kind: inbox.KindAccess, Title: "Replace a release", Summary: "s",
		Message: "I'd like to replace the release.", Audio: inbox.Audio{Script: "Replace a release"}, Urgency: inbox.UrgencySoon,
		Facts: &inbox.Facts{WhyNow: "w", IfItGoesWrong: "g", Undo: "u"},
		Tools: []inbox.SubmissionTool{
			// The е of the service is a Cyrillic letter.
			call("start", "rel.start_release", map[string]any{"service": "w\u0435b", "replicas": 3, "notes": map[string]any{"a b": []any{"x", true}}}),
			call("remove", "rel.remove_release", map[string]any{"service": map[string]any{"in": []any{"web", "docs"}},
				"notes": map[string]any{"in": []any{map[string]any{"regions": []any{"eu", "us"}}, map[string]any{"regions": []any{"eu"}, "silent": true}}}}),
			call("pinned", "memory.delete", map[string]any{"key": "old <b>"}),
			call("open", "memory.set", map[string]any{"key": map[string]any{"prefix": "one"}, "value": "v"}),
		}})
	if err != nil || !res.OK {
		t.Fatalf("submit: %v %+v", err, res)
	}
	f.svc.Flush()

	views := func() []*callView {
		t.Helper()
		code, out := f.owner(t, http.MethodGet, "/v1/inbox/"+res.RequestID, nil)
		if code != http.StatusOK {
			t.Fatalf("get: %d %v", code, out)
		}
		var got []*callView
		remarshal(t, out["request"].(map[string]any)["call_views"], &got)
		return got
	}
	exact := func(param, name, text string) callValue {
		return callValue{Param: param, Name: name, Kind: "exact", Text: text}
	}
	start := []callValue{
		exact("notes", `notes["a b"][0]`, `"x"`), exact("notes", `notes["a b"][1]`, "true"),
		exact("replicas", "replicas", "3"), exact("service", "service", "\"w\u0435b\""),
	}
	choice := func(n int, param, name, text string) callValue {
		return callValue{Param: param, Name: name, Kind: "one_of", Text: text, Choice: n}
	}
	oneOf := []callValue{
		choice(1, "notes", "notes.regions[0]", `"eu"`), choice(1, "notes", "notes.regions[1]", `"us"`),
		choice(2, "notes", "notes.regions[0]", `"eu"`), choice(2, "notes", "notes.silent", "true"),
		choice(1, "service", "service", `"web"`), choice(2, "service", "service", `"docs"`),
	}
	pinned := &callView{Values: []callValue{exact("key", "key", `"old <b>"`)}}
	want := []*callView{{Protected: "ask", Values: start}, {Protected: "human", Values: oneOf}, pinned, nil}
	if got := views(); !reflect.DeepEqual(got, want) {
		b, _ := json.Marshal(got)
		t.Errorf("call_views = %s", b)
	}

	// Without the server toolyard cannot tell, and says so.
	if err := f.srv.gateway.RemoveUpstream("rel"); err != nil {
		t.Fatal(err)
	}
	want = []*callView{{NotInCatalog: true, Values: start}, {NotInCatalog: true, Values: oneOf}, pinned, nil}
	if got := views(); !reflect.DeepEqual(got, want) {
		b, _ := json.Marshal(got)
		t.Errorf("call_views without the server = %s", b)
	}

	// A list of requests stays small.
	_, out := f.owner(t, http.MethodGet, "/v1/inbox", nil)
	list, err := json.Marshal(out)
	if err != nil || strings.Contains(string(list), "call_views") || !strings.Contains(string(list), res.RequestID) {
		t.Errorf("list = %s (%v)", list, err)
	}
}

func TestValueLines(t *testing.T) {
	params := func(in map[string]any) map[string]inbox.Constraint {
		out := map[string]inbox.Constraint{}
		for k, v := range in {
			c, err := inbox.ParseConstraint(v)
			if err != nil {
				t.Fatal(err)
			}
			out[k] = c
		}
		return out
	}
	got := callValues(params(map[string]any{
		"anything":  map[string]any{"any": true},
		"count":     map[string]any{"gte": json.Number("1"), "lte": json.Number("5")},
		"empty":     []any{},
		"id":        json.Number("9007199254740993"),
		"kind":      map[string]any{"in": []any{"a", json.Number("2")}},
		"rule":      map[string]any{"in": []any{map[string]any{"a.b": []any{"x", map[string]any{"n": json.Number("1")}}, "on": true}, []any{}, []any{nil}, map[string]any{}}},
		"line\nend": "a\nb\u202e",
		"nested":    map[string]any{"a.b": "x", "none": nil, "obj": map[string]any{}},
		"path":      map[string]any{"prefix": "docs/"},
		"sha":       map[string]any{"limit": "the merge commit", "pattern": "^[0-9a-f]{40}$"},
	}))
	want := []callValue{
		{"anything", "anything", "any", "", 0},
		{"count", "count", "at_least", "1", 0}, {"count", "count", "at_most", "5", 0},
		{"empty", "empty", "exact", "[]", 0},
		{"id", "id", "exact", "9007199254740993", 0},
		{"kind", "kind", "one_of", `"a"`, 1}, {"kind", "kind", "one_of", "2", 2},
		{"line\nend", `["line\nend"]`, "exact", "\"a\\nb\u202e\"", 0},
		{"nested", `nested["a.b"]`, "exact", `"x"`, 0}, {"nested", "nested.none", "exact", "null", 0}, {"nested", "nested.obj", "exact", "{}", 0},
		{"path", "path", "starts_with", `"docs/"`, 0},
		{"rule", `rule["a.b"][0]`, "one_of", `"x"`, 1}, {"rule", `rule["a.b"][1].n`, "one_of", "1", 1}, {"rule", "rule.on", "one_of", "true", 1},
		{"rule", "rule", "one_of", "[]", 2}, {"rule", "rule[0]", "one_of", "null", 3}, {"rule", "rule", "one_of", "{}", 4},
		{"sha", "sha", "later", `"the merge commit"`, 0}, {"sha", "sha", "matches", `"^[0-9a-f]{40}$"`, 0},
	}
	if !reflect.DeepEqual(got, want) {
		for i := range got {
			if i >= len(want) || got[i] != want[i] {
				t.Errorf("line %d = %+v", i, got[i])
			}
		}
		t.Fatalf("%d lines, want %d", len(got), len(want))
	}
}
