package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/tusharbhardwaj/toolyard/internal/access"
	"github.com/tusharbhardwaj/toolyard/internal/actor"
	"github.com/tusharbhardwaj/toolyard/internal/approval"
	"github.com/tusharbhardwaj/toolyard/internal/audit"
	"github.com/tusharbhardwaj/toolyard/internal/callnote"
	"github.com/tusharbhardwaj/toolyard/internal/codemode"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/jobs"
	"github.com/tusharbhardwaj/toolyard/internal/metrics"
	"github.com/tusharbhardwaj/toolyard/internal/policy"
	"github.com/tusharbhardwaj/toolyard/internal/store/storetest"
)

// rowsWith are the rows that hold text in their arguments.
func rowsWith(rows []audit.Event, text string) []audit.Event {
	var out []audit.Event
	for _, r := range rows {
		if strings.Contains(string(r.Arguments), text) {
			out = append(out, r)
		}
	}
	return out
}

// Only a decision that a known person made in person opens a protected tool,
// whichever way the approval reaches the call.
func TestProtectedToolNeedsAPersonsOwnDecision(t *testing.T) {
	as := func(via string) actor.Decider { d := ana; d.Via = via; return d }
	deciders := []struct {
		name string
		d    actor.Decider
		why  string // "" = the call runs
	}{
		{"dashboard", ana, ""},
		{"dashboard batch", as(actor.ViaDashboardBatch), ""},
		{"passkey", as(actor.ViaPasskey), ""},
		{"notification", as(actor.ViaPushToken), ""},
		{"slack", as(actor.ViaSlack), ""},
		{"operator token", as(actor.ViaOperator), "an operator token approved the call"},
		{"learned rule", as(actor.ViaAutoRule), "a learned auto-approval rule approved the call"},
		{"chat account", actor.Decider{Via: actor.ViaTelegram, Ref: "7", Name: "Ana"}, "(decided via telegram)"},
		{"unknown instrument", as("carrier_pigeon"), "(decided via carrier_pigeon)"},
		{"nobody named", actor.Decider{Via: actor.ViaPushToken}, "(decided via push_token)"},
		{"a slack account of nobody", actor.Decider{Via: actor.ViaSlack, Ref: "U7", Name: "Ana"}, "(decided via slack)"},
	}
	for _, tool := range []string{"rel.start_release", "rel.remove_release"} {
		for _, path := range []string{"grant", "bus"} {
			t.Run(tool+" by "+path, func(t *testing.T) {
				f := newNoteFixture(t)
				if path == "bus" {
					f.legacyBus()
				}
				ran := 0
				for i, tc := range deciders {
					service := fmt.Sprintf("web-%d", i)
					var approvalID, answer string
					var again func() string
					if path == "grant" {
						tok, gr := f.grant(t, tool, map[string]any{"service": service}, tc.d)
						call := func() string {
							return textOf(f.call(t, f.agent, tool, map[string]any{"service": service, GrantField: tok}))
						}
						approvalID, answer, again = gr.ID, call(), call
					} else {
						req := f.heldFor(t, tool, service)
						f.decideAndRunAs(t, req.ID, tc.d)
						after, err := f.bus.Get(context.Background(), req.ID)
						if err != nil {
							t.Fatal(err)
						}
						approvalID, answer = req.ID, after.ResultEnvelope
					}
					denied := rowsWith(f.rows(t, audit.EventCallDenied, tool), service)
					allowed := 0
					for _, r := range f.rows(t, audit.EventCallAllowed, tool) {
						if r.ApprovalID == approvalID {
							allowed++
						}
					}
					if tc.why == "" {
						ran++
						if !strings.Contains(answer, "ran ") || len(denied) != 0 {
							t.Errorf("%s: %s (denied rows %+v)", tc.name, answer, denied)
						}
						if path == "grant" && allowed != 1 {
							t.Errorf("%s: %d allowed rows", tc.name, allowed)
						}
						if a := f.note(t, f.up.calls(t)[ran-1]).Approval; a == nil || a.Via != tc.d.Via || a.Decider.UserID != "u_ana" {
							t.Errorf("%s: the note names %+v", tc.name, a)
						}
						continue
					}
					if !strings.Contains(answer, tc.why) || !strings.Contains(answer, "Nothing was sent.") {
						t.Errorf("%s: answer %s", tc.name, answer)
					}
					if n := len(f.up.calls(t)); n != ran {
						t.Fatalf("%s: the upstream got the call (%d calls, want %d)", tc.name, n, ran)
					}
					if len(denied) != 1 || allowed != 0 {
						t.Fatalf("%s: denied rows %+v, %d allowed rows", tc.name, denied, allowed)
					}
					r := denied[0]
					if r.Decision != "refused" || r.ApprovalID != approvalID || !strings.HasPrefix(r.ResultSummary, "protected tool: ") ||
						!strings.Contains(r.ResultSummary, tc.why) || r.DecidedVia != actor.ViaPolicy || r.DeciderRef != policy.RuleProtected {
						t.Errorf("%s: row %+v", tc.name, r)
					}
					mustNameOwnerAndSession(t, r)
					if again != nil {
						if s := again(); strings.Contains(s, tc.why) || len(f.up.calls(t)) != ran {
							t.Errorf("%s: the refused grant is not used up: %s", tc.name, s)
						}
					}
				}
			})
		}
	}
}

// decidedInLine calls tool on the approval bus with an in-line wait, lets d
// allow it while the call waits, and returns the approval once its result is
// on record, and what the caller that waited got.
func (f *noteFixture) decidedInLine(t *testing.T, tool string, d actor.Decider) (*approval.Request, *mcp.CallToolResult) {
	t.Helper()
	f.legacyBus()
	f.gw.inLineWait = 5 * time.Second
	f.bus.SetExecutor(f.gw)
	ctx := context.Background()
	answer := make(chan *mcp.CallToolResult, 1)
	go func() {
		res, _ := f.gw.RouteCall(f.agent, "test", tool, map[string]any{ReasonField: testReason, "service": "web"})
		answer <- res
	}()
	var pending []approval.Request
	for deadline := time.Now().Add(5 * time.Second); len(pending) == 0 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		pending, _ = f.bus.ListPendingByAgent(ctx, "ag_ana")
	}
	if len(pending) != 1 {
		t.Fatalf("%d pending approvals", len(pending))
	}
	if _, err := f.bus.DecideAs(ctx, pending[0].ID, approval.StatusAllowed, d); err != nil {
		t.Fatal(err)
	}
	var res *mcp.CallToolResult
	select {
	case res = <-answer:
	case <-time.After(30 * time.Second):
	}
	req, err := f.bus.Get(ctx, pending[0].ID)
	if err != nil || res == nil || req.ResultExecutedAt == 0 {
		t.Fatalf("answer %v, approval %+v (%v)", res, req, err)
	}
	return req, res
}

// A call can wait in line for its decision on the approval bus. The audit log
// then says one thing about that decision: that it let the call run, or that
// it did not count. In the second case the caller gets the refusal itself.
func TestDecisionInLineIsAllowedOrRefused(t *testing.T) {
	const tool = "rel.start_release"
	operator := ana
	operator.Via = actor.ViaOperator
	for _, tc := range []struct {
		name            string
		d               actor.Decider
		allowed, denied int
		state           string
	}{
		{"dashboard", ana, 1, 0, "succeeded"},
		{"operator token", operator, 0, 1, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNoteFixture(t)
			req, res := f.decidedInLine(t, tool, tc.d)
			allowed, denied := f.rows(t, audit.EventCallAllowed, tool), f.rows(t, audit.EventCallDenied, tool)
			if len(allowed) != tc.allowed || len(denied) != tc.denied || req.ExecutionState != tc.state {
				t.Fatalf("allowed rows %+v, denied rows %+v, execution %s", allowed, denied, req.ExecutionState)
			}
			for _, r := range append(allowed, denied...) {
				if r.ApprovalID != req.ID {
					t.Errorf("row %+v names another approval than %s", r, req.ID)
				}
			}
			if n := len(f.up.calls(t)); n != tc.allowed {
				t.Fatalf("%d calls reached the upstream, want %d", n, tc.allowed)
			}
			if tc.denied == 0 {
				if res.IsError || !strings.Contains(textOf(res), "ran ") {
					t.Fatalf("answer = %s", textOf(res))
				}
				return
			}
			want := map[string]any{"status": statusNotByAPerson, "executed": false, "tool": tool, "message": textOf(res)}
			if !res.IsError || !strings.Contains(textOf(res), "an operator token approved the call. Nothing was sent.") || !reflect.DeepEqual(structured(t, res), want) {
				t.Fatalf("answer = %s, structured %v", textOf(res), res.StructuredContent)
			}
			if denied[0].Decision != "refused" {
				t.Errorf("row = %+v", denied[0])
			}
			mustNameOwnerAndSession(t, denied[0])
		})
	}
}

// A tool that is not protected runs on any approval, as before.
func TestOrdinaryToolRunsOnAnyApproval(t *testing.T) {
	entry := toolEntry{}
	for _, a := range []*callnote.Approval{nil, {Via: actor.ViaAutoRule}, {Via: actor.ViaOperator, DeciderUserID: "u_ana"}} {
		if why := notByAPerson(entry, a); why != "" {
			t.Errorf("%+v: %s", a, why)
		}
	}
}

// queueBehind takes the only job slot until the function it returns is
// called.
func (f *noteFixture) queueBehind(t *testing.T) (release func()) {
	t.Helper()
	started, done := make(chan struct{}), make(chan struct{})
	f.gw.registerEntry(toolEntry{
		tool:     mcp.Tool{Name: "hold.get_it", InputSchema: mcp.ToolInputSchema{Type: "object", Properties: addMetaProps(map[string]any{})}},
		upstream: "hold", originalName: "get_it", reasonField: ReasonField,
		handle: func(ctx context.Context, _ map[string]any) (*mcp.CallToolResult, error) {
			close(started)
			select {
			case <-done:
			case <-ctx.Done():
			}
			return mcp.NewToolResultText("held"), nil
		},
	})
	jobIDOf(t, f.call(t, f.agent, MetaJobsStart, map[string]any{"tool": "hold.get_it", "arguments": map[string]any{}}))
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the first job did not start")
	}
	return func() { close(done) }
}

// A job that waited for a slot is checked, and run, as the tool is when the
// job starts: a catalog refresh in between can protect the tool, ask for a
// note, or take it away, and an admin can end the agent's access.
func TestQueuedJobTakesTheToolAsItIsWhenItStarts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		change   func(t *testing.T, f *noteFixture, r *fakeResolver, e toolEntry)
		want     string // in the job's result
		event    string // the refusal's row; "" = the call runs, with a note
		decision string
	}{
		{"the tool asks for a note", func(_ *testing.T, f *noteFixture, _ *fakeResolver, e toolEntry) {
			e.callNote = true
			f.gw.registerEntry(e)
		}, "ran get_plain", "", ""},
		{"the tool is protected", func(_ *testing.T, f *noteFixture, _ *fakeResolver, e toolEntry) {
			e.callNote, e.protect = true, policy.ProtectAsk
			f.gw.registerEntry(e)
		}, "needs approval now", EventCallCoached, "permission_required"},
		{"the tool is gone", func(t *testing.T, f *noteFixture, _ *fakeResolver, _ toolEntry) {
			if err := f.gw.RemoveUpstream("rel"); err != nil {
				t.Fatal(err)
			}
		}, "left the catalog before the job started", audit.EventCallFailed, "refused"},
		{"the agent's access ended", func(_ *testing.T, _ *noteFixture, r *fakeResolver, _ toolEntry) {
			r.set("ag_ana", access.Scope{Groups: map[string]bool{"hold": true}})
		}, "access to rel was removed before the job started", audit.EventCallDenied, "deny"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNoteFixtureJobs(t, jobs.Options{MaxRunning: 1, MaxRunningPerAgent: 1})
			r := &fakeResolver{scopes: map[string]access.Scope{"ag_ana": {Groups: map[string]bool{"rel": true, "hold": true}}}}
			f.gw.access = r
			release := f.queueBehind(t)
			id := jobIDOf(t, f.call(t, f.agent, MetaJobsStart, map[string]any{"tool": "rel.get_plain", "arguments": map[string]any{"service": "queued"}}))
			if n := len(f.up.calls(t)); n != 0 {
				t.Fatalf("the second job did not wait: %d calls", n)
			}
			f.gw.mu.RLock()
			e := f.gw.tools["rel.get_plain"]
			f.gw.mu.RUnlock()
			tc.change(t, f, r, e)
			release()
			// From the store: an agent whose access ended does not see the job.
			done, _, err := f.gw.jobs.WaitFor(context.Background(), []string{id}, false, 30*time.Second)
			if err != nil || len(done) != 1 || !done[0].Final() {
				t.Fatalf("job = %+v (%v)", done, err)
			}
			out, err := f.gw.jobs.Result(context.Background(), done[0])
			if err != nil || !strings.Contains(out+" "+done[0].Error, tc.want) {
				t.Fatalf("job = %+v, result %s (%v)", done[0], out, err)
			}
			calls := f.up.calls(t)
			if tc.event == "" {
				if len(calls) != 1 {
					t.Fatalf("%d calls", len(calls))
				}
				f.note(t, calls[0])
				return
			}
			if len(calls) != 0 {
				t.Fatalf("the refused job sent %d calls", len(calls))
			}
			rows := rowsWith(f.rows(t, tc.event, "rel.get_plain"), `"service":"queued"`)
			if len(rows) != 1 || rows[0].Decision != tc.decision {
				t.Fatalf("%s rows = %+v", tc.event, rows)
			}
			mustNameOwnerAndSession(t, rows[0])
		})
	}
}

// A call outside the caller's scope is answered like an unknown tool, and
// its row still says what it was aimed at, on every path that refuses it.
func TestScopeDenialsNameTheirTarget(t *testing.T) {
	f := newNoteFixture(t)
	r := &fakeResolver{scopes: map[string]access.Scope{}}
	f.gw.access = r
	deniedRow := func(t *testing.T, service, approvalID string) {
		t.Helper()
		rows := rowsWith(f.rows(t, audit.EventCallDenied, "rel.start_release"), `"service":"`+service+`"`)
		if len(rows) != 1 || rows[0].Decision != "deny" || rows[0].Reason != accessDeniedReason || rows[0].ApprovalID != approvalID {
			t.Fatalf("rows = %+v", rows)
		}
		for _, field := range []string{ReasonField, GrantField, "tyg_"} {
			if strings.Contains(string(rows[0].Arguments), field) {
				t.Errorf("the row's arguments hold %s: %s", field, rows[0].Arguments)
			}
		}
		mustNameOwnerAndSession(t, rows[0])
	}
	args := func(service string) map[string]any {
		return map[string]any{"service": service, "replicas": json.Number("9007199254740993"), GrantField: "tyg_none"}
	}

	t.Run("before the MCP library sees the call", func(t *testing.T) {
		full := args("hook")
		full[ReasonField] = testReason
		raw, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": "rel.start_release", "arguments": full}})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.gw.accessRequestHook(f.agent, nil, json.RawMessage(raw)); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("hook = %v", err)
		}
		deniedRow(t, "hook", "")
		if rows := rowsWith(f.rows(t, audit.EventCallDenied, "rel.start_release"), "9007199254740993"); len(rows) != 1 {
			t.Errorf("the row changed the number: %+v", rows)
		}
	})
	t.Run("routed", func(t *testing.T) {
		if res := f.call(t, f.agent, "rel.start_release", args("routed")); !res.IsError {
			t.Fatalf("the call ran: %s", textOf(res))
		}
		deniedRow(t, "routed", "")
	})
	t.Run("a held call after its approval", func(t *testing.T) {
		f.legacyBus()
		r.set("ag_ana", access.Scope{All: true})
		req := f.heldFor(t, "rel.start_release", "held")
		r.set("ag_ana", access.Scope{Denied: true})
		f.decideAndRun(t, req.ID)
		deniedRow(t, "held", req.ID)
	})
	if n := len(f.up.calls(t)); n != 0 {
		t.Fatalf("%d calls reached the upstream", n)
	}
}

// The row of a refused call is often the only trace of the attempt, so it is
// written also when the caller is gone.
func TestRefusalRowOutlivesTheRequest(t *testing.T) {
	f := newNoteFixture(t)
	gone, cancel := context.WithCancel(f.agent)
	cancel()
	entry := f.gw.tools["rel.start_release"]
	args := map[string]any{"service": "web"}

	res, err := f.gw.dispatch(gone, f.gw.tools["rel.get_report"], args, "ag_ana", testReason, "", &metrics.Event{})
	if err != nil || !res.IsError || !strings.Contains(textOf(res), "Nothing was sent.") {
		t.Fatalf("dispatch with a cancelled request: %v %s", err, textOf(res))
	}
	rows := f.rows(t, audit.EventCallFailed, "rel.get_report")
	if len(rows) != 1 || rows[0].Decision != "refused" || !strings.HasPrefix(rows[0].ResultSummary, "call note: ") || !strings.Contains(string(rows[0].Arguments), `"web"`) {
		t.Fatalf("note refusal rows = %+v", rows)
	}

	f.gw.coach(gone, entry, args, "ag_ana", testReason, &metrics.Event{})
	f.gw.denyUngranted(gone, entry, args, "ag_ana", "", &metrics.Event{})
	f.gw.refuseNotByAPerson(gone, entry, args, "ag_ana", testReason, "apr_1", "an operator token approved the call", &metrics.Event{})
	if n := len(f.rows(t, EventCallCoached, "rel.start_release")); n != 1 {
		t.Errorf("%d call.coached rows, want 1", n)
	}
	if n := len(f.rows(t, audit.EventCallDenied, "rel.start_release")); n != 2 {
		t.Errorf("%d call.denied rows, want 2", n)
	}
	if n := len(f.up.calls(t)); n != 0 {
		t.Fatalf("%d calls reached the upstream", n)
	}
}

// The row that links a granted call to its inbox request is written also when
// the caller goes away right after the grant is used up.
func TestAllowedRowOutlivesTheRequest(t *testing.T) {
	f := newNoteFixture(t)
	tok, gr := f.grant(t, "rel.start_release", map[string]any{"service": "web"}, ana)
	ctx, cancel := context.WithCancel(f.agent)
	defer cancel()
	f.published = func(eventType string) {
		if eventType == "grant" { // the last thing Redeem does
			cancel()
		}
	}
	f.call(t, ctx, "rel.start_release", map[string]any{"service": "web", GrantField: tok})
	if ctx.Err() == nil {
		t.Fatal("the caller did not go away")
	}
	rows := f.rows(t, audit.EventCallAllowed, "rel.start_release")
	if len(rows) != 1 || rows[0].ApprovalID != gr.ID || rows[0].DecidedByEmail != "ana@example.com" ||
		rows[0].ResultSummary != "inbox request "+gr.RequestID+", call deploy_api, approved via dashboard" {
		t.Fatalf("allowed rows = %+v", rows)
	}
	mustNameOwnerAndSession(t, rows[0])
}

// hangingNotes makes good notes until left is used up. The next one hangs
// until the call is stopped.
type hangingNotes struct {
	CallNoter
	left    int
	hanging chan struct{}
}

func (n *hangingNotes) Make(ctx context.Context, c callnote.Call) (string, error) {
	if n.left > 0 {
		n.left--
		return n.CallNoter.Make(ctx, c)
	}
	close(n.hanging)
	<-ctx.Done()
	return "", ctx.Err()
}

// A job that toolyard refuses while it shuts down never sent its call, and
// its record says so: not that the outcome is unknown.
func TestRefusedJobAtShutdownNeverRan(t *testing.T) {
	for name, left := range map[string]int{"before the dispatch": 0, "right before the call": 1} {
		t.Run(name, func(t *testing.T) {
			f := newNoteFixture(t)
			notes := &hangingNotes{CallNoter: f.notes, left: left, hanging: make(chan struct{})}
			f.gw.callNotes = notes
			id := jobIDOf(t, f.call(t, f.agent, MetaJobsStart, map[string]any{"tool": "rel.get_report", "arguments": map[string]any{"service": "web"}}))
			select {
			case <-notes.hanging:
			case <-time.After(10 * time.Second):
				t.Fatal("the job did not start")
			}
			// The drain deadline is over: the server stops the job.
			over, cancel := context.WithCancel(context.Background())
			cancel()
			f.gw.jobs.Wait(over)
			done, _, err := f.gw.jobs.WaitFor(context.Background(), []string{id}, false, 30*time.Second)
			if err != nil || len(done) != 1 || done[0].Status != jobs.StatusFailed || !done[0].NothingRan || !strings.Contains(done[0].Error, "nothing ran") {
				t.Fatalf("job = %+v (%v)", done, err)
			}
			if n := len(f.up.calls(t)); n != 0 {
				t.Fatalf("%d calls reached the upstream", n)
			}
		})
	}
}

// Each answer to a call that toolyard did not send says so in structured form
// too, with the same words.
func TestRefusalsSayThatNothingRan(t *testing.T) {
	f := newNoteFixture(t)
	entry := f.gw.tools["rel.start_release"]
	for status, res := range map[string]*mcp.CallToolResult{
		statusNoCallNote:   noNoteResult(entry, "ag_ana", callnote.ErrOff, "", &metrics.Event{}),
		statusNotByAPerson: f.gw.refuseNotByAPerson(f.agent, entry, nil, "ag_ana", testReason, "apr_1", "an operator token approved the call", &metrics.Event{}),
	} {
		want := map[string]any{"status": status, "executed": false, "tool": "rel.start_release", "message": textOf(res)}
		if !res.IsError || !strings.Contains(textOf(res), "Nothing was sent.") || !reflect.DeepEqual(res.StructuredContent, any(want)) {
			t.Errorf("%s: %s, structured %v", status, textOf(res), res.StructuredContent)
		}
		if out := jobOutcome(withDispatchID(res, "dispatch_1"), nil); out.Status != jobs.StatusFailed || !out.NothingRan {
			t.Errorf("%s: job outcome %+v", status, out)
		}
	}
}

// The note is made when the connection is up, and made again for a retry, so
// a slow reconnect uses up none of its minute. All notes of one call name the
// same dispatch.
func TestCallNoteIsMadeRightBeforeTheCall(t *testing.T) {
	const slow = 1200 * time.Millisecond
	f := newNoteFixture(t)
	args := map[string]any{"service": "web"}
	ready := func() int64 {
		f.up.mu.Lock()
		defer f.up.mu.Unlock()
		return f.up.ready.Unix()
	}

	f.up.mu.Lock()
	f.up.slowInit = slow
	f.up.mu.Unlock()
	if n := f.gw.SweepIdleStdioUpstreams(0); n != 1 {
		t.Fatalf("suspended %d upstreams, want 1", n)
	}
	if res := f.call(t, f.agent, "rel.get_report", args); res.IsError {
		t.Fatalf("after a slow reconnect: %s", textOf(res))
	}
	calls := f.up.calls(t)
	if len(calls) != 1 {
		t.Fatalf("%d calls", len(calls))
	}
	if c := f.note(t, calls[0]); c.IssuedAt < ready() {
		t.Errorf("the note is from %d, before the connection was up (%d)", c.IssuedAt, ready())
	}

	// The server forgets the session: the call is sent again, with a new
	// note.
	f.up.mu.Lock()
	f.up.lose = 1
	f.up.mu.Unlock()
	if res := f.call(t, f.agent, "rel.get_report", args); res.IsError {
		t.Fatalf("after a lost session: %s", textOf(res))
	}
	if calls = f.up.calls(t); len(calls) != 3 {
		t.Fatalf("%d calls, want the lost one and its retry", len(calls))
	}
	first, second := f.note(t, calls[1]), f.note(t, calls[2])
	if first.ID != second.ID || second.IssuedAt < ready() || second.IssuedAt <= first.IssuedAt {
		t.Errorf("first note %s from %d, second %s from %d, connection up at %d", first.ID, first.IssuedAt, second.ID, second.IssuedAt, ready())
	}
}

// failingNotes makes good notes until left is used up.
type failingNotes struct {
	CallNoter
	left int
}

func (n *failingNotes) Make(ctx context.Context, c callnote.Call) (string, error) {
	if n.left == 0 {
		return "", callnote.ErrOwnerInactive
	}
	n.left--
	return n.CallNoter.Make(ctx, c)
}

// When the note cannot be made any more at the moment the call would go out,
// nothing goes out, and the call's outcome says so.
func TestNoNoteAtTheLastMoment(t *testing.T) {
	f := newNoteFixture(t)
	f.gw.callNotes = &failingNotes{CallNoter: f.notes, left: 1}
	res := f.call(t, f.agent, "rel.get_report", map[string]any{"service": "web"})
	if !res.IsError || !strings.Contains(textOf(res), "Nothing was sent.") || !strings.Contains(textOf(res), callnote.ErrOwnerInactive.Error()) {
		t.Fatalf("answer = %s", textOf(res))
	}
	if n := len(f.up.calls(t)); n != 0 {
		t.Fatalf("%d calls reached the upstream", n)
	}
	started := f.rows(t, "call.dispatch", "rel.get_report")
	failed := f.rows(t, audit.EventCallFailed, "rel.get_report")
	if len(started) != 1 || len(failed) != 1 || audit.DispatchIDOf(failed[0].ID) != audit.DispatchIDOf(started[0].ID) ||
		failed[0].Decision != "refused" || !strings.Contains(failed[0].ResultSummary, callnote.ErrOwnerInactive.Error()) {
		t.Fatalf("dispatch rows %+v, failed rows %+v", started, failed)
	}
	if string(failed[0].Arguments) != `{"service":"web"}` {
		t.Errorf("the refusal's row holds the arguments %s", failed[0].Arguments)
	}
	mustNameOwnerAndSession(t, failed[0])
	var none *noNoteError
	if err := error(&noNoteError{cause: callnote.ErrTooLarge}); !errors.As(err, &none) || !errors.Is(err, callnote.ErrTooLarge) {
		t.Errorf("noNoteError hides its cause")
	}
}

// The call never ran either when the row that says so cannot be saved. The
// answer, the grant, the held call and the job all say that, and the answer
// warns that the row is missing.
func TestNoNoteAndNoRowOfIt(t *testing.T) {
	storetest.SkipUnlessSQLite(t) // the trigger is in SQLite's words
	const tool = "rel.start_release"
	args := map[string]any{"service": "web"}
	setup := func(t *testing.T) *noteFixture {
		t.Helper()
		f := newNoteFixture(t)
		// Every completion row of the server's tools fails, the retry's too.
		if _, err := f.db.Exec(`CREATE TRIGGER fail_audit BEFORE INSERT ON audit_events
			WHEN NEW.id LIKE '%.completed' AND NEW.tool_name LIKE 'rel.%' BEGIN SELECT RAISE(ABORT,'test failure'); END`); err != nil {
			t.Fatal(err)
		}
		f.gw.callNotes = &failingNotes{CallNoter: f.notes, left: 1}
		return f
	}
	check := func(t *testing.T, f *noteFixture, res *mcp.CallToolResult) {
		t.Helper()
		started := f.rows(t, "call.dispatch", tool)
		if n := len(f.rows(t, audit.EventCallFailed, tool)); len(started) != 1 || n != 0 {
			t.Fatalf("%d dispatch rows, %d failed rows", len(started), n)
		}
		if n := len(f.up.calls(t)); n != 0 {
			t.Fatalf("%d calls reached the upstream", n)
		}
		id := audit.DispatchIDOf(started[0].ID)
		warning := "Warning: the audit record for dispatch " + id + " was not saved."
		s := structured(t, res)
		if !res.IsError || s["status"] != statusNoCallNote || s["executed"] != false || s["message"] != textOf(res) ||
			!strings.Contains(textOf(res), "Nothing was sent.") || !strings.HasSuffix(textOf(res), warning) {
			t.Errorf("answer = %s, structured %v", textOf(res), s)
		}
		if res.Meta == nil {
			t.Fatal("the answer has no metadata")
		}
		meta := res.Meta.AdditionalFields
		if meta[DispatchIDMarker] != id || meta[AuditMissingMarker] != true || meta[WarningMarker] != warning+" Nothing was sent." || meta[codemode.OutcomeUnknownMarker] != nil {
			t.Errorf("metadata = %v", meta)
		}
	}

	t.Run("grant", func(t *testing.T) {
		f := setup(t)
		tok, gr := f.grant(t, tool, args, ana)
		check(t, f, f.call(t, f.agent, tool, map[string]any{"service": "web", GrantField: tok}))
		if x, err := f.svc.Execution(context.Background(), gr.ID, "ag_ana"); err != nil || x.State != inbox.ExecutionFailed {
			t.Errorf("execution = %+v (%v)", x, err)
		}
	})
	t.Run("approval bus", func(t *testing.T) {
		f := setup(t)
		req, res := f.decidedInLine(t, tool, ana)
		check(t, f, res)
		if req.ExecutionState != "failed" {
			t.Errorf("execution = %s", req.ExecutionState)
		}
	})
	t.Run("job", func(t *testing.T) {
		f := setup(t)
		f.setPolicy(t, "tool", tool, "allow")
		id := jobIDOf(t, f.call(t, f.agent, MetaJobsStart, map[string]any{"tool": tool, "arguments": args}))
		done, _, err := f.gw.jobs.WaitFor(context.Background(), []string{id}, false, 30*time.Second)
		if err != nil || len(done) != 1 || done[0].Status != jobs.StatusFailed || !done[0].NothingRan {
			t.Fatalf("job = %+v (%v)", done, err)
		}
		if n := len(f.up.calls(t)); n != 0 {
			t.Fatalf("%d calls reached the upstream", n)
		}
	})
}

// The same when no note can be made before a dispatch starts: the answer
// warns only when the row of the refusal is missing, and names no dispatch.
func TestNoNoteAtAllAndNoRowOfIt(t *testing.T) {
	const tool = "rel.get_report"
	const warning = "Warning: the audit record of this refusal was not saved."
	for _, saved := range []bool{true, false} {
		t.Run(fmt.Sprintf("saved=%v", saved), func(t *testing.T) {
			f := newNoteFixture(t)
			f.gw.callNotes = &failingNotes{CallNoter: f.notes, left: 0}
			rows := 1
			if !saved {
				storetest.SkipUnlessSQLite(t) // the trigger is in SQLite's words
				rows = 0
				if _, err := f.db.Exec(`CREATE TRIGGER fail_audit BEFORE INSERT ON audit_events
					WHEN NEW.event_type = 'call.failed' AND NEW.tool_name LIKE 'rel.%' BEGIN SELECT RAISE(ABORT,'test failure'); END`); err != nil {
					t.Fatal(err)
				}
			}
			res := f.call(t, f.agent, tool, map[string]any{"service": "web"})
			if n := len(f.up.calls(t)); n != 0 {
				t.Fatalf("%d calls reached the upstream", n)
			}
			if d, n := len(f.rows(t, "call.dispatch", tool)), len(f.rows(t, audit.EventCallFailed, tool)); d != 0 || n != rows {
				t.Fatalf("%d dispatch rows, %d failed rows, want 0 and %d", d, n, rows)
			}
			s := structured(t, res)
			if !res.IsError || s["status"] != statusNoCallNote || s["executed"] != false || s["message"] != textOf(res) ||
				!strings.Contains(textOf(res), "Nothing was sent.") || strings.HasSuffix(textOf(res), warning) == saved {
				t.Errorf("answer = %s, structured %v", textOf(res), s)
			}
			var meta map[string]any
			if res.Meta != nil {
				meta = res.Meta.AdditionalFields
			}
			if saved {
				if meta[AuditMissingMarker] != nil || meta[WarningMarker] != nil {
					t.Errorf("metadata = %v", meta)
				}
				return
			}
			if meta[AuditMissingMarker] != true || meta[WarningMarker] != warning+" Nothing was sent." ||
				meta[DispatchIDMarker] != nil || meta[codemode.OutcomeUnknownMarker] != nil {
				t.Errorf("metadata = %v", meta)
			}
		})
	}
}

// An id above 2^53 stays the same id in the held call, the note and the log.
// (A request to the Inbox refuses such a number, see inbox.browserNumbersSafe:
// no grant can pin one.)
func TestLargeNumbersStayExact(t *testing.T) {
	const id, neighbour = "9007199254740993", "9007199254740992"
	f := newNoteFixture(t)
	f.legacyBus()
	var held []string
	for _, n := range []string{id, neighbour} {
		s := structured(t, f.call(t, f.agent, "rel.start_release", map[string]any{"replicas": json.Number(n)}))
		approval, _ := s["approval_id"].(string)
		if s["status"] != "pending_approval" || approval == "" {
			t.Fatalf("want a held call, got %v", s)
		}
		held = append(held, approval)
	}
	if held[0] == held[1] {
		t.Fatalf("the calls with %s and %s are one held call", id, neighbour)
	}
	f.decideAndRun(t, held[0])
	calls := f.up.calls(t)
	if len(calls) != 1 {
		t.Fatalf("%d calls", len(calls))
	}
	want := `{"replicas":` + id + `}`
	if c := f.note(t, calls[0]); string(c.Args) != want || c.Approval == nil || c.Approval.RequestID != held[0] {
		t.Errorf("the note names %s, approval %+v", c.Args, c.Approval)
	}
	if rows := f.rows(t, "call.dispatch", "rel.start_release"); len(rows) != 1 || string(rows[0].Arguments) != want {
		t.Errorf("dispatch rows = %+v", rows)
	}
}
