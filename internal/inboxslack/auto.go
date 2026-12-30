package inboxslack

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/identity"
	"github.com/tusharbhardwaj/toolyard/internal/settings"
)

// toolyard can connect people by itself (settings.SlackAutoConnect, off until
// an admin turns it on). Then nobody has to press Connect:
//
//   - Who: every active member of toolyard, no guest, whose email address
//     belongs to a full member of the Slack workspace. Everybody else
//     connects on the dashboard and confirms in Slack (Connect).
//   - The person is told first: the account becomes active only after Slack
//     took the message that says so, and never in the quiet hours.
//   - They can say no, in that message or on the dashboard, and toolyard does
//     not connect them again until they press Connect. The button names its
//     person, so their no counts at any time, also when no link is left.
//
// With it on, an email address says whose Slack account it is: nobody proves
// that they have both accounts, as they do when they confirm.

const (
	// Slack takes about 50 lookups by email a minute. connectPeople runs once
	// a minute (lookAgain).
	autoPerPass = 20
	// autoRetry is when to look again for a person whom toolyard cannot
	// connect now.
	autoRetry = time.Hour
	// autoNonce starts the nonce of a link that waits for the message to the
	// person, not for a press.
	autoNonce = "auto-"
	// autoClaim is how long one try has a person for itself (claim).
	autoClaim = 2 * time.Minute
)

var (
	// errAsk says that toolyard may not connect this person by itself.
	errAsk = errors.New("this person must confirm in Slack")
	// errBusy says that another try connects this person now.
	errBusy  = errors.New("this person is being connected")
	errQuiet = errors.New("the quiet hours began")
)

// autoWho says in SQL that toolyard may connect the person u by itself. Two
// people here with one email address are never connected by it: it does not
// say whose Slack account it is.
const autoWho = `u.status = '` + identity.StatusActive + `' AND u.is_guest = 0 AND COALESCE(u.email, '') <> ''
	AND NOT EXISTS (SELECT 1 FROM inbox_slack_optouts n WHERE n.user_id = u.id)
	AND LOWER(u.email) NOT IN (SELECT LOWER(o.email) FROM users o WHERE o.status = '` + identity.StatusActive + `' AND o.email IS NOT NULL GROUP BY LOWER(o.email) HAVING COUNT(*) > 1)`

// autoOn says in SQL that an admin still wants it, with the app of a config.
// Its arguments are autoArgs. It reads the settings where they are stored: the
// admin can have used another replica.
const autoOn = `(SELECT COUNT(*) FROM system_settings WHERE key IN (?, ?) AND value = 'true' OR key = ? AND value = ?) = 3`

func (c *config) autoArgs() []any {
	token, _ := json.Marshal(c.sealed[0]) // as settings stores it
	return []any{settings.SlackEnabled, settings.SlackAutoConnect, settings.SlackBotToken, string(token)}
}

func (s *Service) auto() bool { return s.Settings.GetBool(settings.SlackAutoConnect) }

// auto reports whether the link waits for autoConnect.
func (l *link) auto() bool { return l.State == linkPending && strings.HasPrefix(l.Nonce, autoNonce) }

// SetAutoConnect says whether toolyard connects people by itself. The
// accounts that are connected stay connected.
func (s *Service) SetAutoConnect(ctx context.Context, on bool) error {
	if err := s.Settings.Set(ctx, settings.SlackAutoConnect, on); err != nil {
		return err
	}
	s.autoNow()
	return nil
}

// autoNow makes the next pass look at everybody again.
func (s *Service) autoNow() {
	s.mu.Lock()
	s.looked = time.Time{}
	clear(s.autoAt)
	s.mu.Unlock()
	s.Nudge()
}

// autoPeople are the people whom toolyard may connect by itself and who are
// not connected. An open question in Slack comes first: nobody is in the list
// whose Connect message waits for an answer. only, when set, is the one person
// to look at.
func (s *Service) autoPeople(ctx context.Context, only string) ([]string, error) {
	where := autoWho + ` AND NOT EXISTS (SELECT 1 FROM inbox_slack_links l WHERE l.user_id = u.id AND (l.state = ? OR l.nonce NOT LIKE ? AND l.nonce_expires_at > ?))`
	args := []any{linkActive, autoNonce + "%", s.now().UnixMilli()}
	if only != "" {
		where, args = where+` AND u.id = ?`, append(args, only)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT u.id FROM users u WHERE `+where+` ORDER BY u.created_at, u.id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// connectPeople connects the people who have no connection yet.
func (s *Service) connectPeople(ctx context.Context, c *config) error {
	if !s.auto() {
		return nil
	}
	ids, err := s.autoPeople(ctx, "")
	if err != nil {
		return err
	}
	s.mu.Lock()
	ids = slices.DeleteFunc(ids, func(id string) bool { return s.now().Before(s.autoAt[id]) })
	// Who was never looked for comes first, then who waits longest.
	slices.SortStableFunc(ids, func(a, b string) int { return s.autoAt[a].Compare(s.autoAt[b]) })
	s.mu.Unlock()
	if len(ids) == 0 || s.quiet(ctx) {
		return nil
	}
	for _, id := range ids[:min(len(ids), autoPerPass)] {
		u, err := s.active(ctx, id)
		if err == nil {
			err = s.autoConnect(ctx, c, u, false)
		}
		if err == nil || errors.Is(err, errBusy) {
			continue
		}
		if errors.Is(err, errQuiet) {
			return nil
		}
		if ctx.Err() != nil || s.hold(err) {
			return err
		}
		known := errors.Is(err, errNoAccount) || errors.Is(err, errAsk) || errors.Is(err, errAccountTaken) || errors.Is(err, errNotConnected)
		wait := autoRetry
		if !known {
			wait = maxWait
			s.log.Warn("a person was not connected", "user", id, "err", err)
		}
		s.mu.Lock()
		s.autoAt[id] = s.now().Add(wait)
		s.mu.Unlock()
		if !known && errorCode(err) == "" {
			return err // no answer from Slack, or from the database: the next pass goes on
		}
	}
	return nil
}

func (s *Service) quiet(ctx context.Context) bool { return s.inbox.Info(ctx).QuietNow }

// may reports why toolyard may not connect u by itself any more: errOff when
// an admin turned that off or changed the app that c was read from, and errAsk
// when something about the person changed, or their claimed link l (nil before
// the claim) is gone.
func (s *Service) may(ctx context.Context, c *config, u *identity.User, l *link) error {
	if err := s.still(c); err != nil {
		return err
	}
	nonce := ""
	if l != nil {
		nonce = l.Nonce
	}
	var on, person, claimed bool
	err := s.db.QueryRowContext(ctx, `SELECT `+autoOn+`, EXISTS (SELECT 1 FROM users u WHERE u.id = ? AND u.email = ? AND `+autoWho+`),
		EXISTS (SELECT 1 FROM inbox_slack_links WHERE user_id = ? AND nonce = ? AND state = ?)`,
		append(c.autoArgs(), u.ID, u.Email, u.ID, nonce, linkPending)...).Scan(&on, &person, &claimed)
	switch {
	case err != nil:
		return err
	case !on:
		return errOff
	case !person || l != nil && !claimed:
		return errAsk
	}
	return nil
}

// autoConnect connects a person to the Slack account with their email
// address, and tells them there. asked: they pressed Connect, so it does not
// wait for the end of the quiet hours. It returns errAsk when only they can
// do it.
func (s *Service) autoConnect(ctx context.Context, all *config, u *identity.User, asked bool) (err error) {
	// Slack takes its time for each call, so each one first checks that the
	// person may still be connected.
	var claimed *link
	one := *all
	one.live = func() error { return s.may(ctx, all, u, claimed) }
	c := &one
	ids, err := s.autoPeople(ctx, u.ID)
	if err != nil {
		return err
	}
	// Read after the list: a connected person is not in it either.
	old, err := s.linkOf(ctx, u.ID)
	if err != nil {
		return err
	}
	if old != nil && old.State == linkActive {
		return nil // connected a moment ago
	}
	if len(ids) == 0 {
		return errAsk
	}
	su, err := s.account(ctx, c, u)
	if err != nil {
		return err
	}
	if !su.full(c.teamID, u.Email) {
		return errAsk
	}
	l, err := s.newLink(ctx, c, u, su)
	if err != nil {
		return err
	}
	l.Nonce, l.NonceExpires = autoNonce+l.Nonce, s.now().Add(autoClaim).UnixMilli()
	again := old != nil && old.auto() && old.ChannelID == l.ChannelID
	if again {
		l.Nonce, l.CreatedAt = old.Nonce, old.CreatedAt
	}
	if mine, err := s.claim(ctx, l); err != nil {
		return err
	} else if !mine {
		return errBusy
	}
	claimed = l
	defer func() {
		if err != nil {
			s.release(ctx, l)
		}
	}()
	ts := ""
	if again {
		// Slack can have the message of the earlier try although its answer
		// got lost: a second one would only confuse.
		if ts, err = c.findMessage(ctx, l.ChannelID, l.Nonce, time.UnixMilli(l.CreatedAt).Add(-clockSkew)); err != nil {
			return err
		}
	}
	if ts == "" {
		if !asked && s.quiet(ctx) {
			return errQuiet
		}
		if ts, err = c.postMessage(ctx, l.ChannelID, l.Nonce, welcomeMessage(u)); err != nil {
			return err
		}
	}
	if err := s.activate(ctx, all, l, u.Email, ts); errors.Is(err, errAsk) || errors.Is(err, errAccountTaken) {
		// They said no in this moment, something about them changed, or an
		// admin turned this off. The message does not stay.
		_ = s.refuseLink(ctx, l.TeamID, l.SlackUserID, l.Nonce)
		_ = all.updateMessage(ctx, l.ChannelID, ts, message{Text: "This message is out of date", Blocks: []block{section(outOfDate)}})
		return err
	} else if err != nil {
		return err
	}
	s.linkChanged(ctx, u, "auto_connect", l)
	if _, err := s.queueOpen(ctx, u.ID); err != nil {
		s.log.Warn("queue the open items", "err", err)
	}
	s.Nudge()
	return nil
}

func welcomeMessage(u *identity.User) message {
	return message{Text: "Your toolyard Inbox comes here now", Blocks: []block{
		header("Your toolyard Inbox comes here now"),
		section("toolyard connected this Slack account to the toolyard account *" + esc(flat(accountName(u))) + "*, because both have the same email address.\n\n" +
			"The Inbox items of that account come here as direct messages, and what you press here decides them: also calls that change something. " +
			"The Home tab of this app lists what is open.\n\nIf you do not want this, or it is not your toolyard account, press Disconnect. You can connect again on the Toolyard page."),
		{"type": "actions", "elements": []map[string]any{button(actLinkOff, "Disconnect", u.ID, "")}},
	}}
}
