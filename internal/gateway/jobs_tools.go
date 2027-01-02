package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/tusharbhardwaj/toolyard/internal/access"
	"github.com/tusharbhardwaj/toolyard/internal/actor"
	"github.com/tusharbhardwaj/toolyard/internal/audit"
	"github.com/tusharbhardwaj/toolyard/internal/codemode"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/jobs"
	"github.com/tusharbhardwaj/toolyard/internal/metrics"
	"github.com/tusharbhardwaj/toolyard/internal/policy"
)

// Async tools (docs/guidelines/async-tools.md). A call to a tool the
// administrator marked async, a call made through jobs.start or POST
// /v1/jobs, and a task-augmented MCP call run as durable jobs
// (internal/jobs). The job only starts once routeEntry has admitted the
// call: access, the drain check, policy, approval or a redeemed grant and
// the call.start / call.allowed audit rows all come first, exactly as for
// a call that runs inline. A call that needs approval answers as it always
// did (permission_required, or the legacy deferred envelope, whose
// executor already runs the tool in the background); it never becomes a
// job that waits.
//
// One more way in needs no setting: a call an agent makes itself that is
// still running after the handover wait (SetCallHandover) is answered with a
// job id before the agent's client stops waiting, so its result is kept
// (handoverPlan).
//
// The job runs the same dispatch (identity forwarding, the call.dispatch
// and outcome audit rows, metrics) on a context that keeps the call's
// values but not its cancellation, under the job's own time limit instead
// of the per-call upstream timeout. Calls made inside a job (a script's,
// tools.execute's) run inline.

// Job tool names. They live under the reserved "jobs" upstream, an
// always-on access group, and are pinned like the approval pollers.
const (
	MetaJobsStatus = "jobs.status"
	MetaJobsResult = "jobs.result"
	MetaJobsWait   = "jobs.wait"
	MetaJobsCancel = "jobs.cancel"
	MetaJobsList   = "jobs.list"
	MetaJobsStart  = "jobs.start"

	jobsUpstream = "jobs"
	// viaAsyncJob is the metric Via of a job's own dispatch.
	viaAsyncJob = "async-job"
	// jobWaitMaxSeconds caps jobs.wait, and jobWaitDefaultSeconds is its
	// wait when the caller names none: below the 60 seconds after which
	// common MCP clients stop waiting for an answer.
	jobWaitMaxSeconds     = 60
	jobWaitDefaultSeconds = 45
	// jobSnapshotResultLimit is the largest result a status or wait
	// snapshot carries; larger ones come from jobs.result.
	jobSnapshotResultLimit = 256 << 10
	// eventJobStarted and eventJobCancelled are the audit rows of a job.
	eventJobStarted   = "job.started"
	eventJobCancelled = "job.cancelled"
)

// Paths into a job (Job.Via) besides the call's own via.
const (
	jobViaREST  = "rest"
	jobViaStart = MetaJobsStart
	jobViaTask  = "mcp_task"
)

var jobToolNames = []string{MetaJobsStatus, MetaJobsResult, MetaJobsWait, MetaJobsCancel, MetaJobsList, MetaJobsStart}

func init() {
	for _, n := range jobToolNames {
		PinnedTools[n] = struct{}{}
	}
}

// AsyncPolicy is the administrator's async setting of each upstream
// server: *internal/upstreams.Service.
type AsyncPolicy interface {
	AsyncSetting(upstream string) jobs.AsyncSetting
}

// jobsState is the gateway's async-tool state, embedded in Gateway.
type jobsState struct {
	jobs        *jobs.Service
	asyncPolicy AsyncPolicy
	// handoverAfter is how long an agent's own call runs before it is
	// answered with a job id (SetCallHandover); 0 is never.
	handoverAfter time.Duration
}

// DefaultCallHandover is the gateway binary's -handover-after: common MCP
// clients stop waiting for a tool call after 60 seconds.
const DefaultCallHandover = 45 * time.Second

// SetCallHandover makes a call an agent makes itself (a tool, tools.execute
// or executeToolCode) answer with a job id when it still runs after d, and
// go on as that job; 0 turns it off. Call it at start, before any call.
func (g *Gateway) SetCallHandover(d time.Duration) { g.handoverAfter = max(d, 0) }

// SetAsyncPolicy wires the administrator's async settings. Without it only
// jobs.start, POST /v1/jobs and MCP tasks start jobs.
func (g *Gateway) SetAsyncPolicy(p AsyncPolicy) { g.asyncPolicy = p }

// Jobs is the job service (nil when async tools are off).
func (g *Gateway) Jobs() *jobs.Service { return g.jobs }

// asyncSettingOf is a server's async setting for servers.list (nil when
// it has none or async tools are off).
func (g *Gateway) asyncSettingOf(upstream string) *jobs.AsyncSetting {
	if g.jobs == nil || g.asyncPolicy == nil {
		return nil
	}
	s := g.asyncPolicy.AsyncSetting(upstream)
	if s.IsZero() {
		return nil
	}
	n := s.Normalized()
	return &n
}

// jobRunKey marks the context of a job's own run: calls made in it run
// inline.
type jobRunKey struct{}

func inJob(ctx context.Context) bool {
	v, _ := ctx.Value(jobRunKey{}).(bool)
	return v
}

// asyncRequestKey carries an explicit request to run the next routed call
// as a job: jobs.start, POST /v1/jobs or a task-augmented MCP call.
type asyncRequestKey struct{}

type asyncRequest struct {
	via            string
	idempotencyKey string
	used           atomic.Bool

	mu  sync.Mutex
	job *jobs.Job
	err error
}

func withAsyncRequest(ctx context.Context, r *asyncRequest) context.Context {
	return context.WithValue(ctx, asyncRequestKey{}, r)
}

func (r *asyncRequest) started(job *jobs.Job, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.job, r.err = job, err
}

func (r *asyncRequest) result() (*jobs.Job, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.job, r.err
}

// asyncPlan says how an admitted call runs as a job.
type asyncPlan struct {
	// afterMs > 0 waits that long for an inline answer first.
	afterMs int
	// handover marks an ordinary call that only becomes a job because its
	// client may stop waiting: until then, and in every other respect, it is
	// an inline call (runAfter).
	handover bool
	req      *asyncRequest
}

// asyncPlanFor decides whether the admitted call to entry, which came in
// through via, runs as a job.
func (g *Gateway) asyncPlanFor(ctx context.Context, entry toolEntry, via string) *asyncPlan {
	if g.jobs == nil || entry.upstream == jobsUpstream || inJob(ctx) {
		return nil
	}
	if r, ok := ctx.Value(asyncRequestKey{}).(*asyncRequest); ok && r != nil && r.used.CompareAndSwap(false, true) {
		return &asyncPlan{req: r}
	}
	if g.asyncPolicy != nil && !internalEntry(entry) {
		set := g.asyncPolicy.AsyncSetting(entry.upstream)
		rule := set.RuleFor(entry.originalName)
		switch rule.Mode {
		case jobs.AsyncAlways:
			return &asyncPlan{}
		case jobs.AsyncAfter:
			return &asyncPlan{afterMs: rule.AfterMs}
		}
		if _, own := set.Tools[entry.originalName]; own {
			return nil // the administrator keeps this tool inline
		}
	}
	return g.handoverPlan(ctx, entry, via)
}

// handoverPlan keeps the result of a call whose agent may stop waiting for
// it: an MCP client gives up on a tool call after a while (60 seconds is
// common), the tool runs on, and its answer used to be lost with the
// connection, so the agent ran the work again. Only a call the agent made
// itself qualifies, directly or through tools.execute, and only an upstream
// tool's or executeToolCode's: a script, a job, the REST API and the
// dashboard wait for the answer itself.
func (g *Gateway) handoverPlan(ctx context.Context, entry toolEntry, via string) *asyncPlan {
	if g.handoverAfter <= 0 || (via != viaDirect && via != MetaExecuteTool) || !calledOverMCP(ctx) || isWithinCodeMode(ctx) {
		return nil
	}
	if internalEntry(entry) && entry.tool.Name != CodeModeExecuteToolCode {
		return nil
	}
	if _, limited := ctx.Deadline(); limited {
		return nil // the caller set its own clock
	}
	return &asyncPlan{afterMs: int(g.handoverAfter.Milliseconds()), handover: true}
}

// mcpCallKey marks the context of a call that came in over MCP, for the
// calls tools.execute makes on its behalf.
type mcpCallKey struct{}

func withMCPCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, mcpCallKey{}, true)
}

func calledOverMCP(ctx context.Context) bool {
	v, _ := ctx.Value(mcpCallKey{}).(bool)
	return v
}

// jobRun is the dispatch a job runs: the call routeEntry admitted.
type jobRun func(ctx context.Context, entry toolEntry, ev *metrics.Event) (*mcp.CallToolResult, error)

// jobCall is an admitted call that may run as a job: what routeEntry
// knows about it.
type jobCall struct {
	entry       toolEntry
	args        map[string]any
	agentID     string
	reason      string
	intent      string
	callbackRef string
	// grant is set for a call admitted by a redeemable grant (its run
	// redeems grantToken); otherwise the policy allowed the call.
	grant      bool
	grantToken string
}

// runOrStartJob runs the admitted call inline, or as a job when
// asyncPlanFor says so.
func (g *Gateway) runOrStartJob(ctx context.Context, c jobCall, ev *metrics.Event, run jobRun) (*mcp.CallToolResult, error) {
	plan := g.asyncPlanFor(ctx, c.entry, ev.Via)
	switch {
	case plan == nil:
		return run(ctx, c.entry, ev)
	case plan.afterMs > 0:
		return g.runAfter(ctx, plan, c, ev, run)
	}
	return g.startJob(ctx, plan, c, ev, run)
}

// jobRequest is the stored description of c's job.
func (g *Gateway) jobRequest(ctx context.Context, plan *asyncPlan, c jobCall, ev *metrics.Event) jobs.StartRequest {
	raiser, _ := actor.RaiserFrom(ctx)
	req := jobs.StartRequest{
		AgentID: c.agentID, OwnerUserID: g.ownerOf(ctx, c.agentID), SessionID: raiser.ClientSessionID,
		Tool: c.entry.tool.Name, Upstream: c.entry.upstream, ParamsHash: paramsHash(c.args), Reason: c.reason,
		Via: ev.Via, CallbackRef: c.callbackRef,
	}
	if plan.req != nil {
		req.Via, req.IdempotencyKey = plan.req.via, plan.req.idempotencyKey
	}
	return req
}

// jobContext is the context a job's call runs on: the call's values (the
// caller, its raiser, a code-mode script's mark and run id, so a job a
// script started cannot start code mode and its audit rows name the run),
// no per-call timeout of its own beyond the job limit, nested calls
// inline, and no connect link minted into a result that is stored.
func jobContext(ctx context.Context) context.Context {
	return WithoutConnectLinks(context.WithValue(ctx, jobRunKey{}, true))
}

// jobMetrics records the metric of a job's own dispatch.
func (g *Gateway) jobMetrics(started time.Time, res *mcp.CallToolResult, derr error, jev *metrics.Event) {
	jev.TotalLatencyMs = int(time.Since(started).Milliseconds())
	if jev.Outcome == "" {
		jev.Outcome = metrics.OutcomeOK
		if derr != nil || (res != nil && res.IsError) {
			jev.Outcome = metrics.OutcomeError
		}
	}
	if res != nil {
		jev.ResultSizeBytes = approxResultSize(res)
	}
	if g.metrics != nil {
		g.metrics.Record(*jev)
	}
}

func newJobEvent(base metrics.Event) metrics.Event {
	jev := base
	jev.TS, jev.Via = time.Now().UnixMilli(), viaAsyncJob
	jev.Outcome, jev.ErrorClass, jev.UpstreamLatencyMs, jev.TotalLatencyMs = "", "", 0, 0
	return jev
}

// startJob starts the admitted call as a queued job and answers with the
// job envelope. When the job budget is full, a tool the administrator
// made async runs inline instead; an explicit job request (jobs.start,
// POST /v1/jobs, an MCP task) is refused.
func (g *Gateway) startJob(ctx context.Context, plan *asyncPlan, c jobCall, ev *metrics.Event, run jobRun) (*mcp.CallToolResult, error) {
	req := g.jobRequest(ctx, plan, c, ev)
	var refusal *mcp.CallToolResult
	if c.grant {
		// The job redeems the grant when it runs. An invalid one answers
		// now, as an inline call would, and stores no job; Start checks it
		// only for a new job, so a retried request with the same
		// Idempotency-Key gets the job its grant already started.
		req.Admit = func(actx context.Context) error {
			if refusal = g.checkJobGrant(actx, c, ev); refusal != nil {
				return errJobRefused
			}
			return nil
		}
	}
	base := *ev
	nothingRan := jobs.Outcome{Status: jobs.StatusCancelled, Error: "cancelled before the call was sent; nothing ran", NothingRan: true}
	job, h, err := g.jobs.Start(jobContext(ctx), req, func(rctx context.Context, progress jobs.ProgressFunc) jobs.Outcome {
		// Cancelled (jobs.cancel, the Guard, shutdown) before the call was
		// sent: nothing ran.
		if rctx.Err() != nil {
			return nothingRan
		}
		// Queued for a while: the access and policy that admitted the
		// call must still hold when it starts, for the tool as it is now.
		jobEntry, refusal := g.recheckJob(rctx, c)
		if refusal != "" {
			return jobs.Outcome{Status: jobs.StatusFailed, Envelope: encodeJobResult(mcp.NewToolResultError(refusal)), IsError: true, Error: refusal, NothingRan: true}
		}
		if rctx.Err() != nil {
			return nothingRan
		}
		jobEntry.noCallTimeout = true
		jev := newJobEvent(base)
		started := time.Now()
		res, derr := run(withProgressSink(rctx, progress), jobEntry, &jev)
		g.jobMetrics(started, res, derr, &jev)
		if rctx.Err() != nil && jev.ErrorClass == "audit_unavailable" {
			// The cancel came before dispatch could record its intent: the
			// tool was never called.
			return nothingRan
		}
		return jobOutcome(res, derr)
	})
	if errors.Is(err, errJobRefused) {
		return refusal, nil
	}
	if plan.req != nil {
		plan.req.started(job, err)
	}
	if err != nil {
		if errors.Is(err, jobs.ErrTooManyActive) && plan.req == nil {
			return run(ctx, c.entry, ev)
		}
		ev.Outcome, ev.ErrorClass = metrics.OutcomeError, "job"
		return jobStartError(c.entry, err), nil
	}
	ev.Outcome, ev.ErrorClass = metrics.OutcomeDeferred, "async_job"
	if h != nil {
		g.auditJobStarted(ctx, c, job)
	}
	return g.jobEnvelope(job, 0), nil
}

// runAfter is the `after` mode: the call starts at once, inline, and only
// a call still running after the plan's wait becomes a job (Adopt), so a
// fast call stores nothing and takes no job slot. When the job budget is
// full, or the server drains, the caller keeps waiting for the answer
// inline.
//
// A handover (handoverPlan) goes the same way with an inline call's rules:
// it keeps the per-call timeout, its nested calls and connect links are an
// inline call's, and it stops when its caller goes away before the wait
// ends. Once it is a job, only jobs.cancel, its timeout and the job limits
// stop it; the jobs' time limit counts from there.
func (g *Gateway) runAfter(ctx context.Context, plan *asyncPlan, c jobCall, ev *metrics.Event, run jobRun) (*mcp.CallToolResult, error) {
	jobEntry, runCtx := c.entry, ctx
	if !plan.handover {
		jobEntry.noCallTimeout = true
		runCtx = jobContext(ctx)
	}
	callCtx, cancelCall := context.WithCancel(context.WithoutCancel(runCtx))
	// limited ends at the jobs' time limit, and callCtx with it.
	var limited context.Context
	var cancelLimit context.CancelFunc = func() {}
	if !plan.handover {
		callCtx, cancelLimit = context.WithTimeout(callCtx, g.jobs.MaxDuration())
		limited = callCtx
	}
	cancel := func() { cancelCall(); cancelLimit() }
	relay := jobs.NewProgressRelay()
	done := make(chan struct{})
	jev := newJobEvent(*ev)
	sunk := withProgressSink(callCtx, relay.Report)
	if plan.handover {
		// The event and the request the upstream sees stay an inline call's.
		jev, sunk = *ev, callCtx
	}
	// settle copies what the dispatch recorded onto the call's own event.
	settle := func() {
		if plan.handover {
			*ev = jev
			return
		}
		mergeEvent(ev, &jev)
	}
	started := time.Now()
	var res *mcp.CallToolResult
	var derr error
	go func() {
		defer close(done)
		defer func() {
			if p := recover(); p != nil {
				derr = fmt.Errorf("panic in %s: %v", c.entry.tool.Name, p)
			}
		}()
		res, derr = run(sunk, jobEntry, &jev)
	}()
	wait := time.NewTimer(time.Duration(plan.afterMs) * time.Millisecond)
	defer wait.Stop()
	select {
	case <-done:
		cancel()
		// Answered in time: as if it ran inline (and no callback is sent).
		settle()
		return res, derr
	case <-wait.C:
	case <-ctx.Done():
		if plan.handover {
			// An inline call stops with its caller.
			cancel()
			<-done
			settle()
			return res, derr
		}
		// The caller gave up first (a client timeout, a script's
		// deadline): the call becomes a job all the same, so it can be
		// found, waited on and cancelled, within the job caps and limits.
	}
	// The caller's context may have ended: the job is stored and audited
	// on one that has not.
	actx, cancelAdopt := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancelAdopt()
	if plan.handover {
		limited, cancelLimit = context.WithTimeout(callCtx, g.jobs.MaxDuration())
	}
	job, err := g.jobs.Adopt(actx, g.jobRequest(actx, plan, c, ev), jobs.Adoption{
		StartedAt: started, Cancel: cancel, Context: limited, Done: done, Relay: relay,
		Outcome: func() jobs.Outcome {
			defer cancel()
			jev.Via = viaAsyncJob
			g.jobMetrics(started, res, derr, &jev)
			return jobOutcome(res, derr)
		},
	})
	if err != nil && plan.handover {
		// No job: the call was inline all along and goes on so.
		select {
		case <-done:
		case <-ctx.Done():
			cancel()
			<-done
		}
		cancel()
		settle()
		return res, derr
	}
	if err != nil {
		// No job (budget full, draining, a database error): the call is an
		// inline call again, with an inline call's limits. It stops when
		// its caller goes away, and at the per-call timeout counted from
		// its start.
		var limit <-chan time.Time
		if t := g.upstreamCallTimeout; t > 0 && !c.entry.noCallTimeout {
			timer := time.NewTimer(max(t-time.Since(started), 0))
			defer timer.Stop()
			limit = timer.C
		}
		timedOut := false
		select {
		case <-done:
		case <-ctx.Done():
			cancel()
			<-done
		case <-limit:
			timedOut = true
			cancel()
			<-done
		}
		cancel()
		settle()
		if timedOut && (derr != nil || res == nil || res.IsError) {
			log.Printf("upstream-timeout: tool=%s upstream=%s agent=%s elapsed=%s timeout=%s",
				c.entry.tool.Name, c.entry.upstream, c.agentID, time.Since(started).Round(time.Millisecond), g.upstreamCallTimeout)
			ev.Outcome, ev.ErrorClass = metrics.OutcomeError, "upstream"
			return outcomeUnknown(mcp.NewToolResultErrorf("tool failed: the call passed the %s per-call time limit and was stopped; it may have run", g.upstreamCallTimeout)), nil
		}
		return res, derr
	}
	ev.Outcome, ev.ErrorClass = metrics.OutcomeDeferred, "async_job"
	g.auditJobStarted(actx, c, job)
	if plan.handover {
		context.AfterFunc(limited, cancelCall)
		return g.jobEnvelope(job, g.handoverAfter), nil
	}
	return g.jobEnvelope(job, 0), nil
}

// mergeEvent copies the dispatch's metric fields of a call that ended
// inline onto the call's own event.
func mergeEvent(ev, jev *metrics.Event) {
	ev.Outcome, ev.ErrorClass, ev.UpstreamLatencyMs = jev.Outcome, jev.ErrorClass, jev.UpstreamLatencyMs
}

// auditJobStarted records that c became job.
func (g *Gateway) auditJobStarted(ctx context.Context, c jobCall, job *jobs.Job) {
	_ = g.audit.Write(ctx, audit.Event{
		EventType: eventJobStarted, AgentID: c.agentID, UpstreamName: c.entry.upstream, ToolName: c.entry.tool.Name,
		Reason: c.reason, ResultSummary: job.ID,
	})
}

// recheckJob is the admission check again, when a queued job starts: the
// caller's access, and the policy (a call the policy allowed must still be
// allowed; a granted call must not be denied now). Its server may have
// changed the tool while the job waited (a catalog refresh can add a
// protection or a call note), so the check, and the run, take the tool as it
// is in the catalog now: the entry returned. The refusal is "" when the
// check holds.
func (g *Gateway) recheckJob(ctx context.Context, c jobCall) (entry toolEntry, refusal string) {
	g.mu.RLock()
	entry, ok := g.tools[c.entry.tool.Name]
	g.mu.RUnlock()
	if !ok {
		g.auditRefusedCall(ctx, c.entry, c.args, audit.Event{
			EventType: audit.EventCallFailed, AgentID: c.agentID, Decision: "refused", Reason: c.reason,
			ResultSummary: "the tool left the catalog before the job started",
		})
		return c.entry, c.entry.tool.Name + " left the catalog before the job started; nothing ran"
	}
	c.entry = entry
	return entry, g.recheckAdmission(ctx, c)
}

// recheckAdmission is recheckJob's check of access and policy.
func (g *Gateway) recheckAdmission(ctx context.Context, c jobCall) string {
	if !g.allowsEntry(ctx, c.agentID, c.entry) {
		if ctx.Err() != nil {
			// Cancelled during the lookup, which then fails closed: not a
			// denial. The job reports the cancel.
			return ""
		}
		g.auditRefusedCall(ctx, c.entry, c.args, audit.Event{
			EventType: audit.EventCallDenied, AgentID: c.agentID, Decision: "deny", Reason: accessDeniedReason,
		})
		return "access to " + access.GroupOf(c.entry.upstream, c.entry.tool.Name) + " was removed before the job started; nothing ran"
	}
	d := g.decide(c.entry, c.agentID, c.intent, c.reason, c.args)
	switch {
	case d.Action == policy.ActionDeny:
		denied := audit.Event{EventType: audit.EventCallDenied, AgentID: c.agentID, Decision: string(d.Action), Reason: c.reason}
		denied.SetDecider(actor.Decider{Via: actor.ViaPolicy, Ref: d.RuleID})
		g.auditRefusedCall(ctx, c.entry, c.args, denied)
		return "denied by policy before the job started; nothing ran: " + d.Reason
	case d.Action != policy.ActionAllow && !c.grant:
		g.auditRefusedCall(ctx, c.entry, c.args, audit.Event{
			EventType: EventCallCoached, AgentID: c.agentID, Decision: "permission_required", Reason: c.reason,
		})
		return "the call needs approval now (the policy changed while the job waited); nothing ran: ask with inbox.request"
	}
	return ""
}

// errJobRefused is the Admit error of a job whose admission check
// answered the call itself (startJob returns that answer).
var errJobRefused = errors.New("the call was answered without a job")

// checkJobGrant checks the grant of a granted call that becomes a job,
// without using it up (the job redeems it when it runs), with the same
// answers redeemAndDispatch gives. nil when the grant would redeem.
func (g *Gateway) checkJobGrant(ctx context.Context, c jobCall, ev *metrics.Event) *mcp.CallToolResult {
	if c.agentID == "" {
		ev.Outcome = metrics.OutcomeDenied
		return mcp.NewToolResultError("grants only work with an enrolled agent token; this connection is anonymous")
	}
	if problems := g.ValidateScope(ctx, c.agentID, inbox.ToolRequest{Tool: c.entry.tool.Name, Operation: "write", Params: inbox.ParamsFromArgs(c.args)}); len(problems) > 0 {
		return mcp.NewToolResultError("call parameters no longer match the tool schema; permission was not consumed: " + problems[0].Message)
	}
	_, err := g.inbox.CheckGrant(ctx, c.grantToken, c.agentID, c.entry.tool.Name, c.args)
	if err == nil {
		return nil
	}
	var re *inbox.RedeemError
	if !errors.As(err, &re) {
		ev.Outcome = metrics.OutcomeError
		return mcp.NewToolResultErrorFromErr("grant check failed; nothing ran and no job was started", err)
	}
	g.auditRefusedCall(ctx, c.entry, c.args, audit.Event{
		EventType: audit.EventCallDenied, AgentID: c.agentID, Decision: "grant_invalid", Reason: c.reason,
	})
	ev.Outcome, ev.ErrorClass = metrics.OutcomeDenied, "grant_invalid"
	return grantInvalidResponse(c.entry, c.args, re)
}

// attachJobs wires the job service's audit log and the access guard that
// stops running jobs whose agent lost access (disabled, blocked, server
// access withdrawn).
func (g *Gateway) attachJobs(svc *jobs.Service) {
	svc.SetAuditor(jobAuditor{g: g})
	svc.SetGuard(func(ctx context.Context, agentID, upstream, tool string) bool {
		return g.scopeFor(ctx, agentID).AllowsTool(upstream, tool)
	})
}

// jobAuditor writes the job events the job service decides itself.
type jobAuditor struct{ g *Gateway }

func (a jobAuditor) JobEvent(ctx context.Context, eventType string, j jobs.Job, detail string) {
	_ = a.g.audit.Write(ctx, audit.Event{
		EventType: eventType, AgentID: j.AgentID, UpstreamName: j.Upstream, ToolName: j.Tool,
		Reason: j.Reason, ResultSummary: clipText(j.ID+": "+detail, 500),
	})
}

// jobStartError is the answer when a job could not be stored.
func jobStartError(entry toolEntry, err error) *mcp.CallToolResult {
	var ie *jobs.InputError
	switch {
	case errors.Is(err, jobs.ErrDraining):
		return restartingResult(entry.tool.Name, entry.tool.Name+" did not run and no job was started. Call it again in a few seconds.")
	case errors.Is(err, jobs.ErrTooManyActive):
		res := mcp.NewToolResultError(err.Error() + ". Nothing ran. List them with jobs.list(status=\"active\").")
		res.StructuredContent = map[string]any{"status": "job_budget_exceeded", "executed": false, "tool": entry.tool.Name}
		return res
	case errors.Is(err, jobs.ErrIdempotencyKeyReused):
		return mcp.NewToolResultError("this Idempotency-Key was used for another tool or other arguments; nothing ran; use a new key")
	case errors.As(err, &ie):
		return mcp.NewToolResultErrorf("%s; nothing ran", ie.Error())
	}
	return mcp.NewToolResultErrorFromErr("could not start the job; nothing ran", err)
}

// jobOutcome turns a dispatch answer into the job's outcome.
func jobOutcome(res *mcp.CallToolResult, err error) jobs.Outcome {
	if res == nil && err == nil {
		err = errors.New("the tool returned no result")
	}
	env := encodeJobResult(res)
	switch {
	case err != nil:
		return jobs.Outcome{Status: jobs.StatusOutcomeUnknown, Envelope: env, IsError: true,
			Error: "the call may or may not have run: " + clipText(err.Error(), 500)}
	case metaTrue(res, codemode.OutcomeUnknownMarker), res.IsError && resultOutcomeUnknown(res):
		return jobs.Outcome{Status: jobs.StatusOutcomeUnknown, Envelope: env, IsError: true,
			Error: "the call may or may not have run: " + clipText(summariseResult(res), 500)}
	case res.IsError:
		return jobs.Outcome{Status: jobs.StatusFailed, Envelope: env, IsError: true, Error: clipText(summariseResult(res), 500),
			NothingRan: resultNothingRan(res)}
	}
	return jobs.Outcome{Status: jobs.StatusSucceeded, Envelope: env}
}

// Result metadata keys of executeToolCode (codeModeResult): the call
// ledger, the run's status, and how many calls reached the gateway.
const (
	codeModeCallsMeta  = "toolyard.calls"
	codeModeStatusMeta = "toolyard.status"
	codeModeSentMeta   = "toolyard.sent_calls"
)

// refusalStatuses are toolyard's own answers to a call it did not run
// (structured status, with executed: false). Only these prove nothing ran:
// an upstream's structured content can say anything.
var refusalStatuses = map[string]bool{
	"permission_required":           true,
	"grant_invalid":                 true,
	"server_restarting":             true,
	"job_budget_exceeded":           true,
	"agent_pending_budget_exceeded": true,
	statusNoCallNote:                true,
	statusNotByAPerson:              true,
}

// resultOutcomeUnknown reports whether an error result says its work may
// or may not have run: structured content with status outcome_unknown, a
// code-mode run whose status is outcome_unknown (interrupted after it made
// a call), or a call ledger with such a call.
func resultOutcomeUnknown(res *mcp.CallToolResult) bool {
	if m, ok := res.StructuredContent.(map[string]any); ok && m["status"] == jobs.StatusOutcomeUnknown {
		return true
	}
	if res.Meta == nil {
		return false
	}
	if res.Meta.AdditionalFields[codeModeStatusMeta] == codemode.StatusOutcomeUnknown {
		return true
	}
	switch calls := res.Meta.AdditionalFields[codeModeCallsMeta].(type) {
	case []codemode.LedgerEntry:
		for _, c := range calls {
			if c.Status == codemode.StatusOutcomeUnknown {
				return true
			}
		}
	case []any:
		for _, c := range calls {
			if m, ok := c.(map[string]any); ok && m["status"] == codemode.StatusOutcomeUnknown {
				return true
			}
		}
	}
	return false
}

// resultNothingRan reports whether an error result proves nothing ran:
// one of toolyard's own refusals (refusalStatuses, executed: false), or a
// code-mode run that sent no call to the gateway (a script changes
// nothing else; a call the script asked for and toolyard refused before
// sending is in the ledger but not in the sent count).
func resultNothingRan(res *mcp.CallToolResult) bool {
	if m, ok := res.StructuredContent.(map[string]any); ok && m["executed"] == false {
		if st, _ := m["status"].(string); refusalStatuses[st] {
			return true
		}
	}
	if res.Meta == nil {
		return false
	}
	switch n := res.Meta.AdditionalFields[codeModeSentMeta].(type) {
	case int:
		return n == 0
	case float64:
		return n == 0
	case json.Number:
		return n.String() == "0"
	}
	return false
}

// encodeJobResult stores the whole tool result (text, images, structured
// content, metadata), with connect links taken out: the row is read back
// later and by the agent's owner.
func encodeJobResult(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	raw, err := json.Marshal(res)
	if err != nil {
		raw, _ = json.Marshal(mcp.NewToolResultError("the tool result could not be encoded: " + err.Error()))
	}
	return audit.RedactConnectLinks(string(raw))
}

// decodeJobResult is encodeJobResult's inverse.
func decodeJobResult(env string) (*mcp.CallToolResult, error) {
	if env == "" {
		return nil, nil
	}
	var res mcp.CallToolResult
	if err := json.Unmarshal([]byte(env), &res); err != nil {
		return nil, err
	}
	return &res, nil
}

func metaTrue(res *mcp.CallToolResult, key string) bool {
	if res == nil || res.Meta == nil {
		return false
	}
	v, ok := res.Meta.AdditionalFields[key].(bool)
	return ok && v
}

func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}

// paramsHash is the sha256 of the canonical JSON of a call's arguments
// (keys sorted, numbers as float64), so an Idempotency-Key replay can
// tell the same call from another one. The arguments are never stored.
func paramsHash(args map[string]any) string {
	raw, err := json.Marshal(args)
	if err == nil {
		var v any
		if err = json.Unmarshal(raw, &v); err == nil {
			raw, err = json.Marshal(v)
		}
	}
	if err != nil {
		raw = []byte(fmt.Sprintf("unencodable:%v", args))
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// The reasons the calls a job's envelope gives carry, so that an agent can
// make each of them as it is.
const (
	waitReason   = "Wait for the result of the call that became this job."
	checkReason  = "Check whether the call that became this job has ended."
	cancelReason = "The result of the call that became this job is no longer needed."
)

// jobEnvelope is the answer to a call that became a job: the job id and
// how to get the result, as structured content and as text (a client shows
// its model one or the other, so each is complete). handover is how long an
// ordinary call ran before it was handed over, 0 for an async tool's.
func (g *Gateway) jobEnvelope(job *jobs.Job, handover time.Duration) *mcp.CallToolResult {
	message := "The call runs as an async job. Do not call the tool again for the same work: wait for this job, or end your turn and read it later."
	head := fmt.Sprintf("%s runs as an async job.", job.Tool)
	if handover > 0 {
		message = fmt.Sprintf("The call is still running after %s. It goes on, and toolyard keeps its result for this job_id, so nothing is lost. "+
			"Do not call the tool again for the same work: make next_call, and make it again while the status is running.", handover)
		head = fmt.Sprintf("%s is still running after %s. It goes on as a job, and toolyard keeps its result: nothing is lost.", job.Tool, handover)
	}
	execute := g.mcpToolName(MetaExecuteTool)
	body := map[string]any{
		"job_id": job.ID,
		"status": job.Status,
		"tool":   job.Tool,
		"poll":   MetaJobsStatus,
		"wait":   MetaJobsWait,
		"result": MetaJobsResult,
		"cancel": MetaJobsCancel,
		// The whole call, for an agent that sees only the six tools.
		"next_call": map[string]any{
			"tool": execute,
			"arguments": map[string]any{
				"tool": MetaJobsWait, "arguments": map[string]any{"job_id": job.ID, "timeout_seconds": jobWaitDefaultSeconds}, "_reason": waitReason,
			},
		},
		"next_steps_for_agent": map[string]any{
			"wait_for_result": map[string]any{
				"tool": MetaJobsWait, "args": map[string]any{"job_id": job.ID, "timeout_seconds": jobWaitDefaultSeconds, "_reason": waitReason},
				"hint": fmt.Sprintf("blocks up to %d seconds and returns the result as soon as the job ends; call it again while status is queued or running", jobWaitDefaultSeconds),
			},
			"check_status": map[string]any{
				"tool": MetaJobsStatus, "args": map[string]any{"job_id": job.ID, "_reason": checkReason},
				"hint": "does not block; carries the result once the job ended",
			},
			"cancel_if_no_longer_needed": map[string]any{
				"tool": MetaJobsCancel, "args": map[string]any{"job_id": job.ID, "_reason": cancelReason},
			},
		},
		"message": message,
	}
	if job.CallbackRef != "" {
		body["callback_ref"] = job.CallbackRef
		body["callback"] = "toolyard sends a job.completed or job.failed event to this receiver when the job ends, if its events list asks for job events (job.*)"
	}
	text := fmt.Sprintf("%s\njob_id: %s (status %s)\n"+
		"Get the result: %s(tool=%q, arguments={\"job_id\": %q, \"timeout_seconds\": %d}) blocks until it ends (up to %d s; call it again while the job runs); "+
		"jobs.status does not block. Do not call %s again for the same work.",
		head, job.ID, job.Status, execute, MetaJobsWait, job.ID, jobWaitDefaultSeconds, jobWaitDefaultSeconds, job.Tool)
	res := mcp.NewToolResultText(text)
	res.StructuredContent = body
	res.Meta = &mcp.Meta{AdditionalFields: map[string]any{"toolyard.job": true, "toolyard.job_id": job.ID}}
	return res
}

// ---- visibility ---------------------------------------------------------

// jobVisible reports whether the ctx caller may read or cancel j: the
// agent that started it, or a dashboard caller who owns that agent (an
// admin: any), and whose CURRENT scope still reaches the job's tool. A job
// keeps its arguments and result; a caller who lost the tool since (a
// grant withdrawn, a member who became a guest with a narrower invite)
// must not read them back. As in approvalVisible this holds for every
// caller, and a caller who still has the tool sees no change. A mismatch
// answers exactly like an unknown id.
func (g *Gateway) jobVisible(ctx context.Context, j *jobs.Job) bool {
	if j == nil {
		return false
	}
	caller := agentIDFromContext(ctx)
	sc := g.scopeFor(ctx, caller)
	if !sc.AllowsTool(j.Upstream, j.Tool) {
		return false
	}
	if j.AgentID == caller {
		return true
	}
	if uid, ok := strings.CutPrefix(caller, "dashboard:"); ok && uid != "" {
		return j.OwnerUserID == uid || sc.All
	}
	return false
}

// visibleJob returns job id when the ctx caller may see it. Only
// jobs.ErrNotFound means unknown (or another caller's): any other error is
// a failed read, and the job may well exist.
func (g *Gateway) visibleJob(ctx context.Context, id string) (*jobs.Job, error) {
	j, err := g.jobs.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !g.jobVisible(ctx, j) {
		if err := ctx.Err(); err != nil {
			return nil, err // the scope lookup failed closed
		}
		return nil, jobs.ErrNotFound
	}
	return j, nil
}

// jobReadFailed answers a jobs.* call whose read of the job state failed
// (a database error, a restart): a retryable error, never "unknown", so the
// caller does not take a live job for a missing one and call its tool
// again.
func jobReadFailed(err error) *mcp.CallToolResult {
	res := mcp.NewToolResultError("could not read the job state (" + clipText(err.Error(), 200) +
		"). The job is not affected and may still be running: call again in a few seconds; do not start the work again.")
	res.StructuredContent = map[string]any{"status": "unavailable", "retryable": true}
	return res
}

// ---- snapshots ----------------------------------------------------------

func msTime(ms int64) string { return time.UnixMilli(ms).UTC().Format(time.RFC3339) }

// jobSnapshot is the JSON shape of one job in the jobs.* answers. With
// withResult a final job's result rides along when it is small.
func (g *Gateway) jobSnapshot(ctx context.Context, j *jobs.Job, withResult bool) map[string]any {
	out := map[string]any{
		"job_id":      j.ID,
		"status":      j.Status,
		"final":       j.Final(),
		"tool":        j.Tool,
		"upstream":    j.Upstream,
		"agent_id":    j.AgentID,
		"reason":      j.Reason,
		"via":         j.Via,
		"created_at":  msTime(j.CreatedAt),
		"updated_at":  msTime(j.UpdatedAt),
		"age_seconds": int((time.Now().UnixMilli() - j.CreatedAt) / 1000),
	}
	if j.StartedAt > 0 {
		out["started_at"] = msTime(j.StartedAt)
	}
	if j.FinishedAt > 0 {
		out["finished_at"] = msTime(j.FinishedAt)
		if j.StartedAt > 0 {
			out["duration_ms"] = j.FinishedAt - j.StartedAt
		}
	}
	if j.Progress != nil {
		p := map[string]any{"progress": j.Progress.Progress, "at": msTime(j.Progress.At)}
		if j.Progress.Total != nil {
			p["total"] = *j.Progress.Total
		}
		if j.Progress.Message != "" {
			p["message"] = j.Progress.Message
		}
		out["progress"] = p
	}
	if j.Error != "" {
		out["error"] = j.Error
	}
	if j.CallbackRef != "" {
		out["callback_ref"] = j.CallbackRef
	}
	if j.CallbackError != "" {
		out["callback_error"] = j.CallbackError
	}
	if j.CancelRequested && !j.Final() {
		out["cancel_requested"] = true
	}
	switch j.Status {
	case jobs.StatusQueued, jobs.StatusRunning:
		out["how_to_proceed"] = "Still going. Block on it with jobs.wait (up to 60 s; 45 by default), or end your turn and check jobs.status later. Do not call the tool again."
	case jobs.StatusSucceeded:
		out["how_to_proceed"] = "Done. result is exactly what the tool returned."
	case jobs.StatusFailed:
		out["how_to_proceed"] = "The tool answered with an error (result) or the job never started (error). Read it before you call the tool again."
	case jobs.StatusCancelled:
		out["how_to_proceed"] = "Cancelled. If it was running, a write may already have taken effect: check the target before you call the tool again."
		out["may_have_run"] = j.MayHaveRun()
	case jobs.StatusOutcomeUnknown:
		out["how_to_proceed"] = "The outcome is unknown: the call may or may not have run. Inspect the target's own state. Do not repeat a write blindly."
		out["may_have_run"] = true
	}
	if j.Final() {
		out["result_available"] = j.HasResult()
		if j.HasResult() {
			out["result_bytes"] = j.ResultBytes
		}
		if withResult && j.HasResult() {
			if j.ResultBytes > jobSnapshotResultLimit {
				out["result_omitted"] = "the result is large; read it with jobs.result"
			} else if res, err := g.jobResult(ctx, j); err != nil {
				out["result_error"] = err.Error()
			} else if res != nil {
				out["result"] = map[string]any{
					"is_error":           res.IsError,
					"content":            res.Content,
					"structured_content": res.StructuredContent,
				}
			}
		}
	}
	return out
}

// jobResult reads and decodes a final job's tool result (nil when it kept
// none).
func (g *Gateway) jobResult(ctx context.Context, j *jobs.Job) (*mcp.CallToolResult, error) {
	env, err := g.jobs.Result(ctx, j)
	if err != nil {
		return nil, err
	}
	return decodeJobResult(env)
}

// JobResult is jobResult for the REST route.
func (g *Gateway) JobResult(ctx context.Context, j *jobs.Job) (*mcp.CallToolResult, error) {
	return g.jobResult(ctx, j)
}

// ---- tools --------------------------------------------------------------

// jobsTools returns the jobs.* entries, or none when async tools are off.
func (g *Gateway) jobsTools() []toolEntry {
	if g.jobs == nil {
		return nil
	}
	allow := policy.ActionAllow
	entry := func(name, desc string, props map[string]any, required []string, h directHandler) toolEntry {
		return toolEntry{
			tool: mcp.Tool{
				Name:        name,
				Description: descriptionBanner + desc,
				InputSchema: mcp.ToolInputSchema{Type: "object", Required: append([]string{ReasonField}, required...), Properties: addMetaProps(props)},
			},
			upstream: jobsUpstream, originalName: strings.TrimPrefix(name, "jobs."), reasonField: ReasonField,
			handle: h, forcedAction: &allow,
		}
	}
	jobID := map[string]any{"type": "string", "description": "The job_id a call returned (job_…)."}
	return []toolEntry{
		entry(MetaJobsStatus,
			"Status of one async job you started: queued, running, succeeded, failed, cancelled or outcome_unknown, its last progress, and its result once it ended (when small). Non-blocking. A tool the administrator marked async answers with a job_id instead of its result; read the result here, with jobs.wait or with jobs.result. Never call the tool again for the same work.",
			map[string]any{"job_id": jobID}, []string{"job_id"}, g.handleJobsStatus()),
		entry(MetaJobsResult,
			"The result of an async job that ended, exactly as the tool returned it (content, structured content, isError). While the job is still queued or running it answers with the job's status instead; use jobs.wait to block until it ends.",
			map[string]any{"job_id": jobID}, []string{"job_id"}, g.handleJobsResult()),
		entry(MetaJobsWait,
			"Block until async jobs end, up to timeout_seconds (45 by default, at most 60), then return their status and results. Pass job_id for one job or job_ids (up to 32) for several; mode all (default) waits for every job, any for the first. Call it again while a job is still running. A job also keeps running if you stop waiting.",
			map[string]any{
				"job_id":          jobID,
				"job_ids":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "maxItems": 32, "description": "Several job ids to wait on."},
				"mode":            map[string]any{"type": "string", "enum": []string{"all", "any"}, "description": "all (default): return when every job ended. any: return when one ended."},
				"timeout_seconds": map[string]any{"type": "integer", "minimum": 1, "maximum": jobWaitMaxSeconds, "description": "How long to wait. Default 45, maximum 60; many clients stop waiting at 60."},
			}, nil, g.handleJobsWait()),
		entry(MetaJobsCancel,
			"Cancel one of your async jobs. A queued job is cancelled before it starts (nothing ran). A running job's upstream call is interrupted, but a write may already have taken effect: check the target before you call the tool again. Cancelling a job that already ended changes nothing.",
			map[string]any{"job_id": jobID}, []string{"job_id"}, g.handleJobsCancel()),
		entry(MetaJobsList,
			"List your async jobs, newest first: status filter (queued, running, succeeded, failed, cancelled, outcome_unknown, or active for queued and running) and limit (default 20, max 100). Results are not included; read them with jobs.status or jobs.result.",
			map[string]any{
				"status":   map[string]any{"type": "string", "enum": []string{"active", jobs.StatusQueued, jobs.StatusRunning, jobs.StatusSucceeded, jobs.StatusFailed, jobs.StatusCancelled, jobs.StatusOutcomeUnknown}},
				"limit":    map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
				"agent_id": map[string]any{"type": "string", "description": "Owners and admins only (dashboard callers): one agent's jobs."},
			}, nil, g.handleJobsList()),
		entry(MetaJobsStart,
			"Run any tool you may call as an async job and get its job_id at once: the call goes through the same access, policy and approval rules as a direct call (a call that needs permission answers as it always does and starts no job). Use it for slow tools, or from code mode to start work and wait for it with jobs.wait. Called inside a job (a script that itself runs as a job), the call runs inline there and its result is the tool's own. callback_ref (optional) names a receiver for a job.completed or job.failed callback.",
			map[string]any{
				"tool":         map[string]any{"type": "string", "description": "Catalog name of the tool (as tools.search shows it)."},
				"arguments":    map[string]any{"type": "object", "description": "The tool's arguments. _reason on this call is used when they carry none."},
				"callback_ref": map[string]any{"type": "string", "description": "Optional opaque receiver reference for the job's callback."},
			}, []string{"tool"}, g.handleJobsStart()),
	}
}

func (g *Gateway) handleJobsStatus() directHandler {
	return func(ctx context.Context, args map[string]any) (*mcp.CallToolResult, error) {
		id := strings.TrimSpace(stringArg(args, "job_id"))
		if id == "" {
			return mcp.NewToolResultError("job_id is required"), nil
		}
		j, err := g.visibleJob(ctx, id)
		if errors.Is(err, jobs.ErrNotFound) {
			return mcp.NewToolResultError("unknown job_id"), nil
		}
		if err != nil {
			return mcp.NewToolResultErrorFromErr("read job", err), nil
		}
		return jsonResultMap(g.jobSnapshot(ctx, j, true))
	}
}

func (g *Gateway) handleJobsResult() directHandler {
	return func(ctx context.Context, args map[string]any) (*mcp.CallToolResult, error) {
		id := strings.TrimSpace(stringArg(args, "job_id"))
		if id == "" {
			return mcp.NewToolResultError("job_id is required"), nil
		}
		j, err := g.visibleJob(ctx, id)
		if errors.Is(err, jobs.ErrNotFound) {
			return mcp.NewToolResultError("unknown job_id"), nil
		}
		if err != nil {
			return mcp.NewToolResultErrorFromErr("read job", err), nil
		}
		return g.finalJobAnswer(ctx, j)
	}
}

// finalJobAnswer is jobs.result's answer: the tool's own result for a job
// that ended with one, else the snapshot.
func (g *Gateway) finalJobAnswer(ctx context.Context, j *jobs.Job) (*mcp.CallToolResult, error) {
	if !j.Final() || !j.HasResult() {
		snap := g.jobSnapshot(ctx, j, false)
		res, err := jsonResultMap(snap)
		if res != nil && j.Final() && j.Status != jobs.StatusSucceeded {
			res.IsError = true
		}
		return res, err
	}
	res, err := g.jobResult(ctx, j)
	if err != nil {
		return mcp.NewToolResultErrorFromErr("read job result", err), nil
	}
	if res == nil {
		res = mcp.NewToolResultText("(the tool returned no content)")
	}
	if res.Meta == nil {
		res.Meta = &mcp.Meta{}
	}
	if res.Meta.AdditionalFields == nil {
		res.Meta.AdditionalFields = map[string]any{}
	}
	res.Meta.AdditionalFields["toolyard.job"] = map[string]any{"job_id": j.ID, "status": j.Status}
	return res, nil
}

func (g *Gateway) handleJobsWait() directHandler {
	return func(ctx context.Context, args map[string]any) (*mcp.CallToolResult, error) {
		var ids []string
		if id := strings.TrimSpace(stringArg(args, "job_id")); id != "" {
			ids = append(ids, id)
		}
		if raw, ok := args["job_ids"].([]any); ok {
			for _, v := range raw {
				s, _ := v.(string)
				if s = strings.TrimSpace(s); s == "" {
					return mcp.NewToolResultError("job_ids contains an empty id"), nil
				}
				ids = append(ids, s)
			}
		}
		if len(ids) == 0 {
			return mcp.NewToolResultError("job_id or job_ids is required"), nil
		}
		if len(ids) > 32 {
			return mcp.NewToolResultError("at most 32 jobs per wait"), nil
		}
		mode := "all"
		if m := stringArg(args, "mode"); m != "" {
			if m != "all" && m != "any" {
				return mcp.NewToolResultError(`mode must be "all" or "any"`), nil
			}
			mode = m
		}
		timeout := jobWaitDefaultSeconds
		if n, ok := asInt(args["timeout_seconds"]); ok && n > 0 {
			timeout = min(n, jobWaitMaxSeconds)
		}
		timeout = clampToDeadline(ctx, timeout)
		// Only the caller's own jobs are waited on; another agent's id
		// reads as unknown. Any other failed read is not "unknown": the
		// answer is a retryable error.
		var visible []string
		pending := false
		for _, id := range ids {
			j, err := g.visibleJob(ctx, id)
			switch {
			case err == nil:
				visible = append(visible, id)
				pending = pending || !j.Final()
			case !errors.Is(err, jobs.ErrNotFound):
				return jobReadFailed(err), nil
			}
		}
		// Only a wait that will block takes one of the agent's wait slots.
		if pending {
			done, err := g.jobs.BeginWait(agentIDFromContext(ctx))
			if err != nil {
				return mcp.NewToolResultError(err.Error() + ": jobs.status(job_id=...) answers at once"), nil
			}
			defer done()
		}
		wctx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			select {
			case <-g.drainReleaseCh():
				cancel()
			case <-wctx.Done():
			}
		}()
		got := map[string]*jobs.Job{}
		timedOut := false
		if len(visible) > 0 {
			// On a cancel (a restart releases waiters, a script's deadline)
			// WaitFor answers the rows it last read, so a live job never
			// reads as unknown; a nil row is a job purged meanwhile.
			list, to, err := g.jobs.WaitFor(wctx, visible, mode == "any", time.Duration(timeout)*time.Second)
			if err != nil {
				return jobReadFailed(err), nil
			}
			timedOut = to
			// Visibility is checked again on the rows the wait returns:
			// the caller's access may have ended while it waited, and a
			// snapshot carries the result. A job no longer visible reads
			// as unknown, as before the wait.
			for i, j := range list {
				if j == nil {
					continue
				}
				if g.jobVisible(ctx, j) {
					got[visible[i]] = j
					continue
				}
				// A cancelled caller makes the scope lookup fail closed:
				// that is not "unknown" (which could make the caller
				// start the work again), so answer retryable, as
				// visibleJob does; the result stays hidden.
				if err := ctx.Err(); err != nil {
					return jobReadFailed(err), nil
				}
			}
		}
		snaps := make([]map[string]any, 0, len(ids))
		allFinal, anyFinal := true, false
		for _, id := range ids {
			j, ok := got[id]
			if !ok {
				snaps = append(snaps, map[string]any{"job_id": id, "status": "unknown", "final": true})
				anyFinal = true
				continue
			}
			if j.Final() {
				anyFinal = true
			} else {
				allFinal = false
			}
			snaps = append(snaps, g.jobSnapshot(ctx, j, true))
		}
		if len(ids) == 1 && stringArg(args, "job_id") != "" && args["job_ids"] == nil {
			snap := snaps[0]
			if snap["status"] == "unknown" {
				return mcp.NewToolResultError("unknown job_id"), nil
			}
			snap["timed_out"] = timedOut && !allFinal
			return jsonResultMap(snap)
		}
		return jsonResultMap(map[string]any{
			"count": len(snaps), "mode": mode, "all_final": allFinal, "any_final": anyFinal,
			"timed_out": timedOut && !((mode == "all" && allFinal) || (mode == "any" && anyFinal)),
			"results":   snaps,
		})
	}
}

func (g *Gateway) handleJobsCancel() directHandler {
	return func(ctx context.Context, args map[string]any) (*mcp.CallToolResult, error) {
		id := strings.TrimSpace(stringArg(args, "job_id"))
		if id == "" {
			return mcp.NewToolResultError("job_id is required"), nil
		}
		if _, err := g.visibleJob(ctx, id); err != nil {
			if errors.Is(err, jobs.ErrNotFound) {
				return mcp.NewToolResultError("unknown job_id"), nil
			}
			return mcp.NewToolResultErrorFromErr("read job", err), nil
		}
		j, cancelled, err := g.CancelJob(ctx, id)
		if err != nil {
			return mcp.NewToolResultErrorFromErr("cancel job", err), nil
		}
		snap := g.jobSnapshot(ctx, j, false)
		snap["cancel_accepted"] = cancelled
		switch {
		case !cancelled:
			snap["message"] = "The job had already ended; nothing changed."
		case j.Status == jobs.StatusRunning:
			snap["message"] = "Cancel requested: the upstream call is being interrupted. A write may already have taken effect; check the target before you call the tool again. jobs.wait shows the final status."
		}
		return jsonResultMap(snap)
	}
}

// CancelJob cancels job id and records it in the audit log. The caller
// checked that the job is the ctx caller's.
func (g *Gateway) CancelJob(ctx context.Context, id string) (*jobs.Job, bool, error) {
	j, cancelled, err := g.jobs.Cancel(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if cancelled {
		_ = g.audit.Write(ctx, audit.Event{
			EventType: eventJobCancelled, AgentID: agentIDFromContext(ctx), UpstreamName: j.Upstream, ToolName: j.Tool,
			ResultSummary: j.ID + " (" + j.Status + ")",
		})
	}
	return j, cancelled, nil
}

func (g *Gateway) handleJobsList() directHandler {
	return func(ctx context.Context, args map[string]any) (*mcp.CallToolResult, error) {
		limit := 20
		if n, ok := asInt(args["limit"]); ok && n > 0 {
			limit = min(n, 100)
		}
		f, err := g.jobFilter(ctx, stringArg(args, "agent_id"))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		f.Status, f.Limit = strings.TrimSpace(stringArg(args, "status")), limit
		// Only jobs the caller may still see (jobVisible: its current
		// scope reaches the job's tool) are listed; ListFiltered reads on
		// past the hidden ones so the page is still full.
		list, _, err := g.jobs.ListFiltered(ctx, f, func(j *jobs.Job) bool { return g.jobVisible(ctx, j) })
		if err != nil {
			return mcp.NewToolResultErrorFromErr("list jobs", err), nil
		}
		snaps := make([]map[string]any, 0, len(list))
		for _, j := range list {
			snaps = append(snaps, g.jobSnapshot(ctx, j, false))
		}
		return jsonResultMap(map[string]any{"count": len(snaps), "jobs": snaps})
	}
}

// jobFilter scopes jobs.list to the ctx caller: an agent lists its own
// jobs; a dashboard caller its agents' (an admin: everyone's), optionally
// one agent's.
func (g *Gateway) jobFilter(ctx context.Context, agent string) (jobs.Filter, error) {
	caller := agentIDFromContext(ctx)
	agent = strings.TrimSpace(agent)
	if uid, ok := strings.CutPrefix(caller, "dashboard:"); ok && uid != "" {
		f := jobs.Filter{AgentID: agent}
		if g.scopeFor(ctx, caller).All {
			f.All = true
		} else {
			f.OwnerUserID = uid
		}
		return f, nil
	}
	if caller == "" {
		return jobs.Filter{}, errors.New("only authenticated agents can list their jobs")
	}
	if agent != "" && agent != caller {
		return jobs.Filter{}, errors.New("agent_id is for owners and admins; an agent lists only its own jobs")
	}
	return jobs.Filter{AgentID: caller}, nil
}

func (g *Gateway) handleJobsStart() directHandler {
	return func(ctx context.Context, args map[string]any) (*mcp.CallToolResult, error) {
		target := strings.TrimSpace(stringArg(args, "tool"))
		if target == "" {
			return mcp.NewToolResultError("tool is required"), nil
		}
		// A published name (jobs_status) is checked as its canonical
		// name, so the guards below hold for either name; answers and
		// RouteCall keep the name as supplied.
		resolved := g.resolveToolName(target)
		if strings.HasPrefix(resolved, jobsUpstream+".") {
			return mcp.NewToolResultErrorf("%s cannot run as a job", target), nil
		}
		// Code mode cannot nest, however a script reaches it (routeEntry
		// refuses it at any depth too; this answers early).
		if r, ok := actor.RaiserFrom(ctx); ok && (r.Via == codemode.Via || isWithinCodeMode(ctx)) && resolved == CodeModeExecuteToolCode {
			return mcp.NewToolResultErrorf("%s cannot be called from code mode: call the tools you need directly in the script", target), nil
		}
		ref := strings.TrimSpace(stringArg(args, "callback_ref"))
		if ref == "" {
			// jobs.start's own _callback_ref (the reserved argument every
			// tool takes) names the job's receiver too.
			ref = callbackRefFrom(ctx)
		}
		if err := jobs.CheckCallbackRef(ref); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		inner := map[string]any{}
		if a, ok := args["arguments"].(map[string]any); ok {
			for k, v := range a {
				inner[k] = v
			}
		}
		if _, ok := inner[ReasonField]; !ok {
			inner[ReasonField] = callReasonFromContext(ctx)
		}
		if ref != "" {
			inner[callbackRefArg] = ref
		}
		req := &asyncRequest{via: jobViaStart}
		return g.RouteCall(withAsyncRequest(ctx, req), MetaJobsStart, target, inner)
	}
}

// StartJob runs one call as a job for POST /v1/jobs: the full pipeline
// (access, drain, policy, approval or grant, identity forwarding, audit)
// under via "rest". job is nil when the call was answered without
// starting one (unknown tool, refused, held for approval); res is then
// that answer. err is the job service's refusal (an Idempotency-Key used
// for another call, too many active jobs, bad input), when that was why.
func (g *Gateway) StartJob(ctx context.Context, agentID, tool string, args map[string]any, reason, callbackRef, idempotencyKey string) (*jobs.Job, *mcp.CallToolResult, error) {
	if g.jobs == nil {
		return nil, nil, errors.New("async jobs are not enabled on this server")
	}
	ctx = WithAgentID(ctx, agentID)
	call := make(map[string]any, len(args)+2)
	for k, v := range args {
		call[k] = v
	}
	call[ReasonField] = reason
	if callbackRef != "" {
		call[callbackRefArg] = callbackRef
	} else {
		delete(call, callbackRefArg)
	}
	req := &asyncRequest{via: jobViaREST, idempotencyKey: idempotencyKey}
	res, err := g.RouteCall(withAsyncRequest(ctx, req), jobViaREST, tool, call)
	if err != nil {
		return nil, res, err
	}
	job, jerr := req.result()
	return job, res, jerr
}

// VisibleJob returns job id when the ctx caller may see it, for the REST
// route.
func (g *Gateway) VisibleJob(ctx context.Context, id string) (*jobs.Job, error) {
	if g.jobs == nil {
		return nil, jobs.ErrNotFound
	}
	return g.visibleJob(ctx, id)
}

// JobFilter is jobFilter for the REST route.
func (g *Gateway) JobFilter(ctx context.Context, agent string) (jobs.Filter, error) {
	return g.jobFilter(ctx, agent)
}

// ---- servers.list -------------------------------------------------------

// annotateAsync fills each server's async setting for servers.list.
func (g *Gateway) annotateAsync(rows []ServerInfo) {
	for i := range rows {
		rows[i].Async = g.asyncSettingOf(rows[i].Name)
	}
}

// ---- upstream progress --------------------------------------------------

// progressSinkKey carries a job's progress recorder to its dispatch.
type progressSinkKey struct{}

func withProgressSink(ctx context.Context, fn jobs.ProgressFunc) context.Context {
	return context.WithValue(ctx, progressSinkKey{}, fn)
}

// progressRoutes maps the progress token of each in-flight upstream call
// made by a job to that job's recorder.
var progressRoutes sync.Map // string -> jobs.ProgressFunc

// upstreamProgressMeta returns the _meta for an upstream tools/call made
// inside a job: a fresh progress token routed to the job, and the func
// that forgets it once the call ends. nil outside a job.
func upstreamProgressMeta(ctx context.Context) (*mcp.Meta, func()) {
	fn, ok := ctx.Value(progressSinkKey{}).(jobs.ProgressFunc)
	if !ok || fn == nil {
		return nil, func() {}
	}
	var b [12]byte
	_, _ = rand.Read(b[:])
	token := "tyjob-" + hex.EncodeToString(b[:])
	progressRoutes.Store(token, fn)
	return &mcp.Meta{ProgressToken: token}, func() { progressRoutes.Delete(token) }
}

// routeUpstreamProgress hands an upstream's notifications/progress to the
// job whose call carries its token. Installed on every upstream client.
func routeUpstreamProgress(n mcp.JSONRPCNotification) {
	if n.Method != string(mcp.MethodNotificationProgress) {
		return
	}
	p := n.Params.AdditionalFields
	if p == nil {
		return
	}
	token := fmt.Sprint(p["progressToken"])
	v, ok := progressRoutes.Load(token)
	if !ok {
		return
	}
	fn, _ := v.(jobs.ProgressFunc)
	if fn == nil {
		return
	}
	progress, ok := numericArgument(p["progress"])
	if !ok {
		return
	}
	var total *float64
	if t, ok := numericArgument(p["total"]); ok && t > 0 {
		total = &t
	}
	msg, _ := p["message"].(string)
	fn(progress, total, msg)
}
