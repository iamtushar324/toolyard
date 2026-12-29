// Package identity manages dashboard users (the owner, local password
// accounts and Clerk-linked staff, each with a role and a status), their
// sessions, and agent enrollment tokens. owner.go holds the owner rules.
package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/argon2"

	"github.com/tusharbhardwaj/toolyard/internal/store"
)

// usernameRE constrains usernames to "safe" identifier characters and a
// reasonable length. Prevents 1MB usernames that DoS argon2id and stops
// control-character / shell-metachar shenanigans in display contexts.
var usernameRE = regexp.MustCompile(`^[A-Za-z0-9._-]{2,64}$`)

// agentNameRE allows a slightly broader set since agent names show up in UI
// and audit only, never in shells. Parentheses let a name carry a short
// qualifier, e.g. the "T3 Code (bkt3)" agent /v1/connect/t3 creates.
var agentNameRE = regexp.MustCompile(`^[A-Za-z0-9 ._:()-]{1,64}$`)

// MinPasswordLen — picked to match the OWASP "memorized secret" baseline.
// Stronger ones welcome; we don't enforce upper cap to allow passphrases.
const MinPasswordLen = 10

var (
	ErrNoUser            = errors.New("no user configured")
	ErrUserExists        = errors.New("user already exists")
	ErrInvalidLogin      = errors.New("invalid username or password")
	ErrUserBlocked       = errors.New("user is blocked")
	ErrLastAdmin         = errors.New("cannot demote or block the last active admin")
	ErrInvalidRole       = errors.New("role must be admin or member")
	ErrInvalidStatus     = errors.New("status must be active or blocked")
	ErrEnrollNotFound    = errors.New("enrollment code not found or expired")
	ErrAgentTokenInvalid = errors.New("agent token invalid")
	ErrAgentNotFound     = errors.New("no such agent")
	// ErrIdentityAgent: the generic agent actions (rotate, disable, enable,
	// delete) refuse a user's identity agent; identitykeys owns its
	// lifecycle so the registry stays in step with the token.
	ErrIdentityAgent = errors.New("identity agent: manage it through the identity key")
	// ErrOAuthAgent: an OAuth client's agent (it has an mcp_oauth_grants
	// row) signs in with OAuth tokens only; it never gets a static token.
	ErrOAuthAgent = errors.New("oauth client agent: it signs in with OAuth; manage it on the Connected apps page")
	// ErrGuest: a guest's role is fixed. A guest becomes a member only by
	// joining the organisation (their next sign-in then clears the flag),
	// and never an admin or the owner.
	ErrGuest = errors.New("a guest cannot be made an admin, a member or the owner: invite them to the organisation instead")
	// ErrGuestAdmin: a guest invite matched an admin or the owner. An admin
	// is never quietly turned into a guest; demote them first.
	ErrGuestAdmin = errors.New("an admin or the owner cannot sign in as a guest")
)

// Agent kinds, mirroring the CHECK constraint on agents.kind. An identity
// agent is the one per user whose token is that person's identity key.
// AgentKindOAuthClient is not stored: an OAuth client's agent keeps the
// stored kind "agent", and its grant row (mcp_oauth_grants) is what makes
// it report AgentKindOAuthClient (ListAgents, the /mcp ingress, audit).
const (
	AgentKindAgent       = "agent"
	AgentKindIdentity    = "identity"
	AgentKindOAuthClient = "oauth_client"
)

// Roles and statuses, mirroring the CHECK constraints on users.
const (
	RoleAdmin  = "admin"
	RoleMember = "member"
	// RoleGuest is a person outside the organisation whom an admin invited
	// by email (guest_invites). It is not stored in users.role (that column
	// stays 'member', so an older binary sees a plain member and its
	// hourly sync blocks them as left_org): users.is_guest marks the row,
	// and scanUser reports it as this role. A guest reaches only the
	// servers, and the tools, of their invite (access.loadUserScope).
	RoleGuest     = "guest"
	StatusActive  = "active"
	StatusBlocked = "blocked"
	// Auth values reported on User: how the account signs in.
	AuthClerk    = "clerk"
	AuthPassword = "password"
)

type Service struct {
	db *store.DB
	// ownerEmail is the configured -owner-email (SetOwnerEmail): on an
	// install without an owner, only a sign-in with this address claims
	// the owner role, whichever route the sign-in came through.
	ownerEmail string
}

func New(db *store.DB) *Service { return &Service{db: db} }

type User struct {
	ID          string `json:"id"`
	Username    string `json:"username"`
	Email       string `json:"email,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	AvatarURL   string `json:"avatar_url,omitempty"`
	// Role: admin sees and manages everything; member manages only their
	// own agents and uses only the tool groups granted to them; guest is a
	// member from outside the organisation, limited to their invite.
	Role string `json:"role"`
	// Status: blocked users can't sign in, their sessions are revoked and
	// their agents stop authenticating.
	Status        string `json:"status"`
	BlockedReason string `json:"blocked_reason,omitempty"`
	// Auth is "clerk" when the row is linked to a Clerk user, else "password".
	Auth        string `json:"auth"`
	ClerkUserID string `json:"clerk_user_id,omitempty"`
	CreatedAt   int64  `json:"created_at"`
	LastSeenAt  int64  `json:"last_seen_at,omitempty"`
	// Owner marks the one person in charge of the install (owner.go):
	// always an active admin, never demoted or blocked, and the only one
	// who can transfer the role.
	Owner bool `json:"is_owner"`
}

// Label is how the person is shown: their display name, else their
// username. Audit rows and approvals record it as the decider's or
// owner's name.
func (u *User) Label() string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Username
}

// ClerkProfile is what a verified Clerk sign-in tells us about the person.
type ClerkProfile struct {
	ClerkUserID string
	Email       string
	DisplayName string
	AvatarURL   string
	// OrgRole is the person's role in the Clerk organisation (org:admin,
	// org:member, …). It only matters for a brand-new user on a store with
	// no active admin; see UpsertClerkUser.
	OrgRole string
	// NoBootstrap marks a route that only ever provisions members
	// (federation): the sign-in never makes anyone an admin or the owner,
	// whatever the store holds, and never claims by email.
	NoBootstrap bool
	// EmailUnverified: the caller could not confirm that Email is the
	// person's verified primary address. The sign-in then never links to
	// the primary account and never claims the owner role by email.
	EmailUnverified bool
	// Guest: the person is not in the organisation and an unexpired guest
	// invite for their verified primary Email admitted them. The row is
	// made (or kept) a guest: never an admin, never the owner, never
	// linked by email (as NoBootstrap). Without it a sign-in is an
	// organisation member's, and a row that was a guest becomes a plain
	// member: membership wins.
	Guest bool
}

// IsOrgAdminRole reports whether a Clerk organisation role is an admin
// role: "org:admin", or the legacy "admin" (bkt3's rule).
func IsOrgAdminRole(role string) bool {
	r := strings.ToLower(strings.TrimSpace(role))
	return r == "org:admin" || r == "admin"
}

// UserSummary is a User plus the counts the Users admin page shows.
type UserSummary struct {
	User
	AgentCount int `json:"agent_count"`
}

// userColumns is the SELECT list every user read shares (alias u); scanUser
// reads it in the same order.
const userColumns = `u.id, u.username, COALESCE(u.email,''), COALESCE(u.display_name,''), COALESCE(u.avatar_url,''),
	u.role, u.status, COALESCE(u.blocked_reason,''), COALESCE(u.clerk_user_id,''), u.created_at, COALESCE(u.last_seen_at,0),
	COALESCE(u.is_owner,0), COALESCE(u.is_guest,0)`

type rowScanner interface {
	Scan(dest ...any) error
}

// scanUser reads userColumns (plus any extra trailing columns) from row.
func scanUser(row rowScanner, extra ...any) (*User, error) {
	var u User
	var owner, guest int64
	dest := []any{&u.ID, &u.Username, &u.Email, &u.DisplayName, &u.AvatarURL,
		&u.Role, &u.Status, &u.BlockedReason, &u.ClerkUserID, &u.CreatedAt, &u.LastSeenAt, &owner, &guest}
	dest = append(dest, extra...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	u.Owner = owner == 1
	// A guest row stores role 'member' (RoleGuest). The owner and an admin
	// are never guests (UpsertClerkUser, SetRole and the transfers refuse),
	// and should a row ever hold both, the guest role wins, as in
	// access.loadUserScope: the smaller reach.
	if guest == 1 {
		u.Role = RoleGuest
	}
	u.Auth = AuthPassword
	if u.ClerkUserID != "" {
		u.Auth = AuthClerk
	}
	return &u, nil
}

type Agent struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Owner    string    `json:"owner"`
	LastSeen time.Time `json:"last_seen"`
	Disabled bool      `json:"disabled"`
	// Kind is AgentKindAgent for an enrolled agent, AgentKindIdentity for
	// the owner's identity key, AgentKindOAuthClient for an OAuth client's
	// agent (derived from its grant).
	Kind string `json:"kind"`
	// OwnerEmail, OwnerDisplayName and OwnerUsername describe the owner
	// row. VerifyAgentToken fills them from the same lookup that checks
	// the owner's status, so an ingress can name the person behind a call
	// without a second query. Empty when the owner row is gone.
	OwnerEmail       string `json:"owner_email,omitempty"`
	OwnerDisplayName string `json:"owner_display_name,omitempty"`
	OwnerUsername    string `json:"owner_username,omitempty"`
}

// OwnerName is how the owner is shown: their display name, else their
// username.
func (a *Agent) OwnerName() string {
	if a.OwnerDisplayName != "" {
		return a.OwnerDisplayName
	}
	return a.OwnerUsername
}

// DefaultRotateGrace is how long a rotated-away token keeps authenticating
// so a running agent isn't killed mid-task by a rotation.
const DefaultRotateGrace = 10 * time.Minute

// ---- argon2id password hashing -----------------------------------------------

// Argon2id cost. Bumped from time=2 to time=3 — within OWASP recommendations
// and on a modern desktop costs ~150ms per attempt, slow enough to throttle
// a guesser while remaining unobtrusive on legitimate logins.
const (
	argonTime    = 3
	argonMemory  = 64 * 1024
	argonThreads = 2
	argonKeyLen  = 32
	argonSaltLen = 16
)

func hashPassword(password string) string {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		panic(err)
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("argon2id$%d$%d$%d$%s$%s",
		argonTime, argonMemory, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key))
}

func verifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "argon2id" {
		return false
	}
	var t, m, p uint32
	if _, err := fmt.Sscanf(parts[1]+" "+parts[2]+" "+parts[3], "%d %d %d", &t, &m, &p); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, t, m, uint8(p), uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// ---- user management ---------------------------------------------------------

func (s *Service) HasUser(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Service) CreateUser(ctx context.Context, username, password string) (*User, error) {
	return s.CreateUserAs(ctx, username, password, "")
}

// CreateUserAs is CreateUser that also audits the new owner and admin as
// actorID (POST /v1/auth/setup passes ActorSetup), in the same transaction
// as the insert; actorID "" writes no audit row.
func (s *Service) CreateUserAs(ctx context.Context, username, password, actorID string) (*User, error) {
	if !usernameRE.MatchString(username) {
		return nil, errors.New("username must be 2-64 chars of [A-Za-z0-9._-]")
	}
	if len(password) < MinPasswordLen {
		return nil, fmt.Errorf("password must be at least %d characters", MinPasswordLen)
	}
	if len(password) > 1024 {
		return nil, errors.New("password too long")
	}
	// Cheap early answer before the slow password hash; the locked check
	// below is the one that counts.
	exists, err := s.HasUser(ctx)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, ErrUserExists
	}
	id := "u_" + uuid.NewString()
	// Stamp before the slow hash, as before: created_at orders users.
	now := time.Now().UnixMilli()
	hash := hashPassword(password)
	// The first (and only) password user is the owner and an admin. The
	// empty-store check and the insert share one transaction; on Postgres
	// the users table is locked against writers for it (SQLite's single
	// connection already serialises it), so two concurrent setups, or a
	// setup racing a first Clerk sign-in, cannot both see an empty store.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if s.db.Dialect.IsPostgres() {
		if _, err := tx.ExecContext(ctx, `LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return nil, err
		}
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users`).Scan(&n); err != nil {
		return nil, err
	}
	if n > 0 {
		return nil, ErrUserExists
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO users(id, username, password_hash, role, status, created_at, updated_at, is_owner) VALUES(?,?,?,?,?,?,?,1)`,
		id, username, hash, RoleAdmin, StatusActive, now, now); err != nil {
		return nil, err
	}
	if actorID != "" {
		if err := auditTx(ctx, tx, "user.owner", actorID, "setup",
			fmt.Sprintf("owner -> %s (%s)", username, id), map[string]any{"to_user_id": id}); err != nil {
			return nil, err
		}
		if err := auditTx(ctx, tx, "user.role", actorID, "setup",
			fmt.Sprintf("%s role=admin", username), map[string]any{"user_id": id}); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetUserByID(ctx, id)
}

// Authenticate checks a password login. A blocked user with the right
// password gets ErrUserBlocked; a wrong password is always ErrInvalidLogin
// so the status of an account never leaks to a guesser. Clerk-only rows
// (empty password_hash) can never authenticate this way.
func (s *Service) Authenticate(ctx context.Context, username, password string) (*User, error) {
	var hash string
	u, err := scanUser(s.db.QueryRowContext(ctx,
		`SELECT `+userColumns+`, u.password_hash FROM users u WHERE u.username = ?`, username), &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalidLogin
	}
	if err != nil {
		return nil, err
	}
	if hash == "" || !verifyPassword(password, hash) {
		return nil, ErrInvalidLogin
	}
	if u.Status != StatusActive {
		return nil, ErrUserBlocked
	}
	return u, nil
}

func (s *Service) GetUserByID(ctx context.Context, id string) (*User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users u WHERE u.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoUser
	}
	if err != nil {
		return nil, err
	}
	return u, nil
}

// GetUserByEmail returns the user with that email (case-insensitive), or
// ErrNoUser. Emails are not unique in the schema; the oldest row wins.
func (s *Service) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, ErrNoUser
	}
	u, err := scanUser(s.db.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users u WHERE LOWER(u.email) = LOWER(?) ORDER BY u.created_at, u.id LIMIT 1`, email))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoUser
	}
	if err != nil {
		return nil, err
	}
	return u, nil
}

// PrimaryUser is the oldest account: the person who set toolyard up. It is
// not the owner (Owner) once ownership has moved, so the person in charge
// is ActiveOwnerOrAdmin; this stays for what is tied to the oldest account
// itself (the first Google sign-in with -owner-email links to it).
func (s *Service) PrimaryUser(ctx context.Context) (*User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx,
		`SELECT `+userColumns+` FROM users u ORDER BY u.created_at, u.id LIMIT 1`))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoUser
	}
	if err != nil {
		return nil, err
	}
	return u, nil
}

// ---- roles, status and Clerk-linked users -----------------------------------

// UpsertClerkUser records a verified Clerk sign-in and returns the local
// user. A returning Clerk id updates the profile and last_seen_at. A new
// Clerk id whose email equals ownerEmail (case-insensitive) attaches to the
// primary user when that row isn't linked yet, so the person who set
// toolyard up keeps their role, agents, passkeys and push subscriptions.
// Anyone else becomes a member with a username derived from their email —
// except that while the store has no active admin at all (a fresh install
// where nobody ran the password setup, or every admin blocked), the owner
// email, an admin of the Clerk organisation, or (with no owner email
// configured) the very first account becomes admin, so someone can always
// reach the Users page: /v1/auth/setup closes as soon as any user exists.
//
// On an install without an owner the sign-in may also claim the owner
// role (owner.go): with an owner email configured (ownerEmail, else the
// one SetOwnerEmail gave) only that person, new or returning; without one,
// whoever this sign-in makes the bootstrap admin. The claim is atomic: of
// two concurrent first sign-ins one becomes the owner, the other retries
// and is a member. Blocked users are returned as they are; the caller
// decides what that means.
func (s *Service) UpsertClerkUser(ctx context.Context, p ClerkProfile, ownerEmail string) (*User, error) {
	p.ClerkUserID = strings.TrimSpace(p.ClerkUserID)
	if p.ClerkUserID == "" {
		return nil, errors.New("clerk user id is required")
	}
	if p.Guest {
		// A guest sign-in never bootstraps an admin or the owner and never
		// links to the setup account by email.
		p.NoBootstrap = true
	}
	p.Email = strings.TrimSpace(p.Email)
	p.DisplayName = strings.TrimSpace(p.DisplayName)
	p.AvatarURL = strings.TrimSpace(p.AvatarURL)
	ownerEmail = strings.TrimSpace(ownerEmail)
	// On Postgres two concurrent first sign-ins (the same Clerk id, or two
	// people whose emails give the same username) can both pass the checks
	// in their transactions; a unique index refuses the second insert, and
	// a retry finds the row the first one wrote. SQLite's single connection
	// serialises the transactions, so it never retries.
	for attempt := 1; ; attempt++ {
		u, err := s.upsertClerkUserOnce(ctx, p, ownerEmail)
		if err != nil && attempt < 3 && store.IsUniqueViolation(err) {
			continue
		}
		return u, err
	}
}

// upsertClerkUserOnce is one attempt of UpsertClerkUser on a normalised
// profile.
func (s *Service) upsertClerkUserOnce(ctx context.Context, p ClerkProfile, ownerEmail string) (*User, error) {
	now := time.Now().UnixMilli()
	// seed is the configured owner email that may claim a vacant owner
	// role. ownerEmail (the caller's) only drives the link to the primary
	// user below, as it always has.
	seed := ownerEmail
	if seed == "" {
		seed = s.ownerEmail
	}

	// One transaction so two concurrent first sign-ins can't both pick the
	// same username or both attach to the owner row (on Postgres the
	// unique indexes and the conditional attach catch what the reads
	// cannot). Every statement goes through tx: on SQLite the store has a
	// single connection and a stray s.db call inside an open transaction
	// would deadlock the process.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var id string
	err = tx.QueryRowContext(ctx, `SELECT id FROM users WHERE clerk_user_id = ?`, p.ClerkUserID).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	// Email matches are ASCII-only and case-insensitive (EmailEqual), and
	// count only for an address the caller confirmed and a route that may
	// bootstrap.
	trusted := !p.EmailUnverified && !p.NoBootstrap
	isOwner := trusted && EmailEqual(p.Email, ownerEmail)
	isSeed := trusted && EmailEqual(p.Email, seed)
	if id == "" && isOwner {
		var pid string
		var linked sql.NullString
		err := tx.QueryRowContext(ctx,
			`SELECT id, clerk_user_id FROM users ORDER BY created_at, id LIMIT 1`).Scan(&pid, &linked)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil && (!linked.Valid || linked.String == "") {
			// Attach only while the row is still unlinked: a concurrent
			// sign-in may have linked it since the read.
			res, err := tx.ExecContext(ctx,
				`UPDATE users SET clerk_user_id = ? WHERE id = ? AND (clerk_user_id IS NULL OR clerk_user_id = '')`,
				p.ClerkUserID, pid)
			if err != nil {
				return nil, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return nil, err
			}
			if n == 1 {
				id = pid
			}
		}
	}
	vacant, err := noOwner(ctx, tx)
	if err != nil {
		return nil, err
	}
	if id != "" {
		if p.Guest {
			if err := guestRowTx(ctx, tx, id, now); err != nil {
				return nil, err
			}
		}
		guest := 0
		if p.Guest {
			guest = 1
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET email = ?, display_name = ?, avatar_url = ?, last_seen_at = ?, updated_at = ?, is_guest = ?
             WHERE id = ?`,
			nullStr(p.Email), nullStr(p.DisplayName), nullStr(p.AvatarURL), now, now, guest, id); err != nil {
			return nil, err
		}
		// The configured owner signing in again (or linking to the setup
		// account above) on an install that has no owner takes the vacant
		// role, if they are active.
		if vacant && isSeed {
			if _, err := claimOwnerTx(ctx, tx, id, now, ActorSignIn, "configured_owner_sign_in"); err != nil {
				return nil, err
			}
		}
	} else {
		username, err := freeUsername(ctx, tx, usernameFromEmail(p.Email))
		if err != nil {
			return nil, err
		}
		role := RoleMember
		bootstrap := false
		if !p.NoBootstrap {
			if bootstrap, err = noActiveAdmin(ctx, tx); err != nil {
				return nil, err
			}
		}
		if bootstrap {
			first := false
			if seed == "" {
				if first, err = noUsers(ctx, tx); err != nil {
					return nil, err
				}
			}
			if isOwner || isSeed || IsOrgAdminRole(p.OrgRole) || first {
				role = RoleAdmin
			}
		}
		// A vacant owner role goes to the configured owner, or, with no
		// owner email configured, to the bootstrap admin. The partial
		// unique index refuses a second owner from a concurrent sign-in;
		// UpsertClerkUser retries that one, and it finds the owner.
		owner := 0
		if !p.NoBootstrap && vacant && (isSeed || (seed == "" && role == RoleAdmin)) {
			role, owner = RoleAdmin, 1
		}
		guest := 0
		if p.Guest {
			// NoBootstrap above kept role member and owner 0.
			guest = 1
		}
		id = "u_" + uuid.NewString()
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO users(id, username, password_hash, created_at, updated_at,
                               email, display_name, avatar_url, role, status, clerk_user_id, last_seen_at, is_owner, is_guest)
             VALUES(?,?,'',?,?,?,?,?,?,?,?,?,?,?)`,
			id, username, now, now,
			nullStr(p.Email), nullStr(p.DisplayName), nullStr(p.AvatarURL),
			role, StatusActive, p.ClerkUserID, now, owner, guest); err != nil {
			return nil, err
		}
		// Every automatic promotion and claim leaves an audit row, in the
		// same transaction.
		if role == RoleAdmin {
			reason := "bootstrap_admin"
			if owner == 1 {
				reason = "owner"
			}
			if err := auditTx(ctx, tx, "user.role", ActorSignIn, reason,
				fmt.Sprintf("%s role=admin", username), map[string]any{"user_id": id}); err != nil {
				return nil, err
			}
		}
		if owner == 1 {
			reason := "first_sign_in"
			if isSeed {
				reason = "configured_owner_sign_in"
			}
			if err := auditTx(ctx, tx, "user.owner", ActorSignIn, reason,
				fmt.Sprintf("owner -> %s (%s)", username, id), map[string]any{"to_user_id": id}); err != nil {
				return nil, err
			}
		}
	}
	u, err := scanUser(tx.QueryRowContext(ctx, `SELECT `+userColumns+` FROM users u WHERE u.id = ?`, id))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return u, nil
}

// usernameFromEmail turns the local part of an email into a usernameRE-safe
// base, leaving room for a -N de-duplication suffix under the 64 cap.
func usernameFromEmail(email string) string {
	local := email
	if i := strings.IndexByte(local, '@'); i >= 0 {
		local = local[:i]
	}
	var b strings.Builder
	for _, r := range strings.ToLower(local) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), ".-_")
	if len(out) > 56 {
		out = strings.TrimRight(out[:56], ".-_")
	}
	if len(out) < 2 {
		out = "user"
	}
	return out
}

// freeUsername returns base, or base-2, base-3, … — the first not taken.
func freeUsername(ctx context.Context, tx *sql.Tx, base string) (string, error) {
	for i := 1; i < 10000; i++ {
		cand := base
		if i > 1 {
			cand = fmt.Sprintf("%s-%d", base, i)
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM users WHERE username = ?`, cand).Scan(&n); err != nil {
			return "", err
		}
		if n == 0 {
			return cand, nil
		}
	}
	return "", errors.New("no free username")
}

// ListUsers returns every user, oldest first, with their agent count.
func (s *Service) ListUsers(ctx context.Context) ([]UserSummary, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+userColumns+`, (SELECT count(*) FROM agents a WHERE a.owner_user = u.id)
         FROM users u ORDER BY u.created_at, u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UserSummary{}
	for rows.Next() {
		var n int
		u, err := scanUser(rows, &n)
		if err != nil {
			return nil, err
		}
		out = append(out, UserSummary{User: *u, AgentCount: n})
	}
	return out, rows.Err()
}

// SetRole changes a user's role. Demoting the owner is ErrOwner (transfer
// ownership first); demoting the last active admin is ErrLastAdmin:
// someone must always be able to approve.
func (s *Service) SetRole(ctx context.Context, id, role string) error {
	if role != RoleAdmin && role != RoleMember {
		return ErrInvalidRole
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	curRole, curStatus, owner, err := roleStatus(ctx, tx, id)
	if err != nil {
		return err
	}
	if guest, err := isGuestTx(ctx, tx, id); err != nil {
		return err
	} else if guest {
		return ErrGuest
	}
	if owner && role != RoleAdmin {
		return ErrOwner
	}
	if curRole == RoleAdmin && curStatus == StatusActive && role == RoleMember {
		if err := ensureOtherActiveAdmin(ctx, tx, s.db.Dialect, id); err != nil {
			return err
		}
	}
	// A demotion matches only a row that is not the owner: a transfer to
	// this user that committed after the read above makes it ErrOwner.
	q := `UPDATE users SET role = ?, updated_at = ? WHERE id = ? AND COALESCE(is_guest,0) = 0`
	if role != RoleAdmin {
		q += ` AND is_owner = 0`
	}
	res, err := tx.ExecContext(ctx, q, role, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrOwner
	}
	return tx.Commit()
}

// SetStatus blocks or re-activates a user. Blocking records reason, revokes
// every session (the agents stop on their next token check), and refuses
// to take out the owner (ErrOwner) or the last active admin. Re-activating
// clears the reason but leaves revoked sessions revoked.
func (s *Service) SetStatus(ctx context.Context, id, status, reason string) error {
	if status != StatusActive && status != StatusBlocked {
		return ErrInvalidStatus
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	curRole, curStatus, owner, err := roleStatus(ctx, tx, id)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	if status == StatusBlocked {
		if owner {
			return ErrOwner
		}
		if curRole == RoleAdmin && curStatus == StatusActive {
			if err := ensureOtherActiveAdmin(ctx, tx, s.db.Dialect, id); err != nil {
				return err
			}
		}
		// As in SetRole: never the owner, even one made so meanwhile.
		res, err := tx.ExecContext(ctx,
			`UPDATE users SET status = ?, blocked_reason = ?, updated_at = ? WHERE id = ? AND is_owner = 0`,
			status, nullStr(strings.TrimSpace(reason)), now, id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrOwner
		}
		if err := revokeAllForUser(ctx, tx, id, now); err != nil {
			return err
		}
		if err := revokeLocalConnectionsTx(ctx, tx, `user_id=?`, []any{id}, now); err != nil {
			return err
		}
	} else {
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET status = ?, blocked_reason = NULL, updated_at = ? WHERE id = ?`,
			status, now, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// guestBlockReasons are the blocks a guest sign-in lifts: the ones the
// Clerk sync and the invite routes set themselves (the person left the
// organisation, or their invite was removed or ran out). An admin's own
// block ("manual" or their reason) stays until an admin lifts it.
var guestBlockReasons = map[string]bool{"left_org": true, "invite_removed": true, "invite_expired": true}

// guestRowTx prepares an existing row for a guest sign-in, in tx: an admin
// or the owner is refused (ErrGuestAdmin); the person's operator tokens
// are revoked (they act on the dashboard API as the person, and a guest
// has no business there beyond their own page); and a row blocked for one
// of guestBlockReasons is active again, since an admin's invite is what
// let the person back in. The caller sets is_guest. The identity key is
// revoked by the caller (identitykeys calls the key registries, outside
// this transaction).
func guestRowTx(ctx context.Context, tx *sql.Tx, id string, now int64) error {
	var role, status, reason string
	var owner int64
	if err := tx.QueryRowContext(ctx,
		`SELECT role, status, COALESCE(blocked_reason,''), COALESCE(is_owner,0) FROM users WHERE id = ?`, id).
		Scan(&role, &status, &reason, &owner); err != nil {
		return err
	}
	if owner == 1 || role == RoleAdmin {
		return ErrGuestAdmin
	}
	res, err := tx.ExecContext(ctx, `UPDATE operator_tokens SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, now, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n > 0 {
		if err := auditTx(ctx, tx, "operator_token.revoke", ActorSignIn, "guest",
			fmt.Sprintf("%s: %d operator token(s) revoked", id, n), map[string]any{"user_id": id}); err != nil {
			return err
		}
	}
	if status != StatusActive && guestBlockReasons[reason] {
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET status = ?, blocked_reason = NULL, updated_at = ? WHERE id = ?`,
			StatusActive, now, id); err != nil {
			return err
		}
		if err := auditTx(ctx, tx, "user.status", ActorSignIn, "guest_invite",
			fmt.Sprintf("%s status=active", id), map[string]any{"user_id": id}); err != nil {
			return err
		}
	}
	return nil
}

// isGuestTx reports whether id is a guest (users.is_guest), in tx.
func isGuestTx(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	var guest int64
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(is_guest,0) FROM users WHERE id = ?`, id).Scan(&guest)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNoUser
	}
	return guest == 1, err
}

func roleStatus(ctx context.Context, tx *sql.Tx, id string) (role, status string, owner bool, err error) {
	var isOwner int64
	err = tx.QueryRowContext(ctx, `SELECT role, status, COALESCE(is_owner,0) FROM users WHERE id = ?`, id).Scan(&role, &status, &isOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, ErrNoUser
	}
	return role, status, isOwner == 1, err
}

// noActiveAdmin reports whether the store has no admin who could sign in.
func noActiveAdmin(ctx context.Context, tx *sql.Tx) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM users WHERE role = ? AND status = ?`, RoleAdmin, StatusActive).Scan(&n); err != nil {
		return false, err
	}
	return n == 0, nil
}

// ensureOtherActiveAdmin is the last-admin rule: at least one active admin
// other than exceptID must remain. It locks every active admin row (in id
// order) before counting, so on Postgres two transactions demoting or
// blocking the last two admins run one after the other and the second sees
// the first one's change (write skew otherwise leaves no admin). On SQLite
// the single connection already serialises them and the lock clause is
// empty.
func ensureOtherActiveAdmin(ctx context.Context, tx *sql.Tx, d store.Dialect, exceptID string) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM users WHERE role = ? AND status = ? ORDER BY id`+d.ForUpdate(),
		RoleAdmin, StatusActive)
	if err != nil {
		return err
	}
	defer rows.Close()
	others := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if id != exceptID {
			others++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if others == 0 {
		return ErrLastAdmin
	}
	return nil
}

// ---- agent enrollment --------------------------------------------------------

// ErrReservedAgentName: the name reads as toolyard itself, which names its
// own Inbox items (IsReservedAgentName).
var ErrReservedAgentName = errors.New(`agent names starting with "toolyard" are reserved`)

// checkAgentName is the rule for a name a person gives an agent.
func checkAgentName(name string) error {
	if !agentNameRE.MatchString(name) {
		return errors.New("agent name must be 1-64 chars of [A-Za-z0-9 ._:()-]")
	}
	if IsReservedAgentName(name) {
		return ErrReservedAgentName
	}
	return nil
}

// CreateEnrollment returns a short-lived code an operator pastes into an agent's
// MCP config. The agent then exchanges it for a long-lived token.
func (s *Service) CreateEnrollment(ctx context.Context, ownerUserID, agentName string, ttl time.Duration) (string, *Agent, error) {
	if agentName == "" {
		agentName = "agent"
	}
	if err := checkAgentName(agentName); err != nil {
		return "", nil, err
	}
	code, err := randCode(8)
	if err != nil {
		return "", nil, err
	}
	id := "ag_" + uuid.NewString()
	now := time.Now()
	exp := now.Add(ttl).UnixMilli()
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO agents(id, name, owner_user, token_hash, enroll_code, enroll_expires, created_at)
         VALUES(?,?,?,'',?,?,?)`,
		id, agentName, ownerUserID, code, exp, now.UnixMilli()); err != nil {
		return "", nil, err
	}
	return code, &Agent{ID: id, Name: agentName, Owner: ownerUserID, Kind: AgentKindAgent}, nil
}

// CreateAgentWithToken provisions a new agent and returns its long-lived
// token in one step. Use this from the dashboard (which already
// authenticates the operator), so they don't have to do the
// enrollment-code -> exchange dance just to set up Claude Code locally.
// The plaintext token is returned exactly once; only its sha256 is stored.
func (s *Service) CreateAgentWithToken(ctx context.Context, ownerUserID, agentName string) (string, *Agent, error) {
	if agentName == "" {
		agentName = "agent"
	}
	if err := checkAgentName(agentName); err != nil {
		return "", nil, err
	}
	id := "ag_" + uuid.NewString()
	now := time.Now()
	rawToken, err := randCode(32)
	if err != nil {
		return "", nil, err
	}
	token := id + "." + rawToken
	hash := hashToken(token)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO agents(id, name, owner_user, token_hash, last_seen, created_at)
         VALUES(?,?,?,?,?,?)`,
		id, agentName, ownerUserID, hash, now.UnixMilli(), now.UnixMilli()); err != nil {
		return "", nil, err
	}
	return token, &Agent{ID: id, Name: agentName, Owner: ownerUserID, Kind: AgentKindAgent}, nil
}

// ExchangeEnrollment swaps a one-time enrollment code for a long-lived token.
// The token is returned to the caller in plaintext exactly once; only its hash
// is persisted. The write that sets the token also claims the code: it
// matches only while the code is still on the row and unexpired, so of two
// concurrent exchanges exactly one gets a token and the other gets
// ErrEnrollNotFound.
func (s *Service) ExchangeEnrollment(ctx context.Context, code string) (string, *Agent, error) {
	var ag Agent
	var exp int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id, name, owner_user, enroll_expires, kind
         FROM agents WHERE enroll_code = ?`, code).
		Scan(&ag.ID, &ag.Name, &ag.Owner, &exp, &ag.Kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, ErrEnrollNotFound
	}
	if err != nil {
		return "", nil, err
	}
	now := time.Now().UnixMilli()
	if exp < now {
		_, _ = s.db.ExecContext(ctx, `UPDATE agents SET enroll_code = NULL WHERE id = ? AND enroll_code = ?`, ag.ID, code)
		return "", nil, ErrEnrollNotFound
	}
	// An OAuth client's agent never gets a static token, enrolment included.
	if err := s.refuseOAuthAgent(ctx, ag.ID); err != nil {
		return "", nil, ErrEnrollNotFound
	}
	rawToken, err := randCode(32)
	if err != nil {
		return "", nil, err
	}
	token := ag.ID + "." + rawToken
	hash := hashToken(token)
	res, err := s.db.ExecContext(ctx,
		`UPDATE agents SET token_hash = ?, enroll_code = NULL, enroll_expires = NULL, last_seen = ?
         WHERE id = ? AND enroll_code = ? AND enroll_expires >= ?`, hash, now, ag.ID, code, now)
	if err != nil {
		return "", nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return "", nil, err
	}
	if n != 1 {
		return "", nil, ErrEnrollNotFound
	}
	return token, &ag, nil
}

// VerifyAgentToken returns the agent identified by token, or ErrAgentTokenInvalid.
func (s *Service) VerifyAgentToken(ctx context.Context, token string) (*Agent, error) {
	idx := strings.IndexByte(token, '.')
	if idx <= 0 {
		return nil, ErrAgentTokenInvalid
	}
	id := token[:idx]
	var ag Agent
	var hash string
	var prevHash sql.NullString
	var prevExp sql.NullInt64
	var disabled int
	var ownerStatus string
	// LEFT JOIN: an agent whose owner row is gone keeps working (other
	// packages' tests enrol agents under fake owners); an agent whose owner
	// is blocked stops with the owner. The owner's email and names come
	// back in the same row so the caller can attribute the call to the
	// person without a second lookup.
	err := s.db.QueryRowContext(ctx,
		`SELECT a.id, a.name, a.owner_user, a.kind, a.token_hash, COALESCE(a.disabled,0), a.prev_token_hash, a.prev_token_expires,
                COALESCE(u.status, ?), COALESCE(u.email,''), COALESCE(u.display_name,''), COALESCE(u.username,'')
         FROM agents a LEFT JOIN users u ON u.id = a.owner_user WHERE a.id = ?`, StatusActive, id).
		Scan(&ag.ID, &ag.Name, &ag.Owner, &ag.Kind, &hash, &disabled, &prevHash, &prevExp, &ownerStatus,
			&ag.OwnerEmail, &ag.OwnerDisplayName, &ag.OwnerUsername)
	if err == sql.ErrNoRows {
		return nil, ErrAgentTokenInvalid
	}
	if err != nil {
		return nil, err
	}
	if disabled != 0 || ownerStatus != StatusActive {
		return nil, ErrAgentTokenInvalid
	}
	want := hashToken(token)
	ok := hash != "" && subtle.ConstantTimeCompare([]byte(hash), []byte(want)) == 1
	if !ok && prevHash.Valid && prevHash.String != "" {
		// Accept the previous token within its grace window.
		withinGrace := !prevExp.Valid || prevExp.Int64 == 0 || time.Now().UnixMilli() < prevExp.Int64
		if withinGrace && subtle.ConstantTimeCompare([]byte(prevHash.String), []byte(want)) == 1 {
			ok = true
		}
	}
	if !ok {
		return nil, ErrAgentTokenInvalid
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE agents SET last_seen = ? WHERE id = ?`,
		time.Now().UnixMilli(), ag.ID)
	return &ag, nil
}

// AgentByID returns an agent, enabled or not, with its owner's details,
// whoever owns it: a record of what an agent did names it that way.
// ErrAgentNotFound when there is none.
func (s *Service) AgentByID(ctx context.Context, id string) (*Agent, error) {
	var ag Agent
	var disabled int
	err := s.db.QueryRowContext(ctx,
		`SELECT a.id, a.name, a.owner_user, a.kind, COALESCE(a.disabled,0),
                COALESCE(u.email,''), COALESCE(u.display_name,''), COALESCE(u.username,'')
         FROM agents a LEFT JOIN users u ON u.id = a.owner_user WHERE a.id = ?`, id).
		Scan(&ag.ID, &ag.Name, &ag.Owner, &ag.Kind, &disabled, &ag.OwnerEmail, &ag.OwnerDisplayName, &ag.OwnerUsername)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAgentNotFound
	}
	if err != nil {
		return nil, err
	}
	ag.Disabled = disabled != 0
	return &ag, nil
}

// RotateAgentToken issues a fresh token for an existing agent and invalidates
// the old hash. Returned plaintext token must be re-distributed by the
// operator; the old token is dead the instant this returns.
// RotateAgentToken issues a fresh token. When grace > 0 the previous token
// keeps authenticating until now+grace (so a running agent isn't killed
// mid-task); grace <= 0 kills the old token immediately. A pending
// enrollment code for the agent is cleared too: exchanging it later would
// silently replace the token just issued.
func (s *Service) RotateAgentToken(ctx context.Context, ownerUserID, agentID string, grace time.Duration) (string, error) {
	if err := s.requirePlainAgent(ctx, ownerUserID, agentID); err != nil {
		return "", err
	}
	if err := s.refuseOAuthAgent(ctx, agentID); err != nil {
		return "", err
	}
	token, hash, err := NewAgentToken(agentID)
	if err != nil {
		return "", err
	}
	now := time.Now().UnixMilli()
	var res sql.Result
	if grace > 0 {
		res, err = s.db.ExecContext(ctx,
			`UPDATE agents SET prev_token_hash = token_hash, prev_token_expires = ?, token_hash = ?, last_seen = ?,
                    enroll_code = NULL, enroll_expires = NULL
             WHERE id = ? AND owner_user = ?`,
			now+grace.Milliseconds(), hash, now, agentID, ownerUserID)
	} else {
		res, err = s.db.ExecContext(ctx,
			`UPDATE agents SET prev_token_hash = NULL, prev_token_expires = NULL, token_hash = ?, last_seen = ?,
                    enroll_code = NULL, enroll_expires = NULL
             WHERE id = ? AND owner_user = ?`,
			hash, now, agentID, ownerUserID)
	}
	if err != nil {
		return "", err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return "", ErrAgentTokenInvalid
	}
	return token, nil
}

// SetAgentDisabled hard-revokes (or re-enables) an agent. A disabled agent's
// token — current and previous — stops authenticating immediately. Owner-scoped.
func (s *Service) SetAgentDisabled(ctx context.Context, ownerUserID, agentID string, disabled bool) error {
	if err := s.requirePlainAgent(ctx, ownerUserID, agentID); err != nil {
		return err
	}
	d := 0
	if disabled {
		d = 1
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx,
		`UPDATE agents SET disabled = ? WHERE id = ? AND owner_user = ?`, d, agentID, ownerUserID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrAgentTokenInvalid
	}
	if disabled {
		if err = revokeLocalConnectionsTx(ctx, tx, `user_id=? AND (parent_agent_id=? OR agent_id=?)`, []any{ownerUserID, agentID, agentID}, time.Now().UnixMilli()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteAgent removes the agent row entirely so any outstanding bearer
// token stops authenticating. Owner-scoped — callers can't delete agents
// belonging to other users.
func (s *Service) DeleteAgent(ctx context.Context, ownerUserID, agentID string) error {
	if err := s.requirePlainAgent(ctx, ownerUserID, agentID); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = revokeLocalConnectionsTx(ctx, tx, `user_id=? AND (parent_agent_id=? OR agent_id=?)`, []any{ownerUserID, agentID, agentID}, time.Now().UnixMilli()); err != nil {
		return err
	}
	if err = revokeOAuthGrantTx(ctx, tx, agentID, time.Now().UnixMilli()); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM agents WHERE id=? AND owner_user=?`, agentID, ownerUserID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrAgentTokenInvalid
	}
	return tx.Commit()
}

// requirePlainAgent is the guard in front of the generic agent actions:
// the agent must exist under ownerUserID (else ErrAgentTokenInvalid, the
// same answer as for an unknown id so nothing leaks) and must not be the
// owner's identity agent (ErrIdentityAgent).
func (s *Service) requirePlainAgent(ctx context.Context, ownerUserID, agentID string) error {
	if agentID == "" {
		return ErrAgentTokenInvalid
	}
	var kind string
	err := s.db.QueryRowContext(ctx,
		`SELECT kind FROM agents WHERE id = ? AND owner_user = ?`, agentID, ownerUserID).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAgentTokenInvalid
	}
	if err != nil {
		return err
	}
	if kind == AgentKindIdentity {
		return ErrIdentityAgent
	}
	return nil
}

// revokeOAuthGrantTx revokes the OAuth grant of an agent that is being
// deleted, with its tokens and unused codes, in the caller's transaction.
// The grant row stays (it maps the agent to its client in the audit
// trail); connecting the client again needs a new consent.
func revokeOAuthGrantTx(ctx context.Context, tx *sql.Tx, agentID string, now int64) error {
	// The grant row first, then its tokens and codes: the order every
	// transaction on a grant uses (mcpauth), so none can deadlock with it.
	if _, err := tx.ExecContext(ctx, `UPDATE mcp_oauth_grants SET revoked_at = ?, revoked_reason = 'agent_deleted', updated_at = ?
        WHERE agent_id = ? AND revoked_at IS NULL`, now, now, agentID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mcp_oauth_tokens SET revoked_at = ?
        WHERE revoked_at IS NULL AND grant_id IN (SELECT id FROM mcp_oauth_grants WHERE agent_id = ?)`, now, agentID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE mcp_oauth_codes SET used_at = ?
        WHERE used_at IS NULL AND grant_id IN (SELECT id FROM mcp_oauth_grants WHERE agent_id = ?)`, now, agentID)
	return err
}

// refuseOAuthAgent returns ErrOAuthAgent for an OAuth client's agent: a
// static token would let it act outside its grant (revocation, refresh
// rotation, the absolute session limit).
func (s *Service) refuseOAuthAgent(ctx context.Context, agentID string) error {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM mcp_oauth_grants WHERE agent_id = ?`, agentID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return ErrOAuthAgent
	}
	return nil
}

// CreateSession persists a server-side session anchor so the JWT carrying
// this id can be invalidated (logout, password change, admin revoke) ahead
// of its TTL. Returns the new session id.
func (s *Service) CreateSession(ctx context.Context, userID, userAgent, clientIP string, ttl time.Duration) (string, error) {
	id := "sess_" + uuid.NewString()
	now := time.Now()
	exp := now.Add(ttl)
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions(id, user_id, created_at, expires_at, user_agent, client_ip)
         VALUES(?,?,?,?,?,?)`,
		id, userID, now.UnixMilli(), exp.UnixMilli(), nullStr(userAgent), nullStr(clientIP))
	if err != nil {
		return "", err
	}
	return id, nil
}

// IsSessionValid reports whether a session row is non-revoked, unexpired,
// and belongs to a user who isn't blocked.
func (s *Service) IsSessionValid(ctx context.Context, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT s.expires_at, COALESCE(s.revoked_at,0), COALESCE(u.status, ?)
         FROM sessions s LEFT JOIN users u ON u.id = s.user_id WHERE s.id = ?`, StatusActive, sessionID)
	var exp, revoked int64
	var status string
	if err := row.Scan(&exp, &revoked, &status); err != nil {
		return false
	}
	if revoked > 0 || status != StatusActive {
		return false
	}
	return exp > time.Now().UnixMilli()
}

// RevokeSession marks one session revoked (logout).
func (s *Service) RevokeSession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = ? WHERE id = ?`,
		time.Now().UnixMilli(), sessionID)
	return err
}

// RevokeAllForUser is the "log out of every device" affordance — used after
// password change, an admin's revoke, or blocking.
func (s *Service) RevokeAllForUser(ctx context.Context, userID string) error {
	return revokeAllForUser(ctx, s.db, userID, time.Now().UnixMilli())
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func revokeAllForUser(ctx context.Context, db execer, userID string, now int64) error {
	_, err := db.ExecContext(ctx,
		`UPDATE sessions SET revoked_at = ?
         WHERE user_id = ? AND revoked_at IS NULL`,
		now, userID)
	return err
}

// PurgeExpiredSessions wipes rows past expiry+grace so the table doesn't
// grow forever. Called from a goroutine.
func (s *Service) PurgeExpiredSessions(ctx context.Context, grace time.Duration) (int64, error) {
	cut := time.Now().Add(-grace).UnixMilli()
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM sessions WHERE expires_at < ?`, cut)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ListAgents returns the owner's agents, newest first, an OAuth client's
// agent with Kind AgentKindOAuthClient (from its grant). created_at is in
// milliseconds, so a second key breaks ties: "newest" must be well defined
// for callers that pick the first match (connect rotates the newest bkt3
// agent). SQLite keeps the insertion order (rowid). Postgres has no rowid,
// so there the random id decides between agents of the same millisecond:
// fixed, but not the insertion order.
func (s *Service) ListAgents(ctx context.Context, ownerUserID string) ([]Agent, error) {
	tieBreak := "rowid DESC"
	if s.db.Dialect.IsPostgres() {
		tieBreak = "id DESC"
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, owner_user, COALESCE(last_seen, 0), COALESCE(disabled, 0),
                CASE WHEN EXISTS (SELECT 1 FROM mcp_oauth_grants g WHERE g.agent_id = agents.id) THEN '`+AgentKindOAuthClient+`' ELSE kind END
         FROM agents WHERE owner_user = ? ORDER BY created_at DESC, `+tieBreak, ownerUserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		var ag Agent
		var seen int64
		var disabled int
		if err := rows.Scan(&ag.ID, &ag.Name, &ag.Owner, &seen, &disabled, &ag.Kind); err != nil {
			return nil, err
		}
		if seen > 0 {
			ag.LastSeen = time.UnixMilli(seen)
		}
		ag.Disabled = disabled != 0
		out = append(out, ag)
	}
	return out, rows.Err()
}

// ---- helpers ----------------------------------------------------------------

// NewAgentToken mints a token for agentID without touching the store:
// "<agent id>.<base64url 32 random bytes>" and the sha256 hex that
// agents.token_hash stores for it. identitykeys uses it to mint a user's
// identity key and register the hash before the token goes live.
func NewAgentToken(agentID string) (token, hash string, err error) {
	if agentID == "" {
		return "", "", ErrAgentTokenInvalid
	}
	raw, err := randCode(32)
	if err != nil {
		return "", "", err
	}
	token = agentID + "." + raw
	return token, hashToken(token), nil
}

// NewAgentID returns a fresh "ag_<uuid>" agent id.
func NewAgentID() string { return "ag_" + uuid.NewString() }

// HashToken is the stored form of an agent token: sha256 hex. For an
// identity key it is the fingerprint registered with Beknown services.
func HashToken(token string) string { return hashToken(token) }

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randCode(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
