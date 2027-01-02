package api

import (
	"net/http"
	"strings"
	"testing"
)

// TestServerGuidanceRoutes: an admin reads and replaces a server's notes
// for agents; nobody else changes them; the audit log says who did, not
// what the notes say.
func TestServerGuidanceRoutes(t *testing.T) {
	e := newAccessTestServer(t)
	admin := e.cookieFor(t, e.admin.ID)
	member := e.cookieFor(t, e.member(t, "user_bob", "bob@example.com").ID)
	e.seedServer(t, "tracker", "ok", true)
	const path = "/v1/servers/tracker/guidance"

	if rec := e.do(t, admin, http.MethodGet, path, ""); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"guidance":{},"server":"tracker"}` {
		t.Fatalf("GET before = %d %s", rec.Code, rec.Body)
	}
	body := `{"note":" Agents write here. ","preferred":true,"tools":{"save_issue":"Read it first."}}`
	const want = `{"guidance":{"note":"Agents write here.","preferred":true,"tools":{"save_issue":"Read it first."}},"server":"tracker"}`
	if rec := e.do(t, member, http.MethodPut, path, body); rec.Code != http.StatusForbidden {
		t.Fatalf("PUT as a member = %d %s", rec.Code, rec.Body)
	}
	for _, step := range []struct {
		method, body string
	}{{http.MethodPut, body}, {http.MethodGet, ""}} {
		if rec := e.do(t, admin, step.method, path, step.body); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != want {
			t.Fatalf("%s = %d %s", step.method, rec.Code, rec.Body)
		}
	}
	if rec := e.do(t, admin, http.MethodGet, "/v1/servers", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"note":"Agents write here."`) {
		t.Fatalf("GET /v1/servers = %d %s", rec.Code, rec.Body)
	}
	for bad, code := range map[string]int{
		`{"note":"` + strings.Repeat("x", 401) + `"}`: http.StatusBadRequest,
		`{"tools":{"two words":"x"}}`:                 http.StatusBadRequest,
		`{"note":`:                                    http.StatusBadRequest,
	} {
		if rec := e.do(t, admin, http.MethodPut, path, bad); rec.Code != code {
			t.Errorf("PUT %.40s = %d %s", bad, rec.Code, rec.Body)
		}
	}
	if rec := e.do(t, admin, http.MethodPut, "/v1/servers/missing/guidance", body); rec.Code != http.StatusNotFound {
		t.Errorf("PUT on an unknown server = %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, admin, http.MethodPost, path, body); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d %s", rec.Code, rec.Body)
	}
	if rec := e.do(t, admin, http.MethodPut, path, `{}`); rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"guidance":{},"server":"tracker"}` {
		t.Errorf("clear = %d %s", rec.Code, rec.Body)
	}
	if n := e.auditRows(t, "server.guidance", ""); n != 2 {
		t.Errorf("%d audit rows, want 2", n)
	}
	var leaked int
	if err := e.db.QueryRow(`SELECT count(*) FROM audit_events WHERE event_type = 'server.guidance' AND result_summary LIKE '%write here%'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("audit rows with the notes' text: %d, %v", leaked, err)
	}
}
