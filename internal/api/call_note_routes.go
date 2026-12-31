package api

import (
	"net/http"

	"github.com/tusharbhardwaj/toolyard/internal/callnote"
)

// callNoteKeyPath answers the public key of the call notes. An upstream
// that wants a stronger check pins the key instead of reading it here.
const callNoteKeyPath = "/v1/call-note/key"

// CallNoteKey is what the route needs of *callnote.Service.
type CallNoteKey interface {
	PublicKey() (callnote.JWK, bool)
}

// callNoteKey handles GET /v1/call-note/key: the public key that verifies
// call notes (docs/guidelines/call-notes.md). It needs no session, because a
// public key is no secret and the upstream that reads it has none. 404 while
// notes are off.
func (s *Server) callNoteKey(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	if s.callNotes != nil {
		if key, ok := s.callNotes.PublicKey(); ok {
			writeJSON(w, http.StatusOK, key)
			return
		}
	}
	writeError(w, http.StatusNotFound, "call notes are off on this toolyard")
}
