package inboxslack

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/tusharbhardwaj/toolyard/internal/actor"
	"github.com/tusharbhardwaj/toolyard/internal/identity"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/settings"
)

// These tests stop something in the middle: Slack, the database, the
// gateway, or an admin.

func update(title string) *inbox.Submission {
	return &inbox.Submission{Kind: inbox.KindUpdate, Title: title, Summary: "Done.", Message: "It is live.", Audio: inbox.Audio{Script: "It is live now."}, Urgency: inbox.UrgencyFYI}
}

func (e *testEnv) setDeaf(deaf bool) { e.mu.Lock(); e.deaf = deaf; e.mu.Unlock() }

// The Inbox sends each notification once. A notification that never became a
// message is found and sent, and only once.
func TestALostNotificationIsFound(t *testing.T) {
	e := ready(t)
	e.setDeaf(true)
	e.send(e.adaAgent, question(inbox.UrgencyNow))
	up := e.send(e.adaAgent, update("Update 1"))
	e.patch(up.ID, func(doc map[string]any) { doc["digested_at"] = e.svc.now().UnixMilli() })
	quiet := e.send(e.adaAgent, question(inbox.UrgencySoon)) // its notification is not due yet
	e.setDeaf(false)
	e.svc.Sync(e.ctx)
	if n := len(e.slack.shown("D-U1")); n != 1 {
		t.Fatalf("%d messages before the notification had its time", n)
	}
	for range 3 {
		e.advance(2 * time.Minute)
		e.svc.Sync(e.ctx)
	}
	ms := e.slack.shown("D-U1")
	if len(ms) != 3 || !strings.Contains(words(ms[1:]), "Retire the v1 endpoint?") || !strings.Contains(words(ms[1:]), "Update 1") {
		t.Fatalf("%d messages: %s", len(ms), words(ms))
	}
	if n := len(e.slack.shown("D-U2")); n != 1 {
		t.Fatalf("bob has %d messages", n)
	}
	if has, err := e.svc.hasCard(e.ctx, &link{UserID: e.ada.ID, ChannelID: "D-U1"}, quiet.ID); err != nil || has {
		t.Fatalf("an item came before its notification: %v %v", has, err)
	}

	// What arrives while the channel is off comes when it is on again.
	if err := e.svc.SetEnabled(e.ctx, false); err != nil {
		t.Fatal(err)
	}
	e.send(e.bobAgent, question(inbox.UrgencyNow))
	e.advance(2 * time.Minute)
	e.svc.Sync(e.ctx)
	if err := e.svc.SetEnabled(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	e.svc.Sync(e.ctx)
	if got := words(e.newest("D-U2")); !strings.Contains(got, "Retire the v1 endpoint?") {
		t.Fatalf("bob's newest message: %s", got)
	}
}

// snooze is a reminder that ada sets in the dashboard.
func (e *testEnv) snooze(id string, minutes int) {
	e.t.Helper()
	if _, err := e.inbox.Decide(e.ctx, id, inbox.Decision{Action: "snooze", SnoozeMinutes: minutes, Decider: actor.Decider{UserID: e.ada.ID, Name: "ada", Via: actor.ViaDashboard}}); err != nil {
		e.t.Fatal(err)
	}
}

// A reminder and the end of a snooze that got lost are found too, although
// an older card of the item is there.
func TestALostReminderIsFound(t *testing.T) {
	e := ready(t)
	sub := question(inbox.UrgencyNow)
	sub.Kind = inbox.KindBlocker
	r := e.send(e.adaAgent, sub)
	e.svc.Sync(e.ctx)
	find := func(count int, lead string) {
		t.Helper()
		for range 3 {
			e.advance(2 * time.Minute)
			e.svc.Sync(e.ctx)
		}
		if ms := e.slack.shown("D-U1"); len(ms) != count || !strings.Contains(words(ms[len(ms)-1]), lead) {
			t.Fatalf("%d messages, want %d and %q: %s", len(ms), count, lead, words(ms))
		}
	}
	e.setDeaf(true)
	e.advance(inbox.MinReminderAfter + time.Minute)
	e.inbox.Tick(e.ctx)
	e.setDeaf(false)
	find(3, "Still waiting")

	off := func(id string) {
		t.Helper()
		e.snooze(id, 60)
		if err := e.svc.SetEnabled(e.ctx, false); err != nil {
			t.Fatal(err)
		}
		e.advance(61 * time.Minute)
		e.inbox.Tick(e.ctx)
		if err := e.svc.SetEnabled(e.ctx, true); err != nil {
			t.Fatal(err)
		}
	}
	off(r.ID)
	find(4, "Back, as you asked")
	off(e.send(e.adaAgent, update("Update 1")).ID)
	find(5, "Update 1")
}

func TestASnoozeStopsACardThatWaits(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.slack.failNext("chat.postMessage", "internal_error")
	e.svc.Sync(e.ctx)
	e.snooze(r.ID, 60)
	for range 3 {
		e.advance(2 * time.Minute)
		e.svc.Sync(e.ctx)
	}
	if n := len(e.slack.shown("D-U1")); n != 1 {
		t.Fatalf("%d messages while the item is snoozed", n)
	}
	e.advance(time.Hour)
	e.inbox.Tick(e.ctx)
	e.svc.Sync(e.ctx)
	if ms := e.slack.shown("D-U1"); len(ms) != 2 || !strings.Contains(words(ms[1]), "Back, as you asked") {
		t.Fatalf("%d messages: %s", len(ms), words(ms))
	}
}

// The Inbox writes an old approval again when its queue changes. A snooze
// stays.
func TestASnoozedOldApprovalWaits(t *testing.T) {
	e := ready(t)
	e.oldApproval("ap_1")
	e.slack.failNext("chat.postMessage", "internal_error")
	e.svc.Sync(e.ctx)
	e.snooze("ap_1", 60)
	until := e.get("ap_1").SnoozedUntil
	if err := e.inbox.SyncLegacy(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.advance(time.Minute)
	e.svc.Sync(e.ctx)
	if n, got := len(e.slack.shown("D-U1")), e.get("ap_1").SnoozedUntil; n != 1 || got != until || got == 0 {
		t.Fatalf("%d messages, snoozed until %d, want %d", n, got, until)
	}
	e.advance(time.Hour)
	e.inbox.Tick(e.ctx)
	e.svc.Sync(e.ctx)
	if ms := e.slack.shown("D-U1"); len(ms) != 2 || !strings.Contains(words(ms[1]), "Back, as you asked") {
		t.Fatalf("%d messages: %s", len(ms), words(ms))
	}
}

// A digest that waits leaves out what is snoozed meanwhile, and its button
// does not read it.
func TestASnoozedUpdateLeavesTheWaitingDigest(t *testing.T) {
	e := ready(t)
	digest := func(snoozed string, ids ...string) {
		t.Helper()
		for _, id := range ids {
			e.patch(id, func(doc map[string]any) { doc["digested_at"] = e.svc.now().UnixMilli() })
		}
		e.svc.Deliver(e.ctx, inbox.Push{Reason: "digest", RequestIDs: ids})
		e.slack.failNext("chat.postMessage", "internal_error")
		e.svc.Sync(e.ctx)
		e.snooze(snoozed, 60)
		e.advance(time.Minute)
		e.svc.Sync(e.ctx)
	}
	one, two, three := e.send(e.adaAgent, update("Update 1")).ID, e.send(e.adaAgent, update("Update 2")).ID, e.send(e.adaAgent, update("Update 3")).ID
	digest(one, one, two)
	ms := e.slack.shown("D-U1")
	if got := words(ms); len(ms) != 2 || strings.Contains(got, "Update 1") || !strings.Contains(got, "Update 2") {
		t.Fatalf("%d messages: %s", len(ms), got)
	}
	e.press("U1", actReadAll, elements(ms[1])[actReadAll]["value"].(string))
	if a, b := e.get(one), e.get(two); !a.IsOpen() || b.IsOpen() {
		t.Fatalf("the snoozed update is %s, the other one %s", a.Status, b.Status)
	}
	digest(three, three)
	if n := len(e.slack.shown("D-U1")); n != 2 {
		t.Fatalf("%d messages: an empty digest came", n)
	}
	e.advance(time.Hour)
	e.svc.Sync(e.ctx) // the end of the snooze is due, and the Inbox did not send it yet
	e.inbox.Tick(e.ctx)
	for range 3 {
		e.svc.Sync(e.ctx)
		e.advance(2 * time.Minute)
	}
	if ms := e.slack.shown("D-U1"); len(ms) != 4 || strings.Count(words(ms[2:]), "Update 1") != 1 || strings.Count(words(ms[2:]), "Update 3") != 1 {
		t.Fatalf("%d messages: %s", len(ms), words(ms))
	}
}

// The button of a digest reads what its message lists, also when the gateway
// stopped before it wrote down what it sent.
func TestTheButtonOfADigestReadsWhatItLists(t *testing.T) {
	e := ready(t)
	one, two := e.send(e.adaAgent, update("Update 1")).ID, e.send(e.adaAgent, update("Update 2")).ID
	e.svc.Deliver(e.ctx, inbox.Push{Reason: "digest", RequestIDs: []string{one, two}})
	e.snooze(one, 60)
	e.svc.Sync(e.ctx)
	ms := e.slack.shown("D-U1")
	if got := words(ms); len(ms) != 2 || strings.Contains(got, "Update 1") || !strings.Contains(got, "Update 2") {
		t.Fatalf("%d messages: %s", len(ms), got)
	}
	ids, _ := json.Marshal([]string{one, two})
	if _, err := e.db.Exec(`UPDATE inbox_slack_messages SET state = ?, request_ids = ? WHERE kind = ?`, msgPending, string(ids), kindDigest); err != nil {
		t.Fatal(err)
	}
	e.press("U1", actReadAll, elements(ms[1])[actReadAll]["value"].(string))
	if a, b := e.get(one), e.get(two); !a.IsOpen() || b.IsOpen() {
		t.Fatalf("the snoozed update is %s, the other one %s", a.Status, b.Status)
	}
}

// A snooze ends what waits to be sent, also when the channel was off until
// the snooze was over. The end of the snooze brings the item, once.
func TestASnoozeThatIsOverStillCounts(t *testing.T) {
	e := ready(t)
	u, q := e.send(e.adaAgent, update("Update 1")).ID, e.send(e.adaAgent, question(inbox.UrgencyNow)).ID
	e.svc.Deliver(e.ctx, inbox.Push{Reason: "digest", RequestIDs: []string{u}})
	turn := func(on bool) {
		t.Helper()
		if err := e.svc.SetEnabled(e.ctx, on); err != nil {
			t.Fatal(err)
		}
	}
	turn(false)
	e.snooze(u, 60)
	e.snooze(q, 60)
	e.advance(time.Hour + time.Minute)
	e.inbox.Tick(e.ctx) // the snoozes end, and nobody listens
	turn(true)
	for range 3 {
		e.svc.Sync(e.ctx)
		e.advance(2 * time.Minute)
	}
	if ms := e.slack.shown("D-U1"); len(ms) != 3 || strings.Count(words(ms), "Update 1") != 1 || !strings.Contains(words(ms), "Back, as you asked") {
		t.Fatalf("%d messages: %s", len(ms), words(ms))
	}
}

// A snooze that ends in quiet hours brings its item after them. What waited
// before the snooze does not come earlier.
func TestASnoozeThatEndsInQuietHours(t *testing.T) {
	e := ready(t)
	q := e.send(e.adaAgent, question(inbox.UrgencyNow)).ID
	e.snooze(q, 60)
	e.mu.Lock()
	e.rules.QuietHours = e.at.Add(30*time.Minute).Format("15:04") + "-" + e.at.Add(2*time.Hour).Format("15:04")
	e.mu.Unlock()
	pass := func(d time.Duration, count int) {
		t.Helper()
		e.advance(d)
		e.inbox.Tick(e.ctx)
		e.svc.Sync(e.ctx)
		if ms := e.slack.shown("D-U1"); len(ms) != count {
			t.Fatalf("%d messages, want %d: %s", len(ms), count, words(ms))
		}
	}
	pass(61*time.Minute, 1)
	pass(2*time.Minute, 1)
	pass(time.Hour, 2)
	if got := words(e.newest("D-U1")); !strings.Contains(got, "Back, as you asked") {
		t.Fatalf("the card: %s", got)
	}
}

// A card that waits for its next try ends when a reminder goes out first, or
// waits too.
func TestOneCardAfterTroubleAndAReminder(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.slack.failNext("chat.postMessage", "internal_error", "internal_error", "internal_error")
	for range 3 {
		e.svc.Sync(e.ctx)
		e.advance(retryIn(2))
	}
	e.svc.Deliver(e.ctx, inbox.Push{Reason: "reminder", RequestIDs: []string{r.ID}})
	last := func(count int, lead string) {
		t.Helper()
		e.svc.Sync(e.ctx)
		e.advance(maxWait)
		e.svc.Sync(e.ctx)
		ms := e.slack.shown("D-U1")
		if c := ms[len(ms)-1]; len(ms) != count || !strings.Contains(words(c), lead) || elements(c)[actReview] == nil {
			t.Fatalf("%d messages, want %d: %s", len(ms), count, words(ms))
		}
	}
	last(2, "Still waiting")
	e.slack.failNext("chat.postMessage", "internal_error")
	e.svc.Deliver(e.ctx, inbox.Push{Reason: "reminder", RequestIDs: []string{r.ID}})
	e.svc.Sync(e.ctx)
	e.svc.Deliver(e.ctx, inbox.Push{Reason: "snooze_end", RequestIDs: []string{r.ID}})
	e.advance(maxWait) // both are due
	last(3, "Back, as you asked")
}

// answer answers a question on the dashboard.
func (e *testEnv) answer(r *inbox.Request) {
	e.t.Helper()
	if _, err := e.inbox.Decide(e.ctx, r.ID, inbox.Decision{Action: "answer", RequestRevision: r.Revision, SubmissionID: "page-" + r.ID,
		Answers: map[string]inbox.Answer{"go": {Value: true}}, Decider: actor.Decider{UserID: e.ada.ID, Name: "ada", Via: actor.ViaDashboard}}); err != nil {
		e.t.Fatal(err)
	}
}

// active are the messages of a conversation that still have a button which
// decides something.
func (e *testEnv) active(channel string) (out []message) {
	for _, m := range e.slack.shown(channel) {
		buttons := elements(m)
		delete(buttons, actOpen) // a link
		if len(buttons) > 0 {
			out = append(out, m)
		}
	}
	return out
}

// Slack can store a message and lose its answer, and the gateway can stop
// before it writes the answer down. The message is found again: it does not
// come twice, and it closes.
func TestALostAnswerMakesNoSecondMessage(t *testing.T) {
	for _, trouble := range []string{"done:internal_error", "done:hangup", "a stop"} {
		for _, early := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, decided early: %v", trouble, early), func(t *testing.T) {
				e := ready(t)
				lose := func() {
					if trouble != "a stop" {
						e.slack.failNext("chat.postMessage", trouble)
					}
					e.svc.Sync(e.ctx)
					if trouble == "a stop" {
						if _, err := e.db.Exec(`UPDATE inbox_slack_messages SET state = ?, ts = '' WHERE state = ?`, msgPending, msgSent); err != nil {
							t.Fatal(err)
						}
					}
				}
				card := e.send(e.adaAgent, question(inbox.UrgencyNow))
				lose()
				if n := len(e.active("D-U1")); n != 1 {
					t.Fatalf("%d cards at the start", n)
				}
				if early {
					e.answer(card)
				}
				// Slack has it further up, on another page of the conversation.
				for range 2 {
					e.answer(e.sent(question(inbox.UrgencyNow)))
				}
				e.advance(maxWait)
				e.svc.Sync(e.ctx)
				want := 1
				if early {
					want = 0
				}
				if ms := e.active("D-U1"); len(ms) != want || len(e.slack.shown("D-U1")) != 4 {
					t.Fatalf("%d open cards, want %d, in %d messages: %s", len(ms), want, len(e.slack.shown("D-U1")), words(e.slack.shown("D-U1")))
				}
				if !early {
					e.answer(card)
					e.svc.Sync(e.ctx)
				}
				if ms := e.active("D-U1"); len(ms) != 0 {
					t.Fatalf("a card is still open: %s", words(ms))
				}

				one := e.send(e.adaAgent, update("Update 1")).ID
				e.svc.Deliver(e.ctx, inbox.Push{Reason: "digest", RequestIDs: []string{one}})
				lose()
				e.advance(maxWait)
				e.svc.Sync(e.ctx)
				if ms := e.active("D-U1"); len(ms) != 1 || len(e.slack.shown("D-U1")) != 5 {
					t.Fatalf("%d open digests: %s", len(ms), words(e.slack.shown("D-U1")))
				}
				e.press("U1", actReadAll, one)
				e.svc.Sync(e.ctx)
				if ms := e.active("D-U1"); len(ms) != 0 {
					t.Fatalf("the digest is still open: %s", words(ms))
				}
			})
		}
	}
}

// The answer to a digest gets lost after one of its updates was snoozed. That
// update stays out of the message until its snooze ends.
func TestALostDigestKeepsASnoozedUpdateOut(t *testing.T) {
	e := ready(t)
	one, two := e.send(e.adaAgent, update("Update 1")).ID, e.send(e.adaAgent, update("Update 2")).ID
	e.svc.Deliver(e.ctx, inbox.Push{Reason: "digest", RequestIDs: []string{one, two}})
	e.snooze(one, 60)
	e.slack.failNext("chat.postMessage", "done:hangup")
	for range 3 {
		e.svc.Sync(e.ctx)
		e.advance(maxWait)
	}
	ms := e.slack.shown("D-U1")
	if got := words(ms); len(ms) != 2 || strings.Contains(got, "Update 1") || !strings.Contains(got, "Update 2") {
		t.Fatalf("%d messages: %s", len(ms), got)
	}
	e.press("U1", actReadAll, elements(ms[1])[actReadAll]["value"].(string))
	if a, b := e.get(one), e.get(two); !a.IsOpen() || b.IsOpen() {
		t.Fatalf("the snoozed update is %s, the other one %s", a.Status, b.Status)
	}
	e.advance(time.Hour)
	e.inbox.Tick(e.ctx)
	e.svc.Sync(e.ctx)
	if ms := e.slack.shown("D-U1"); len(ms) != 3 || !strings.Contains(words(ms[2]), "Update 1") {
		t.Fatalf("%d messages after the snooze: %s", len(ms), words(ms))
	}
}

// sent is a question of ada's agent that Slack shows.
func (e *testEnv) sent(sub *inbox.Submission) *inbox.Request {
	e.t.Helper()
	r := e.send(e.adaAgent, sub)
	e.svc.Sync(e.ctx)
	e.advance(time.Second)
	return r
}

// The messages from before a disconnect follow their items again when the
// same Slack account is back.
func TestOldCardsFollowAgainAfterAReconnect(t *testing.T) {
	for name, leave := range map[string]func(e *testEnv) error{
		"the person disconnects": func(e *testEnv) error { return e.svc.Disconnect(e.ctx, e.ada) },
		"an admin removes the app": func(e *testEnv) error {
			if err := e.svc.Remove(e.ctx); err != nil {
				return err
			}
			e.configure()
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := ready(t)
			one, two := e.sent(question(inbox.UrgencyNow)), e.sent(question(inbox.UrgencyNow))
			e.slack.failNext("chat.postMessage", "done:hangup")
			lost := e.sent(question(inbox.UrgencyNow))
			if n := len(e.active("D-U1")); n != 3 {
				t.Fatalf("%d cards at the start", n)
			}
			if err := leave(e); err != nil {
				t.Fatal(err)
			}
			e.answer(one)
			e.advance(maxWait)
			calls := e.slack.count("chat.update")
			e.svc.Sync(e.ctx)
			if n := e.slack.count("chat.update") - calls; n != 0 {
				t.Fatalf("%d updates while nobody is connected", n)
			}
			e.connect(e.ada, "U1")
			e.svc.Sync(e.ctx)
			ms := e.active("D-U1")
			if len(ms) != 2 || elements(ms[0])[actReview]["value"] != two.ID || elements(ms[1])[actReview]["value"] != lost.ID {
				t.Fatalf("%d open cards after the reconnect, want one for each open item: %s", len(ms), words(ms))
			}
			e.answer(two)
			e.answer(lost)
			e.svc.Sync(e.ctx)
			if ms := e.active("D-U1"); len(ms) != 0 {
				t.Fatalf("still open: %s", words(ms))
			}
		})
	}
}

// Another Slack account gets the open items. The conversation with the first
// one does not change any more, and decides nothing.
func TestAnotherAccountLeavesTheFirstOneAlone(t *testing.T) {
	e := ready(t)
	r := e.sent(question(inbox.UrgencyNow))
	if err := e.svc.Disconnect(e.ctx, e.ada); err != nil {
		t.Fatal(err)
	}
	before := words(e.slack.shown("D-U1"))
	e.slack.addUser("ada@example.com", "U9", "ada.new")
	e.connect(e.ada, "U9")
	e.svc.Sync(e.ctx)
	if n := len(e.active("D-U9")); n != 1 {
		t.Fatalf("%d cards for the new account", n)
	}
	e.press("U1", actOption+":0", r.ID)
	if !e.get(r.ID).IsOpen() {
		t.Fatal("the first account decided")
	}
	e.answer(r)
	e.svc.Sync(e.ctx)
	if n := len(e.active("D-U9")); n != 0 {
		t.Fatalf("%d cards are still open", n)
	}
	if after := words(e.slack.shown("D-U1")); after != before {
		t.Fatalf("the first conversation changed:\n%s", after)
	}
}

// moveTo connects ada's other Slack account.
func (e *testEnv) moveTo(slackID string) {
	e.t.Helper()
	if err := e.svc.Disconnect(e.ctx, e.ada); err != nil {
		e.t.Fatal(err)
	}
	e.slack.addUser("ada@example.com", slackID, "ada.l")
	e.connect(e.ada, slackID)
}

// A person changes their Slack account in the middle of a pass: what the pass
// still sends does not go to the first account.
func TestAChangeOfAccountInTheMiddleOfAPass(t *testing.T) {
	e := ready(t)
	one, two := e.sent(question(inbox.UrgencyNow)), e.sent(question(inbox.UrgencyNow))
	e.answer(one)
	e.answer(two)
	var moved atomic.Bool
	e.slack.onCall = func(method string) {
		if method == "chat.update" && moved.CompareAndSwap(false, true) {
			e.moveTo("U9")
		}
	}
	e.svc.Sync(e.ctx)
	if ms := e.active("D-U1"); len(ms) != 1 { // the first update was on its way
		t.Fatalf("%d of 2 cards did not change: %s", len(ms), words(e.slack.shown("D-U1")))
	}
}

// A notification that came while the channel was off brings its item also
// when only the first account of the person had a card of it.
func TestAnItemOfTheFirstAccountIsNotLost(t *testing.T) {
	e := ready(t)
	r := e.sent(question(inbox.UrgencyNow))
	for range catchUp {
		e.send(e.adaAgent, question(inbox.UrgencyNow))
		e.advance(time.Second)
	}
	e.moveTo("U9")
	e.svc.Sync(e.ctx)
	has := func() bool {
		for _, m := range e.active("D-U9") {
			if elements(m)[actReview]["value"] == r.ID {
				return true
			}
		}
		return false
	}
	if n := len(e.active("D-U9")); n != catchUp || has() {
		t.Fatalf("%d cards for the new account", n)
	}
	if _, err := e.db.Exec(`INSERT INTO inbox_pushes(request_id, agent_id, group_key, reason, urgency, due_at, sent_at, outcome) VALUES (?,?,'','new','now',?,?,'sent')`,
		r.ID, r.AgentID, e.svc.now().UnixMilli(), e.svc.now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	e.advance(2 * missedAfter)
	e.svc.Sync(e.ctx)
	if !has() {
		t.Fatalf("the item did not come: %s", words(e.active("D-U9")))
	}
}

// Rows of a conversation that is not connected do not stay for ever.
func TestOldRecordsAreDeleted(t *testing.T) {
	e := ready(t)
	e.sent(question(inbox.UrgencyNow))
	e.send(e.bobAgent, question(inbox.UrgencyNow))
	e.svc.Sync(e.ctx)
	if err := e.svc.Disconnect(e.ctx, e.ada); err != nil {
		t.Fatal(err)
	}
	left := func(want int) {
		t.Helper()
		e.svc.clean(e.ctx)
		var n int
		if err := e.db.QueryRow(`SELECT COUNT(*) FROM inbox_slack_messages`).Scan(&n); err != nil || n != want {
			t.Fatalf("%d rows, want %d: %v", n, want, err)
		}
	}
	e.advance(keepMessages - time.Hour)
	left(2)
	e.advance(2 * time.Hour)
	left(1) // bob is still connected
}

// The answer to a card gets lost, and another Slack account comes in between.
// The card closes when the first account is back.
func TestALostCardWaitsForItsOwnAccount(t *testing.T) {
	for _, early := range []bool{true, false} {
		t.Run(fmt.Sprintf("decided early: %v", early), func(t *testing.T) {
			e := ready(t)
			e.slack.failNext("chat.postMessage", "done:hangup")
			r := e.sent(question(inbox.UrgencyNow))
			change := func(slackID string) {
				t.Helper()
				e.moveTo(slackID)
				e.advance(maxWait)
				e.svc.Sync(e.ctx)
			}
			want := 1
			if early {
				e.answer(r)
				want = 0
			}
			change("U9")
			if n := len(e.active("D-U9")); n != want {
				t.Fatalf("%d open cards for the other account, want %d", n, want)
			}
			change("U1")
			if ms := e.active("D-U1"); len(ms) != want {
				t.Fatalf("%d open cards for the first account, want %d: %s", len(ms), want, words(ms))
			}
			if !early {
				e.answer(r)
				e.svc.Sync(e.ctx)
			}
			if ms := e.active("D-U1"); len(ms) != 0 {
				t.Fatalf("still open: %s", words(ms))
			}
		})
	}
}

// Slack can be down for hours. The card comes, and it closes.
func TestALongOutageLosesNothing(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	outage := func(method string) {
		t.Helper()
		before := e.slack.count(method)
		for range 15 {
			e.slack.failNext(method, "internal_error")
			e.svc.Sync(e.ctx)
			e.advance(maxWait)
		}
		if n := e.slack.count(method) - before; n != 15 {
			t.Fatalf("%s: %d tries", method, n)
		}
		e.svc.Sync(e.ctx)
	}
	outage("chat.postMessage")
	if got := words(e.newest("D-U1")); !strings.Contains(got, "Retire the v1 endpoint?") {
		t.Fatalf("no card: %s", got)
	}
	if _, err := e.inbox.Decide(e.ctx, r.ID, inbox.Decision{Action: "answer", RequestRevision: r.Revision, SubmissionID: "page-1",
		Answers: map[string]inbox.Answer{"go": {Value: true}}, Decider: actor.Decider{UserID: e.ada.ID, Name: "ada", Via: actor.ViaDashboard}}); err != nil {
		t.Fatal(err)
	}
	outage("chat.update")
	if c := e.newest("D-U1"); len(elements(c)) != 0 || !strings.Contains(words(c), "Answered") {
		t.Fatalf("the card is still open: %s", words(c))
	}
	for n, want := range map[int]time.Duration{1: 2 * syncEvery, 6: 64 * syncEvery, 7: maxWait, maxAttempts: maxWait} {
		if got := retryIn(n); got != want {
			t.Errorf("after try %d: %s, want %s", n, got, want)
		}
	}
}

// A person who may not sign in gets nothing new: no card, no change of a
// card, no picture and no Home tab. It waits until they may again.
func TestABlockedPersonGetsNothing(t *testing.T) {
	e := ready(t)
	old := e.send(e.bobAgent, question(inbox.UrgencyNow))
	e.svc.Sync(e.ctx)
	e.home("U2")
	status := func(s string) {
		t.Helper()
		if err := e.ids.SetStatus(e.ctx, e.bob.ID, s, "left"); err != nil {
			t.Fatal(err)
		}
	}
	all := func() string { return words(e.slack.shown("D-U2")) + words(e.slack.homes["U2"]) }
	before := all()
	status(identity.StatusBlocked)
	e.advance(time.Second)
	e.patch(old.ID, func(doc map[string]any) {
		doc["title"], doc["attachments"] = "A changed title", images("aaaaaaaaaaaa")
	})
	e.send(e.bobAgent, access(inbox.UrgencyNow))
	for range 3 {
		e.advance(2 * time.Minute)
		e.svc.Sync(e.ctx)
	}
	if got := all(); got != before || len(e.slack.files) != 0 {
		t.Fatalf("%d pictures: %s", len(e.slack.files), got)
	}
	status(identity.StatusActive)
	e.svc.Sync(e.ctx)
	if got := words(e.slack.homes["U2"]); !strings.Contains(got, "A changed title") || !strings.Contains(got, "Ship billing v2") {
		t.Fatalf("the Home tab: %s", got)
	}
	if ms := e.slack.shown("D-U2"); len(ms) != 3 || !strings.Contains(words(ms[1]), "A changed title") || !strings.Contains(words(ms[2]), "Ship billing v2") || len(e.slack.files) != 1 {
		t.Fatalf("%d messages, %d pictures: %s", len(ms), len(e.slack.files), words(ms))
	}
}

// A pass works on lists that it read before. A person who is blocked during
// a call for somebody else gets nothing more in that pass.
func TestABlockCountsInTheMiddleOfAPass(t *testing.T) {
	for _, method := range []string{"chat.postMessage", "chat.update", "views.publish", "files.getUploadURLExternal"} {
		t.Run(method, func(t *testing.T) {
			e := ready(t)
			old := []string{e.send(e.adaAgent, question(inbox.UrgencyNow)).ID, e.send(e.bobAgent, question(inbox.UrgencyNow)).ID}
			e.svc.Sync(e.ctx)
			e.home("U1")
			e.home("U2")
			e.advance(time.Second)
			for i, id := range old {
				e.patch(id, func(doc map[string]any) {
					doc["title"], doc["attachments"] = "A changed title", images(strings.Repeat(fmt.Sprint(i), 12))
				})
			}
			e.send(e.adaAgent, access(inbox.UrgencyNow))
			e.send(e.bobAgent, access(inbox.UrgencyNow))
			bobs := func() string { return words(e.slack.shown("D-U2")) + words(e.slack.homes["U2"]) }
			before, blocked := "", false
			e.slack.onCall = func(m string) {
				if m == method && !blocked { // it is a call for ada: her items are older
					blocked, before = true, bobs()
					if err := e.ids.SetStatus(e.ctx, e.bob.ID, identity.StatusBlocked, "left"); err != nil {
						t.Error(err)
					}
				}
			}
			e.svc.Sync(e.ctx)
			e.slack.onCall = nil
			if got := bobs(); !blocked || got != before || len(e.slack.files) != 1 {
				t.Fatalf("blocked %v, %d pictures\nbefore: %s\nafter: %s", blocked, len(e.slack.files), before, got)
			}
			if err := e.ids.SetStatus(e.ctx, e.bob.ID, identity.StatusActive, ""); err != nil {
				t.Fatal(err)
			}
			e.advance(maxWait)
			e.svc.Sync(e.ctx)
			if ms, home := e.slack.shown("D-U2"), words(e.slack.homes["U2"]); len(ms) != 3 || !strings.Contains(words(ms[1]), "A changed title") ||
				!strings.Contains(words(ms[2]), "Ship billing v2") || !strings.Contains(home, "A changed title") || len(e.slack.files) != 2 {
				t.Fatalf("%d messages, %d pictures: %s", len(ms), len(e.slack.files), bobs())
			}
		})
	}
}

// It takes time to collect what a press shows. A person who is blocked in
// that time sees nothing of it.
func TestABlockCountsWhileAnAnswerIsPrepared(t *testing.T) {
	e := ready(t)
	r := e.send(e.bobAgent, access(inbox.UrgencyNow))
	e.press("U2", actReview, r.ID)
	old := e.slack.window(t)
	e.warn(r.ID)
	status := func(s string) {
		if err := e.ids.SetStatus(e.ctx, e.bob.ID, s, "left"); err != nil {
			t.Error(err)
		}
	}
	e.svc.AgentName = func(context.Context, string) string { status(identity.StatusBlocked); return "An agent" }
	blocked := func(what, shown string) {
		t.Helper()
		if u, err := e.ids.GetUserByID(e.ctx, e.bob.ID); err != nil || u.Status != identity.StatusBlocked {
			t.Fatalf("%s: nobody was blocked: %v", what, err)
		}
		if strings.Contains(shown, "Ship billing v2") || strings.Contains(shown, "Deletes data") {
			t.Fatalf("%s: %s", what, shown)
		}
		status(identity.StatusActive)
	}
	blocked("the Home tab", e.home("U2"))
	windows := len(e.slack.windows)
	e.press("U2", actReview, r.ID)
	blocked("a window", words(e.slack.windows[windows:]))
	blocked("a changed window", words(e.submit("U2", old, map[string]any{"call:0:0": pick(pickAccept), "call:0:1": pick(pickAccept)})["view"]))
	if !e.get(r.ID).IsOpen() {
		t.Fatal("the window decided")
	}
}

// The items of a deleted agent belong to nobody. Their cards lose the
// buttons, and no picture follows.
func TestTheCardsOfADeletedAgentClose(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.patch(r.ID, func(doc map[string]any) { doc["attachments"] = images("aaaaaaaaaaaa") })
	e.slack.failNext("files.getUploadURLExternal", "internal_error")
	e.svc.Sync(e.ctx)
	if elements(e.newest("D-U1"))[actReview] == nil {
		t.Fatalf("no card: %s", words(e.newest("D-U1")))
	}
	if err := e.ids.DeleteAgent(e.ctx, e.ada.ID, e.adaAgent); err != nil {
		t.Fatal(err)
	}
	e.slack.failNext("chat.update", "internal_error") // the picture is due while the card is still there
	for range 2 {
		e.advance(maxWait)
		e.svc.Sync(e.ctx)
	}
	if c := e.newest("D-U1"); len(elements(c)) != 0 || !strings.Contains(words(c), "not in your Inbox") || len(e.slack.files) != 0 {
		t.Fatalf("%d pictures: %s", len(e.slack.files), words(c))
	}
}

// A digest drops the updates of a deleted agent, and keeps the others.
func TestADigestDropsTheUpdatesOfADeletedAgent(t *testing.T) {
	e := ready(t)
	_, second, err := e.ids.CreateAgentWithToken(e.ctx, e.ada.ID, "second-agent")
	if err != nil {
		t.Fatal(err)
	}
	one, two := e.send(e.adaAgent, update("Update 1")).ID, e.send(second.ID, update("Update 2")).ID
	e.svc.Deliver(e.ctx, inbox.Push{Reason: "digest", RequestIDs: []string{one, two}})
	e.svc.Sync(e.ctx)
	remove := func(agent string) {
		t.Helper()
		if err := e.ids.DeleteAgent(e.ctx, e.ada.ID, agent); err != nil {
			t.Fatal(err)
		}
		e.slack.failNext("chat.update", "internal_error")
		for range 2 {
			e.svc.Sync(e.ctx)
			e.advance(maxWait)
		}
	}
	remove(e.adaAgent)
	d := e.newest("D-U1")
	if got := words(d); strings.Contains(got, "Update 1") || !strings.Contains(got, "Update 2") || elements(d)[actReadAll]["value"] != two {
		t.Fatalf("the digest: %s", got)
	}
	calls := e.slack.count("chat.update")
	e.svc.Sync(e.ctx)
	if n := e.slack.count("chat.update") - calls; n != 0 {
		t.Fatalf("%d more updates of a digest that did not change", n)
	}
	remove(second.ID)
	if d := e.newest("D-U1"); len(elements(d)) != 0 || !strings.Contains(words(d), "not in your Inbox") {
		t.Fatalf("the empty digest: %s", words(d))
	}
}

func TestAnOldCardIsReplacedAlsoAfterTrouble(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.svc.Sync(e.ctx)
	e.advance(time.Second)
	e.svc.Deliver(e.ctx, inbox.Push{Reason: "reminder", RequestIDs: []string{r.ID}})
	e.slack.failNext("chat.update", "internal_error")
	e.svc.Sync(e.ctx)
	ms := e.slack.shown("D-U1")
	if len(ms) != 3 || elements(ms[1])[actReview] == nil || !strings.Contains(words(ms[2]), "Still waiting") {
		t.Fatalf("%d messages: %s", len(ms), words(ms))
	}
	e.advance(time.Minute)
	e.svc.Sync(e.ctx)
	ms = e.slack.shown("D-U1")
	if !strings.Contains(words(ms[1]), "further down") || len(elements(ms[1])) != 0 || elements(ms[2])[actReview] == nil {
		t.Fatalf("messages: %s", words(ms))
	}
}

// toolyard stores a picture in the background, so it can come after the card.
func TestALatePictureStillComes(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.svc.Sync(e.ctx)
	pass := func(d time.Duration) { e.advance(d); e.svc.Sync(e.ctx) }
	e.advance(time.Second)
	e.patch(r.ID, func(doc map[string]any) { doc["attachments"] = images("aaaaaaaaaaaa") })
	e.slack.failNext("files.getUploadURLExternal", "internal_error")
	e.svc.Sync(e.ctx)
	pass(time.Second)
	if n := e.slack.count("files.getUploadURLExternal"); n != 1 || len(e.slack.files) != 0 {
		t.Fatalf("%d tries, %d pictures", n, len(e.slack.files))
	}
	pass(time.Minute)
	if len(e.slack.files) != 1 || string(e.slack.files[0]) != "picture aaaaaaaaaaaa" {
		t.Fatalf("pictures: %q", e.slack.files)
	}

	// The second picture never works. The first one is not sent again.
	e.patch(r.ID, func(doc map[string]any) { doc["attachments"] = images("aaaaaaaaaaaa", "bbbbbbbbbbbb") })
	tries := e.slack.count("files.getUploadURLExternal")
	for range 2 * pictureTries {
		e.slack.failNext("files.getUploadURLExternal", "internal_error")
	}
	for range pictureTries + 3 {
		pass(maxWait)
	}
	if n := e.slack.count("files.getUploadURLExternal") - tries; n != pictureTries || len(e.slack.files) != 1 {
		t.Fatalf("%d tries, %d pictures", n, len(e.slack.files))
	}
}

// Each picture has its own tries: the trouble of one does not use up those
// of another.
func TestEachPictureHasItsOwnTries(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.patch(r.ID, func(doc map[string]any) { doc["attachments"] = images("aaaaaaaaaaaa") })
	failed := slices.Repeat([]string{"internal_error"}, pictureTries-1)
	e.slack.failNext("files.getUploadURLExternal", failed...)
	for range failed {
		e.svc.Sync(e.ctx)
		e.advance(maxWait)
	}
	// The first one works now. The second one, which joins, does not yet.
	e.patch(r.ID, func(doc map[string]any) { doc["attachments"] = images("aaaaaaaaaaaa", "bbbbbbbbbbbb") })
	e.slack.failNext("files.getUploadURLExternal", append([]string{""}, failed...)...)
	for range pictureTries + 1 {
		e.svc.Sync(e.ctx)
		e.advance(maxWait)
	}
	if len(e.slack.files) != 2 || string(e.slack.files[0]) != "picture aaaaaaaaaaaa" || string(e.slack.files[1]) != "picture bbbbbbbbbbbb" {
		t.Fatalf("pictures: %q", e.slack.files)
	}
}

func TestTurningOffEndsAPassInTheMiddle(t *testing.T) {
	e := ready(t)
	e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.send(e.adaAgent, question(inbox.UrgencyNow))
	posts := e.slack.count("chat.postMessage")
	e.slack.onCall = func(method string) {
		if method == "chat.postMessage" {
			if err := e.svc.SetEnabled(e.ctx, false); err != nil {
				t.Error(err)
			}
		}
	}
	e.svc.Sync(e.ctx)
	if n := e.slack.count("chat.postMessage") - posts; n != 1 {
		t.Fatalf("%d messages went out after an admin turned the channel off", n-1)
	}
	var waiting int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM inbox_slack_messages WHERE state = ? AND attempts = 0`, msgPending).Scan(&waiting); err != nil || waiting != 1 {
		t.Fatalf("%d messages wait: %v", waiting, err)
	}
	e.slack.onCall = nil
	if err := e.svc.SetEnabled(e.ctx, true); err != nil {
		t.Fatal(err)
	}
	e.svc.Sync(e.ctx)
	if n := e.slack.count("chat.postMessage") - posts; n != 2 {
		t.Fatalf("%d messages after the channel is on again", n)
	}

	// A picture goes to Slack in more than one call.
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.patch(r.ID, func(doc map[string]any) { doc["attachments"] = images("aaaaaaaaaaaa") })
	e.slack.onCall = func(method string) {
		if method == "files.getUploadURLExternal" {
			if err := e.svc.SetEnabled(e.ctx, false); err != nil {
				t.Error(err)
			}
		}
	}
	e.svc.Sync(e.ctx)
	if n := e.slack.count("files.getUploadURLExternal"); n != 1 || len(e.slack.files) != 0 {
		t.Fatalf("%d calls, %d pictures after an admin turned the channel off", n, len(e.slack.files))
	}
}

func TestTheAppIsStoredInOnePiece(t *testing.T) {
	e := newTestEnv(t)
	for _, table := range []string{"inbox_slack_messages", "inbox_slack_links"} {
		if _, err := e.db.Exec(`DROP TABLE ` + table); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.svc.Configure(e.ctx, "xoxb-1", "xapp-1-A1-1", nil); err == nil {
		t.Fatal("stored without the tables")
	}
	stored, err := settings.New(e.ctx, e.db)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []*settings.Service{e.settings, stored} {
		if s.GetBool(settings.SlackEnabled) || s.GetString(settings.SlackBotToken, "") != "" || s.GetString(settings.SlackTeamID, "") != "" {
			t.Fatal("a part of the app was stored")
		}
	}
}

func TestAnotherAppNeedsNewConnections(t *testing.T) {
	e := ready(t)
	e.configure() // the same app, for example with new tokens
	if st, _ := e.svc.Mine(e.ctx, e.ada); st.State != linkActive {
		t.Fatalf("the same app again: %+v", st)
	}
	e.slack.botUser = "UBOT2"
	e.configure()
	if st, _ := e.svc.Mine(e.ctx, e.ada); st.State != "" {
		t.Fatalf("another app: %+v", st)
	}
}

// Slack waits 3 seconds for the answer to a window. The time counts for
// everything that toolyard does, and the result comes later.
func TestASlowDecisionIsShownWhenItIsDone(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, access(inbox.UrgencyNow))
	e.press("U1", actReview, r.ID)
	w := e.slack.window(t)
	e.svc.SubmitBudget = 50 * time.Millisecond
	user := e.svc.User
	slow := func(values map[string]any) string {
		t.Helper()
		shown := make(chan struct{})
		e.svc.User = func(ctx context.Context, id string) (*identity.User, error) { <-shown; return user(ctx, id) }
		var acks []map[string]any
		e.submitTo("U1", w, values, func(answer map[string]any) {
			if acks = append(acks, answer); len(acks) == 1 {
				close(shown)
			}
		})
		if len(acks) != 1 || !strings.Contains(words(acks[0]["view"]), "This takes a few seconds") {
			t.Fatalf("answers: %v", acks)
		}
		return words(e.slack.window(t))
	}
	if got := slow(map[string]any{"call:0:0": pick(pickAccept)}); !strings.Contains(got, "Nothing is recorded: Accept or reject this call.") || !e.get(r.ID).IsOpen() {
		t.Fatalf("a window with a mistake: %s", got)
	}
	both := map[string]any{"call:0:0": pick(pickAccept), "call:0:1": pick(pickReject)}
	if got := slow(both); !strings.Contains(got, "Your decision is recorded") || e.get(r.ID).Status != inbox.StatusApproved {
		t.Fatalf("%s: %s", e.get(r.ID).Status, got)
	}

	// An admin turns the channel off while the decision is stored: the window
	// says where to look.
	r = e.send(e.adaAgent, access(inbox.UrgencyNow))
	e.press("U1", actReview, r.ID)
	w = e.slack.window(t)
	e.gate.before = func() {
		if err := e.svc.SetEnabled(e.ctx, false); err != nil {
			t.Error(err)
		}
	}
	if got := slow(both); !strings.Contains(got, "see whether your decision is recorded") || e.get(r.ID).Status != inbox.StatusApproved {
		t.Fatalf("%s: %s", e.get(r.ID).Status, got)
	}
}

func TestTheSamePressTwiceCountsOnce(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.svc.Sync(e.ctx)
	snooze := func(ts string) int64 {
		e.pressIn("T1", "U1", map[string]any{"action_id": actMore, "action_ts": ts, "selected_option": map[string]any{"value": "1h|" + r.ID}}, nil)
		return e.get(r.ID).SnoozedUntil
	}
	first := snooze("100.1")
	e.advance(5 * time.Minute)
	if got := snooze("100.1"); got != first {
		t.Fatalf("the reminder moved by %d ms", got-first)
	}
	if got := snooze("100.2"); got <= first {
		t.Fatal("a new press did nothing")
	}
}

func TestEveryDigestFollowsItsItems(t *testing.T) {
	e := ready(t)
	old, other := e.send(e.adaAgent, update("Update 1")), e.send(e.adaAgent, update("Update 2"))
	e.svc.Deliver(e.ctx, inbox.Push{Reason: "digest", RequestIDs: []string{old.ID}})
	e.svc.Sync(e.ctx)
	if elements(e.newest("D-U1"))[actReadAll] == nil {
		t.Fatalf("no digest: %s", words(e.newest("D-U1")))
	}
	ids, _ := json.Marshal([]string{other.ID})
	for i := range 130 {
		if _, err := e.db.Exec(`INSERT INTO inbox_slack_messages(id, user_id, kind, request_ids, reason, channel_id, ts, state, synced_at, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)`,
			fmt.Sprintf("sm_z%03d", i), e.ada.ID, kindDigest, string(ids), "digest", "D-U1", fmt.Sprintf("9.%d", i), msgSent, other.UpdatedAt, e.svc.now().UnixMilli()+1); err != nil {
			t.Fatal(err)
		}
	}
	e.advance(time.Second)
	if _, err := e.inbox.Decide(e.ctx, old.ID, inbox.Decision{Action: "read", Decider: actor.Decider{UserID: e.ada.ID, Name: "ada", Via: actor.ViaDashboard}}); err != nil {
		t.Fatal(err)
	}
	e.svc.Sync(e.ctx)
	if elements(e.newest("D-U1"))[actReadAll] != nil {
		t.Fatal("an old digest does not show that its update is read")
	}
}

// An item of toolyard itself acts when it is answered, so the person reads
// all of it first.
func TestAnItemOfToolyardIsReadBeforeItIsAnswered(t *testing.T) {
	e := ready(t)
	r, err := e.inbox.CreateSystemItem(e.ctx, inbox.SystemItem{Kind: "skillhub.review", Ref: "p1", UserID: e.ada.ID, Title: "Change a skill?", Summary: "An agent proposes a change.",
		Message: strings.Repeat("One line of the change.\n\n", 120) + "THE LAST LINE", Urgency: inbox.UrgencyNow, Questions: []inbox.QuestionSpec{{ID: "go", Type: inbox.QuestionYesNo, Prompt: "Publish it?"}}})
	if err != nil {
		t.Fatal(err)
	}
	e.inbox.Flush()
	e.svc.Sync(e.ctx)
	c := e.newest("D-U1")
	if !strings.Contains(words(c), "Change a skill?") || strings.Contains(words(c), "THE LAST LINE") || elements(c)[actOption+":0"] != nil {
		t.Fatalf("the card: %s", words(c))
	}
	e.press("U1", actOption+":0", r.ID)
	if !e.get(r.ID).IsOpen() {
		t.Fatal("one press decided it")
	}
	e.press("U1", actReview, r.ID)
	w := e.slack.window(t)
	if !strings.Contains(words(w), "THE LAST LINE") {
		t.Fatal("the window does not show the whole change")
	}
	if ans := e.submit("U1", w, map[string]any{"q:0": pick("yes")}); ans["response_action"] != "clear" || e.get(r.ID).Status != inbox.StatusAnswered {
		t.Fatalf("%s: %v", e.get(r.ID).Status, ans)
	}
}

// With every place taken, a window gets its answer at once, and the
// connection still stops. The answer is true for a window that Slack sends
// twice while its first copy is in progress.
func TestEveryPlaceIsBusy(t *testing.T) {
	e := ready(t)
	r := e.send(e.adaAgent, question(inbox.UrgencyNow))
	e.press("U1", actReview, r.ID)
	w := e.slack.window(t)
	opened := e.slack.count("views.open")
	user, free, busy := e.svc.User, make(chan struct{}), make(chan struct{}, 2*socketWork)
	e.svc.User = func(ctx context.Context, id string) (*identity.User, error) {
		busy <- struct{}{}
		<-free
		return user(ctx, id)
	}
	ctx, stop := context.WithCancel(e.ctx)
	defer stop()
	done := make(chan struct{})
	go func() { e.svc.RunSocket(ctx); close(done) }()
	wait := func(c <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(15 * time.Second):
			t.Fatal(what)
		}
	}
	var conn *websocket.Conn
	select {
	case conn = <-e.slack.conns:
	case <-time.After(15 * time.Second):
		t.Fatal("no connection to Slack")
	}
	send := func(id string, payload map[string]any) {
		t.Helper()
		payload["team"], payload["user"], payload["trigger_id"] = map[string]any{"id": "T1"}, map[string]any{"id": "U1", "team_id": "T1"}, "tr"
		b, _ := json.Marshal(map[string]any{"envelope_id": id, "type": "interactive", "payload": payload})
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	press := func(id string) {
		send(id, map[string]any{"type": "block_actions", "actions": []any{map[string]any{"action_id": actReview, "value": r.ID}}})
	}
	window := func(id string) {
		send(id, map[string]any{"type": "view_submission", "view": map[string]any{"id": "V1", "callback_id": w["callback_id"], "private_metadata": w["private_metadata"],
			"state": map[string]any{"values": map[string]any{"q:0": map[string]any{actValue: pick("yes")}}}}})
	}
	for i := range socketWork - 1 {
		press(fmt.Sprint(i))
	}
	window("the first copy")
	for range socketWork {
		wait(busy, "a press did not start")
	}
	press("one more")
	window("window")
	for {
		ack := e.slack.receive(t)
		if ack["envelope_id"] == "one more" {
			t.Fatal("a press that nobody handles was acknowledged")
		}
		if ack["envelope_id"] != "window" {
			continue
		}
		p, _ := ack["payload"].(map[string]any)
		v, _ := p["view"].(map[string]any)
		if err := checkView(v); err != nil || p["response_action"] != "push" || !strings.Contains(words(v), "never counts twice") || strings.Contains(words(v), "recorded") {
			t.Fatalf("the answer to a window: %v %v", err, ack)
		}
		break
	}
	if !e.get(r.ID).IsOpen() {
		t.Fatal("the window was handled")
	}
	stop()
	wait(done, "the connection does not stop while every place is busy")
	// The presses go on, and the shutdown waits for them.
	if n := e.svc.work.Len(); n != socketWork {
		t.Fatalf("%d presses in progress", n)
	}
	close(free)
	wctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()
	e.svc.Wait(wctx)
	if n := e.svc.work.Len(); n != 0 {
		t.Fatalf("%d presses are left", n)
	}
	if n := e.slack.count("views.open") - opened; n != socketWork-1 {
		t.Fatalf("%d windows opened", n)
	}
	if got := e.get(r.ID); got.Status != inbox.StatusAnswered {
		t.Fatalf("the first copy of the window: %s", got.Status)
	}
}
