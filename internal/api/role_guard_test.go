package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/tusharbhardwaj/toolyard/internal/identity"
)

// newRecorder is a tiny alias so helper tests read naturally.
func newRecorder() *httptest.ResponseRecorder { return httptest.NewRecorder() }

var handleFuncRE = regexp.MustCompile(`mux\.HandleFunc\(\s*(?:"([^"]+)"|([A-Za-z_][A-Za-z0-9_]*))\s*,`)

// registeredRoutePaths scans this package's non-test sources for every
// mux.HandleFunc registration, so the guard test covers routes nobody
// remembered to list — including ones added after this test was written.
func registeredRoutePaths(t *testing.T) []string {
	t.Helper()
	consts := map[string]string{
		"MemoryWebhookIngestPath": MemoryWebhookIngestPath,
		"MemoryWebhookJobsPrefix": MemoryWebhookJobsPrefix,
		"callNoteKeyPath":         callNoteKeyPath,
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range handleFuncRE.FindAllStringSubmatch(string(src), -1) {
			switch {
			case m[1] != "":
				seen[m[1]] = true
			case m[2] != "":
				p, ok := consts[m[2]]
				if !ok {
					t.Fatalf("%s: mux.HandleFunc(%s, …) uses a constant this test doesn't know; add it to consts", f, m[2])
				}
				seen[p] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Strings(out)
	if len(out) < 90 {
		t.Fatalf("route scan found only %d routes; the regexp is probably stale", len(out))
	}
	return out
}

// concretePaths turns a registered pattern into request paths: exact
// routes as-is, prefix routes with one and two extra segments, plus the
// per-agent action paths the allowlist names.
func concretePaths(patterns []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range patterns {
		if strings.HasSuffix(p, "/") {
			add(p + "x")
			add(p + "x/y")
			continue
		}
		add(p)
	}
	for _, action := range []string{"rotate", "disable", "enable"} {
		add("/v1/agents/x/" + action)
	}
	add("/v1/me/connections/x/begin")
	add("/v1/approvals/x/decide")
	add("/v1/connections/hosts/x/revoke")
	for _, action := range []string{"begin", "poll", "cancel", "renew", "revoke", "handoff"} {
		add("/v1/connections/host/" + action)
	}
	for _, p := range []string{"/v1/inbox/sessions", "/v1/inbox/grants", "/v1/inbox/info", "/v1/inbox/batch", "/v1/passkeys/register/begin", "/v1/passkeys/register/finish"} {
		add(p)
	}
	sort.Strings(out)
	return out
}

// memberAllowlist is the contract: every (method, path) a member may call.
// Everything else on every registered route must be admin_only.
func memberAllowlist() map[string]bool {
	allowed := map[string]bool{}
	for _, mp := range []string{
		"GET /v1/health",
		"GET /v1/auth/me", "GET /v1/auth/config", "GET /v1/call-note/key",
		"POST /v1/auth/logout", "POST /v1/auth/login", "POST /v1/auth/clerk/session",
		"POST /v1/connect/t3",
		"GET /v1/inbox", "GET /v1/inbox/x", "GET /v1/inbox/sessions", "GET /v1/inbox/grants", "GET /v1/inbox/info",
		"POST /v1/inbox/batch", "POST /v1/passkeys/register/begin", "POST /v1/passkeys/register/finish", "GET /v1/passkeys",
		"GET /v1/agents", "POST /v1/agents", "POST /v1/agents/enroll",
		"POST /v1/agents/x/rotate", "POST /v1/agents/x/disable", "POST /v1/agents/x/enable",
		"DELETE /v1/agents/x",
		"GET /v1/me/servers",
		// Their own Slack account for their own Inbox.
		"GET /v1/me/slack", "POST /v1/me/slack/connect", "POST /v1/me/slack/disconnect", "POST /v1/me/slack/test", "POST /v1/me/slack/passkey",
		// Connected apps and per-agent scopes; the handlers act only on the
		// member's own apps and agents.
		"GET /v1/me/apps", "GET /v1/me/apps/config", "POST /v1/me/apps/rename", "POST /v1/me/apps/scope",
		"POST /v1/me/apps/revoke", "GET /v1/me/apps/catalog", "GET /v1/me/apps/audit",
		"GET /v1/me/agent-scopes", "POST /v1/me/agent-scopes",
		"GET /v1/connections/hosts", "POST /v1/connections/hosts/x/revoke",
		"POST /v1/connections/host/begin", "POST /v1/connections/host/poll", "POST /v1/connections/host/cancel",
		"POST /v1/connections/host/renew", "POST /v1/connections/host/revoke", "POST /v1/connections/host/handoff",
		"GET /v1/me/servers", "GET /v1/push/vapid_key", "POST /v1/push/subscribe", "DELETE /v1/push/subscribe",
		"GET /v1/approvals", "GET /v1/approvals/x", "POST /v1/approvals/x/decide",
		"POST /v1/approvals/decide-batch", "POST /v1/approvals/decide-by-token",
		"GET /v1/me/identity-key", "POST /v1/me/identity-key/reveal",
		// My connections, and the OAuth return routes a member's own
		// sign-in comes back through (the handlers check whose flow it is).
		"GET /v1/me/connections", "POST /v1/me/connections/x/begin", "DELETE /v1/me/connections/x",
		"GET /v1/mcp-oauth/callback", "POST /v1/mcp-oauth/paste",
		// A one-time connect link an agent gave the member (the ticket is
		// the credential; the handler starts only their own sign-in).
		"GET /v1/connect/link/x", "POST /v1/connect/link/x",
		// The agent skills listing answers only an agent bearer; a member's
		// cookie riding along changes nothing.
		"GET /v1/skills/sources",
		// The Skills page routes a skill contributor uses; the handlers
		// refuse every other member and other people's sources
		// (skillsManagerRoute, skills_sharing_routes.go).
		"POST /v1/skills/sources", "GET /v1/skills/sources/x", "PATCH /v1/skills/sources/x", "DELETE /v1/skills/sources/x",
		"GET /v1/skills/admin/me", "GET /v1/skills/admin/people", "GET /v1/skills/admin/sources",
	} {
		allowed[mp] = true
	}
	for _, p := range []string{
		"/v1/agents/exchange", "/v1/agents/whoami", "/v1/agents/tools", "/v1/agents/tools/run",
		"/v1/agents/approvals/x", "/v1/agents/approvals/x/y",
		// Bearer-only (agent or session token): a cookie changes nothing.
		"/v1/agents/session-tokens", "/v1/agents/session-tokens/x", "/v1/agents/session-tokens/x/y",
		"/v1/code/run", "/v1/code/runs/x", "/v1/code/runs/x/y",
		"/v1/code/files", "/v1/code/files/x", "/v1/code/files/x/y",
		"/v1/code/docs/x", "/v1/code/docs/x/y", "/v1/code/search",
		"/v1/code/openapi.json", "/v1/code/ty",
		"/v1/jobs", "/v1/jobs/x", "/v1/jobs/x/y",
		// Agent skills routes; a bundle download's ticket is its own
		// credential. Of /v1/skills/sources only the GET (the agent
		// listing) and the POST (a contributor's source), listed above.
		"/v1/skills/search", "/v1/skills/recommend", "/v1/skills/get", "/v1/skills/read", "/v1/skills/grep", "/v1/skills/list", "/v1/skills/proposal",
		"/v1/skills/bundle", "/v1/skills/bundle/x", "/v1/skills/versions", "/v1/skills/create", "/v1/skills/update",
	} {
		for _, m := range guardMethods {
			allowed[m+" "+p] = true
		}
	}
	return allowed
}

var guardMethods = []string{http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete}

func TestRoleGuardEveryRoute(t *testing.T) {
	e := newAccessTestServer(t)
	m := e.member(t, "user_m", "m@beknown.work")
	adminCookie := e.cookieFor(t, e.admin.ID)
	memberCookie := e.cookieFor(t, m.ID)

	// The guard in front of a stub: 204 means "passed through". The stub
	// also records whether the guard cached the user in the context.
	var sawUser *identity.User
	guard := e.srv.RoleGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawUser, _ = r.Context().Value(ctxUserKey).(*identity.User)
		w.WriteHeader(http.StatusNoContent)
	}))
	call := func(cookie *http.Cookie, method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, req)
		return rec
	}
	isAdminOnly := func(rec *httptest.ResponseRecorder) bool {
		return rec.Code == http.StatusForbidden && strings.Contains(rec.Body.String(), `"admin_only"`)
	}

	allowed := memberAllowlist()
	paths := concretePaths(registeredRoutePaths(t))
	checked := 0
	for _, p := range paths {
		if !strings.HasPrefix(p, "/v1/") {
			continue
		}
		for _, method := range guardMethods {
			key := method + " " + p
			rec := call(memberCookie, method, p)
			switch {
			case allowed[key] && rec.Code != http.StatusNoContent:
				t.Errorf("member %s: got %d %s, want pass-through", key, rec.Code, strings.TrimSpace(rec.Body.String()))
			case !allowed[key] && !isAdminOnly(rec):
				t.Errorf("member %s: got %d %s, want 403 admin_only", key, rec.Code, strings.TrimSpace(rec.Body.String()))
			}
			sawUser = nil
			if rec := call(adminCookie, method, p); rec.Code != http.StatusNoContent || isAdminOnly(rec) {
				t.Errorf("admin %s: got %d %s, want pass-through", key, rec.Code, strings.TrimSpace(rec.Body.String()))
			} else if sawUser == nil || sawUser.ID != e.admin.ID {
				t.Errorf("admin %s: user not cached in context (%v)", key, sawUser)
			}
			checked++
		}
	}
	// Every allowlisted entry must correspond to a real registered route,
	// otherwise the allowlist is drifting from the router.
	pathSet := map[string]bool{}
	for _, p := range paths {
		pathSet[p] = true
	}
	for key := range allowed {
		_, p, _ := strings.Cut(key, " ")
		if !pathSet[p] {
			t.Errorf("allowlist names %q, which no registered route serves", key)
		}
	}
	t.Logf("checked %d method×path combinations over %d paths", checked, len(paths))
}

func TestRoleGuardPassThrough(t *testing.T) {
	e := newAccessTestServer(t)
	m := e.member(t, "user_m", "m@beknown.work")
	guard := e.srv.RoleGuard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	call := func(cookie *http.Cookie, method, path string) int {
		req := httptest.NewRequest(method, path, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, req)
		return rec.Code
	}
	// No cookie: the handler decides (bearer routes, login, 401s).
	if c := call(nil, http.MethodGet, "/v1/settings"); c != http.StatusNoContent {
		t.Errorf("no cookie: %d", c)
	}
	// Garbage cookie: same.
	if c := call(&http.Cookie{Name: sessionCookieName, Value: "nonsense"}, http.MethodGet, "/v1/settings"); c != http.StatusNoContent {
		t.Errorf("garbage cookie: %d", c)
	}
	// Blocked member: the cookie no longer resolves, so pass through and
	// let the handler 401.
	memberCookie := e.cookieFor(t, m.ID)
	if c := call(memberCookie, http.MethodGet, "/v1/settings"); c != http.StatusForbidden {
		t.Errorf("active member on admin route: %d, want 403", c)
	}
	if err := e.id.SetStatus(t.Context(), m.ID, identity.StatusBlocked, "x"); err != nil {
		t.Fatal(err)
	}
	if c := call(memberCookie, http.MethodGet, "/v1/settings"); c != http.StatusNoContent {
		t.Errorf("blocked member: %d, want pass-through", c)
	}
	if err := e.id.SetStatus(t.Context(), m.ID, identity.StatusActive, ""); err != nil {
		t.Fatal(err)
	}
	// Outside /v1 the guard does nothing.
	memberCookie = e.cookieFor(t, m.ID)
	if c := call(memberCookie, http.MethodGet, "/login"); c != http.StatusNoContent {
		t.Errorf("member on /login: %d", c)
	}
	// Unclean paths are refused for members: the mux would redirect them
	// anyway, but the guard doesn't guess.
	if c := call(memberCookie, http.MethodGet, "/v1/agents/../users"); c != http.StatusForbidden {
		t.Errorf("member unclean path: %d, want 403", c)
	}
	// Full chain: a member hitting an admin route through the real mux gets
	// the guard's 403, not the handler's answer.
	rec := e.do(t, memberCookie, http.MethodGet, "/v1/settings", "")
	if rec.Code != http.StatusForbidden || decodeJSON(t, rec)["error"] != "admin_only" {
		t.Errorf("member GET /v1/settings via chain: %d %s", rec.Code, rec.Body.String())
	}
	// And an allowed member route reaches its handler.
	if rec := e.do(t, memberCookie, http.MethodGet, "/v1/agents", ""); rec.Code != http.StatusOK {
		t.Errorf("member GET /v1/agents via chain: %d %s", rec.Code, rec.Body.String())
	}
}
