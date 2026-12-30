package inboxslack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/identity"
)

const (
	defaultAPIBase = "https://slack.com/api"
	callTimeout    = 15 * time.Second
	maxResponse    = 4 << 20
)

// slackError is an answer of the Slack Web API that is not ok.
type slackError struct {
	Method     string
	Code       string // Slack's error string, or "http_<status>"
	RetryAfter time.Duration
	Details    []string // response_metadata.messages: which block is wrong
}

func (e *slackError) Error() string {
	s := "slack " + e.Method + ": " + e.Code
	if len(e.Details) > 0 {
		s += " (" + strings.Join(e.Details, "; ") + ")"
	}
	return s
}

// errorCode is Slack's error string in err, "" when err is something else
// (a network error).
func errorCode(err error) string {
	var se *slackError
	if errors.As(err, &se) {
		return se.Code
	}
	return ""
}

func retryAfter(err error) time.Duration {
	var se *slackError
	if errors.As(err, &se) {
		return se.RetryAfter
	}
	return 0
}

// client calls the Slack Web API with one installation's tokens.
type client struct {
	base string
	http *http.Client
	bot  string // xoxb-…
	app  string // xapp-…, only for apps.connections.open
	// live, when set, is asked before every call: an error stops the call.
	live func() error
}

func (c *client) httpClient() *http.Client {
	if c.http != nil {
		return c.http
	}
	return http.DefaultClient
}

// post calls method with a JSON body and decodes the answer into out.
func (c *client) post(ctx context.Context, method string, body, out any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	_, err = c.do(ctx, method, c.bot, "application/json; charset=utf-8", b, out)
	return err
}

// form calls method with form fields, for the methods that take no JSON.
func (c *client) form(ctx context.Context, method, token string, v url.Values, out any) (http.Header, error) {
	return c.do(ctx, method, token, "application/x-www-form-urlencoded", []byte(v.Encode()), out)
}

// on returns the error of live.
func (c *client) on() error {
	if c.live == nil {
		return nil
	}
	return c.live()
}

func (c *client) do(ctx context.Context, method, token, contentType string, body []byte, out any) (http.Header, error) {
	if err := c.on(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/"+method, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("slack %s: %w", method, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		secs, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return nil, &slackError{Method: method, Code: "ratelimited", RetryAfter: time.Duration(max(secs, 1)) * time.Second}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return nil, fmt.Errorf("slack %s: %w", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &slackError{Method: method, Code: "http_" + strconv.Itoa(resp.StatusCode)}
	}
	var env struct {
		OK       bool   `json:"ok"`
		Error    string `json:"error"`
		Metadata struct {
			Messages []string `json:"messages"`
		} `json:"response_metadata"`
	}
	if err := json.Unmarshal(b, &env); err != nil {
		return nil, fmt.Errorf("slack %s: %w", method, err)
	}
	if !env.OK {
		return nil, &slackError{Method: method, Code: env.Error, Details: env.Metadata.Messages}
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return nil, fmt.Errorf("slack %s: %w", method, err)
		}
	}
	return resp.Header, nil
}

type authInfo struct {
	TeamID string `json:"team_id"`
	Team   string `json:"team"`
	UserID string `json:"user_id"`
	BotID  string `json:"bot_id"`
	scopes []string
}

// authTest says which workspace and bot the bot token belongs to, and which
// scopes it has (empty when Slack does not say).
func (c *client) authTest(ctx context.Context) (*authInfo, error) {
	var a authInfo
	h, err := c.form(ctx, "auth.test", c.bot, url.Values{}, &a)
	if err != nil {
		return nil, err
	}
	for _, s := range strings.Split(h.Get("X-OAuth-Scopes"), ",") {
		if s = strings.TrimSpace(s); s != "" {
			a.scopes = append(a.scopes, s)
		}
	}
	return &a, nil
}

// appID is the Slack app the bot belongs to, "" when Slack does not say.
func (c *client) appID(ctx context.Context, botID string) string {
	var out struct {
		Bot struct {
			AppID string `json:"app_id"`
		} `json:"bot"`
	}
	if _, err := c.form(ctx, "bots.info", c.bot, url.Values{"bot": {botID}}, &out); err != nil {
		return ""
	}
	return out.Bot.AppID
}

type slackUser struct {
	ID       string `json:"id"`
	TeamID   string `json:"team_id"`
	Name     string `json:"name"`
	RealName string `json:"real_name"`
	Deleted  bool   `json:"deleted"`
	IsBot    bool   `json:"is_bot"`
	// Guests of the workspace, and people of another one. nil: Slack did not
	// say it.
	Restricted      *bool `json:"is_restricted"`
	UltraRestricted *bool `json:"is_ultra_restricted"`
	Stranger        bool  `json:"is_stranger"`
	External        bool  `json:"is_external"`
	EmailConfirmed  *bool `json:"is_email_confirmed"`
	Profile         struct {
		DisplayName string `json:"display_name"`
		Email       string `json:"email"`
	} `json:"profile"`
}

// full reports whether Slack says that this is a full member of the
// workspace who confirmed this email address. What Slack leaves out counts
// as no.
func (u *slackUser) full(teamID, email string) bool {
	says := func(v *bool, want bool) bool { return v != nil && *v == want }
	return says(u.Restricted, false) && says(u.UltraRestricted, false) && says(u.EmailConfirmed, true) && !u.Stranger && !u.External &&
		u.TeamID == teamID && (u.Profile.Email == "" || identity.EmailEqual(u.Profile.Email, email))
}

func (u *slackUser) label() string {
	for _, s := range []string{u.Profile.DisplayName, u.RealName, u.Name, u.ID} {
		if s = strings.TrimSpace(s); s != "" {
			return s
		}
	}
	return ""
}

func (c *client) userByEmail(ctx context.Context, email string) (*slackUser, error) {
	var out struct {
		User slackUser `json:"user"`
	}
	if _, err := c.form(ctx, "users.lookupByEmail", c.bot, url.Values{"email": {email}}, &out); err != nil {
		return nil, err
	}
	return &out.User, nil
}

// openDM is the id of the app's direct message with a Slack user.
func (c *client) openDM(ctx context.Context, userID string) (string, error) {
	var out struct {
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	if err := c.post(ctx, "conversations.open", map[string]any{"users": userID}, &out); err != nil {
		return "", err
	}
	return out.Channel.ID, nil
}

// message is what the app shows in one Slack message: Text is the
// notification line, as plain text, and Blocks the message itself.
type message struct {
	Text   string
	Blocks []block
}

// postMessage sends a message. id, when set, is its hidden mark, by which
// findMessage finds it. Every app of the workspace can read a mark, so it
// says nothing else.
func (c *client) postMessage(ctx context.Context, channel, id string, m message) (ts string, err error) {
	body := map[string]any{"channel": channel, "text": esc(m.Text), "blocks": m.Blocks, "unfurl_links": false, "unfurl_media": false}
	if id != "" {
		body["metadata"] = map[string]any{"event_type": markType, "event_payload": map[string]string{"id": id}}
	}
	var out struct {
		TS string `json:"ts"`
	}
	err = c.post(ctx, "chat.postMessage", body, &out)
	return out.TS, err
}

const markType = "toolyard_inbox_message"

// findMessage looks for the message with this mark that Slack got after
// since, and returns "" when it is not in the conversation.
func (c *client) findMessage(ctx context.Context, channel, id string, since time.Time) (ts string, err error) {
	q := url.Values{"channel": {channel}, "oldest": {strconv.FormatInt(since.Unix(), 10)}, "include_all_metadata": {"true"}, "limit": {"50"}}
	for range 100 {
		var out struct {
			Messages []struct {
				TS       string `json:"ts"`
				Metadata struct {
					Type    string `json:"event_type"`
					Payload struct {
						ID any `json:"id"`
					} `json:"event_payload"`
				} `json:"metadata"`
			} `json:"messages"`
			Next struct {
				Cursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		if _, err := c.form(ctx, "conversations.history", c.bot, q, &out); err != nil {
			return "", err
		}
		for _, m := range out.Messages {
			if m.Metadata.Type == markType && m.Metadata.Payload.ID == id {
				return m.TS, nil
			}
		}
		if out.Next.Cursor == "" {
			return "", nil
		}
		q.Set("cursor", out.Next.Cursor)
	}
	return "", errors.New("slack conversations.history: too many messages")
}

func (c *client) updateMessage(ctx context.Context, channel, ts string, m message) error {
	return c.post(ctx, "chat.update", map[string]any{"channel": channel, "ts": ts, "text": esc(m.Text), "blocks": m.Blocks}, nil)
}

func (c *client) openView(ctx context.Context, trigger string, v view) error {
	return c.post(ctx, "views.open", map[string]any{"trigger_id": trigger, "view": v}, nil)
}

// updateView replaces an open window. hash, when set, makes Slack refuse the
// update if the window changed since it was read.
func (c *client) updateView(ctx context.Context, id, hash string, v view) error {
	body := map[string]any{"view_id": id, "view": v}
	if hash != "" {
		body["hash"] = hash
	}
	return c.post(ctx, "views.update", body, nil)
}

func (c *client) publishHome(ctx context.Context, userID string, blocks []block) error {
	return c.post(ctx, "views.publish", map[string]any{"user_id": userID, "view": view{"type": "home", "blocks": blocks}}, nil)
}

// uploadToThread puts one picture in the thread under a message.
func (c *client) uploadToThread(ctx context.Context, channel, threadTS, name, title string, data []byte) error {
	var up struct {
		URL    string `json:"upload_url"`
		FileID string `json:"file_id"`
	}
	if _, err := c.form(ctx, "files.getUploadURLExternal", c.bot, url.Values{
		"filename": {name}, "length": {strconv.Itoa(len(data))},
	}, &up); err != nil {
		return err
	}
	if err := c.on(); err != nil {
		return err
	}
	uctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(uctx, http.MethodPost, up.URL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("slack upload: %w", err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponse))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &slackError{Method: "upload", Code: "http_" + strconv.Itoa(resp.StatusCode)}
	}
	return c.post(ctx, "files.completeUploadExternal", map[string]any{
		"files": []map[string]string{{"id": up.FileID, "title": title}}, "channel_id": channel, "thread_ts": threadTS,
	}, nil)
}

// openSocket asks for a Socket Mode address with the app-level token.
func (c *client) openSocket(ctx context.Context) (string, error) {
	var out struct {
		URL string `json:"url"`
	}
	if _, err := c.form(ctx, "apps.connections.open", c.app, url.Values{}, &out); err != nil {
		return "", err
	}
	if out.URL == "" {
		return "", errors.New("slack apps.connections.open: no address")
	}
	return out.URL, nil
}
