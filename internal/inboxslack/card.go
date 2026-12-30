package inboxslack

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/actor"
	"github.com/tusharbhardwaj/toolyard/internal/inbox"
)

// Action ids of the app's buttons and fields.
const (
	actReview    = "ty_review"     // open the window with the calls and questions
	actOption    = "ty_opt"        // ty_opt:<n>: answer a question with one press
	actDeny      = "ty_deny"       // open the small window of a deny
	actMore      = "ty_more"       // the "remind me" menu
	actRead      = "ty_read"       // mark an update as read
	actReadAll   = "ty_read_all"   // mark every update of a digest as read
	actOpen      = "ty_open"       // a link to the page; nothing to do
	actLinkYes   = "ty_link_yes"   // connect this Slack account
	actLinkNo    = "ty_link_no"    // do not
	actLinkOff   = "ty_link_off"   // disconnect it
	actAcceptAll = "ty_accept_all" // in the window: accept every call
	actRejectAll = "ty_reject_all" // in the window: reject every call
	actValue     = "v"             // the element of every input
)

// item is one request with what the card says around it.
type item struct {
	R       *inbox.Request
	Agent   string
	Session string
	URL     string // the request's page in the dashboard, "" without a public URL
	Now     time.Time
	Loc     *time.Location
	// Simple leaves the agent's Markdown as plain text.
	Simple bool
}

// markdownBudget is how much Markdown one message or window may show.
func (it item) markdownBudget() *budget {
	if it.Simple {
		return &budget{}
	}
	return &budget{left: maxMarkdown}
}

var kindName = map[string]string{
	inbox.KindAccess: "asks for permission", inbox.KindQuestion: "has a question",
	inbox.KindBlocker: "is stuck", inbox.KindUpdate: "sent an update",
}

var reasonLead = map[string]string{"reminder": "Still waiting", "snooze_end": "Back, as you asked"}

func (it item) origin() string {
	s := "*" + esc(flat(it.Agent)) + "* " + kindName[it.R.Kind]
	if it.Session != "" {
		s += " · " + esc(flat(it.Session))
	}
	return s
}

func (it item) snoozed() bool { return it.R.SnoozedUntil > it.Now.UnixMilli() }

// card is the message of one open request. reason is why it was sent (the
// Reason of the Inbox notification).
func card(it item, reason string) message {
	r := it.R
	lead := it.Agent + ": " + r.Title
	if l := reasonLead[reason]; l != "" {
		lead = l + " · " + lead
	}
	bs := []block{header(r.Title)}
	origin := []string{it.origin()}
	if l := reasonLead[reason]; l != "" {
		origin = []string{"*" + l + "* · " + it.origin()}
	}
	if r.Urgency == inbox.UrgencyNow {
		origin = append(origin, "*Urgent*")
	}
	if r.ExpiresAt > 0 {
		origin = append(origin, "answer before "+at(r.ExpiresAt, it.Loc))
	}
	bs = append(bs, contextLine(origin...))
	if it.snoozed() {
		bs = append(bs, contextLine("Reminder set for "+at(r.SnoozedUntil, it.Loc)))
	}
	if s := flat(r.Summary); s != "" && s != flat(r.Message) {
		bs = append(bs, section("*"+esc(s)+"*"))
	}
	bs = append(bs, flagLines(r.AllFlags(), 6)...)
	left := it.markdownBudget()
	msg := chunks(strings.TrimSpace(r.Message), 1800)
	bs = append(bs, left.message(msg[0])...)
	if len(msg) > 1 {
		bs = append(bs, contextLine("The message goes on in “"+reviewLabel(r)+"”."))
	}
	if f := r.Facts; f != nil {
		bs = append(bs, facts([][2]string{{"Why now", f.WhyNow}, {"If it goes wrong", f.IfItGoesWrong}, {"Undo", f.Undo}}))
	}
	if n := len(r.Tools); n > 0 {
		bs = append(bs, section("*"+plural(n, "call", "calls")+" to decide*"))
		var lines []map[string]any
		for i, t := range r.Tools {
			if i == 8 {
				lines = append(lines, runs(run{text: fmt.Sprintf("…and %d more", n-i)}))
				break
			}
			mark := ""
			if highRisk(t) {
				mark = "🔴 "
			}
			lines = append(lines, runs(run{text: mark + strconv.Itoa(i+1) + ". "}, run{text: visible(t.Tool), code: true},
				run{text: " " + visible(clip(flat(t.Summary), 240))}))
		}
		bs = append(bs, rich(lines...))
	}
	bs = append(bs, questionLines(r, 6)...)
	if ev := evidenceLine(r); ev != "" {
		bs = append(bs, contextLine(ev))
	}
	bs = append(bs, cardActions(it)...)
	return message{Text: clip(flat(lead), 300), Blocks: bs}
}

// closed is the card of a request that needs nobody any more: what was
// decided, by whom and where. No buttons are left.
func closed(it item) message {
	r := it.R
	word, icon := outcome(r)
	bs := []block{header(r.Title), contextLine(it.origin()), section(icon + " *" + word + "*" + esc(who(r)) + when(r, it.Loc))}
	if r.Status == inbox.StatusApproved && len(r.Tools) > 0 || r.Status == inbox.StatusDenied && len(r.Tools) > 1 {
		var lines []map[string]any
		for i, t := range r.Tools {
			if i == 20 {
				lines = append(lines, runs(run{text: fmt.Sprintf("…and %d more", len(r.Tools)-i)}))
				break
			}
			mark := "⛔ "
			if t.Decision == inbox.ToolAllowed {
				mark = "✅ "
			}
			rs := []run{{text: mark}, {text: visible(t.Tool), code: true}, {text: " " + visible(clip(flat(t.Summary), 200))}}
			if t.Reason != "" {
				rs = append(rs, run{text: " — " + clip(flat(t.Reason), 200)})
			}
			lines = append(lines, runs(rs...))
		}
		bs = append(bs, rich(lines...))
	}
	if a := strings.TrimSpace(r.Answer); a != "" {
		bs = append(bs, rich(runs(run{text: clip(a, 2500)})))
	}
	if n := strings.TrimSpace(r.OwnerNote); n != "" {
		bs = append(bs, rich(runs(run{text: "Your note: ", bold: true}, run{text: clip(n, 1000)})))
	}
	if it.URL != "" {
		bs = append(bs, contextLine("<"+it.URL+"|Open in Toolyard>"))
	}
	return message{Text: clip(word+": "+flat(r.Title), 300), Blocks: bs}
}

// movedCard replaces a card that was sent again further down.
func movedCard(it item) message {
	return message{Text: "Sent again below: " + clip(flat(it.R.Title), 200), Blocks: []block{
		contextLine("*" + esc(flat(it.R.Title)) + "* is still open. The card is further down again."),
	}}
}

func outcome(r *inbox.Request) (word, icon string) {
	switch r.Status {
	case inbox.StatusApproved:
		n := 0
		for _, t := range r.Tools {
			if t.Decision == inbox.ToolAllowed {
				n++
			}
		}
		return fmt.Sprintf("Accepted %d of %s", n, plural(len(r.Tools), "call", "calls")), "✅"
	case inbox.StatusDenied:
		if r.Kind == inbox.KindAccess {
			return "Denied", "⛔"
		}
		return "Dismissed", "⛔"
	case inbox.StatusReturned:
		return "Sent back for a new plan", "↩️"
	case inbox.StatusAnswered:
		return "Answered", "✅"
	case inbox.StatusRead:
		return "Read", "✅"
	case inbox.StatusCancelled:
		return "Cancelled: no answer is needed", "⚪"
	case inbox.StatusExpired:
		return "Expired without an answer", "⚪"
	}
	return "Closed", "⚪"
}

func who(r *inbox.Request) string {
	if r.Status == inbox.StatusCancelled || r.Status == inbox.StatusExpired || r.DecidedBy == "" {
		return ""
	}
	how := map[string]string{
		actor.ViaSlack: " in Slack", actor.ViaDashboard: " on the Toolyard page", actor.ViaDashboardBatch: " on the Toolyard page",
		actor.ViaPasskey: " on the Toolyard page, with a passkey", actor.ViaPushToken: " from a notification", actor.ViaOperator: " with an operator token",
	}[r.DeciderVia]
	return " by " + flat(r.DecidedBy) + how
}

func when(r *inbox.Request, loc *time.Location) string {
	if r.DecidedAt == 0 {
		return ""
	}
	return " · " + at(r.DecidedAt, loc)
}

func cardActions(it item) []block {
	r := it.R
	var els []map[string]any
	switch r.Kind {
	case inbox.KindUpdate:
		els = append(els, button(actRead, "Mark as read", r.ID, "primary"))
	default:
		if opts := oneTap(r); opts != nil {
			for i, o := range opts {
				style := ""
				if o.recommended {
					style = "primary"
				}
				els = append(els, button(actOption+":"+strconv.Itoa(i), o.label, r.ID, style))
			}
			label := labelRead
			if takesWords(r) {
				label = labelWords
			}
			els = append(els, button(actReview, label, r.ID, ""))
		} else {
			els = append(els, button(actReview, reviewLabel(r), r.ID, "primary"))
		}
		if r.Kind == inbox.KindAccess {
			els = append(els, button(actDeny, "Deny", r.ID, "danger"))
		} else {
			els = append(els, button(actDeny, labelDismiss, r.ID, ""))
		}
	}
	if it.URL != "" {
		els = append(els, linkButton(labelPage, it.URL))
	}
	if r.Kind != inbox.KindUpdate {
		els = append(els, map[string]any{"type": "overflow", "action_id": actMore, "options": []map[string]any{
			option("Remind me in 1 hour", "1h|"+r.ID, ""), option("Remind me tonight at 21:00", "tonight|"+r.ID, ""),
			option("Remind me tomorrow at 09:30", "tomorrow|"+r.ID, ""),
		}})
	}
	return []block{{"type": "actions", "elements": els}}
}

func reviewLabel(r *inbox.Request) string {
	if r.Kind == inbox.KindAccess {
		return "Review and decide"
	}
	return "Answer"
}

// takesWords reports whether a request with one question also takes an answer
// in the person's own words.
func takesWords(r *inbox.Request) bool { return len(r.Questions) == 0 || r.Questions[0].AllowOther }

// The other buttons of a question's card.
const (
	labelRead    = "Read and answer"
	labelWords   = "Answer in words"
	labelDismiss = "Dismiss"
	labelPage    = "Open in Toolyard"
)

// tap is one answer a person gives with one press.
type tap struct {
	label       string // what the button shows
	recommended bool
	answer      func(d *inbox.Decision)
}

// oneTap is the answers of a request that one press can decide: one
// single-choice question with at most four options, or one yes/no question.
// Allowing a call is never one of them, and an item of toolyard itself is
// not either: its answer makes toolyard act (a changed skill goes live), so
// the person sees all of it in the window first.
func oneTap(r *inbox.Request) []tap {
	if r.Kind != inbox.KindQuestion && r.Kind != inbox.KindBlocker || r.System != nil {
		return nil
	}
	var out []tap
	if len(r.Questions) > 0 {
		if len(r.Questions) != 1 {
			return nil
		}
		q := r.Questions[0]
		v3 := func(label string, rec bool, v any) {
			out = append(out, tap{label, rec, func(d *inbox.Decision) { d.Answers = map[string]inbox.Answer{q.ID: {Value: v}} }})
		}
		switch q.Type {
		case inbox.QuestionYesNo:
			rec, has := q.Recommended.(bool)
			v3("Yes", has && rec, true)
			v3("No", has && !rec, false)
		case inbox.QuestionSingleChoice:
			for _, o := range q.Options {
				v3(o.Label, o.Recommended || q.Recommended == o.ID, o.ID)
			}
		}
	} else if q := oldQuestion(r); q.Type == inbox.QuestionSingleChoice {
		for _, o := range q.Options {
			id := o.ID
			out = append(out, tap{o.Label, o.Recommended, func(d *inbox.Decision) { d.Response = &inbox.Response{SelectedOptionIDs: []string{id}} }})
		}
	}
	if len(out) > 4 {
		return nil
	}
	seen := map[string]bool{}
	for _, other := range []string{labelRead, labelWords, labelDismiss, labelPage} {
		seen[strings.ToLower(other)] = true
	}
	for i := range out {
		label := visible(flat(out[i].label))
		key := strings.ToLower(label)
		if len([]rune(label)) > maxButton || seen[key] {
			return nil // the buttons would not show which one does what
		}
		out[i].label, seen[key] = label, true
	}
	return out
}

// oldQuestion is the question of a version 1 or 2 item (Decide reads a
// version 1 item the same way).
func oldQuestion(r *inbox.Request) inbox.Question {
	if r.Question != nil {
		return *r.Question
	}
	q := inbox.Question{Type: inbox.QuestionSingleChoice, MaxSelections: 1, Options: append([]inbox.Option(nil), r.Options...)}
	for i := range q.Options {
		q.Options[i].ID = fmt.Sprintf("option_%d", i+1)
	}
	return q
}

func questionLines(r *inbox.Request, most int) []block {
	if r.Kind == inbox.KindUpdate {
		return nil
	}
	var lines []map[string]any
	for i, q := range r.Questions {
		if i == most {
			lines = append(lines, runs(run{text: fmt.Sprintf("…and %d more", len(r.Questions)-i)}))
			break
		}
		if len(r.Questions) == 1 && flat(q.Prompt) == flat(r.Message) {
			break // the card has it already
		}
		lines = append(lines, runs(run{text: strconv.Itoa(i+1) + ". "}, run{text: clip(flat(q.Prompt), 400)}))
	}
	var out []block
	if len(lines) > 0 {
		out = append(out, section("*"+plural(len(r.Questions), "question", "questions")+"*"), rich(lines...))
	}
	if opts := oneTap(r); opts != nil {
		var details []inbox.Option
		if len(r.Questions) == 1 {
			details = r.Questions[0].Options
		} else {
			details = oldQuestion(r).Options
		}
		out = append(out, optionDetails(details, 0)...)
	}
	return out
}

// optionDetails writes the options out in full when a button or a choice
// shows only a part of one: a detail longer than most, or a long label.
func optionDetails(opts []inbox.Option, most int) []block {
	need := longLabels(opts)
	for _, o := range opts {
		need = need || len([]rune(flat(o.Detail))) > most
	}
	if !need {
		return nil
	}
	var lines []map[string]any
	for i, o := range opts {
		rs := []run{{text: strconv.Itoa(i+1) + ". "}, {text: visible(flat(o.Label)), bold: true}}
		if o.Recommended {
			rs = append(rs, run{text: " (recommended)"})
		}
		if o.Detail != "" {
			rs = append(rs, run{text: ": " + visible(flat(o.Detail))})
		}
		lines = append(lines, runs(rs...))
	}
	return []block{rich(lines...)}
}

// longLabels reports whether a label does not fit in a choice, with its
// number in front.
func longLabels(opts []inbox.Option) bool {
	for _, o := range opts {
		if len([]rune(visible(flat(o.Label)))) > maxOptionText-4 {
			return true
		}
	}
	return false
}

// lookAlike reports whether two options read the same in Slack, which shows
// several spaces as one. The Inbox compares the labels as they are written.
func lookAlike(opts []inbox.Option) bool {
	seen := map[string]bool{}
	for _, o := range opts {
		label := visible(flat(o.Label))
		if seen[label] {
			return true
		}
		seen[label] = true
	}
	return false
}

func flagLines(fs []inbox.Flag, most int) []block {
	seen := map[string]bool{}
	var parts []string
	for _, f := range fs {
		key := f.Label + "\n" + f.Why
		if seen[key] {
			continue
		}
		seen[key] = true
		icon := "🟠"
		if f.Level == inbox.LevelRed {
			icon = "🔴"
		}
		parts = append(parts, icon+" *"+esc(visible(flat(f.Label)))+"*: "+esc(visible(clip(flat(f.Why), 400))))
	}
	if len(parts) == 0 {
		return nil
	}
	if len(parts) > most {
		parts = append(parts[:most], fmt.Sprintf("…and %d more warnings", len(parts)-most))
	}
	return []block{section(strings.Join(parts, "\n"))}
}

func facts(rows [][2]string) block {
	var lines []map[string]any
	for _, row := range rows {
		if v := strings.TrimSpace(row[1]); v != "" {
			lines = append(lines, runs(run{text: row[0] + ": ", bold: true}, run{text: visible(v)}))
		}
	}
	if len(lines) == 0 {
		lines = append(lines, runs())
	}
	return rich(lines...)
}

func highRisk(t inbox.ToolRequest) bool {
	return inbox.HighRisk(&inbox.Request{Tools: []inbox.ToolRequest{t}})
}

var (
	mdImage   = regexp.MustCompile(`!\[([^\]\n]*)\]\(([^)\n]*)\)`)
	slackLink = regexp.MustCompile(`<([^<>|\s]+)\|([^<>]*)>`)
	// A link that shows a text needs "](" or a line with "]:".
	mdLink = strings.NewReplacer("<a ", "< a ", "<A ", "< A ", "](", "] (", "]:", "] :", "<@", "< @", "<!", "< !", "<#", "< #")
)

// messageText is agent-written Markdown for Slack, without its code blocks.
// A picture becomes its name and address, because the pictures are in the
// thread of the card. A link shows its address: its text could name another
// site. Nobody is mentioned. This holds in code inside a line too, where a
// space can appear after a bracket: what Slack takes for code is Slack's
// choice. The calls' values do not come through here.
func messageText(s string) string {
	s = mdImage.ReplaceAllStringFunc(s, func(m string) string {
		g := mdImage.FindStringSubmatch(m)
		return "🖼 " + first(g[1], "picture") + " (" + g[2] + ")"
	})
	return mdLink.Replace(slackLink.ReplaceAllString(s, "$2 ($1)"))
}

func evidenceLine(r *inbox.Request) string {
	n := map[string]int{}
	for _, a := range r.Attachments {
		n[a.Type]++
	}
	var parts []string
	for _, k := range []struct{ kind, one, many string }{
		{"image", "picture", "pictures"}, {"table", "table", "tables"}, {"chart", "chart", "charts"}, {"diff", "diff", "diffs"},
		{"code", "code sample", "code samples"}, {"log", "log", "logs"}, {"markdown", "note", "notes"},
		{"video", "video", "videos"}, {"file", "file", "files"}, {"link", "link", "links"},
	} {
		if c := n[k.kind]; c > 0 {
			parts = append(parts, plural(c, k.one, k.many))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	s := "Evidence: " + strings.Join(parts, ", ")
	if n["image"] > 0 {
		s += ". Pictures: see the thread of this message, or the Toolyard page."
	}
	return s
}

// ---- the exact values of a call ----

// jsonText is v as JSON, with <, > and & as they are.
func jsonText(v any, indent bool) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if indent {
		enc.SetIndent("", "  ")
	}
	if err := enc.Encode(v); err != nil {
		return "(this value cannot be shown)"
	}
	return strings.TrimSpace(b.String())
}

// valueText shows one exact value. A text of several lines keeps its lines,
// each behind a bar, so it cannot pass for another parameter.
func valueText(v any) string {
	var out string
	if s, ok := v.(string); ok && strings.Contains(s, "\n") {
		out = "text of " + plural(strings.Count(s, "\n")+1, "line", "lines") + "\n  | " + strings.ReplaceAll(s, "\n", "\n  | ")
	} else if out = jsonText(v, false); len(out) > 100 {
		if _, isText := v.(string); !isText {
			out = jsonText(v, true)
		}
	}
	return visible(out)
}

// constraintText says which values a parameter may have. A value with
// characters outside plain English text is also written out in codes: a
// letter of another alphabet can look like a Latin one.
func constraintText(c inbox.Constraint) string {
	var out string
	var raw any
	switch c.Op {
	case "eq":
		out, raw = "= "+valueText(c.Eq), c.Eq
	case "in":
		var vs []string
		for _, v := range c.In {
			vs = append(vs, "\n  - "+valueText(v))
		}
		out, raw = "one of:"+strings.Join(vs, ""), c.In
	case "prefix":
		out, raw = "starts with "+valueText(c.Prefix), c.Prefix
	case "range":
		switch {
		case c.Gte != nil && c.Lte != nil:
			out = fmt.Sprintf("from %s to %s", *c.Gte, *c.Lte)
		case c.Gte != nil:
			out = fmt.Sprintf("at least %s", *c.Gte)
		case c.Lte != nil:
			out = fmt.Sprintf("at most %s", *c.Lte)
		}
	case "limit":
		out, raw = "not known yet: "+valueText(c.Limit), c.Limit
		if c.Pattern != "" {
			out += "\n  must match " + valueText(c.Pattern)
		}
	case "any":
		out = "ANY VALUE"
	default:
		out = "(no limit is set)"
	}
	if raw != nil {
		if j := jsonText(raw, false); !ascii(j) && len(j) <= 2000 {
			out += "\n  in codes: " + codes(j)
		}
	}
	return out
}

// codes writes every character outside plain English text as \uXXXX.
func codes(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x7f {
			b.WriteRune(r)
		} else {
			fmt.Fprintf(&b, "\\u{%04x}", r)
		}
	}
	return b.String()
}

// callValues is every parameter of a call, one after the other.
func callValues(t inbox.ToolRequest) string {
	if len(t.Params) == 0 {
		return "(no parameters)"
	}
	names := make([]string, 0, len(t.Params))
	for p := range t.Params {
		names = append(names, p)
	}
	sort.Strings(names)
	lines := make([]string, len(names))
	for i, p := range names {
		name := visible(p)
		if !ascii(p) {
			name = codes(p)
		}
		lines[i] = strings.ReplaceAll(name, "\n", `\n`) + " " + constraintText(t.Params[p])
	}
	return strings.Join(lines, "\n")
}
