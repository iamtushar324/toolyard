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
	callNoteKey     struct{}
	callApprovalKey struct{}
)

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

// refuseWithoutNote is the terminal outcome of a call whose tool asks for a
// note when none can be made: nothing is sent, and the audit row names the
// call and why.
func (g *Gateway) refuseWithoutNote(ctx context.Context, entry toolEntry, args map[string]any,
	agentID, reason, approvalID string, cause error, ev *metrics.Event) *mcp.CallToolResult {
	why, next := cause.Error(), "Ask a toolyard admin."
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
		// A database error names internals: the log has it.
		log.Printf("call-note: tool=%s upstream=%s agent=%s refused: %v", entry.tool.Name, entry.upstream, agentID, cause)
		why, next = "toolyard could not read who is behind the call", "Try again; if it goes on, ask a toolyard admin."
	}
	g.auditRefusedCall(ctx, entry, args, audit.Event{
		EventType: audit.EventCallFailed, AgentID: agentID, Decision: "refused", Reason: reason, ApprovalID: approvalID,
		ResultSummary: "call note: " + why,
	})
	ev.Outcome = metrics.OutcomeError
	ev.ErrorClass = "call_note"
	return mcp.NewToolResultErrorf("%s needs a signed note of who makes the call, and toolyard could not make one: %s. Nothing was sent. %s",
		entry.tool.Name, why, next)
}

// auditRefusedCall writes e, the row of a call that did not run, with the
// tool and the arguments of the call: a refused call has no call.dispatch
// row that would name what it was aimed at.
func (g *Gateway) auditRefusedCall(ctx context.Context, entry toolEntry, args map[string]any, e audit.Event) {
	e.UpstreamName, e.ToolName = entry.upstream, entry.tool.Name
	if args != nil {
		e.Arguments, _ = json.Marshal(args)
	}
	_ = g.audit.Write(ctx, e)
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

// protectedNow re-checks a protected tool just before the legacy approval bus
// runs a call it held: a deny set after the approval still wins, and a
// learned rule's decision (made before the tool was protected) does not
// count. "" when the call may run.
func (g *Gateway) protectedNow(entry toolEntry, req *approval.Request) string {
	if entry.protect == policy.ProtectNone {
		return ""
	}
	if d := g.decide(entry, req.AgentID, req.IntentCategory, req.Reason, req.Arguments); d.Action == policy.ActionDeny {
		return "denied by policy before the call ran: " + d.Reason
	}
	if approvalDecider(req).Via == actor.ViaAutoRule {
		return "a learned auto-approval rule allowed this call, and only a person may decide a protected tool; call it again"
	}
	return ""
}

// PolicyNotice says in plain words when a rule a person just stored does
// less than its word: a "human" tool ignores an allow, no protected tool
// follows a learned rule ("auto"), and a server-wide allow opens none of
// them. "" when the rule does what it says.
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
	return fmt.Sprintf("%d protected tool(s) of %s still ask: a server-wide allow does not open them.", n, target)
}
