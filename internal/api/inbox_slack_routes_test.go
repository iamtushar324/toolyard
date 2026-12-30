package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tusharbhardwaj/toolyard/internal/actor"
	"github.com/tusharbhardwaj/toolyard/internal/identity"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/inboxslack"
	"github.com/tusharbhardwaj/toolyard/internal/settings"
)

// fakeInboxSlack records what the routes ask of the Slack channel.
type fakeInboxSlack struct {
	calls []string
	err   error
}

func (f *fakeInboxSlack) call(s string) error { f.calls = append(f.calls, s); return f.err }

func (f *fakeInboxSlack) Configure(_ context.Context, bot, app string, auto *bool) error {
	say := ""
	if auto != nil {
		say = map[bool]string{true: " auto", false: " no auto"}[*auto]
	}
	return f.call("configure " + bot + " " + app + say)
}
func (f *fakeInboxSlack) SetAutoConnect(_ context.Context, on bool) error {
	return f.call(map[bool]string{true: "auto on", false: "auto off"}[on])
}
func (f *fakeInboxSlack) SetEnabled(_ context.Context, on bool) error {
	return f.call(map[bool]string{true: "enable", false: "disable"}[on])
}
func (f *fakeInboxSlack) Remove(context.Context) error { return f.call("remove") }
func (f *fakeInboxSlack) Status(context.Context) inboxslack.Status {
	return inboxslack.Status{Configured: true, Team: "Acme"}
}
func (f *fakeInboxSlack) Mine(_ context.Context, u *identity.User) (inboxslack.MyStatus, error) {
	return inboxslack.MyStatus{Available: true, State: "active", Account: u.Username}, nil
}
func (f *fakeInboxSlack) Connect(_ context.Context, u *identity.User) error {
	return f.call("connect " + u.Username)
}
func (f *fakeInboxSlack) Disconnect(_ context.Context, u *identity.User) error {
	return f.call("disconnect " + u.Username)
}
func (f *fakeInboxSlack) SetSkipPasskey(_ context.Context, u *identity.User, skip bool) error {
	return f.call(map[bool]string{true: "skip ", false: "require "}[skip] + u.Username)
}
func (f *fakeInboxSlack) Test(_ context.Context, u *identity.User) error {
	return f.call("test " + u.Username)
}

func TestInboxSlackRoutes(t *testing.T) {
	f := newInboxAPIFixture(t)
	if code, out := f.owner(t, http.MethodGet, "/v1/me/slack", nil); code != http.StatusOK || out["available"] != false {
		t.Fatalf("without the channel: %d %v", code, out)
	}
	if code, _ := f.owner(t, http.MethodPost, "/v1/me/slack/connect", map[string]any{}); code != http.StatusServiceUnavailable {
		t.Fatalf("connect without the channel: %d", code)
	}
	slack := &fakeInboxSlack{}
	f.srv.inboxSlack = slack
	var err error
	if f.srv.settings, err = settings.New(t.Context(), f.db); err != nil {
		t.Fatal(err)
	}

	if code, out := f.owner(t, http.MethodGet, "/v1/me/slack", nil); code != http.StatusOK || out["account"] != "tester" {
		t.Fatalf("mine: %d %v", code, out)
	}
	for _, c := range []struct {
		path string
		body map[string]any
		want string
	}{
		{"/v1/me/slack/connect", nil, "connect tester"},
		{"/v1/me/slack/test", nil, "test tester"},
		{"/v1/me/slack/passkey", map[string]any{"skip": true}, "skip tester"},
		{"/v1/me/slack/passkey", map[string]any{"skip": false}, "require tester"},
		{"/v1/me/slack/disconnect", nil, "disconnect tester"},
		{"/v1/chat/slack/configure", map[string]any{"bot_token": "xoxb-1", "app_token": "xapp-1"}, "configure xoxb-1 xapp-1"},
		{"/v1/chat/slack/configure", map[string]any{"bot_token": "xoxb-1", "app_token": "xapp-1", "auto_connect": true}, "configure xoxb-1 xapp-1 auto"},
		{"/v1/chat/slack/configure", map[string]any{"bot_token": "xoxb-1", "app_token": "xapp-1", "auto_connect": false}, "configure xoxb-1 xapp-1 no auto"},
		{"/v1/chat/slack/auto_on", nil, "auto on"},
		{"/v1/chat/slack/auto_off", nil, "auto off"},
		{"/v1/chat/slack/disable", nil, "disable"},
		{"/v1/chat/slack/enable", nil, "enable"},
		{"/v1/chat/slack/remove", nil, "remove"},
	} {
		slack.calls = nil
		body := c.body
		if body == nil {
			body = map[string]any{}
		}
		code, out := f.owner(t, http.MethodPost, c.path, body)
		if code != http.StatusOK || strings.Join(slack.calls, ",") != c.want {
			t.Errorf("%s: %d %v, calls %v, want %q", c.path, code, out, slack.calls, c.want)
		}
		if code, _ := f.owner(t, http.MethodGet, c.path, nil); code != http.StatusMethodNotAllowed {
			t.Errorf("GET %s: %d", c.path, code)
		}
	}
	slack.calls = nil
	if code, _ := f.owner(t, http.MethodPost, "/v1/chat/slack/other", map[string]any{}); code != http.StatusNotFound || len(slack.calls) != 0 {
		t.Fatalf("an unknown action: %d %v", code, slack.calls)
	}
	slack.err = errors.New("Slack refused the bot token")
	if code, out := f.owner(t, http.MethodPost, "/v1/chat/slack/configure", map[string]any{"bot_token": "xoxb-secret"}); code != http.StatusBadRequest || out["error"] != "Slack refused the bot token" {
		t.Fatalf("a refused token: %d %v", code, out)
	}
	if code, out := f.owner(t, http.MethodGet, "/v1/chat/status", nil); code != http.StatusOK || out["slack"].(map[string]any)["team"] != "Acme" {
		t.Fatalf("status: %d %v", code, out)
	}

	// Nobody without a session, and nobody's tokens in the audit log.
	for _, path := range []string{"/v1/me/slack", "/v1/me/slack/connect", "/v1/chat/slack/remove"} {
		method := http.MethodPost
		if path == "/v1/me/slack" {
			method = http.MethodGet
		}
		rec := httptest.NewRecorder()
		f.mux.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader("{}")))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s without a session: %d", path, rec.Code)
		}
	}
	var n, leaks int
	if err := f.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(CASE WHEN COALESCE(result_summary,'') LIKE '%xoxb%' OR COALESCE(result_summary,'') LIKE '%xapp%' THEN 1 ELSE 0 END), 0) FROM audit_events WHERE event_type LIKE 'chat.slack.%'`).Scan(&n, &leaks); err != nil {
		t.Fatal(err)
	}
	if n != 8 || leaks != 0 {
		t.Fatalf("%d audit rows of the channel, %d with a token", n, leaks)
	}
}

// No token can say where a person's decisions may come from.
func TestOperatorTokensCannotChangeTheSlackChannel(t *testing.T) {
	f := newInboxAPIFixture(t)
	slack := &fakeInboxSlack{}
	f.srv.inboxSlack = slack
	tok, _, err := identity.New(f.db).CreateOperatorToken(context.Background(), f.ownerID(t), "automation", []string{"owner"}, 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	h := f.srv.RoleGuard(f.mux)
	for _, path := range []string{"/v1/me/slack/connect", "/v1/me/slack/disconnect", "/v1/me/slack/passkey", "/v1/me/slack/test",
		"/v1/chat/slack/configure", "/v1/chat/slack/enable", "/v1/chat/slack/disable", "/v1/chat/slack/auto_on", "/v1/chat/slack/auto_off", "/v1/chat/slack/remove"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"skip":true}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
			t.Errorf("%s with an operator token: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	if len(slack.calls) != 0 {
		t.Fatalf("an operator token reached the channel: %v", slack.calls)
	}
}

// A decision in Slack leaves the same audit row as one on the page, except
// for how it was made.
func TestSlackDecisionLeavesTheAuditRowOfThePage(t *testing.T) {
	f := newInboxAPIFixture(t)
	ctx := context.Background()
	uid := f.ownerID(t)
	send := func(sub *inbox.Submission) *inbox.Request {
		res, err := f.svc.Submit(ctx, f.agent, sub)
		if err != nil || !res.OK {
			t.Fatalf("%+v %v", res, err)
		}
		f.svc.Flush()
		r, err := f.svc.Get(ctx, res.RequestID)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	ask := func(title string) *inbox.Request {
		return send(&inbox.Submission{SchemaVersion: inbox.SchemaVersionRich, Kind: inbox.KindQuestion, Title: title, Summary: "s", Message: "m",
			Audio: inbox.Audio{Script: "Should I go on with this now?"}, Urgency: inbox.UrgencySoon,
			Questions: []inbox.QuestionSpec{{ID: "go", Type: inbox.QuestionYesNo, Prompt: "Go on?"}}})
	}
	calls := func(title string) *inbox.Request {
		call := func(id string) inbox.SubmissionTool {
			return inbox.SubmissionTool{CallID: id, Target: "The cache key " + id, Operation: "write", ExpectedEffects: "The old key is removed.", AffectedScope: "Only this key", MaterialRisks: "The content must be built again.",
				Undo: "Build the cache again from its source.", Tool: "memory.delete", Required: true, Summary: "Delete the key " + id + ".", Params: map[string]any{"key": id}}
		}
		return send(&inbox.Submission{Task: &inbox.TaskContext{Objective: "Remove two old cache keys for the test."}, Kind: inbox.KindAccess, Title: title, Summary: "s",
			Message: "I want to remove two old keys.", Audio: inbox.Audio{Script: "I want to remove two old keys."}, Urgency: inbox.UrgencySoon,
			Facts: &inbox.Facts{WhyNow: "w", IfItGoesWrong: "g", Undo: "u"}, Tools: []inbox.SubmissionTool{call("one"), call("two")}})
	}
	answers := map[string]inbox.Answer{"go": {Value: true}}
	page := ask("On the page")
	if code, out := f.owner(t, http.MethodPost, "/v1/inbox/"+page.ID+"/decide", map[string]any{"action": "answer", "request_revision": page.Revision, "submission_id": "p1", "answers": answers, "note": "Fine."}); code != http.StatusOK {
		t.Fatalf("%d %v", code, out)
	}
	inSlack := ask("In Slack")
	u, err := identity.New(f.db).GetUserByID(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.svc.Decide(ctx, inSlack.ID, inbox.Decision{Action: "answer", RequestRevision: inSlack.Revision, SubmissionID: "s1", Answers: answers, Note: "Fine.",
		Decider: actor.Decider{UserID: u.ID, Email: u.Email, Name: u.Label(), Via: actor.ViaSlack, Ref: "U1"}})
	if err != nil {
		t.Fatal(err)
	}
	f.srv.AuditSlackDecision(ctx, r, r.Decider(), "answer", "Fine.")
	f.srv.AuditSlackLink(ctx, u, "connect", "ada (U1)")

	// One call accepted, one rejected. The Slack channel sends the same
	// action as the page (inboxslack.decisionFrom).
	verdicts := map[string]inbox.CallVerdict{"one": {Verdict: inbox.VerdictAccepted}, "two": {Verdict: inbox.VerdictRejected, Reason: "Keep it."}}
	pageCalls, slackCalls := calls("On the page"), calls("In Slack")
	if code, out := f.owner(t, http.MethodPost, "/v1/inbox/"+pageCalls.ID+"/decide", map[string]any{"action": "submit", "request_revision": pageCalls.Revision, "submission_id": "p2", "verdicts": verdicts, "note": "One only."}); code != http.StatusOK {
		t.Fatalf("%d %v", code, out)
	}
	r, err = f.svc.Decide(ctx, slackCalls.ID, inbox.Decision{Action: "submit", RequestRevision: slackCalls.Revision, SubmissionID: "s2", Verdicts: verdicts, Note: "One only.",
		Decider: actor.Decider{UserID: u.ID, Email: u.Email, Name: u.Label(), Via: actor.ViaSlack, Ref: "U1"}})
	if err != nil {
		t.Fatal(err)
	}
	f.srv.AuditSlackDecision(ctx, r, r.Decider(), "submit", "One only.")

	row := func(id string) map[string]string {
		var agent, decision, reason, by, name, via string
		if err := f.db.QueryRow(`SELECT COALESCE(agent_id,''), COALESCE(decision,''), COALESCE(reason,''), COALESCE(decided_by_user_id,''), COALESCE(decided_by_name,''), COALESCE(decided_via,'')
			FROM audit_events WHERE event_type = 'inbox.decide' AND approval_id = ?`, id).Scan(&agent, &decision, &reason, &by, &name, &via); err != nil {
			t.Fatal(err)
		}
		return map[string]string{"agent": agent, "decision": decision, "reason": reason, "by": by, "name": name, "via": via}
	}
	for _, pair := range [][2]*inbox.Request{{page, inSlack}, {pageCalls, slackCalls}} {
		a, b := row(pair[0].ID), row(pair[1].ID)
		if a["via"] != actor.ViaDashboard || b["via"] != actor.ViaSlack {
			t.Fatalf("via %q and %q", a["via"], b["via"])
		}
		delete(a, "via")
		delete(b, "via")
		x, _ := json.Marshal(a)
		y, _ := json.Marshal(b)
		if string(x) != string(y) {
			t.Fatalf("the page wrote %s\nSlack wrote %s", x, y)
		}
	}
	// A snoozed item stays open and names nobody. The row still does.
	later := ask("Later")
	by := actor.Decider{UserID: u.ID, Email: u.Email, Name: u.Label(), Via: actor.ViaSlack, Ref: "U1"}
	if r, err = f.svc.Decide(ctx, later.ID, inbox.Decision{Action: "snooze", SnoozeMinutes: 60, Decider: by}); err != nil || !r.IsOpen() {
		t.Fatalf("%v %v", r, err)
	}
	f.srv.AuditSlackDecision(ctx, r, by, "snooze", "")
	if got := row(later.ID); got["by"] != uid || got["via"] != actor.ViaSlack || got["decision"] != "snooze" {
		t.Fatalf("the row of a snooze: %v", got)
	}
	// It says who asked, too, and nothing about calls.
	if ev := f.decideRow(t, later.ID); ev.OwnerUserID != uid || ev.AgentName == "" || len(ev.Arguments) != 0 {
		t.Fatalf("the row of a snooze: %+v", ev)
	}
	var owner, summary string
	if err := f.db.QueryRow(`SELECT COALESCE(owner_user_id,''), COALESCE(result_summary,'') FROM audit_events WHERE event_type = 'inbox.slack.connect'`).Scan(&owner, &summary); err != nil || owner != uid || summary != "ada (U1)" {
		t.Fatalf("connect: %q %q %v", owner, summary, err)
	}
}
