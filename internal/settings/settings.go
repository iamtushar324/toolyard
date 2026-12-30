// Package settings is a tiny key/value store backed by SQLite for
// system-wide toolyard configuration. Values are persisted as JSON so we can
// store booleans / strings / small structs uniformly. An in-memory cache is
// kept on top so the tool-filter hot path doesn't touch the DB on every
// tools/list.
package settings

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/cluster"
	"github.com/tusharbhardwaj/toolyard/internal/store"
)

// Known keys.
const (
	// SurfaceMode controls which tools the agent sees in tools/list.
	// One of "full" | "top_n" | "router_only". Defaults to "full".
	SurfaceMode = "surface_mode"
	// TopNCount is how many additional tools (beyond the pinned set) to
	// surface to each agent when surface_mode is "top_n". Default 20.
	TopNCount = "top_n_count"
	// TopNPersonalizeAfter is the per-agent total-call threshold that
	// switches an agent from the cold-start "overall top-N" to its own
	// "personal top-N." Default 100.
	TopNPersonalizeAfter = "top_n_personalize_after"

	// RouterOnlyMode is kept as a virtual alias for back-compat: writes are
	// translated into surface_mode = "router_only" / "full" and reads
	// reflect surface_mode == "router_only".
	RouterOnlyMode = "router_only_mode"

	// AutoApprovalEnabled toggles the auto-approval engine on/off globally.
	// Default false — the operator opts in once they're comfortable with
	// the audit trail.
	AutoApprovalEnabled = "auto_approval_enabled"
	// AutoApprovalPatternMinApprovals: how many human approvals (with zero
	// denials) of an exact (agent, fingerprint) pair are required before a
	// pattern rule will fire. Default 10.
	AutoApprovalPatternMinApprovals = "auto_approval_pattern_min_approvals"
	// AutoApprovalCooloffDays: a denial of a fingerprint locks any matching
	// auto-rule out of firing for this many days. Default 30.
	AutoApprovalCooloffDays = "auto_approval_cooloff_days"
	// AutoApprovalRateLimitPerHour: hard cap on auto-decisions per agent per
	// hour. Once tripped, the bus falls back to human approvals until the
	// hour rolls over. Default 100.
	AutoApprovalRateLimitPerHour = "auto_approval_rate_limit_per_hour"

	// MetricsRetentionDays: how many days of call_events to keep before the
	// retention compactor purges. Default 90.
	MetricsRetentionDays = "metrics_retention_days"
	// EventsRetentionDays: how many days of Events Hub rows to keep before the
	// events retention purger removes acked+synced rows (hard floor at 4×).
	// Default 90.
	EventsRetentionDays = "events_retention_days"
	// AnomalyRateZScore: how many standard deviations above the trailing
	// 7-day baseline triggers a rate_spike anomaly. Default 3.
	AnomalyRateZScore = "anomaly_rate_z_score"

	// Deprecated: prices come from the public model catalog. These legacy
	// keys are hidden and reject writes; stored values stay for rollback.
	CostInputUsdPerM  = "cost_input_usd_per_m"
	CostOutputUsdPerM = "cost_output_usd_per_m"

	// Telegram chat-approval channel keys. TelegramBotToken stores the
	// sealbox-encrypted bot token (classified secret: write-only via the
	// chat/configure endpoint, never returned by All/Patch). The rest are
	// plain operational state managed by the channel + poller.
	TelegramEnabled      = "telegram_enabled"
	TelegramBotToken     = "telegram_bot_token"
	TelegramBotUsername  = "telegram_bot_username"
	TelegramChatID       = "telegram_chat_id"
	TelegramUserID       = "telegram_user_id"
	TelegramUpdateOffset = "telegram_update_offset"
	// Slack channel of the Inbox (internal/inboxslack): the bot token and
	// the app-level (Socket Mode) token, sealed with secrets.key, and what
	// Slack said they belong to. They are internal keys: only
	// /v1/chat/slack/ writes them, and All never returns them.
	SlackEnabled   = "slack_enabled"
	SlackBotToken  = "slack_bot_token"
	SlackAppToken  = "slack_app_token"
	SlackTeamID    = "slack_team_id"
	SlackTeamName  = "slack_team_name"
	SlackAppID     = "slack_app_id"
	SlackBotUserID = "slack_bot_user_id"
	// SlackAutoConnect: toolyard connects each member to the Slack account
	// with their email address, with no press (inboxslack/auto.go).
	SlackAutoConnect = "slack_auto_connect"
	// ChatIncludeDetails gates whether approval reason + args appear in chat
	// messages (default true).
	ChatIncludeDetails = "chat_include_details"

	// ApprovalMode decides what happens when an agent calls a restricted
	// tool without a grant. "execute" (default) queues an approval and runs
	// the call when the owner approves. "inbox" runs nothing and coaches
	// the agent to send an inbox.request instead.
	ApprovalMode = "approval_mode"
	// InboxJudgeEnabled turns on the judge model that compares each tool
	// call with the agent's own description. Default false; needs
	// GEMINI_API_KEY.
	InboxJudgeEnabled = "inbox_judge_enabled"
	// InboxJudgeModel overrides the judge's Gemini model.
	InboxJudgeModel = "inbox_judge_model"
	// InboxSnapshotEnabled makes toolyard copy linked media when a request
	// is sent. Default true.
	InboxSnapshotEnabled = "inbox_snapshot_enabled"
	// InboxV3Enabled accepts schema_version 3 Inbox items. Default true;
	// an operator turns it off while replicas older than v0.1 still run
	// (docs/self-hosting.md, rolling upgrades).
	InboxV3Enabled = "inbox_v3_enabled"
	// InboxHostingNote tells agents where to host files (inbox.guide
	// topic "hosting").
	InboxHostingNote = "inbox_hosting_note"
	// CallbackMaxReceivers caps each agent's active callback receivers.
	// Default 500 (callbacks.DefaultMaxReceiversPerAgent).
	CallbackMaxReceivers = "callback_max_receivers_per_agent"
	// SkillsTrustedGitHubOwners is a comma list of GitHub owners whose
	// repositories a new skill source syncs in mode auto by default (the
	// others default to review; docs/skills-hub.md). Default empty.
	SkillsTrustedGitHubOwners = "skills_trusted_github_owners"
	// SkillsGitHubToken holds the skills hub's instance-wide default
	// GitHub read token, sealed with secrets.key (internal/skillhub
	// github_access.go). It is an internal key: never returned by All,
	// refused by Patch and Reveal; only PUT /v1/skills/admin/github-token
	// writes it.
	SkillsGitHubToken = "skills_github_token"
	// SkillsChangeAllowBuildFiles lets an agent's skill change proposal
	// write CI or build configuration (a Makefile, package.json, a
	// workflow file, ...) that sits directly in the skill's own folder.
	// Default false: every such path is refused (docs/skills-hub.md,
	// change proposals).
	SkillsChangeAllowBuildFiles = "skills_change_allow_build_files"

	// Inbox attention (when the phone buzzes; inbox-spec.md §6).
	//
	// InboxNowPerHour is each agent's budget of `now` requests per hour;
	// beyond it requests are lowered to `soon`. Default 3.
	InboxNowPerHour = "inbox_now_per_hour"
	// InboxQuietHours is "HH:MM-HH:MM" in InboxTimezone, or "" for none.
	InboxQuietHours = "inbox_quiet_hours"
	// InboxQuietAllow lists tools (comma-separated; "deploy.*" matches a
	// prefix) whose `now` requests may break through quiet hours.
	InboxQuietAllow = "inbox_quiet_allow"
	// InboxDigestTimes is a comma-separated list of "HH:MM" digest slots.
	InboxDigestTimes = "inbox_digest_times"
	// InboxTimezone is the owner's IANA time zone for quiet hours and
	// digests. Empty means the server's.
	InboxTimezone = "inbox_timezone"
	// InboxPushDetails puts request titles and summaries in pushes (they
	// transit third-party push services). Default false.
	InboxPushDetails = "inbox_push_details"
	// InboxVoiceEnabled makes toolyard record each request's voice note
	// server-side with the selected provider. Default false: the
	// browser speaks the script.
	InboxVoiceEnabled = "inbox_voice_enabled"
	// InboxVoiceName is the Gemini prebuilt voice (default "Kore").
	InboxVoiceName         = "inbox_voice_name"
	InboxVoiceProvider     = "inbox_voice_provider"
	InboxElevenLabsVoiceID = "inbox_elevenlabs_voice_id"
	InboxElevenLabsModel   = "inbox_elevenlabs_model"
	ElevenLabsAPIKey       = "elevenlabs_api_key"
)

// Approval modes.
const (
	ApprovalModeExecute = "execute"
	ApprovalModeInbox   = "inbox"
)

// secretKeys lists settings whose values must not flow back through the
// generic GET /v1/settings response. Reads of these keys go through the
// dedicated Reveal() path so the dashboard can present a "show once"
// rotation flow with audit logging instead of a static token sitting in
// every page response.
var secretKeys = map[string]struct{}{
	TelegramBotToken: {},
	ElevenLabsAPIKey: {},
}

// retiredKeys are settings toolyard no longer uses whose rows may still be
// stored. All never returns them and Patch refuses them: clickhouse_password
// was the password of the removed ClickHouse lake.
var retiredKeys = map[string]struct{}{
	"clickhouse_password": {},
}

// internalKeys are settings that only their own feature reads and writes,
// through its own endpoint: All never returns them, and Patch refuses
// them. They are not secret keys, so Reveal refuses them too.
var internalKeys = map[string]struct{}{
	SkillsGitHubToken: {},
	SlackEnabled:      {},
	SlackBotToken:     {},
	SlackAppToken:     {},
	SlackTeamID:       {},
	SlackTeamName:     {},
	SlackAppID:        {},
	SlackBotUserID:    {},
	SlackAutoConnect:  {},
}

// isInternalKey reports whether key is one of internalKeys.
func isInternalKey(key string) bool {
	_, ok := internalKeys[key]
	return ok
}

// isRetiredKey reports whether key is one of retiredKeys.
func isRetiredKey(key string) bool {
	_, ok := retiredKeys[key]
	return ok
}

// IsSecretKey reports whether key is classified as a secret.
func IsSecretKey(key string) bool {
	_, ok := secretKeys[key]
	return ok
}

// Surface modes.
const (
	SurfaceFull       = "full"
	SurfaceTopN       = "top_n"
	SurfaceRouterOnly = "router_only"
)

type Service struct {
	db *store.DB

	mu    sync.RWMutex
	cache map[string]json.RawMessage

	// cluster, when it spans several nodes, carries every write to the
	// other replicas' caches (SetCluster, cluster.go).
	cluster *cluster.Cluster
}

func New(ctx context.Context, db *store.DB) (*Service, error) {
	s := &Service{db: db, cache: map[string]json.RawMessage{}}
	if err := s.reloadAll(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Service) reloadAll(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT key, value FROM system_settings`)
	if err != nil {
		return err
	}
	defer rows.Close()
	cache := map[string]json.RawMessage{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return err
		}
		cache[k] = json.RawMessage(v)
	}
	// A read that stopped half-way keeps the last good cache.
	if err := rows.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.cache = cache
	s.mu.Unlock()
	return nil
}

// All returns a snapshot of every setting (decoded to interface{}). Used by
// the dashboard's GET /v1/settings. The result also fills in defaults +
// the virtual router_only_mode alias derived from surface_mode.
//
// Secret keys (see secretKeys) are not returned by value — instead a
// companion `<key>_present` boolean is included so the UI can render
// status without ever pulling the cleartext into a normal response.
// Use Reveal() to fetch the value for an explicit one-shot rotation flow.
func (s *Service) All(ctx context.Context) (map[string]any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]any, len(s.cache))
	for k, v := range s.cache {
		if k == CostInputUsdPerM || k == CostOutputUsdPerM || isRetiredKey(k) || isInternalKey(k) {
			continue
		}
		if IsSecretKey(k) {
			// Emit only the presence flag. A non-empty JSON string ("..."
			// is at minimum 2 bytes) means the operator has set it.
			out[k+"_present"] = len(v) > 2
			continue
		}
		var x any
		if err := json.Unmarshal(v, &x); err != nil {
			out[k] = string(v)
			continue
		}
		out[k] = x
	}
	// Always emit *_present for known secret keys so the UI can show a
	// "Not set" state without a separate request.
	for k := range secretKeys {
		flag := k + "_present"
		if _, ok := out[flag]; !ok {
			out[flag] = false
		}
	}
	// Defaults for the keys the UI expects to be present.
	if _, ok := out[SurfaceMode]; !ok {
		out[SurfaceMode] = SurfaceFull
	}
	if _, ok := out[TopNCount]; !ok {
		out[TopNCount] = float64(20)
	}
	if _, ok := out[TopNPersonalizeAfter]; !ok {
		out[TopNPersonalizeAfter] = float64(100)
	}
	if _, ok := out[ApprovalMode]; !ok {
		out[ApprovalMode] = ApprovalModeExecute
	}
	if _, ok := out[InboxSnapshotEnabled]; !ok {
		out[InboxSnapshotEnabled] = true
	}
	if _, ok := out[InboxV3Enabled]; !ok {
		out[InboxV3Enabled] = true
	}
	if _, ok := out[InboxJudgeEnabled]; !ok {
		out[InboxJudgeEnabled] = false
	}
	if _, ok := out[InboxNowPerHour]; !ok {
		out[InboxNowPerHour] = float64(3)
	}
	if _, ok := out[InboxQuietHours]; !ok {
		out[InboxQuietHours] = ""
	}
	if _, ok := out[InboxQuietAllow]; !ok {
		out[InboxQuietAllow] = ""
	}
	if _, ok := out[InboxDigestTimes]; !ok {
		out[InboxDigestTimes] = "09:30,13:30,18:30"
	}
	if _, ok := out[InboxTimezone]; !ok {
		out[InboxTimezone] = ""
	}
	if _, ok := out[InboxPushDetails]; !ok {
		out[InboxPushDetails] = false
	}
	if _, ok := out[InboxVoiceEnabled]; !ok {
		out[InboxVoiceEnabled] = false
	}
	if _, ok := out[SkillsTrustedGitHubOwners]; !ok {
		out[SkillsTrustedGitHubOwners] = ""
	}
	if _, ok := out[SkillsChangeAllowBuildFiles]; !ok {
		out[SkillsChangeAllowBuildFiles] = false
	}
	// Virtual alias: keep router_only_mode boolean in sync for older callers.
	if mode, _ := out[SurfaceMode].(string); mode == SurfaceRouterOnly {
		out[RouterOnlyMode] = true
	} else {
		out[RouterOnlyMode] = false
	}
	return out, nil
}

// Reveal returns the cleartext value of a single setting. Intended for
// the dashboard's "show once" rotation flow on secret keys; for non-
// secret keys it's just GetString. Returns "" without error when the key
// is absent so the caller can distinguish empty from error.
func (s *Service) Reveal(_ context.Context, key string) (string, error) {
	if key == "" {
		return "", errors.New("key required")
	}
	s.mu.RLock()
	v, ok := s.cache[key]
	s.mu.RUnlock()
	if !ok {
		return "", nil
	}
	var str string
	if err := json.Unmarshal(v, &str); err != nil {
		return "", err
	}
	return str, nil
}

// GetString reads a string setting from the in-memory cache, returning
// fallback if missing or wrong type.
func (s *Service) GetString(key, fallback string) string {
	s.mu.RLock()
	v, ok := s.cache[key]
	s.mu.RUnlock()
	if !ok {
		return fallback
	}
	var str string
	if err := json.Unmarshal(v, &str); err != nil {
		return fallback
	}
	return str
}

// GetInt reads an integer setting from the in-memory cache.
func (s *Service) GetInt(key string, fallback int) int {
	s.mu.RLock()
	v, ok := s.cache[key]
	s.mu.RUnlock()
	if !ok {
		return fallback
	}
	var f float64
	if err := json.Unmarshal(v, &f); err != nil {
		return fallback
	}
	return int(f)
}

// SurfaceModeOrDefault returns the surface_mode value, with a
// router_only_mode alias fallback for back-compat. When surface_mode is set,
// it always wins.
func (s *Service) SurfaceModeOrDefault() string {
	mode := s.GetString(SurfaceMode, "")
	if mode == SurfaceFull || mode == SurfaceTopN || mode == SurfaceRouterOnly {
		return mode
	}
	if s.GetBool(RouterOnlyMode) {
		return SurfaceRouterOnly
	}
	return SurfaceFull
}

// GetFloat reads a numeric setting as float64.
func (s *Service) GetFloat(key string, fallback float64) float64 {
	s.mu.RLock()
	v, ok := s.cache[key]
	s.mu.RUnlock()
	if !ok {
		return fallback
	}
	var f float64
	if err := json.Unmarshal(v, &f); err != nil {
		return fallback
	}
	return f
}

// GetBool reads a boolean setting from the in-memory cache.
func (s *Service) GetBool(key string) bool {
	s.mu.RLock()
	v, ok := s.cache[key]
	s.mu.RUnlock()
	if !ok {
		return false
	}
	var b bool
	if err := json.Unmarshal(v, &b); err != nil {
		return false
	}
	return b
}

// GetBoolDefault reads a boolean setting, returning def when the key is unset
// (plain GetBool can't distinguish "unset" from "false").
func (s *Service) GetBoolDefault(key string, def bool) bool {
	s.mu.RLock()
	v, ok := s.cache[key]
	s.mu.RUnlock()
	if !ok {
		return def
	}
	var b bool
	if err := json.Unmarshal(v, &b); err != nil {
		return def
	}
	return b
}

// Set persists value (must be JSON-serializable) and updates the cache.
func (s *Service) Set(ctx context.Context, key string, value any) error {
	if key == CostInputUsdPerM || key == CostOutputUsdPerM {
		return errors.New("model prices are automatic and cannot be set manually")
	}
	if key == "" {
		return errors.New("key required")
	}
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO system_settings(key, value, updated_at) VALUES(?,?,?)
         ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		key, string(body), time.Now().UnixMilli()); err != nil {
		return err
	}
	s.mu.Lock()
	s.cache[key] = body
	s.mu.Unlock()
	s.publishChange(ctx)
	return nil
}

// Patch merges a map of {key: value} updates in one go, rolled back on error.
// router_only_mode is normalised into surface_mode at write time so older
// callers continue working. Secret keys are rejected here — they have to
// flow through their own endpoints and Reveal so the audit trail and
// reveal-once UX stay consistent. Retired keys are rejected too.
func (s *Service) Patch(ctx context.Context, updates map[string]any) error {
	for k := range updates {
		if k == CostInputUsdPerM || k == CostOutputUsdPerM {
			return errors.New("model prices are automatic and cannot be set manually")
		}
		if IsSecretKey(k) {
			return errors.New("secret keys are write-only via their own endpoints")
		}
		if isRetiredKey(k) {
			return errors.New("retired setting: " + k)
		}
		if isInternalKey(k) {
			return errors.New("this setting is written only by its own endpoint: " + k)
		}
	}
	return s.SetAll(ctx, normalise(updates), nil)
}

// SetAll persists several keys in one transaction and then updates the
// cache: a reader never sees half of them. also, when it is not nil, writes
// what belongs to them in the same transaction. Like Set it takes any key;
// what a caller may change is checked before it.
func (s *Service) SetAll(ctx context.Context, values map[string]any, also func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().UnixMilli()
	type row struct {
		k string
		b []byte
	}
	rows := make([]row, 0, len(values))
	for k, v := range values {
		body, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO system_settings(key, value, updated_at) VALUES(?,?,?)
             ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
			k, string(body), now); err != nil {
			return err
		}
		rows = append(rows, row{k, body})
	}
	if also != nil {
		if err := also(tx); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.mu.Lock()
	for _, r := range rows {
		s.cache[r.k] = r.b
	}
	s.mu.Unlock()
	s.publishChange(ctx)
	return nil
}

// normalise rewrites virtual / aliased keys into their canonical form.
//   - router_only_mode: true  -> surface_mode = router_only
//   - router_only_mode: false -> surface_mode = full (only when surface_mode
//     isn't already in the same patch)
//   - top_n_count / top_n_personalize_after: clamped to sane ranges so a
//     bad input can't brick the UI.
func normalise(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	// router_only_mode aliasing.
	if _, sm := out[SurfaceMode]; !sm {
		if v, ok := out[RouterOnlyMode]; ok {
			if b, _ := v.(bool); b {
				out[SurfaceMode] = SurfaceRouterOnly
			} else {
				out[SurfaceMode] = SurfaceFull
			}
		}
	}
	delete(out, RouterOnlyMode)
	// Clamp surface_mode to a known value.
	if v, ok := out[SurfaceMode]; ok {
		s, _ := v.(string)
		switch s {
		case SurfaceFull, SurfaceTopN, SurfaceRouterOnly:
		default:
			out[SurfaceMode] = SurfaceFull
		}
	}
	// Clamp approval_mode to a known value.
	if v, ok := out[ApprovalMode]; ok {
		if s, _ := v.(string); s != ApprovalModeInbox {
			out[ApprovalMode] = ApprovalModeExecute
		}
	}
	// Inbox attention settings: clamp or drop malformed values so a bad
	// patch can't silence or flood the owner's phone.
	if v, ok := out[InboxNowPerHour]; ok {
		n := toInt(v)
		if n < 1 {
			n = 1
		}
		if n > 60 {
			n = 60
		}
		out[InboxNowPerHour] = n
	}
	if v, ok := out[InboxQuietHours]; ok {
		s, _ := v.(string)
		s = strings.TrimSpace(s)
		if s != "" && !validClockRange(s) {
			delete(out, InboxQuietHours)
		} else {
			out[InboxQuietHours] = s
		}
	}
	if v, ok := out[InboxDigestTimes]; ok {
		s, _ := v.(string)
		var keep []string
		for _, p := range strings.Split(s, ",") {
			if p = strings.TrimSpace(p); validClock(p) && len(keep) < 8 {
				keep = append(keep, p)
			}
		}
		out[InboxDigestTimes] = strings.Join(keep, ",")
	}
	if v, ok := out[InboxTimezone]; ok {
		s, _ := v.(string)
		s = strings.TrimSpace(s)
		if s != "" {
			if _, err := time.LoadLocation(s); err != nil {
				delete(out, InboxTimezone)
				s = ""
			}
		}
		if _, still := out[InboxTimezone]; still {
			out[InboxTimezone] = s
		}
	}
	if v, ok := out[InboxQuietAllow]; ok {
		s, _ := v.(string)
		if len(s) > 1000 {
			s = s[:1000]
		}
		out[InboxQuietAllow] = strings.TrimSpace(s)
	}
	// Clamp top_n_count to [1, 200].
	if v, ok := out[TopNCount]; ok {
		n := toInt(v)
		if n < 1 {
			n = 1
		}
		if n > 200 {
			n = 200
		}
		out[TopNCount] = n
	}
	// Clamp top_n_personalize_after to [0, 1_000_000].
	if v, ok := out[TopNPersonalizeAfter]; ok {
		n := toInt(v)
		if n < 0 {
			n = 0
		}
		if n > 1_000_000 {
			n = 1_000_000
		}
		out[TopNPersonalizeAfter] = n
	}
	return out
}

func toInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		i, _ := x.Int64()
		return int(i)
	}
	return 0
}

// Compile-time check that the package compiles even if sql.ErrNoRows isn't
// referenced anywhere.
var _ = sql.ErrNoRows

// validClock accepts "H:MM" / "HH:MM".
func validClock(v string) bool {
	h, m, ok := strings.Cut(v, ":")
	if !ok || len(h) < 1 || len(h) > 2 || len(m) != 2 {
		return false
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	return err1 == nil && err2 == nil && hh >= 0 && hh <= 23 && mm >= 0 && mm <= 59
}

// validClockRange accepts "HH:MM-HH:MM" with distinct ends.
func validClockRange(v string) bool {
	a, b, ok := strings.Cut(v, "-")
	return ok && validClock(strings.TrimSpace(a)) && validClock(strings.TrimSpace(b)) && strings.TrimSpace(a) != strings.TrimSpace(b)
}
