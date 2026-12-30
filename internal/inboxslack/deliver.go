package inboxslack

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/identity"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
)

const (
	syncEvery    = 5 * time.Second
	maxAttempts  = 1000 // at one try every maxWait: a week
	maxWait      = 10 * time.Minute
	keepMessages = 30 * day
	homeFor      = 7 * day // how long an opened Home tab is kept up to date
	homeRetry    = time.Minute
	catchUp      = 10 // open items sent to a person who just connected
	maxPicture   = 20 << 20
	pictureTries = 12 // about an hour
	pictureDone  = -1 // in msg.PictureTries: in the thread, or given up
	// A notification has missedAfter to become a message before queueMissed
	// looks at it, and queueMissed looks missedFor back (the Inbox keeps the
	// record of its notifications for 7 days).
	missedAfter = time.Minute
	missedFor   = 7 * day
	clockSkew   = 5 * time.Minute // between this clock and Slack's
)

// retryIn is how long to wait after the nth failed try.
func retryIn(n int) time.Duration {
	if n > 6 {
		return maxWait
	}
	return syncEvery << n
}

// ---- from the Inbox: what to send ----

// Deliver queues the Slack messages of one Inbox notification, for each
// person whose items it is about and who connected Slack. The Inbox calls it
// when its own rules (urgency, quiet hours, reminders, the digest) say that a
// notification is due.
func (s *Service) Deliver(ctx context.Context, p inbox.Push) {
	if _, err := s.config(); err != nil {
		return // queueMissed catches up when the channel is on again
	}
	s.enqueue(ctx, p.Reason, p.RequestIDs)
	s.Nudge()
}

// enqueue queues a card for each open item, and one digest per person for
// the updates.
func (s *Service) enqueue(ctx context.Context, reason string, ids []string) {
	updates := map[string][]string{}
	var people []string
	card := func(id string) error {
		r, err := s.inbox.Get(ctx, id)
		if errors.Is(err, inbox.ErrNotFound) {
			return nil
		}
		if err != nil || !r.IsOpen() || r.SnoozedUntil > s.now().UnixMilli() {
			return err
		}
		uid, err := s.owner(ctx, r)
		if err != nil || uid == "" {
			return err
		}
		l, err := s.linkOf(ctx, uid)
		if err != nil || l == nil || l.State != linkActive {
			return err
		}
		if r.Kind == inbox.KindUpdate {
			if updates[uid] == nil {
				people = append(people, uid)
			}
			updates[uid] = append(updates[uid], id)
			return nil
		}
		if reason != "reminder" && reason != "snooze_end" {
			if has, err := s.hasCard(ctx, l, id); err != nil || has {
				return err
			}
		}
		return s.queueCard(ctx, uid, id, reason)
	}
	for _, id := range ids {
		if err := card(id); err != nil {
			s.log.Warn("queue a card", "request", id, "err", err)
		}
	}
	for _, uid := range people {
		// One button reads all of a digest, so it lists each of its updates.
		for ids := range slices.Chunk(updates[uid], maxDigest) {
			if err := s.queueDigest(ctx, uid, ids); err != nil {
				s.log.Warn("queue a digest", "err", err)
			}
		}
	}
}

// queueOpen queues cards for the newest open items of a person who just
// connected. The Home tab lists all of them.
func (s *Service) queueOpen(ctx context.Context, userID string) (total int, err error) {
	rs, err := s.open(ctx, userID)
	if err != nil {
		return 0, err
	}
	var ids []string
	for _, r := range rs {
		if r.Kind != inbox.KindUpdate && r.SnoozedUntil <= s.now().UnixMilli() {
			ids = append(ids, r.ID)
		}
	}
	total = len(ids)
	ids = ids[:min(len(ids), catchUp)]
	slices.Reverse(ids) // the newest last, as in a conversation
	for _, id := range ids {
		if err := s.queueCard(ctx, userID, id, "new"); err != nil {
			return total, err
		}
	}
	return total, nil
}

// queueLegacy queues cards for the calls that wait in the old approvals
// queue. They enter the Inbox without a notification (inbox.SyncLegacy).
func (s *Service) queueLegacy(ctx context.Context) error {
	return s.queueFound(ctx, "new", `SELECT r.id FROM inbox_requests r
		JOIN legacy_inbox_owners o ON o.request_id = r.id
		JOIN inbox_slack_links l ON l.user_id = o.owner_user_id AND l.state = ?
		WHERE r.status = ? AND r.expires_at > ? AND r.created_at >= l.confirmed_at
			AND NOT EXISTS (SELECT 1 FROM inbox_slack_messages m WHERE m.request_id = r.id AND m.user_id = l.user_id)
		ORDER BY r.created_at, r.id`, linkActive, inbox.StatusPending, s.now().UnixMilli())
}

// queueMissed queues the open items whose notification or digest went out
// and never became a message: the gateway stopped in between, the database
// refused the row, or the channel was off. The Inbox sends each notification
// at most once (inbox.claimPush), so nothing else would bring such an item.
func (s *Service) queueMissed(ctx context.Context) error {
	now := s.now()
	from, to := now.Add(-missedFor).UnixMilli(), now.Add(-missedAfter).UnixMilli()
	// Open items with their connected owner, and a notification p of that
	// time.
	items := `SELECT r.id FROM inbox_requests r JOIN inbox_slack_links l ON l.state = ? AND ` + ownedBy("l.user_id") + `
		WHERE r.status = ? AND r.expires_at > ? AND `
	notified := `EXISTS (SELECT 1 FROM inbox_pushes p WHERE p.request_id = r.id AND p.outcome IN ('sending', 'sent', 'grouped')
		AND p.sent_at >= l.confirmed_at AND p.sent_at BETWEEN ? AND ?`
	noMessage := ` AND NOT EXISTS (SELECT 1 FROM inbox_slack_messages m WHERE m.user_id = l.user_id AND m.channel_id IN ('', l.channel_id)
		AND (m.request_id = r.id OR m.request_ids LIKE '%"' || r.id || '"%')`
	order := ` ORDER BY r.created_at, r.id`

	// A reminder and the end of a snooze send the card again: a card from
	// before them does not count.
	for _, reason := range []string{"reminder", "snooze_end"} {
		if err := s.queueFound(ctx, reason, items+notified+` AND p.reason = ?`+noMessage+` AND m.created_at >= p.due_at))`+order,
			linkActive, inbox.StatusPending, now.UnixMilli(), from, to, reason); err != nil {
			return err
		}
	}
	// An item with a notification that is still to come is not missed.
	digested := `CAST(COALESCE(` + s.db.Dialect.JSONText("r.doc", "digested_at") + `, '0') AS BIGINT)`
	return s.queueFound(ctx, "new", items+`(`+notified+`) OR `+digested+` >= l.confirmed_at AND `+digested+` BETWEEN ? AND ?)`+noMessage+`)
		AND NOT EXISTS (SELECT 1 FROM inbox_pushes q WHERE q.request_id = r.id AND q.sent_at IS NULL)`+order,
		linkActive, inbox.StatusPending, now.UnixMilli(), from, to, from, to)
}

// queueFound queues the items that query selects.
func (s *Service) queueFound(ctx context.Context, reason, query string, args ...any) error {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	s.enqueue(ctx, reason, ids)
	return nil
}

// ---- to Slack: send, and keep equal ----

// RunSync sends queued messages and keeps the sent ones equal to their items
// until ctx is done. One replica runs it at a time: it is the only writer of
// the cards.
func (s *Service) RunSync(ctx context.Context) {
	t := time.NewTicker(syncEvery)
	defer t.Stop()
	var cleaned time.Time
	for {
		s.Sync(ctx)
		if s.now().Sub(cleaned) > time.Hour {
			cleaned = s.now()
			s.clean(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.wake:
		}
	}
}

// clean deletes the old rows that nothing uses any more: of messages that are
// not touched again, of messages in a conversation that is not connected, and
// of Connect messages that nobody answered. The link of an automatic try stays:
// its nonce finds the message, when Slack has it (autoConnect). So does the link
// of a question of the first version: it says whose no its button gives.
func (s *Service) clean(ctx context.Context) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM inbox_slack_messages WHERE created_at < ? AND (state IN (?, ?) OR NOT EXISTS (
		SELECT 1 FROM inbox_slack_links l WHERE l.user_id = inbox_slack_messages.user_id AND l.state = ? AND inbox_slack_messages.channel_id IN ('', l.channel_id)))`,
		s.now().Add(-keepMessages).UnixMilli(), msgDone, msgFailed, linkActive); err != nil && ctx.Err() == nil {
		s.log.Warn("delete old messages", "err", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM inbox_slack_links WHERE state = ? AND nonce LIKE ? AND nonce_expires_at < ?`, linkPending, askNonce+"%", s.now().UnixMilli()); err != nil && ctx.Err() == nil {
		s.log.Warn("delete old Connect messages", "err", err)
	}
}

// Sync is one pass of RunSync; tests call it directly.
func (s *Service) Sync(ctx context.Context) {
	c, err := s.config()
	if err != nil || s.now().Before(s.paused()) {
		return
	}
	// A pass can take a while. It ends when an admin turns the channel off
	// or changes the app in the middle of it.
	c.live = func() error { return s.still(c) }
	if err := s.queueLegacy(ctx); err != nil && ctx.Err() == nil {
		s.log.Warn("look for old approvals", "err", err)
	}
	steps := []func(context.Context, *config) error{s.sendPending, s.refreshCards, s.refreshDigests, s.refreshHomes, s.sendPictures}
	if s.lookAgain() {
		if err := s.queueMissed(ctx); err != nil && ctx.Err() == nil {
			s.log.Warn("look for items without a message", "err", err)
		}
		steps = append(steps, s.connectPeople)
	}
	for _, step := range steps {
		if err := step(ctx, c); err != nil {
			if errors.Is(err, errOff) {
				return
			}
			if ctx.Err() == nil {
				s.log.Warn("sync", "err", err)
			}
			if s.now().Before(s.paused()) {
				return
			}
		}
	}
}

// lookAgain reports, once per missedAfter, that queueMissed and
// connectPeople are due: they read more than the rest of a pass.
func (s *Service) lookAgain() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if now.Sub(s.looked) < missedAfter {
		return false
	}
	s.looked = now
	return true
}

func (s *Service) paused() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pause
}

// appTrouble are Slack's errors that concern the app, not one message: no
// call works until an admin repairs the app.
var appTrouble = map[string]bool{"invalid_auth": true, "not_authed": true, "account_inactive": true, "token_revoked": true,
	"token_expired": true, "missing_scope": true, "org_login_required": true, "team_access_not_granted": true}

// goneTrouble are errors that a retry of the same message does not repair.
var goneTrouble = map[string]bool{"channel_not_found": true, "is_archived": true, "message_not_found": true, "cant_update_message": true,
	"edit_window_closed": true, "messages_tab_disabled": true, "user_disabled": true, "restricted_action": true, "not_enabled": true, "view_too_large": true, "user_not_found": true}

// hold reports whether err ends the pass: the channel is off, or Slack is
// not taking any call. Then it also stops every call for a while.
func (s *Service) hold(err error) bool {
	if errors.Is(err, errOff) {
		return true
	}
	wait := time.Duration(0)
	switch code := errorCode(err); {
	case code == "ratelimited":
		wait = retryAfter(err)
	case appTrouble[code]:
		wait = time.Minute
	default:
		return false
	}
	s.mu.Lock()
	s.pause = s.now().Add(wait)
	s.mu.Unlock()
	return true
}

// tooMuch reports whether Slack refused the content of a message, so that a
// simpler one can work.
func tooMuch(err error) bool {
	code := errorCode(err)
	return strings.Contains(code, "block") || strings.Contains(code, "too_long") || strings.HasPrefix(code, "invalid_arg") || code == "no_text"
}

// forms are the versions of a message to try, richest first. Slack turns one
// Markdown text into several blocks, so it can refuse a message that is in
// its limits here.
func forms(it item, build func(item) message) []message {
	simple := it
	simple.Simple = true
	return []message{build(it), build(simple), bare(it)}
}

// put calls send with each form until Slack takes one.
func put(ms []message, send func(message) error) (err error) {
	for _, m := range ms {
		if err = send(m); err == nil || !tooMuch(err) {
			return err
		}
	}
	return err
}

func (s *Service) sendPending(ctx context.Context, c *config) error {
	ms, err := s.messages(ctx, `WHERE m.state = ? AND m.next_at <= ? ORDER BY m.created_at, m.id LIMIT 200`, msgPending, s.now().UnixMilli())
	if err != nil {
		return err
	}
	for _, m := range ms {
		if err := s.sendOne(ctx, c, m); err != nil && !errors.Is(err, errWaits) {
			if s.hold(err) || ctx.Err() != nil {
				return err
			}
			n, state := m.Attempts+1, msgPending
			if n >= maxAttempts || goneTrouble[errorCode(err)] || tooMuch(err) {
				state = msgFailed
				s.log.Warn("a message was not sent", "request", m.RequestID, "err", err)
			}
			next := s.now().Add(retryIn(n)).UnixMilli()
			if err := s.setMsg(ctx, m.ID, `state = ?, attempts = ?, next_at = ?, error = ?`, state, n, next, clip(err.Error(), 300)); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) sendOne(ctx context.Context, c *config, m msg) error {
	l, err := s.linkOf(ctx, m.UserID)
	if err != nil {
		return err
	}
	if l == nil || l.State != linkActive || m.ChannelID != "" && m.ChannelID != l.ChannelID {
		return errWaits
	}
	c = s.to(ctx, c, l.UserID, l.ChannelID)
	if m.TriedAt > 0 {
		// Slack can have the message although its answer to the last try got
		// lost. Then this is the message: a second one would never close.
		ts, err := c.findMessage(ctx, m.ChannelID, m.ID, time.UnixMilli(m.TriedAt).Add(-clockSkew))
		if err != nil {
			return err
		}
		if ts != "" { // refreshCards and refreshDigests bring it up to date
			return s.setMsg(ctx, m.ID, `state = ?, ts = ?, synced_at = 0, attempts = 0, next_at = 0, error = ''`, msgSent, ts)
		}
	}
	var versions []message
	var at int64
	pictures, listed := 0, ""
	if m.Kind == kindDigest {
		items, err := s.digestItems(ctx, m)
		if err != nil {
			return err
		}
		// What was read or snoozed before the digest was sent is not in it.
		items = slices.DeleteFunc(items, func(it item) bool { return !it.R.IsOpen() || snoozedSince(it.R, m) })
		if len(items) == 0 {
			return s.setMsg(ctx, m.ID, `state = ?`, msgDone)
		}
		for _, it := range items {
			at = max(at, it.R.UpdatedAt)
		}
		if listed, err = idList(items); err != nil {
			return err
		}
		versions = digestForms(items, s.page("updates"))
	} else {
		r, err := s.inbox.Get(ctx, m.RequestID)
		if err != nil && !errors.Is(err, inbox.ErrNotFound) {
			return err
		}
		mine := err == nil && r.IsOpen()
		if mine {
			if mine, err = s.owns(ctx, m.UserID, r); err != nil {
				return err
			}
		}
		newer, err := s.hasNewerCard(ctx, m, l.ChannelID, true)
		if err != nil {
			return err
		}
		// Decided, somebody else's, or snoozed before it was sent, or a
		// reminder came meanwhile.
		if !mine || newer || snoozedSince(r, m) {
			return s.setMsg(ctx, m.ID, `state = ?`, msgDone)
		}
		if len(picturesOf(r)) > 0 {
			pictures = 1
		}
		at = r.UpdatedAt
		versions = forms(s.item(ctx, r), func(it item) message { return card(it, m.Reason) })
	}
	// What this try sends, and where, before it: its answer can get lost.
	if err := s.setMsg(ctx, m.ID, `channel_id = ?, tried_at = ?, request_ids = ?`, l.ChannelID, s.now().UnixMilli(), listed); err != nil {
		return err
	}
	var ts string
	if err := put(versions, func(v message) error { ts, err = c.postMessage(ctx, l.ChannelID, m.ID, v); return err }); err != nil {
		return err
	}
	return s.setMsg(ctx, m.ID, `state = ?, ts = ?, synced_at = ?, pictures = ?, attempts = 0, next_at = 0, error = ''`, msgSent, ts, at, pictures)
}

// snoozedSince reports whether the person snoozed an item after m was queued:
// nothing is queued for a snoozed item. The Inbox sends the item again when
// the snooze ends, so m is not needed, also when it has ended already.
func snoozedSince(r *inbox.Request, m msg) bool { return r.SnoozedUntil > m.CreatedAt }

func (s *Service) owns(ctx context.Context, userID string, r *inbox.Request) (bool, error) {
	uid, err := s.owner(ctx, r)
	return uid == userID, err
}

// refreshCards updates every card whose item changed since it was shown,
// needs nobody any more, has another owner, or was sent again further down.
func (s *Service) refreshCards(ctx context.Context, c *config) error {
	ms, err := s.messages(ctx, `LEFT JOIN inbox_requests r ON r.id = m.request_id
		WHERE m.kind = ? AND m.state = ? AND m.next_at <= ? AND (r.id IS NULL OR r.updated_at <> m.synced_at OR r.status <> ? OR NOT `+ownedBy("m.user_id")+`
			OR EXISTS (SELECT 1 FROM inbox_slack_messages n WHERE n.user_id = m.user_id AND n.request_id = m.request_id AND n.kind = m.kind AND n.state = m.state
				AND n.channel_id = m.channel_id AND n.id > m.id))
		ORDER BY m.created_at, m.id LIMIT 200`,
		kindCard, msgSent, s.now().UnixMilli(), inbox.StatusPending)
	if err != nil {
		return err
	}
	for _, m := range ms {
		r, err := s.inbox.Get(ctx, m.RequestID)
		if err != nil && !errors.Is(err, inbox.ErrNotFound) {
			return err
		}
		mine, moved := false, false
		if err == nil {
			var oerr error
			if mine, oerr = s.owns(ctx, m.UserID, r); oerr != nil {
				return oerr
			}
			if moved, oerr = s.hasNewerCard(ctx, m, m.ChannelID, false); oerr != nil {
				return oerr
			}
		}
		state, at := msgSent, int64(0)
		var versions []message
		switch {
		case err != nil:
			state, versions = msgDone, []message{goneCard("This item was deleted.")}
		case !mine:
			state, versions = msgDone, []message{goneCard("This item is not in your Inbox any more.")}
		case !r.IsOpen():
			state, at, versions = msgDone, r.UpdatedAt, forms(s.item(ctx, r), closed)
		case moved:
			state, versions = msgDone, []message{movedCard(s.item(ctx, r))}
		default:
			at, versions = r.UpdatedAt, forms(s.item(ctx, r), func(it item) message { return card(it, m.Reason) })
			// A picture can arrive after the card: toolyard stores it in the
			// background.
			if m.Pictures == 0 && len(picturesLeft(r, m)) > 0 {
				if err := s.setMsg(ctx, m.ID, `pictures = 1, pictures_at = 0`); err != nil {
					return err
				}
			}
		}
		if err := s.show(ctx, c, m, versions, state, at); err != nil {
			return err
		}
	}
	return nil
}

// show replaces a sent message and records what it shows now. It returns an
// error only when the whole pass must stop.
func (s *Service) show(ctx context.Context, c *config, m msg, versions []message, state string, at int64) error {
	c = s.to(ctx, c, m.UserID, m.ChannelID)
	err := put(versions, func(v message) error { return c.updateMessage(ctx, m.ChannelID, m.TS, v) })
	if errors.Is(err, errWaits) {
		return nil
	}
	if err == nil {
		return s.setMsg(ctx, m.ID, `state = ?, synced_at = ?, attempts = 0, next_at = 0`, state, at)
	}
	if s.hold(err) || ctx.Err() != nil {
		return err
	}
	if n := m.Attempts + 1; n < maxAttempts && !goneTrouble[errorCode(err)] && !tooMuch(err) {
		return s.setMsg(ctx, m.ID, `attempts = ?, next_at = ?, error = ?`, n, s.now().Add(retryIn(n)).UnixMilli(), clip(err.Error(), 300))
	}
	s.log.Warn("a message was not updated", "request", m.RequestID, "err", err)
	return s.setMsg(ctx, m.ID, `state = ?, error = ?`, msgFailed, clip(err.Error(), 300))
}

func (s *Service) digestItems(ctx context.Context, m msg) (items []item, err error) {
	for _, id := range m.RequestIDs {
		r, err := s.inbox.Get(ctx, id)
		if errors.Is(err, inbox.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		mine, err := s.owns(ctx, m.UserID, r)
		if err != nil {
			return nil, err
		}
		if mine {
			items = append(items, s.item(ctx, r))
		}
	}
	return items, nil
}

// idList is what request_ids holds for a digest that lists items.
func idList(items []item) (string, error) {
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.R.ID
	}
	b, err := json.Marshal(ids)
	return string(b), err
}

// refreshDigests updates every digest with an update that changed since it
// was shown, was deleted, or has another owner.
func (s *Service) refreshDigests(ctx context.Context, c *config) error {
	ms, err := s.messages(ctx, `WHERE m.kind = ? AND m.state = ? AND m.next_at <= ? ORDER BY m.created_at, m.id`, kindDigest, msgSent, s.now().UnixMilli())
	if err != nil {
		return err
	}
	var ids []string
	for _, m := range ms {
		ids = append(ids, m.RequestIDs...)
	}
	slices.Sort(ids)
	states, err := s.itemStates(ctx, slices.Compact(ids))
	if err != nil {
		return err
	}
	for _, m := range ms {
		at, open, lost := int64(0), false, false
		for _, id := range m.RequestIDs {
			st := states[id]
			mine := st.owner == m.UserID
			at, open, lost = max(at, st.at), open || mine && st.open, lost || !mine
		}
		state := msgSent
		if !open {
			state = msgDone
		} else if at == m.SyncedAt && !lost {
			continue
		}
		items, err := s.digestItems(ctx, m)
		if err != nil {
			return err
		}
		if lost { // once: from now on the digest lists only what is left
			ids, err := idList(items)
			if err != nil {
				return err
			}
			if err := s.setMsg(ctx, m.ID, `request_ids = ?, synced_at = 0`, ids); err != nil {
				return err
			}
		}
		versions := digestForms(items, s.page("updates"))
		if len(items) == 0 {
			versions = []message{goneCard("These updates are not in your Inbox any more.")}
		}
		if err := s.show(ctx, c, m, versions, state, at); err != nil {
			return err
		}
	}
	return nil
}

// page is the address of a view of the Inbox in the dashboard.
func (s *Service) page(view string) string {
	if s.PublicURL == "" {
		return ""
	}
	return strings.TrimRight(s.PublicURL, "/") + strings.TrimRight("/#inbox/"+view, "/")
}

// ---- the Home tab ----

func (s *Service) refreshHomes(ctx context.Context, c *config) error {
	rows, err := s.db.QueryContext(ctx, `SELECT `+linkColumns+` FROM inbox_slack_links WHERE state = ? AND home_seen_at > ?
		AND EXISTS (SELECT 1 FROM users u WHERE u.id = inbox_slack_links.user_id AND u.status = ?)
		ORDER BY user_id`, linkActive, s.now().Add(-homeFor).UnixMilli(), identity.StatusActive)
	if err != nil {
		return err
	}
	var links []*link
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			rows.Close()
			return err
		}
		links = append(links, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, l := range links {
		sig, err := s.openSignature(ctx, l.UserID)
		if err != nil {
			return err
		}
		if sig == l.HomeShown || s.homeWaits(l.UserID) {
			continue
		}
		if err := s.showHome(ctx, s.to(ctx, c, l.UserID, l.ChannelID), l, sig); err != nil && !errors.Is(err, errWaits) {
			if s.hold(err) || ctx.Err() != nil {
				return err
			}
			s.log.Warn("the Home tab was not updated", "err", err)
		}
	}
	return nil
}

// homeWaits reports whether the last try to update a Home tab failed just
// now.
func (s *Service) homeWaits(userID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.now().Before(s.homeAt[userID])
}

// showHome publishes the person's open items on the app's Home tab.
func (s *Service) showHome(ctx context.Context, c *config, l *link, sig string) error {
	rs, err := s.open(ctx, l.UserID)
	if err != nil {
		return err
	}
	items := make([]item, len(rs))
	for i := range rs {
		items[i] = s.item(ctx, &rs[i])
	}
	err = c.publishHome(ctx, l.SlackUserID, homeBlocks(items, s.page("")))
	if err != nil && !goneTrouble[errorCode(err)] && !tooMuch(err) {
		s.mu.Lock()
		s.homeAt[l.UserID] = s.now().Add(homeRetry)
		s.mu.Unlock()
		return err
	}
	// Shown, or Slack never takes this list: the next one can work.
	_, dberr := s.db.ExecContext(ctx, `UPDATE inbox_slack_links SET home_shown = ? WHERE user_id = ?`, sig, l.UserID)
	return errors.Join(err, dberr)
}

// ---- pictures ----

// picture is a stored picture of an item.
type picture struct{ blob, title, contentType string }

// picturesOf lists the pictures of an item that toolyard holds: the image
// attachments, then the pictures inside its texts.
func picturesOf(r *inbox.Request) []picture {
	var out []picture
	seen := map[string]bool{}
	add := func(p picture) {
		if p.blob != "" && !seen[p.blob] {
			seen[p.blob] = true
			out = append(out, p)
		}
	}
	for _, a := range r.Attachments {
		if a.Type == "image" {
			add(picture{a.Blob, flat(first(a.Title, a.Caption, a.Alt, "Picture")), a.ContentType})
		}
	}
	for _, i := range r.InlineImages {
		add(picture{i.Blob, "Picture from the text", i.ContentType})
	}
	return out
}

// picturesLeft lists the pictures of an item that are not handled yet for
// this card.
func picturesLeft(r *inbox.Request, m msg) []picture {
	return slices.DeleteFunc(picturesOf(r), func(p picture) bool { return m.PictureTries[p.blob] == pictureDone })
}

var errPictureTooLarge = errors.New("the picture is too large")

// sendPictures puts the pictures of each card in the thread under it. A
// picture that fails is tried again a few times; then it is only on the
// Toolyard page.
func (s *Service) sendPictures(ctx context.Context, c *config) error {
	if s.Picture == nil {
		return nil
	}
	ms, err := s.messages(ctx, `WHERE m.pictures > 0 AND m.pictures_at <= ? AND m.state = ? ORDER BY m.created_at, m.id LIMIT 5`, s.now().UnixMilli(), msgSent)
	if err != nil {
		return err
	}
	for _, m := range ms {
		if err := s.sendPicturesOf(ctx, s.to(ctx, c, m.UserID, m.ChannelID), m); err != nil && !errors.Is(err, errWaits) {
			return err
		}
	}
	if len(ms) == 5 {
		s.Nudge()
	}
	return nil
}

func (s *Service) sendPicturesOf(ctx context.Context, c *config, m msg) error {
	r, err := s.inbox.Get(ctx, m.RequestID)
	if err != nil && !errors.Is(err, inbox.ErrNotFound) {
		return err
	}
	var left []picture
	if err == nil {
		mine, err := s.owns(ctx, m.UserID, r)
		if err != nil {
			return err
		}
		if mine {
			left = picturesLeft(r, m)
		}
	}
	due, next := 0, int64(0)
	for _, p := range left {
		n := pictureDone
		if err := s.sendPicture(ctx, c, m, p); err != nil {
			if s.hold(err) || errors.Is(err, errWaits) || ctx.Err() != nil {
				return err
			}
			if n = m.PictureTries[p.blob] + 1; n >= pictureTries || errors.Is(err, errPictureTooLarge) {
				n = pictureDone
				s.log.Warn("a picture was not sent", "request", m.RequestID, "err", err)
			} else {
				due, next = 1, max(next, s.now().Add(retryIn(n)).UnixMilli())
			}
		}
		m.PictureTries[p.blob] = n
		tries, err := json.Marshal(m.PictureTries)
		if err != nil {
			return err
		}
		if err := s.setMsg(ctx, m.ID, `picture_tries = ?`, string(tries)); err != nil {
			return err
		}
	}
	return s.setMsg(ctx, m.ID, `pictures = ?, pictures_at = ?`, due, next)
}

func (s *Service) sendPicture(ctx context.Context, c *config, m msg, p picture) error {
	f, ct, err := s.Picture(ctx, p.blob)
	if err != nil {
		return err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxPicture+1))
	if err != nil {
		return err
	}
	if len(b) > maxPicture {
		return errPictureTooLarge
	}
	_, ext, _ := strings.Cut(first(ct, p.contentType, "image/png"), "/")
	ext, _, _ = strings.Cut(ext, ";")
	if ext, _, _ = strings.Cut(ext, "+"); ext == "jpeg" {
		ext = "jpg"
	}
	return c.uploadToThread(ctx, m.ChannelID, m.TS, "picture-"+p.blob[:min(8, len(p.blob))]+"."+ext, clip(p.title, 200), b)
}
