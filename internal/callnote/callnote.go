// Package callnote makes call notes: a short signed statement that travels
// with one upstream tools/call and tells the upstream who is behind it (the
// agent, the person who owns it, and the approval, if there was one). The
// upstream checks the signature with the gateway's public key and needs to
// trust nothing the caller wrote.
//
// A note is a compact JWS (RFC 7515) signed with Ed25519. It names one tool,
// the exact arguments and one dispatch, and it expires after a minute, so a
// copy is worth nothing for another call. Everything in it but the session
// comes from toolyard's own records, read when the note is made.
//
// The signing key is one server_keys row whose private half is sealed with
// the secrets key. Without a cipher there is no key and no note: the calls
// that need one are refused.
package callnote

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/sealbox"
	"github.com/tusharbhardwaj/toolyard/internal/store"
)

const (
	// Header is the HTTP request header that carries a note.
	Header = "Toolyard-Call-Note"
	// KeyPurpose names the server_keys row of the signing key. It is also
	// the additional data its private half is sealed under.
	KeyPurpose = "call-note-v1"
	// Issuer and Type are the note's iss claim and typ header.
	Issuer = "toolyard"
	Type   = "toolyard-call+jwt"
	// Version is the note's v claim.
	Version = 1
	// TTL is how long a note is valid after it was made.
	TTL = time.Minute
	// MaxBytes caps the encoded note, so it always fits the header limits
	// of common servers and proxies. A longer note is refused, never cut.
	MaxBytes = 4096
)

// Why a note could not be made. The gateway refuses the call for each.
var (
	ErrOff             = errors.New("call notes are off: this toolyard has no usable signing key")
	ErrNoOwner         = errors.New("the caller has no owner on this toolyard")
	ErrAgentDisabled   = errors.New("the calling agent is disabled")
	ErrOwnerInactive   = errors.New("the caller's owner is not active")
	ErrNoClerkUser     = errors.New("the caller's owner has no Clerk user id")
	ErrDeciderInactive = errors.New("the person who approved the call is not active")
	ErrTooLarge        = fmt.Errorf("the note would be longer than %d bytes", MaxBytes)
)

// Session is the session the caller says the call belongs to. It is the
// caller's own word: good for finding the call again, never proof.
type Session struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

// Approval is the decision that let the call run.
type Approval struct {
	RequestID string
	CallID    string
	GrantID   string
	// Via is the instrument the decision was made with (actor.Decider.Via):
	// "dashboard", "passkey", "push_token", "operator", "auto_rule", ...
	Via string
	// DecidedAt is in unix milliseconds.
	DecidedAt int64
	// Exact says that the decision named every argument of the call with
	// its exact value, and no other argument.
	Exact bool
	// DeciderUserID is the toolyard user who decided; "" when no person did.
	DeciderUserID string
}

// Call is what the gateway knows about the call a note is made for.
type Call struct {
	// CallerID is the gateway caller: an agent id, "dashboard:<user id>" or
	// "voice:<user id>".
	CallerID string
	// CallerName names a caller that is no enrolled agent. An agent's name
	// is read from its own record.
	CallerName string
	// Audience is the upstream's server name in toolyard.
	Audience string
	// Tool is the tool's name on the upstream, without the server prefix.
	Tool string
	// DispatchID is the id of this dispatch in the audit log.
	DispatchID string
	// Args are the arguments exactly as they go to the upstream.
	Args     map[string]any
	Session  *Session
	Approval *Approval
}

// Claims is a note's payload. Every field is always present.
type Claims struct {
	V         int             `json:"v"`
	Issuer    string          `json:"iss"`
	Audience  string          `json:"aud"`
	IssuedAt  int64           `json:"iat"`
	ExpiresAt int64           `json:"exp"`
	ID        string          `json:"jti"`
	Tool      string          `json:"tool"`
	Args      json.RawMessage `json:"args"`
	Agent     Agent           `json:"agent"`
	Session   *Session        `json:"session"`
	Owner     Person          `json:"owner"`
	Approval  *ApprovalClaims `json:"approval"`
}

// Agent is the caller as a note names it.
type Agent struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Person is a toolyard user as a note names them.
type Person struct {
	UserID      string `json:"user_id"`
	ClerkUserID string `json:"clerk_user_id"`
	Email       string `json:"email"`
}

// ApprovalClaims is the approval as a note carries it.
type ApprovalClaims struct {
	RequestID string `json:"request_id"`
	CallID    string `json:"call_id"`
	GrantID   string `json:"grant_id"`
	Via       string `json:"via"`
	DecidedAt int64  `json:"decided_at"`
	Exact     bool   `json:"exact"`
	Decider   Person `json:"decider"`
}

// protectedHeader is a note's JWS header.
type protectedHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
	Kid string `json:"kid"`
}

// Service makes notes with the server's key. A nil *Service, or one without
// a key, is off: Make answers ErrOff and PublicKey reports no key.
type Service struct {
	db   *store.DB
	priv ed25519.PrivateKey
	pub  ed25519.PublicKey
	kid  string
	now  func() time.Time
}

// New loads the signing key, creating it on first use, and seals its private
// half with cipher. With a nil cipher, or when the key cannot be loaded or
// opened, the returned service is off; the error, if any, says why.
func New(ctx context.Context, db *store.DB, cipher *sealbox.Cipher) (*Service, error) {
	s := &Service{db: db, now: time.Now}
	if db == nil || cipher == nil {
		return s, nil
	}
	sealed, pub, err := store.LoadOrCreateServerKey(ctx, db, KeyPurpose, func() ([]byte, []byte, error) {
		pubKey, privKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, nil, err
		}
		box, err := cipher.Seal(privKey.Seed(), []byte(KeyPurpose))
		return []byte(box), []byte(pubKey), err
	})
	if err != nil {
		return s, fmt.Errorf("call note key: %w", err)
	}
	seed, err := cipher.Open(string(sealed), []byte(KeyPurpose))
	if err != nil {
		return s, fmt.Errorf("call note key: the stored key does not open with this secrets key: %w", err)
	}
	if len(seed) != ed25519.SeedSize {
		return s, errors.New("call note key: the stored key has the wrong length")
	}
	priv := ed25519.NewKeyFromSeed(seed)
	derived := priv.Public().(ed25519.PublicKey)
	if !derived.Equal(ed25519.PublicKey(pub)) {
		return s, errors.New("call note key: the stored public key does not belong to the private key")
	}
	s.priv, s.pub, s.kid = priv, derived, KeyID(derived)
	return s, nil
}

// KeyID is the kid of a public key: the first 16 hex characters of the
// SHA-256 of its 32 raw bytes.
func KeyID(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])[:16]
}

// JWK is the public key as GET /v1/call-note/key answers it.
type JWK struct {
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Crv string `json:"crv"`
	X   string `json:"x"`
}

// PublicKey is the key that verifies this server's notes; false when notes
// are off.
func (s *Service) PublicKey() (JWK, bool) {
	if s == nil || s.priv == nil {
		return JWK{}, false
	}
	return JWK{Kid: s.kid, Alg: "EdDSA", Crv: "Ed25519", X: base64.RawURLEncoding.EncodeToString(s.pub)}, true
}

// Make returns the signed note for one call. It reads the caller, its owner
// and the person who approved from the database now, so an account that was
// blocked or unlinked a moment ago makes no note.
func (s *Service) Make(ctx context.Context, c Call) (string, error) {
	if s == nil || s.priv == nil {
		return "", ErrOff
	}
	agent, owner, err := s.caller(ctx, c)
	if err != nil {
		return "", err
	}
	args := c.Args
	if args == nil {
		args = map[string]any{}
	}
	rawArgs, err := json.Marshal(args)
	if err != nil {
		return "", fmt.Errorf("encode the arguments: %w", err)
	}
	now := s.now()
	claims := Claims{
		V: Version, Issuer: Issuer, Audience: c.Audience,
		IssuedAt: now.Unix(), ExpiresAt: now.Unix() + int64(TTL/time.Second),
		ID: c.DispatchID, Tool: c.Tool, Args: rawArgs,
		Agent: agent, Session: c.Session, Owner: owner,
	}
	if a := c.Approval; a != nil {
		claims.Approval = &ApprovalClaims{
			RequestID: a.RequestID, CallID: a.CallID, GrantID: a.GrantID,
			Via: a.Via, DecidedAt: a.DecidedAt, Exact: a.Exact,
		}
		if a.DeciderUserID != "" {
			decider, active, err := s.person(ctx, a.DeciderUserID)
			if err != nil {
				return "", fmt.Errorf("read the person who approved: %w", err)
			}
			if !active {
				return "", ErrDeciderInactive
			}
			claims.Approval.Decider = decider
		}
	}
	return s.sign(claims)
}

func (s *Service) sign(claims Claims) (string, error) {
	head, err := json.Marshal(protectedHeader{Alg: "EdDSA", Typ: Type, Kid: s.kid})
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signed := base64.RawURLEncoding.EncodeToString(head) + "." + base64.RawURLEncoding.EncodeToString(body)
	note := signed + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(s.priv, []byte(signed)))
	if len(note) > MaxBytes {
		return "", ErrTooLarge
	}
	return note, nil
}

// caller resolves the calling agent and the active person who owns it.
func (s *Service) caller(ctx context.Context, c Call) (Agent, Person, error) {
	agent := Agent{ID: c.CallerID, Name: c.CallerName}
	uid := ""
	switch {
	case strings.HasPrefix(c.CallerID, "dashboard:"):
		uid = strings.TrimPrefix(c.CallerID, "dashboard:")
	case strings.HasPrefix(c.CallerID, "voice:"):
		uid = strings.TrimPrefix(c.CallerID, "voice:")
	case c.CallerID != "":
		var disabled int
		err := s.db.QueryRowContext(ctx, `SELECT name, owner_user, COALESCE(disabled,0) FROM agents WHERE id = ?`,
			c.CallerID).Scan(&agent.Name, &uid, &disabled)
		if errors.Is(err, sql.ErrNoRows) {
			return agent, Person{}, ErrNoOwner
		}
		if err != nil {
			return agent, Person{}, fmt.Errorf("read the calling agent: %w", err)
		}
		if disabled != 0 {
			return agent, Person{}, ErrAgentDisabled
		}
	}
	if uid == "" {
		return agent, Person{}, ErrNoOwner
	}
	owner, active, err := s.person(ctx, uid)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return agent, Person{}, ErrNoOwner
	case err != nil:
		return agent, Person{}, fmt.Errorf("read the caller's owner: %w", err)
	case !active:
		return agent, Person{}, ErrOwnerInactive
	case owner.ClerkUserID == "":
		return agent, Person{}, ErrNoClerkUser
	}
	return agent, owner, nil
}

// person reads one user and whether their account is active.
func (s *Service) person(ctx context.Context, userID string) (Person, bool, error) {
	p := Person{UserID: userID}
	var status string
	err := s.db.QueryRowContext(ctx, `SELECT status, COALESCE(clerk_user_id,''), COALESCE(email,'') FROM users WHERE id = ?`,
		userID).Scan(&status, &p.ClerkUserID, &p.Email)
	return p, status == "active", err
}
