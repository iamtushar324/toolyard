-- 0082: toolyard connects people to Slack by itself (internal/inboxslack,
-- auto.go; the setting slack_auto_connect).
--
-- inbox_slack_optouts (one row per person who said no): toolyard does not
-- connect them by itself. Written when they disconnect, or refuse to
-- connect; deleted when they press Connect on the dashboard. It stays when
-- an admin removes the Slack app.
--   user_id     the toolyard person
--   created_at  Unix ms
--
-- inbox_slack_links has two new cases, with no change of its columns: a
-- 'pending' link whose nonce starts with 'auto-' waits for the message that
-- tells the person, not for a press; and an 'active' link can have been made
-- without a press (audit event inbox.slack.auto_connect).
--
-- Same schema as migrations/postgres/0082_inbox_slack_auto.sql.
-- Rollback: an older binary ignores the table and the setting, and connects
-- nobody by itself. The accounts that are connected stay connected.
CREATE TABLE IF NOT EXISTS inbox_slack_optouts (
    user_id    TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    created_at INTEGER NOT NULL
);
