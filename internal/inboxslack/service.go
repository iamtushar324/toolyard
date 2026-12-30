// Package inboxslack is the Inbox in Slack: each person who connects their
// Slack account gets their own Inbox items as direct messages, and decides
// them there. The Inbox stays the only place a decision is made: every
// button and window here ends in inbox.Service.Decide, with the same checks,
// record and callbacks as a decision on the page.
//
// How it runs:
//
//   - An admin stores the tokens of one private Slack app (Configure). The
//     gateway keeps one Socket Mode connection to Slack (RunSocket, one
//     replica at a time), so Slack needs no address to reach it.
//   - A person connects their own account (Connect): Slack finds it by the
//     email of their toolyard account, and they confirm with a button in
//     Slack. Or toolyard connects the members by itself, when an admin turned
//     that on (auto.go). One Slack account decides for one person.
//   - The Inbox's attention rules decide when an item is worth a
//     notification (inbox/attention.go). Deliver turns each notification into
//     a row per message; RunSync sends the rows, and keeps every card equal
//     to its item, wherever it was decided.
//   - A click is checked again each time: the link is active, the person is
//     active, and the item is theirs.
package inboxslack

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/actor"
	"github.com/tusharbhardwaj/toolyard/internal/goroutines"
	"github.com/tusharbhardwaj/toolyard/internal/identity"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/logx"
	"github.com/tusharbhardwaj/toolyard/internal/sealbox"
	"github.com/tusharbhardwaj/toolyard/internal/settings"
	"github.com/tusharbhardwaj/toolyard/internal/store"
)

const (
	botTokenAAD = "toolyard.inbox.slack.v1|bot_token"
	appTokenAAD = "toolyard.inbox.slack.v1|app_token"

	connectTTL = 24 * time.Hour
)

// Scopes are the bot scopes the app needs (see Manifest). im:history is for
// findMessage: the app reads its own direct messages only.
var Scopes = []string{"chat:write", "files:write", "im:history", "im:write", "users:read", "users:read.email"}

// Options build a Service.
type Options struct {
	DB       *store.DB
	Settings *settings.Service
	Cipher   *sealbox.Cipher // seals the tokens (secrets.key)
	Inbox    *inbox.Service
	// PublicURL is the dashboard's origin, for the links to an item.
	PublicURL string
	AgentName func(ctx context.Context, id string) string
	User      func(ctx context.Context, id string) (*identity.User, error)
	// Location is the Inbox's time zone (inbox_timezone).
	Location func() *time.Location
	// Picture opens a stored picture of an item.
	Picture func(ctx context.Context, sha string) (io.ReadCloser, string, error)
	// HasPasskey reports whether the person registered a passkey.
	HasPasskey func(ctx context.Context, userID string) (bool, error)
	// Decided records a decision in the audit log, as the page does. by made
	// it: a snoozed item stays open, so r does not name them.
	Decided func(ctx context.Context, r *inbox.Request, by actor.Decider, action, note string)
	// LinkChanged records a connected or disconnected account.
	LinkChanged func(ctx context.Context, u *identity.User, event, account string)

	// Test seams.
	APIBase string
	HTTP    *http.Client
	Now     func() time.Time
	// SubmitBudget is how long a submitted window may take before the
	// person sees that toolyard still works on it.
	SubmitBudget time.Duration
}

// Service is the Slack channel of the Inbox.
type Service struct {
	Options
	db    *store.DB
	inbox *inbox.Service
	log   interface {
		Warn(msg string, args ...any)
		Info(msg string, args ...any)
	}
	wake chan struct{}
	work goroutines.Tracker // presses and submitted windows in progress

	mu     sync.Mutex
	socket socketState
	pause  time.Time            // Slack asked for no calls before this
	looked time.Time            // when queueMissed and connectPeople last ran
	done   map[string]time.Time // presses already handled (pressedBefore)
	homeAt map[string]time.Time // by user: no try to update the Home tab before
	autoAt map[string]time.Time // by user: no try to connect them before
}

// New builds the service. RunSocket and RunSync do its work.
func New(o Options) *Service {
	if o.APIBase == "" {
		o.APIBase = defaultAPIBase
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Location == nil {
		o.Location = func() *time.Location { return time.Local }
	}
	if o.SubmitBudget <= 0 {
		o.SubmitBudget = submitBudget
	}
	return &Service{Options: o, db: o.DB, inbox: o.Inbox, log: logx.For("inbox-slack"), wake: make(chan struct{}, 1), done: map[string]time.Time{}, homeAt: map[string]time.Time{}, autoAt: map[string]time.Time{}}
}

func (s *Service) now() time.Time { return s.Now() }

func (s *Service) loc() *time.Location {
	if l := s.Location(); l != nil {
		return l
	}
	return time.Local
}

// Nudge asks RunSync for a pass now. It never blocks.
func (s *Service) Nudge() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// ---- the app ----

// config is the stored app while the channel is on.
type config struct {
	client
	teamID, team string
	sealed       [2]string // the two tokens as they are stored
}

var errOff = errors.New("the Slack channel is off")

// config reads the stored app. It returns errOff while an admin has not set
// the channel up, or turned it off.
func (s *Service) config() (*config, error) {
	bot, app := s.Settings.GetString(settings.SlackBotToken, ""), s.Settings.GetString(settings.SlackAppToken, "")
	if !s.Settings.GetBool(settings.SlackEnabled) || bot == "" || app == "" || s.Cipher == nil {
		return nil, errOff
	}
	b, err := s.Cipher.Open(bot, []byte(botTokenAAD))
	if err != nil {
		return nil, fmt.Errorf("slack: open the bot token: %w", err)
	}
	a, err := s.Cipher.Open(app, []byte(appTokenAAD))
	if err != nil {
		return nil, fmt.Errorf("slack: open the app token: %w", err)
	}
	return &config{
		client: client{base: s.APIBase, http: s.HTTP, bot: string(b), app: string(a)},
		teamID: s.Settings.GetString(settings.SlackTeamID, ""), team: s.Settings.GetString(settings.SlackTeamName, ""),
		sealed: [2]string{bot, app},
	}, nil
}

// still returns errOff once an admin turned the channel off or changed the
// app that c was read from.
func (s *Service) still(c *config) error {
	if !s.Settings.GetBool(settings.SlackEnabled) || s.Settings.GetString(settings.SlackBotToken, "") != c.sealed[0] ||
		s.Settings.GetString(settings.SlackAppToken, "") != c.sealed[1] {
		return errOff
	}
	return nil
}

const (
	// appOn says in SQL that the channel is on, with the app of a config. Its
	// arguments are appArgs. It reads the settings where they are stored: an
	// admin can have used another replica a moment ago.
	appOn = `(SELECT COUNT(*) FROM system_settings WHERE key = ? AND value = 'true' OR key = ? AND value = ?) = 2`
	// askWho says in SQL that toolyard may write to the person u about a
	// connection: they may sign in, and did not say no since they asked for it.
	askWho = `u.status = '` + identity.StatusActive + `' AND NOT EXISTS (SELECT 1 FROM inbox_slack_optouts n WHERE n.user_id = u.id)`
)

func (c *config) appArgs() []any {
	token, _ := json.Marshal(c.sealed[0]) // as settings stores it
	return []any{settings.SlackEnabled, settings.SlackBotToken, string(token)}
}

// may is asked before each call to Slack that is about connecting u, by itself
// (auto) or with a question. It returns errOff when an admin turned that off
// or changed the app that c was read from, and errStopped when u is not as
// the try began, or its stored link l (nil before that) is gone.
func (s *Service) may(ctx context.Context, c *config, u *identity.User, l *link, auto bool) error {
	if err := s.still(c); err != nil {
		return err
	}
	on, who, args := appOn, askWho, c.appArgs()
	if auto {
		on, who, args = autoOn, autoWho, c.autoArgs()
	}
	nonce := ""
	if l != nil {
		nonce = l.Nonce
	}
	var app, person, stored bool
	err := s.db.QueryRowContext(ctx, `SELECT `+on+`, EXISTS (SELECT 1 FROM users u WHERE u.id = ? AND u.email = ? AND `+who+`),
		EXISTS (SELECT 1 FROM inbox_slack_links WHERE user_id = ? AND nonce = ? AND state = ?)`,
		append(args, u.ID, u.Email, u.ID, nonce, linkPending)...).Scan(&app, &person, &stored)
	switch {
	case err != nil:
		return err
	case !app:
		return errOff
	case !person || l != nil && !stored:
		return errStopped
	}
	return nil
}

// errWaits stops a call to Slack for a person who may not get it now.
var errWaits = errors.New("this person is not connected, or may not sign in")

// to is c for what one person sees in one conversation. It takes time to
// collect that, so each call to Slack first checks that the channel is still
// on, that the person is still connected with this conversation, and that they
// may still sign in.
func (s *Service) to(ctx context.Context, c *config, userID, channelID string) *config {
	one := *c
	one.live = func() error {
		if err := s.still(c); err != nil {
			return err
		}
		var n int
		err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_slack_links l JOIN users u ON u.id = l.user_id
			WHERE l.user_id = ? AND l.channel_id = ? AND l.state = ? AND u.status = ?`, userID, channelID, linkActive, identity.StatusActive).Scan(&n)
		if err == nil && n == 0 {
			return errWaits
		}
		return err
	}
	return &one
}

// Configure checks the two tokens of the Slack app with Slack, stores them
// sealed and turns the channel on. auto, when set, is SetAutoConnect with it.
func (s *Service) Configure(ctx context.Context, bot, app string, auto *bool) error {
	bot, app = strings.TrimSpace(bot), strings.TrimSpace(app)
	switch {
	case s.Cipher == nil:
		return errors.New("this gateway has no secrets key, so it cannot store the tokens")
	case !strings.HasPrefix(bot, "xoxb-"):
		return errors.New("the bot token starts with xoxb- (OAuth & Permissions, Bot User OAuth Token)")
	case !strings.HasPrefix(app, "xapp-"):
		return errors.New("the app token starts with xapp- (Basic Information, App-Level Tokens)")
	}
	c := client{base: s.APIBase, http: s.HTTP, bot: bot, app: app}
	who, err := c.authTest(ctx)
	if err != nil {
		return fmt.Errorf("Slack refused the bot token: %w", err)
	}
	if who.BotID == "" {
		return errors.New("this token is not a bot token")
	}
	if len(who.scopes) > 0 {
		var missing []string
		for _, sc := range Scopes {
			if !slices.Contains(who.scopes, sc) {
				missing = append(missing, sc)
			}
		}
		if len(missing) > 0 {
			return fmt.Errorf("the Slack app misses these bot scopes: %s", strings.Join(missing, ", "))
		}
	}
	appID := c.appID(ctx, who.BotID)
	// An app-level token names its app: xapp-1-<app id>-…
	if p := strings.Split(app, "-"); appID != "" && len(p) > 3 && strings.HasPrefix(p[2], "A") && p[2] != appID {
		return errors.New("the two tokens belong to different Slack apps")
	}
	if _, err := c.openSocket(ctx); err != nil {
		return fmt.Errorf("Slack refused the app token (it needs the scope connections:write, and Socket Mode must be on): %w", err)
	}
	sealedBot, err := s.Cipher.Seal([]byte(bot), []byte(botTokenAAD))
	if err != nil {
		return err
	}
	sealedApp, err := s.Cipher.Seal([]byte(app), []byte(appTokenAAD))
	if err != nil {
		return err
	}
	// Another app cannot write in the conversations of the first one, or to
	// the accounts of another workspace: then everybody connects again.
	sameApp := s.Settings.GetString(settings.SlackBotUserID, "") == who.UserID && s.Settings.GetString(settings.SlackTeamID, "") == who.TeamID
	values := map[string]any{
		settings.SlackBotToken: sealedBot, settings.SlackAppToken: sealedApp, settings.SlackTeamID: who.TeamID, settings.SlackTeamName: who.Team,
		settings.SlackAppID: appID, settings.SlackBotUserID: who.UserID, settings.SlackEnabled: true,
	}
	if auto != nil {
		values[settings.SlackAutoConnect] = *auto
	}
	err = s.Settings.SetAll(ctx, values, func(tx *sql.Tx) error {
		if sameApp {
			return nil
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM inbox_slack_links`)
		return err
	})
	if err != nil {
		return err
	}
	s.autoNow()
	return nil
}

// SetEnabled turns the channel on or off. Off, nothing is sent and no click
// decides anything; the tokens and the connected accounts stay.
func (s *Service) SetEnabled(ctx context.Context, on bool) error {
	if on && (s.Settings.GetString(settings.SlackBotToken, "") == "" || s.Settings.GetString(settings.SlackAppToken, "") == "") {
		return errors.New("store the two tokens of the Slack app first")
	}
	if err := s.Settings.Set(ctx, settings.SlackEnabled, on); err != nil {
		return err
	}
	s.Nudge()
	return nil
}

// Remove forgets the tokens and every connected account. The records of the
// messages stay, for when the same app comes back (messages), and who said no
// to auto-connect.
func (s *Service) Remove(ctx context.Context) error {
	return s.Settings.SetAll(ctx, map[string]any{
		settings.SlackEnabled: false, settings.SlackBotToken: "", settings.SlackAppToken: "", settings.SlackTeamID: "",
		settings.SlackTeamName: "", settings.SlackAppID: "", settings.SlackBotUserID: "", settings.SlackAutoConnect: false,
	}, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM inbox_slack_links`)
		return err
	})
}

// Status is the state of the channel for an admin.
type Status struct {
	Configured bool   `json:"configured"`
	Enabled    bool   `json:"enabled"`
	Team       string `json:"team"`
	AppID      string `json:"app_id"`
	// Connection: "connected", "connecting", "error", "off", or "elsewhere"
	// when another replica of the gateway holds the connection.
	Connection string `json:"connection"`
	Error      string `json:"error,omitempty"`
	People     int    `json:"people"` // connected accounts
	Failed     int    `json:"failed"` // messages of the last day that Slack refused
	// AutoConnect: toolyard connects the members by itself. Waiting is how
	// many of them it has not connected: Slack knows no full member with
	// their email address, or their turn has not come.
	AutoConnect bool `json:"auto_connect"`
	Waiting     int  `json:"waiting"`
	// ManifestURL creates the Slack app with everything it needs.
	ManifestURL string `json:"manifest_url"`
}

// Status reports the state of the channel.
func (s *Service) Status(ctx context.Context) Status {
	out := Status{
		Configured: s.Settings.GetString(settings.SlackBotToken, "") != "" && s.Settings.GetString(settings.SlackAppToken, "") != "",
		Enabled:    s.Settings.GetBool(settings.SlackEnabled),
		Team:       s.Settings.GetString(settings.SlackTeamName, ""), AppID: s.Settings.GetString(settings.SlackAppID, ""),
		AutoConnect: s.auto(), ManifestURL: ManifestURL(),
	}
	if out.AutoConnect {
		ids, _ := s.autoPeople(ctx, "")
		out.Waiting = len(ids)
	}
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_slack_links WHERE state = ?`, linkActive).Scan(&out.People)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_slack_messages WHERE state = ? AND created_at > ?`, msgFailed, s.now().Add(-day).UnixMilli()).Scan(&out.Failed)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case !out.Enabled || !out.Configured:
		out.Connection = "off"
	case !s.socket.here:
		out.Connection = "elsewhere"
	default:
		out.Connection, out.Error = s.socket.state, s.socket.err
	}
	return out
}

// ---- a person's own account ----

// MyStatus is what a person sees of their own connection.
type MyStatus struct {
	Available   bool   `json:"available"` // the channel is on
	Team        string `json:"team,omitempty"`
	State       string `json:"state"` // "", "pending" or "active"
	Account     string `json:"account,omitempty"`
	OpenURL     string `json:"open_url,omitempty"` // the app's messages in Slack
	HasPasskey  bool   `json:"has_passkey"`
	SkipPasskey bool   `json:"skip_passkey"`
	// Auto: not connected yet, and toolyard connects them by itself if Slack
	// knows their email address.
	Auto bool `json:"auto"`
}

// Mine reports a person's own connection.
func (s *Service) Mine(ctx context.Context, u *identity.User) (MyStatus, error) {
	out := MyStatus{}
	if _, err := s.config(); err == nil {
		out.Available, out.Team = true, s.Settings.GetString(settings.SlackTeamName, "")
	}
	l, err := s.linkOf(ctx, u.ID)
	if err != nil {
		return out, err
	}
	if s.HasPasskey != nil {
		out.HasPasskey, _ = s.HasPasskey(ctx, u.ID)
	}
	// Without confirm_ts, nobody knows whether Slack has the question.
	if l == nil || l.auto() || l.State == linkPending && (l.NonceExpires <= s.now().UnixMilli() || l.ConfirmTS == "") {
		if out.Available && s.auto() {
			ids, err := s.autoPeople(ctx, u.ID)
			if err != nil {
				return out, err
			}
			out.Auto = len(ids) > 0
		}
		return out, nil
	}
	out.State, out.Account, out.SkipPasskey = l.State, l.SlackName, l.SkipPasskey
	if id := s.Settings.GetString(settings.SlackAppID, ""); id != "" {
		out.OpenURL = "https://slack.com/app_redirect?" + url.Values{"app": {id}, "team": {l.TeamID}}.Encode()
	}
	return out, nil
}

// Connect finds the person's Slack account by their email and asks them
// there to confirm. The account is connected when they press Connect, or at
// once when toolyard may connect them by itself (auto.go).
func (s *Service) Connect(ctx context.Context, u *identity.User) error {
	c, err := s.config()
	if err != nil {
		return err
	}
	if u.Email == "" {
		return errors.New("your toolyard account has no email address, so it cannot be matched with a Slack account")
	}
	if l, err := s.linkOf(ctx, u.ID); err != nil {
		return err
	} else if l != nil && l.State == linkActive && !s.auto() {
		return errors.New("your Slack account is already connected")
	}
	// They want it, whatever they said before.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM inbox_slack_optouts WHERE user_id = ?`, u.ID); err != nil {
		return err
	}
	if s.auto() {
		if err := s.autoConnect(ctx, c, u, true); errors.Is(err, errBusy) {
			return nil // the page shows how it ends
		} else if !errors.Is(err, errAsk) {
			return err
		}
	}
	return s.ask(ctx, c, u)
}

// ask sends the person the question whether to connect their Slack account.
func (s *Service) ask(ctx context.Context, all *config, u *identity.User) error {
	var stored *link
	one := *all
	one.live = func() error { return s.may(ctx, all, u, stored, false) }
	c := &one
	su, err := s.account(ctx, c, u)
	if err != nil {
		return err
	}
	l, err := s.newLink(ctx, c, u, su)
	if err != nil {
		return err
	}
	l.Nonce = askNonce + l.Nonce
	// The row first: the answer can come back before Slack's reply does.
	if l.Nonce, err = s.saveLink(ctx, l); err != nil || l.Nonce == "" {
		return err // no nonce: another replica connected them, or does it now
	}
	stored = l
	ts, err := c.postMessage(ctx, l.ChannelID, "", connectMessage(u, l))
	if err != nil {
		return err // the row stays: Slack can have the question all the same
	}
	_, err = s.db.ExecContext(ctx, `UPDATE inbox_slack_links SET confirm_ts = ? WHERE user_id = ? AND nonce = ?`, ts, u.ID, l.Nonce)
	return err
}

var errNoAccount = errors.New("no active account with your email address")

// account is the active Slack account with the person's email address, which
// no other person here has connected.
func (s *Service) account(ctx context.Context, c *config, u *identity.User) (*slackUser, error) {
	su, err := c.userByEmail(ctx, u.Email)
	if errorCode(err) == "users_not_found" || err == nil && (su.Deleted || su.IsBot) {
		return nil, fmt.Errorf("the Slack workspace %s has %w (%s)", c.team, errNoAccount, u.Email)
	}
	if err != nil {
		return nil, err
	}
	if other, err := s.linkBy(ctx, c.teamID, su.ID); err != nil {
		return nil, err
	} else if other != nil && other.UserID != u.ID {
		return nil, errAccountTaken
	}
	return su, nil
}

// newLink is a pending link between the two, with a nonce of its own and the
// app's direct message with the Slack account. It is not stored yet.
func (s *Service) newLink(ctx context.Context, c *config, u *identity.User, su *slackUser) (*link, error) {
	dm, err := c.openDM(ctx, su.ID)
	if err != nil {
		return nil, err
	}
	nonce, err := newNonce()
	if err != nil {
		return nil, err
	}
	now := s.now()
	return &link{UserID: u.ID, TeamID: c.teamID, SlackUserID: su.ID, SlackName: su.label(), ChannelID: dm, State: linkPending,
		Nonce: nonce, NonceExpires: now.Add(connectTTL).UnixMilli(), CreatedAt: now.UnixMilli()}, nil
}

// accountName names a toolyard account in a message about the connection.
func accountName(u *identity.User) string {
	name := u.Label()
	if u.Email != "" && u.Email != name {
		name += " (" + u.Email + ")"
	}
	return name
}

// askNonce starts the nonce of a question. The first version had none: its
// buttons carry the nonce only, so its links are kept longer (clean) and never
// share their nonce with a later question (saveLink).
const askNonce = "ask-"

// linkValue is what the buttons of a question carry: its nonce, who it is
// about, when it ends, and the email address it names. So each button counts
// for its own message, whatever happened to the link after that.
func linkValue(u *identity.User, l *link) string {
	return strings.Join([]string{l.Nonce, u.ID, strconv.FormatInt(l.NonceExpires, 10), u.Email}, "|")
}

// readLinkValue reads a linkValue. A button of the first version has a nonce
// only, and still works.
func readLinkValue(v string) (nonce, userID string, expires int64, email string) {
	p := append(strings.SplitN(v, "|", 4), "", "", "")
	expires, _ = strconv.ParseInt(p[2], 10, 64)
	return p[0], p[1], expires, p[3]
}

func connectMessage(u *identity.User, l *link) message {
	value := linkValue(u, l)
	return message{Text: "Connect this Slack account to toolyard?", Blocks: []block{
		header("Connect this Slack account to toolyard?"),
		section("The toolyard account *" + esc(flat(accountName(u))) + "* asked for this.\n\nAfter you connect, the Inbox items of that account come here as direct messages, " +
			"and what you press here decides them: also calls that change something. Connect only if this is your own toolyard account."),
		{"type": "actions", "elements": []map[string]any{button(actLinkYes, "Connect", value, "primary"), button(actLinkNo, "Do not connect", value, "")}},
	}}
}

// Disconnect forgets the person's Slack account, and toolyard does not
// connect them by itself any more. The messages in Slack stay there, and their
// buttons decide nothing. When the same account is connected again, they
// follow their items again (messages).
func (s *Service) Disconnect(ctx context.Context, u *identity.User) error {
	gone, _, err := s.forget(ctx, u.ID, `user_id = ?`, u.ID)
	if err != nil || len(gone) == 0 || gone[0].State != linkActive {
		return err
	}
	s.linkChanged(ctx, u, "disconnect", gone[0])
	if c, err := s.config(); err == nil {
		_, _ = c.postMessage(ctx, gone[0].ChannelID, "", goodbye)
	}
	return nil
}

var goodbye = message{Text: "Not connected to toolyard", Blocks: []block{
	section("This Slack account is no longer connected to toolyard. The buttons in the messages above do nothing now. You can connect it again on the Toolyard page."),
}}

// SetSkipPasskey says whether the person's high-risk calls can be accepted
// in Slack, which cannot ask for a passkey. Only the person sets it, signed
// in on the dashboard.
func (s *Service) SetSkipPasskey(ctx context.Context, u *identity.User, skip bool) error {
	v := 0
	if skip {
		v = 1
	}
	res, err := s.db.ExecContext(ctx, `UPDATE inbox_slack_links SET skip_passkey = ? WHERE user_id = ? AND state = ?`, v, u.ID, linkActive)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("connect your Slack account first")
	}
	event := "require_passkey"
	if skip {
		event = "skip_passkey"
	}
	if l, err := s.linkOf(ctx, u.ID); err == nil && l != nil {
		s.linkChanged(ctx, u, event, l)
	}
	return nil
}

// Test sends the person a message.
func (s *Service) Test(ctx context.Context, u *identity.User) error {
	c, err := s.config()
	if err != nil {
		return err
	}
	l, err := s.linkOf(ctx, u.ID)
	if err != nil {
		return err
	}
	if l == nil || l.State != linkActive {
		return errors.New("connect your Slack account first")
	}
	_, err = c.postMessage(ctx, l.ChannelID, "", message{Text: "toolyard is connected", Blocks: []block{
		section("✅ *toolyard is connected.* Your Inbox items come here."),
	}})
	return err
}

func (s *Service) linkChanged(ctx context.Context, u *identity.User, event string, l *link) {
	if s.LinkChanged != nil {
		s.LinkChanged(ctx, u, event, l.SlackName+" ("+l.SlackUserID+")")
	}
}

func newNonce() (string, error) {
	b := make([]byte, 18)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// ---- who presses ----

// person is the toolyard person behind a Slack account.
type person struct {
	*identity.User
	link *link
}

var (
	errNotConnected = errors.New("this Slack account is not connected to toolyard")
	errNotYours     = errors.New("this item is not in your Inbox")
)

// person finds who a Slack account decides for: an active link, and a person
// who may still sign in. Nobody while the channel is off: the connection to
// Slack closes a few seconds after an admin turns it off.
func (s *Service) person(ctx context.Context, teamID, slackUserID string) (*person, error) {
	if _, err := s.config(); err != nil {
		return nil, err
	}
	l, err := s.linkBy(ctx, teamID, slackUserID)
	if err != nil {
		return nil, err
	}
	if l == nil {
		return nil, errNotConnected
	}
	u, err := s.active(ctx, l.UserID)
	if err != nil {
		return nil, err
	}
	return &person{u, l}, nil
}

// active is a person who may sign in, or errNotConnected.
func (s *Service) active(ctx context.Context, userID string) (*identity.User, error) {
	u, err := s.User(ctx, userID)
	if errors.Is(err, identity.ErrNoUser) {
		return nil, errNotConnected
	}
	if err != nil {
		return nil, err
	}
	if u.Status != identity.StatusActive {
		return nil, errNotConnected
	}
	return u, nil
}

// request reads an item that must be the person's own.
func (s *Service) request(ctx context.Context, p *person, id string) (*inbox.Request, error) {
	r, err := s.inbox.Get(ctx, id)
	if errors.Is(err, inbox.ErrNotFound) {
		return nil, errNotYours
	}
	if err != nil {
		return nil, err
	}
	uid, err := s.owner(ctx, r)
	if err != nil {
		return nil, err
	}
	if uid == "" || uid != p.ID {
		return nil, errNotYours
	}
	return r, nil
}

// decide is the one way a press in Slack decides an item.
func (s *Service) decide(ctx context.Context, p *person, id string, d inbox.Decision) (*inbox.Request, error) {
	if _, err := s.request(ctx, p, id); err != nil {
		return nil, err
	}
	d.By = p.Label()
	d.Decider = actor.Decider{UserID: p.ID, Email: p.Email, Name: p.Label(), Via: actor.ViaSlack, Ref: p.link.SlackUserID}
	d.PasskeyWaived = p.link.SkipPasskey
	r, err := s.inbox.Decide(ctx, id, d)
	if err == nil && !r.Replayed && s.Decided != nil {
		s.Decided(ctx, r, d.Decider, d.Action, d.Note)
	}
	s.Nudge()
	return r, err
}

// item adds to a request what its card says around it.
func (s *Service) item(ctx context.Context, r *inbox.Request) item {
	it := item{R: r, Agent: s.agentName(ctx, r), Now: s.now(), Loc: s.loc()}
	if s.PublicURL != "" {
		it.URL = strings.TrimRight(s.PublicURL, "/") + "/#inbox/" + url.PathEscape(r.ID)
	}
	if r.SessionID != "" {
		if ss, err := s.inbox.GetSession(ctx, r.SessionID); err == nil && ss != nil {
			it.Session = ss.Title
		}
	}
	return it
}

func (s *Service) agentName(ctx context.Context, r *inbox.Request) string {
	if _, ok := inbox.SystemAgentUser(r.AgentID); ok {
		return inbox.SystemSenderName
	}
	if s.AgentName != nil {
		if n := s.AgentName(ctx, r.AgentID); n != "" {
			return n
		}
	}
	var name string
	if r.ExecutionMode == "legacy" {
		_ = s.db.QueryRowContext(ctx, `SELECT COALESCE(agent_name, '') FROM legacy_inbox_owners WHERE request_id = ?`, r.ID).Scan(&name)
	}
	return first(name, "An agent")
}
