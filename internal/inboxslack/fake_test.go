package inboxslack

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeSlack is Slack for the tests: it records every call, refuses the
// blocks that Slack would refuse, and speaks Socket Mode.
type fakeSlack struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	next     int
	calls    []slackCall
	messages map[string]message // "<channel>/<ts>": what it shows now
	marks    map[string]any     // the metadata of each message
	now      func() time.Time   // the time of the messages
	order    []string           // the keys of messages, oldest first
	windows  []map[string]any   // views.open and views.update, oldest first
	homes    map[string][]any
	files    [][]byte
	users    map[string]map[string]any // by email
	scopes   string
	appID    string
	botUser  string
	onCall   func(method string) // runs before each call is handled
	fail     map[string][]string // method: the errors of its next calls

	conns   chan *websocket.Conn
	answers chan map[string]any // what the app sent over the socket
}

type slackCall struct {
	Method string
	Body   map[string]any
}

func newFakeSlack(t *testing.T) *fakeSlack {
	f := &fakeSlack{t: t, messages: map[string]message{}, marks: map[string]any{}, now: time.Now, homes: map[string][]any{}, users: map[string]map[string]any{},
		scopes: strings.Join(Scopes, ","), appID: "A1", botUser: "UBOT", fail: map[string][]string{},
		conns: make(chan *websocket.Conn, 4), answers: make(chan map[string]any, 32)}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSlack) addUser(email, id, name string) {
	f.users[email] = map[string]any{"id": id, "team_id": "T1", "name": name, "real_name": name, "deleted": false, "is_bot": false,
		"is_restricted": false, "is_ultra_restricted": false, "is_email_confirmed": true, "profile": map[string]any{"email": email}}
}

// failNext makes the next calls of method fail with these errors; an empty
// one lets its call pass. After "done:" the call does its work first, and
// "done:hangup" ends the connection without an answer.
func (f *fakeSlack) failNext(method string, codes ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[method] = append(f.fail[method], codes...)
}

func (f *fakeSlack) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/socket" {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			f.t.Errorf("accept: %v", err)
			return
		}
		_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"type":"hello","num_connections":1}`))
		f.conns <- c
		for {
			_, b, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			f.answers <- m
		}
	}
	b, _ := io.ReadAll(r.Body)
	if r.URL.Path == "/upload" {
		f.mu.Lock()
		f.files = append(f.files, b)
		f.mu.Unlock()
		return
	}
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	body := map[string]any{}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		if err := json.Unmarshal(b, &body); err != nil {
			f.t.Errorf("%s: %v", method, err)
		}
	} else {
		v, _ := url.ParseQuery(string(b))
		for k := range v {
			body[k] = v.Get(k)
		}
	}
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	out := map[string]any{"ok": true}
	lost := ""
	reply := func(code string) {
		if code == "" {
			code = lost
		}
		if code == "hangup" {
			panic(http.ErrAbortHandler)
		}
		if code != "" {
			out = map[string]any{"ok": false, "error": code}
		}
		_ = json.NewEncoder(w).Encode(out)
	}
	f.mu.Lock()
	hook := f.onCall
	f.mu.Unlock()
	if hook != nil {
		hook(method)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, slackCall{method, body})
	if q := f.fail[method]; len(q) > 0 {
		f.fail[method] = q[1:]
		code, done := strings.CutPrefix(q[0], "done:")
		switch {
		case done:
			lost = code
		case code == "":
		case code == "ratelimited":
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		default:
			reply(code)
			return
		}
	}
	if want := "xoxb-1"; method != "apps.connections.open" && token != want || method == "apps.connections.open" && token != "xapp-1-A1-1" {
		reply("invalid_auth")
		return
	}
	str := func(k string) string { s, _ := body[k].(string); return s }
	switch method {
	case "auth.test":
		w.Header().Set("X-OAuth-Scopes", f.scopes)
		out["team_id"], out["team"], out["user_id"], out["bot_id"] = "T1", "Acme", f.botUser, "B1"
	case "bots.info":
		out["bot"] = map[string]any{"app_id": f.appID}
	case "apps.connections.open":
		out["url"] = "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/socket"
	case "users.lookupByEmail":
		u := f.users[str("email")]
		if u == nil {
			reply("users_not_found")
			return
		}
		out["user"] = u
	case "conversations.open":
		out["channel"] = map[string]any{"id": "D-" + str("users")}
	case "chat.postMessage", "chat.update":
		blocks, _ := body["blocks"].([]any)
		if err := checkBlocks(blocks, "message"); err != nil {
			f.t.Errorf("%s: %v\n%s", method, err, b)
			reply("invalid_blocks")
			return
		}
		key := str("channel") + "/" + str("ts")
		if method == "chat.postMessage" {
			mark, tagged := body["metadata"].(map[string]any)
			if _, ok := mark["event_payload"].(map[string]any); tagged && (!ok || !eventType.MatchString(fmt.Sprint(mark["event_type"]))) {
				f.t.Errorf("metadata %v", mark)
			}
			f.next++
			out["ts"] = fmt.Sprintf("%d.%06d", f.now().Unix(), f.next)
			key = str("channel") + "/" + out["ts"].(string)
			f.order = append(f.order, key)
			f.marks[key] = body["metadata"]
		} else if _, ok := f.messages[key]; !ok {
			reply("message_not_found")
			return
		}
		f.messages[key] = message{Text: str("text"), Blocks: toBlocks(blocks)}
	case "conversations.history": // newest first, two on a page
		all := []map[string]any{}
		for _, key := range slices.Backward(f.order) {
			ts, here := strings.CutPrefix(key, str("channel")+"/")
			if here && ts > str("oldest") {
				m := map[string]any{"type": "message", "ts": ts, "text": f.messages[key].Text}
				if str("include_all_metadata") == "true" && f.marks[key] != nil {
					m["metadata"] = f.marks[key]
				}
				all = append(all, m)
			}
		}
		from, _ := strconv.Atoi(str("cursor"))
		to := min(from+2, len(all))
		out["messages"] = all[from:to]
		if out["has_more"] = to < len(all); to < len(all) {
			out["response_metadata"] = map[string]any{"next_cursor": strconv.Itoa(to)}
		}
	case "views.open", "views.update":
		v, _ := body["view"].(map[string]any)
		if err := checkView(v); err != nil {
			f.t.Errorf("%s: %v\n%s", method, err, b)
			reply("invalid_arguments")
			return
		}
		f.windows = append(f.windows, v)
	case "views.publish":
		v, _ := body["view"].(map[string]any)
		blocks, _ := v["blocks"].([]any)
		if err := checkBlocks(blocks, "home"); err != nil {
			f.t.Errorf("%s: %v\n%s", method, err, b)
			reply("invalid_arguments")
			return
		}
		f.homes[str("user_id")] = blocks
	case "files.getUploadURLExternal":
		out["upload_url"], out["file_id"] = f.srv.URL+"/upload", "F1"
	case "files.completeUploadExternal":
	default:
		f.t.Errorf("unexpected Slack method %s", method)
		reply("unknown_method")
		return
	}
	reply("")
}

var eventType = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func toBlocks(in []any) []block {
	out := make([]block, 0, len(in))
	for _, b := range in {
		out = append(out, b.(map[string]any))
	}
	return out
}

func (f *fakeSlack) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Method == method {
			n++
		}
	}
	return n
}

// shown are the messages of a channel, oldest first.
func (f *fakeSlack) shown(channel string) []message {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []message
	for _, k := range f.order {
		if strings.HasPrefix(k, channel+"/") {
			out = append(out, f.messages[k])
		}
	}
	return out
}

func (f *fakeSlack) lastTS(channel string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.order) - 1; i >= 0; i-- {
		if ts, ok := strings.CutPrefix(f.order[i], channel+"/"); ok {
			return ts
		}
	}
	return ""
}

func (f *fakeSlack) window(t *testing.T) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.windows) == 0 {
		t.Fatal("no window was opened")
	}
	return f.windows[len(f.windows)-1]
}

// words is every text of v (a message, a window, blocks), one per line.
func words(v any) string {
	b, _ := json.Marshal(v)
	var tree any
	_ = json.Unmarshal(b, &tree)
	var out []string
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			for _, k := range []string{"Text", "title", "text", "label", "hint", "description", "elements", "fields", "element", "options", "accessory", "Blocks", "blocks", "submit"} {
				if s, ok := x[k].(string); ok {
					out = append(out, s)
				} else if x[k] != nil {
					walk(x[k])
				}
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(tree)
	return strings.Join(out, "\n")
}

// elements collects every element with an action_id, by that id.
func elements(v any) map[string]map[string]any {
	b, _ := json.Marshal(v)
	var tree any
	_ = json.Unmarshal(b, &tree)
	out := map[string]map[string]any{}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			if id, ok := x["action_id"].(string); ok {
				out[id] = x
			}
			for _, e := range x {
				walk(e)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(tree)
	return out
}

// inputs are the input blocks of a window, by block id.
func inputs(v map[string]any) map[string]map[string]any {
	b, _ := json.Marshal(v["blocks"])
	var blocks []map[string]any
	_ = json.Unmarshal(b, &blocks)
	out := map[string]map[string]any{}
	for _, x := range blocks {
		if x["type"] == "input" {
			out[x["block_id"].(string)] = x
		}
	}
	return out
}

// ---- what Slack accepts (docs.slack.dev/reference/block-kit) ----

func checkView(v map[string]any) error {
	if v["type"] != "modal" {
		return fmt.Errorf("view type %v", v["type"])
	}
	for _, k := range []string{"title", "submit", "close"} {
		if v[k] != nil {
			if err := checkText(v[k], 24, "plain_text"); err != nil {
				return fmt.Errorf("%s: %w", k, err)
			}
		} else if k == "title" {
			return fmt.Errorf("no title")
		}
	}
	if s, _ := v["private_metadata"].(string); len(s) > 3000 {
		return fmt.Errorf("private_metadata has %d characters", len(s))
	}
	if b, _ := json.Marshal(v); len(b) > 250<<10 {
		return fmt.Errorf("the view has %d bytes", len(b))
	}
	blocks, _ := v["blocks"].([]any)
	if v["submit"] == nil {
		for _, b := range blocks {
			if b.(map[string]any)["type"] == "input" {
				return fmt.Errorf("a window with inputs needs a submit")
			}
		}
	}
	return checkBlocks(blocks, "modal")
}

func checkText(v any, limit int, kind string) error {
	m, _ := v.(map[string]any)
	s, _ := m["text"].(string)
	if m["type"] != kind {
		return fmt.Errorf("text type %v, want %s", m["type"], kind)
	}
	if n := len([]rune(s)); n == 0 || n > limit {
		return fmt.Errorf("text of %d characters (at most %d): %.60q", n, limit, s)
	}
	return nil
}

func checkBlocks(blocks []any, surface string) error {
	most := map[string]int{"message": 50, "modal": 100, "home": 100}[surface]
	if len(blocks) == 0 || len(blocks) > most {
		return fmt.Errorf("%d blocks in a %s", len(blocks), surface)
	}
	markdown, ids := 0, map[string]bool{}
	for i, x := range blocks {
		b, _ := x.(map[string]any)
		if id, ok := b["block_id"].(string); ok {
			if ids[id] || len(id) > 255 {
				return fmt.Errorf("block %d: block_id %q is used twice or too long", i, id)
			}
			ids[id] = true
		}
		if b["type"] == "markdown" {
			s, _ := b["text"].(string)
			if markdown += len([]rune(s)); s == "" || markdown > 12000 {
				return fmt.Errorf("block %d: %d characters of markdown", i, markdown)
			}
			continue
		}
		if err := checkBlock(b, surface); err != nil {
			return fmt.Errorf("block %d (%v): %w", i, b["type"], err)
		}
	}
	return nil
}

func checkBlock(b map[string]any, surface string) error {
	els, _ := b["elements"].([]any)
	switch b["type"] {
	case "divider":
		return nil
	case "header":
		return checkText(b["text"], 150, "plain_text")
	case "section":
		if err := checkText(b["text"], 3000, "mrkdwn"); err != nil {
			return err
		}
		if b["accessory"] != nil {
			return checkElement(b["accessory"], surface)
		}
		return nil
	case "context":
		if len(els) == 0 || len(els) > 10 {
			return fmt.Errorf("%d elements", len(els))
		}
		for _, e := range els {
			if err := checkText(e, 3000, "mrkdwn"); err != nil {
				return err
			}
		}
		return nil
	case "actions":
		if len(els) == 0 || len(els) > 25 {
			return fmt.Errorf("%d elements", len(els))
		}
		seen := map[any]bool{}
		for _, e := range els {
			if err := checkElement(e, surface); err != nil {
				return err
			}
			id := e.(map[string]any)["action_id"]
			if seen[id] {
				return fmt.Errorf("action_id %v is used twice", id)
			}
			seen[id] = true
		}
		return nil
	case "input":
		if surface == "message" {
			return fmt.Errorf("an input in a message")
		}
		if err := checkText(b["label"], 2000, "plain_text"); err != nil {
			return fmt.Errorf("label: %w", err)
		}
		if b["hint"] != nil {
			if err := checkText(b["hint"], 2000, "plain_text"); err != nil {
				return fmt.Errorf("hint: %w", err)
			}
		}
		return checkElement(b["element"], surface)
	case "rich_text":
		if len(els) == 0 {
			return fmt.Errorf("no elements")
		}
		for _, e := range els {
			inner, _ := e.(map[string]any)["elements"].([]any)
			if len(inner) == 0 {
				return fmt.Errorf("an empty rich text element")
			}
			for _, x := range inner {
				m := x.(map[string]any)
				if m["type"] == "text" && m["text"] == "" {
					return fmt.Errorf("an empty text")
				}
			}
		}
		return nil
	}
	return fmt.Errorf("unknown block type")
}

func checkOption(v any) error {
	o, _ := v.(map[string]any)
	if err := checkText(o["text"], 75, "plain_text"); err != nil {
		return err
	}
	if s, _ := o["value"].(string); s == "" || len(s) > 150 {
		return fmt.Errorf("option value %q", s)
	}
	if o["description"] != nil {
		return checkText(o["description"], 75, "plain_text")
	}
	return nil
}

func checkElement(v any, surface string) error {
	e, _ := v.(map[string]any)
	if id, _ := e["action_id"].(string); id == "" || len(id) > 255 {
		return fmt.Errorf("action_id %q", id)
	}
	opts, _ := e["options"].([]any)
	limits := map[string][2]int{"radio_buttons": {1, 10}, "checkboxes": {1, 10}, "static_select": {1, 100}, "multi_static_select": {1, 100}, "overflow": {1, 5}}
	kind, _ := e["type"].(string)
	if l, ok := limits[kind]; ok {
		if len(opts) < l[0] || len(opts) > l[1] {
			return fmt.Errorf("%s with %d options", kind, len(opts))
		}
		values := map[any]bool{}
		for _, o := range opts {
			if err := checkOption(o); err != nil {
				return fmt.Errorf("%s: %w", kind, err)
			}
			values[o.(map[string]any)["value"]] = true
		}
		if len(values) != len(opts) {
			return fmt.Errorf("%s: two options have one value", kind)
		}
		initial, _ := e["initial_options"].([]any)
		if e["initial_option"] != nil {
			initial = append(initial, e["initial_option"])
		}
		for _, i := range initial {
			ib, _ := json.Marshal(i)
			found := false
			for _, o := range opts {
				ob, _ := json.Marshal(o)
				found = found || string(ob) == string(ib)
			}
			if !found {
				return fmt.Errorf("%s: the initial option is not one of the options", kind)
			}
		}
		return nil
	}
	switch kind {
	case "button":
		if s, _ := e["style"].(string); s != "" && s != "primary" && s != "danger" {
			return fmt.Errorf("button style %q", s)
		}
		if s, _ := e["value"].(string); len(s) > 2000 {
			return fmt.Errorf("button value of %d characters", len(s))
		}
		if s, _ := e["url"].(string); len(s) > 3000 {
			return fmt.Errorf("button url of %d characters", len(s))
		}
		return checkText(e["text"], 75, "plain_text")
	case "plain_text_input":
		if n, ok := e["max_length"].(float64); ok && (n < 1 || n > 3000) {
			return fmt.Errorf("max_length %v", n)
		}
		return nil
	case "number_input":
		if surface != "modal" {
			return fmt.Errorf("a number input outside a window")
		}
		for _, k := range []string{"min_value", "max_value", "initial_value"} {
			if _, isText := e[k].(string); e[k] != nil && !isText {
				return fmt.Errorf("%s is not a string", k)
			}
		}
		return nil
	case "datepicker":
		if d, set := e["initial_date"]; set {
			if _, err := time.Parse(time.DateOnly, fmt.Sprint(d)); err != nil {
				return err
			}
		}
		return nil
	case "datetimepicker":
		if at, set := e["initial_date_time"]; set {
			if n, _ := at.(float64); n < 1e9 || n >= 1e10 {
				return fmt.Errorf("initial_date_time %v does not have ten digits", at)
			}
		}
		return nil
	}
	return fmt.Errorf("unknown element type %q", kind)
}

// receive waits for the next thing the app sent over the socket.
func (f *fakeSlack) receive(t *testing.T) map[string]any {
	t.Helper()
	select {
	case m := <-f.answers:
		return m
	case <-time.After(10 * time.Second):
		t.Fatal("the app sent nothing over the socket")
		return nil
	}
}
