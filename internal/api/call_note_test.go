package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tusharbhardwaj/toolyard/internal/actor"
	"github.com/tusharbhardwaj/toolyard/internal/audit"
	"github.com/tusharbhardwaj/toolyard/internal/callnote"
	"github.com/tusharbhardwaj/toolyard/internal/gateway"
	"github.com/tusharbhardwaj/toolyard/internal/identity"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/passkey/passkeytest"
	"github.com/tusharbhardwaj/toolyard/internal/policy"
	"github.com/tusharbhardwaj/toolyard/internal/sealbox"
	"github.com/tusharbhardwaj/toolyard/internal/store/storetest"
)

// twoCalls is an inbox request with two calls: "write" and "remove".
func (f *inboxAPIFixture) twoCalls(t *testing.T, title, key string, urgency string) *inbox.Request {
	t.Helper()
	ctx := actor.WithRaiser(context.Background(), actor.Raiser{
		CallerID: f.agent, ClientSessionID: "thread-7", ClientSessionClaimed: true, ClientKind: "t3",
	})
	res, err := f.svc.Submit(ctx, f.agent, &inbox.Submission{
		Task: &inbox.TaskContext{Objective: "Replace the marker of the test."}, Kind: inbox.KindAccess, Title: title, Summary: "s",
		Message: "I'd like to replace the marker.", Audio: inbox.Audio{Script: title}, Urgency: urgency,
		Facts: &inbox.Facts{WhyNow: "w", IfItGoesWrong: "g", Undo: "u"},
		Tools: []inbox.SubmissionTool{
			{CallID: "write", Target: "The marker record", Operation: "write", ExpectedEffects: "The marker is written.", AffectedScope: "One marker record", MaterialRisks: "The marker can replace existing content.", Undo: "Restore the previous marker value.", Tool: "memory.set", Required: true, Summary: "Write the marker.", Params: map[string]any{"key": key, "value": "v"}},
			{CallID: "remove", Target: "The old marker record", Operation: "write", ExpectedEffects: "The old marker is removed.", AffectedScope: "One marker record", MaterialRisks: "The old marker is gone.", Undo: "Write the old marker again.", Tool: "memory.delete", Required: true, Summary: "Remove the old marker.", Params: map[string]any{"key": key + "-old"}},
		}})
	if err != nil || !res.OK {
		t.Fatalf("submit %s: %v %+v", title, err, res)
	}
	f.svc.Flush()
	r, err := f.svc.Get(ctx, res.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// decideRow is the inbox.decide row of a request as GET /v1/audit shows it
// to the person who owns the agent.
func (f *inboxAPIFixture) decideRow(t *testing.T, requestID string) audit.Event {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/audit?limit=200", nil)
	req.AddCookie(f.cookie)
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	var rows []audit.Event
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("audit: %d %v", rec.Code, err)
	}
	var found []audit.Event
	for _, r := range rows {
		if r.EventType == "inbox.decide" && r.ApprovalID == requestID {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d inbox.decide rows for %s, want 1", len(found), requestID)
	}
	return found[0]
}

type rowCall struct {
	CallID  string         `json:"call_id"`
	Tool    string         `json:"tool"`
	Params  map[string]any `json:"params"`
	Verdict string         `json:"verdict"`
	GrantID string         `json:"grant_id"`
}

func rowCalls(t *testing.T, ev audit.Event) map[string]rowCall {
	t.Helper()
	var a struct {
		Calls []rowCall `json:"calls"`
	}
	if err := json.Unmarshal(ev.Arguments, &a); err != nil {
		t.Fatalf("arguments %s: %v", ev.Arguments, err)
	}
	out := map[string]rowCall{}
	for _, c := range a.Calls {
		out[c.CallID] = c
	}
	return out
}

// Whichever route decides an inbox request, its one inbox.decide row says
// who asked (the agent, its owner, the session it named), who decided and
// with what, and for each call what it was for and what was decided.
func TestInboxDecideRowsNameEachCall(t *testing.T) {
	f := newInboxAPIFixture(t)
	ctx := context.Background()
	uid := f.ownerID(t)
	if _, err := f.db.ExecContext(ctx, `UPDATE users SET email = 'tess@example.com', display_name = 'Tess' WHERE id = ?`, uid); err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, r *inbox.Request, key, via, write, remove string) {
		t.Helper()
		ev := f.decideRow(t, r.ID)
		if ev.AgentID != f.agent || ev.AgentName != "claude-cloud-3" || ev.OwnerUserID != uid || ev.OwnerEmail != "tess@example.com" || ev.OwnerName != "Tess" {
			t.Errorf("who asked: agent %q %q, owner %q %q %q", ev.AgentID, ev.AgentName, ev.OwnerUserID, ev.OwnerEmail, ev.OwnerName)
		}
		if ev.ClientSessionID != "thread-7" || !ev.ClientSessionClaimed || ev.ClientKind != "t3" {
			t.Errorf("session: %q claimed=%v kind %q", ev.ClientSessionID, ev.ClientSessionClaimed, ev.ClientKind)
		}
		if ev.DecidedVia != via {
			t.Errorf("decided via %q, want %q", ev.DecidedVia, via)
		}
		if via != actor.ViaPushToken && (ev.DecidedByUserID != uid || ev.DecidedByEmail != "tess@example.com" || ev.DecidedByName != "Tess") {
			t.Errorf("decided by %q %q %q", ev.DecidedByUserID, ev.DecidedByEmail, ev.DecidedByName)
		}
		calls := rowCalls(t, ev)
		w, rm := calls["write"], calls["remove"]
		if len(calls) != 2 || w.Tool != "memory.set" || rm.Tool != "memory.delete" {
			t.Fatalf("calls = %+v", calls)
		}
		eq := func(c rowCall, param string) any {
			m, _ := c.Params[param].(map[string]any)
			return m["eq"]
		}
		if eq(w, "key") != key || eq(w, "value") != "v" || eq(rm, "key") != key+"-old" {
			t.Errorf("params: %v / %v", w.Params, rm.Params)
		}
		if w.Verdict != write || rm.Verdict != remove {
			t.Errorf("verdicts: write %q, remove %q; want %q, %q", w.Verdict, rm.Verdict, write, remove)
		}
		if (w.GrantID != "") != (write == "allowed") || (rm.GrantID != "") != (remove == "allowed") {
			t.Errorf("grants: write %q, remove %q", w.GrantID, rm.GrantID)
		}
	}
	submit := func(r *inbox.Request, write, remove string) map[string]any {
		return map[string]any{"action": "submit", "request_revision": r.Revision, "submission_id": "decide-1", "verdicts": map[string]any{
			"write": map[string]any{"verdict": write}, "remove": map[string]any{"verdict": remove}}}
	}

	t.Run("dashboard", func(t *testing.T) {
		r := f.twoCalls(t, "Replace marker one", "one", inbox.UrgencySoon)
		if code, out := f.owner(t, http.MethodPost, "/v1/inbox/"+r.ID+"/decide", submit(r, inbox.VerdictAccepted, inbox.VerdictRejected)); code != http.StatusOK {
			t.Fatalf("decide: %d %v", code, out)
		}
		check(t, r, "one", actor.ViaDashboard, "allowed", "rejected")
	})

	t.Run("dashboard rejects all", func(t *testing.T) {
		r := f.twoCalls(t, "Replace marker two", "two", inbox.UrgencySoon)
		if code, out := f.owner(t, http.MethodPost, "/v1/inbox/"+r.ID+"/decide", submit(r, inbox.VerdictRejected, inbox.VerdictRejected)); code != http.StatusOK {
			t.Fatalf("decide: %d %v", code, out)
		}
		check(t, r, "two", actor.ViaDashboard, "rejected", "rejected")
	})

	t.Run("batch", func(t *testing.T) {
		r := f.twoCalls(t, "Replace marker three", "three", inbox.UrgencySoon)
		code, out := f.owner(t, http.MethodPost, "/v1/inbox/batch", map[string]any{"ids": []string{r.ID}, "action": "deny"})
		if code != http.StatusOK || out["done"] != float64(1) {
			t.Fatalf("batch: %d %v", code, out)
		}
		check(t, r, "three", actor.ViaDashboardBatch, "rejected", "rejected")
	})

	t.Run("notification", func(t *testing.T) {
		r := f.twoCalls(t, "Replace marker four", "four", inbox.UrgencyNow)
		tok := ""
		for _, p := range *f.pushes {
			if p.RequestID == r.ID {
				tok = p.TapToken
			}
		}
		if tok == "" {
			t.Fatalf("no notification for %s: %+v", r.ID, *f.pushes)
		}
		b, _ := json.Marshal(map[string]string{"token": tok, "action": inbox.TapDeny})
		req := httptest.NewRequest(http.MethodPost, "/v1/inbox/decide-by-token", bytes.NewReader(b))
		rec := httptest.NewRecorder()
		f.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("tap: %d %s", rec.Code, rec.Body.String())
		}
		check(t, r, "four", actor.ViaPushToken, "rejected", "rejected")
	})

	t.Run("operator", func(t *testing.T) {
		tok, _, err := identity.New(f.db).CreateOperatorToken(ctx, uid, "automation", []string{"owner"}, 0, "test")
		if err != nil {
			t.Fatal(err)
		}
		r := f.twoCalls(t, "Replace marker five", "five", inbox.UrgencySoon)
		b, _ := json.Marshal(submit(r, inbox.VerdictAccepted, inbox.VerdictRejected))
		req := httptest.NewRequest(http.MethodPost, "/v1/inbox/"+r.ID+"/decide", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		f.srv.RoleGuard(f.mux).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("operator: %d %s", rec.Code, rec.Body.String())
		}
		check(t, r, "five", actor.ViaOperator, "allowed", "rejected")
	})

	t.Run("slack", func(t *testing.T) {
		r := f.twoCalls(t, "Replace marker six", "six", inbox.UrgencySoon)
		by := actor.Decider{UserID: uid, Email: "tess@example.com", Name: "Tess", Via: actor.ViaSlack, Ref: "U1"}
		decided, err := f.svc.Decide(ctx, r.ID, inbox.Decision{Action: "submit", RequestRevision: r.Revision, SubmissionID: "slack-1", Decider: by,
			Verdicts: map[string]inbox.CallVerdict{"write": {Verdict: inbox.VerdictAccepted}, "remove": {Verdict: inbox.VerdictRejected}}})
		if err != nil {
			t.Fatal(err)
		}
		f.srv.AuditSlackDecision(ctx, decided, by, "submit", "")
		check(t, r, "six", actor.ViaSlack, "allowed", "rejected")
	})

	// Last: a registered passkey is asked for from here on.
	t.Run("passkey", func(t *testing.T) {
		auth := passkeytest.New("https://example.com")
		code, out := f.owner(t, http.MethodPost, "/v1/passkeys/register/begin", map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("register begin: %d %v", code, out)
		}
		var creation protocol.CredentialCreation
		remarshal(t, out["options"], &creation)
		cred, err := auth.Create(&creation)
		if err != nil {
			t.Fatal(err)
		}
		if code, out = f.owner(t, http.MethodPost, "/v1/passkeys/register/finish",
			map[string]any{"session_id": out["session_id"], "name": "phone", "credential": json.RawMessage(cred)}); code != http.StatusOK {
			t.Fatalf("register finish: %d %v", code, out)
		}
		r := f.twoCalls(t, "Replace the prod marker", "prod-marker", inbox.UrgencySoon)
		decision := submit(r, inbox.VerdictAccepted, inbox.VerdictAccepted)
		if code, out = f.owner(t, http.MethodPost, "/v1/inbox/"+r.ID+"/decide", decision); code != http.StatusPreconditionRequired {
			t.Fatalf("decide without the passkey: %d %v", code, out)
		}
		if code, out = f.owner(t, http.MethodPost, "/v1/inbox/"+r.ID+"/passkey", map[string]any{"decision": decision}); code != http.StatusOK {
			t.Fatalf("passkey begin: %d %v", code, out)
		}
		var assertion protocol.CredentialAssertion
		remarshal(t, out["options"], &assertion)
		resp, err := auth.Get(&assertion, uid)
		if err != nil {
			t.Fatal(err)
		}
		decision["passkey"] = map[string]any{"session_id": out["session_id"], "response": json.RawMessage(resp)}
		if code, out = f.owner(t, http.MethodPost, "/v1/inbox/"+r.ID+"/decide", decision); code != http.StatusOK {
			t.Fatalf("decide with the passkey: %d %v", code, out)
		}
		check(t, r, "prod-marker", actor.ViaPasskey, "allowed", "allowed")
	})
}

// A decision that settles no call says nothing about the calls, and the
// params of a personal GitHub call stay between toolyard and its owner.
func TestInboxDecideRowLeavesOut(t *testing.T) {
	f := newInboxAPIFixture(t)
	r := f.twoCalls(t, "Replace the marker", "later", inbox.UrgencySoon)
	if code, out := f.owner(t, http.MethodPost, "/v1/inbox/"+r.ID+"/decide", map[string]any{"action": "snooze", "snooze_minutes": 30}); code != http.StatusOK {
		t.Fatalf("snooze: %d %v", code, out)
	}
	if ev := f.decideRow(t, r.ID); len(ev.Arguments) != 0 {
		t.Errorf("a snooze row carries %s", ev.Arguments)
	}

	ev := f.srv.inboxDecideEvent(context.Background(), &inbox.Request{ID: "rq_1", AgentID: f.agent, Tools: []inbox.ToolRequest{{
		CallID: "comment", Tool: "github.create_pull_request_comment", Decision: inbox.ToolRefused,
		Params:    map[string]inbox.Constraint{"body": {Op: "eq", Eq: "private words"}},
		Requested: map[string]inbox.Constraint{"body": {Op: "eq", Eq: "more private words"}},
	}}}, "submit", "")
	if strings.Contains(string(ev.Arguments), "private words") {
		t.Errorf("the row shows a personal GitHub call: %s", ev.Arguments)
	}
	if c := rowCalls(t, ev)["comment"]; c.Tool != "github.create_pull_request_comment" || c.Verdict != "rejected" || c.Params != nil {
		t.Errorf("personal GitHub call = %+v", c)
	}
}

// The public key needs no session, says nothing about the private one, and
// answers 404 while notes are off.
func TestCallNoteKeyRoute(t *testing.T) {
	ctx := context.Background()
	db := storetest.Open(t)
	raw := make([]byte, sealbox.MasterKeySize)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	cipher, err := sealbox.NewCipher(raw)
	if err != nil {
		t.Fatal(err)
	}
	on, err := callnote.New(ctx, db, cipher)
	if err != nil {
		t.Fatal(err)
	}
	off, err := callnote.New(ctx, db, nil)
	if err != nil {
		t.Fatal(err)
	}
	get := func(notes CallNoteKey, method string) *httptest.ResponseRecorder {
		srv := New(ctx, Options{Identity: identity.New(db), Audit: audit.New(db), CallNotes: notes,
			SessionKey: []byte("0123456789abcdef0123456789abcdef")})
		mux := http.NewServeMux()
		srv.Routes(mux)
		req := httptest.NewRequest(method, "/v1/call-note/key", nil)
		req.Header.Set("X-Requested-With", "toolyard")
		rec := httptest.NewRecorder()
		srv.HardenAPI(srv.RoleGuard(mux)).ServeHTTP(rec, req)
		return rec
	}

	rec := get(on, http.MethodGet)
	var key map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &key); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("key: %d %s (%v)", rec.Code, rec.Body.String(), err)
	}
	pub, err := base64.RawURLEncoding.DecodeString(key["x"])
	sum := sha256.Sum256(pub)
	if err != nil || len(pub) != 32 || len(key) != 4 || key["alg"] != "EdDSA" || key["crv"] != "Ed25519" || key["kid"] != hex.EncodeToString(sum[:])[:16] {
		t.Fatalf("key = %v (%v)", key, err)
	}
	for name, notes := range map[string]CallNoteKey{"not wired": nil, "no secrets key": off} {
		if rec := get(notes, http.MethodGet); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if rec := get(on, http.MethodPost); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: %d %s", rec.Code, rec.Body.String())
	}
}

// releaseServer gives gw the upstream "rel", with one tool of each
// protection.
func releaseServer(t *testing.T, gw *gateway.Gateway) {
	t.Helper()
	m := server.NewMCPServer("rel", "1.0.0")
	for name, protect := range map[string]string{"remove_release": "human", "start_release": "ask", "list_releases": ""} {
		tool := mcp.NewTool(name, mcp.WithString("service"), mcp.WithNumber("replicas"), mcp.WithObject("notes"))
		if protect != "" {
			tool.Meta = mcp.NewMetaFromMap(map[string]any{gateway.ProtectMeta: protect})
		}
		m.AddTool(tool, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ran"), nil
		})
	}
	up := httptest.NewServer(server.NewStreamableHTTPServer(m))
	t.Cleanup(up.Close)
	if err := gw.AddUpstream(context.Background(), gateway.UpstreamConfig{Name: "rel", Transport: "http", URL: up.URL}); err != nil {
		t.Fatal(err)
	}
}

// A person who allows a protected tool hears that it still asks; the stored
// rule is answered as before.
func TestPolicyRouteSaysWhenARuleDoesLess(t *testing.T) {
	e := newActorEnv(t)
	e.srv.policy = policy.New(e.db)
	releaseServer(t, e.gw)
	for _, tc := range []struct {
		scope, target, action string
		notice                string
	}{
		{"tool", "rel.remove_release", "allow", "still asks each time"},
		{"tool", "rel.remove_release", "deny", ""},
		{"tool", "rel.start_release", "allow", ""},
		{"tool", "rel.list_releases", "allow", ""},
		{"upstream", "rel", "allow", "opens none of the 2 protected tool(s) of rel"},
		{"upstream", "rel", "deny", ""},
	} {
		b, _ := json.Marshal(map[string]any{"scope": tc.scope, "target": tc.target, "action": tc.action, "force": true})
		rec := e.do(t, e.cookie, http.MethodPost, "/v1/policies", string(b))
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", tc.action, tc.target, rec.Code, rec.Body.String())
		}
		notice, _ := out["notice"].(string)
		if (notice == "") != (tc.notice == "") || !strings.Contains(notice, tc.notice) {
			t.Errorf("%s %s: notice %q, want %q", tc.action, tc.target, notice, tc.notice)
		}
		if out["scope"] != tc.scope || out["target"] != tc.target || out["action"] != tc.action || out["id"] == nil {
			t.Errorf("%s %s answered %v", tc.action, tc.target, out)
		}
	}
}
