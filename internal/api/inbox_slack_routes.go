package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/actor"
	"github.com/tusharbhardwaj/toolyard/internal/audit"
	"github.com/tusharbhardwaj/toolyard/internal/identity"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
	"github.com/tusharbhardwaj/toolyard/internal/inboxslack"
)

// The Slack channel of the Inbox (internal/inboxslack).
//
//	POST /v1/chat/slack/configure   admin: {"bot_token","app_token","auto_connect"}
//	POST /v1/chat/slack/enable      admin
//	POST /v1/chat/slack/disable     admin
//	POST /v1/chat/slack/auto_on     admin: connect the members by their email address
//	POST /v1/chat/slack/auto_off    admin
//	POST /v1/chat/slack/remove      admin: forget the app and every connected account
//	GET  /v1/me/slack               the caller's own connection
//	POST /v1/me/slack/connect       connect the caller's Slack account, or ask it to confirm
//	POST /v1/me/slack/disconnect    also: do not connect me by yourself
//	POST /v1/me/slack/test          send the caller a message
//	POST /v1/me/slack/passkey       {"skip": bool}: accept high-risk calls in Slack
//
// Every POST needs a person in a dashboard session: they say where decisions
// may come from, which no operator token may change (operatorScopeFor).

const (
	chatSlackPrefix = "/v1/chat/slack/"
	mySlackPrefix   = "/v1/me/slack/"
)

// InboxSlack is the Inbox's Slack channel, *inboxslack.Service.
type InboxSlack interface {
	Configure(ctx context.Context, botToken, appToken string, autoConnect *bool) error
	SetEnabled(ctx context.Context, on bool) error
	SetAutoConnect(ctx context.Context, on bool) error
	Remove(ctx context.Context) error
	Status(ctx context.Context) inboxslack.Status
	Mine(ctx context.Context, u *identity.User) (inboxslack.MyStatus, error)
	Connect(ctx context.Context, u *identity.User) error
	Disconnect(ctx context.Context, u *identity.User) error
	SetSkipPasskey(ctx context.Context, u *identity.User, skip bool) error
	Test(ctx context.Context, u *identity.User) error
}

func (s *Server) inboxSlackRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/chat/slack/", s.chatSlackDispatch)
	mux.HandleFunc("/v1/me/slack", s.mySlack)
	mux.HandleFunc("/v1/me/slack/connect", s.mySlackAction)
	mux.HandleFunc("/v1/me/slack/disconnect", s.mySlackAction)
	mux.HandleFunc("/v1/me/slack/test", s.mySlackAction)
	mux.HandleFunc("/v1/me/slack/passkey", s.mySlackAction)
}

// slackPerson is the signed-in person of a Slack channel request, or nil
// after the error was written.
func (s *Server) slackPerson(w http.ResponseWriter, r *http.Request, method string) *identity.User {
	u, err := s.requireUserFull(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return nil
	}
	if s.inboxSlack == nil {
		writeError(w, http.StatusServiceUnavailable, "the Slack channel is not wired")
		return nil
	}
	if r.Method != method {
		writeError(w, http.StatusMethodNotAllowed, method+" only")
		return nil
	}
	return u
}

func (s *Server) chatSlackDispatch(w http.ResponseWriter, r *http.Request) {
	if s.slackPerson(w, r, http.MethodPost) == nil {
		return
	}
	var err error
	action := strings.TrimPrefix(r.URL.Path, chatSlackPrefix)
	switch action {
	case "configure":
		var body struct {
			BotToken string `json:"bot_token"`
			AppToken string `json:"app_token"`
			// AutoConnect stays as it is when the caller does not send it.
			AutoConnect *bool `json:"auto_connect"`
		}
		if err := decode(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		err = s.inboxSlack.Configure(r.Context(), body.BotToken, body.AppToken, body.AutoConnect)
	case "enable", "disable":
		err = s.inboxSlack.SetEnabled(r.Context(), action == "enable")
	case "auto_on", "auto_off":
		err = s.inboxSlack.SetAutoConnect(r.Context(), action == "auto_on")
	case "remove":
		err = s.inboxSlack.Remove(r.Context())
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	st := s.inboxSlack.Status(r.Context())
	summary := st.Team
	if action == "configure" && st.AutoConnect {
		summary += " (connects people by their email address)"
	}
	s.auditChat(r, "chat.slack."+action, summary)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "slack": st})
}

func (s *Server) mySlack(w http.ResponseWriter, r *http.Request) {
	u, err := s.requireUserFull(r)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "GET only")
		return
	}
	if s.inboxSlack == nil {
		writeJSON(w, http.StatusOK, inboxslack.MyStatus{})
		return
	}
	s.writeMySlack(w, r, u)
}

func (s *Server) writeMySlack(w http.ResponseWriter, r *http.Request, u *identity.User) {
	st, err := s.inboxSlack.Mine(r.Context(), u)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) mySlackAction(w http.ResponseWriter, r *http.Request) {
	u := s.slackPerson(w, r, http.MethodPost)
	if u == nil {
		return
	}
	var err error
	switch strings.TrimPrefix(r.URL.Path, mySlackPrefix) {
	case "connect":
		err = s.inboxSlack.Connect(r.Context(), u)
	case "disconnect":
		err = s.inboxSlack.Disconnect(r.Context(), u)
	case "test":
		err = s.inboxSlack.Test(r.Context(), u)
	case "passkey":
		var body struct {
			Skip bool `json:"skip"`
		}
		if err := decode(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		err = s.inboxSlack.SetSkipPasskey(r.Context(), u, body.Skip)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.writeMySlack(w, r, u)
}

// AuditSlackDecision writes the inbox.decide row of what by decided in
// Slack: the same row as a decision on the page. The decision is saved
// already, so the row is written even when the caller stops waiting.
func (s *Server) AuditSlackDecision(ctx context.Context, req *inbox.Request, by actor.Decider, action, note string) {
	if s.audit == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	ev := audit.Event{EventType: "inbox.decide", AgentID: req.AgentID, Decision: action, Reason: note, ApprovalID: req.ID}
	ev.SetDecider(by)
	_ = s.audit.Write(ctx, ev)
}

// AuditSlackLink records that a person connected or disconnected their Slack
// account, that toolyard connected it by itself, or that they changed the
// passkey rule for it.
func (s *Server) AuditSlackLink(ctx context.Context, u *identity.User, event, account string) {
	if s.audit == nil {
		return
	}
	ev := audit.Event{EventType: "inbox.slack." + event, ResultSummary: account}
	ev.OwnerUserID, ev.OwnerEmail, ev.OwnerName = u.ID, u.Email, u.Label()
	_ = s.audit.Write(ctx, ev)
}
