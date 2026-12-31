package callnote

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/sealbox"
	"github.com/tusharbhardwaj/toolyard/internal/store"
	"github.com/tusharbhardwaj/toolyard/internal/store/storetest"
)

func newCipher(t *testing.T) *sealbox.Cipher {
	t.Helper()
	key := make([]byte, sealbox.MasterKeySize)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	c, err := sealbox.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func exec(t *testing.T, db *store.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// newService is a service with a fixed clock over two people: ana, who owns
// the agent ag_ana, and ben, who approves.
func newService(t *testing.T) (*Service, *store.DB) {
	t.Helper()
	db := storetest.Open(t)
	for _, u := range [][]any{
		{"u_ana", "ana", "ana@example.com", "active", "user_ana"},
		{"u_ben", "ben", "ben@example.com", "active", "user_ben"},
		{"u_local", "local", "local@example.com", "active", nil},
	} {
		exec(t, db, `INSERT INTO users(id, username, password_hash, created_at, updated_at, email, status, clerk_user_id) VALUES(?, ?, '', 1, 1, ?, ?, ?)`, u...)
	}
	for _, a := range [][]any{{"ag_ana", "release helper", "u_ana", "h1"}, {"ag_local", "local helper", "u_local", "h2"}, {"ag_ghost", "ghost", "u_gone", "h3"}} {
		exec(t, db, `INSERT INTO agents(id, name, owner_user, token_hash, created_at) VALUES(?, ?, ?, ?, 1)`, a...)
	}
	s, err := New(context.Background(), db, newCipher(t))
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Unix(1_700_000_000, 999_000_000) }
	return s, db
}

func testCall() Call {
	return Call{
		CallerID: "ag_ana", Audience: "deploys", Tool: "start_release", DispatchID: "dispatch_1",
		Args:    map[string]any{"service": "web", "replicas": 3},
		Session: &Session{ID: "thread-1", Kind: "t3"},
		Approval: &Approval{
			RequestID: "req_1", CallID: "call_1", GrantID: "gr_1", Via: "dashboard",
			DecidedAt: 1_699_999_999_123, Exact: true, DeciderUserID: "u_ben",
		},
	}
}

// open splits a note, checks its signature with the published key, and
// returns its header and payload as plain maps.
func open(t *testing.T, s *Service, note string) (head, body map[string]any) {
	t.Helper()
	key, ok := s.PublicKey()
	if !ok {
		t.Fatal("no public key")
	}
	pub, err := base64.RawURLEncoding.DecodeString(key.X)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		t.Fatalf("x = %q: %v", key.X, err)
	}
	parts := strings.Split(note, ".")
	if len(parts) != 3 {
		t.Fatalf("not a compact JWS: %d parts", len(parts))
	}
	var raw [3][]byte
	for i, p := range parts {
		if raw[i], err = base64.RawURLEncoding.DecodeString(p); err != nil {
			t.Fatalf("part %d: %v", i, err)
		}
	}
	if !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), raw[2]) {
		t.Fatal("the signature does not verify with the published key")
	}
	if err := json.Unmarshal(raw[0], &head); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw[1], &body); err != nil {
		t.Fatal(err)
	}
	return head, body
}

func TestNoteContent(t *testing.T) {
	s, _ := newService(t)
	note, err := s.Make(context.Background(), testCall())
	if err != nil {
		t.Fatal(err)
	}
	head, body := open(t, s, note)
	key, _ := s.PublicKey()
	pub, _ := base64.RawURLEncoding.DecodeString(key.X)
	sum := sha256.Sum256(pub)
	if want := hex.EncodeToString(sum[:])[:16]; key.Kid != want || key.Alg != "EdDSA" || key.Crv != "Ed25519" {
		t.Fatalf("key = %+v, want kid %s", key, want)
	}
	if !reflect.DeepEqual(head, map[string]any{"alg": "EdDSA", "typ": "toolyard-call+jwt", "kid": key.Kid}) {
		t.Fatalf("header = %v", head)
	}
	want := map[string]any{
		"v": 1.0, "iss": "toolyard", "aud": "deploys", "iat": 1_700_000_000.0, "exp": 1_700_000_060.0, "jti": "dispatch_1",
		"tool": "start_release", "args": map[string]any{"service": "web", "replicas": 3.0},
		"agent":   map[string]any{"id": "ag_ana", "name": "release helper"},
		"session": map[string]any{"id": "thread-1", "kind": "t3"},
		"owner":   map[string]any{"user_id": "u_ana", "clerk_user_id": "user_ana", "email": "ana@example.com"},
		"approval": map[string]any{
			"request_id": "req_1", "call_id": "call_1", "grant_id": "gr_1", "via": "dashboard", "decided_at": 1_699_999_999_123.0, "exact": true,
			"decider": map[string]any{"user_id": "u_ben", "clerk_user_id": "user_ben", "email": "ben@example.com"},
		},
	}
	if !reflect.DeepEqual(body, want) {
		t.Fatalf("payload = %v\nwant      %v", body, want)
	}
}

// Every field is always there: no session, no approval and no arguments are
// null, null and {}.
func TestNoteFieldsAreAlwaysPresent(t *testing.T) {
	s, _ := newService(t)
	c := testCall()
	c.Session, c.Approval, c.Args = nil, nil, nil
	note, err := s.Make(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	_, body := open(t, s, note)
	for _, k := range []string{"session", "approval"} {
		if v, ok := body[k]; !ok || v != nil {
			t.Errorf("%s = %v (present %v), want null", k, v, ok)
		}
	}
	if args, ok := body["args"].(map[string]any); !ok || len(args) != 0 {
		t.Errorf("args = %v, want {}", body["args"])
	}
	if len(body) != 12 {
		t.Errorf("%d fields: %v", len(body), body)
	}
}

// An approval that no person gave (a rule) names no decider.
func TestNoteApprovalWithoutAPerson(t *testing.T) {
	s, _ := newService(t)
	c := testCall()
	c.Approval = &Approval{RequestID: "apr_1", Via: "auto_rule", DecidedAt: 5}
	note, err := s.Make(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	_, body := open(t, s, note)
	want := map[string]any{
		"request_id": "apr_1", "call_id": "", "grant_id": "", "via": "auto_rule", "decided_at": 5.0, "exact": false,
		"decider": map[string]any{"user_id": "", "clerk_user_id": "", "email": ""},
	}
	if !reflect.DeepEqual(body["approval"], want) {
		t.Fatalf("approval = %v", body["approval"])
	}
}

// A person who calls from the dashboard, or by voice, is their own owner.
func TestNoteForAPersonsOwnCall(t *testing.T) {
	s, _ := newService(t)
	for _, id := range []string{"dashboard:u_ana", "voice:u_ana"} {
		c := testCall()
		c.CallerID, c.CallerName = id, "dashboard"
		note, err := s.Make(context.Background(), c)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		_, body := open(t, s, note)
		if agent := body["agent"].(map[string]any); agent["id"] != id || agent["name"] != "dashboard" {
			t.Errorf("%s: agent = %v", id, agent)
		}
		if owner := body["owner"].(map[string]any); owner["clerk_user_id"] != "user_ana" {
			t.Errorf("%s: owner = %v", id, owner)
		}
	}
}

// The people and the agent are read when the note is made: what changed a
// moment ago counts.
func TestNoteRefusals(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		caller string
		sql    string
		want   error
	}{
		{"no caller", "", "", ErrNoOwner},
		{"unknown agent", "ag_none", "", ErrNoOwner},
		{"agent of a removed user", "ag_ghost", "", ErrNoOwner},
		{"unknown dashboard user", "dashboard:u_none", "", ErrNoOwner},
		{"owner without a Clerk user", "ag_local", "", ErrNoClerkUser},
		{"disabled agent", "ag_ana", `UPDATE agents SET disabled = 1 WHERE id = 'ag_ana'`, ErrAgentDisabled},
		{"blocked owner", "ag_ana", `UPDATE users SET status = 'blocked' WHERE id = 'u_ana'`, ErrOwnerInactive},
		{"unlinked owner", "ag_ana", `UPDATE users SET clerk_user_id = NULL WHERE id = 'u_ana'`, ErrNoClerkUser},
		{"blocked decider", "ag_ana", `UPDATE users SET status = 'blocked' WHERE id = 'u_ben'`, ErrDeciderInactive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, db := newService(t)
			if tc.sql != "" {
				exec(t, db, tc.sql)
			}
			c := testCall()
			c.CallerID = tc.caller
			note, err := s.Make(ctx, c)
			if !errors.Is(err, tc.want) || note != "" {
				t.Fatalf("note %q, err %v; want %v", note, err, tc.want)
			}
		})
	}
	t.Run("removed decider", func(t *testing.T) {
		s, _ := newService(t)
		c := testCall()
		c.Approval.DeciderUserID = "u_none"
		if note, err := s.Make(ctx, c); err == nil || note != "" {
			t.Fatalf("note %q, err %v; want an error", note, err)
		}
	})
}

// A note is never cut: up to MaxBytes it goes out whole, beyond that there
// is none.
func TestNoteSizeLimit(t *testing.T) {
	s, _ := newService(t)
	longest, refused := 0, 0
	for n := 1000; n <= 4000; n += 10 {
		c := testCall()
		c.Args = map[string]any{"text": strings.Repeat("a", n)}
		note, err := s.Make(context.Background(), c)
		switch {
		case err == nil:
			if refused > 0 {
				t.Fatalf("%d bytes of text fit after %d did not", n, refused)
			}
			if len(note) > MaxBytes {
				t.Fatalf("a note of %d bytes went out", len(note))
			}
			longest = len(note)
		case errors.Is(err, ErrTooLarge):
			if note != "" {
				t.Fatal("a refused note was returned")
			}
			if refused == 0 {
				refused = n
			}
		default:
			t.Fatal(err)
		}
	}
	// 10 characters of text are at most 14 of base64.
	if refused == 0 || longest < MaxBytes-20 {
		t.Fatalf("longest note %d, first refused text %d", longest, refused)
	}
}

// The private key is in the database only sealed: neither the key nor its
// seed is there in the clear.
func TestKeyIsSealedAtRest(t *testing.T) {
	s, db := newService(t)
	var priv, pub []byte
	if err := db.QueryRow(`SELECT private_key, public_key FROM server_keys WHERE purpose = ?`, KeyPurpose).Scan(&priv, &pub); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pub, s.pub) {
		t.Fatal("the stored public key is not the signing key's")
	}
	seed := s.priv.Seed()
	for name, enc := range map[string]string{
		"raw": string(seed), "hex": hex.EncodeToString(seed),
		"base64": base64.RawStdEncoding.EncodeToString(seed), "base64url": base64.RawURLEncoding.EncodeToString(seed),
	} {
		if strings.Contains(string(priv), enc) {
			t.Errorf("the stored private key holds the seed as %s", name)
		}
	}
	if len(priv) <= ed25519.PrivateKeySize {
		t.Errorf("the stored private key is %d bytes: not a sealed value", len(priv))
	}
}

// A restart keeps the key; another secrets key, or none, turns notes off and
// changes nothing in the database.
func TestKeyAcrossStarts(t *testing.T) {
	ctx := context.Background()
	db := storetest.Open(t)
	cipher := newCipher(t)
	first, err := New(ctx, db, cipher)
	if err != nil {
		t.Fatal(err)
	}
	second, err := New(ctx, db, cipher)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := first.PublicKey()
	if b, ok := second.PublicKey(); !ok || a != b {
		t.Fatalf("the key changed on the second start: %+v, %+v", a, b)
	}

	off := func(name string, s *Service) {
		t.Helper()
		if _, ok := s.PublicKey(); ok {
			t.Errorf("%s: a public key", name)
		}
		if note, err := s.Make(ctx, testCall()); !errors.Is(err, ErrOff) || note != "" {
			t.Errorf("%s: note %q, err %v", name, note, err)
		}
	}
	other, err := New(ctx, db, newCipher(t))
	if err == nil {
		t.Error("another secrets key opened the stored key")
	}
	off("another secrets key", other)
	none, err := New(ctx, db, nil)
	if err != nil {
		t.Errorf("no cipher is no error: %v", err)
	}
	off("no cipher", none)
	off("nil service", nil)

	// A public key that is not the private key's is refused as well.
	exec(t, db, `UPDATE server_keys SET public_key = ? WHERE purpose = ?`, make([]byte, ed25519.PublicKeySize), KeyPurpose)
	swapped, err := New(ctx, db, cipher)
	if err == nil {
		t.Error("a swapped public key was accepted")
	}
	off("a swapped public key", swapped)

	fresh := storetest.Open(t)
	if _, err := New(ctx, fresh, nil); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := fresh.QueryRow(`SELECT COUNT(*) FROM server_keys WHERE purpose = ?`, KeyPurpose).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d keys stored without a cipher (%v)", n, err)
	}
}
