package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// HeaderFunc provides dynamic per-request HTTP headers. Used by remote
// upstreams to attach an OAuth Authorization: Bearer header that may
// rotate while the connection is alive.
type HeaderFunc func(ctx context.Context) map[string]string

// UpstreamConfig describes one configured upstream MCP server. The
// HeaderFunc field is in-memory only — it is wired by the upstreams
// package when an OAuth client + token are registered.
type UpstreamConfig struct {
	Name      string            `json:"name"`
	Transport string            `json:"transport"` // "stdio" | "http"
	Command   string            `json:"command,omitempty"`
	Args      []string          `json:"args,omitempty"`
	URL       string            `json:"url,omitempty"`
	Env       map[string]string `json:"env,omitempty"`

	// HeaderFunc, when non-nil on an http transport, is invoked per
	// request to obtain Authorization (and any other) headers. Populated
	// by the upstreams.Service when an OAuth client is registered.
	HeaderFunc HeaderFunc `json:"-"`

	// EnvFunc, when non-nil on a stdio transport, is invoked at dial time
	// to build the subprocess environment. It mirrors HeaderFunc: the
	// upstreams package installs a closure that resolves secret:// refs in
	// Env to their decrypted values. A resolution error fails the dial
	// (naming the missing secret). Because resume() re-dials with the
	// stored cfg, secret rotation applies automatically on next reconnect.
	EnvFunc func(ctx context.Context) (map[string]string, error) `json:"-"`

	// IdentityHeader, when non-empty on an http transport, names the header
	// that carries the caller's per-person identity key (see
	// IdentityResolver) on every tools/call. A call whose caller has no key
	// is refused. initialize, tools/list and reconnects never carry it.
	IdentityHeader string `json:"identity_header,omitempty"`

	// PerUser marks an http upstream whose users each sign in with their
	// own account (see peruser.go). The gateway opens one connection per
	// (upstream, user); HeaderFunc is called with the user on ctx
	// (UpstreamUser) and must return that person's bearer or nothing.
	PerUser bool `json:"per_user,omitempty"`
	// PerUserAuth answers who has connected a PerUser upstream. Required
	// when PerUser is set; populated by the upstreams package.
	PerUserAuth PerUserAuth `json:"-"`

	// ProtocolVersion is the MCP version the connection asks for (in
	// memory only; the gateway sets it from Options.UpstreamProtocol).
	// Empty asks for 2025-11-25, the version every upstream spoke before
	// 2026-07-28 support, so upstream behaviour does not change.
	// ProtocolAuto lets an http upstream move to 2026-07-28 when it
	// supports it (see requestedProtocol).
	ProtocolVersion string `json:"-"`
}

// ProtocolAuto is the UpstreamConfig.ProtocolVersion (and the
// -upstream-protocol value) that lets an http upstream use the 2026-07-28
// protocol when it offers it, and 2025-11-25 otherwise.
const ProtocolAuto = "auto"

// requestedProtocol is the version a dial asks for. An http upstream in
// auto mode asks for none at its first dial, so mcp-go sends
// server/discover and falls back to initialize when the server does not
// know it; later dials ask for the version that dial settled on
// (upstream.settled), which skips the probe for a 2025-11-25 server.
// stdio stays on 2025-11-25 even in auto mode: a subprocess that ignores
// unknown methods would hold every dial for the discover timeout.
func requestedProtocol(cfg UpstreamConfig) string {
	switch cfg.ProtocolVersion {
	case "":
		return mcp.LATEST_LEGACY_PROTOCOL_VERSION
	case ProtocolAuto:
		if cfg.Transport == "stdio" {
			return mcp.LATEST_LEGACY_PROTOCOL_VERSION
		}
		return ""
	}
	return cfg.ProtocolVersion
}

type upstream struct {
	cfg UpstreamConfig

	// userID is set on a per_user upstream's connections: the one person
	// whose bearer this connection carries. Empty on a shared upstream.
	userID string

	// pool is a back-pointer to the owning Gateway, used for admission
	// control on resume() (LRU eviction when the live-upstream cap is
	// hit). May be nil in tests that construct upstreams directly.
	pool *Gateway

	// mu guards the client field and the circuit-breaker state. It is
	// held only for short reads and writes, never across a dial or while
	// looking at another connection, so no two connection locks are ever
	// nested (pool admission reads every connection's state). It is NOT
	// held during tool RPCs — mcp-go transports are explicitly
	// goroutine-safe.
	mu     sync.Mutex
	client *client.Client // nil when suspended
	// active pins the transport from before a lazy dial through RPC
	// completion. Pool pressure and idle sweeps cannot cancel these calls.
	active int

	// dialMu serialises resume(): one goroutine dials while the others
	// wait and find the connection live. It is held across the dial and
	// across pool admission, with mu released.
	dialMu sync.Mutex

	// retired is set when the connection was dropped from its pool (a
	// per-user connection whose person disconnected, re-authenticated or
	// was rejected). A retired connection never dials again; a call that
	// still holds it gets errRetired and resolves the replacement.
	retired atomic.Bool

	// lastUsed is unix nanos of the most recent callTool (or the time
	// the upstream connected, whichever is later). The idle sweeper
	// reads this to decide when to suspend. Initialised to time.Now()
	// in newUpstream so a never-called upstream ages naturally.
	lastUsed atomic.Int64

	// cachedTools holds the most-recent tool list. Kept across
	// suspend/resume so the gateway catalog stays populated while
	// the subprocess is idle-killed.
	cachedToolsMu sync.RWMutex
	cachedTools   []mcp.Tool

	// Circuit-breaker state, guarded by mu. When a dial fails we refuse
	// to re-dial until nextRetryAt, so a wedged stdio command (or a dead
	// remote) fails fast in microseconds instead of eating the 180s
	// connect timeout on every single call. Backoff resets on a
	// successful resume.
	consecutiveFailures int
	nextRetryAt         time.Time
	lastDialErr         error

	// recoveries counts the times the remote forgot our session and we
	// re-established it under a tool call (see callTool). Surfaced through
	// Gateway.SessionRecoveries.
	recoveries atomic.Int64

	// modern is set when the live client speaks 2026-07-28 or later: every
	// call is one stateless POST, with no session to lose and nothing to
	// keep alive, so the connection stays out of the live pool and the
	// idle sweep (pooled), and a rejected call is never treated as a lost
	// session.
	modern atomic.Bool

	// settled is the version an auto-mode dial negotiated, asked for
	// again on the next dial (requestedProtocol). Guarded by dialMu.
	settled string

	// selfDescription is what the upstream said about itself at its last
	// initialize (initDescription): the fallback server description when
	// the admin wrote none (server_descriptions.go).
	selfDescription atomic.Value // string
}

// pooled reports whether the connection counts against the live-upstream
// cap and is suspended when idle. A 2026-07-28 connection holds no
// session and no subprocess, so suspending it frees nothing.
func (u *upstream) pooled() bool { return !u.modern.Load() }

// forgetSettled makes the next dial probe the protocol again instead of
// asking for the version an earlier dial settled on.
func (u *upstream) forgetSettled() {
	u.dialMu.Lock()
	u.settled = ""
	u.dialMu.Unlock()
}

// withoutForwardedKey drops any forwarded identity key from ctx. The
// upstream's own protocol traffic (initialize, tools/list, a re-dial after
// an idle suspend) runs under the gateway's shared credentials only; a
// caller's key rides on that caller's tools/call and nothing else.
func withoutForwardedKey(ctx context.Context) context.Context {
	if _, ok := ForwardedKey(ctx); !ok {
		return ctx
	}
	return context.WithValue(ctx, forwardedKeyKey{}, "")
}

// newUpstream connects to one upstream MCP server using the configured transport.
func newUpstream(ctx context.Context, cfg UpstreamConfig) (*upstream, error) {
	ctx = withoutCallNote(withoutForwardedKey(ctx))
	var c *client.Client
	switch cfg.Transport {
	case "stdio":
		if cfg.Command == "" {
			return nil, errors.New("stdio upstream requires command")
		}
		// Resolve the subprocess environment. When EnvFunc is set (secrets
		// broker wired) it yields the env with secret:// refs decrypted; a
		// resolution failure fails the dial naming the missing secret. When
		// unset we fall back to the raw cfg.Env.
		env := cfg.Env
		if cfg.EnvFunc != nil {
			resolved, err := cfg.EnvFunc(ctx)
			if err != nil {
				return nil, fmt.Errorf("stdio upstream %s: resolve env: %w", cfg.Name, err)
			}
			env = resolved
		}
		envSlice := make([]string, 0, len(env))
		for k, v := range env {
			envSlice = append(envSlice, k+"="+v)
		}
		stdio, err := client.NewStdioMCPClient(cfg.Command, envSlice, cfg.Args...)
		if err != nil {
			return nil, fmt.Errorf("stdio upstream %s: %w", cfg.Name, err)
		}
		c = stdio
	case "http", "streamable-http", "":
		if cfg.URL == "" {
			return nil, errors.New("http upstream requires url")
		}
		// Always set: it keeps the call note header toolyard's own.
		hc, err := client.NewStreamableHttpClient(cfg.URL,
			transport.WithHTTPHeaderFunc(transport.HTTPHeaderFunc(callNoteHeaders(cfg.HeaderFunc))))
		if err != nil {
			return nil, fmt.Errorf("http upstream %s: %w", cfg.Name, err)
		}
		c = hc
	default:
		return nil, fmt.Errorf("unsupported transport %q", cfg.Transport)
	}
	// A job's calls carry a progress token; the upstream's progress
	// notifications are recorded on the job (jobs_tools.go).
	c.OnNotification(routeUpstreamProgress)

	// First-run starts that need to npm/pnpm/uv install can take well over a
	// minute. We give the connect a generous deadline; once the package cache
	// is warm subsequent runs return in seconds.
	startCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	if err := c.Start(startCtx); err != nil {
		return nil, fmt.Errorf("start upstream %s: %w", cfg.Name, err)
	}
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = requestedProtocol(cfg)
	initReq.Params.ClientInfo = mcp.Implementation{Name: "toolyard-gateway", Version: "0.1.0"}
	initRes, err := c.Initialize(startCtx, initReq)
	if err != nil {
		// A server that answers the probe with UNSUPPORTED_PROTOCOL_VERSION
		// and lists only session-based versions (an mcp-go v1 server
		// restricted with WithStreamableHTTPProtocolVersions) knows
		// 2026-07-28 but will not speak it, and mcp-go returns that error
		// without trying initialize: ask for 2025-11-25 once.
		requested := initReq.Params.ProtocolVersion
		if !mcp.IsUnsupportedProtocolVersion(err) || (requested != "" && !mcp.IsModernProtocol(requested)) {
			return nil, fmt.Errorf("init upstream %s: %w", cfg.Name, err)
		}
		initReq.Params.ProtocolVersion = mcp.LATEST_LEGACY_PROTOCOL_VERSION
		if initRes, err = c.Initialize(startCtx, initReq); err != nil {
			return nil, fmt.Errorf("init upstream %s: %w", cfg.Name, err)
		}
	}
	u := &upstream{cfg: cfg, client: c}
	u.selfDescription.Store(initDescription(initRes))
	negotiated := c.ProtocolVersion()
	u.modern.Store(mcp.IsModernProtocol(negotiated))
	if cfg.ProtocolVersion == ProtocolAuto {
		u.settled = negotiated
	}
	u.lastUsed.Store(time.Now().UnixNano())
	return u, nil
}

// label names the upstream in log lines: the server, plus the user on a
// per_user connection.
func (u *upstream) label() string {
	if u.userID == "" {
		return u.cfg.Name
	}
	return u.cfg.Name + "[user " + u.userID + "]"
}

// listToolsLive dials the upstream if it is not connected and fetches its
// tool catalog over the live session. Used for a per_user connection that
// was created suspended and has no cache yet.
func (u *upstream) listToolsLive(ctx context.Context) ([]mcp.Tool, error) {
	if err := u.lease(ctx); err != nil {
		return nil, err
	}
	defer u.release()
	if _, err := u.liveClient(); err != nil {
		return nil, err
	}
	return u.listTools(ctx)
}

// listTools fetches the upstream's tool catalog. When the upstream is
// suspended it returns the cached tool list so the gateway catalog stays
// populated without restarting the subprocess.
func (u *upstream) listTools(ctx context.Context) ([]mcp.Tool, error) {
	u.mu.Lock()
	c := u.client
	u.mu.Unlock()

	if c == nil {
		u.cachedToolsMu.RLock()
		defer u.cachedToolsMu.RUnlock()
		if u.cachedTools != nil {
			return u.cachedTools, nil
		}
		return nil, errors.New("upstream is suspended and has no cached tools")
	}

	res, err := c.ListTools(withoutCallNote(withoutForwardedKey(ctx)), mcp.ListToolsRequest{})
	if err != nil {
		return nil, err
	}
	u.cachedToolsMu.Lock()
	u.cachedTools = res.Tools
	u.cachedToolsMu.Unlock()
	return res.Tools, nil
}

// toolsSnapshot is the catalog the last tools/list returned (nil before
// the first one). listTools replaces the slice and never edits it.
func (u *upstream) toolsSnapshot() []mcp.Tool {
	u.cachedToolsMu.RLock()
	defer u.cachedToolsMu.RUnlock()
	return u.cachedTools
}

// refreshTools reads the catalog again over the live client. live is
// false when the connection is suspended or retired, and then nothing is
// sent. The read holds the connection like a call, so the idle sweep and
// the pool leave it open meanwhile, but it does not move lastUsed: a
// refresh is not use and never keeps a connection from going idle.
//
// An upstream that restarted (often the very moment its catalog changed)
// no longer knows our session; that is recovered as in callTool and the
// catalog read once more, so a rarely called upstream's new tools still
// show up.
func (u *upstream) refreshTools(ctx context.Context) (tools []mcp.Tool, live bool, err error) {
	u.mu.Lock()
	c := u.client
	if c == nil || u.retired.Load() {
		u.mu.Unlock()
		return nil, false, nil
	}
	u.active++
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.active--
		u.mu.Unlock()
		if u.pool != nil {
			u.pool.trimIdlePool(u)
		}
	}()
	tools, err = u.listTools(ctx)
	reason, ok := sessionErrorReason(err)
	if !ok || u.modern.Load() {
		return tools, true, err
	}
	idle := u.lastUsed.Load()
	if rerr := u.recoverSession(c, reason); rerr != nil {
		return nil, true, fmt.Errorf("session lost (%s) and reconnect failed: %w", reason, rerr)
	}
	// The re-dial reset the idle clock, and a refresh is not use. (A call
	// that ran entirely inside the re-dial loses its mark too; at worst
	// the connection is suspended early and the next call dials again.)
	u.lastUsed.Store(idle)
	tools, err = u.listTools(ctx)
	return tools, true, err
}

// callTool dispatches a forwarded call to the upstream. If the upstream is
// currently suspended (idle-killed) it is restarted transparently before the
// call is dispatched. mcp-go transports multiplex concurrent requests
// internally, so we do not serialize callers — multiple agents can hit the
// same upstream in parallel.
//
// A stateful streamable-HTTP server can forget the shared session (idle
// timeout, max age, a restart) and then reject every request on it before
// any tool runs. That is recovered here: the dead session is replaced and
// the call retried once. Only a session rejection qualifies; a tool error,
// a timeout or any other transport failure is returned as is, since the
// tool may already have run.
func (u *upstream) callTool(ctx context.Context, name string, args map[string]any) (*mcp.CallToolResult, error) {
	if err := u.lease(ctx); err != nil {
		return nil, err
	}
	defer u.release()
	u.lastUsed.Store(time.Now().UnixNano())

	c, err := u.liveClient()
	if err != nil {
		return nil, err
	}
	req := mcp.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	meta, forget := upstreamProgressMeta(ctx)
	defer forget()
	req.Params.Meta = meta
	// The connection is up: the call note, if the tool asks for one, is made
	// now, and made again for the retry below.
	noted, err := freshCallNote(ctx)
	if err != nil {
		return nil, err
	}
	res, err := c.CallTool(noted, req)
	if err == nil {
		return res, nil
	}
	reason, ok := sessionErrorReason(err)
	if !ok {
		return nil, err
	}
	if u.modern.Load() {
		// A 2026-07-28 connection has no session: mcp-go maps any HTTP 404
		// (such as a modern METHOD_NOT_FOUND) to ErrSessionTerminated,
		// which must not cost a re-dial and a second attempt. A 400 that
		// asks for a session means the server went back to 2025-11-25 (a
		// rollback): dial it again with a fresh probe.
		if errors.Is(err, transport.ErrSessionTerminated) {
			return nil, err
		}
		u.forgetSettled()
		reason = "server asks for a session again"
	}
	if rerr := u.recoverSession(c, reason); rerr != nil {
		return nil, fmt.Errorf("upstream %s: session lost (%s) and reconnect failed: %w", u.cfg.Name, reason, rerr)
	}
	c, err = u.liveClient()
	if err != nil {
		return nil, err
	}
	// Same ctx as the first attempt: the forwarded identity key (if any)
	// rides on this retry exactly as it did on the rejected request.
	if noted, err = freshCallNote(ctx); err != nil {
		return nil, err
	}
	return c.CallTool(noted, req)
}

// liveClient returns the connected client, re-dialing first when the
// upstream is suspended (idle-killed, or retired by recoverSession).
func (u *upstream) liveClient() (*client.Client, error) {
	u.mu.Lock()
	c := u.client
	u.mu.Unlock()
	if c != nil {
		return c, nil
	}
	// Use a background context so a short per-call deadline doesn't abort
	// the reconnect — npm needs up to a minute on a warm cache, longer on
	// a cold one.
	resumeCtx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	if err := u.resume(resumeCtx); err != nil {
		return nil, fmt.Errorf("reconnect upstream %s: %w", u.cfg.Name, err)
	}
	u.mu.Lock()
	c = u.client
	u.mu.Unlock()
	if c == nil {
		return nil, fmt.Errorf("upstream %s: client unavailable after reconnect", u.cfg.Name)
	}
	return c, nil
}

// sessionRejections are the exact messages a streamable-HTTP transport
// sends, as JSON-RPC -32000 with HTTP 400, when it turns a request away
// for want of a live session, before any tool runs. mcp-go maps no code
// for -32000 and hands the message over as a bare error, so the message
// is compared whole (case-insensitively), never as a substring. A tool's
// own error can't reach this list: a handler error is -32603, and any
// standard code is excluded first (see standardRPCErrors).
var sessionRejections = map[string]bool{
	"invalid session or missing initialization":      true, // beknown-services mcp-server
	"bad request: server not initialized":            true, // @modelcontextprotocol/sdk
	"bad request: mcp-session-id header is required": true, // @modelcontextprotocol/sdk
}

// standardRPCErrors are the sentinels mcp-go wraps a JSON-RPC error in
// when its code is one of the standard ones (-32700…-32603 and its own
// -32800/-32002). Those are method- or handler-level failures: the tool
// may already have run, so none of them is ever a reason to retry.
var standardRPCErrors = []error{
	mcp.ErrParseError, mcp.ErrInvalidRequest, mcp.ErrMethodNotFound, mcp.ErrInvalidParams,
	mcp.ErrInternalError, mcp.ErrRequestInterrupted, mcp.ErrResourceNotFound,
}

// sessionErrorReason reports whether err means the upstream rejected the
// request at the transport because our session is invalid or gone, i.e.
// before running the tool: mcp-go's sentinel for a 404 on a session
// request, or one of the exact -32000 rejections. The reason is a fixed
// phrase safe to log.
func sessionErrorReason(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	if errors.Is(err, transport.ErrSessionTerminated) {
		return "session terminated (404)", true
	}
	for _, std := range standardRPCErrors {
		if errors.Is(err, std) {
			return "", false
		}
	}
	var elicit mcp.URLElicitationRequiredError
	if errors.As(err, &elicit) {
		return "", false
	}
	if sessionRejections[rejectionMessage(err)] {
		return "session rejected (400)", true
	}
	return "", false
}

// rejectionMessage strips what mcp-go wraps around a rejected request so
// the upstream's own message can be compared whole. A parsed JSON-RPC
// error body arrives bare; a plain-text 400 body arrives as "transport
// error: request failed with status 400: <body>". Any other status keeps
// its prefix and so never matches.
func rejectionMessage(err error) string {
	s := strings.ToLower(strings.TrimSpace(err.Error()))
	s = strings.TrimPrefix(s, "transport error: ")
	s = strings.TrimPrefix(s, "request failed with status 400: ")
	return strings.TrimSpace(s)
}

// sessionRetireGrace is how long a retired client stays open after its
// session was found dead. Closing it at once would cancel the requests
// other callers still have in flight on it; they must get the upstream's
// own rejection (and recover the same way) or, if one is genuinely
// executing, finish. Nothing new is sent on a retired client.
const sessionRetireGrace = 30 * time.Second

// recoverSession replaces the client whose session the upstream no longer
// recognises. Callers that failed on the same client at the same time
// collapse into one re-dial: the first to arrive retires it (so resume has
// something to do), the rest find it already retired and just join the
// resume, which serialises on u.mu and returns as soon as the connection
// is live. The re-dial runs through the same circuit breaker and backoff
// as an idle-kill restart; no lock is held while the old client closes.
func (u *upstream) recoverSession(dead *client.Client, reason string) error {
	u.mu.Lock()
	retire := u.client == dead
	if retire {
		u.client = nil
	}
	u.mu.Unlock()
	if retire {
		u.recoveries.Add(1)
		log.Printf("upstream-session-recover: %q re-establishing session: %s", u.cfg.Name, reason)
		name := u.cfg.Name
		time.AfterFunc(sessionRetireGrace, func() { closeWithTimeout(name, dead, 5*time.Second) })
	}
	resumeCtx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	return u.resume(resumeCtx)
}

// suspend closes the subprocess but keeps the upstream's catalog entry and
// tool cache intact. The upstream restarts automatically on the next callTool.
func (u *upstream) suspend() bool {
	if !u.pooled() {
		return false
	}
	u.mu.Lock()
	if u.active != 0 || u.client == nil {
		u.mu.Unlock()
		return false
	}
	c := u.client
	u.client = nil
	u.mu.Unlock()
	if c != nil {
		// Close OUTSIDE u.mu: a hung stdio child would otherwise block
		// this upstream's callers and — when suspend() is the LRU
		// eviction victim — the whole admission path in acquireSlot.
		closeWithTimeout(u.cfg.Name, c, 5*time.Second)
	}
	return true
}

// lease protects both admission/dial and dispatch. Forced retirement and
// shutdown still close the client; their transport errors are not retried.
func (u *upstream) lease(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.retired.Load() {
		return errRetired
	}
	u.active++
	return nil
}

func (u *upstream) release() {
	u.mu.Lock()
	u.active--
	u.lastUsed.Store(time.Now().UnixNano())
	u.mu.Unlock()
	if u.pool != nil {
		u.pool.trimIdlePool(u)
	}
}

// closeWithTimeout closes a transport off the caller's goroutine (and
// off the upstream lock). A wedged stdio child or a remote that never
// ACKs shutdown would otherwise block indefinitely. On timeout we log a
// WARN and abandon the goroutine; the OS reaps any child when the
// gateway process exits.
func closeWithTimeout(name string, c io.Closer, timeout time.Duration) {
	done := make(chan error, 1)
	go func() { done <- c.Close() }()
	select {
	case err := <-done:
		if err != nil {
			log.Printf("upstream-close: %q close error: %v", name, err)
		}
	case <-time.After(timeout):
		log.Printf("upstream-close-timeout: WARN %q did not close within %s; abandoning", name, timeout)
	}
}

// errRetired is what a dropped connection answers instead of dialling.
var errRetired = errors.New("upstream connection retired")

// retire marks the connection dropped from its pool and closes it.
func (u *upstream) retire() {
	u.retired.Store(true)
	_ = u.close()
}

// resume reconnects a suspended upstream. Safe to call concurrently:
// dialMu ensures only one goroutine does the work; subsequent callers
// return once the connection is live.
//
// Before reconnecting we ask the pool for a slot — if the live-upstream
// cap is full, the least-recently-used live upstream is suspended to make
// room. This is the load-bearing piece of the pool: any upstream can be
// transparently re-dialed on next use, so eviction is free. Admission
// reads other connections' state, so it runs with this connection's mu
// released: two connections resuming at once never wait on each other's
// locks.
func (u *upstream) resume(ctx context.Context) error {
	u.dialMu.Lock()
	defer u.dialMu.Unlock()
	if u.retired.Load() {
		return errRetired
	}
	u.mu.Lock()
	if u.client != nil {
		u.mu.Unlock()
		return nil // already running
	}
	// Circuit breaker: while a recent dial failure's backoff window is
	// still open, fail fast with the last error rather than re-dialing.
	if !u.nextRetryAt.IsZero() && time.Now().Before(u.nextRetryAt) {
		err := fmt.Errorf("upstream %s in backoff for %s after %d failures: %w",
			u.cfg.Name, time.Until(u.nextRetryAt).Round(time.Second),
			u.consecutiveFailures, u.lastDialErr)
		u.mu.Unlock()
		return err
	}
	u.mu.Unlock()

	if u.pool != nil && u.pooled() {
		u.pool.acquireSlot(u)
	}
	cfg := u.cfg
	if cfg.ProtocolVersion == ProtocolAuto && u.settled != "" {
		cfg.ProtocolVersion = u.settled
	}
	fresh, err := newUpstream(ctx, cfg)

	u.mu.Lock()
	defer u.mu.Unlock()
	if err != nil {
		u.consecutiveFailures++
		u.lastDialErr = err
		u.nextRetryAt = time.Now().Add(upstreamBackoff(u.consecutiveFailures))
		return err
	}
	if u.retired.Load() {
		// Dropped while dialling: do not keep a connection the pool no
		// longer tracks.
		closeWithTimeout(u.label(), fresh.client, 5*time.Second)
		return errRetired
	}
	u.client = fresh.client
	u.modern.Store(fresh.modern.Load())
	u.selfDescription.Store(fresh.selfDesc())
	if u.cfg.ProtocolVersion == ProtocolAuto {
		// What this dial negotiated, even when it asked for the cached
		// version: a server that went back to 2025-11-25 is then asked
		// for that next time, with no probe.
		u.settled = fresh.client.ProtocolVersion()
	}
	u.consecutiveFailures = 0
	u.nextRetryAt = time.Time{}
	u.lastDialErr = nil
	u.lastUsed.Store(time.Now().UnixNano()) // reset idle clock after reconnect
	return nil
}

// upstreamBackoff returns how long to wait before re-dialing an upstream
// after N consecutive dial failures: 10s, 30s, 2m, 10m, then capped at
// 30m. Mirrors the refresher backoff idiom in internal/oauth.
func upstreamBackoff(failures int) time.Duration {
	switch failures {
	case 0:
		return 0
	case 1:
		return 10 * time.Second
	case 2:
		return 30 * time.Second
	case 3:
		return 2 * time.Minute
	case 4:
		return 10 * time.Minute
	default:
		return 30 * time.Minute
	}
}

// inBackoff reports whether the upstream is currently suspended and within
// its circuit-breaker backoff window (a recent dial failed and the retry
// window hasn't elapsed). Surfaced via /v1/health.
func (u *upstream) inBackoff() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.client == nil && !u.nextRetryAt.IsZero() && time.Now().Before(u.nextRetryAt)
}

// suspended reports whether the upstream's subprocess is currently killed.
func (u *upstream) suspended() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.client == nil
}

// idleSince returns how long ago this upstream last served a tool call (or
// was first connected, whichever is more recent).
func (u *upstream) idleSince() time.Duration {
	return time.Since(time.Unix(0, u.lastUsed.Load()))
}

func (u *upstream) close() error {
	if u == nil {
		return nil
	}
	u.mu.Lock()
	c := u.client
	u.client = nil
	u.mu.Unlock()
	if c == nil {
		return nil
	}
	closeWithTimeout(u.cfg.Name, c, 5*time.Second)
	return nil
}
