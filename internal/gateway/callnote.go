package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/tusharbhardwaj/toolyard/internal/actor"
	"github.com/tusharbhardwaj/toolyard/internal/approval"
	"github.com/tusharbhardwaj/toolyard/internal/audit"
	"github.com/tusharbhardwaj/toolyard/internal/callnote"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/metrics"
	"github.com/tusharbhardwaj/toolyard/internal/policy"
)

// Call notes and protected tools. An upstream asks for both itself, with
// _meta keys on its tool definitions (docs/guidelines/call-notes.md):
//
//   - CallNoteMeta: true. Every tools/call of this tool must carry a call
//     note (internal/callnote), a short signed statement of who is behind
//     the call. A call for which no note can be made is refused.
//   - ProtectMeta: "ask" or "human". The tool also carries a note, and it
//     never runs because of a server-wide rule, a default, or a learned
//     auto-approval rule (policy.EvalProtected).
//
// Both only ever restrict, so an upstream can gain nothing with them.
const (
	CallNoteMeta = "toolyard/callNote"
	ProtectMeta  = "toolyard/protect"
)

// CallNoter makes the signed note for one call: *callnote.Service.
type CallNoter interface {
	Make(ctx context.Context, c callnote.Call) (string, error)
}

// callNoteMarks reads both keys from an upstream's tool definition. An
// absent or null key marks nothing. Any other value restricts: a callNote
// that is not false asks for a note, and a protect value toolyard does not
// know counts as "human".
func callNoteMarks(t mcp.Tool) (note bool, protect policy.Protection) {
	if t.Meta == nil {
		return false, policy.ProtectNone
	}
	if v, ok := t.Meta.AdditionalFields[CallNoteMeta]; ok && v != nil {
		on, isBool := v.(bool)
		note = !isBool || on
	}
	if v, ok := t.Meta.AdditionalFields[ProtectMeta]; ok && v != nil {
		s, _ := v.(string)
		protect = policy.ParseProtection(s)
		note = true
	}
	return note, protect
}

type (
	callNoteKey      struct{}
	callNoteMakerKey struct{}
	callApprovalKey  struct{}
)

// callNoteMaker makes a new note for one dispatch: the same id, tool,
// arguments and approval each time, and the time and the people as they are
// when it is called.
type callNoteMaker func(context.Context) (string, error)

// withCallNoteMaker hands the upstream what makes the call's note. dispatch
// sets it; freshCallNote uses it.
func withCallNoteMaker(ctx context.Context, mk callNoteMaker) context.Context {
	return context.WithValue(ctx, callNoteMakerKey{}, mk)
}

// freshCallNote is ctx with a note made now, for one attempt to send the
// call. The upstream calls it once its connection is up, and again before a
// retry, so a slow reconnect uses up none of the note's minute. A tool that
// asks for no note has no maker, and ctx comes back as it is.
func freshCallNote(ctx context.Context) (context.Context, error) {
	mk, _ := ctx.Value(callNoteMakerKey{}).(callNoteMaker)
	if mk == nil {
		return ctx, nil
	}
	note, err := mk(ctx)
	if err != nil {
		return nil, &noNoteError{cause: err}
	}
	return withCallNote(ctx, note), nil
}

// noNoteError says that a call was not sent because no note could be made
// right before it. Its text is safe to show and to store.
type noNoteError struct{ cause error }

func (e *noNoteError) Error() string {
	why, _, _ := noteProblem(e.cause)
	return "call note: " + why
}

func (e *noNoteError) Unwrap() error { return e.cause }

// withCallNote carries a call's note to the upstream transport's header
// function for that one tools/call.
func withCallNote(ctx context.Context, note string) context.Context {
	return context.WithValue(ctx, callNoteKey{}, note)
}

func callNoteFrom(ctx context.Context) (string, bool) {
	n, _ := ctx.Value(callNoteKey{}).(string)
	return n, n != ""
}

// withoutCallNote drops the note from ctx: initialize, tools/list and a
// re-dial never carry one.
func withoutCallNote(ctx context.Context) context.Context {
	if _, ok := callNoteFrom(ctx); !ok {
		return ctx
	}
	return withCallNote(ctx, "")
}

// callNoteHeaders wraps an upstream's header function. The note header is
// toolyard's alone: whatever static config, OAuth or identity forwarding put
// under that name, in any letter case, is dropped from every request, and
// only a call that has a note carries one.
func callNoteHeaders(base func(context.Context) map[string]string) func(context.Context) map[string]string {
	return func(ctx context.Context) map[string]string {
		var src map[string]string
		if base != nil {
			src = base(ctx)
		}
		out := make(map[string]string, len(src)+1)
		for k, v := range src {
			if !strings.EqualFold(strings.TrimSpace(k), callnote.Header) {
				out[k] = v
			}
		}
		if note, ok := callNoteFrom(ctx); ok {
			out[callnote.Header] = note
		}
		return out
	}
}

// withCallApproval hands dispatch the approval that let this one call run.
func withCallApproval(ctx context.Context, a *callnote.Approval) context.Context {
	return context.WithValue(ctx, callApprovalKey{}, a)
}

// takeCallApproval returns the approval on ctx and a ctx without it. dispatch
// takes it before anything else, so the calls a tool makes in turn (a
// script's, tools.execute's) never pass for approved by the outer decision.
func takeCallApproval(ctx context.Context) (*callnote.Approval, context.Context) {
	a, _ := ctx.Value(callApprovalKey{}).(*callnote.Approval)
	if a == nil {
		return nil, ctx
	}
	return a, withCallApproval(ctx, nil)
}

// grantApproval is the approval behind a redeemed inbox grant. Via is the
// instrument the owner decided with, not the grant.
func grantApproval(gr *inbox.Grant, args map[string]any) *callnote.Approval {
	return &callnote.Approval{
		RequestID: gr.RequestID, CallID: gr.CallID, GrantID: gr.ID,
		Via: gr.IssuedVia, DecidedAt: gr.IssuedAt, Exact: gr.Exact(args), DeciderUserID: gr.IssuedBy,
	}
}

// busApproval is the approval of the legacy approval bus: the call was held
// as it is, and a person or a rule let it run. It is never exact: the bus
// approves a held call, not a list of pinned arguments.
func busApproval(req *approval.Request) *callnote.Approval {
	d := approvalDecider(req)
	return &callnote.Approval{RequestID: req.ID, Via: d.Via, DecidedAt: req.DecidedAt, DeciderUserID: d.UserID}
}

// personVias are the instruments of a decision that a person made in person,
// as the approval bus knows them for a personal GitHub write.
var personVias = map[string]bool{
	actor.ViaDashboard: true, actor.ViaDashboardBatch: true, actor.ViaPasskey: true, actor.ViaPushToken: true, actor.ViaSlack: true,
}

// notByAPerson says why the approval behind a call to a protected tool does
// not count, "" when it does or when the tool is not protected. Only a
// decision that a known person made in person opens a protected tool: a
// program with that person's operator token, a learned rule, a chat account
// that names no toolyard user and an instrument toolyard does not know open
// nothing.
func notByAPerson(entry toolEntry, appr *callnote.Approval) string {
	if entry.protect == policy.ProtectNone {
		return ""
	}
	switch {
	case appr == nil || appr.Via == "":
		return errNoteApproval.Error()
	case appr.Via == actor.ViaOperator:
		return "an operator token approved the call"
	case appr.Via == actor.ViaAutoRule:
		return "a learned auto-approval rule approved the call"
	case !personVias[appr.Via] || appr.DeciderUserID == "":
		return fmt.Sprintf("toolyard cannot tell which person approved the call (decided via %s)", appr.Via)
	}
	return ""
}

// auditApproved writes allowed, the row of a decision that lets a call run.
// An approval that does not open a protected tool (notByAPerson) allowed
// nothing, so it gets no such row: dispatch refuses that call, and writes the
// row that says so.
func (g *Gateway) auditApproved(ctx context.Context, entry toolEntry, appr *callnote.Approval, allowed audit.Event) {
	if notByAPerson(entry, appr) == "" {
		g.auditKept(ctx, "approval", entry, allowed)
	}
}

// refuseNotByAPerson is the terminal outcome of a call to a protected tool
// whose approval does not count (notByAPerson): nothing is sent.
func (g *Gateway) refuseNotByAPerson(ctx context.Context, entry toolEntry, args map[string]any,
	agentID, reason, approvalID, why string, ev *metrics.Event) *mcp.CallToolResult {
	denied := audit.Event{EventType: audit.EventCallDenied, AgentID: agentID, Decision: "refused", Reason: reason,
		ApprovalID: approvalID, ResultSummary: "protected tool: " + why}
	denied.SetDecider(actor.Decider{Via: actor.ViaPolicy, Ref: policy.RuleProtected})
	g.auditRefusedCall(ctx, entry, args, denied)
	ev.Outcome = metrics.OutcomeDenied
	ev.ErrorClass = "approval"
	return nothingSent(entry, statusNotByAPerson, fmt.Sprintf("%s is a protected tool: only a person's own decision lets it run, and %s. Nothing was sent. "+
		"Ask again, and let your owner decide on the dashboard, with a passkey, from their notification or in Slack.", entry.tool.Name, why))
}

// The statuses of a call that dispatch refused before it sent anything
// (refusalStatuses in jobs_tools.go has them too).
const (
	statusNoCallNote   = "call_note_unavailable"
	statusNotByAPerson = "approval_not_by_a_person"
)

// nothingSent is the answer to such a call: the text for a reader, and the
// same with executed: false in structured form, so that a job cut short by a
// shutdown knows that its call never ran.
func nothingSent(entry toolEntry, status, text string) *mcp.CallToolResult {
	res := mcp.NewToolResultError(text)
	res.StructuredContent = map[string]any{"status": status, "executed": false, "tool": entry.tool.Name, "message": text}
	return res
}

// noteSession is the session a call claims: the client's own session id, else
// the toolyard agent session the call was tagged with.
func noteSession(r actor.Raiser) *callnote.Session {
	switch {
	case r.ClientSessionID != "":
		kind := r.ClientKind
		if kind == "" {
			kind = "unknown"
		}
		return &callnote.Session{ID: r.ClientSessionID, Kind: kind}
	case r.AgentSessionID != "":
		return &callnote.Session{ID: r.AgentSessionID, Kind: "toolyard"}
	}
	return nil
}

// Refusals of a call that needs a note, beside callnote's own.
var (
	errNoteTransport = errors.New("only an HTTP server can receive a call note")
	errNoteApproval  = errors.New("the approval behind the call could not be read")
)

// makeCallNote makes the note for one dispatch of entry. approved says that
// an approval let the call run, so one must be on record.
func (g *Gateway) makeCallNote(ctx context.Context, entry toolEntry, cfg *UpstreamConfig, args map[string]any,
	agentID, dispatchID string, approved bool, appr *callnote.Approval) (string, error) {
	if cfg == nil {
		return "", errNoteTransport
	}
	switch cfg.Transport {
	case "http", "streamable-http", "":
	default:
		return "", errNoteTransport
	}
	if approved && (appr == nil || appr.Via == "") {
		return "", errNoteApproval
	}
	if g.callNotes == nil {
		return "", callnote.ErrOff
	}
	raiser := raiserOnCtx(ctx, agentID)
	return g.callNotes.Make(ctx, callnote.Call{
		CallerID: agentID, CallerName: raiser.AgentName,
		Audience: entry.upstream, Tool: entry.originalName, DispatchID: dispatchID,
		Args: args, Session: noteSession(raiser), Approval: appr,
	})
}

// noteProblem says why no note could be made and what to do about it. known
// is false for an internal error: its text names internals, so it is for the
// log only.
func noteProblem(cause error) (why, next string, known bool) {
	why, next = cause.Error(), "Ask a toolyard admin."
	switch {
	case errors.Is(cause, callnote.ErrOff):
		next = "A toolyard admin must fix the server's call note key."
	case errors.Is(cause, callnote.ErrNoClerkUser):
		next = "Your owner must sign in to toolyard with Clerk once, so that their account is linked."
	case errors.Is(cause, callnote.ErrTooLarge):
		next = "Send fewer or shorter arguments."
	case errors.Is(cause, callnote.ErrNoOwner), errors.Is(cause, callnote.ErrOwnerInactive), errors.Is(cause, callnote.ErrAgentDisabled),
		errors.Is(cause, callnote.ErrDeciderInactive), errors.Is(cause, errNoteTransport), errors.Is(cause, errNoteApproval):
	default:
		return "toolyard could not read who is behind the call", "Try again; if it goes on, ask a toolyard admin.", false
	}
	return why, next, true
}

// refuseWithoutNote is the terminal outcome of a call whose tool asks for a
// note when none can be made: nothing is sent, and the audit row names the
// call and why. The answer warns when that row could not be saved. No
// dispatch started, so the warning names none.
func (g *Gateway) refuseWithoutNote(ctx context.Context, entry toolEntry, args map[string]any,
	agentID, reason, approvalID string, cause error, ev *metrics.Event) *mcp.CallToolResult {
	warning := ""
	if err := g.auditRefusedCall(ctx, entry, args, audit.Event{
		EventType: audit.EventCallFailed, AgentID: agentID, Decision: "refused", Reason: reason, ApprovalID: approvalID,
		ResultSummary: (&noNoteError{cause: cause}).Error(),
	}); err != nil {
		warning = "Warning: the audit record of this refusal was not saved."
	}
	return noNoteResult(entry, agentID, cause, warning, ev)
}

// noNoteResult is the answer to a call that was not sent for want of a note.
// warning, when there is one, says that its audit row is missing: it ends the
// text and is in the metadata.
func noNoteResult(entry toolEntry, agentID string, cause error, warning string, ev *metrics.Event) *mcp.CallToolResult {
	why, next, known := noteProblem(cause)
	if !known {
		log.Printf("call-note: tool=%s upstream=%s agent=%s refused: %v", entry.tool.Name, entry.upstream, agentID, cause)
	}
	ev.Outcome = metrics.OutcomeError
	ev.ErrorClass = "call_note"
	text := fmt.Sprintf("%s needs a signed note of who makes the call, and toolyard could not make one: %s. Nothing was sent. %s",
		entry.tool.Name, why, next)
	if warning == "" {
		return nothingSent(entry, statusNoCallNote, text)
	}
	res := nothingSent(entry, statusNoCallNote, text+" "+warning)
	markAuditMissing(res, warning+" Nothing was sent.")
	return res
}

// auditRefusedCall writes e, the row of a call that did not run, with the
// tool and the arguments of the call: a refused call has no call.dispatch
// row that would name what it was aimed at. The row is often the only trace
// of the attempt, so a caller that went away does not stop it, and a write
// that fails is logged and counted; the error is for an answer that says so.
func (g *Gateway) auditRefusedCall(ctx context.Context, entry toolEntry, args map[string]any, e audit.Event) error {
	e.UpstreamName, e.ToolName = entry.upstream, entry.tool.Name
	if args != nil {
		e.Arguments, _ = json.Marshal(args)
	}
	return g.auditKept(ctx, "refusal", entry, e)
}

// refuseProtectedInternal refuses a gateway integration's own call
// (CallInternal) to a protected tool: that path asks no policy and no
// person.
func (g *Gateway) refuseProtectedInternal(ctx context.Context, entry toolEntry, args map[string]any, agentID, viaTool string) *mcp.CallToolResult {
	g.auditRefusedCall(ctx, entry, args, audit.Event{
		EventType: audit.EventCallDenied, AgentID: agentID, Decision: "refused", Reason: "internal:" + viaTool,
		ResultSummary: "protected tool: an internal call has no approval",
	})
	return mcp.NewToolResultErrorf("%s is a protected tool: it runs only when an agent or a person calls it and the approval rules allow it", entry.tool.Name)
}

// deniedNow is the policy that denies a protected tool at the moment the
// legacy approval bus runs a call it held: a deny set after the approval
// still wins. false when none does. (dispatch checks who approved it.)
func (g *Gateway) deniedNow(entry toolEntry, req *approval.Request) (policy.Decision, bool) {
	if entry.protect == policy.ProtectNone {
		return policy.Decision{}, false
	}
	d := g.decide(entry, req.AgentID, req.IntentCategory, req.Reason, req.Arguments)
	return d, d.Action == policy.ActionDeny
}

// ToolProtection is the protection of a tool in the catalog: "ask", "human",
// or "" for none. known is false when the catalog does not have the tool.
func (g *Gateway) ToolProtection(name string) (protect string, known bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	e, ok := g.tools[name]
	return string(e.protect), ok
}

// PolicyNotice says in plain words when a rule a person just stored does
// less than its word: a "human" tool ignores an allow, no protected tool
// follows a learned rule ("auto"), and a server-wide allow opens none of
// them, whatever rules they have of their own. "" when the rule does what it
// says.
func (g *Gateway) PolicyNotice(scope, target, action string) string {
	if g == nil || (action != AccessAllow && action != "auto") {
		return ""
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if scope == policy.ScopeTool {
		e := g.tools[target]
		switch {
		case e.protect == policy.ProtectHuman:
			return fmt.Sprintf("%s still asks each time: its server lets only a person decide it.", target)
		case e.protect == policy.ProtectAsk && action == "auto":
			return fmt.Sprintf("%s still asks each time: its server protects it, so learned rules never decide it.", target)
		}
		return ""
	}
	n := 0
	for _, e := range g.tools {
		if e.upstream == target && e.protect != policy.ProtectNone {
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("A server-wide allow opens none of the %d protected tool(s) of %s: the rule on each of them, or a person, still decides.", n, target)
}
