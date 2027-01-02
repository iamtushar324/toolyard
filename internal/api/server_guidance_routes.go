package api

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/tusharbhardwaj/toolyard/internal/audit"
	"github.com/tusharbhardwaj/toolyard/internal/guidance"
	"github.com/tusharbhardwaj/toolyard/internal/upstreams"
)

// GET /v1/servers/{name}/guidance  the notes agents see about the server
// PUT /v1/servers/{name}/guidance  replace them (admin) {note, preferred, tools: {tool: note}}
//
// Guidance (internal/guidance) is advice: it grants and forbids nothing. An
// empty body clears it. Saving never reconnects the server.
func (s *Server) serversGuidance(w http.ResponseWriter, r *http.Request, name string) {
	switch r.Method {
	case http.MethodGet:
		srv, err := s.upstreams.Get(r.Context(), name)
		if errors.Is(err, upstreams.ErrNotFound) {
			writeError(w, http.StatusNotFound, err.Error())
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, guidanceAnswer(name, srv.Guidance))
	case http.MethodPut:
		u, err := s.requireAdmin(r)
		if err != nil {
			writeAuthError(w, err)
			return
		}
		var body guidance.Set
		if err := decode(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		set, err := s.upstreams.SetGuidance(r.Context(), name, body)
		switch {
		case errors.Is(err, upstreams.ErrNotFound):
			writeError(w, http.StatusNotFound, err.Error())
			return
		case errors.Is(err, upstreams.ErrInvalid):
			writeError(w, http.StatusBadRequest, err.Error())
			return
		case err != nil:
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		// The notes themselves stay out of the audit row: it says who
		// changed them, and the server holds what they say now.
		summary := name + ": notes for agents cleared"
		if set != nil {
			summary = fmt.Sprintf("%s: notes for agents saved (server note: %t, preferred: %t, tool notes: %d)",
				name, set.Note != "", set.Preferred, len(set.Tools))
		}
		_ = s.audit.Write(r.Context(), audit.Event{EventType: "server.guidance", AgentID: "user:" + u.ID, ResultSummary: summary})
		writeJSON(w, http.StatusOK, guidanceAnswer(name, set))
	default:
		writeError(w, http.StatusMethodNotAllowed, "GET or PUT")
	}
}

func guidanceAnswer(name string, set *guidance.Set) map[string]any {
	if set == nil {
		set = &guidance.Set{}
	}
	return map[string]any{"server": name, "guidance": set}
}
