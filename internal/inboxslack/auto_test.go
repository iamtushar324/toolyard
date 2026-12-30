package inboxslack

import (
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/identity"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/settings"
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

// another is the same gateway on a second replica: the same database, and a
// memory of its own.
func (e *testEnv) another() *Service {
	e.t.Helper()
	o := e.svc.Options
	var err error
	if o.Settings, err = settings.New(e.ctx, e.db); err != nil {
		e.t.Fatal(err)
	}
	return New(o)
}

// during runs f once, while Slack works on the next call of method.
func (e *testEnv) during(method string, f func()) {
	var ran atomic.Bool
	e.slack.onCall = func(m string) {
		if m == method && ran.CompareAndSwap(false, true) {
			f()
		}
	}
}

// pressIt presses the button as message i of the conversation shows it.
func (e *testEnv) pressIt(slackID string, i int, action string) {
	e.t.Helper()
	b := elements(e.slack.shown("D-" + slackID)[i])[action]
	if b == nil {
		e.t.Fatalf("message %d has no button %s", i, action)
	}
	e.press(slackID, action, b["value"].(string))
}

// neverAda is some hours in which toolyard does not connect ada.
func (e *testEnv) neverAda() {
	e.t.Helper()
	for range 3 {
		e.later(2 * autoRetry)
	}
	if st := e.mine(e.ada); st.State != "" || st.Auto {
		e.t.Fatalf("connected again: %+v", st)
	}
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
	slackLeavesOut := func(key string) func(*testEnv) {
		return func(e *testEnv) { delete(e.slack.users["bob@example.com"], key) }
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
		"and one of them is blocked": {change: func(e *testEnv) {
			e.set(e.ada.ID, "email", "Bob@example.com")
			e.set(e.ada.ID, "status", identity.StatusBlocked)
		}, connect: linkPending},
		"no address here":          {change: func(e *testEnv) { e.set(e.bob.ID, "email", nil) }, refused: "no email address"},
		"no Slack account":         {change: func(e *testEnv) { delete(e.slack.users, "bob@example.com") }, auto: true, refused: "no active account"},
		"a deleted account":        {change: slackSays("deleted", true), auto: true, refused: "no active account"},
		"a bot":                    {change: slackSays("is_bot", true), auto: true, refused: "no active account"},
		"a guest in Slack":         {change: slackSays("is_restricted", true), auto: true, connect: linkPending},
		"a guest of one channel":   {change: slackSays("is_ultra_restricted", true), auto: true, connect: linkPending},
		"somebody from outside":    {change: slackSays("is_stranger", true), auto: true, connect: linkPending},
		"another workspace":        {change: slackSays("team_id", "T9"), auto: true, connect: linkPending},
		"an unconfirmed address":   {change: slackSays("is_email_confirmed", false), auto: true, connect: linkPending},
		"an outside member":        {change: slackSays("is_external", true), auto: true, connect: linkPending},
		"no word on a guest":       {change: slackLeavesOut("is_restricted"), auto: true, connect: linkPending},
		"null for one channel":     {change: slackSays("is_ultra_restricted", nil), auto: true, connect: linkPending},
		"no word on the address":   {change: slackLeavesOut("is_email_confirmed"), auto: true, connect: linkPending},
		"null for the address":     {change: slackSays("is_email_confirmed", nil), auto: true, connect: linkPending},
		"no word on the workspace": {change: slackLeavesOut("team_id"), auto: true, connect: linkPending},
		"another address in Slack": {change: slackSays("profile", map[string]any{"email": "rob@example.com"}), auto: true, connect: linkPending},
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

// Many people without a Slack account do not keep a later one waiting.
func TestEverybodyGetsATurn(t *testing.T) {
	e := newTestEnv(t)
	for i := range 4 * autoPerPass {
		e.addPerson(fmt.Sprintf("a%02d", i)) // before bob in the list
	}
	delete(e.slack.users, "ada@example.com")
	e.configureAuto()
	for range 6 { // three passes in the time after which a person is due again
		e.later(autoRetry / 3)
	}
	if st := e.mine(e.bob); st.State != linkActive {
		t.Fatalf("%+v after %d lookups", st, e.slack.count("users.lookupByEmail"))
	}
}

func TestAPersonWhoSaidNoStaysDisconnected(t *testing.T) {
	never := (*testEnv).neverAda
	t.Run("in the message", func(t *testing.T) {
		e := newTestEnv(t)
		e.configureAuto()
		e.svc.Sync(e.ctx)
		e.pressIt("U1", 0, actLinkOff)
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
		e.pressIt("U1", 0, actLinkNo)
		if err := e.svc.SetAutoConnect(e.ctx, true); err != nil {
			t.Fatal(err)
		}
		never(e)
	})
	t.Run("to a question from before", func(t *testing.T) {
		e := newTestEnv(t)
		e.configure()
		if err := e.svc.Connect(e.ctx, e.ada); err != nil {
			t.Fatal(err)
		}
		no := elements(e.newest("D-U1"))[actLinkNo]["value"].(string)
		if err := e.svc.SetAutoConnect(e.ctx, true); err != nil {
			t.Fatal(err)
		}
		e.svc.Sync(e.ctx)
		if a, b := e.mine(e.ada), e.mine(e.bob); a.State != linkPending || b.State != linkActive {
			t.Fatalf("the question was taken away, or the others wait: %+v %+v", a, b)
		}
		e.press("U1", actLinkNo, no)
		if got := words(e.newest("D-U1")); !strings.Contains(got, "is not connected") {
			t.Fatalf("the answer: %s", got)
		}
		never(e)
		// They connect on the page, and press the same button after that: it is
		// their newest word.
		if err := e.svc.Connect(e.ctx, e.ada); err != nil || e.mine(e.ada).State != linkActive {
			t.Fatalf("connect: %v %+v", err, e.mine(e.ada))
		}
		e.press("U1", actLinkNo, no)
		if got := words(e.newest("D-U1")); !strings.Contains(got, "is not connected") || !strings.Contains(e.log(), "disconnect ada@example.com") {
			t.Fatalf("an old button: %s, audit %s", got, e.log())
		}
		never(e)
	})
	t.Run("in the message, before the answer of Slack arrived", func(t *testing.T) {
		e := newTestEnv(t)
		e.slack.failNext("chat.postMessage", "done:hangup")
		e.configureAuto()
		e.svc.Sync(e.ctx)
		if st := e.mine(e.ada); st.State != "" || elements(e.newest("D-U1"))[actLinkOff] == nil {
			t.Fatalf("%+v, %s", st, words(e.newest("D-U1")))
		}
		e.press("U2", actLinkOff, "") // somebody else changes nothing for them
		if st := e.mine(e.ada); !st.Auto {
			t.Fatalf("%+v", st)
		}
		e.pressIt("U1", 0, actLinkOff)
		if got := words(e.newest("D-U1")); !strings.Contains(got, "no longer connected") {
			t.Fatalf("no answer to the press: %s", got)
		}
		never(e)
		if e.log() != "" && strings.Contains(e.log(), "ada@example.com") {
			t.Fatalf("audit: %s", e.log())
		}
	})
	t.Run("while Slack takes the message", func(t *testing.T) {
		e := newTestEnv(t)
		e.during("chat.postMessage", func() {
			if err := e.svc.Disconnect(e.ctx, e.ada); err != nil {
				t.Error(err)
			}
		})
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

// The no on a message that Slack kept counts, also when toolyard has no record
// of the message any more, or connected the person after it.
func TestANoCountsWithoutALink(t *testing.T) {
	setUpAgain := func(e *testEnv) {
		if err := e.svc.Remove(e.ctx); err != nil {
			e.t.Fatal(err)
		}
		e.configure() // the same app: its old buttons work
	}
	for name, before := range map[string]func(e *testEnv){
		"the answer was lost, a day ago": func(e *testEnv) {
			e.slack.failNext("chat.postMessage", "done:hangup")
			e.configureAuto()
			e.svc.Sync(e.ctx)
			if err := e.svc.SetAutoConnect(e.ctx, false); err != nil {
				e.t.Fatal(err)
			}
			e.later(connectTTL + time.Hour)
			e.svc.clean(e.ctx)
		},
		"connected, and the app was set up again": func(e *testEnv) {
			e.configureAuto()
			e.svc.Sync(e.ctx)
			setUpAgain(e)
		},
		"a question, and the app was set up again": func(e *testEnv) {
			e.configure()
			if err := e.svc.Connect(e.ctx, e.ada); err != nil {
				e.t.Fatal(err)
			}
			setUpAgain(e)
		},
		"a question that Slack took without an answer": func(e *testEnv) {
			e.configure()
			e.slack.failNext("chat.postMessage", "done:hangup")
			if err := e.svc.Connect(e.ctx, e.ada); err == nil {
				e.t.Fatal("no error")
			}
		},
		"a question without an answer, and connected after it": func(e *testEnv) {
			e.configure()
			e.slack.failNext("chat.postMessage", "done:hangup")
			if err := e.svc.Connect(e.ctx, e.ada); err == nil {
				e.t.Fatal("no error")
			}
			if err := e.svc.SetAutoConnect(e.ctx, true); err != nil {
				e.t.Fatal(err)
			}
			e.later(autoClaim + time.Minute)
			if st := e.mine(e.ada); st.State != linkActive {
				e.t.Fatalf("not connected: %+v", st)
			}
		},
		"an old question": func(e *testEnv) {
			e.configure()
			if err := e.svc.Connect(e.ctx, e.ada); err != nil {
				e.t.Fatal(err)
			}
			e.later(connectTTL + time.Hour)
			e.svc.clean(e.ctx)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t)
			delete(e.slack.users, "bob@example.com")
			before(e)
			no, connected := actLinkNo, e.mine(e.ada).State == linkActive
			if elements(e.slack.shown("D-U1")[0])[no] == nil {
				no = actLinkOff
			}
			e.pressIt("U1", 0, no)
			if connected && !strings.Contains(e.log(), "disconnect") {
				t.Fatalf("audit: %s", e.log())
			}
			if err := e.svc.SetAutoConnect(e.ctx, true); err != nil {
				t.Fatal(err)
			}
			posts := len(e.slack.shown("D-U1"))
			e.neverAda()
			if n := len(e.slack.shown("D-U1")); n != posts {
				t.Fatalf("%d messages after the no", n-posts)
			}
		})
	}
}

// A message whose answer got lost is found also days later: the person does
// not get a second one.
func TestALostMessageIsFoundAfterAPause(t *testing.T) {
	e := newTestEnv(t)
	delete(e.slack.users, "bob@example.com")
	e.slack.failNext("chat.postMessage", "done:hangup")
	e.configureAuto()
	e.svc.Sync(e.ctx)
	if err := e.svc.SetAutoConnect(e.ctx, false); err != nil {
		t.Fatal(err)
	}
	e.later(3 * connectTTL)
	e.svc.clean(e.ctx)
	if err := e.svc.SetAutoConnect(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	e.svc.Sync(e.ctx)
	if n := len(e.slack.shown("D-U1")); n != 1 || e.mine(e.ada).State != linkActive {
		t.Fatalf("%d messages, %+v", n, e.mine(e.ada))
	}
}

// The person presses Connect on the page twice, because the first answer of
// Slack got lost. Both questions work.
func TestAQuestionThatWasAskedTwice(t *testing.T) {
	for _, lost := range []string{"done:hangup", "done:internal_error"} {
		for i := range 2 {
			t.Run(fmt.Sprintf("%s, question %d", lost, i+1), func(t *testing.T) {
				e := newTestEnv(t)
				e.configure()
				e.slack.failNext("chat.postMessage", lost)
				if err := e.svc.Connect(e.ctx, e.ada); err == nil {
					t.Fatal("no error")
				}
				// Slack refuses the next one: the first stays as it is.
				e.slack.failNext("chat.postMessage", "ratelimited")
				if err := e.svc.Connect(e.ctx, e.ada); err == nil {
					t.Fatal("no error")
				}
				if err := e.svc.Connect(e.ctx, e.ada); err != nil {
					t.Fatal(err)
				}
				e.pressIt("U1", i, actLinkYes)
				if st := e.mine(e.ada); st.State != linkActive {
					t.Fatalf("%+v", st)
				}
			})
		}
	}
}

// Two replicas ask at the same time. Whatever Slack says to one of them, every
// question that is in Slack works.
func TestTwoQuestionsAtTheSameTime(t *testing.T) {
	for name, c := range map[string]struct {
		method    string
		fails     []string // the question of the other replica goes out first
		questions int
	}{
		"both before the link":     {"conversations.open", nil, 2},
		"while Slack takes one":    {"chat.postMessage", nil, 2},
		"while Slack refuses one":  {"chat.postMessage", []string{"", "messages_tab_disabled"}, 1},
		"while the answer is lost": {"chat.postMessage", []string{"", "done:hangup"}, 2},
	} {
		for i := range c.questions {
			t.Run(fmt.Sprintf("%s, question %d", name, i+1), func(t *testing.T) {
				e := newTestEnv(t)
				e.configure()
				other := e.another()
				e.slack.failNext("chat.postMessage", c.fails...)
				e.during(c.method, func() {
					if err := other.Connect(e.ctx, e.ada); err != nil {
						t.Error(err)
					}
				})
				if err := e.svc.Connect(e.ctx, e.ada); (err != nil) != (c.fails != nil) {
					t.Fatal(err)
				}
				if n := len(e.slack.shown("D-U1")); n != c.questions || e.mine(e.ada).State != linkPending {
					t.Fatalf("%d questions, %+v", n, e.mine(e.ada))
				}
				e.pressIt("U1", i, actLinkYes)
				if st := e.mine(e.ada); st.State != linkActive {
					t.Fatalf("%+v", st)
				}
			})
		}
	}
}

// Each question ends after its own 24 hours, whatever came after it.
func TestEachQuestionHasItsOwnEnd(t *testing.T) {
	for name, c := range map[string]struct {
		fails string
		after time.Duration // the time of the press, from the second question
		press int
		works bool
	}{
		"the first, after a refused one": {"messages_tab_disabled", 30 * time.Minute, 0, true},
		"the first, too late":            {"messages_tab_disabled", 2 * time.Hour, 0, false},
		"the first, after a second one":  {"", 2 * time.Hour, 0, false},
		"the second":                     {"", 23 * time.Hour, 1, true},
		"the second, too late":           {"", 25 * time.Hour, 1, false},
		"the second, its answer lost":    {"done:hangup", 23 * time.Hour, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t)
			e.configure()
			if err := e.svc.Connect(e.ctx, e.ada); err != nil {
				t.Fatal(err)
			}
			e.later(connectTTL - time.Hour)
			e.slack.failNext("chat.postMessage", c.fails)
			if err := e.svc.Connect(e.ctx, e.ada); (err != nil) != (c.fails != "") {
				t.Fatal(err)
			}
			e.later(c.after)
			e.svc.clean(e.ctx)
			e.pressIt("U1", c.press, actLinkYes)
			if st := e.mine(e.ada); (st.State == linkActive) != c.works {
				t.Fatalf("%+v", st)
			}
		})
	}
}

// Slack refuses the question. The page does not say that it waits for an
// answer, and the person is connected by itself when an admin allows it.
func TestARefusedQuestionKeepsNobody(t *testing.T) {
	e := newTestEnv(t)
	e.configure()
	e.slack.failNext("chat.postMessage", "messages_tab_disabled")
	if err := e.svc.Connect(e.ctx, e.ada); err == nil || e.mine(e.ada).State != "" {
		t.Fatalf("%v %+v", err, e.mine(e.ada))
	}
	if err := e.svc.SetAutoConnect(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	e.later(autoClaim + time.Minute)
	if st := e.mine(e.ada); st.State != linkActive || len(e.slack.shown("D-U1")) != 1 {
		t.Fatalf("%+v, %d messages", st, len(e.slack.shown("D-U1")))
	}
}

// The person changes after the question went out: the button connects only who
// it names.
func TestAChangeAfterTheQuestion(t *testing.T) {
	for name, c := range map[string]struct {
		change func(e *testEnv)
		works  bool
	}{
		"nothing":         {func(*testEnv) {}, true},
		"blocked":         {func(e *testEnv) { e.set(e.ada.ID, "status", identity.StatusBlocked) }, false},
		"another address": {func(e *testEnv) { e.set(e.ada.ID, "email", "ada@example.org") }, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t)
			e.configure()
			if err := e.svc.Connect(e.ctx, e.ada); err != nil {
				t.Fatal(err)
			}
			c.change(e)
			e.pressIt("U1", 0, actLinkYes)
			if l, err := e.svc.linkOf(e.ctx, e.ada.ID); err != nil || (l.State == linkActive) != c.works || (e.log() != "") != c.works {
				t.Fatalf("%+v %v, audit %s", l, err, e.log())
			}
		})
	}
}

// firstVersion turns ada's open question into one that the first version sent,
// and returns what its buttons carry: the nonce only.
func (e *testEnv) firstVersion() string {
	e.t.Helper()
	const nonce = "a-nonce-only"
	if _, err := e.db.Exec(`UPDATE inbox_slack_links SET nonce = ? WHERE user_id = ?`, nonce, e.ada.ID); err != nil {
		e.t.Fatal(err)
	}
	return nonce
}

// A second question replaced the first one in the first version. It still does.
func TestASecondQuestionAfterTheFirstVersion(t *testing.T) {
	e := newTestEnv(t)
	e.configure()
	if err := e.svc.Connect(e.ctx, e.ada); err != nil {
		t.Fatal(err)
	}
	old := e.firstVersion()
	e.later(connectTTL - time.Hour)
	if err := e.svc.Connect(e.ctx, e.ada); err != nil {
		t.Fatal(err)
	}
	second := e.linkNonce("U1")
	e.later(2 * time.Hour)
	e.press("U1", actLinkYes, old)
	if st := e.mine(e.ada); st.State != linkPending {
		t.Fatalf("the first question, after its end: %+v", st)
	}
	e.press("U1", actLinkYes, second)
	if st := e.mine(e.ada); st.State != linkActive {
		t.Fatalf("the second question: %+v", st)
	}
}

// Its buttons work as they did, and its no counts at any time.
func TestAQuestionOfTheFirstVersion(t *testing.T) {
	const after = connectTTL + time.Hour
	for name, c := range map[string]struct {
		auto  bool          // an admin turns it on
		after time.Duration // then the press comes
		press string
		works bool
	}{
		"connect":                         {false, connectTTL - time.Hour, actLinkYes, true},
		"connect, too late":               {false, after, actLinkYes, false},
		"no":                              {true, time.Hour, actLinkNo, false},
		"no, too late":                    {false, after, actLinkNo, false},
		"no, after toolyard connected it": {true, after, actLinkNo, false},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t)
			delete(e.slack.users, "bob@example.com")
			e.configure()
			if err := e.svc.Connect(e.ctx, e.ada); err != nil {
				t.Fatal(err)
			}
			nonce := e.firstVersion()
			if err := e.svc.SetAutoConnect(e.ctx, c.auto); err != nil {
				t.Fatal(err)
			}
			e.later(c.after)
			e.svc.clean(e.ctx)
			connected := e.mine(e.ada).State == linkActive
			if connected != (c.auto && c.after == after) {
				t.Fatalf("before the press: %+v", e.mine(e.ada))
			}
			for range 2 { // the second press changes nothing
				e.press("U1", c.press, nonce)
				if st := e.mine(e.ada); (st.State == linkActive) != c.works {
					t.Fatalf("%+v", st)
				}
			}
			if got := words(e.newest("D-U1")); strings.Contains(got, "no longer valid") != (c.press == actLinkYes && !c.works) {
				t.Fatalf("the answer: %s", got)
			}
			if connected && !strings.Contains(e.log(), "disconnect ada@example.com") {
				t.Fatalf("audit: %s", e.log())
			}
			if c.press == actLinkNo {
				if err := e.svc.SetAutoConnect(e.ctx, true); err != nil {
					t.Fatal(err)
				}
				e.neverAda()
			}
		})
	}
}

// An admin turned the channel off on another replica. The press on Connect that
// arrives here a moment later connects nobody.
func TestAPressAfterTheChannelWentOff(t *testing.T) {
	e := newTestEnv(t)
	e.configure()
	if err := e.svc.Connect(e.ctx, e.ada); err != nil {
		t.Fatal(err)
	}
	if err := e.another().SetEnabled(e.ctx, false); err != nil {
		t.Fatal(err)
	}
	e.pressIt("U1", 0, actLinkYes)
	if st := e.mine(e.ada); st.State != linkPending || e.log() != "" {
		t.Fatalf("connected: %+v, audit %s", st, e.log())
	}
}

// One Slack account belongs to ada first, and to bob after that. The buttons
// of ada's messages change nothing for bob.
func TestAnOldMessageLeavesTheNextPersonAlone(t *testing.T) {
	e := newTestEnv(t)
	delete(e.slack.users, "bob@example.com")
	e.configureAuto()
	e.svc.Sync(e.ctx)
	if err := e.svc.Disconnect(e.ctx, e.ada); err != nil {
		t.Fatal(err)
	}
	delete(e.slack.users, "ada@example.com")
	e.slack.addUser("bob@example.com", "U1", "bob.b")
	e.later(2 * autoRetry)
	if st := e.mine(e.bob); st.State != linkActive {
		t.Fatalf("bob: %+v", st)
	}
	e.pressIt("U1", 0, actLinkOff)
	if st := e.mine(e.bob); st.State != linkActive {
		t.Fatalf("ada's button disconnected bob: %+v", st)
	}
	last := len(e.slack.shown("D-U1")) - 1
	e.pressIt("U1", last, actLinkOff)
	if st := e.mine(e.bob); st.State != "" || st.Auto {
		t.Fatalf("bob's own button: %+v", st)
	}
}

// The question of a person who did not answer it does not block them for ever.
func TestAnOldQuestionEnds(t *testing.T) {
	e := newTestEnv(t)
	e.configure()
	if err := e.svc.Connect(e.ctx, e.ada); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.SetAutoConnect(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	e.later(connectTTL - time.Minute)
	if st := e.mine(e.ada); st.State != linkPending {
		t.Fatalf("before the end: %+v", st)
	}
	e.later(2 * time.Minute)
	if st := e.mine(e.ada); st.State != linkActive {
		t.Fatalf("after the end: %+v", st)
	}
}

// An admin who turns it off while a message is on its way: nobody is connected
// after that, and the message does not say so.
func TestTurnedOffWhileSlackTakesTheMessage(t *testing.T) {
	for name, off := range map[string]func(e *testEnv) error{
		"here":               func(e *testEnv) error { return e.svc.SetAutoConnect(e.ctx, false) },
		"on another replica": func(e *testEnv) error { return e.another().SetAutoConnect(e.ctx, false) },
		"the whole channel":  func(e *testEnv) error { return e.another().SetEnabled(e.ctx, false) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t)
			delete(e.slack.users, "bob@example.com")
			e.during("chat.postMessage", func() {
				if err := off(e); err != nil {
					t.Error(err)
				}
			})
			e.configureAuto()
			e.svc.Sync(e.ctx)
			if st := e.mine(e.ada); st.State != "" || e.log() != "" {
				t.Fatalf("connected: %+v, audit %s", st, e.log())
			}
			if got := words(e.newest("D-U1")); !strings.Contains(got, "out of date") {
				t.Fatalf("the message: %s", got)
			}
		})
	}
}

// Something changes while Slack opens the conversation: nothing is sent, not
// even a question.
func TestAChangeBeforeTheMessage(t *testing.T) {
	changes := map[string]func(e *testEnv){
		"blocked":         func(e *testEnv) { e.set(e.ada.ID, "status", identity.StatusBlocked) },
		"a guest now":     func(e *testEnv) { e.set(e.ada.ID, "is_guest", 1) },
		"another address": func(e *testEnv) { e.set(e.ada.ID, "email", "ada@example.org") },
		"a no on the page": func(e *testEnv) {
			if err := e.another().Disconnect(e.ctx, e.ada); err != nil {
				e.t.Error(err)
			}
		},
		"turned off": func(e *testEnv) {
			if err := e.another().SetAutoConnect(e.ctx, false); err != nil {
				e.t.Error(err)
			}
		},
	}
	page := func(e *testEnv) {
		if err := e.svc.Connect(e.ctx, e.ada); err == nil {
			e.t.Error("the page says that it worked")
		}
	}
	for name, c := range map[string]struct {
		auto bool
		run  func(e *testEnv)
	}{
		"a pass":             {true, func(e *testEnv) { e.svc.Sync(e.ctx) }},
		"the page":           {true, page},
		"the page, by press": {false, page},
	} {
		for what, change := range changes {
			if !c.auto && (what == "a guest now" || what == "turned off") {
				continue // a guest may confirm, and it was off before
			}
			t.Run(name+", "+what, func(t *testing.T) {
				e := newTestEnv(t)
				delete(e.slack.users, "bob@example.com")
				e.configure()
				if c.auto {
					e.configureAuto()
				}
				e.during("conversations.open", func() { change(e) })
				c.run(e)
				if n := len(e.slack.shown("D-U1")); n != 0 || e.mine(e.ada).State != "" || e.log() != "" {
					t.Fatalf("%d messages, %+v, audit %s", n, e.mine(e.ada), e.log())
				}
			})
		}
	}
}

// An admin replaces the Slack app on another replica, in the middle of a pass
// here. The conversation of the old app connects nobody.
func TestAnotherAppInTheMiddleOfAPass(t *testing.T) {
	for method, messages := range map[string]int{"conversations.open": 0, "chat.postMessage": 1} {
		t.Run(method, func(t *testing.T) {
			e := newTestEnv(t)
			delete(e.slack.users, "bob@example.com")
			e.configureAuto()
			other := e.another()
			e.during(method, func() {
				e.slack.mu.Lock()
				e.slack.botUser = "UBOT2"
				e.slack.mu.Unlock()
				on := true
				if err := other.Configure(e.ctx, "xoxb-1", "xapp-1-A1-1", &on); err != nil {
					t.Error(err)
				}
			})
			e.svc.Sync(e.ctx)
			if n := len(e.slack.shown("D-U1")); n != messages || e.mine(e.ada).State != "" || e.log() != "" {
				t.Fatalf("%d messages, %+v, audit %s", n, e.mine(e.ada), e.log())
			}
			if messages > 0 && !strings.Contains(words(e.newest("D-U1")), "out of date") {
				t.Fatalf("the message of the old app: %s", words(e.newest("D-U1")))
			}
			other.Sync(e.ctx)
			if st := e.mine(e.ada); st.State != linkActive || elements(e.newest("D-U1"))[actLinkOff] == nil {
				t.Fatalf("not connected with the new app: %+v", st)
			}
		})
	}
	t.Run("the page asks", func(t *testing.T) {
		e := newTestEnv(t)
		e.configure()
		e.during("conversations.open", func() {
			e.slack.mu.Lock()
			e.slack.botUser = "UBOT2"
			e.slack.mu.Unlock()
			if err := e.another().Configure(e.ctx, "xoxb-1", "xapp-1-A1-1", nil); err != nil {
				t.Error(err)
			}
		})
		if err := e.svc.Connect(e.ctx, e.ada); err == nil || len(e.slack.shown("D-U1")) != 0 || e.mine(e.ada).State != "" {
			t.Fatalf("a question of the old app: %v, %d messages, %+v", err, len(e.slack.shown("D-U1")), e.mine(e.ada))
		}
	})
}

// The no reaches toolyard just after an admin turned the channel off.
func TestANoCountsWhileTheChannelIsOff(t *testing.T) {
	for name, auto := range map[string]bool{actLinkNo: false, actLinkOff: true} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t)
			e.configure()
			if auto {
				e.configureAuto()
			}
			if err := e.svc.Connect(e.ctx, e.ada); err != nil {
				t.Fatal(err)
			}
			c, err := e.svc.config()
			if err != nil {
				t.Fatal(err)
			}
			if err := e.svc.SetEnabled(e.ctx, false); err != nil {
				t.Fatal(err)
			}
			posts, updates := e.slack.count("chat.postMessage"), e.slack.count("chat.update")
			value := elements(e.newest("D-U1"))[name]["value"]
			e.pressOn(c, "T1", "U1", map[string]any{"action_id": name, "value": value}, nil)
			if e.slack.count("chat.postMessage") != posts || e.slack.count("chat.update") != updates {
				t.Fatal("a message while the channel is off")
			}
			e.configureAuto()
			e.neverAda()
		})
	}
}

// The page asks on a replica that does not know yet that an admin turned it
// on, while another one sends the message: that try goes on.
func TestNoQuestionInTheMiddleOfATry(t *testing.T) {
	e := newTestEnv(t)
	delete(e.slack.users, "bob@example.com")
	e.configure()
	stale := e.another()
	if err := e.svc.SetAutoConnect(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	e.during("chat.postMessage", func() {
		if err := stale.Connect(e.ctx, e.ada); err != nil {
			t.Error(err)
		}
	})
	e.svc.Sync(e.ctx)
	if ms := e.slack.shown("D-U1"); len(ms) != 1 || elements(ms[0])[actLinkOff] == nil || e.mine(e.ada).State != linkActive {
		t.Fatalf("%d messages: %s, %+v", len(ms), words(ms), e.mine(e.ada))
	}
}

// The page asks for a press while another replica connects the person: no
// question follows.
func TestNoQuestionToAConnectedPerson(t *testing.T) {
	e := newTestEnv(t)
	delete(e.slack.users, "bob@example.com")
	e.configure() // this replica does not know yet that an admin turned it on
	e.during("users.lookupByEmail", func() {
		other := e.another()
		if err := other.SetAutoConnect(e.ctx, true); err != nil {
			t.Error(err)
		}
		other.Sync(e.ctx)
	})
	if err := e.svc.Connect(e.ctx, e.ada); err != nil {
		t.Fatal(err)
	}
	if ms := e.slack.shown("D-U1"); len(ms) != 1 || elements(ms[0])[actLinkOff] == nil || e.mine(e.ada).State != linkActive {
		t.Fatalf("%d messages: %s, %+v", len(ms), words(ms), e.mine(e.ada))
	}
}

// A press on the page and the pass of another replica at the same moment give
// one message and one connection.
func TestTwoReplicasConnectOnePerson(t *testing.T) {
	for name, c := range map[string]struct {
		first, second func(e *testEnv, s *Service) error
	}{
		"the pass, then the page": {func(e *testEnv, s *Service) error { s.Sync(e.ctx); return nil }, func(e *testEnv, s *Service) error { return s.Connect(e.ctx, e.ada) }},
		"the page, then the pass": {func(e *testEnv, s *Service) error { return s.Connect(e.ctx, e.ada) }, func(e *testEnv, s *Service) error { s.Sync(e.ctx); return nil }},
		"the page, twice":         {func(e *testEnv, s *Service) error { return s.Connect(e.ctx, e.ada) }, func(e *testEnv, s *Service) error { return s.Connect(e.ctx, e.ada) }},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t)
			delete(e.slack.users, "bob@example.com")
			e.configureAuto()
			other := e.another()
			e.during("chat.postMessage", func() {
				if err := c.second(e, other); err != nil {
					t.Error(err)
				}
			})
			if err := c.first(e, e.svc); err != nil {
				t.Fatal(err)
			}
			if st := e.mine(e.ada); st.State != linkActive {
				t.Fatalf("%+v", st)
			}
			if ms := e.slack.shown("D-U1"); len(ms) != 1 || elements(ms[0])[actLinkOff] == nil {
				t.Fatalf("%d messages: %s", len(ms), words(ms))
			}
			if n := strings.Count(e.log(), "auto_connect"); n != 1 {
				t.Fatalf("audit: %s", e.log())
			}
		})
	}
}

// The quiet hours begin in the middle of a pass.
func TestAPassStopsAtTheQuietHours(t *testing.T) {
	e := newTestEnv(t)
	e.rules.QuietHours = e.at.Add(30*time.Minute).Format("15:04") + "-" + e.at.Add(2*time.Hour).Format("15:04")
	e.during("chat.postMessage", func() { e.advance(31 * time.Minute) })
	e.configureAuto()
	e.svc.Sync(e.ctx)
	if e.mine(e.ada).State != linkActive || len(e.slack.shown("D-U2")) != 0 {
		t.Fatalf("%+v, %d messages to bob in the quiet hours", e.mine(e.ada), len(e.slack.shown("D-U2")))
	}
	e.later(2 * time.Hour)
	if e.mine(e.bob).State != linkActive || len(e.slack.shown("D-U2")) != 1 {
		t.Fatal("not connected after the quiet hours")
	}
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
