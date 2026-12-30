package inboxslack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/tusharbhardwaj/toolyard/internal/actor"
	"github.com/tusharbhardwaj/toolyard/internal/identity"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/sealbox"
	"github.com/tusharbhardwaj/toolyard/internal/settings"
	"github.com/tusharbhardwaj/toolyard/internal/store"
	"github.com/tusharbhardwaj/toolyard/internal/store/storetest"
)

type everyTool struct{}

func (everyTool) Access(_ context.Context, _, tool string, _ map[string]any) (string, string) {
	return inbox.AccessRestricted, strings.SplitN(tool, ".", 2)[0]
}

// passkeys says that these people registered one, and accepts none.
type passkeys map[string]bool

func (p passkeys) CheckEnabled(context.Context) (bool, error) { return len(p) > 0, nil }
func (p passkeys) CheckEnabledFor(_ context.Context, user string) (bool, error) {
	return p[user], nil
}
func (p passkeys) VerifyCredential(context.Context, string, *inbox.PasskeyAssertion) (string, error) {
	return "", fmt.Errorf("no passkey here")
}

// gate is passkeys with a hook: before runs once, in the middle of the next
// decision, just before it is stored.
type gate struct {
	passkeys
	before func()
}

func (g *gate) CheckEnabledFor(ctx context.Context, user string) (bool, error) {
	if f := g.before; f != nil {
		g.before = nil
		f()
	}
	return g.passkeys.CheckEnabledFor(ctx, user)
}

type testEnv struct {
	t        *testing.T
	ctx      context.Context
	db       *store.DB
	slack    *fakeSlack
	settings *settings.Service
	ids      *identity.Service
	inbox    *inbox.Service
	svc      *Service
	passkeys passkeys
	gate     *gate

	mu     sync.Mutex
	at     time.Time
	deaf   bool     // the Inbox's notifications get lost
	events []string // the audit rows
	rules  inbox.AttentionConfig

	ada, bob           *identity.User // ada has a Slack account U1, bob U2
	adaAgent, bobAgent string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	e := &testEnv{t: t, ctx: context.Background(), db: storetest.Open(t), slack: newFakeSlack(t), passkeys: passkeys{}, at: time.Now().UTC().Truncate(time.Second),
		rules: inbox.AttentionConfig{Location: time.UTC, DigestTimes: []string{}}}
	e.gate = &gate{passkeys: e.passkeys}
	now := func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.at }
	e.slack.now = now
	var err error
	if e.settings, err = settings.New(e.ctx, e.db); err != nil {
		t.Fatal(err)
	}
	e.ids = identity.New(e.db)
	e.ada, e.adaAgent = e.addPerson("ada")
	e.bob, e.bobAgent = e.addPerson("bob")
	e.slack.addUser("ada@example.com", "U1", "ada.l")
	e.slack.addUser("bob@example.com", "U2", "bob.b")
	e.inbox, err = inbox.New(e.ctx, inbox.Options{DB: e.db, Catalog: everyTool{}, Passkeys: e.gate, Now: now,
		Notify: func(ctx context.Context, p inbox.Push) {
			e.mu.Lock()
			deaf := e.deaf
			e.mu.Unlock()
			if !deaf {
				e.svc.Deliver(ctx, p)
			}
		},
		Attention: func() inbox.AttentionConfig { e.mu.Lock(); defer e.mu.Unlock(); return e.rules },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.inbox.Flush)
	cipher, err := sealbox.NewCipher(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	e.svc = New(Options{DB: e.db, Settings: e.settings, Cipher: cipher, Inbox: e.inbox, PublicURL: "https://toolyard.example",
		AgentName: func(context.Context, string) string { return "Release <agent>" },
		User:      e.ids.GetUserByID, Location: func() *time.Location { return time.UTC }, Now: now,
		Picture: func(_ context.Context, sha string) (io.ReadCloser, string, error) {
			return io.NopCloser(strings.NewReader("picture " + sha)), "image/png", nil
		},
		HasPasskey: e.passkeys.CheckEnabledFor,
		Decided: func(_ context.Context, _ *inbox.Request, by actor.Decider, action, note string) {
			e.event("decide %s %s via=%s ref=%s", by.Email, action, by.Via, by.Ref)
		},
		LinkChanged: func(_ context.Context, u *identity.User, event, account string) {
			e.event("%s %s %s", event, u.Email, account)
		},
		APIBase: e.slack.srv.URL + "/api"})
	return e
}

func (e *testEnv) event(format string, args ...any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, fmt.Sprintf(format, args...))
}

func (e *testEnv) log() string { e.mu.Lock(); defer e.mu.Unlock(); return strings.Join(e.events, "\n") }

func (e *testEnv) advance(d time.Duration) { e.mu.Lock(); e.at = e.at.Add(d); e.mu.Unlock() }

func (e *testEnv) addPerson(name string) (*identity.User, string) {
	e.t.Helper()
	id, role := "u_"+name, identity.RoleMember
	if name == "ada" {
		role = identity.RoleAdmin
	}
	if _, err := e.db.Exec(`INSERT INTO users(id, username, password_hash, email, role, status, created_at, updated_at) VALUES(?,?,'x',?,?,?,1,1)`,
		id, name, name+"@example.com", role, identity.StatusActive); err != nil {
		e.t.Fatal(err)
	}
	_, a, err := e.ids.CreateAgentWithToken(e.ctx, id, name+"-agent")
	if err != nil {
		e.t.Fatal(err)
	}
	u, err := e.ids.GetUserByID(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return u, a.ID
}

func (e *testEnv) configure() {
	e.t.Helper()
	if err := e.svc.Configure(e.ctx, "xoxb-1", "xapp-1-A1-1", nil); err != nil {
		e.t.Fatal(err)
	}
}

// connect links a person's Slack account the way they do it.
func (e *testEnv) connect(u *identity.User, slackID string) {
	e.t.Helper()
	if err := e.svc.Connect(e.ctx, u); err != nil {
		e.t.Fatal(err)
	}
	e.press(slackID, actLinkYes, e.linkNonce(slackID))
	if st, err := e.svc.Mine(e.ctx, u); err != nil || st.State != linkActive {
		e.t.Fatalf("not connected: %+v %v", st, err)
	}
}

// ready is an environment with the app set up and both people connected.
func ready(t *testing.T) *testEnv {
	e := newTestEnv(t)
	e.configure()
	e.connect(e.ada, "U1")
	e.connect(e.bob, "U2")
	return e
}

func (e *testEnv) linkNonce(slackID string) string {
	e.t.Helper()
	ms := e.slack.shown("D-" + slackID)
	if len(ms) == 0 {
		e.t.Fatal("no Connect message")
	}
	b := elements(ms[len(ms)-1])[actLinkYes]
	if b == nil {
		e.t.Fatalf("no Connect button in %s", words(ms[len(ms)-1]))
	}
	return b["value"].(string)
}

// press is one button press in the newest message of a person.
func (e *testEnv) press(slackID, action, value string) {
	e.t.Helper()
	e.pressIn("T1", slackID, map[string]any{"action_id": action, "value": value}, nil)
}

func (e *testEnv) pressIn(team, slackID string, action, view map[string]any) {
	e.t.Helper()
	c, err := e.svc.config()
	if err != nil {
		e.t.Fatal(err)
	}
	e.pressOn(c, team, slackID, action, view)
}

// pressOn is a press that arrives on the connection opened for c.
func (e *testEnv) pressOn(c *config, team, slackID string, action, view map[string]any) {
	e.t.Helper()
	channel := "D-" + slackID
	in := map[string]any{"type": "block_actions", "team": map[string]any{"id": team}, "user": map[string]any{"id": slackID, "team_id": team},
		"trigger_id": "tr1", "container": map[string]any{"message_ts": e.slack.lastTS(channel), "channel_id": channel}, "actions": []any{action}}
	if view != nil {
		in["view"] = view
	}
	b, _ := json.Marshal(in)
	acked := 0
	e.svc.handle(e.ctx, c, "interactive", b, time.Now(), func(answer map[string]any) {
		if acked++; answer != nil {
			e.t.Errorf("a press was answered with %v", answer)
		}
	})
	if acked != 1 {
		e.t.Errorf("a press was acknowledged %d times", acked)
	}
}

// submit sends a window back with these fields and returns the answer.
func (e *testEnv) submit(slackID string, window map[string]any, values map[string]any) map[string]any {
	e.t.Helper()
	var got map[string]any
	acked := 0
	e.submitTo(slackID, window, values, func(answer map[string]any) { got = answer; acked++ })
	if acked != 1 {
		e.t.Errorf("a window was answered %d times", acked)
	}
	return got
}

func (e *testEnv) submitTo(slackID string, window map[string]any, values map[string]any, ack func(map[string]any)) {
	e.t.Helper()
	c, err := e.svc.config()
	if err != nil {
		e.t.Fatal(err)
	}
	state := map[string]any{}
	known := inputs(window)
	for id, v := range values {
		if known[id] == nil {
			e.t.Fatalf("the window has no field %q", id)
		}
		state[id] = map[string]any{actValue: v}
	}
	b, _ := json.Marshal(map[string]any{"type": "view_submission", "team": map[string]any{"id": "T1"}, "user": map[string]any{"id": slackID, "team_id": "T1"},
		"view": map[string]any{"id": "V1", "hash": "h", "callback_id": window["callback_id"], "private_metadata": window["private_metadata"], "state": map[string]any{"values": state}}})
	e.svc.handle(e.ctx, c, "interactive", b, time.Now(), func(answer map[string]any) {
		if v, ok := answer["view"].(view); ok {
			var back map[string]any
			vb, _ := json.Marshal(v)
			_ = json.Unmarshal(vb, &back)
			if err := checkView(back); err != nil {
				e.t.Errorf("the answer has a window that Slack refuses: %v", err)
			}
		}
		ack(answer)
	})
}

// patch changes the stored item as the background check does.
func (e *testEnv) patch(id string, change func(doc map[string]any)) {
	e.t.Helper()
	var raw string
	if err := e.db.QueryRow(`SELECT doc FROM inbox_requests WHERE id = ?`, id).Scan(&raw); err != nil {
		e.t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		e.t.Fatal(err)
	}
	at := e.svc.now().UnixMilli()
	doc["updated_at"] = at
	change(doc)
	b, _ := json.Marshal(doc)
	if _, err := e.db.Exec(`UPDATE inbox_requests SET doc = ?, updated_at = ? WHERE id = ?`, string(b), at, id); err != nil {
		e.t.Fatal(err)
	}
}

// warn adds a warning to the first call.
func (e *testEnv) warn(id string) {
	e.t.Helper()
	e.patch(id, func(doc map[string]any) {
		doc["tools"].([]any)[0].(map[string]any)["flags"] = []any{map[string]any{"level": inbox.LevelRed, "label": "Deletes data", "why": "It drops a table."}}
	})
}

func pick(v string) map[string]any {
	return map[string]any{"type": "radio_buttons", "selected_option": map[string]any{"value": v}}
}

func write(s string) map[string]any { return map[string]any{"type": "plain_text_input", "value": s} }

func (e *testEnv) send(agent string, sub *inbox.Submission) *inbox.Request {
	e.t.Helper()
	res, err := e.inbox.Submit(e.ctx, agent, sub)
	if err != nil || !res.OK {
		e.t.Fatalf("submit: %+v %v", res, err)
	}
	e.inbox.Flush()
	return e.get(res.RequestID)
}

func (e *testEnv) get(id string) *inbox.Request {
	e.t.Helper()
	r, err := e.inbox.Get(e.ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *testEnv) newest(channel string) message {
	e.t.Helper()
	ms := e.slack.shown(channel)
	if len(ms) == 0 {
		e.t.Fatalf("no message in %s", channel)
	}
	return ms[len(ms)-1]
}

func question(urgency string, qs ...inbox.QuestionSpec) *inbox.Submission {
	if len(qs) == 0 {
		qs = []inbox.QuestionSpec{{ID: "go", Type: inbox.QuestionYesNo, Prompt: "Shall I retire the v1 endpoint?"}}
	}
	return &inbox.Submission{SchemaVersion: inbox.SchemaVersionRich, Kind: inbox.KindQuestion, Title: "Retire the v1 endpoint?", Summary: "Two callers are left.",
		Message: "Two callers are **left**: <!channel> `billing` and `export`.", Audio: inbox.Audio{Script: "Should I retire it now?"}, Urgency: urgency, Questions: qs}
}

func access(urgency string) *inbox.Submission {
	call := func(id, tool, env string) inbox.SubmissionTool {
		return inbox.SubmissionTool{CallID: id, Tool: tool, Required: true, Summary: "Run " + tool, Target: "The billing API", Operation: "write",
			ExpectedEffects: "The new handler is live.", AffectedScope: "The billing API", MaterialRisks: "Invoices can stop.", Undo: "Deploy the last release.",
			Params: map[string]any{"env": env, "note": "a\nb"}}
	}
	return &inbox.Submission{Kind: inbox.KindAccess, Title: "Ship billing v2", Summary: "I need two calls to ship it.", Message: "The handler is behind a flag.",
		Task: &inbox.TaskContext{Objective: "Ship the billing handler with its flag off."}, Facts: &inbox.Facts{WhyNow: "The invoices wait.", IfItGoesWrong: "The flag is off.", Undo: "Redeploy."},
		Audio: inbox.Audio{Script: "I want to ship billing v2. I need two calls for that."}, Urgency: urgency,
		Tools: []inbox.SubmissionTool{call("migrate", "db.migrate", "staging"), call("deploy", "deploy.run", "staging")}}
}

// ---- the app and the accounts ----

func TestConfigureChecksTheTokens(t *testing.T) {
	e := newTestEnv(t)
	for _, c := range []struct{ bot, app, want string }{
		{"xoxp-1", "xapp-1-A1-1", "starts with xoxb-"},
		{"xoxb-1", "xoxb-1", "starts with xapp-"},
		{"xoxb-wrong", "xapp-1-A1-1", "invalid_auth"},
		{"xoxb-1", "xapp-1-A2-1", "different Slack apps"},
		{"xoxb-1", "xapp-1-A1-2", "connections:write"},
	} {
		if err := e.svc.Configure(e.ctx, c.bot, c.app, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %s: %v, want %q", c.bot, c.app, err, c.want)
		}
	}
	e.slack.scopes = "chat:write"
	if err := e.svc.Configure(e.ctx, "xoxb-1", "xapp-1-A1-1", nil); err == nil || !strings.Contains(err.Error(), "users:read.email") {
		t.Errorf("missing scopes: %v", err)
	}
	if st := e.svc.Status(e.ctx); st.Configured || st.Enabled {
		t.Fatalf("a refused app was stored: %+v", st)
	}
	e.slack.scopes = strings.Join(Scopes, ",")
	e.configure()
	st := e.svc.Status(e.ctx)
	if !st.Configured || !st.Enabled || st.Team != "Acme" || st.AppID != "A1" || !strings.HasPrefix(st.ManifestURL, "https://api.slack.com/apps?") {
		t.Fatalf("status: %+v", st)
	}
	for _, k := range []string{settings.SlackBotToken, settings.SlackAppToken} {
		if v := e.settings.GetString(k, ""); v == "" || strings.Contains(v, "xoxb") || strings.Contains(v, "xapp") {
			t.Errorf("%s is not sealed: %q", k, v)
		}
	}
	if err := e.svc.Remove(e.ctx); err != nil {
		t.Fatal(err)
	}
	if st := e.svc.Status(e.ctx); st.Configured || st.Enabled {
		t.Fatalf("after remove: %+v", st)
	}
}

func TestAPersonConnectsTheirOwnAccount(t *testing.T) {
	e := newTestEnv(t)
	if err := e.svc.Connect(e.ctx, e.ada); err == nil {
		t.Fatal("connected while the channel is off")
	}
	e.configure()
	if err := e.svc.Connect(e.ctx, e.ada); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.svc.Mine(e.ctx, e.ada); st.State != linkPending || st.Account != "ada.l" {
		t.Fatalf("before the confirmation: %+v", st)
	}
	nonce := e.linkNonce("U1")
	// Another Slack account cannot confirm it, and an unconfirmed account decides nothing.
	e.press("U2", actLinkYes, nonce)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.press("U1", actOption+":0", r.ID)
	if st, _ := e.svc.Mine(e.ctx, e.ada); st.State != linkPending || !e.get(r.ID).IsOpen() {
		t.Fatalf("%+v, item %s", st, e.get(r.ID).Status)
	}
	e.press("U1", actLinkYes, nonce)
	if st, _ := e.svc.Mine(e.ctx, e.ada); st.State != linkActive {
		t.Fatalf("after the confirmation: %+v", st)
	}
	if got := words(e.newest("D-U1")); !strings.Contains(got, "Connected to toolyard") || !strings.Contains(got, "1 item waits") {
		t.Fatalf("the Connect message: %s", got)
	}
	// The item that already waited comes too.
	e.svc.Sync(e.ctx)
	if got := words(e.newest("D-U1")); !strings.Contains(got, "Retire the v1 endpoint?") {
		t.Fatalf("no card: %s", got)
	}
	// The same button again changes nothing.
	e.press("U1", actLinkYes, nonce)
	if err := e.svc.Connect(e.ctx, e.ada); err == nil || !strings.Contains(err.Error(), "already connected") {
		t.Fatalf("connect twice: %v", err)
	}
	if e.log() != "connect ada@example.com ada.l (U1)" {
		t.Fatalf("audit: %s", e.log())
	}

	// One Slack account decides for one person.
	e.slack.addUser("bob@example.com", "U1", "ada.l")
	if err := e.svc.Connect(e.ctx, e.bob); err == nil || !strings.Contains(err.Error(), "another toolyard account") {
		t.Fatalf("a taken account: %v", err)
	}
	e.slack.users = map[string]map[string]any{}
	if err := e.svc.Connect(e.ctx, e.bob); err == nil || !strings.Contains(err.Error(), "no active account with your email") {
		t.Fatalf("no Slack account: %v", err)
	}

	if err := e.svc.Disconnect(e.ctx, e.ada); err != nil {
		t.Fatal(err)
	}
	e.press("U1", actOption+":0", r.ID)
	if !e.get(r.ID).IsOpen() {
		t.Fatal("a disconnected account decided")
	}
	if got := words(e.slack.window(t)); !strings.Contains(got, "not connected") {
		t.Fatalf("window: %s", got)
	}
}

func TestConnectButtonExpiresAndCanBeRefused(t *testing.T) {
	e := newTestEnv(t)
	e.configure()
	if err := e.svc.Connect(e.ctx, e.ada); err != nil {
		t.Fatal(err)
	}
	old := e.linkNonce("U1")
	e.advance(connectTTL + time.Minute)
	e.press("U1", actLinkYes, old)
	if st, _ := e.svc.Mine(e.ctx, e.ada); st.State != "" {
		t.Fatalf("an old button connected: %+v", st)
	}
	if err := e.svc.Connect(e.ctx, e.ada); err != nil {
		t.Fatal(err)
	}
	now := e.linkNonce("U1")
	e.press("U1", actLinkYes, old)
	if st, _ := e.svc.Mine(e.ctx, e.ada); st.State != linkPending {
		t.Fatalf("a replaced button connected: %+v", st)
	}
	e.press("U1", actLinkNo, now)
	if st, _ := e.svc.Mine(e.ctx, e.ada); st.State != "" {
		t.Fatalf("after No: %+v", st)
	}
	if e.log() != "" {
		t.Fatalf("audit: %s", e.log())
	}
}

// ---- cards and decisions ----

func TestOnePressAnswersAndClosesTheCard(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.svc.Sync(e.ctx)
	card := e.newest("D-U1")
	got := words(card)
	for _, want := range []string{"Retire the v1 endpoint?", "Release &lt;agent&gt;", "Two callers are left.", "*Urgent*"} {
		if !strings.Contains(got, want) {
			t.Errorf("the card misses %q:\n%s", want, got)
		}
	}
	if elements(card)[actOption+":0"] == nil || elements(card)[actReview] == nil || elements(card)[actMore] == nil {
		t.Fatalf("buttons: %v", elements(card))
	}
	e.press("U1", actOption+":0", r.ID)
	e.press("U1", actOption+":0", r.ID) // Slack can deliver a press twice
	r = e.get(r.ID)
	if r.Status != inbox.StatusAnswered || r.Answers["go"].Value != true || r.DeciderVia != actor.ViaSlack || r.DeciderRef != "U1" || r.DeciderUserID != e.ada.ID {
		t.Fatalf("decided: %s %+v via %s %s", r.Status, r.Answers, r.DeciderVia, r.DeciderRef)
	}
	if n := strings.Count(e.log(), "decide ada@example.com answer via=slack ref=U1"); n != 1 {
		t.Fatalf("audit rows: %d\n%s", n, e.log())
	}
	e.svc.Sync(e.ctx)
	done := e.newest("D-U1")
	if got := words(done); !strings.Contains(got, "Answered") || !strings.Contains(got, "in Slack") || len(elements(done)) != 0 {
		t.Fatalf("the closed card: %s %v", got, elements(done))
	}
	posts, updates := e.slack.count("chat.postMessage"), e.slack.count("chat.update")
	e.svc.Sync(e.ctx)
	if e.slack.count("chat.postMessage") != posts || e.slack.count("chat.update") != updates {
		t.Fatal("a pass without a change called Slack")
	}
}

func TestADecisionOnThePageClosesTheCard(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.svc.Sync(e.ctx)
	if _, err := e.inbox.Decide(e.ctx, r.ID, inbox.Decision{Action: "answer", RequestRevision: r.Revision, SubmissionID: "page-1",
		Answers: map[string]inbox.Answer{"go": {Value: false}}, Decider: actor.Decider{UserID: e.ada.ID, Name: "ada", Via: actor.ViaDashboard}}); err != nil {
		t.Fatal(err)
	}
	e.svc.Sync(e.ctx)
	card := e.newest("D-U1")
	if got := words(card); !strings.Contains(got, "Answered") || !strings.Contains(got, "on the Toolyard page") || len(elements(card)) != 0 {
		t.Fatalf("the card: %s", got)
	}
	e.press("U1", actOption+":0", r.ID) // an old copy of the card
	if e.get(r.ID).Answers["go"].Value != false {
		t.Fatal("the answer changed")
	}
	if got := words(e.slack.window(t)); !strings.Contains(got, "Nothing is left to do") {
		t.Fatalf("window: %s", got)
	}
}

func TestNobodyDecidesForSomebodyElse(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, access(inbox.UrgencyNow))
	e.svc.Sync(e.ctx)
	if n := len(e.slack.shown("D-U2")); n != 1 {
		t.Fatalf("bob has %d messages, want the Connect message only", n)
	}
	for _, a := range []string{actReview, actDeny, actOption + ":0", actRead} {
		e.press("U2", a, r.ID)
		if got := words(e.slack.window(t)); !strings.Contains(got, "not in your Inbox") || strings.Contains(got, "billing") {
			t.Fatalf("%s: %s", a, got)
		}
	}
	e.press("U1", actReview, r.ID)
	w := e.slack.window(t)
	got := e.submit("U2", w, map[string]any{"call:0:0": pick(pickAccept), "call:0:1": pick(pickAccept)})
	if !strings.Contains(words(got["view"]), "not in your Inbox") || !e.get(r.ID).IsOpen() {
		t.Fatalf("bob submitted ada's window: %v", got)
	}
	// The same user id in another workspace is another account.
	e.pressIn("T9", "U1", map[string]any{"action_id": actDeny, "value": r.ID}, nil)
	if err := e.ids.SetStatus(e.ctx, e.bob.ID, "blocked", "left"); err != nil {
		t.Fatal(err)
	}
	b := e.send(e.bobAgent, question(inbox.UrgencyNow))
	e.press("U2", actOption+":0", b.ID)
	if !e.get(b.ID).IsOpen() || !strings.Contains(words(e.slack.window(t)), "not connected") {
		t.Fatal("a blocked person decided")
	}
	e.svc.Sync(e.ctx)
	if n := len(e.slack.shown("D-U2")); n != 1 {
		t.Fatalf("a blocked person got %d messages", n)
	}
	if strings.Contains(e.log(), "decide") {
		t.Fatalf("audit: %s", e.log())
	}
}

func TestReviewWindowDecidesEachCall(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, access(inbox.UrgencyNow))
	e.svc.Sync(e.ctx)
	e.press("U1", actReview, r.ID)
	w := e.slack.window(t)
	got := words(w)
	for _, want := range []string{"Ship billing v2", "db.migrate", "deploy.run", "Expected effects", "The agent runs the accepted calls", "Invoices can stop.", `env = "staging"`, "text of 2 lines"} {
		if !strings.Contains(got, want) {
			t.Errorf("the window misses %q:\n%s", want, got)
		}
	}
	if ans := e.submit("U1", w, map[string]any{"call:0:0": pick(pickAccept)}); ans["response_action"] != "errors" || !strings.Contains(fmt.Sprint(ans["errors"]), "call:0:1") {
		t.Fatalf("a call without a choice: %v", ans)
	}

	// "Accept all" fills in the choices; it decides nothing.
	e.pressIn("T1", "U1", map[string]any{"action_id": actAcceptAll, "value": r.ID}, map[string]any{"id": "V1", "hash": "h", "private_metadata": w["private_metadata"]})
	all := e.slack.window(t)
	if f := inputs(all)["call:1:1"]; f == nil || f["element"].(map[string]any)["initial_option"].(map[string]any)["value"] != pickAccept || !e.get(r.ID).IsOpen() {
		t.Fatalf("accept all: %v", inputs(all))
	}

	ans := e.submit("U1", all, map[string]any{"call:1:0": pick(pickAccept), "call:1:1": pick(pickReject), "why:1": write("Not this week."), "note": write("Migrate only."), "ttl": pick("300")})
	if ans["response_action"] != "clear" {
		t.Fatalf("answer: %v", ans)
	}
	r = e.get(r.ID)
	if r.Status != inbox.StatusApproved || r.Tools[0].Decision != inbox.ToolAllowed || r.Tools[1].Decision == inbox.ToolAllowed ||
		r.Tools[1].Reason != "Not this week." || r.OwnerNote != "Migrate only." || r.DeciderVia != actor.ViaSlack {
		t.Fatalf("decided: %s %+v note=%q", r.Status, r.Tools, r.OwnerNote)
	}
	if d := time.Duration(r.GrantsExpire-r.DecidedAt) * time.Millisecond; d != 5*time.Minute {
		t.Fatalf("the permission lasts %s", d)
	}
	// The same submission again decides nothing new.
	if ans := e.submit("U1", all, map[string]any{"call:1:0": pick(pickAccept), "call:1:1": pick(pickReject), "why:1": write("Not this week."), "note": write("Migrate only."), "ttl": pick("300")}); ans["response_action"] != "clear" {
		t.Fatalf("the second submission: %v", ans)
	}
	if n := strings.Count(e.log(), "decide "); n != 1 || !strings.Contains(e.log(), "decide ada@example.com submit via=slack") {
		t.Fatalf("audit: %s", e.log())
	}
	e.svc.Sync(e.ctx)
	if got := words(e.newest("D-U1")); !strings.Contains(got, "Accepted 1 of 2 calls") || !strings.Contains(got, "Not this week.") {
		t.Fatalf("the card: %s", got)
	}
}

// A person who looks at an old window does not decide what they did not see.
func TestAChangedRequestMustBeReadAgain(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, access(inbox.UrgencyNow))
	e.press("U1", actReview, r.ID)
	w := e.slack.window(t)
	accept := map[string]any{"call:0:0": pick(pickAccept), "call:0:1": pick(pickAccept)}
	again := func(ans map[string]any) {
		t.Helper()
		if ans["response_action"] != "update" || !strings.Contains(words(ans["view"]), "Read it again") || !strings.Contains(words(ans["view"]), "Deletes data") || !e.get(r.ID).IsOpen() {
			t.Fatalf("answer: %v", words(ans["view"]))
		}
	}
	// The warning comes after toolyard read the fields, and before it stores
	// the decision.
	e.gate.before = func() { e.warn(r.ID) }
	again(e.submit("U1", w, accept))
	if e.gate.before != nil {
		t.Fatal("the warning did not come in the middle of the decision")
	}
	// The warning is there when the window comes back.
	again(e.submit("U1", w, accept))
	if strings.Contains(e.log(), "decide") {
		t.Fatalf("audit: %s", e.log())
	}
}

func TestHighRiskNeedsThePasskeyUnlessThePersonSaysSo(t *testing.T) {
	e := ready(t)
	sub := access(inbox.UrgencyNow)
	sub.Tools[0].Params["env"] = "production"
	r := e.send(e.adaAgent, sub)
	if !inbox.HighRisk(r) {
		t.Fatalf("the request has no production warning: %+v", r.AllFlags())
	}
	accept := map[string]any{"call:0:0": pick(pickAccept), "call:0:1": pick(pickReject)}

	e.passkeys[e.ada.ID] = true
	e.press("U1", actReview, r.ID)
	ans := e.submit("U1", e.slack.window(t), accept)
	if ans["response_action"] != "push" || !strings.Contains(words(ans["view"]), "Passkey needed") || !e.get(r.ID).IsOpen() {
		t.Fatalf("accepted without the passkey: %v", ans)
	}
	if st, _ := e.svc.Mine(e.ctx, e.ada); !st.HasPasskey || st.SkipPasskey {
		t.Fatalf("%+v", st)
	}
	if err := e.svc.SetSkipPasskey(e.ctx, e.ada, true); err != nil {
		t.Fatal(err)
	}
	if ans = e.submit("U1", e.slack.window(t), accept); ans["response_action"] != "clear" {
		t.Fatalf("after the person allowed it: %v", ans)
	}
	if r = e.get(r.ID); r.Status != inbox.StatusApproved || r.DeciderVia != actor.ViaSlack {
		t.Fatalf("%s via %s", r.Status, r.DeciderVia)
	}
	if !strings.Contains(e.log(), "skip_passkey ada@example.com") {
		t.Fatalf("audit: %s", e.log())
	}
	// Disconnecting forgets the choice.
	if err := e.svc.Disconnect(e.ctx, e.ada); err != nil {
		t.Fatal(err)
	}
	e.connect(e.ada, "U1")
	if st, _ := e.svc.Mine(e.ctx, e.ada); st.SkipPasskey {
		t.Fatal("the choice came back with a new connection")
	}
}

func TestDenyWithANote(t *testing.T) {
	e := ready(t)
	for _, sub := range []*inbox.Submission{access(inbox.UrgencyNow), question(inbox.UrgencyNow)} {
		r := e.send(e.adaAgent, sub)
		e.press("U1", actDeny, r.ID)
		if ans := e.submit("U1", e.slack.window(t), map[string]any{"note": write("Use staging first.")}); ans["response_action"] != "clear" {
			t.Fatalf("%s: %v", r.Kind, ans)
		}
		if r = e.get(r.ID); r.Status != inbox.StatusDenied || r.OwnerNote != "Use staging first." {
			t.Fatalf("%s: %s %q", r.Kind, r.Status, r.OwnerNote)
		}
	}
}

// Slack can deliver a submitted window twice. The second copy shows what
// happened, not that it failed.
func TestAWindowThatComesTwice(t *testing.T) {
	e := ready(t)
	for _, c := range []struct {
		sub             *inbox.Submission
		action, outcome string
	}{{question(inbox.UrgencyNow), actDeny, "Dismissed by "}, {update("Update 1"), actReview, "Read by "}} {
		r := e.send(e.adaAgent, c.sub)
		e.press("U1", c.action, r.ID)
		w := e.slack.window(t)
		if ans := e.submit("U1", w, nil); ans["response_action"] != "clear" {
			t.Fatalf("%s: %v", r.Kind, ans)
		}
		if got := words(e.submit("U1", w, nil)["view"]); !strings.Contains(got, c.outcome) || strings.Contains(got, "Not done") {
			t.Fatalf("%s, the second copy: %s", r.Kind, got)
		}
	}
}

func TestReminderMovesTheCardDown(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.svc.Sync(e.ctx)
	e.advance(time.Second)
	e.pressIn("T1", "U1", map[string]any{"action_id": actMore, "selected_option": map[string]any{"value": "1h|" + r.ID}}, nil)
	if got := e.get(r.ID).SnoozedUntil - e.svc.now().UnixMilli(); got != time.Hour.Milliseconds() {
		t.Fatalf("snoozed for %d ms", got)
	}
	if !strings.Contains(e.log(), "decide ada@example.com snooze via=slack ref=U1") {
		t.Fatalf("audit: %s", e.log())
	}
	e.svc.Sync(e.ctx)
	if got := words(e.newest("D-U1")); !strings.Contains(got, "Reminder set for") {
		t.Fatalf("the card: %s", got)
	}
	e.advance(61 * time.Minute)
	e.inbox.Tick(e.ctx)
	e.svc.Sync(e.ctx)
	ms := e.slack.shown("D-U1")
	if len(ms) != 3 || !strings.Contains(words(ms[1]), "further down") || !strings.Contains(words(ms[2]), "Back, as you asked") {
		t.Fatalf("%d messages: %s", len(ms), words(ms))
	}
}

func TestUpdatesComeInOneMessage(t *testing.T) {
	e := ready(t)
	var ids []string
	for i := range 3 {
		r := e.send(e.adaAgent, &inbox.Submission{Kind: inbox.KindUpdate, Title: fmt.Sprintf("Update %d", i+1), Summary: "Done.", Message: "It is **live**.", Audio: inbox.Audio{Script: "It is live now."}, Urgency: inbox.UrgencyFYI})
		ids = append(ids, r.ID)
	}
	e.svc.Sync(e.ctx)
	if n := len(e.slack.shown("D-U1")); n != 1 {
		t.Fatalf("updates were sent before the digest: %d messages", n)
	}
	e.svc.Deliver(e.ctx, inbox.Push{Reason: "digest", RequestIDs: ids})
	e.svc.Sync(e.ctx)
	digest := e.newest("D-U1")
	for i := range ids {
		if !strings.Contains(words(digest), fmt.Sprintf("Update %d", i+1)) {
			t.Fatalf("the digest: %s", words(digest))
		}
	}
	if len(e.slack.shown("D-U1")) != 2 {
		t.Fatal("more than one message")
	}
	all := elements(digest)[actReadAll]["value"].(string)
	e.press("U2", actReadAll, all) // not bob's
	if !e.get(ids[0]).IsOpen() {
		t.Fatal("bob read ada's updates")
	}
	e.press("U1", actReadAll, all)
	for _, id := range ids {
		if s := e.get(id).Status; s != inbox.StatusRead {
			t.Fatalf("%s: %s", id, s)
		}
	}
	e.svc.Sync(e.ctx)
	if elements(e.newest("D-U1"))[actReadAll] != nil {
		t.Fatal("the button stays after everything was read")
	}
}

// A digest lists every update that its button reads. More updates come in one
// more digest.
func TestALongDigestComesInParts(t *testing.T) {
	e := ready(t)
	ids := make([]string, maxDigest+2)
	for i := range ids {
		ids[i] = e.send(e.adaAgent, update(fmt.Sprintf("Update %d.", i+1))).ID
	}
	e.svc.Deliver(e.ctx, inbox.Push{Reason: "digest", RequestIDs: ids})
	e.svc.Sync(e.ctx)
	ms := e.slack.shown("D-U1")
	if len(ms) != 3 || !strings.Contains(words(ms[1]), fmt.Sprintf("Update %d.", maxDigest)) || !strings.Contains(words(ms[2]), fmt.Sprintf("Update %d.", maxDigest+2)) {
		t.Fatalf("%d messages: %s", len(ms), words(ms))
	}
	e.press("U1", actReadAll, elements(ms[1])[actReadAll]["value"].(string))
	if a, b := e.get(ids[maxDigest-1]), e.get(ids[maxDigest]); a.IsOpen() || !b.IsOpen() {
		t.Fatalf("the last one listed is %s, the next one %s", a.Status, b.Status)
	}
}

// The Inbox itself sends the digest, at its time: the updates that asked for
// it, and no others.
func TestTheDigestOfTheInboxComes(t *testing.T) {
	e := ready(t)
	e.mu.Lock()
	e.rules.DigestTimes = []string{e.at.Add(time.Hour).Format("15:04")}
	e.mu.Unlock()
	ids := make([]string, maxDigest+1)
	for i := range ids {
		u := update(fmt.Sprintf("Update %d.", i+1))
		u.Urgency = inbox.UrgencyDigest
		ids[i] = e.send(e.adaAgent, u).ID
	}
	other := e.send(e.adaAgent, update("Only on the page")).ID
	pass := func(count int) []message {
		t.Helper()
		e.inbox.Tick(e.ctx)
		e.svc.Sync(e.ctx)
		ms := e.slack.shown("D-U1")
		if len(ms) != count {
			t.Fatalf("%d messages, want %d: %s", len(ms), count, words(ms))
		}
		return ms
	}
	pass(1)
	e.advance(time.Hour)
	ms := pass(3)
	for i := range ids {
		if n := strings.Count(words(ms), fmt.Sprintf("Update %d.", i+1)); n != 1 {
			t.Fatalf("update %d is there %d times: %s", i+1, n, words(ms))
		}
	}
	if strings.Contains(words(ms), "Only on the page") {
		t.Fatalf("an update that did not ask for the digest is in it: %s", words(ms))
	}
	for _, m := range ms[1:] {
		e.press("U1", actReadAll, elements(m)[actReadAll]["value"].(string))
	}
	for _, id := range ids {
		if s := e.get(id).Status; s != inbox.StatusRead {
			t.Fatalf("%s: %s", id, s)
		}
	}
	if !e.get(other).IsOpen() {
		t.Fatal("the button read an update that the digest does not list")
	}
}

// oldApproval is a call that waits in the old approvals queue.
func (e *testEnv) oldApproval(id string) {
	e.t.Helper()
	now := e.svc.now().UnixMilli()
	if _, err := e.db.Exec(`INSERT INTO approval_requests(id,agent_id,upstream_name,tool_name,arguments,reason,status,created_at,expires_at) VALUES(?,?,'fixture','fixture.write','{"path":"a.txt"}','Write the file','pending',?,?)`,
		id, e.adaAgent, now, now+3*3600_000); err != nil {
		e.t.Fatal(err)
	}
	if err := e.inbox.SyncLegacy(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

func TestOldApprovalsGetACard(t *testing.T) {
	e := ready(t)
	e.oldApproval("ap_1")
	e.svc.Sync(e.ctx)
	e.svc.Sync(e.ctx)
	ms := e.slack.shown("D-U1")
	if len(ms) != 2 || !strings.Contains(words(ms[1]), "fixture.write") {
		t.Fatalf("%d messages: %s", len(ms), words(ms))
	}
	e.press("U1", actReview, "ap_1")
	if got := words(e.slack.window(t)); !strings.Contains(got, "Toolyard runs an accepted call right after you submit") {
		t.Fatalf("the window does not say that toolyard runs the call: %s", got)
	}
	if ans := e.submit("U1", e.slack.window(t), map[string]any{"call:0:0": pick(pickAccept)}); ans["response_action"] != "clear" {
		t.Fatalf("%v", ans)
	}
	if r := e.get("ap_1"); r.Status != inbox.StatusApproved || r.DeciderVia != actor.ViaSlack {
		t.Fatalf("%s via %s", r.Status, r.DeciderVia)
	}
}

// ---- when Slack has trouble ----

func TestSlackTroubleLosesNothing(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	posts := e.slack.count("chat.postMessage")
	e.slack.failNext("chat.postMessage", "ratelimited")
	e.svc.Sync(e.ctx)
	e.svc.Sync(e.ctx)
	if n := e.slack.count("chat.postMessage") - posts; n != 1 {
		t.Fatalf("%d calls while Slack asked for a pause", n)
	}
	e.advance(31 * time.Second)
	e.slack.failNext("chat.postMessage", "internal_error")
	e.svc.Sync(e.ctx)
	e.advance(time.Minute)
	e.svc.Sync(e.ctx)
	if got := words(e.newest("D-U1")); !strings.Contains(got, "Retire the v1 endpoint?") {
		t.Fatalf("the card did not arrive: %s", got)
	}
	// Slack refuses the rich text: the item still arrives in a simpler form.
	r = e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.slack.failNext("chat.postMessage", "invalid_blocks", "msg_too_long")
	e.svc.Sync(e.ctx)
	if card := e.newest("D-U1"); elements(card)[actReview] == nil || elements(card)[actOption+":0"] != nil || elements(card)[actReview]["value"] != r.ID {
		t.Fatalf("the bare card: %s", words(card))
	}
	if st := e.svc.Status(e.ctx); st.Failed != 0 {
		t.Fatalf("status: %+v", st)
	}
}

func TestTheChannelCanBeTurnedOff(t *testing.T) {
	e := ready(t)
	asked := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.svc.Sync(e.ctx)
	open, err := e.svc.config()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SetEnabled(e.ctx, false); err != nil {
		t.Fatal(err)
	}
	// The connection is still open for a moment. A press on it decides nothing.
	e.pressOn(open, "T1", "U1", map[string]any{"action_id": actOption + ":0", "value": asked.ID}, nil)
	if r := e.get(asked.ID); !r.IsOpen() {
		t.Fatalf("a press decided while the channel is off: %s", r.Status)
	}
	if got := words(e.slack.window(t)); !strings.Contains(got, "turned Slack off") {
		t.Fatalf("the person was told: %s", got)
	}
	e.send(e.adaAgent, question(inbox.UrgencyNow))
	posts := e.slack.count("chat.postMessage")
	e.svc.Sync(e.ctx)
	if e.slack.count("chat.postMessage") != posts {
		t.Fatal("a message went out while the channel is off")
	}
	if st, _ := e.svc.Mine(e.ctx, e.ada); st.Available || st.State != linkActive {
		t.Fatalf("%+v", st)
	}
	if err := e.svc.SetEnabled(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.svc.Mine(e.ctx, e.ada); !st.Available || st.State != linkActive {
		t.Fatalf("%+v", st)
	}
}

func images(blobs ...string) []any {
	out := make([]any, len(blobs))
	for i, b := range blobs {
		out[i] = map[string]any{"type": "image", "title": "Before", "blob": b, "content_type": "image/png"}
	}
	return out
}

func TestPicturesGoInTheThread(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.patch(r.ID, func(doc map[string]any) { doc["attachments"] = images("abcdef1234567890") })
	e.svc.Sync(e.ctx)
	e.svc.Sync(e.ctx)
	if len(e.slack.files) != 1 || string(e.slack.files[0]) != "picture abcdef1234567890" {
		t.Fatalf("files: %q", e.slack.files)
	}
	i := slices.IndexFunc(e.slack.calls, func(c slackCall) bool { return c.Method == "files.completeUploadExternal" })
	if i < 0 || e.slack.calls[i].Body["thread_ts"] != e.slack.lastTS("D-U1") || e.slack.calls[i].Body["channel_id"] != "D-U1" {
		t.Fatalf("the picture is not in the thread: %+v", e.slack.calls[max(i, 0)])
	}
}

// home opens the app's Home tab and returns what it shows.
func (e *testEnv) home(slackID string) string {
	e.t.Helper()
	c, err := e.svc.config()
	if err != nil {
		e.t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"team_id": "T1", "event": map[string]any{"type": "app_home_opened", "user": slackID, "tab": "home"}})
	e.svc.handle(e.ctx, c, "events_api", b, time.Now(), func(map[string]any) {})
	return words(e.slack.homes[slackID])
}

func TestHomeTabListsWhatWaits(t *testing.T) {
	e := ready(t)
	if got := e.home("U1"); !strings.Contains(got, "Nothing waits for your answer") {
		t.Fatalf("empty: %s", got)
	}
	e.send(e.adaAgent, access(inbox.UrgencySoon))
	e.send(e.bobAgent, question(inbox.UrgencySoon))
	e.svc.Sync(e.ctx)
	if got := words(e.slack.homes["U1"]); !strings.Contains(got, "Ship billing v2") || strings.Contains(got, "endpoint") {
		t.Fatalf("ada's tab: %s", got)
	}
	// Slack fails once. The tab gets the list later, without another change.
	e.send(e.adaAgent, question(inbox.UrgencySoon))
	e.slack.failNext("views.publish", "internal_error")
	e.svc.Sync(e.ctx)
	tries := e.slack.count("views.publish")
	e.svc.Sync(e.ctx)
	if n := e.slack.count("views.publish"); n != tries || strings.Contains(words(e.slack.homes["U1"]), "endpoint") {
		t.Fatalf("%d tries at once", n-tries)
	}
	e.advance(homeRetry)
	e.svc.Sync(e.ctx)
	if got := words(e.slack.homes["U1"]); !strings.Contains(got, "endpoint") {
		t.Fatalf("ada's tab after the trouble: %s", got)
	}
	if got := e.home("U9"); !strings.Contains(got, "Connect your toolyard account") {
		t.Fatalf("a stranger's tab: %s", got)
	}
}

// ---- the connection ----

func TestSocketDeliversPressesAndAnswers(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.svc.Sync(e.ctx)
	ctx, stop := context.WithCancel(e.ctx)
	done := make(chan struct{})
	go func() { e.svc.RunSocket(ctx); close(done) }()
	t.Cleanup(func() {
		stop()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the socket did not stop")
		}
	})
	next := func() *websocket.Conn {
		t.Helper()
		select {
		case c := <-e.slack.conns:
			return c
		case <-time.After(10 * time.Second):
			t.Fatal("no connection to Slack")
			return nil
		}
	}
	send := func(c *websocket.Conn, id string, payload map[string]any) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"envelope_id": id, "type": "interactive", "payload": payload})
		if err := c.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	who := map[string]any{"id": "U1", "team_id": "T1"}
	conn := next()
	send(conn, "e1", map[string]any{"type": "block_actions", "team": map[string]any{"id": "T1"}, "user": who, "trigger_id": "tr",
		"container": map[string]any{"channel_id": "D-U1", "message_ts": e.slack.lastTS("D-U1")}, "actions": []any{map[string]any{"action_id": actReview, "value": r.ID}}})
	if ack := e.slack.receive(t); ack["envelope_id"] != "e1" || ack["payload"] != nil {
		t.Fatalf("ack: %v", ack)
	}
	for i := 0; e.slack.count("views.open") == 0; i++ {
		if i > 1000 {
			t.Fatal("no window")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st := e.svc.Status(e.ctx); st.Connection != "connected" {
		t.Fatalf("status: %+v", st)
	}
	// Slack closes a connection from time to time and expects a new one.
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"disconnect","reason":"refresh_requested"}`)); err != nil {
		t.Fatal(err)
	}
	conn = next()
	w := e.slack.window(t)
	send(conn, "e2", map[string]any{"type": "view_submission", "team": map[string]any{"id": "T1"}, "user": who,
		"view": map[string]any{"id": "V1", "callback_id": w["callback_id"], "private_metadata": w["private_metadata"],
			"state": map[string]any{"values": map[string]any{"q:0": map[string]any{actValue: pick("yes")}}}}})
	ack := e.slack.receive(t)
	if p, _ := ack["payload"].(map[string]any); ack["envelope_id"] != "e2" || p["response_action"] != "clear" {
		t.Fatalf("answer: %v", ack)
	}
	if got := e.get(r.ID); got.Status != inbox.StatusAnswered || got.Answers["go"].Value != true {
		t.Fatalf("%s %+v", got.Status, got.Answers)
	}
}
