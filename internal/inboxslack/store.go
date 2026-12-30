package inboxslack

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/tusharbhardwaj/toolyard/internal/identity"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/store"
)

const (
	linkPending = "pending"
	linkActive  = "active"

	kindCard   = "card"
	kindDigest = "digest"

	msgPending = "pending"
	msgSent    = "sent"
	msgDone    = "done"
	msgFailed  = "failed"
)

// link is one person's connected Slack account.
type link struct {
	UserID, TeamID, SlackUserID, SlackName, ChannelID string
	State, Nonce, ConfirmTS                           string
	NonceExpires                                      int64
	SkipPasskey                                       bool
	HomeSeen                                          int64
	HomeShown                                         string
	CreatedAt, ConfirmedAt                            int64
}

const linkColumns = `user_id, team_id, slack_user_id, slack_name, channel_id, state, nonce, confirm_ts, nonce_expires_at, skip_passkey, home_seen_at, home_shown, created_at, confirmed_at`

func scanLink(row interface{ Scan(...any) error }) (*link, error) {
	var l link
	var skip int64
	err := row.Scan(&l.UserID, &l.TeamID, &l.SlackUserID, &l.SlackName, &l.ChannelID, &l.State, &l.Nonce, &l.ConfirmTS, &l.NonceExpires, &skip, &l.HomeSeen, &l.HomeShown, &l.CreatedAt, &l.ConfirmedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	l.SkipPasskey = skip != 0
	return &l, nil
}

// linkOf is a person's link, nil when they have none.
func (s *Service) linkOf(ctx context.Context, userID string) (*link, error) {
	return scanLink(s.db.QueryRowContext(ctx, `SELECT `+linkColumns+` FROM inbox_slack_links WHERE user_id = ?`, userID))
}

// linkBy is the active link of a Slack account, nil when it has none.
func (s *Service) linkBy(ctx context.Context, teamID, slackUserID string) (*link, error) {
	return scanLink(s.db.QueryRowContext(ctx, `SELECT `+linkColumns+` FROM inbox_slack_links WHERE team_id = ? AND slack_user_id = ? AND state = ?`, teamID, slackUserID, linkActive))
}

// saveLink stores the pending link l of a question, and returns its nonce.
// While an earlier question to the same Slack account is open, the link keeps
// its nonce and ends with the new one: the buttons of both work, and each says
// when it ends itself. It returns "" when no question may go out: the person is
// connected, or autoConnect has them now.
func (s *Service) saveLink(ctx context.Context, l *link) (nonce string, err error) {
	const same = `inbox_slack_links.nonce NOT LIKE '` + autoNonce + `%' AND inbox_slack_links.nonce_expires_at > ? AND inbox_slack_links.team_id = excluded.team_id
		AND inbox_slack_links.slack_user_id = excluded.slack_user_id AND inbox_slack_links.channel_id = excluded.channel_id`
	now := s.now().UnixMilli()
	err = s.db.QueryRowContext(ctx, `INSERT INTO inbox_slack_links(user_id, team_id, slack_user_id, slack_name, channel_id, state, nonce, nonce_expires_at, created_at)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(user_id) DO UPDATE SET team_id = excluded.team_id, slack_user_id = excluded.slack_user_id, slack_name = excluded.slack_name, channel_id = excluded.channel_id,
			nonce = CASE WHEN `+same+` THEN inbox_slack_links.nonce ELSE excluded.nonce END,
			confirm_ts = CASE WHEN `+same+` THEN inbox_slack_links.confirm_ts ELSE '' END,
			nonce_expires_at = excluded.nonce_expires_at,
			created_at = CASE WHEN `+same+` THEN inbox_slack_links.created_at ELSE excluded.created_at END
		WHERE inbox_slack_links.state = excluded.state AND (inbox_slack_links.nonce NOT LIKE '`+autoNonce+`%' OR inbox_slack_links.nonce_expires_at <= ?)
		RETURNING nonce`,
		l.UserID, l.TeamID, l.SlackUserID, l.SlackName, l.ChannelID, linkPending, l.Nonce, l.NonceExpires, l.CreatedAt, now, now, now, now).Scan(&nonce)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return nonce, err
}

// openQuestion says in SQL that a link has a question in Slack that waits for
// its answer. One of which nobody knows whether Slack has it (no confirm_ts)
// counts for a short time only. Its arguments are openArgs.
const openQuestion = `inbox_slack_links.nonce NOT LIKE '` + autoNonce + `%' AND inbox_slack_links.nonce_expires_at > ?
	AND (inbox_slack_links.confirm_ts <> '' OR inbox_slack_links.created_at > ?)`

func (s *Service) openArgs() []any {
	return []any{s.now().UnixMilli(), s.now().Add(-autoClaim).UnixMilli()}
}

var errAccountTaken = errors.New("this Slack account is already connected to another toolyard account")

// confirmLink makes the pending link with this nonce active. Only the Slack
// account that the Connect message went to can confirm it, for an active person
// who still has the email address that the message names (a button of the first
// version carries none: email is empty), while the channel is on with the app
// that c was read from.
func (s *Service) confirmLink(ctx context.Context, c *config, teamID, slackUserID, nonce, email string) (*link, error) {
	if nonce == "" {
		return nil, nil
	}
	now := s.now().UnixMilli()
	res, err := s.db.ExecContext(ctx, `UPDATE inbox_slack_links SET state = ?, nonce = '', nonce_expires_at = 0, confirmed_at = ?
		WHERE team_id = ? AND slack_user_id = ? AND nonce = ? AND nonce_expires_at > ? AND state = ?
			AND EXISTS (SELECT 1 FROM users u WHERE u.id = inbox_slack_links.user_id AND u.status = ? AND ? IN ('', u.email))
			AND `+appOn,
		append([]any{linkActive, now, teamID, slackUserID, nonce, now, linkPending, identity.StatusActive, email}, c.appArgs()...)...)
	if store.IsUniqueViolation(err) {
		return nil, errAccountTaken
	}
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return nil, err
	}
	return s.linkBy(ctx, teamID, slackUserID)
}

// claim stores the pending link l of autoConnect, whose nonce_expires_at is
// how long this try has it for itself. It reports false when somebody else is
// at it: another try, or a question that is open. It never drops the nonce of
// an earlier try that l does not know: Slack can have the message of that try.
func (s *Service) claim(ctx context.Context, l *link) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO inbox_slack_links(user_id, team_id, slack_user_id, slack_name, channel_id, state, nonce, nonce_expires_at, created_at)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(user_id) DO UPDATE SET team_id = excluded.team_id, slack_user_id = excluded.slack_user_id, slack_name = excluded.slack_name,
			channel_id = excluded.channel_id, nonce = excluded.nonce, confirm_ts = '', nonce_expires_at = excluded.nonce_expires_at, created_at = excluded.created_at
		WHERE inbox_slack_links.state = excluded.state AND NOT (`+openQuestion+`) AND (inbox_slack_links.nonce NOT LIKE '`+autoNonce+`%'
			OR inbox_slack_links.nonce_expires_at <= ? AND (inbox_slack_links.nonce = excluded.nonce OR inbox_slack_links.channel_id <> excluded.channel_id))`,
		append(append([]any{l.UserID, l.TeamID, l.SlackUserID, l.SlackName, l.ChannelID, linkPending, l.Nonce, l.NonceExpires, l.CreatedAt}, s.openArgs()...), s.now().UnixMilli())...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// release ends the claim of a try that did not work. The row stays: its nonce
// finds the message, when Slack has it.
func (s *Service) release(ctx context.Context, l *link) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, `UPDATE inbox_slack_links SET nonce_expires_at = 0 WHERE user_id = ? AND nonce = ? AND state = ?`, l.UserID, l.Nonce, linkPending); err != nil {
		s.log.Warn("a try to connect a person was not ended", "user", l.UserID, "err", err)
	}
}

// activate makes the pending link l of autoConnect active, now that the
// person has the message ts about it. It returns errStopped when toolyard may
// not connect them any more: they said no, are blocked, or have another email
// address than the one their Slack account was found by, or an admin turned it
// off or changed the app that c was read from.
func (s *Service) activate(ctx context.Context, c *config, l *link, email, ts string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE inbox_slack_links SET state = ?, nonce = '', nonce_expires_at = 0, confirm_ts = ?, confirmed_at = ?
		WHERE user_id = ? AND nonce = ? AND state = ? AND EXISTS (SELECT 1 FROM users u WHERE u.id = inbox_slack_links.user_id AND u.email = ? AND `+autoWho+`)
			AND `+autoOn,
		append([]any{linkActive, ts, s.now().UnixMilli(), l.UserID, l.Nonce, linkPending, email}, c.autoArgs()...)...)
	if store.IsUniqueViolation(err) {
		return errAccountTaken
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return errStopped
	}
	return nil
}

// forget deletes the links that where selects, and remembers that their
// people said no: toolyard does not connect them by itself (auto.go). userID,
// when set, said no also without a link. A person who is connected after that,
// with another Slack account, said no to something old: it does not count. It
// returns the deleted links, and whether a no counts.
func (s *Service) forget(ctx context.Context, userID, where string, args ...any) (gone []*link, counts bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `DELETE FROM inbox_slack_links WHERE `+where+` RETURNING `+linkColumns, args...)
	if err != nil {
		return nil, false, err
	}
	people := map[string]bool{}
	if userID != "" {
		people[userID] = true
	}
	for rows.Next() {
		l, err := scanLink(rows)
		if err != nil {
			rows.Close()
			return nil, false, err
		}
		gone = append(gone, l)
		people[l.UserID] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	for id := range people {
		res, err := tx.ExecContext(ctx, `INSERT INTO inbox_slack_optouts(user_id, created_at) SELECT u.id, CAST(? AS BIGINT) FROM users u
			WHERE u.id = ? AND NOT EXISTS (SELECT 1 FROM inbox_slack_links l WHERE l.user_id = u.id AND l.state = ?)
			ON CONFLICT(user_id) DO UPDATE SET created_at = excluded.created_at`, s.now().UnixMilli(), id, linkActive)
		if err != nil {
			return nil, false, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, false, err
		}
		counts = counts || n > 0
	}
	return gone, counts, tx.Commit()
}

// refuseLink deletes the pending link with this nonce.
func (s *Service) refuseLink(ctx context.Context, teamID, slackUserID, nonce string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM inbox_slack_links WHERE team_id = ? AND slack_user_id = ? AND nonce = ? AND nonce <> '' AND state = ?`, teamID, slackUserID, nonce, linkPending)
	return err
}

// ---- messages ----

type msg struct {
	ID, UserID, Kind, RequestID, Reason, ChannelID, TS string
	RequestIDs                                         []string
	SyncedAt, TriedAt                                  int64
	Attempts                                           int
	CreatedAt                                          int64
	Pictures                                           int // 1: some are due
	// PictureTries is the failed tries of each picture by its blob, or
	// pictureDone.
	PictureTries map[string]int
}

const msgColumns = `m.id, m.user_id, m.kind, m.request_id, m.request_ids, m.reason, m.channel_id, m.ts, m.synced_at, m.tried_at, m.attempts, m.created_at, m.pictures, m.picture_tries`

// messages reads the message rows that where selects, of people who are
// connected and may sign in: the messages of the others wait until they are
// back. A message that went, or can have gone, to the conversation with another
// Slack account or another app waits too. The rows are read in full before the
// caller works on them: SQLite has one connection.
func (s *Service) messages(ctx context.Context, where string, args ...any) ([]msg, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+msgColumns+` FROM inbox_slack_messages m
		JOIN users u ON u.id = m.user_id AND u.status = ?
		JOIN inbox_slack_links l ON l.user_id = m.user_id AND l.state = ? AND m.channel_id IN ('', l.channel_id) `+where,
		append([]any{identity.StatusActive, linkActive}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []msg
	for rows.Next() {
		var m msg
		var ids, tries string
		if err := rows.Scan(&m.ID, &m.UserID, &m.Kind, &m.RequestID, &ids, &m.Reason, &m.ChannelID, &m.TS, &m.SyncedAt, &m.TriedAt, &m.Attempts, &m.CreatedAt, &m.Pictures, &tries); err != nil {
			return nil, err
		}
		if ids != "" {
			_ = json.Unmarshal([]byte(ids), &m.RequestIDs)
		}
		m.PictureTries = map[string]int{}
		if tries != "" {
			_ = json.Unmarshal([]byte(tries), &m.PictureTries)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Service) queueCard(ctx context.Context, userID, requestID, reason string) error {
	return s.queue(ctx, userID, kindCard, requestID, "", reason)
}

func (s *Service) queueDigest(ctx context.Context, userID string, requestIDs []string) error {
	ids, err := json.Marshal(requestIDs)
	if err != nil {
		return err
	}
	return s.queue(ctx, userID, kindDigest, "", string(ids), "digest")
}

func (s *Service) queue(ctx context.Context, userID, kind, requestID, requestIDs, reason string) error {
	id, err := uuid.NewV7() // sorts by time: messages go out in this order
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO inbox_slack_messages(id, user_id, kind, request_id, request_ids, reason, created_at) VALUES (?,?,?,?,?,?,?)`,
		"sm_"+id.String(), userID, kind, requestID, requestIDs, reason, s.now().UnixMilli())
	return err
}

// hasCard reports whether the person has a card of this item that is in the
// conversation l, or that waits to be sent there.
func (s *Service) hasCard(ctx context.Context, l *link, requestID string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_slack_messages WHERE user_id = ? AND request_id = ? AND state IN (?, ?) AND channel_id IN ('', ?)`,
		l.UserID, requestID, msgPending, msgSent, l.ChannelID).Scan(&n)
	return n > 0, err
}

// hasNewerCard reports whether a later card of the same item is in the
// conversation channel, or (with waiting) waits to be sent there.
func (s *Service) hasNewerCard(ctx context.Context, m msg, channel string, waiting bool) (bool, error) {
	also := msgSent
	if waiting {
		also = msgPending
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox_slack_messages WHERE user_id = ? AND request_id = ? AND kind = ? AND id > ?
		AND state IN (?, ?) AND channel_id IN ('', ?)`,
		m.UserID, m.RequestID, kindCard, m.ID, msgSent, also, channel).Scan(&n)
	return n > 0, err
}

func (s *Service) setMsg(ctx context.Context, id, set string, args ...any) error {
	_, err := s.db.ExecContext(ctx, `UPDATE inbox_slack_messages SET `+set+` WHERE id = ?`, append(args, id)...)
	return err
}

// ---- whose item it is ----

// owner is the person an item belongs to: the rule of the Inbox page (the
// owner of the agent; toolyard's own items name their person; an item of the
// old approvals keeps its first owner). "" when nobody owns it.
func (s *Service) owner(ctx context.Context, r *inbox.Request) (string, error) {
	var uid sql.NullString
	var err error
	if r.ExecutionMode == "legacy" {
		err = s.db.QueryRowContext(ctx, `SELECT owner_user_id FROM legacy_inbox_owners WHERE request_id = ?`, r.ID).Scan(&uid)
	} else if u, ok := inbox.SystemAgentUser(r.AgentID); ok {
		return u, nil
	} else {
		err = s.db.QueryRowContext(ctx, `SELECT owner_user FROM agents WHERE id = ?`, r.AgentID).Scan(&uid)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return uid.String, err
}

// ownedBy is the rule of owner in SQL: request r belongs to the person that
// the column user names.
func ownedBy(user string) string {
	return `(EXISTS (SELECT 1 FROM legacy_inbox_owners o WHERE o.request_id = r.id AND o.owner_user_id = ` + user + `)
	OR NOT EXISTS (SELECT 1 FROM legacy_inbox_owners o WHERE o.request_id = r.id)
		AND (r.agent_id = '` + inbox.SystemAgentID("") + `' || ` + user + ` OR EXISTS (SELECT 1 FROM agents a WHERE a.id = r.agent_id AND a.owner_user = ` + user + `)))`
}

// senders are the agent IDs whose items a person may see.
func (s *Service) senders(ctx context.Context, userID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM agents WHERE owner_user = ? UNION SELECT agent_id FROM legacy_inbox_owners WHERE owner_user_id = ?`, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{inbox.SystemAgentID(userID)}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// open lists a person's open items, newest first.
func (s *Service) open(ctx context.Context, userID string) ([]inbox.Request, error) {
	ids, err := s.senders(ctx, userID)
	if err != nil {
		return nil, err
	}
	rs, err := s.inbox.List(ctx, inbox.ListFilter{Open: true, AgentIDs: ids, Limit: 500})
	if err != nil {
		return nil, err
	}
	out := rs[:0]
	for i := range rs {
		uid, err := s.owner(ctx, &rs[i])
		if err != nil {
			return nil, err // a list without this item would look complete
		}
		if uid == userID {
			out = append(out, rs[i])
		}
	}
	return out, nil
}

// openSignature changes whenever the person's open items change.
func (s *Service) openSignature(ctx context.Context, userID string) (string, error) {
	ids, err := s.senders(ctx, userID)
	if err != nil {
		return "", err
	}
	args := []any{inbox.StatusPending}
	for _, id := range ids {
		args = append(args, id)
	}
	var sig string
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) || ':' || COALESCE(SUM(updated_at), 0) FROM inbox_requests WHERE status = ? AND agent_id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...).Scan(&sig)
	return sig, err
}

// itemState is when an update last changed, whose it is, and whether it is
// open.
type itemState struct {
	at    int64
	owner string
	open  bool
}

// itemStates reads the state of these updates. A deleted one is not in it.
func (s *Service) itemStates(ctx context.Context, ids []string) (map[string]itemState, error) {
	out := make(map[string]itemState, len(ids))
	for part := range slices.Chunk(ids, 400) {
		args := make([]any, len(part))
		for i, id := range part {
			args[i] = id
		}
		rows, err := s.db.QueryContext(ctx, `SELECT r.id, r.updated_at, r.status, r.agent_id, COALESCE((SELECT a.owner_user FROM agents a WHERE a.id = r.agent_id), '')
			FROM inbox_requests r WHERE r.id IN (?`+strings.Repeat(",?", len(part)-1)+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, status, agent string
			var st itemState
			if err := rows.Scan(&id, &st.at, &status, &agent, &st.owner); err != nil {
				rows.Close()
				return nil, err
			}
			if u, ok := inbox.SystemAgentUser(agent); ok {
				st.owner = u
			}
			st.open = status == inbox.StatusPending
			out[id] = st
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

const day = 24 * time.Hour
