package inboxslack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/settings"
)

const (
	// Slack closes a window with an error when its submission is not
	// answered within 3 seconds.
	submitBudget  = 2300 * time.Millisecond
	decideTimeout = 90 * time.Second
)

// interaction is what Slack sends for a press or a submitted window.
type interaction struct {
	Type string `json:"type"` // block_actions | view_submission
	Team struct {
		ID string `json:"id"`
	} `json:"team"`
	User struct {
		ID     string `json:"id"`
		TeamID string `json:"team_id"`
	} `json:"user"`
	TriggerID string `json:"trigger_id"`
	Container struct {
		MessageTS string `json:"message_ts"`
		ChannelID string `json:"channel_id"`
	} `json:"container"`
	View *struct {
		ID              string `json:"id"`
		Hash            string `json:"hash"`
		CallbackID      string `json:"callback_id"`
		PrivateMetadata string `json:"private_metadata"`
		State           struct {
			Values fields `json:"values"`
		} `json:"state"`
	} `json:"view"`
	Actions []pressedAction `json:"actions"`
}

type pressedAction struct {
	ActionID       string `json:"action_id"`
	Value          string `json:"value"`
	SelectedOption *struct {
		Value string `json:"value"`
	} `json:"selected_option"`
}

func (in *interaction) teamID() string { return first(in.Team.ID, in.User.TeamID) }

func (in *interaction) meta() (m meta, err error) {
	if in.View == nil {
		return m, errors.New("no window")
	}
	err = json.Unmarshal([]byte(in.View.PrivateMetadata), &m)
	return m, err
}

// ---- presses ----

// pressed handles the buttons and menus.
func (s *Service) pressed(ctx context.Context, c *config, in *interaction) {
	for _, a := range in.Actions {
		if err := s.press(ctx, c, in, a); err != nil {
			s.log.Warn("a press was not handled", "action", a.ActionID, "err", err)
		}
	}
}

func (s *Service) press(ctx context.Context, c *config, in *interaction, a pressedAction) error {
	say := func(title, text, url string) error {
		return c.openView(ctx, in.TriggerID, notice(title, text, url))
	}
	name, arg, _ := strings.Cut(a.ActionID, ":")
	switch name {
	case actOpen, actValue:
		return nil
	case actLinkYes, actLinkNo:
		return s.answerConnect(ctx, c, in, a)
	}
	p, err := s.person(ctx, in.teamID(), in.User.ID)
	if err != nil {
		return say("Toolyard", explain(err), "")
	}
	switch name {
	case actAcceptAll, actRejectAll:
		return s.pickAll(ctx, c, in, p, name)
	case actReadAll:
		return s.readAll(ctx, p, a.Value)
	}
	id, minutes := a.Value, 0
	if name == actMore {
		if a.SelectedOption == nil {
			return nil
		}
		var when string
		when, id, _ = strings.Cut(a.SelectedOption.Value, "|")
		minutes = snoozeMinutes(when, s.now().In(s.loc()))
	}
	r, err := s.request(ctx, p, id)
	if err != nil {
		return say("Toolyard", explain(err), "")
	}
	it := s.item(ctx, r)
	if !r.IsOpen() {
		s.Nudge()
		return say("Nothing to do", closedText(r), it.URL)
	}
	switch name {
	case actReview:
		return s.openReview(ctx, c, in, it)
	case actDeny, actReturn:
		m := newMeta(r)
		if m.Action = "deny"; name == actReturn {
			m.Action = "return"
		}
		return c.openView(ctx, in.TriggerID, noteWindow(it, m))
	}
	var d inbox.Decision
	switch name {
	case actRead:
		d = inbox.Decision{Action: "read"}
	case actMore:
		d = inbox.Decision{Action: "snooze", SnoozeMinutes: minutes}
	case actOption:
		opts := oneTap(r)
		n, err := strconv.Atoi(arg)
		if err != nil || n < 0 || n >= len(opts) {
			return say("Toolyard", "This question changed. Open it to answer.", it.URL)
		}
		// The same press delivered twice answers once.
		d = inbox.Decision{Action: "answer", RequestRevision: r.Revision, SubmissionID: fmt.Sprintf("slack:%s:%s:%d", in.Container.ChannelID, in.Container.MessageTS, n)}
		opts[n].answer(&d)
	default:
		return fmt.Errorf("unknown action %q", a.ActionID)
	}
	if _, err := s.decide(ctx, p, id, d); err != nil {
		return say("Not done", explain(err), it.URL)
	}
	return nil
}

func newMeta(r *inbox.Request) meta {
	return meta{ID: r.ID, Revision: r.Revision, Submission: "slack_" + uuid.NewString(), Seen: seen(r)}
}

const tooLarge = "This request is too large for a Slack window. Read and decide it on the Toolyard page."

// openReview opens the window of an item. An item that Slack cannot show in
// full is not decided in Slack.
func (s *Service) openReview(ctx context.Context, c *config, in *interaction, it item) error {
	m := newMeta(it.R)
	for _, simple := range []bool{false, true} {
		it.Simple = simple
		v, err := reviewWindow(it, m, "")
		if err != nil {
			break
		}
		if err = c.openView(ctx, in.TriggerID, v); !tooMuch(err) {
			return err
		}
		s.log.Warn("Slack refused a window", "request", it.R.ID, "simple", simple, "err", err)
	}
	return c.openView(ctx, in.TriggerID, notice("Open in Toolyard", tooLarge, it.URL))
}

// pickAll fills in the same choice for every call of an open window. The
// person still submits the window.
func (s *Service) pickAll(ctx context.Context, c *config, in *interaction, p *person, name string) error {
	m, err := in.meta()
	if err != nil {
		return err
	}
	r, err := s.request(ctx, p, m.ID)
	if err != nil {
		return err
	}
	if !r.IsOpen() {
		return c.updateView(ctx, in.View.ID, in.View.Hash, notice("Nothing to do", closedText(r), s.item(ctx, r).URL))
	}
	if m.All = pickAccept; name == actRejectAll {
		m.All = pickReject
	}
	warning := ""
	if now := seen(r); now != m.Seen {
		m.All, m.Seen, warning = "", now, changedWarning
	}
	m.Gen++
	v, err := reviewWindow(s.item(ctx, r), m, warning)
	if err != nil {
		return err
	}
	return c.updateView(ctx, in.View.ID, in.View.Hash, v)
}

const changedWarning = "Toolyard changed a warning or a value of this request after you opened it. Read it again, then decide."

func (s *Service) readAll(ctx context.Context, p *person, messageID string) error {
	ms, err := s.messages(ctx, `WHERE m.id = ? AND m.user_id = ?`, messageID, p.ID)
	if err != nil {
		return err
	}
	for _, m := range ms {
		for _, id := range m.RequestIDs {
			if _, err := s.decide(ctx, p, id, inbox.Decision{Action: "read"}); err != nil && !errors.Is(err, inbox.ErrNotPending) &&
				!errors.Is(err, errNotYours) && !errors.Is(err, inbox.ErrExpired) {
				return err
			}
		}
	}
	return nil
}

// answerConnect handles the two buttons of the Connect message.
func (s *Service) answerConnect(ctx context.Context, c *config, in *interaction, a pressedAction) error {
	replace := func(text string) error {
		return c.updateMessage(ctx, in.Container.ChannelID, in.Container.MessageTS, message{Text: "Connect to toolyard", Blocks: []block{section(text)}})
	}
	if _, err := s.config(); err != nil {
		return err
	}
	if a.ActionID == actLinkNo {
		if err := s.refuseLink(ctx, in.teamID(), in.User.ID, a.Value); err != nil {
			return err
		}
		return replace("This Slack account was not connected to toolyard.")
	}
	l, err := s.confirmLink(ctx, in.teamID(), in.User.ID, a.Value)
	if errors.Is(err, errAccountTaken) {
		return replace(sentence(err.Error()))
	}
	if err != nil {
		return err
	}
	if l == nil {
		if have, err := s.linkBy(ctx, in.teamID(), in.User.ID); err == nil && have != nil {
			return nil // the same press again
		}
		return replace("This Connect button is no longer valid. Start again in the toolyard settings.")
	}
	u, err := s.active(ctx, l.UserID)
	if err != nil {
		return err
	}
	s.linkChanged(ctx, u, "connect", l)
	n, err := s.queueOpen(ctx, l.UserID)
	if err != nil {
		s.log.Warn("queue the open items", "err", err)
	}
	s.Nudge()
	text := "✅ *Connected to toolyard as " + esc(flat(u.Label())) + "*.\nYour Inbox items come here now. The Home tab of this app lists everything that is open."
	switch {
	case n > catchUp:
		text += fmt.Sprintf("\n%d items wait for you. The newest %d follow.", n, catchUp)
	case n > 0:
		text += "\n" + plural(n, "item waits", "items wait") + " for you, below."
	}
	return replace(text)
}

// snoozeMinutes is how long "in 1 hour", "tonight" and "tomorrow" are, as on
// the Inbox page.
func snoozeMinutes(when string, now time.Time) int {
	until := func(days, h, m int) int {
		t := time.Date(now.Year(), now.Month(), now.Day()+days, h, m, 0, 0, now.Location())
		if !t.After(now) {
			t = t.AddDate(0, 0, 1)
		}
		return max(1, int(t.Sub(now).Round(time.Minute)/time.Minute))
	}
	switch when {
	case "tonight":
		return until(0, 21, 0)
	case "tomorrow":
		return until(1, 9, 30)
	}
	return 60
}

// ---- submitted windows ----

func respondErrors(problems map[string]string) map[string]any {
	return map[string]any{"response_action": "errors", "errors": problems}
}

func respondView(action string, v view) map[string]any {
	return map[string]any{"response_action": action, "view": v}
}

// submitted handles the Submit button of a window and returns the answer for
// Slack. It answers in time, also when the decision takes longer.
func (s *Service) submitted(ctx context.Context, c *config, in *interaction) map[string]any {
	stop := func(err error) map[string]any {
		return respondView("update", notice("Toolyard", explain(err), ""))
	}
	p, err := s.person(ctx, in.teamID(), in.User.ID)
	if err != nil {
		return stop(err)
	}
	m, err := in.meta()
	if err != nil {
		return stop(err)
	}
	r, err := s.request(ctx, p, m.ID)
	if err != nil {
		return stop(err)
	}
	it := s.item(ctx, r)
	var d inbox.Decision
	switch in.View.CallbackID {
	case viewNote:
		d = inbox.Decision{Action: m.Action, Note: in.View.State.Values.text(fieldNote), RequestRevision: m.Revision, SubmissionID: m.Submission}
	case viewReview:
		if now := seen(r); r.IsOpen() && now != m.Seen {
			m.All, m.Seen, m.Gen = "", now, m.Gen+1
			if v, err := reviewWindow(it, m, changedWarning); err == nil {
				return respondView("update", v)
			}
			return respondView("update", notice("Open in Toolyard", tooLarge, it.URL))
		}
		var problems map[string]string
		if d, problems = decisionFrom(r, m, in.View.State.Values, s.loc()); len(problems) > 0 {
			return respondErrors(problems)
		}
	default:
		return stop(fmt.Errorf("unknown window %q", in.View.CallbackID))
	}

	result := make(chan error, 1)
	go func() {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), decideTimeout)
		defer cancel()
		_, err := s.decide(dctx, p, r.ID, d)
		result <- err
	}()
	select {
	case err := <-result:
		if err == nil {
			return map[string]any{"response_action": "clear"}
		}
		action := "push" // the filled-in window stays below the notice
		if decided(err) {
			action = "update"
		}
		return respondView(action, s.refusal(it, err))
	case <-time.After(submitBudget):
	}
	go func() {
		err := <-result
		v := notice("Done", "Your decision is recorded.", it.URL)
		if err != nil {
			v = s.refusal(it, err)
		}
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
		defer cancel()
		if err := c.updateView(uctx, in.View.ID, "", v); err != nil {
			s.log.Warn("the window was not updated", "err", err)
		}
	}()
	return respondView("update", notice("Working", "Toolyard records your decision. This takes a few seconds.", ""))
}

// decided reports whether err says that the item needs nobody any more.
func decided(err error) bool {
	return errors.Is(err, inbox.ErrNotPending) || errors.Is(err, inbox.ErrExpired) || errors.Is(err, inbox.ErrNotFound) || errors.Is(err, errNotYours)
}

func (s *Service) refusal(it item, err error) view {
	title := "Not done"
	if errors.Is(err, inbox.ErrPasskeyRequired) {
		title = "Passkey needed"
	}
	return notice(title, explain(err), it.URL)
}

func closedText(r *inbox.Request) string {
	word, _ := outcome(r)
	return word + who(r) + ". Nothing is left to do."
}

// explain says in plain words why something was not done.
func explain(err error) string {
	switch {
	case errors.Is(err, errOff):
		return "An admin turned Slack off in toolyard. Decide this on the Toolyard page."
	case errors.Is(err, errNotConnected):
		return "This Slack account is not connected to toolyard. Open your toolyard settings and connect it."
	case errors.Is(err, inbox.ErrPasskeyRequired):
		return "You accepted a high-risk call, and toolyard asks for your passkey for that. Slack cannot ask for a passkey. " +
			"Decide this request on the Toolyard page, or allow high-risk calls from Slack in your toolyard settings."
	case errors.Is(err, inbox.ErrNotPending):
		return "This request was already decided."
	case errors.Is(err, inbox.ErrExpired):
		return "This request expired. The agent must ask again."
	case errors.Is(err, inbox.ErrConflict):
		return "This request changed after you opened it. Close this window and open the request again."
	}
	return sentence(err.Error())
}

func sentence(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	s = string(unicode.ToUpper(r)) + s[n:]
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return clip(s, 1000)
}

// ---- the Home tab ----

type homeEvent struct {
	Type string `json:"type"`
	User string `json:"user"`
	Tab  string `json:"tab"`
}

func (s *Service) homeOpened(ctx context.Context, c *config, teamID string, ev homeEvent) error {
	if ev.Tab != "home" {
		return nil
	}
	p, err := s.person(ctx, teamID, ev.User)
	if errors.Is(err, errNotConnected) {
		bs := []block{header("Connect your toolyard account"),
			section("Open the Inbox in toolyard and choose *Connect Slack*. Then your Inbox items come here.")}
		if page := s.page(""); page != "" {
			bs = append(bs, block{"type": "actions", "elements": []map[string]any{linkButton("Open the Inbox in Toolyard", page)}})
		}
		return c.publishHome(ctx, ev.User, bs)
	}
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE inbox_slack_links SET home_seen_at = ? WHERE user_id = ?`, s.now().UnixMilli(), p.ID); err != nil {
		return err
	}
	sig, err := s.openSignature(ctx, p.ID)
	if err != nil {
		return err
	}
	return s.showHome(ctx, c, p.link, sig)
}

// handle works on one envelope from Slack. The answer goes back with the
// acknowledgement; only a submitted window has one.
func (s *Service) handle(ctx context.Context, c *config, kind string, payload json.RawMessage, ack func(answer map[string]any)) {
	switch kind {
	case "interactive":
		var in interaction
		if err := json.Unmarshal(payload, &in); err != nil {
			ack(nil)
			return
		}
		if in.teamID() != s.Settings.GetString(settings.SlackTeamID, "") {
			ack(nil)
			return
		}
		if in.Type == "view_submission" && in.View != nil {
			ack(s.submitted(ctx, c, &in))
			return
		}
		ack(nil)
		if in.Type == "block_actions" {
			s.pressed(ctx, c, &in)
		}
	case "events_api":
		ack(nil)
		var ev struct {
			TeamID string    `json:"team_id"`
			Event  homeEvent `json:"event"`
		}
		if json.Unmarshal(payload, &ev) == nil && ev.Event.Type == "app_home_opened" {
			if err := s.homeOpened(ctx, c, ev.TeamID, ev.Event); err != nil {
				s.log.Warn("the Home tab was not shown", "err", err)
			}
		}
	default:
		ack(nil)
	}
}
