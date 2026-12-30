package inboxslack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/tusharbhardwaj/toolyard/internal/goroutines"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/settings"
)

const (
	// Slack closes a window with an error when its submission is not
	// answered within 3 seconds.
	submitBudget  = 2300 * time.Millisecond
	decideTimeout = 90 * time.Second
	// settle is how long Slack has to show "Working" before the result
	// replaces it.
	settle = time.Second
	// repeatFor is how long the same press counts as a repeat.
	repeatFor = 10 * time.Minute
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
	ActionTS       string `json:"action_ts"`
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
		if s.pressedBefore(in, a) {
			continue
		}
		if err := s.press(ctx, c, in, a); err != nil {
			s.log.Warn("a press was not handled", "action", a.ActionID, "err", err)
		}
	}
}

// pressedBefore reports whether this press was handled already. Slack can
// deliver one press twice, and "remind me in 1 hour" must not start again.
func (s *Service) pressedBefore(in *interaction, a pressedAction) bool {
	if a.ActionTS == "" {
		return false
	}
	key := strings.Join([]string{in.teamID(), in.User.ID, a.ActionID, a.ActionTS}, "|")
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, at := range s.done {
		if now.Sub(at) > repeatFor {
			delete(s.done, k)
		}
	}
	if _, repeat := s.done[key]; repeat {
		return true
	}
	s.done[key] = now
	return false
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
	case actLinkOff:
		return s.answerWelcome(ctx, c, in, a.Value, say)
	}
	p, err := s.person(ctx, in.teamID(), in.User.ID)
	if err != nil {
		return say("Toolyard", explain(err), "")
	}
	c = s.to(ctx, c, p.ID, p.link.ChannelID)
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
	case actDeny:
		return c.openView(ctx, in.TriggerID, noteWindow(it, newMeta(r)))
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
		return c.openView(ctx, in.TriggerID, s.refusal(ctx, p, it, err))
	}
	return nil
}

func newMeta(r *inbox.Request) meta {
	return meta{ID: r.ID, Revision: r.Revision, Submission: "slack_" + uuid.NewString(), Seen: seen(r)}
}

const tooLarge = "A Slack window cannot show all of this request. Read and decide it on the Toolyard page."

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

// readAll marks the updates as read that the button of a digest names.
func (s *Service) readAll(ctx context.Context, p *person, ids string) error {
	for _, id := range strings.Split(ids, ",") {
		if _, err := s.decide(ctx, p, id, inbox.Decision{Action: "read"}); err != nil && !errors.Is(err, inbox.ErrNotPending) &&
			!errors.Is(err, errNotYours) && !errors.Is(err, inbox.ErrExpired) {
			return err
		}
	}
	return nil
}

// answerConnect handles the two buttons of the Connect message.
func (s *Service) answerConnect(ctx context.Context, c *config, in *interaction, a pressedAction) error {
	replace := func(text string) error {
		return c.updateMessage(ctx, in.Container.ChannelID, in.Container.MessageTS, message{Text: "Connect to toolyard", Blocks: []block{section(text)}})
	}
	_, off := s.config()
	nonce, userID, expires, email := readLinkValue(a.Value)
	if a.ActionID == actLinkNo {
		// The question can be older than their connection: this no is newer.
		_, counts, err := s.sayNo(ctx, in, userID)
		if err != nil {
			return err
		}
		if off != nil {
			return off // the no counts, and nothing is sent while the channel is off
		}
		if !counts {
			return replace(outOfDate)
		}
		return replace("This Slack account is not connected to toolyard.")
	}
	if off != nil {
		return off
	}
	// A button of the first version names nobody (readLinkValue): its link
	// says when it ends.
	if userID != "" && expires <= s.now().UnixMilli() {
		nonce = ""
	}
	l, err := s.confirmLink(ctx, c, in.teamID(), in.User.ID, nonce, email)
	if errors.Is(err, errAccountTaken) {
		return replace(sentence(err.Error()))
	}
	if err != nil {
		return err
	}
	if l == nil {
		if have, err := s.linkBy(ctx, in.teamID(), in.User.ID); err == nil && have != nil && (userID == "" || have.UserID == userID) {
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
	text := "✅ *Connected to toolyard as " + esc(flat(u.Label())) + "*.\nYour Inbox items come here now. The Home tab of this app lists what is open."
	switch {
	case n > catchUp:
		text += fmt.Sprintf("\n%d items wait for you. The newest %d follow.", n, catchUp)
	case n > 0:
		text += "\n" + plural(n, "item waits", "items wait") + " for you, below."
	}
	return replace(text)
}

const outOfDate = "This message is out of date. The Toolyard page shows whether this Slack account is connected."

// sayNo ends the connection of the Slack account that pressed a button with
// the person userID whom its message names, or stops what would come. A button
// of the first version names nobody: its no is about the Slack account that
// pressed it, whoever has it here. It returns what forget returns.
func (s *Service) sayNo(ctx context.Context, in *interaction, userID string) (gone []*link, counts bool, err error) {
	where, args := `team_id = ? AND slack_user_id = ?`, []any{in.teamID(), in.User.ID}
	if userID != "" {
		where, args = where+` AND user_id = ?`, append(args, userID)
	}
	gone, counts, err = s.forget(ctx, userID, where, args...)
	if err != nil {
		return nil, false, err
	}
	for _, l := range gone {
		if l.State != linkActive {
			continue
		}
		u, err := s.User(ctx, l.UserID)
		if err != nil {
			return nil, false, err
		}
		s.linkChanged(ctx, u, "disconnect", l)
	}
	return gone, counts, nil
}

// answerWelcome handles the Disconnect button of the message that says that
// toolyard connected this account to the person userID. It can come before the
// link is active, or when none is left: then it stops what would come. When the
// account belongs to somebody else now, theirs stays. Only the person of a
// direct message can press its buttons.
func (s *Service) answerWelcome(ctx context.Context, c *config, in *interaction, userID string, say func(title, text, url string) error) error {
	gone, counts, err := s.sayNo(ctx, in, userID)
	if err != nil {
		return say("Toolyard", explain(err), "")
	}
	if len(gone) == 0 {
		text := "The toolyard account that this message names is not connected with this Slack account."
		if counts {
			text += " toolyard does not connect it by itself."
		}
		return say("Toolyard", text, "")
	}
	if _, err := s.config(); err != nil {
		return nil // nothing is sent while the channel is off
	}
	_, err = c.postMessage(ctx, gone[0].ChannelID, "", goodbye)
	return err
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

// submitted handles the Submit button of a window. Slack waits only a short
// time, counted from received: when the work takes longer, the window says
// so, and the result replaces that text.
func (s *Service) submitted(ctx context.Context, c *config, in *interaction, received time.Time, ack func(answer map[string]any)) {
	result := make(chan map[string]any, 1)
	goroutines.Go("inbox-slack-submit", func() {
		answer := respondView("update", notice("Toolyard", "Something went wrong. Open the request again to see whether your decision is recorded.", ""))
		defer func() { result <- answer }() // also after a panic
		sctx, cancel := context.WithTimeout(ctx, decideTimeout)
		defer cancel()
		answer = s.submit(sctx, in)
	})
	select {
	case answer := <-result:
		ack(answer)
		return
	case <-time.After(time.Until(received.Add(s.SubmitBudget))):
	}
	ack(respondView("update", notice("Working", "Toolyard records your decision. This takes a few seconds.", "")))
	shown := time.Now()
	v := late(<-result)
	time.Sleep(time.Until(shown.Add(settle)))
	// Blocked or turned off meanwhile: the window does not stay on "Working",
	// and shows nothing of the Inbox.
	if _, err := s.person(ctx, in.teamID(), in.User.ID); err != nil {
		v = notice("Toolyard", "Open the request on the Toolyard page to see whether your decision is recorded.", "")
	}
	if err := c.updateView(ctx, in.View.ID, "", v); err != nil {
		s.log.Warn("the window was not updated", "err", err)
	}
}

// late is the window for an answer that came after the "Working" window
// replaced the fields.
func late(answer map[string]any) view {
	if v, ok := answer["view"].(view); ok {
		return v
	}
	if problems, ok := answer["errors"].(map[string]string); ok {
		var lines []string
		for _, id := range slices.Sorted(maps.Keys(problems)) {
			if line := strings.TrimSuffix(problems[id], "."); !slices.Contains(lines, line) {
				lines = append(lines, line)
			}
		}
		return notice("Not done", clip("Nothing is recorded: "+strings.Join(lines, "; ")+". Open the request again and send it once more.", 2000), "")
	}
	return notice("Done", "Your decision is recorded.", "")
}

// submit decides on a submitted window and returns the answer for Slack.
func (s *Service) submit(ctx context.Context, in *interaction) map[string]any {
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
		d = inbox.Decision{Action: "deny", Note: in.View.State.Values.text(fieldNote), RequestRevision: m.Revision, SubmissionID: m.Submission}
	case viewReview:
		if r.IsOpen() && seen(r) != m.Seen {
			return s.readAgain(ctx, in, it, m)
		}
		var problems map[string]string
		if d, problems = decisionFrom(r, m, in.View.State.Values, s.loc()); len(problems) > 0 {
			return respondErrors(problems)
		}
		// Checked once more where the decision is stored: a warning can
		// arrive in between.
		d.Check = func(now *inbox.Request) error {
			if seen(now) != m.Seen {
				return errChanged
			}
			return nil
		}
	default:
		return stop(fmt.Errorf("unknown window %q", in.View.CallbackID))
	}

	_, err = s.decide(ctx, p, r.ID, d)
	if errors.Is(err, errChanged) {
		if r, err = s.request(ctx, p, m.ID); err != nil {
			return stop(err)
		}
		return s.readAgain(ctx, in, s.item(ctx, r), m)
	}
	if err == nil {
		return map[string]any{"response_action": "clear"}
	}
	action := "push" // the filled-in window stays below the notice
	if decided(err) {
		action = "update"
	}
	return respondView(action, s.refusal(ctx, p, it, err))
}

var errChanged = errors.New("this request changed after the window opened")

// readAgain shows a request again that changed after its window opened. The
// person decides on what the new window shows.
func (s *Service) readAgain(ctx context.Context, in *interaction, it item, m meta) map[string]any {
	m.All, m.Seen, m.Gen = "", seen(it.R), m.Gen+1
	v, err := reviewWindow(it, m, changedWarning)
	if err != nil {
		v = notice("Open in Toolyard", tooLarge, it.URL)
	}
	// Somebody who was blocked meanwhile does not see what is new.
	if _, err := s.person(ctx, in.teamID(), in.User.ID); err != nil {
		v = notice("Toolyard", explain(err), "")
	}
	return respondView("update", v)
}

// decided reports whether err says that the item needs nobody any more.
func decided(err error) bool {
	return errors.Is(err, inbox.ErrNotPending) || errors.Is(err, inbox.ErrExpired) || errors.Is(err, inbox.ErrNotFound) || errors.Is(err, errNotYours)
}

// refusal says why a decision was not recorded. Slack can send one window
// twice: the second copy finds the item closed, and shows its outcome.
func (s *Service) refusal(ctx context.Context, p *person, it item, err error) view {
	if errors.Is(err, inbox.ErrNotPending) {
		if r, rerr := s.request(ctx, p, it.R.ID); rerr == nil && !r.IsOpen() {
			return notice("Nothing to do", closedText(r), it.URL)
		}
	}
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
	case errors.Is(err, context.DeadlineExceeded):
		return "This took too long. Open the request again to see whether your decision is recorded."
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
	return s.showHome(ctx, s.to(ctx, c, p.ID, p.link.ChannelID), p.link, sig)
}

// handle works on one envelope from Slack, which arrived at received. The
// answer goes back with the acknowledgement; only a submitted window has one.
func (s *Service) handle(ctx context.Context, c *config, kind string, payload json.RawMessage, received time.Time, ack func(answer map[string]any)) {
	defer s.work.Add("Slack " + kind)()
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
			s.submitted(ctx, c, &in, received, ack)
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
