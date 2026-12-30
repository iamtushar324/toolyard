// Package approval implements toolyard's approval bus.
//
// When a tool call needs human review the gateway calls Hold(), which
// persists the request, fans out to push + realtime listeners, and waits.
// The bus exposes Decide() so the REST API or hook can resolve a pending call,
// and Watch() so the gateway side can wait for the result.
//
// State survives restart: at startup, Recover() loads pending rows back into
// memory so a tap from the phone can still resolve the call (the agent host
// may have timed out, but the audit trail remains correct).
package approval

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/tusharbhardwaj/toolyard/internal/actor"
	"github.com/tusharbhardwaj/toolyard/internal/cluster"
	"github.com/tusharbhardwaj/toolyard/internal/goroutines"
	"github.com/tusharbhardwaj/toolyard/internal/logx"
	"github.com/tusharbhardwaj/toolyard/internal/opsmetrics"
	"github.com/tusharbhardwaj/toolyard/internal/store"
)

const (
	StatusPending   = "pending"
	StatusAllowed   = "allowed"
	StatusDenied    = "denied"
	StatusExpired   = "expired"
	StatusCancelled = "cancelled"

	signingKeyPurpose = "approval_sign"
	// DefaultTTL is how long an approval row stays decidable. Phones and
	// laptops sleep, you may be in a meeting; three hours is a comfortable
	// upper bound that's still bounded enough to not pile up rows
	// indefinitely. Override per-process via Bus.SetTTL.
	DefaultTTL = 3 * time.Hour

	// SweeperLoop names the expiry sweeper (RunSweeper) in the supervised
	// loop and the loop-last-success metric.
	SweeperLoop = "approval-sweeper"
	// notifierLoop and executorLoop name recovered panics in the
	// goroutine panic counter.
	notifierLoop = "approval-notifier"
	executorLoop = "approval-executor"
	// notifierTimeout bounds one notifier call (audit row, push, chat).
	notifierTimeout = 10 * time.Second
	// recordTimeout bounds writing an executor's outcome after its context
	// ended (a panic, or the drain deadline).
	recordTimeout = 5 * time.Second
)

var (
	ErrNotPending = errors.New("approval not pending")
	ErrNotFound   = errors.New("approval not found")
	ErrWrongOwner = errors.New("only the account owner can decide this GitHub request")
)

type Request struct {
	ExecutionState string         `json:"execution_state,omitempty"`
	ID             string         `json:"id"`
	AgentID        string         `json:"agent_id"`
	UpstreamName   string         `json:"upstream_name"`
	ToolName       string         `json:"tool_name"`
	Arguments      map[string]any `json:"arguments"`
	Reason         string         `json:"reason"`
	IntentCategory string         `json:"intent_category,omitempty"`
	Status         string         `json:"status"`
	DecisionToken  string         `json:"decision_token,omitempty"`
	DecidedBy      string         `json:"decided_by,omitempty"`
	DecidedAt      int64          `json:"decided_at,omitempty"`
	CreatedAt      int64          `json:"created_at"`
	ExpiresAt      int64          `json:"expires_at"`
	Fingerprint    string         `json:"fingerprint,omitempty"`
	Coalesced      bool           `json:"coalesced,omitempty"` // true if Hold returned an existing pending row instead of creating a new one
	// DecidedInline is set only on the request Hold returns when this
	// Hold's own auto-approval decided it in line (with its execution
	// claim): that caller, and no other, dispatches the call. A request
	// someone else decided (another Hold, a person, a rule on a coalesced
	// row) never carries it, even when its decider is a rule. Never
	// stored or sent.
	DecidedInline bool `json:"-"`
	// CallbackWarning is set by Hold (never stored) when the call's
	// _callback_ref could not follow the request.
	CallbackWarning string `json:"callback_warning,omitempty"`
	// AutoDecidedBy is the auto-approval rule id that decided this request,
	// or empty if a human (or the rule engine wasn't consulted). Derived
	// on every read from the decider (Via auto_rule, Ref rule id).
	AutoDecidedBy string `json:"auto_decided_by,omitempty"`

	// ResultEnvelope is the JSON-encoded executed tool result; populated
	// after the executor runs the approved tool and persists the answer.
	// Empty means "approved but executor hasn't completed yet" (or the
	// row pre-dates the auto-execute feature).
	ResultEnvelope string `json:"result_envelope,omitempty"`
	// ResultIsError mirrors mcp.CallToolResult.IsError on the executed
	// result. Meaningful only when ResultExecutedAt > 0.
	ResultIsError bool `json:"result_is_error,omitempty"`
	// ResultExecutedAt is the ms-UTC timestamp at which the executor
	// finished writing the result. Zero means "not yet executed."
	ResultExecutedAt int64 `json:"result_executed_at,omitempty"`
	// ResultError, when non-empty, is a toolyard-side execution failure
	// that prevented the tool from being invoked at all (e.g., the
	// upstream disappeared between approval and execution).
	ResultError string `json:"result_error,omitempty"`

	// RaisedBy snapshots who raised the call (persisted as raised_by
	// JSON), so a call executed after approval on a background context is
	// still attributed to its agent, owner, client and session.
	RaisedBy *actor.Raiser `json:"raised_by,omitempty"`
	// Decider fields say who decided and how; DecidedBy keeps its legacy
	// value (actor.Decider.Legacy).
	DecidedVia   string `json:"decided_via,omitempty"`
	DeciderEmail string `json:"decider_email,omitempty"`
	DeciderName  string `json:"decider_name,omitempty"`
	DeciderRef   string `json:"decider_ref,omitempty"`
}

// Notifier is implemented by the push and realtime services so the bus can
// fan out events without depending on them directly.
type Notifier interface {
	OnApproval(ctx context.Context, req *Request, eventType string)
}

// notifierFunc lets us register simple closures.
type notifierFunc func(ctx context.Context, req *Request, eventType string)

func (f notifierFunc) OnApproval(ctx context.Context, req *Request, eventType string) {
	f(ctx, req, eventType)
}

type pending struct {
	req  *Request
	done chan struct{}
}

// AutoApprover is the optional hook that decides whether a fresh approval
// request should be auto-decided rather than queued for human review.
// Returning a non-empty ruleID short-circuits the bus into an immediate
// allow with decided_via="auto".
type AutoApprover interface {
	Match(agentID, upstream, toolName, fingerprint string, isDestructive bool) *AutoMatch
	MarkHit(ctx context.Context, ruleID, agentID string)
	MarkDenial(ctx context.Context, agentID, toolName, fingerprint string)
	IsDestructive(ctx context.Context, toolName string) bool
}

// AutoMatch is the return value from AutoApprover.Match. ID is the rule's
// stable identifier — it becomes decider_ref (Via auto_rule) and the
// historical decided_by "rule:<id>" on the resulting approved approval.
// CreatedBy, the user who installed the rule when known, is informational:
// the decision record names the rule, never its creator.
type AutoMatch struct {
	ID        string
	Kind      string
	CreatedBy string
}

type Bus struct {
	db        *store.DB
	signKey   ed25519.PrivateKey
	verifyKey ed25519.PublicKey
	ttl       time.Duration

	mu      sync.Mutex
	waiters map[string]*pending // approval_id -> waiter

	notifiers []Notifier

	auto AutoApprover
	exec Executor

	// execCtx is the context executors run on (auto-execute on approve,
	// recovery sweep on startup). The dashboard's Decide() returns the
	// moment the human's tap is persisted; the actual tool dispatch runs
	// on execCtx so the HTTP request finishing doesn't cancel the
	// executor. It keeps the values of the context given to New but not
	// its cancellation: cancelling the root context at shutdown must not
	// abort a write in flight. Only WaitExecutions cancels it, at the
	// drain deadline.
	execCtx    context.Context
	execCancel context.CancelFunc
	// execs tracks running executors by approval id; notifies tracks
	// running notifier calls. Shutdown waits for both.
	execs    goroutines.Tracker
	notifies goroutines.Tracker
	// draining refuses new executor claims (BeginDrain). drainCh is
	// closed by ReleaseWaiters and ends in-line Hold waits.
	draining atomic.Bool
	drainMu  sync.Mutex
	drainCh  chan struct{}
	released bool
	// LegacyDecision redirects compatibility writes through the sole Inbox ledger.
	LegacyDecision func(context.Context, string, string, actor.Decider) (*Request, error)
	// events queues approval.decided / approval.executed webhooks
	// (events.go).
	events EventSink

	// cluster names this node when replicas share the database
	// (SetCluster, cluster.go); nil is a single node.
	cluster *cluster.Cluster
}

// Executor runs an approved tool's actual call after the human (or an
// auto-approval rule) flips the request to allowed. The bus invokes
// Execute on its own background goroutine and expects the executor to
// call Bus.SetResult exactly once per request — either with the
// CallToolResult envelope from the dispatched tool, or with a non-empty
// execErr describing why dispatch couldn't even be attempted.
type Executor interface {
	Execute(ctx context.Context, req *Request)
}

func New(ctx context.Context, db *store.DB) (*Bus, error) {
	priv, pub, err := loadOrCreateSigningKey(ctx, db)
	if err != nil {
		return nil, err
	}
	execCtx, execCancel := context.WithCancel(context.WithoutCancel(ctx))
	return &Bus{
		db:         db,
		signKey:    priv,
		verifyKey:  pub,
		ttl:        DefaultTTL,
		waiters:    map[string]*pending{},
		execCtx:    execCtx,
		execCancel: execCancel,
		execs:      goroutines.Tracker{Executions: true},
	}, nil
}

// SetExecutor installs the auto-execute hook. With one set, bus.Decide
// flipping a request to "allowed" spawns a background goroutine that
// invokes Executor.Execute (with execCtx). The executor must call
// SetResult to persist the outcome. Pass nil to fall back to the legacy
// behaviour where the agent re-calls the original tool with
// _approval_id to drive execution.
func (b *Bus) SetExecutor(e Executor) { b.exec = e }

// SetTTL overrides how long pending approvals stay decidable. Pre-existing
// rows are not retroactively changed — only future Hold() calls use the
// new value. Pass 0 or negative to keep the current TTL.
func (b *Bus) SetTTL(d time.Duration) {
	if d <= 0 {
		return
	}
	b.ttl = d
}

// TTL returns the current approval-decision TTL.
func (b *Bus) TTL() time.Duration { return b.ttl }

// SetAutoApprover wires the auto-approval engine in. Pass nil to disable.
func (b *Bus) SetAutoApprover(a AutoApprover) { b.auto = a }

// AddNotifier registers a fan-out target. Notifiers are called with no lock
// held so they may use blocking IO.
func (b *Bus) AddNotifier(n Notifier) { b.notifiers = append(b.notifiers, n) }

func (b *Bus) AddNotifierFunc(f func(ctx context.Context, req *Request, eventType string)) {
	b.AddNotifier(notifierFunc(f))
}

func (b *Bus) PublicKey() ed25519.PublicKey { return b.verifyKey }

// Hold creates an approval request and waits up to maxWait for a decision.
// The returned request is the final state (status will be allowed/denied/pending/expired).
// If the wait elapses but the approval is still pending, it remains pending in
// the DB and Watch() can still pick it up later.
func (b *Bus) Hold(ctx context.Context, in NewRequest, maxWait time.Duration) (held *Request, err error) {
	req, err := b.create(ctx, in)
	if err != nil {
		return nil, err
	}
	// The receivers follow the request before anyone can decide it.
	b.subscribe(ctx, req, in.CallbackRef)
	// A re-read request (in-line wait, auto-approval) keeps the warning
	// about a refused callback_ref; it lives only on this value.
	defer func() {
		if held != nil && held.CallbackWarning == "" {
			held.CallbackWarning = req.CallbackWarning
		}
	}()
	// Auto-approval short-circuit: if a rule matches the new request, decide
	// it in-line (status -> allowed) before any notifier sees it as pending.
	// Coalesced rows that landed on an existing pending request are skipped
	// — their fate is tied to the original.
	if b.auto != nil && !req.Coalesced && req.Status == StatusPending && !in.RequireHuman {
		destructive := b.auto.IsDestructive(ctx, req.ToolName)
		if m := b.auto.Match(req.AgentID, req.UpstreamName, req.ToolName, req.Fingerprint, destructive); m != nil {
			// The rule is the decider; its creator is on the rule row,
			// not on the decision, so an auto-approval never reads as a
			// person's click. scanRequest derives AutoDecidedBy from it.
			d := actor.Decider{Via: actor.ViaAutoRule, Ref: m.ID}
			decided, derr := b.decideInline(ctx, req.ID, StatusAllowed, d)
			if derr == nil && decided != nil {
				b.auto.MarkHit(ctx, m.ID, req.AgentID)
				decided.DecidedInline = true
				return decided, nil
			}
		}
	}
	b.fanOut(ctx, req, "approval.create")

	w := &pending{req: req, done: make(chan struct{})}
	b.mu.Lock()
	b.waiters[req.ID] = w
	b.mu.Unlock()
	defer func() {
		// Only this Hold's own waiter goes (another Hold on the same
		// request may have installed its own since), and it is closed, so
		// a watcher of its channel (tools.wait_for_approval) re-reads.
		b.mu.Lock()
		if b.waiters[req.ID] == w {
			delete(b.waiters, req.ID)
			select {
			case <-w.done:
			default:
				close(w.done)
			}
		}
		b.mu.Unlock()
	}()

	if maxWait <= 0 {
		return req, nil
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	// A decision on another node wakes w through the cluster; the poll
	// re-reads the request in case that message was missed.
	var poll <-chan time.Time
	if b.multiNode() {
		t := time.NewTicker(holdPoll)
		defer t.Stop()
		poll = t.C
	}

	for {
		select {
		case <-w.done:
			// A wake-up for everyone (an expiry sweep) may find this
			// request still open: the next waiter is installed before the
			// read, so a decision that lands in between still wakes it.
			next := &pending{req: req, done: make(chan struct{})}
			b.mu.Lock()
			b.waiters[req.ID] = next
			b.mu.Unlock()
			w = next
			cur, err := b.Get(ctx, req.ID)
			if err != nil || b.settled(cur) {
				return cur, err
			}
		case <-poll:
			if cur, err := b.Get(ctx, req.ID); err == nil && b.settled(cur) {
				return cur, nil
			}
		case <-timer.C:
			return b.Get(ctx, req.ID)
		case <-ctx.Done():
			return b.Get(ctx, req.ID)
		case <-b.drainChan():
			// Shutdown: answer with the request as it stands (usually still
			// pending, so the caller gets the deferred envelope).
			return b.Get(ctx, req.ID)
		}
	}
}

// settled reports what a local signal would: the request left pending
// and, when it was allowed with an executor installed, its result is
// recorded.
func (b *Bus) settled(r *Request) bool {
	if r.Status == StatusAllowed && b.exec != nil {
		return r.ResultExecutedAt > 0
	}
	return r.Status != StatusPending
}

// Watch returns a channel that closes when the given approval's status leaves
// "pending". Useful for the deferred-response polling path.
func (b *Bus) Watch(id string) (<-chan struct{}, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	w, ok := b.waiters[id]
	if !ok {
		return nil, false
	}
	return w.done, true
}

type NewRequest struct {
	AgentID        string
	UpstreamName   string
	ToolName       string
	Arguments      map[string]any
	Reason         string
	IntentCategory string
	// RequireHuman, when true, suppresses the auto-approval short-circuit so
	// the request always waits for a human. Set by an explicit `ask` policy.
	RequireHuman bool
	// RaisedBy is who raised the call; stored on the request.
	RaisedBy actor.Raiser
	// CallbackRef is the call's _callback_ref: the receiver that hears
	// approval.decided and approval.executed ("" for the agent's default
	// receiver, if any).
	CallbackRef string
}

func (b *Bus) create(ctx context.Context, in NewRequest) (*Request, error) {
	// Coalesce: if there's already a pending row with the same
	// (agent, upstream, tool, args) fingerprint, return it. This stops a
	// retrying hook or a model that re-issues the same call from piling up
	// identical approval cards on the dashboard.
	//
	// Bounded retry handles the race between parallel identical Holds: both
	// SELECT no pending row, both INSERT, one wins and the other hits the
	// partial UNIQUE(fingerprint WHERE pending) index. The loser re-SELECTs
	// — if the winner is still pending we coalesce onto it; if the winner
	// was decided in the gap (so the re-SELECT misses it) we loop and INSERT
	// a fresh row, which now succeeds because the partial index only covers
	// pending rows. Without the retry the agent would get a raw constraint
	// error in that narrow window.
	fp := ComputeFingerprint(in.AgentID, in.UpstreamName, in.ToolName, in.Arguments)

	id := "ap_" + uuid.NewString()
	now := time.Now()
	req := &Request{
		ID:             id,
		AgentID:        in.AgentID,
		UpstreamName:   in.UpstreamName,
		ToolName:       in.ToolName,
		Arguments:      in.Arguments,
		Reason:         in.Reason,
		IntentCategory: in.IntentCategory,
		Status:         StatusPending,
		CreatedAt:      now.UnixMilli(),
		ExpiresAt:      now.Add(b.ttl).UnixMilli(),
		Fingerprint:    fp,
	}
	req.DecisionToken = b.signToken(req.ID)
	args, _ := json.Marshal(in.Arguments)
	var raisedBy any
	if in.RaisedBy != (actor.Raiser{}) {
		rb := in.RaisedBy
		req.RaisedBy = &rb
		if blob, err := json.Marshal(rb); err == nil {
			raisedBy = string(blob)
		}
	}

	const maxCreateAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxCreateAttempts; attempt++ {
		if existing, err := b.findPendingByFingerprint(ctx, fp); err == nil && existing != nil {
			existing.Coalesced = true
			return existing, nil
		}
		_, err := b.db.ExecContext(ctx,
			`INSERT INTO approval_requests(id, agent_id, upstream_name, tool_name, arguments,
            reason, intent_category, status, decision_token, created_at, expires_at, fingerprint,
            raised_by)
         VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			req.ID, req.AgentID, req.UpstreamName, req.ToolName, string(args),
			req.Reason, nullStr(req.IntentCategory), req.Status, req.DecisionToken,
			req.CreatedAt, req.ExpiresAt, fp, raisedBy)
		if err == nil {
			return req, nil
		}
		if !store.IsUniqueViolation(err) {
			return nil, err
		}
		lastErr = err
		// A rival pending row landed first. Coalesce onto it if it's still
		// pending; otherwise loop and INSERT a fresh row (the rival was
		// decided, so the partial unique index no longer blocks us).
		if existing, lookupErr := b.findPendingByFingerprint(ctx, fp); lookupErr == nil && existing != nil {
			existing.Coalesced = true
			return existing, nil
		}
	}
	return nil, lastErr
}

// ComputeFingerprint is sha256(agent_id||0x1f||upstream||0x1f||tool||0x1f||canonical-args).
// Canonical args are produced by sorting object keys recursively so
// {a:1, b:2} and {b:2, a:1} hash identically. Exported so other packages
// (e.g. autoapproval, gateway) can derive the same identity without
// reimplementing the hash.
func ComputeFingerprint(agentID, upstream, tool string, args map[string]any) string {
	h := sha256.New()
	_, _ = h.Write([]byte(agentID))
	h.Write([]byte{0x1f})
	_, _ = h.Write([]byte(upstream))
	h.Write([]byte{0x1f})
	_, _ = h.Write([]byte(tool))
	h.Write([]byte{0x1f})
	if blob, err := canonicalJSON(args); err == nil {
		_, _ = h.Write(blob)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// canonicalJSON marshals v with sorted object keys at every level so two
// equivalent argument maps produce identical bytes.
func canonicalJSON(v any) ([]byte, error) {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var buf []byte
		buf = append(buf, '{')
		for i, k := range keys {
			if i > 0 {
				buf = append(buf, ',')
			}
			kb, _ := json.Marshal(k)
			buf = append(buf, kb...)
			buf = append(buf, ':')
			vb, err := canonicalJSON(x[k])
			if err != nil {
				return nil, err
			}
			buf = append(buf, vb...)
		}
		buf = append(buf, '}')
		return buf, nil
	case []any:
		var buf []byte
		buf = append(buf, '[')
		for i, item := range x {
			if i > 0 {
				buf = append(buf, ',')
			}
			vb, err := canonicalJSON(item)
			if err != nil {
				return nil, err
			}
			buf = append(buf, vb...)
		}
		buf = append(buf, ']')
		return buf, nil
	default:
		return json.Marshal(v)
	}
}

// requestSelectColumns is the canonical column list for SELECTs that
// hydrate a Request. Centralised so adding a column is a one-line edit
// instead of a five-site grep.
const requestSelectColumns = `id, agent_id, upstream_name, tool_name, arguments, reason,
            COALESCE(intent_category,''), status, COALESCE(decision_token,''),
            COALESCE(decided_by,''), COALESCE(decided_at,0), created_at, expires_at,
            COALESCE(fingerprint,''),
            COALESCE(result_envelope,''), COALESCE(result_is_error,0),
            COALESCE(result_executed_at,0), COALESCE(result_error,''),
            COALESCE(decided_via,''), COALESCE(decider_email,''), COALESCE(decider_name,''),
            COALESCE(decider_ref,''), COALESCE(raised_by,'')`

// rowScanner is the subset shared by *sql.Row and *sql.Rows; lets the
// helper hydrate either with the same code.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanRequest reads one approval row from any source that SELECTed
// requestSelectColumns. The resulting Request is fully hydrated,
// including the Arguments map and RaisedBy decoded from their JSON
// columns.
func scanRequest(s rowScanner) (*Request, error) {
	var req Request
	var args, raisedBy string
	var isErr int
	if err := s.Scan(&req.ID, &req.AgentID, &req.UpstreamName, &req.ToolName, &args,
		&req.Reason, &req.IntentCategory, &req.Status, &req.DecisionToken,
		&req.DecidedBy, &req.DecidedAt, &req.CreatedAt, &req.ExpiresAt,
		&req.Fingerprint,
		&req.ResultEnvelope, &isErr, &req.ResultExecutedAt, &req.ResultError,
		&req.DecidedVia, &req.DeciderEmail, &req.DeciderName, &req.DeciderRef, &raisedBy); err != nil {
		return nil, err
	}
	req.ResultIsError = isErr != 0
	if args != "" {
		decoder := json.NewDecoder(strings.NewReader(args))
		decoder.UseNumber()
		if err := decoder.Decode(&req.Arguments); err != nil {
			return nil, err
		}
	}
	if raisedBy != "" {
		var r actor.Raiser
		if err := json.Unmarshal([]byte(raisedBy), &r); err == nil {
			req.RaisedBy = &r
		}
	}
	// Derived, not stored, so every read agrees with the inline
	// auto-approval path (and with rows written as "rule:<id>").
	if d := req.Decider(); d.Via == actor.ViaAutoRule {
		req.AutoDecidedBy = d.Ref
	}
	return &req, nil
}

func (b *Bus) findPendingByFingerprint(ctx context.Context, fp string) (*Request, error) {
	if fp == "" {
		return nil, nil
	}
	row := b.db.QueryRowContext(ctx,
		`SELECT `+requestSelectColumns+`
         FROM approval_requests
         WHERE status = ? AND fingerprint = ? LIMIT 1`,
		StatusPending, fp)
	req, err := scanRequest(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return req, nil
}

// DecideAs is the decision entrypoint: it records who decided and how
// (decided_by keeps d.Legacy(); decided_via, decider_email, decider_name
// and decider_ref carry the rest). On allow it kicks the registered
// Executor on a background goroutine; pollers wake when SetResult lands.
func (b *Bus) DecideAs(ctx context.Context, id, action string, d actor.Decider) (*Request, error) {
	if b.LegacyDecision != nil {
		return b.LegacyDecision(ctx, id, action, d)
	}
	return b.decide(ctx, id, action, d, true)
}

// Decide is the historical entrypoint taking the free-text decided_by:
// a user id, "token", "telegram:<id>", "rule:<id>" or "agent:<id>". It
// maps that to an actor.Decider (see DeciderFromLegacy) and calls
// DecideAs; new callers should call DecideAs with the person they know.
func (b *Bus) Decide(ctx context.Context, id, action, decidedBy string) (*Request, error) {
	return b.DecideAs(ctx, id, action, DeciderFromLegacy(decidedBy))
}

// decideInline is the in-process variant used by Hold's auto-approval
// short-circuit. Hold's caller (gateway.holdAndWait) dispatches the
// approved tool synchronously in its own goroutine, so we MUST NOT
// also fire the background executor or the tool would run twice.
func (b *Bus) decideInline(ctx context.Context, id, action string, d actor.Decider) (*Request, error) {
	return b.decide(ctx, id, action, d, false)
}

// decide is the shared implementation. runExec controls whether an
// allow with a registered executor schedules background dispatch.
//
// On allow + runExec + executor present: signal() is deferred until
// the executor calls SetResult. Pollers therefore wake when the result
// is ready, not when the human merely tapped Allow — a single
// wait_for_approval gets back the executed result instead of forcing
// the agent to poll again.
//
// On deny / cancel / expire / allow-without-executor: signal() fires
// immediately because there is nothing to wait for.
func (b *Bus) decide(ctx context.Context, id, action string, d actor.Decider, runExec bool) (*Request, error) {
	if action != StatusAllowed && action != StatusDenied {
		return nil, fmt.Errorf("invalid action %q", action)
	}
	existing, err := b.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	personal := existing.PersonalOwner() != ""
	if personal {
		if d.UserID != existing.PersonalOwner() || (d.Via != actor.ViaDashboard && d.Via != actor.ViaDashboardBatch && d.Via != actor.ViaPushToken && d.Via != actor.ViaPasskey && d.Via != actor.ViaSlack) {
			return nil, ErrWrongOwner
		}
		if existing.ExpiresAt <= time.Now().UnixMilli() {
			return existing, ErrNotPending
		}
	}
	const update = `UPDATE approval_requests SET status = ?, decided_by = ?, decided_at = ?,
            decided_via = ?, decider_email = ?, decider_name = ?, decider_ref = ?
         WHERE id = ? AND status = ? AND (? = 0 OR expires_at > ?)`
	updateArgs := []any{action, d.Legacy(), time.Now().UnixMilli(),
		nullStr(d.Via), nullStr(d.Email), nullStr(d.Name), nullStr(d.Ref),
		id, StatusPending, boolInt(personal), time.Now().UnixMilli()}
	var n int64
	if action == StatusAllowed && !runExec {
		// The caller dispatches this call itself (Hold's auto-approval).
		// The decision and its execution claim commit together, so no
		// recovery sweep (another node's, or this one's next start) ever
		// sees the request allowed and unclaimed and runs it a second time.
		// When the claim cannot be written, nothing is decided: the request
		// stays pending for a person. Once it committed, no error comes
		// back (decidedInline): the caller holds the claim and must
		// dispatch, or nobody ever would.
		if n, err = b.decideClaimed(ctx, id, update, updateArgs); err != nil {
			return nil, err
		}
		if n == 1 {
			return b.decidedInline(ctx, existing, d), nil
		}
	} else if n, err = b.decideTx(ctx, id, update, updateArgs); err != nil {
		// The decision and its approval.decided webhook event commit
		// together (events.go).
		return nil, err
	}
	if n == 0 {
		existing, getErr := b.Get(ctx, id)
		if getErr != nil {
			return nil, getErr
		}
		return existing, ErrNotPending
	}
	req, err := b.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if action == StatusDenied && b.auto != nil {
		b.auto.MarkDenial(ctx, req.AgentID, req.ToolName, req.Fingerprint)
	}
	b.fanOut(ctx, req, "approval.decide")
	if action == StatusAllowed && runExec && b.exec != nil {
		b.startExecutor(req)
		return req, nil
	}
	b.signal(id)
	return req, nil
}

// errInlineClaim refuses an in-line allow whose execution claim another
// caller already holds.
var errInlineClaim = errors.New("approval: the execution claim is taken")

// beforeInlineClaim, when set (tests), runs inside decideClaimed's
// transaction after the decision and before the claim.
var beforeInlineClaim func(tx *sql.Tx, id string)

// decideClaimed applies an in-line allow (update, with updateArgs) and
// writes its execution claim, held by this node under a lease
// (RunLeaseRenewal), in one transaction. It returns how many requests the
// update decided (0: no longer pending); a claim that cannot be written
// rolls the decision back and is an error.
func (b *Bus) decideClaimed(ctx context.Context, id, update string, updateArgs []any) (int64, error) {
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, update, updateArgs...)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, nil
	}
	if beforeInlineClaim != nil {
		beforeInlineClaim(tx, id)
	}
	res, err = tx.ExecContext(ctx, `INSERT INTO legacy_execution_claims(request_id,state,claimed_at,owner_instance,lease_until)
		VALUES(?,'running',?,?,`+cluster.LeaseUntilSQL(b.db.Dialect)+`) ON CONFLICT(request_id) DO NOTHING`,
		id, time.Now().UnixMilli(), b.cluster.InstanceID())
	if err != nil {
		return 0, fmt.Errorf("in-line execution claim: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return 0, errInlineClaim
	}
	if err := b.emitDecidedTx(ctx, tx, id); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return b.unclearInlineCommit(ctx, id, err)
	}
	if afterInlineCommit != nil {
		afterInlineCommit(id)
	}
	return 1, nil
}

// afterInlineCommit, when set (tests), runs right after decideClaimed
// committed.
var afterInlineCommit func(id string)

// postCommitTimeout bounds the reads and writes that settle an in-line
// decision after its commit, on a context the caller's cannot cancel.
const postCommitTimeout = 5 * time.Second

// unclearInlineCommit settles an in-line decision whose Commit returned
// an error: it may have committed anyway. A fresh read tells: allowed
// under this node's claim means it committed (the caller dispatches);
// still pending means it did not (nothing happens). When even that read
// fails, the request is recorded outcome_unknown, so nothing ever
// dispatches it and no claim waits forever.
func (b *Bus) unclearInlineCommit(ctx context.Context, id string, commitErr error) (int64, error) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postCommitTimeout)
	defer cancel()
	cur, err := b.Get(rctx, id)
	if err == nil {
		if cur.Status == StatusAllowed && cur.ExecutionState == "running" {
			return 1, nil
		}
		if cur.Status == StatusPending {
			return 0, fmt.Errorf("in-line decision: %w", commitErr)
		}
	}
	logx.For("approval").Error("in-line decision: commit outcome unclear; recording outcome_unknown", "approval_id", id, "err", commitErr.Error())
	if serr := b.SetResultState(rctx, id, "", true, "the in-line approval's commit failed with an unclear outcome; inspect upstream state and do not repeat", "outcome_unknown"); serr != nil {
		logx.For("approval").Error("in-line decision: recording outcome_unknown failed", "approval_id", id, "err", serr.Error())
	}
	return 0, fmt.Errorf("in-line decision: %w", commitErr)
}

// decidedInline finishes an in-line allow that committed: the fan-out and
// signal as for any decision, and the request to dispatch. Its read runs
// on a context the caller's cannot cancel; when even that fails the
// request is built from existing and the decision, so the deciding Hold
// still dispatches under its claim.
func (b *Bus) decidedInline(ctx context.Context, existing *Request, d actor.Decider) *Request {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), postCommitTimeout)
	defer cancel()
	req, err := b.Get(rctx, existing.ID)
	if err != nil {
		logx.For("approval").Warn("in-line decision: re-read after commit failed; answering from the decision", "approval_id", existing.ID, "err", err.Error())
		built := *existing
		built.Status = StatusAllowed
		built.DecidedBy, built.DecidedAt = d.Legacy(), time.Now().UnixMilli()
		built.DecidedVia, built.DeciderEmail, built.DeciderName, built.DeciderRef = d.Via, d.Email, d.Name, d.Ref
		if d.Via == actor.ViaAutoRule {
			built.AutoDecidedBy = d.Ref
		}
		built.ExecutionState = "running"
		req = &built
	}
	b.fanOut(context.WithoutCancel(ctx), req, "approval.decide")
	b.signal(existing.ID)
	return req
}

// DispatchCommitted releases a legacy decision committed by Inbox. The
// decision is made, so the caller's cancelled request stops neither its
// audit row (approval.decide) nor the call.
func (b *Bus) DispatchCommitted(ctx context.Context, id string) {
	ctx = context.WithoutCancel(ctx)
	req, err := b.Get(ctx, id)
	if err != nil {
		return
	}
	b.fanOut(ctx, req, "approval.decide")
	if req.Status == StatusAllowed && b.exec != nil {
		b.startExecutor(req)
	} else {
		b.signal(id)
	}
}

// startExecutor runs the executor for an allowed request on a goroutine
// of its own, tracked so shutdown can wait for it. During a drain it is
// refused before the execution claim: the request stays allowed and
// unclaimed, so the next process's SweepUnexecuted runs it exactly once.
func (b *Bus) startExecutor(req *Request) {
	if b.draining.Load() {
		opsmetrics.IncToolCall("refused_draining")
		logx.For("approval").Warn("legacy execution deferred to the next start: server restarting",
			"approval_id", req.ID, "tool", req.ToolName, "upstream", req.UpstreamName)
		return
	}
	done := b.execs.Add(req.ID)
	go func() {
		defer done()
		b.runExecutor(req)
	}()
}

// runExecutor claims the request, invokes the registered executor on
// execCtx, recovers from a panicking executor, and records an
// outcome_unknown result if the executor returns without persisting one.
func (b *Bus) runExecutor(req *Request) {
	lg := logx.For("approval")
	res, err := b.db.ExecContext(b.execCtx, `INSERT INTO legacy_execution_claims(request_id,state,claimed_at,owner_instance,lease_until)
		VALUES(?,'running',?,?,`+cluster.LeaseUntilSQL(b.db.Dialect)+`) ON CONFLICT(request_id) DO NOTHING`,
		req.ID, time.Now().UnixMilli(), b.cluster.InstanceID())
	if err != nil {
		lg.Error("legacy execution claim failed", "approval_id", req.ID, "err", err.Error())
		return
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return
	}

	// A single deferred recover handles BOTH failure modes: a panicking
	// executor, and an executor that returns (or panics) without ever
	// persisting a result. Either way we record a terminal result so
	// pollers don't spin forever. SetResult is gated on
	// result_executed_at IS NULL, so when the executor DID persist these
	// are no-ops. The writes use a context that outlives execCtx, so an
	// executor cancelled at the drain deadline still gets its record.
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(b.execCtx), recordTimeout)
		defer cancel()
		if r := recover(); r != nil {
			opsmetrics.IncGoroutinePanic(executorLoop)
			lg.Error("legacy executor panic", "approval_id", req.ID, "tool", req.ToolName,
				"panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			if err := b.SetResultState(rctx, req.ID, "", true, fmt.Sprintf("executor panic: %v", r), "outcome_unknown"); err != nil {
				lg.Error("legacy executor: persist panic result failed", "approval_id", req.ID, "err", err.Error())
			}
			return
		}
		cur, err := b.Get(rctx, req.ID)
		if err == nil && cur.Status == StatusAllowed && cur.ResultExecutedAt == 0 {
			reason := "executor returned without persisting result"
			if b.execCtx.Err() != nil {
				reason = "server stopped at the drain deadline while the call ran; outcome unknown, do not repeat"
			}
			if serr := b.SetResultState(rctx, req.ID, "", true, reason, "outcome_unknown"); serr != nil {
				lg.Error("legacy executor: persist fallback result failed", "approval_id", req.ID, "err", serr.Error())
			}
		}
	}()
	b.exec.Execute(b.execCtx, req)
}

// BeginDrain refuses new executor claims: a request allowed from now on
// stays unclaimed and runs once in the next process (SweepUnexecuted).
// Executors already running continue.
func (b *Bus) BeginDrain() { b.draining.Store(true) }

// Draining reports whether BeginDrain was called.
func (b *Bus) Draining() bool { return b.draining.Load() }

// ReleaseWaiters ends in-line Hold waits; their callers get the request as
// it stands. Safe to call more than once.
func (b *Bus) ReleaseWaiters() {
	b.drainMu.Lock()
	defer b.drainMu.Unlock()
	if b.drainCh == nil {
		b.drainCh = make(chan struct{})
	}
	if !b.released {
		b.released = true
		close(b.drainCh)
	}
}

func (b *Bus) drainChan() <-chan struct{} {
	b.drainMu.Lock()
	defer b.drainMu.Unlock()
	if b.drainCh == nil {
		b.drainCh = make(chan struct{})
	}
	return b.drainCh
}

// WaitExecutions waits for running executors until ctx ends (the drain
// deadline). An executor still running then is logged at ERROR by id and
// counted as outcome_unknown, and execCtx is cancelled so its dispatch
// stops; the usual path then records it outcome_unknown, with up to grace
// to do so. Notifier calls (audit rows for those outcomes) get the rest of
// ctx, or grace once ctx has ended. It returns the ids of the executors
// that were still running at the deadline.
func (b *Bus) WaitExecutions(ctx context.Context, grace time.Duration) []string {
	lg := logx.For("approval")
	left := b.execs.Wait(ctx)
	for _, id := range left {
		lg.Error("legacy execution still running at the drain deadline; cancelling it, outcome unknown", "approval_id", id)
		opsmetrics.IncOutcomeUnknown("legacy", "shutdown_deadline")
	}
	b.execCancel()
	gctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if len(left) > 0 {
		if still := b.execs.Wait(gctx); len(still) > 0 {
			lg.Error("legacy executions did not record an outcome before exit; startup recovery marks them outcome_unknown",
				"approval_ids", still)
		}
	}
	nctx := ctx
	if ctx.Err() != nil {
		nctx = gctx
	}
	if pending := b.notifies.Wait(nctx); len(pending) > 0 {
		lg.Warn("approval notifiers still running at exit", "count", len(pending))
	}
	return left
}

// SetResult persists the executed tool's outcome and wakes any pollers
// blocked on this approval. envelope is a JSON blob shaped like an MCP
// CallToolResult; execErr is non-empty only when toolyard itself
// couldn't run the tool (vs. the tool returning a logical error).
//
// The UPDATE is gated on result_executed_at IS NULL so a Decide-spawned
// executor and the recovery sweep can't race — whichever lands first
// wins; the loser is a no-op.
func (b *Bus) SetResult(ctx context.Context, id, envelope string, isError bool, execErr string) error {
	state := "succeeded"
	if isError || execErr != "" {
		state = "failed"
	}
	return b.SetResultState(ctx, id, envelope, isError, execErr, state)
}
func (b *Bus) SetResultState(ctx context.Context, id, envelope string, isError bool, execErr, state string) error {
	// The result and the claim state commit together, so no reader (on a
	// pooled database) sees a recorded result whose claim still says
	// running.
	tx, err := b.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	res, err := tx.ExecContext(ctx,
		`UPDATE approval_requests
            SET result_envelope = ?, result_is_error = ?, result_error = ?, result_executed_at = ?
          WHERE id = ? AND result_executed_at IS NULL`,
		nullStr(envelope), boolInt(isError), nullStr(execErr), now, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE legacy_execution_claims SET state=?,finished_at=?,reason=? WHERE request_id=?`, state, now, execErr, id); err != nil {
			return err
		}
		if b.events != nil {
			executed, err := getTx(ctx, tx, id)
			if err != nil {
				return err
			}
			executed.ExecutionState = state
			if err := b.events.ApprovalEventTx(ctx, tx, executed, EventApprovalExecuted); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if n > 0 {
		b.signal(id)
		if req, gerr := b.Get(ctx, id); gerr == nil {
			b.fanOut(ctx, req, "approval.executed")
		}
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// SweepUnexecuted re-fires the executor for any approval that was
// allowed but whose result was never persisted. Called at startup to
// recover from a crash between "human tapped Allow" and "tool finished
// writing the result", and periodically on the leader of a multi-node
// database. Safe to call multiple times and on several nodes: the executor
// runs only under the execution claim, which one caller wins, and the
// SetResult UPDATE is gated on result_executed_at IS NULL.
func (b *Bus) SweepUnexecuted(ctx context.Context) (int, error) {
	// A persisted claim from a stopped process has an uncertain outcome.
	// An upstream write must never be repeated merely because its receipt
	// is lost. With a single node every running claim is a stopped
	// process's; on a multi-node database only a claim whose lease ended
	// is (a live node renews its own).
	q := `UPDATE legacy_execution_claims SET state='outcome_unknown',reason='Process stopped after dispatch claim; do not repeat' WHERE state='running'`
	if b.multiNode() {
		q += ` AND ` + cluster.LeaseEndedSQL(b.db.Dialect, "lease_until")
	}
	if _, err := b.db.ExecContext(ctx, q); err != nil {
		return 0, err
	}

	// An auto-rule decision is dispatched in line by Hold's caller, and
	// this binary writes its claim with the decision. One that an older
	// binary dispatched without a claim, and left without a result, has an
	// unknown outcome too: it gets an outcome_unknown claim here, so the
	// step below settles it and nothing ever runs it again.
	if _, err := b.db.ExecContext(ctx, `INSERT INTO legacy_execution_claims(request_id,state,claimed_at,reason)
		SELECT id, 'outcome_unknown', CAST(? AS BIGINT), 'In-line auto-approved call left without a result or a claim; do not repeat'
		FROM approval_requests
		WHERE status = 'allowed' AND result_executed_at IS NULL AND COALESCE(decided_via, '') = ?
		  AND id NOT IN (SELECT request_id FROM legacy_execution_claims)
		ON CONFLICT (request_id) DO NOTHING`, time.Now().UnixMilli(), actor.ViaAutoRule); err != nil {
		return 0, err
	}

	uncertain, e := b.db.QueryContext(ctx, `SELECT request_id FROM legacy_execution_claims WHERE state='outcome_unknown' AND request_id IN (SELECT id FROM approval_requests WHERE result_executed_at IS NULL)`)
	if e != nil {
		return 0, e
	}
	var ids []string
	for uncertain.Next() {
		var id string
		if e = uncertain.Scan(&id); e != nil {
			uncertain.Close()
			return 0, e
		}
		ids = append(ids, id)
	}
	uncertain.Close()
	for _, id := range ids {
		if e = b.SetResultState(ctx, id, "", true, "Legacy write outcome is unknown; inspect upstream state and do not repeat", "outcome_unknown"); e != nil {
			return 0, e
		}
		opsmetrics.IncOutcomeUnknown("legacy", "startup_recovery")
	}

	if b.exec == nil {
		return 0, nil
	}
	// An auto-rule decision is never run here (see above).
	rows, err := b.db.QueryContext(ctx,
		`SELECT `+requestSelectColumns+`
         FROM approval_requests
         WHERE status = ? AND result_executed_at IS NULL AND id NOT IN (SELECT request_id FROM legacy_execution_claims)
           AND COALESCE(decided_via, '') <> ?
         ORDER BY decided_at ASC`, StatusAllowed, actor.ViaAutoRule)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var pending []*Request
	for rows.Next() {
		req, err := scanRequest(rows)
		if err != nil {
			return 0, err
		}
		pending = append(pending, req)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, req := range pending {
		b.startExecutor(req)
	}
	return len(pending), nil
}

// DecideByTokenAs verifies a signed decision token and resolves the
// approval it names. Used for one-tap approval from a phone tap that may
// not carry the user session cookie. A token minted by DecisionTokenFor
// attributes the decision to its recipient; an id-only token (Request.
// DecisionToken) decides as an anonymous push tap. The returned Decider
// is what was recorded.
func (b *Bus) DecideByTokenAs(ctx context.Context, token, action string) (*Request, actor.Decider, error) {
	c, err := b.verifyToken(token)
	if err != nil {
		return nil, actor.Decider{}, err
	}
	d := actor.Decider{UserID: c.userID, Via: actor.ViaPushToken}
	req, err := b.DecideAs(ctx, c.approvalID, action, d)
	return req, d, err
}

// VerifyDecisionToken checks a decision token's signature and returns the
// approval it names and, for a bound token, the recipient it was minted
// for (empty for an id-only token). It decides nothing: the API uses it
// when the tap arrives with a signed-in session, so the decision is
// recorded as that person rather than the token's recipient.
func (b *Bus) VerifyDecisionToken(token string) (approvalID, recipientUserID string, err error) {
	c, err := b.verifyToken(token)
	if err != nil {
		return "", "", err
	}
	return c.approvalID, c.userID, nil
}

// DecideByToken is DecideByTokenAs without the recorded Decider.
func (b *Bus) DecideByToken(ctx context.Context, token, action string) (*Request, error) {
	req, _, err := b.DecideByTokenAs(ctx, token, action)
	return req, err
}

// Get fetches an approval by ID, regardless of status.
func (b *Bus) Get(ctx context.Context, id string) (*Request, error) {
	row := b.db.QueryRowContext(ctx,
		`SELECT `+requestSelectColumns+` FROM approval_requests WHERE id = ?`, id)
	req, err := scanRequest(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	_ = b.db.QueryRowContext(ctx, `SELECT state FROM legacy_execution_claims WHERE request_id=?`, id).Scan(&req.ExecutionState)

	return req, nil
}

// CancelByAgent flips a pending approval to cancelled, but only if the
// agent owns it. Used by tools.cancel_my_approval so an AI can withdraw
// its own queue entry without involving the human reviewer. Errors with
// ErrNotPending if the approval is already decided/expired/cancelled,
// or ErrNotFound on missing/wrong-agent.
func (b *Bus) CancelByAgent(ctx context.Context, id, agentID string) (*Request, error) {
	d := actor.Decider{Via: actor.ViaAgentCancel, Ref: agentID}
	existing, err := b.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	personal := existing.PersonalOwner() != ""
	if personal {
		if d.UserID != existing.PersonalOwner() || (d.Via != actor.ViaDashboard && d.Via != actor.ViaDashboardBatch && d.Via != actor.ViaPushToken && d.Via != actor.ViaPasskey && d.Via != actor.ViaSlack) {
			return nil, ErrWrongOwner
		}
		if existing.ExpiresAt <= time.Now().UnixMilli() {
			return existing, ErrNotPending
		}
	}
	res, err := b.db.ExecContext(ctx,
		`UPDATE approval_requests SET status = ?, decided_by = ?, decided_at = ?,
            decided_via = ?, decider_ref = ?
         WHERE id = ? AND status = ? AND agent_id = ?`,
		StatusCancelled, d.Legacy(), time.Now().UnixMilli(), d.Via, d.Ref,
		id, StatusPending, agentID)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		existing, getErr := b.Get(ctx, id)
		if getErr != nil {
			return nil, ErrNotFound
		}
		// Either decided already, expired, or owned by a different agent —
		// uniformly reported as ErrNotPending so callers don't probe other
		// agents' queues.
		if existing.AgentID != agentID {
			return nil, ErrNotFound
		}
		return existing, ErrNotPending
	}
	req, err := b.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	b.signal(id)
	b.fanOut(ctx, req, "approval.cancel")
	return req, nil
}

// ViaSystem is the decided_via of a cancellation toolyard made itself, not
// a person or the agent: CancelBySystem.
const ViaSystem = "system"

// CancelBySystem cancels a pending approval of agentID because toolyard
// took the agent's access away (reason, e.g. "grant revoked"). Unlike
// CancelByAgent it also cancels a personal approval (one only its owner
// may decide): the request can no longer run, whoever would have decided
// it. It is recorded as decided by the system (decided_via "system",
// decider_ref reason), never as withdrawn by the agent. ErrNotPending when
// it was already decided, ErrNotFound for another agent's request.
func (b *Bus) CancelBySystem(ctx context.Context, id, agentID, reason string) (*Request, error) {
	d := actor.Decider{Via: ViaSystem, Ref: reason}
	res, err := b.db.ExecContext(ctx,
		`UPDATE approval_requests SET status = ?, decided_by = ?, decided_at = ?,
            decided_via = ?, decider_ref = ?
         WHERE id = ? AND status = ? AND agent_id = ?`,
		StatusCancelled, d.Legacy(), time.Now().UnixMilli(), d.Via, d.Ref,
		id, StatusPending, agentID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		existing, getErr := b.Get(ctx, id)
		if getErr != nil || existing.AgentID != agentID {
			return nil, ErrNotFound
		}
		return existing, ErrNotPending
	}
	req, err := b.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	b.signal(id)
	b.fanOut(ctx, req, "approval.cancel")
	return req, nil
}

// ListPendingByAgent is the agent-scoped view used by
// tools.list_my_pending_approvals — only returns rows whose agent_id
// matches the caller, never leaks other agents' queues.
func (b *Bus) ListPendingByAgent(ctx context.Context, agentID string) ([]Request, error) {
	if agentID == "" {
		return nil, nil
	}
	rows, err := b.db.QueryContext(ctx,
		`SELECT `+requestSelectColumns+`
         FROM approval_requests WHERE status = ? AND agent_id = ?
         ORDER BY created_at ASC`, StatusPending, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Request
	for rows.Next() {
		req, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *req)
	}
	return out, rows.Err()
}

// CountPendingForAgent is the per-agent budget enforcer: how many
// pendings does this agent currently have outstanding?
func (b *Bus) CountPendingForAgent(ctx context.Context, agentID string) (int, error) {
	if agentID == "" {
		return 0, nil
	}
	row := b.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM approval_requests WHERE status = ? AND agent_id = ?`,
		StatusPending, agentID)
	var n int
	if err := row.Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

func (b *Bus) ListPending(ctx context.Context) ([]Request, error) {
	rows, err := b.db.QueryContext(ctx,
		`SELECT `+requestSelectColumns+`
         FROM approval_requests WHERE status = ? ORDER BY created_at DESC`, StatusPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Request
	for rows.Next() {
		req, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *req)
	}
	return out, rows.Err()
}

// Recent returns up to limit approvals (any status).
// Export returns approval rows for backup, newest first, optionally bounded
// by a created_at window (ms-UTC; 0 = unbounded). Uncapped — callers strip
// the decision_token before serialising.
func (b *Bus) Export(ctx context.Context, since, until int64) ([]Request, error) {
	q := `SELECT ` + requestSelectColumns + ` FROM approval_requests WHERE 1=1`
	var args []any
	if since > 0 {
		q += ` AND created_at >= ?`
		args = append(args, since)
	}
	if until > 0 {
		q += ` AND created_at <= ?`
		args = append(args, until)
	}
	q += ` ORDER BY created_at DESC`
	rows, err := b.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Request{}
	for rows.Next() {
		req, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *req)
	}
	return out, rows.Err()
}

func (b *Bus) Recent(ctx context.Context, limit int) ([]Request, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := b.db.QueryContext(ctx,
		`SELECT `+requestSelectColumns+`
         FROM approval_requests ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Request
	for rows.Next() {
		req, err := scanRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *req)
	}
	return out, rows.Err()
}

// SweepExpired marks pending requests past their expiry as expired and
// fans out a per-row event so dashboard clients drop the stale cards
// without polling.
func (b *Bus) SweepExpired(ctx context.Context) (int, error) {
	now := time.Now().UnixMilli()

	// Capture the rows we're about to expire before the UPDATE so we can
	// fan them out individually afterward.
	rows, err := b.db.QueryContext(ctx,
		`SELECT `+requestSelectColumns+`
         FROM approval_requests WHERE status = ? AND expires_at <= ?`,
		StatusPending, now)
	if err != nil {
		return 0, err
	}
	var expiring []*Request
	for rows.Next() {
		req, serr := scanRequest(rows)
		if serr != nil {
			rows.Close()
			return 0, serr
		}
		expiring = append(expiring, req)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	// decided_via says how the row closed; decided_by stays empty because
	// nobody decided.
	res, err := b.db.ExecContext(ctx,
		`UPDATE approval_requests SET status = ?, decided_via = ? WHERE status = ? AND expires_at <= ?`,
		StatusExpired, actor.ViaExpiry, StatusPending, now)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		// Wake any waiters, here and on other nodes, so they observe the
		// new status.
		b.signalAllLocal()
		b.publishWake(wakeAll)
		// Fan out per row so SSE clients remove the expired cards. Re-Get
		// confirms the row actually expired (vs. a decision that landed in
		// the gap between our SELECT and the UPDATE).
		for _, req := range expiring {
			if cur, gerr := b.Get(ctx, req.ID); gerr == nil && cur.Status == StatusExpired {
				b.fanOut(ctx, cur, "approval.expire")
			}
		}
	}
	return int(n), nil
}

// RunSweeper periodically expires pending approvals.
func (b *Bus) RunSweeper(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := b.SweepExpired(ctx); err != nil {
				if ctx.Err() == nil {
					logx.For("approval").Error("approval sweep failed", "err", err.Error())
				}
			} else {
				opsmetrics.SetLoopLastSuccess(SweeperLoop, time.Now())
				if n > 0 {
					logx.For("approval").Info("approval sweep expired requests", "count", n)
				}
			}
		}
	}
}

// signal wakes the waiters of approval id on every node: this one at
// once, the others through the cluster.
func (b *Bus) signal(id string) {
	b.signalLocal(id)
	b.publishWake(id)
}

// signalLocal wakes this node's waiter of approval id.
// The check and the close happen under b.mu, so a local signal and one
// from another node never both close the channel.
func (b *Bus) signalLocal(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	w, ok := b.waiters[id]
	if !ok {
		return
	}
	select {
	case <-w.done:
	default:
		close(w.done)
	}
}

// fanOut calls every notifier on a goroutine of its own. A notifier gets
// the caller's context values without its cancellation (a dashboard click
// returns before the audit row, push and chat message are written),
// bounded by notifierTimeout. A panic is recovered, logged at ERROR and
// counted. Shutdown waits for running notifiers (WaitExecutions).
func (b *Bus) fanOut(ctx context.Context, req *Request, eventType string) {
	base := context.WithoutCancel(ctx)
	for _, n := range b.notifiers {
		done := b.notifies.Add(eventType)
		goroutines.Go(notifierLoop, func() {
			defer done()
			nctx, cancel := context.WithTimeout(base, notifierTimeout)
			defer cancel()
			n.OnApproval(nctx, req, eventType)
		})
	}
}

// ---- Ed25519 token plumbing -------------------------------------------------
//
// A decision token is base64url(sig ‖ payload). Two payload formats:
//
//   - id-only (Request.DecisionToken, minted at create): payload = id.
//     A tap through it is recorded as an anonymous push tap.
//   - bound (DecisionTokenFor): payload = boundTokenPrefix ‖ id ‖ 0x1f ‖
//     recipient user id. The signature covers the recipient, so a tap is
//     attributed to that user and a token minted for one person cannot
//     be re-labelled for another.
//
// Ids are "ap_<uuid>", so an id-only payload never starts with the bound
// prefix. Both formats are accepted until the approvals they name expire.

const (
	boundTokenPrefix = "b1\x1f"
	tokenSep         = 0x1f
)

// tokenClaims is what a verified token asserts.
type tokenClaims struct {
	approvalID string
	userID     string // empty for an id-only token
}

// signToken returns the id-only token so the dashboard/phone can carry an
// approval ID that the server can verify without a session round-trip.
func (b *Bus) signToken(id string) string {
	return b.sign([]byte(id))
}

// DecisionTokenFor mints a decision token for one recipient: a tap
// through it is recorded as that user's push_token decision. An empty
// recipient yields the id-only token.
func (b *Bus) DecisionTokenFor(approvalID, recipientUserID string) string {
	if recipientUserID == "" {
		return b.signToken(approvalID)
	}
	return b.sign([]byte(boundTokenPrefix + approvalID + string(rune(tokenSep)) + recipientUserID))
}

func (b *Bus) sign(payload []byte) string {
	sig := ed25519.Sign(b.signKey, payload)
	out := make([]byte, 0, len(sig)+len(payload))
	out = append(out, sig...)
	out = append(out, payload...)
	return base64.RawURLEncoding.EncodeToString(out)
}

func (b *Bus) verifyToken(token string) (tokenClaims, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(raw) < ed25519.SignatureSize+1 {
		return tokenClaims{}, errors.New("malformed approval token")
	}
	sig := raw[:ed25519.SignatureSize]
	payload := raw[ed25519.SignatureSize:]
	if !ed25519.Verify(b.verifyKey, payload, sig) {
		return tokenClaims{}, errors.New("invalid approval signature")
	}
	prefix := []byte(boundTokenPrefix)
	if len(payload) > len(prefix) && subtle.ConstantTimeCompare(payload[:len(prefix)], prefix) == 1 {
		rest := payload[len(prefix):]
		i := bytes.IndexByte(rest, tokenSep)
		if i <= 0 || i == len(rest)-1 {
			return tokenClaims{}, errors.New("malformed approval token")
		}
		return tokenClaims{approvalID: string(rest[:i]), userID: string(rest[i+1:])}, nil
	}
	return tokenClaims{approvalID: string(payload)}, nil
}

func loadOrCreateSigningKey(ctx context.Context, db *store.DB) (ed25519.PrivateKey, ed25519.PublicKey, error) {
	// One key for every replica, also when two start on a new database.
	priv, pub, err := store.LoadOrCreateServerKey(ctx, db, signingKeyPurpose, func() ([]byte, []byte, error) {
		pubKey, privKey, err := ed25519.GenerateKey(rand.Reader)
		return []byte(privKey), []byte(pubKey), err
	})
	if err != nil {
		return nil, nil, err
	}
	return ed25519.PrivateKey(priv), ed25519.PublicKey(pub), nil
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
