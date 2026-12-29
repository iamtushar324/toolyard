-- 0081: the Slack channel of the Inbox (internal/inboxslack).
--
-- inbox_slack_links (one row per person who connected, or is connecting,
-- their own Slack account):
--   user_id        the toolyard person
--   team_id, slack_user_id, slack_name  the Slack account
--   channel_id     the direct message between the app and that account
--   state          'pending' until the person presses Connect in Slack,
--                  then 'active'; only an active link receives cards and
--                  decides
--   nonce, nonce_expires_at, confirm_ts  the open Connect message
--   skip_passkey   1: the person allowed high-risk calls from Slack
--                  without their passkey (set in the dashboard only)
--   home_seen_at, home_shown  when they last opened the app's Home tab,
--                  and a signature of what it shows
--   created_at, confirmed_at  Unix ms
-- One Slack account decides for one person: the unique index on active
-- links.
--
-- inbox_slack_messages (one row per message with Inbox items in it). The
-- rows stay when the person disconnects: the messages follow their items
-- again when the same account is back. Columns:
--   kind         'card' (one item) or 'digest' (several updates)
--   request_id   the card's item, '' for a digest
--   request_ids  the digest's items (JSON list), '' for a card
--   reason       why it is sent: new, reminder, snooze_end, digest
--   channel_id   the conversation it goes to, '' before the first try
--   tried_at     when Slack was last asked to put it there, 0 before that:
--                the message can be there although the answer got lost
--   ts           Slack's id of it in that conversation, '' before it is sent
--   state        'pending' (to send), 'sent' (follows its item), 'done'
--                (shows the outcome; not touched again), 'failed'
--   synced_at    the item's updated_at that the message shows
--   pictures, pictures_at, picture_tries  the item's pictures go to the
--                message's thread: 1 when one is due, when to try next, and
--                the failed tries of each picture (JSON object by blob; -1
--                for one that is there or was given up)
--   attempts, next_at, error  retries
-- Rows that are done or failed, or in a conversation that is not connected,
-- are deleted after 30 days.
--
-- Same schema as migrations/postgres/0081_inbox_slack.sql.
-- Rollback: an older binary ignores both tables and sends nothing to
-- Slack; the messages already there keep their buttons, which then do
-- nothing. Drop the tables by hand after the rollback if wanted.
CREATE TABLE IF NOT EXISTS inbox_slack_links (
    user_id          TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    team_id          TEXT NOT NULL,
    slack_user_id    TEXT NOT NULL,
    slack_name       TEXT NOT NULL DEFAULT '',
    channel_id       TEXT NOT NULL,
    state            TEXT NOT NULL CHECK (state IN ('pending', 'active')),
    nonce            TEXT NOT NULL DEFAULT '',
    nonce_expires_at INTEGER NOT NULL DEFAULT 0,
    confirm_ts       TEXT NOT NULL DEFAULT '',
    skip_passkey     INTEGER NOT NULL DEFAULT 0,
    home_seen_at     INTEGER NOT NULL DEFAULT 0,
    home_shown       TEXT NOT NULL DEFAULT '',
    created_at       INTEGER NOT NULL,
    confirmed_at     INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_inbox_slack_links_account ON inbox_slack_links(team_id, slack_user_id) WHERE state = 'active';

CREATE TABLE IF NOT EXISTS inbox_slack_messages (
    id          TEXT PRIMARY KEY,
    user_id     TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind        TEXT NOT NULL CHECK (kind IN ('card', 'digest')),
    request_id  TEXT NOT NULL DEFAULT '',
    request_ids TEXT NOT NULL DEFAULT '',
    reason      TEXT NOT NULL DEFAULT '',
    channel_id  TEXT NOT NULL DEFAULT '',
    ts          TEXT NOT NULL DEFAULT '',
    state       TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'sent', 'done', 'failed')),
    synced_at   INTEGER NOT NULL DEFAULT 0,
    pictures    INTEGER NOT NULL DEFAULT 0,
    pictures_at INTEGER NOT NULL DEFAULT 0,
    picture_tries TEXT NOT NULL DEFAULT '',
    tried_at    INTEGER NOT NULL DEFAULT 0,
    attempts    INTEGER NOT NULL DEFAULT 0,
    next_at     INTEGER NOT NULL DEFAULT 0,
    error       TEXT NOT NULL DEFAULT '',
    created_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_inbox_slack_messages_state ON inbox_slack_messages(state, next_at);
CREATE INDEX IF NOT EXISTS idx_inbox_slack_messages_request ON inbox_slack_messages(request_id, user_id);
