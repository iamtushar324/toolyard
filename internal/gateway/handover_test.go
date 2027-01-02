package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/tusharbhardwaj/toolyard/internal/jobs"
)

// handoverFixture is a jobs fixture whose agents' own calls are handed over
// after wait.
func handoverFixture(t *testing.T, wait time.Duration, opts ...func(*jobsFixtureConfig)) *jobsFixture {
	t.Helper()
	f := newJobsFixture(t, opts...)
	// The binary's per-call limit: a handover does not depend on it.
	f.gw.upstreamCallTimeout = 2 * time.Minute
	f.gw.SetCallHandover(wait)
	return f
}

// overMCP is the context of a call ag_1's MCP client sends.
func overMCP() context.Context {
	return withMCPCall(WithAgentID(context.Background(), "ag_1"))
}

func (f *jobsFixture) callOverMCP(t *testing.T, ctx context.Context, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	args[ReasonField] = jobsTestReason
	res, err := f.gw.RouteCall(ctx, viaDirect, tool, args)
	if err != nil || res == nil {
		t.Fatalf("%s: %v %v", tool, res, err)
	}
	return res
}

// TestCallHandoverKeepsTheResult: a call that outlives the wait answers
// with a job id and the one call that fetches its result, and the result
// is there when the tool ends; a call that ends in time is an ordinary one.
func TestCallHandoverKeepsTheResult(t *testing.T) {
	f := handoverFixture(t, 300*time.Millisecond)
	fast := f.callOverMCP(t, overMCP(), "alpha.get_fast", nil)
	if fast.IsError || textOf(fast) != "fast" || metaTrue(fast, "toolyard.job") || f.jobCount(t) != 0 {
		t.Fatalf("a call that ends in time = %s (%d jobs)", textOf(fast), f.jobCount(t))
	}

	// Three ways an agent makes the same slow call itself.
	calls := []struct {
		tool, want string
		args       map[string]any
	}{
		{"alpha.get_slow", "slow done", nil},
		{MetaExecuteTool, "slow done", map[string]any{"tool": "alpha.get_slow", "arguments": map[string]any{}}},
		{CodeModeExecuteToolCode, `Return value: "slow done"`, map[string]any{"code": "result = alpha.get_slow()"}},
	}
	type follow struct {
		tool string
		args map[string]any
		want string
	}
	var next []follow
	for _, c := range calls {
		ctx, leave := context.WithCancel(overMCP())
		started := time.Now()
		res := f.callOverMCP(t, ctx, c.tool, c.args)
		jobIDOf(t, res)
		if waited := time.Since(started); waited < 250*time.Millisecond || waited > 20*time.Second {
			t.Errorf("%s was handed over after %s", c.tool, waited)
		}
		// The client that has its answer may go away: the call goes on.
		leave()
		body := structured(t, res)
		call, _ := body["next_call"].(map[string]any)
		args, _ := call["arguments"].(map[string]any)
		if call["tool"] != MetaExecuteTool || args["tool"] != MetaJobsWait {
			t.Fatalf("%s: next_call = %v", c.tool, body["next_call"])
		}
		for _, text := range []string{textOf(res), body["message"].(string)} {
			if !strings.Contains(text, "still running after 300ms") || !strings.Contains(text, "Do not call") {
				t.Errorf("%s: the envelope says %q", c.tool, text)
			}
		}
		next = append(next, follow{MetaExecuteTool, map[string]any{"tool": args["tool"], "arguments": args["arguments"]}, c.want})
	}
	f.releaseAll()
	for i, n := range next {
		var text string
		for range 20 {
			res := f.callOverMCP(t, overMCP(), n.tool, map[string]any{"tool": n.args["tool"], "arguments": n.args["arguments"]})
			if text = textOf(res); res.IsError {
				t.Fatalf("%s: next_call = %s", calls[i].tool, text)
			}
			if structured(t, res)["final"] == true {
				break
			}
		}
		if !strings.Contains(strings.ReplaceAll(text, `\"`, `"`), n.want) {
			t.Errorf("%s: next_call gives %s, want %s", calls[i].tool, text, n.want)
		}
	}
}

// TestCallHandoverLeavesOtherCallsInline: a caller that waits for the
// answer itself (REST, the dashboard, a script's own calls), a tool the
// admin keeps inline, and a caller with its own deadline get the answer,
// however long it takes.
func TestCallHandoverLeavesOtherCallsInline(t *testing.T) {
	deadline, cancel := context.WithTimeout(overMCP(), time.Minute)
	defer cancel()
	for name, c := range map[string]struct {
		ctx  context.Context
		via  string
		rule *jobs.AsyncSetting
		off  bool
	}{
		"not over MCP":     {ctx: WithAgentID(context.Background(), "ag_1"), via: viaDirect},
		"another way in":   {ctx: overMCP(), via: "rest"},
		"inside a script":  {ctx: withinCodeMode(overMCP()), via: viaDirect},
		"with a deadline":  {ctx: deadline, via: viaDirect},
		"kept inline":      {ctx: overMCP(), via: viaDirect, rule: &jobs.AsyncSetting{Tools: map[string]jobs.AsyncRule{"get_slow": {Mode: jobs.AsyncOff}}}},
		"handover is off":  {ctx: overMCP(), via: viaDirect, off: true},
		"toolyard's tools": {ctx: overMCP(), via: viaDirect},
	} {
		t.Run(name, func(t *testing.T) {
			f := handoverFixture(t, 50*time.Millisecond)
			if c.off {
				f.gw.SetCallHandover(0)
			}
			if c.rule != nil {
				f.rules.set("alpha", *c.rule)
			}
			tool, args, want := "alpha.get_slow", map[string]any{ReasonField: jobsTestReason}, "slow done"
			if name == "toolyard's tools" {
				id := jobIDOf(t, f.call(t, MetaJobsStart, map[string]any{"tool": "alpha.get_slow", "arguments": map[string]any{}}))
				tool, want = MetaJobsWait, "slow done"
				args["job_id"] = id
			}
			go func() {
				time.Sleep(300 * time.Millisecond)
				f.releaseAll()
			}()
			res, err := f.gw.RouteCall(c.ctx, c.via, tool, args)
			if err != nil || res.IsError || metaTrue(res, "toolyard.job") && tool != MetaJobsWait || !strings.Contains(textOf(res), want) {
				t.Fatalf("%v %v", err, textOf(res))
			}
		})
	}
}

// TestCallHandoverStopsWithItsCaller: before the wait ends the call is an
// inline one, so it stops when its client goes away.
func TestCallHandoverStopsWithItsCaller(t *testing.T) {
	f := handoverFixture(t, time.Minute)
	ctx, leave := context.WithCancel(overMCP())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = f.gw.RouteCall(ctx, viaDirect, "alpha.get_slow", map[string]any{ReasonField: jobsTestReason})
	}()
	<-f.slowStarted
	leave()
	for what, ch := range map[string]chan struct{}{"the tool": f.slowCancelled, "the call": done} {
		select {
		case <-ch:
		case <-time.After(20 * time.Second):
			t.Fatalf("%s went on after its client left", what)
		}
	}
	if n := f.jobCount(t); n != 0 {
		t.Fatalf("%d jobs", n)
	}
}

// TestCallHandoverWithoutRoomStaysInline: when the agent has as many jobs
// as it may, a long call is answered when it ends, as before.
func TestCallHandoverWithoutRoomStaysInline(t *testing.T) {
	f := handoverFixture(t, 100*time.Millisecond, func(c *jobsFixtureConfig) {
		c.jobOpts = func(o *jobs.Options) { o.MaxActive = 1 }
	})
	id := jobIDOf(t, f.callOverMCP(t, overMCP(), "alpha.get_slow", nil))
	go func() {
		time.Sleep(500 * time.Millisecond)
		f.releaseAll()
	}()
	if res := f.callOverMCP(t, overMCP(), "alpha.get_slow", nil); res.IsError || metaTrue(res, "toolyard.job") || textOf(res) != "slow done" {
		t.Fatalf("a long call over the budget = %s", textOf(res))
	}
	if w := f.waitJob(t, id); w["status"] != jobs.StatusSucceeded {
		t.Fatalf("the first call's job = %v", w)
	}
}
