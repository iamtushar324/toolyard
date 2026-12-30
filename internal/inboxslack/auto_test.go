package inboxslack

import (
	"strings"
	"testing"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/identity"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
)

// configureAuto sets the app up and lets toolyard connect the members.
func (e *testEnv) configureAuto() {
	e.t.Helper()
	on := true
	if err := e.svc.Configure(e.ctx, "xoxb-1", "xapp-1-A1-1", &on); err != nil {
		e.t.Fatal(err)
	}
}

// later is a pass after d.
func (e *testEnv) later(d time.Duration) {
	e.t.Helper()
	e.advance(d)
	e.svc.Sync(e.ctx)
}

func (e *testEnv) mine(u *identity.User) MyStatus {
	e.t.Helper()
	st, err := e.svc.Mine(e.ctx, u)
	if err != nil {
		e.t.Fatal(err)
	}
	return st
}

func (e *testEnv) set(user, column string, value any) {
	e.t.Helper()
	if _, err := e.db.Exec(`UPDATE users SET `+column+` = ? WHERE id = ?`, value, user); err != nil {
		e.t.Fatal(err)
	}
}

func TestMembersAreConnectedWithoutAPress(t *testing.T) {
	e := newTestEnv(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.configure()
	e.svc.Sync(e.ctx)
	if n := e.slack.count("users.lookupByEmail"); n != 0 || e.mine(e.ada).Auto {
		t.Fatalf("toolyard looked for %d accounts before an admin allowed it", n)
	}

	if err := e.svc.SetAutoConnect(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	if st := e.svc.Status(e.ctx); !st.AutoConnect || st.Waiting != 2 || !e.mine(e.ada).Auto {
		t.Fatalf("before the pass: %+v %+v", st, e.mine(e.ada))
	}
	e.svc.Sync(e.ctx)
	for u, account := range map[*identity.User]string{e.ada: "ada.l", e.bob: "bob.b"} {
		if st := e.mine(u); st.State != linkActive || st.Account != account || st.Auto || st.SkipPasskey {
			t.Fatalf("%s: %+v", u.Username, st)
		}
	}
	if st := e.svc.Status(e.ctx); st.People != 2 || st.Waiting != 0 {
		t.Fatalf("after the pass: %+v", st)
	}
	hello := e.newest("D-U1")
	if got := words(hello); !strings.Contains(got, "ada@example.com") || !strings.Contains(got, "calls that change something") || elements(hello)[actLinkOff] == nil || elements(hello)[actLinkYes] != nil {
		t.Fatalf("the message to the person: %s %v", got, elements(hello))
	}
	if e.log() != "auto_connect ada@example.com ada.l (U1)\nauto_connect bob@example.com bob.b (U2)" {
		t.Fatalf("audit: %s", e.log())
	}

	// What already waited comes after that message, and a press decides it.
	e.svc.Sync(e.ctx)
	if got := words(e.newest("D-U1")); !strings.Contains(got, "Retire the v1 endpoint?") {
		t.Fatalf("no card: %s", got)
	}
	e.press("U1", actOption+":0", r.ID)
	if got := e.get(r.ID); got.Status != inbox.StatusAnswered || got.DeciderUserID != e.ada.ID {
		t.Fatalf("decided: %s by %s", got.Status, got.DeciderUserID)
	}
	e.later(2 * time.Hour)
	if n := len(e.slack.shown("D-U2")); n != 1 {
		t.Fatalf("%d messages to a person without items", n)
	}

	// Off again: who is connected stays connected, and nobody new is.
	if err := e.svc.SetAutoConnect(e.ctx, false); err != nil {
		t.Fatal(err)
	}
	cy, _ := e.addPerson("cy")
	e.slack.addUser("cy@example.com", "U3", "cy")
	e.later(2 * time.Hour)
	if e.mine(e.ada).State != linkActive || e.mine(cy).State != "" {
		t.Fatalf("after off: %+v %+v", e.mine(e.ada), e.mine(cy))
	}
}

// A person for whom the email address is not enough connects on the page and
// confirms in Slack.
func TestWhoIsNotConnectedWithoutAPress(t *testing.T) {
	slackSays := func(key string, value any) func(*testEnv) {
		return func(e *testEnv) { e.slack.users["bob@example.com"][key] = value }
	}
	for name, c := range map[string]struct {
		change func(*testEnv)
		// auto: toolyard would connect them, and Slack does not know them.
		auto bool
		// connect is what pressing Connect on the page gives: the state, or
		// the error.
		connect, refused string
	}{
		"a guest here":              {change: func(e *testEnv) { e.set(e.bob.ID, "is_guest", 1) }, connect: linkPending},
		"the address of two people": {change: func(e *testEnv) { e.set(e.ada.ID, "email", "Bob@example.com") }, connect: linkPending},
		"no address here":           {change: func(e *testEnv) { e.set(e.bob.ID, "email", nil) }, refused: "no email address"},
		"no Slack account":          {change: func(e *testEnv) { delete(e.slack.users, "bob@example.com") }, auto: true, refused: "no active account"},
		"a deleted account":         {change: slackSays("deleted", true), auto: true, refused: "no active account"},
		"a bot":                     {change: slackSays("is_bot", true), auto: true, refused: "no active account"},
		"a guest in Slack":          {change: slackSays("is_restricted", true), auto: true, connect: linkPending},
		"a guest of one channel":    {change: slackSays("is_ultra_restricted", true), auto: true, connect: linkPending},
		"somebody from outside":     {change: slackSays("is_stranger", true), auto: true, connect: linkPending},
		"another workspace":         {change: slackSays("team_id", "T9"), auto: true, connect: linkPending},
		"an unconfirmed address":    {change: slackSays("is_email_confirmed", false), auto: true, connect: linkPending},
		"another address in Slack":  {change: slackSays("profile", map[string]any{"email": "rob@example.com"}), auto: true, connect: linkPending},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t)
			delete(e.slack.users, "ada@example.com")
			c.change(e)
			e.configureAuto()
			e.later(time.Second)
			e.later(2 * autoRetry)
			bob, err := e.ids.GetUserByID(e.ctx, e.bob.ID)
			if err != nil {
				t.Fatal(err)
			}
			if st := e.mine(bob); st.State != "" || st.Auto != c.auto {
				t.Fatalf("connected: %+v", st)
			}
			if n := len(e.slack.shown("D-U2")); n != 0 || e.log() != "" {
				t.Fatalf("%d messages, audit %q", n, e.log())
			}
			err = e.svc.Connect(e.ctx, bob)
			if c.refused != "" {
				if err == nil || !strings.Contains(err.Error(), c.refused) {
					t.Fatalf("connect: %v", err)
				}
				return
			}
			if st := e.mine(bob); err != nil || st.State != c.connect {
				t.Fatalf("connect: %+v %v", st, err)
			}
			// toolyard leaves the open question alone, and the press works.
			e.later(2 * autoRetry)
			e.press("U2", actLinkYes, e.linkNonce("U2"))
			if st := e.mine(bob); st.State != linkActive {
				t.Fatalf("after the press: %+v", st)
			}
		})
	}
}

func TestABlockedPersonIsNotConnected(t *testing.T) {
	e := newTestEnv(t)
	e.set(e.bob.ID, "status", identity.StatusBlocked)
	e.configureAuto()
	e.svc.Sync(e.ctx)
	if e.mine(e.ada).State != linkActive || len(e.slack.shown("D-U2")) != 0 {
		t.Fatal("a blocked person got a message, or the others did not")
	}
}

// Somebody who gets a Slack account later is connected then, and toolyard
// does not ask Slack about them all the time.
func TestALaterSlackAccountIsFound(t *testing.T) {
	e := newTestEnv(t)
	bob := e.slack.users["bob@example.com"]
	delete(e.slack.users, "bob@example.com")
	e.configureAuto()
	for range 5 {
		e.later(2 * time.Minute)
	}
	if n := e.slack.count("users.lookupByEmail"); n != 2 {
		t.Fatalf("%d lookups for two people", n)
	}
	e.slack.users["bob@example.com"] = bob
	e.later(autoRetry)
	if st := e.mine(e.bob); st.State != linkActive {
		t.Fatalf("%+v", st)
	}
}

func TestAPersonWhoSaidNoStaysDisconnected(t *testing.T) {
	never := func(e *testEnv) {
		e.t.Helper()
		for range 3 {
			e.later(2 * autoRetry)
		}
		if st := e.mine(e.ada); st.State != "" || st.Auto {
			e.t.Fatalf("connected again: %+v", st)
		}
	}
	t.Run("in the message", func(t *testing.T) {
		e := newTestEnv(t)
		e.configureAuto()
		e.svc.Sync(e.ctx)
		e.press("U1", actLinkOff, "")
		if got := words(e.newest("D-U1")); !strings.Contains(got, "no longer connected") {
			t.Fatalf("no answer to the press: %s", got)
		}
		if !strings.Contains(e.log(), "disconnect ada@example.com") {
			t.Fatalf("audit: %s", e.log())
		}
		never(e)
		// Not after the app was set up again either.
		if err := e.svc.Remove(e.ctx); err != nil {
			t.Fatal(err)
		}
		if st := e.svc.Status(e.ctx); st.AutoConnect {
			t.Fatal("still on after remove")
		}
		e.configureAuto()
		never(e)
		if e.mine(e.bob).State != linkActive {
			t.Fatal("the others are not connected again")
		}
		// They change their mind on the page, and need no press in Slack.
		if err := e.svc.Connect(e.ctx, e.ada); err != nil {
			t.Fatal(err)
		}
		if st := e.mine(e.ada); st.State != linkActive {
			t.Fatalf("after Connect: %+v", st)
		}
		if err := e.svc.Connect(e.ctx, e.ada); err != nil {
			t.Fatalf("a second press: %v", err)
		}
		if elements(e.newest("D-U1"))[actLinkOff] == nil {
			t.Fatalf("the message: %s", words(e.newest("D-U1")))
		}
	})
	t.Run("on the page, before", func(t *testing.T) {
		e := newTestEnv(t)
		e.configureAuto()
		if err := e.svc.Disconnect(e.ctx, e.ada); err != nil {
			t.Fatal(err)
		}
		never(e)
		if n := len(e.slack.shown("D-U1")); n != 0 {
			t.Fatalf("%d messages", n)
		}
	})
	t.Run("to the question in Slack", func(t *testing.T) {
		e := newTestEnv(t)
		e.configure()
		if err := e.svc.Connect(e.ctx, e.ada); err != nil {
			t.Fatal(err)
		}
		e.press("U1", actLinkNo, e.linkNonce("U1"))
		if err := e.svc.SetAutoConnect(e.ctx, true); err != nil {
			t.Fatal(err)
		}
		never(e)
	})
	t.Run("while Slack takes the message", func(t *testing.T) {
		e := newTestEnv(t)
		e.slack.onCall = func(method string) {
			if method == "chat.postMessage" {
				if err := e.svc.Disconnect(e.ctx, e.ada); err != nil {
					t.Error(err)
				}
			}
		}
		e.configureAuto()
		e.svc.Sync(e.ctx)
		e.slack.onCall = nil
		if got := words(e.newest("D-U1")); !strings.Contains(got, "out of date") {
			t.Fatalf("the message still says that they are connected: %s", got)
		}
		if strings.Contains(e.log(), "ada@example.com") {
			t.Fatalf("audit: %s", e.log())
		}
		never(e)
	})
}

func TestNobodyIsConnectedInQuietHours(t *testing.T) {
	e := newTestEnv(t)
	e.rules.QuietHours = e.at.Add(-time.Hour).Format("15:04") + "-" + e.at.Add(2*time.Hour).Format("15:04")
	e.configureAuto()
	e.svc.Sync(e.ctx)
	e.later(time.Hour)
	if len(e.slack.shown("D-U1")) != 0 || !e.mine(e.ada).Auto {
		t.Fatal("a message in the quiet hours")
	}
	// Who asks for it does not wait.
	if err := e.svc.Connect(e.ctx, e.ada); err != nil || e.mine(e.ada).State != linkActive {
		t.Fatalf("connect: %v %+v", err, e.mine(e.ada))
	}
	e.later(90 * time.Minute)
	if e.mine(e.bob).State != linkActive {
		t.Fatal("not connected after the quiet hours")
	}
}

// The person must know about it: without the message nobody is connected.
func TestAMessageThatDoesNotArrive(t *testing.T) {
	for name, c := range map[string]struct {
		fails []string
		sent  int // messages in Slack at the end
	}{
		"Slack refuses it":        {[]string{"messages_tab_disabled"}, 1},
		"Slack is down":           {[]string{"hangup"}, 1},
		"only the answer is lost": {[]string{"done:hangup"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t)
			delete(e.slack.users, "bob@example.com")
			e.slack.failNext("chat.postMessage", c.fails...)
			e.configureAuto()
			e.svc.Sync(e.ctx)
			if st := e.mine(e.ada); st.State != "" || !st.Auto {
				t.Fatalf("connected without a message: %+v", st)
			}
			e.later(maxWait + time.Second)
			if st := e.mine(e.ada); st.State != linkActive {
				t.Fatalf("not tried again: %+v", st)
			}
			if n := len(e.slack.shown("D-U1")); n != c.sent {
				t.Fatalf("%d messages, want %d", n, c.sent)
			}
		})
	}
	t.Run("Slack asks to wait", func(t *testing.T) {
		e := newTestEnv(t)
		e.slack.failNext("users.lookupByEmail", "ratelimited")
		e.configureAuto()
		e.svc.Sync(e.ctx)
		if n := e.slack.count("users.lookupByEmail"); n != 1 {
			t.Fatalf("%d lookups after Slack asked to wait", n)
		}
		e.later(2 * time.Minute)
		if e.mine(e.ada).State != linkActive || e.mine(e.bob).State != linkActive {
			t.Fatal("not tried again")
		}
	})
}
