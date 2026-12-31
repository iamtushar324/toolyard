package gateway

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tusharbhardwaj/toolyard/internal/actor"
	"github.com/tusharbhardwaj/toolyard/internal/approval"
	"github.com/tusharbhardwaj/toolyard/internal/audit"
	"github.com/tusharbhardwaj/toolyard/internal/callnote"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/jobs"
	"github.com/tusharbhardwaj/toolyard/internal/memory"
	"github.com/tusharbhardwaj/toolyard/internal/policy"
	"github.com/tusharbhardwaj/toolyard/internal/realtime"
	"github.com/tusharbhardwaj/toolyard/internal/sealbox"
	"github.com/tusharbhardwaj/toolyard/internal/store"
	"github.com/tusharbhardwaj/toolyard/internal/store/storetest"
)

// noteRequest is one HTTP request the note upstream received.
type noteRequest struct {
	method string // JSON-RPC method
	tool   string
	args   map[string]any
	notes  []string // every value of the call note header
	static string   // the header the upstream's own config sets
}

// noteUpstream is a real streamable-HTTP MCP server whose tools carry the
// marks of callnote.go. It keeps every request it saw.
type noteUpstream struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []noteRequest
	// slowInit delays the answer to initialize; ready is when the last
	// delay was over. lose is how many tools/call requests are answered as
	// if the server had forgotten the session.
	slowInit time.Duration
	ready    time.Time
	lose     int
}

const staticHeader = "X-Static"

func newNoteUpstream(t *testing.T) *noteUpstream {
	t.Helper()
	m := server.NewMCPServer("rel", "1.0.0")
	add := func(name string, meta map[string]any) {
		tool := mcp.NewTool(name, mcp.WithDescription("test tool "+name), mcp.WithString("service"), mcp.WithNumber("replicas"))
		if meta != nil {
			tool.Meta = mcp.NewMetaFromMap(meta)
		}
		m.AddTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ran " + name), nil
		})
	}
	add("get_plain", nil)
	add("get_report", map[string]any{CallNoteMeta: true})
	add("run_export", map[string]any{CallNoteMeta: true})
	add("start_release", map[string]any{CallNoteMeta: true, ProtectMeta: "ask"})
	add("remove_release", map[string]any{ProtectMeta: "human"})
	add("get_odd", map[string]any{ProtectMeta: "a word toolyard does not know"})
	inner := server.NewStreamableHTTPServer(m)
	u := &noteUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var msg struct {
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &msg)
		u.mu.Lock()
		u.seen = append(u.seen, noteRequest{
			method: msg.Method, tool: msg.Params.Name, args: msg.Params.Arguments,
			notes: append([]string(nil), r.Header.Values(callnote.Header)...), static: r.Header.Get(staticHeader),
		})
		slow, lost := time.Duration(0), false
		switch {
		case msg.Method == "initialize":
			slow = u.slowInit
		case msg.Method == "tools/call" && u.lose > 0:
			u.lose--
			lost = true
		}
		u.mu.Unlock()
		if lost {
			http.NotFound(w, r)
			return
		}
		if slow > 0 {
			time.Sleep(slow)
			u.mu.Lock()
			u.ready = time.Now()
			u.mu.Unlock()
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

// calls returns the tools/call requests, and fails when any other request
// carried a note.
func (u *noteUpstream) calls(t *testing.T) []noteRequest {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	var out []noteRequest
	for _, r := range u.seen {
		// (The DELETE that ends a session has no JSON-RPC method and no
		// configured header.)
		if r.method != "" && r.static != "kept" {
			t.Fatalf("%s lost the upstream's own header", r.method)
		}
		if r.method == "tools/call" {
			out = append(out, r)
		} else if len(r.notes) != 0 {
			t.Fatalf("%s carried a note header: %v", r.method, r.notes)
		}
	}
	return out
}

func (u *noteUpstream) count(method string) int {
	u.mu.Lock()
	defer u.mu.Unlock()
	n := 0
	for _, r := range u.seen {
		if r.method == method {
			n++
		}
	}
	return n
}

// noteFixture is a gateway with every execution path on, the note upstream
// as server "rel", and the agent ag_ana of ana, who signed in with Clerk.
type noteFixture struct {
	gw    *Gateway
	db    *store.DB
	svc   *inbox.Service
	bus   *approval.Bus
	pol   *policy.Engine
	aud   *audit.Logger
	up    *noteUpstream
	notes *callnote.Service
	agent context.Context
	// published, when set, sees each event the Inbox sends to the dashboard.
	published func(eventType string)
}

var (
	ana = actor.Decider{UserID: "u_ana", Email: "ana@example.com", Name: "Ana", Via: actor.ViaDashboard}
	// noteRaiser is what the ingress knows of a call by ag_ana: the session
	// is the client's own word.
	noteRaiser = actor.Raiser{
		CallerID: "ag_ana", AgentName: "release helper", AgentKind: "agent",
		OwnerUserID: "u_ana", OwnerEmail: "ana@example.com", OwnerName: "Ana",
		ClientSessionID: "thread-1", ClientSessionClaimed: true, ClientKind: "t3",
	}
)

func newNoteFixture(t *testing.T) *noteFixture {
	t.Helper()
	return newNoteFixtureJobs(t, jobs.Options{})
}

func newNoteFixtureJobs(t *testing.T, opts jobs.Options) *noteFixture {
	t.Helper()
	ctx := context.Background()
	db := storetest.Open(t)
	for _, q := range []string{
		`INSERT INTO users(id, username, password_hash, created_at, updated_at, email, display_name, clerk_user_id) VALUES('u_ana', 'ana', '', 1, 1, 'ana@example.com', 'Ana', 'user_ana')`,
		`INSERT INTO users(id, username, password_hash, created_at, updated_at, email) VALUES('u_local', 'local', '', 1, 1, 'local@example.com')`,
		`INSERT INTO agents(id, name, owner_user, token_hash, created_at) VALUES('ag_ana', 'release helper', 'u_ana', 'h1', 1)`,
		`INSERT INTO agents(id, name, owner_user, token_hash, created_at) VALUES('ag_local', 'local helper', 'u_local', 'h2', 1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	key := make([]byte, sealbox.MasterKeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	cipher, err := sealbox.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	f := &noteFixture{db: db, pol: policy.New(db), aud: audit.New(db), up: newNoteUpstream(t)}
	if f.notes, err = callnote.New(ctx, db, cipher); err != nil {
		t.Fatal(err)
	}
	if f.bus, err = approval.New(ctx, db); err != nil {
		t.Fatal(err)
	}
	opts.PollEvery = 20 * time.Millisecond
	jobSvc := jobs.New(db, opts)
	f.gw = New(Options{
		Policy: f.pol, Approval: f.bus, Audit: f.aud, Hub: realtime.NewHub(), Memory: memory.New(db),
		Jobs: jobSvc, CallNotes: f.notes,
	})
	f.gw.RegisterBuiltins()
	t.Cleanup(func() {
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		jobSvc.Wait(wctx)
		_ = f.gw.Close()
	})
	publish := func(eventType string, _ any) {
		if f.published != nil {
			f.published(eventType)
		}
	}
	if f.svc, err = inbox.New(ctx, inbox.Options{DB: db, Catalog: f.gw, Publish: publish}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.svc.Flush)
	f.gw.SetInbox(f.svc, inbox.NewGuide(nil), func() string { return ApprovalModeInbox })
	f.gw.RegisterInboxTools()
	// The upstream's own configuration tries to set the note header, in
	// other letter cases.
	if err := f.gw.AddUpstream(ctx, UpstreamConfig{Name: "rel", Transport: "http", URL: f.up.srv.URL,
		HeaderFunc: func(context.Context) map[string]string {
			return map[string]string{"toolyard-call-note": "forged", "TOOLYARD-CALL-NOTE": "forged too", staticHeader: "kept"}
		}}); err != nil {
		t.Fatal(err)
	}
	f.agent = f.as("ag_ana", noteRaiser)
	return f
}

func (f *noteFixture) as(agentID string, r actor.Raiser) context.Context {
	return actor.WithRaiser(WithAgentID(context.Background(), agentID), r)
}

func (f *noteFixture) call(t *testing.T, ctx context.Context, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	full := map[string]any{ReasonField: testReason}
	for k, v := range args {
		full[k] = v
	}
	return route(t, f.gw, ctx, tool, full)
}

func (f *noteFixture) setPolicy(t *testing.T, scope, target, action string) {
	t.Helper()
	if _, err := f.pol.Set(context.Background(), scope, target, action, "", true); err != nil {
		t.Fatal(err)
	}
}

// legacyBus takes the Inbox away, so a call that asks is held on the
// approval bus.
func (f *noteFixture) legacyBus() { f.gw.SetInbox(nil, nil, nil) }

// rows are the audit rows of one event type about one tool, newest first.
func (f *noteFixture) rows(t *testing.T, eventType, tool string) []audit.Event {
	t.Helper()
	evs, err := f.aud.Query(context.Background(), audit.Filter{EventType: eventType, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var out []audit.Event
	for _, e := range evs {
		if tool == "" || e.ToolName == tool {
			out = append(out, e)
		}
	}
	return out
}

// note checks the one note of a tools/call: its signature, who and what it
// names, and that it names the very arguments the upstream got. It returns
// the payload.
func (f *noteFixture) note(t *testing.T, r noteRequest) callnote.Claims {
	t.Helper()
	if len(r.notes) != 1 {
		t.Fatalf("%s carried %d note headers: %v", r.tool, len(r.notes), r.notes)
	}
	key, ok := f.notes.PublicKey()
	if !ok {
		t.Fatal("no public key")
	}
	pub, err := base64.RawURLEncoding.DecodeString(key.X)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(r.notes[0], ".")
	if len(parts) != 3 {
		t.Fatalf("not a compact JWS: %q", r.notes[0])
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		t.Fatalf("%s: the note's signature does not verify (%v)", r.tool, err)
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var c callnote.Claims
	if err := json.Unmarshal(body, &c); err != nil {
		t.Fatal(err)
	}
	var args map[string]any
	if err := json.Unmarshal(c.Args, &args); err != nil {
		t.Fatal(err)
	}
	if len(args) != len(r.args) || (len(args) > 0 && !reflect.DeepEqual(args, r.args)) {
		t.Fatalf("%s: the note names the arguments %v, the upstream got %v", r.tool, args, r.args)
	}
	if c.Tool != r.tool || c.Audience != "rel" || !strings.HasPrefix(c.ID, "dispatch_") || c.ExpiresAt-c.IssuedAt != 60 {
		t.Fatalf("%s: claims = %+v", r.tool, c)
	}
	if d := time.Now().Unix() - c.IssuedAt; d < -5 || d > 60 {
		t.Fatalf("%s: iat is %d s away", r.tool, d)
	}
	if want := (callnote.Person{UserID: "u_ana", ClerkUserID: "user_ana", Email: "ana@example.com"}); c.Owner != want {
		t.Fatalf("%s: owner = %+v", r.tool, c.Owner)
	}
	if want := (callnote.Agent{ID: "ag_ana", Name: "release helper"}); c.Agent != want {
		t.Fatalf("%s: agent = %+v", r.tool, c.Agent)
	}
	return c
}

func TestCallNoteMarks(t *testing.T) {
	for _, tc := range []struct {
		meta    map[string]any
		note    bool
		protect policy.Protection
	}{
		{nil, false, policy.ProtectNone},
		{map[string]any{"other/key": true}, false, policy.ProtectNone},
		{map[string]any{CallNoteMeta: true}, true, policy.ProtectNone},
		{map[string]any{CallNoteMeta: false}, false, policy.ProtectNone},
		{map[string]any{CallNoteMeta: nil, ProtectMeta: nil}, false, policy.ProtectNone},
		{map[string]any{CallNoteMeta: "yes"}, true, policy.ProtectNone},
		{map[string]any{ProtectMeta: "ask"}, true, policy.ProtectAsk},
		{map[string]any{ProtectMeta: "human"}, true, policy.ProtectHuman},
		{map[string]any{ProtectMeta: "ask", CallNoteMeta: false}, true, policy.ProtectAsk},
		{map[string]any{ProtectMeta: "Ask"}, true, policy.ProtectHuman},
		{map[string]any{ProtectMeta: ""}, true, policy.ProtectHuman},
		{map[string]any{ProtectMeta: 7}, true, policy.ProtectHuman},
	} {
		var tool mcp.Tool
		if tc.meta != nil {
			tool.Meta = mcp.NewMetaFromMap(tc.meta)
		}
		if note, protect := callNoteMarks(tool); note != tc.note || protect != tc.protect {
			t.Errorf("%v: note %v protect %q, want %v %q", tc.meta, note, protect, tc.note, tc.protect)
		}
	}
}

// The note rides on tools/call of a marked tool and on nothing else, also
// after a re-dial, and nothing but toolyard sets its header.
func TestCallNoteOnlyOnMarkedToolCalls(t *testing.T) {
	f := newNoteFixture(t)
	if f.up.count("tools/list") == 0 || len(f.up.calls(t)) != 0 {
		t.Fatal("unexpected connect traffic")
	}
	args := map[string]any{"service": "web", "replicas": 3}
	if res := f.call(t, f.agent, "rel.get_report", args); res.IsError || textOf(res) != "ran get_report" {
		t.Fatalf("get_report: %s", textOf(res))
	}
	if res := f.call(t, f.agent, "rel.get_plain", args); res.IsError {
		t.Fatalf("get_plain: %s", textOf(res))
	}
	calls := f.up.calls(t)
	if len(calls) != 2 || calls[1].tool != "get_plain" || len(calls[1].notes) != 0 {
		t.Fatalf("calls = %+v", calls)
	}
	c := f.note(t, calls[0])
	if c.Session == nil || *c.Session != (callnote.Session{ID: "thread-1", Kind: "t3"}) || c.Approval != nil {
		t.Fatalf("session %+v approval %+v", c.Session, c.Approval)
	}
	// The note's id is the dispatch in the audit log, and no row holds the
	// note itself.
	evs, err := f.aud.Query(context.Background(), audit.Filter{DispatchID: c.ID, Limit: 10})
	if err != nil || len(evs) != 2 {
		t.Fatalf("%d audit rows for the dispatch %s (%v)", len(evs), c.ID, err)
	}
	all, err := f.aud.Query(context.Background(), audit.Filter{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(all); strings.Contains(string(b), calls[0].notes[0]) || strings.Contains(string(b), strings.Split(calls[0].notes[0], ".")[2]) {
		t.Fatal("the audit log holds the note")
	}

	// A call that re-dials: initialize goes out without the note.
	if n := f.gw.SweepIdleStdioUpstreams(0); n != 1 {
		t.Fatalf("suspended %d upstreams, want 1", n)
	}
	if res := f.call(t, f.agent, "rel.get_report", nil); res.IsError {
		t.Fatalf("after the re-dial: %s", textOf(res))
	}
	if f.up.count("initialize") != 2 {
		t.Fatalf("%d initialize requests, want 2", f.up.count("initialize"))
	}
	if calls = f.up.calls(t); len(calls) != 3 || f.note(t, calls[2]).ID == c.ID {
		t.Fatalf("the second call reused the first note: %+v", calls)
	}

	// Without a session the claim is null, and a toolyard session is one.
	r := noteRaiser
	r.ClientSessionID, r.ClientSessionClaimed = "", false
	f.call(t, f.as("ag_ana", r), "rel.get_report", nil)
	if calls = f.up.calls(t); f.note(t, calls[3]).Session != nil {
		t.Fatalf("session = %+v, want null", f.note(t, calls[3]).Session)
	}
	if s := noteSession(actor.Raiser{AgentSessionID: "ses_1", ClientKind: "t3"}); s == nil || *s != (callnote.Session{ID: "ses_1", Kind: "toolyard"}) {
		t.Fatalf("toolyard session = %+v", s)
	}
}

// Every way to run a tool sends the note: they all pass through dispatch.
func TestCallNoteOnEveryPath(t *testing.T) {
	f := newNoteFixture(t)
	args := map[string]any{"service": "web"}
	seen := map[string]bool{}
	for i, p := range []struct {
		name string
		run  func(t *testing.T) *mcp.CallToolResult
	}{
		{"the MCP handler", func(t *testing.T) *mcp.CallToolResult {
			req := mcp.CallToolRequest{}
			req.Params.Name = "rel.get_report"
			req.Params.Arguments = map[string]any{ReasonField: testReason, "service": "web"}
			res, err := f.gw.handlerFor("rel.get_report")(f.agent, req)
			if err != nil {
				t.Fatal(err)
			}
			return res
		}},
		{"tools.execute", func(t *testing.T) *mcp.CallToolResult {
			return f.call(t, f.agent, MetaExecuteTool, map[string]any{"tool": "rel.get_report", "arguments": args})
		}},
		{"code mode", func(t *testing.T) *mcp.CallToolResult {
			return f.call(t, f.agent, CodeModeExecuteToolCode, map[string]any{"code": `result = rel.get_report(service="web")`})
		}},
		{"a job", func(t *testing.T) *mcp.CallToolResult {
			id := jobIDOf(t, f.call(t, f.agent, MetaJobsStart, map[string]any{"tool": "rel.get_report", "arguments": args}))
			res := f.call(t, f.agent, MetaJobsWait, map[string]any{"job_id": id, "timeout_seconds": 30})
			if s := structured(t, res); s["status"] != jobs.StatusSucceeded {
				t.Fatalf("job = %v", s)
			}
			return res
		}},
	} {
		if res := p.run(t); res.IsError {
			t.Fatalf("%s: %s", p.name, textOf(res))
		}
		calls := f.up.calls(t)
		if len(calls) != i+1 {
			t.Fatalf("%s: %d tools/call requests, want %d", p.name, len(calls), i+1)
		}
		c := f.note(t, calls[i])
		if seen[c.ID] || c.Approval != nil || calls[i].args["service"] != "web" {
			t.Fatalf("%s: claims %+v", p.name, c)
		}
		seen[c.ID] = true
	}
}

// grant sends one Inbox request for one call of tool, accepts it as d and
// returns the grant token and the grant.
func (f *noteFixture) grant(t *testing.T, tool string, params map[string]any, d actor.Decider) (string, inbox.Grant) {
	t.Helper()
	ctx := context.Background()
	args := requestArgs(params)
	args["tools"].([]any)[0].(map[string]any)["tool"] = tool
	s := structured(t, f.call(t, f.agent, "inbox.request", args))
	id, _ := s["request_id"].(string)
	if s["ok"] != true || id == "" {
		t.Fatalf("request: %v", s)
	}
	f.svc.Flush()
	if _, err := f.svc.Decide(ctx, id, inbox.Decision{Action: "submit", RequestRevision: 1, SubmissionID: "note_test", Decider: d,
		Verdicts: map[string]inbox.CallVerdict{"deploy_api": {Verdict: inbox.VerdictAccepted}}}); err != nil {
		t.Fatal(err)
	}
	w := structured(t, f.call(t, f.agent, "inbox.wait", map[string]any{"ids": []any{id}, "timeout_seconds": 1}))
	tok, _ := w["requests"].([]any)[0].(map[string]any)["tools"].([]any)[0].(map[string]any)["grant"].(string)
	if !strings.HasPrefix(tok, "tyg_") {
		t.Fatalf("no grant: %v", w)
	}
	grants, err := f.svc.ListGrants(ctx, inbox.GrantActive, "ag_ana", 0)
	if err != nil || len(grants) != 1 {
		t.Fatalf("%d active grants (%v)", len(grants), err)
	}
	return tok, grants[0]
}

// A granted call's note names the decision behind the grant: the request,
// the person, when, and the instrument they really used.
func TestCallNoteNamesTheRealDecision(t *testing.T) {
	person := callnote.Person{UserID: "u_ana", ClerkUserID: "user_ana", Email: "ana@example.com"}
	eq := map[string]any{"service": "web", "replicas": 2}
	for _, tc := range []struct {
		name   string
		tool   string
		via    string
		params map[string]any
		exact  bool
	}{
		{"dashboard", "start_release", actor.ViaDashboard, eq, true},
		{"passkey", "remove_release", actor.ViaPasskey, eq, true},
		// (An operator token opens no protected tool: protected_test.go.)
		{"operator", "run_export", actor.ViaOperator, eq, true},
		{"push", "start_release", actor.ViaPushToken, eq, true},
		{"a value left open", "start_release", actor.ViaDashboard, map[string]any{"service": "web", "replicas": map[string]any{"gte": 1, "lte": 5}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNoteFixture(t)
			d := ana
			d.Via = tc.via
			before := time.Now().UnixMilli()
			tok, gr := f.grant(t, "rel."+tc.tool, tc.params, d)
			res := f.call(t, f.agent, "rel."+tc.tool, map[string]any{"service": "web", "replicas": 2, GrantField: tok})
			if res.IsError {
				t.Fatalf("granted call: %s", textOf(res))
			}
			calls := f.up.calls(t)
			if len(calls) != 1 {
				t.Fatalf("%d calls", len(calls))
			}
			a := f.note(t, calls[0]).Approval
			if a == nil {
				t.Fatal("the note has no approval")
			}
			if a.DecidedAt < before || a.DecidedAt > time.Now().UnixMilli() {
				t.Errorf("decided_at = %d", a.DecidedAt)
			}
			want := callnote.ApprovalClaims{RequestID: gr.RequestID, CallID: "deploy_api", GrantID: gr.ID, Via: tc.via, DecidedAt: a.DecidedAt, Exact: tc.exact, Decider: person}
			if *a != want {
				t.Fatalf("approval = %+v\nwant       %+v", *a, want)
			}

			// The allowed row leads to the request as well as the grant,
			// and names the owner and the session.
			rows := f.rows(t, audit.EventCallAllowed, "rel."+tc.tool)
			if len(rows) != 1 || rows[0].ApprovalID != gr.ID || rows[0].ResultSummary != "inbox request "+gr.RequestID+", call deploy_api, approved via "+tc.via {
				t.Fatalf("allowed rows = %+v", rows)
			}
			for _, e := range append(rows, f.rows(t, "call.dispatch", "rel."+tc.tool)...) {
				mustNameOwnerAndSession(t, e)
			}
			// audit.mine says the same to the agent.
			mine := structured(t, f.call(t, f.agent, "audit.mine", nil))
			if !strings.Contains(asJSON(mine), "approved via "+tc.via) {
				t.Errorf("audit.mine does not name the decision: %v", mine)
			}
		})
	}
}

func mustNameOwnerAndSession(t *testing.T, e audit.Event) {
	t.Helper()
	if e.AgentID != "ag_ana" || e.OwnerUserID != "u_ana" || e.OwnerEmail != "ana@example.com" || e.OwnerName != "Ana" ||
		e.ClientSessionID != "thread-1" || !e.ClientSessionClaimed || e.ClientKind != "t3" {
		t.Errorf("%s row does not name the owner and the session: %+v", e.EventType, e)
	}
}

// The approval of one call is not the approval of the calls it makes.
func TestNestedCallsDoNotInheritTheApproval(t *testing.T) {
	f := newNoteFixture(t)
	f.gw.registerEntry(toolEntry{
		tool:     mcp.Tool{Name: "wrap.run", InputSchema: mcp.ToolInputSchema{Type: "object", Properties: addMetaProps(map[string]any{})}},
		upstream: "wrap", originalName: "run", reasonField: ReasonField,
		handle: func(ctx context.Context, _ map[string]any) (*mcp.CallToolResult, error) {
			return f.gw.RouteCall(ctx, MetaExecuteTool, "rel.get_report", map[string]any{ReasonField: testReason})
		},
	})
	tok, _ := f.grant(t, "wrap.run", map[string]any{"service": "web"}, ana)
	if res := f.call(t, f.agent, "wrap.run", map[string]any{"service": "web", GrantField: tok}); res.IsError {
		t.Fatalf("granted wrapper: %s", textOf(res))
	}
	calls := f.up.calls(t)
	if len(calls) != 1 || f.note(t, calls[0]).Approval != nil {
		t.Fatalf("the nested call passes for approved: %+v", calls)
	}
	if a, ctx := takeCallApproval(withCallApproval(context.Background(), &callnote.Approval{Via: "dashboard"})); a == nil {
		t.Fatal("the approval got lost")
	} else if again, _ := takeCallApproval(ctx); again != nil {
		t.Fatal("the approval can be taken twice")
	}
}

// Without a note nothing is sent, and one row says what was refused and why.
func TestNoNoteNoCall(t *testing.T) {
	big := map[string]any{"service": strings.Repeat("x", 4000)}
	small := map[string]any{"service": "web"}
	local := actor.Raiser{CallerID: "ag_local", OwnerUserID: "u_local"}
	for _, tc := range []struct {
		name string
		prep func(t *testing.T, f *noteFixture)
		ctx  func(f *noteFixture) context.Context
		args map[string]any
		want string
	}{
		{"no signing key", func(t *testing.T, f *noteFixture) {
			off, err := callnote.New(context.Background(), f.db, nil)
			if err != nil {
				t.Fatal(err)
			}
			f.gw.callNotes = off
		}, nil, small, callnote.ErrOff.Error()},
		{"no note service", func(_ *testing.T, f *noteFixture) { f.gw.callNotes = nil }, nil, small, callnote.ErrOff.Error()},
		{"an owner without a Clerk user", nil, func(f *noteFixture) context.Context { return f.as("ag_local", local) }, small, callnote.ErrNoClerkUser.Error()},
		{"an anonymous caller", nil, func(*noteFixture) context.Context { return context.Background() }, small, callnote.ErrNoOwner.Error()},
		{"arguments that are too long", nil, nil, big, callnote.ErrTooLarge.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNoteFixture(t)
			if tc.prep != nil {
				tc.prep(t, f)
			}
			ctx := f.agent
			if tc.ctx != nil {
				ctx = tc.ctx(f)
			}
			res := f.call(t, ctx, "rel.get_report", tc.args)
			if !res.IsError || !strings.Contains(textOf(res), tc.want) || !strings.Contains(textOf(res), "Nothing was sent.") {
				t.Fatalf("answer: isError=%v %s", res.IsError, textOf(res))
			}
			if n := len(f.up.calls(t)); n != 0 {
				t.Fatalf("the upstream got %d calls", n)
			}
			if rows := f.rows(t, "call.dispatch", "rel.get_report"); len(rows) != 0 {
				t.Fatalf("a refused call has a dispatch row: %+v", rows)
			}
			rows := f.rows(t, audit.EventCallFailed, "rel.get_report")
			if len(rows) != 1 || rows[0].Decision != "refused" || rows[0].ResultSummary != "call note: "+tc.want || !strings.Contains(string(rows[0].Arguments), `"service"`) {
				t.Fatalf("refusal rows = %+v", rows)
			}
			// A tool that asks for no note still runs.
			if res := f.call(t, ctx, "rel.get_plain", small); res.IsError {
				t.Fatalf("get_plain: %s", textOf(res))
			}
		})
	}
	// Only an HTTP server can receive a note, and an approved call without
	// a readable approval is no approved call.
	f := newNoteFixture(t)
	e := f.gw.tools["rel.get_report"]
	for _, cfg := range []*UpstreamConfig{nil, {Transport: "stdio"}} {
		if _, err := f.gw.makeCallNote(f.agent, e, cfg, nil, "ag_ana", "dispatch_1", false, nil); err != errNoteTransport {
			t.Errorf("%+v: %v", cfg, err)
		}
	}
	for _, a := range []*callnote.Approval{nil, {RequestID: "req_1"}} {
		if _, err := f.gw.makeCallNote(f.agent, e, &UpstreamConfig{Transport: "http"}, nil, "ag_ana", "dispatch_1", true, a); err != errNoteApproval {
			t.Errorf("%+v: %v", a, err)
		}
	}
}

// held calls tool on the legacy bus and returns the approval it waits for.
func (f *noteFixture) held(t *testing.T, tool string) *approval.Request {
	t.Helper()
	return f.heldFor(t, tool, "web")
}

func (f *noteFixture) heldFor(t *testing.T, tool, service string) *approval.Request {
	t.Helper()
	s := structured(t, f.call(t, f.agent, tool, map[string]any{"service": service}))
	id, _ := s["approval_id"].(string)
	if s["status"] != "pending_approval" || id == "" {
		t.Fatalf("%s: want a held call, got %v", tool, s)
	}
	req, err := f.bus.Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return req
}

// decideAndRun decides a held call as ana and runs it as the bus would.
func (f *noteFixture) decideAndRun(t *testing.T, id string) {
	t.Helper()
	f.decideAndRunAs(t, id, ana)
}

func (f *noteFixture) decideAndRunAs(t *testing.T, id string, d actor.Decider) {
	t.Helper()
	req, err := f.bus.DecideAs(context.Background(), id, approval.StatusAllowed, d)
	if err != nil {
		t.Fatal(err)
	}
	f.gw.Execute(context.Background(), req)
}

// The older approval bus: the note names the approval and who decided it,
// and is never exact. A learned rule may decide an ordinary tool, and never a
// protected one.
func TestCallNoteOnTheApprovalBus(t *testing.T) {
	f := newNoteFixture(t)
	f.legacyBus()

	req := f.held(t, "rel.start_release")
	f.decideAndRun(t, req.ID)
	calls := f.up.calls(t)
	if len(calls) != 1 {
		t.Fatalf("%d calls after the approval", len(calls))
	}
	a := f.note(t, calls[0]).Approval
	if a == nil || a.RequestID != req.ID || a.Via != actor.ViaDashboard || a.GrantID != "" || a.CallID != "" || a.Exact || a.DecidedAt == 0 || a.Decider.ClerkUserID != "user_ana" {
		t.Fatalf("approval = %+v", a)
	}

	f.bus.SetAutoApprover(fakeAuto{rule: "rule_1", creator: "u_ana"})
	if res := f.call(t, f.agent, "rel.run_export", map[string]any{"service": "web"}); res.IsError || textOf(res) != "ran run_export" {
		t.Fatalf("a learned rule should decide an ordinary tool: %s", textOf(res))
	}
	calls = f.up.calls(t)
	a = f.note(t, calls[1]).Approval
	if a == nil || a.Via != actor.ViaAutoRule || a.Exact || a.Decider != (callnote.Person{}) {
		t.Fatalf("approval by a rule = %+v", a)
	}
	for _, tool := range []string{"rel.start_release", "rel.remove_release", "rel.get_odd"} {
		f.held(t, tool)
	}
	// Nor with an explicit ask, an explicit allow on the server, or an allow
	// on a tool that only a person may decide.
	f.setPolicy(t, "tool", "rel.start_release", "ask")
	f.setPolicy(t, "upstream", "rel", "allow")
	f.setPolicy(t, "tool", "rel.remove_release", "allow")
	for _, tool := range []string{"rel.start_release", "rel.remove_release", "rel.get_odd"} {
		f.held(t, tool)
	}
	if n := len(f.up.calls(t)); n != 2 {
		t.Fatalf("%d calls reached the upstream, want 2", n)
	}
}

// A deny set while a call waited stops a protected tool at the moment it
// would run, and the row names the rule that did.
func TestProtectedToolIsCheckedAgainWhenItRuns(t *testing.T) {
	f := newNoteFixture(t)
	f.legacyBus()
	req := f.held(t, "rel.start_release")
	rule, err := f.pol.Set(context.Background(), policy.ScopeUpstream, "rel", "deny", "", true)
	if err != nil {
		t.Fatal(err)
	}
	f.decideAndRun(t, req.ID)
	if n := len(f.up.calls(t)); n != 0 {
		t.Fatalf("the denied tool ran (%d calls)", n)
	}
	rows := f.rows(t, audit.EventCallDenied, "rel.start_release")
	if len(rows) != 1 || rows[0].ApprovalID != req.ID || !strings.Contains(rows[0].ResultSummary, "denied by policy before the call ran") || !strings.Contains(string(rows[0].Arguments), `"web"`) {
		t.Fatalf("denied rows = %+v", rows)
	}
	if rows[0].DecidedVia != actor.ViaPolicy || rows[0].DeciderRef != rule.ID {
		t.Errorf("denied by %q %q, want the rule %s", rows[0].DecidedVia, rows[0].DeciderRef, rule.ID)
	}
	after, err := f.bus.Get(context.Background(), req.ID)
	if err != nil || !after.ResultIsError || !strings.Contains(after.ResultEnvelope, "nothing ran") {
		t.Fatalf("approval after the refusal = %+v (%v)", after, err)
	}
}

// protectedWord is the access a protected tool must have under a policy on
// the tool and one on its server ("" = none).
func protectedWord(protect policy.Protection, tool, srv string) string {
	switch {
	case tool == "deny" || srv == "deny":
		return AccessDeny
	case tool == "allow" && protect == policy.ProtectAsk:
		return AccessAllow
	}
	return AccessAsk
}

// Every rule combination, seen the same by the call, tools.search,
// inbox.check, policies.explain and policies.list.
func TestProtectedToolUnderEveryPolicy(t *testing.T) {
	f := newNoteFixture(t)
	ctx := context.Background()
	tools := map[string]policy.Protection{
		"rel.start_release": policy.ProtectAsk, "rel.remove_release": policy.ProtectHuman, "rel.get_odd": policy.ProtectHuman,
	}
	words := []string{"", "allow", "ask", "deny"}
	runs := 0
	for _, srv := range words {
		for _, own := range words {
			for scope, action := range map[string]string{policy.ScopeUpstream: srv, policy.ScopeTool: own} {
				targets := []string{"rel"}
				if scope == policy.ScopeTool {
					targets = []string{"rel.start_release", "rel.remove_release", "rel.get_odd"}
				}
				for _, target := range targets {
					if action != "" {
						f.setPolicy(t, scope, target, action)
					} else if err := f.pol.DeleteTarget(ctx, scope, target); err != nil {
						t.Fatal(err)
					}
				}
			}
			found := map[string]any{}
			for _, r := range structured(t, f.call(t, f.agent, MetaSearchTool, map[string]any{"query": `^rel\.`, "mode": "regex", "detail": "summary", "limit": 50}))["results"].([]any) {
				m := r.(map[string]any)
				found[m["name"].(string)] = m["run"]
			}
			var listed struct {
				Tools []effectiveRow `json:"tools"`
			}
			if err := json.Unmarshal([]byte(textOf(f.call(t, f.agent, "policies.list", map[string]any{"server": "rel"}))), &listed); err != nil {
				t.Fatal(err)
			}
			rows := map[string]effectiveRow{}
			for _, r := range listed.Tools {
				rows[r.Tool] = r
			}
			for tool, protect := range tools {
				at := fmt.Sprintf("%s (%s), server %q, tool %q", tool, protect, srv, own)
				want := protectedWord(protect, own, srv)
				run := map[string]string{AccessAllow: RunNow, AccessAsk: RunNeedsApproval, AccessDeny: RunBlocked}[want]
				check := map[string]string{AccessAllow: inbox.AccessOpen, AccessAsk: inbox.AccessRestricted, AccessDeny: inbox.AccessDenied}[want]
				if found[tool] != run {
					t.Errorf("%s: tools.search run %v, want %s", at, found[tool], run)
				}
				c := structured(t, f.call(t, f.agent, "inbox.check", map[string]any{"calls": []any{map[string]any{"tool": tool}}}))["calls"].([]any)[0].(map[string]any)
				if c["status"] != check {
					t.Errorf("%s: inbox.check %v, want %s", at, c["status"], check)
				}
				e := structured(t, f.call(t, f.agent, "policies.explain", map[string]any{"tool": tool}))
				if e["access"] != want || e["protect"] != string(protect) || e["require_human"] != (want == AccessAsk) {
					t.Errorf("%s: policies.explain %v", at, e)
				}
				if r := rows[tool]; r.Access != want || r.Protect != protect || r.RequireHuman != (want == AccessAsk) {
					t.Errorf("%s: policies.list %+v", at, r)
				}
				// Neither the declared intent nor the read-looking name of
				// get_odd opens anything.
				res := f.call(t, f.agent, tool, map[string]any{"service": "web", IntentField: "read"})
				switch want {
				case AccessAllow:
					runs++
					if res.IsError {
						t.Errorf("%s: the call did not run: %s", at, textOf(res))
					}
				case AccessAsk:
					mustNeedPermission(t, res, at)
				default:
					mustBeDenied(t, res, at)
				}
			}
		}
	}
	calls := f.up.calls(t)
	if len(calls) != runs || runs != 3 {
		t.Fatalf("%d calls reached the upstream, want %d", len(calls), runs)
	}
	for _, c := range calls {
		if a := f.note(t, c).Approval; a != nil {
			t.Errorf("a call a policy allowed has an approval: %+v", a)
		}
	}
}

// Agents only make a protected tool stricter.
func TestAgentsOnlyTightenProtectedTools(t *testing.T) {
	ctx := context.Background()
	type step struct{ scope, target, access, want string }
	// want "" applies; access "" clears.
	run := func(t *testing.T, f *noteFixture, steps []step) {
		t.Helper()
		for i, s := range steps {
			tool, args := "policies.set", map[string]any{"scope": s.scope, "target": s.target, "access": s.access}
			if s.access == "" {
				tool = "policies.clear"
				delete(args, "access")
			}
			res := f.call(t, f.agent, tool, args)
			got := structured(t, res)
			if s.want == "" {
				if res.IsError || got["status"] != "applied" {
					t.Fatalf("step %d %+v: %s", i, s, textOf(res))
				}
				continue
			}
			if !res.IsError || got["status"] != "rejected" || got["reason"] != s.want {
				t.Fatalf("step %d %+v: want %s, got %v %s", i, s, s.want, got, textOf(res))
			}
		}
	}
	const start, remove, stricter = "rel.start_release", "rel.remove_release", "protected_only_stricter"
	t.Run("no policy", func(t *testing.T) {
		f := newNoteFixture(t)
		run(t, f, []step{
			{"tool", start, "allow", stricter},
			{"tool", remove, "allow", stricter},
			{"tool", start, "ask", ""},
			{"tool", start, "allow", stricter},
			{"tool", start, "deny", ""},
			{"tool", start, "ask", stricter},
			{"tool", start, "allow", stricter},
			{"tool", start, "", stricter},
		})
		mustBeDenied(t, f.call(t, f.agent, start, nil), "after the agent's changes")
	})
	t.Run("a person's allow", func(t *testing.T) {
		f := newNoteFixture(t)
		f.setPolicy(t, "tool", start, "allow")
		if a, _ := f.gw.Access(ctx, "ag_ana", start, nil); a != inbox.AccessOpen {
			t.Fatalf("a person's allow does not open it: %s", a)
		}
		run(t, f, []step{{"tool", start, "ask", ""}, {"tool", start, "allow", stricter}})
		f.setPolicy(t, "tool", start, "allow")
		run(t, f, []step{{"tool", start, "", ""}, {"tool", start, "allow", stricter}})
	})
	t.Run("a deny on the server", func(t *testing.T) {
		f := newNoteFixture(t)
		f.setPolicy(t, "upstream", "rel", "deny")
		run(t, f, []step{
			// The server's deny hides the effect of an allow on the tool.
			{"tool", start, "allow", stricter},
			{"upstream", "rel", "", stricter},
		})
	})
	t.Run("a tool that is not in the catalog", func(t *testing.T) {
		f := newNoteFixture(t)
		f.setPolicy(t, "tool", start, "deny")
		if err := f.gw.RemoveUpstream("rel"); err != nil {
			t.Fatal(err)
		}
		run(t, f, []step{
			{"tool", start, "allow", "not_in_catalog"},
			{"tool", start, "", "not_in_catalog"},
		})
		f.setPolicy(t, "upstream", "rel", "deny")
		run(t, f, []step{
			{"upstream", "rel", "", "not_in_catalog"},
			// The server's deny covers the tool too, and must not hide that
			// the tool's own goes.
			{"tool", start, "allow", "not_in_catalog"},
			{"tool", start, "", "not_in_catalog"},
		})
	})
}

// A gateway integration's own call has no caller to name and no approval.
func TestInternalCallsNeverRunAProtectedTool(t *testing.T) {
	f := newNoteFixture(t)
	f.setPolicy(t, "tool", "rel.start_release", "allow")
	res, err := f.gw.CallInternal(context.Background(), "ingest", "rel.start_release", map[string]any{"service": "web"})
	if err != nil || !res.IsError || !strings.Contains(textOf(res), "protected tool") {
		t.Fatalf("internal call: %v %s", err, textOf(res))
	}
	if n := len(f.up.calls(t)); n != 0 {
		t.Fatalf("%d calls", n)
	}
	if rows := f.rows(t, audit.EventCallDenied, "rel.start_release"); len(rows) != 1 || rows[0].Decision != "refused" {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestPolicyNotice(t *testing.T) {
	f := newNoteFixture(t)
	for _, tc := range []struct{ scope, target, action, want string }{
		{"tool", "rel.remove_release", "allow", "only a person"},
		{"tool", "rel.remove_release", "auto", "only a person"},
		{"tool", "rel.start_release", "auto", "learned rules never decide it"},
		{"tool", "rel.start_release", "allow", ""},
		{"tool", "rel.remove_release", "deny", ""},
		{"tool", "rel.run_export", "auto", ""},
		{"tool", "none.such", "allow", ""},
		{"upstream", "rel", "allow", "opens none of the 3 protected tool(s) of rel"},
		{"upstream", "rel", "ask", ""},
		{"upstream", "none", "allow", ""},
	} {
		got := f.gw.PolicyNotice(tc.scope, tc.target, tc.action)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s %s %s: %q, want %q", tc.scope, tc.target, tc.action, got, tc.want)
		}
	}
	var none *Gateway
	if none.PolicyNotice("tool", "rel.remove_release", "allow") != "" {
		t.Error("a nil gateway has a notice")
	}
}

// A call that a policy denies, or that needs permission, leaves a row that
// says what it was aimed at, for whom and from which session; audit.mine
// shows the arguments when asked, with secrets redacted.
func TestRefusedCallsNameTheirTarget(t *testing.T) {
	f := newNoteFixture(t)
	f.setPolicy(t, "tool", "rel.get_plain", "deny")
	secret := "ghp_" + strings.Repeat("a", 36)
	args := map[string]any{"service": "web", "replicas": secret}
	mustBeDenied(t, f.call(t, f.agent, "rel.get_plain", args), "get_plain")
	mustNeedPermission(t, f.call(t, f.agent, "rel.start_release", args), "start_release")
	for event, tool := range map[string]string{audit.EventCallDenied: "rel.get_plain", "call.coached": "rel.start_release"} {
		rows := f.rows(t, event, tool)
		if len(rows) != 1 || !strings.Contains(string(rows[0].Arguments), `"service":"web"`) || strings.Contains(string(rows[0].Arguments), secret) {
			t.Fatalf("%s rows = %+v", event, rows)
		}
		mustNameOwnerAndSession(t, rows[0])
	}

	plain := asJSON(structured(t, f.call(t, f.agent, "audit.mine", nil)))
	if strings.Contains(plain, `"arguments"`) {
		t.Errorf("audit.mine shows arguments nobody asked for: %s", plain)
	}
	full := structured(t, f.call(t, f.agent, "audit.mine", map[string]any{"include_arguments": true}))
	found := false
	for _, r := range full["calls"].([]any) {
		m := r.(map[string]any)
		if m["tool"] == "rel.get_plain" && m["event"] == audit.EventCallDenied {
			a, _ := m["arguments"].(map[string]any)
			found = a["service"] == "web" && m["client_session_id"] == "thread-1"
		}
	}
	if !found || strings.Contains(asJSON(full), secret) {
		t.Errorf("audit.mine with include_arguments = %v", full)
	}
}
