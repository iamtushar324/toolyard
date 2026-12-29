package inboxslack

import (
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Limits of Slack's Block Kit (docs.slack.dev/reference/block-kit), in
// characters.
const (
	maxViewBlocks    = 100
	maxMessageBlocks = 50
	maxHeader        = 150
	maxSection       = 3000
	maxLabel         = 2000
	maxOptionText    = 75
	maxButton        = 30 // Slack takes 75, and can cut what is over 30 on the screen
	maxViewTitle     = 24
	maxInputText     = 3000
	maxMarkdown      = 12000 // all markdown blocks of one payload together
	maxViewBytes     = 250 << 10
	// preChunk is how much text one preformatted element holds here.
	preChunk = 2500
)

type (
	block = map[string]any
	view  = map[string]any
)

// clip shortens s to n characters, with an ellipsis when it cuts.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimRightFunc(string([]rune(s)[:n-1]), unicode.IsSpace) + "…"
}

// chunks splits s into parts of at most n characters, at line ends where
// that wastes at most half a part. Joined, the parts are s.
func chunks(s string, n int) []string {
	var out []string
	rs := []rune(s)
	for len(rs) > n {
		cut := n
		for i := n; i > n/2; i-- {
			if rs[i-1] == '\n' {
				cut = i
				break
			}
		}
		out = append(out, string(rs[:cut]))
		rs = rs[cut:]
	}
	return append(out, string(rs))
}

// esc makes agent-written text safe inside mrkdwn: no links, mentions or
// special commands.
func esc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// flat puts s on one line.
func flat(s string) string { return strings.Join(strings.Fields(s), " ") }

// visible writes out every character of a call's value that a reader cannot
// see or that changes the reading direction, so the text on the screen is
// the text that is sent.
func visible(s string) string {
	hidden := func(r rune) bool {
		return r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point) || r == utf8.RuneError)
	}
	if strings.IndexFunc(s, hidden) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if hidden(r) {
			fmt.Fprintf(&b, "\\u{%04x}", r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func ascii(s string) bool {
	for _, r := range s {
		if r > unicode.MaxASCII {
			return false
		}
	}
	return true
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// at shows a moment in the reader's own time zone (Slack replaces it).
func at(ms int64, loc *time.Location) string {
	t := time.UnixMilli(ms)
	return fmt.Sprintf("<!date^%d^{date_short_pretty} {time}|%s>", t.Unix(), t.In(loc).Format("2 Jan 15:04 MST"))
}

// ---- block builders ----

func plain(s string, n int) map[string]any {
	if s = clip(strings.TrimSpace(s), n); s == "" {
		s = "-"
	}
	return map[string]any{"type": "plain_text", "text": s, "emoji": false}
}

func mrkdwn(s string) map[string]any { return map[string]any{"type": "mrkdwn", "text": s} }

func header(s string) block { return block{"type": "header", "text": plain(flat(s), maxHeader)} }

func section(s string) block { return block{"type": "section", "text": mrkdwn(clip(s, maxSection))} }

func contextLine(parts ...string) block {
	var els []map[string]any
	for _, p := range parts {
		if p != "" {
			els = append(els, mrkdwn(clip(p, maxSection)))
		}
	}
	return block{"type": "context", "elements": els}
}

func divider() block { return block{"type": "divider"} }

// run is one piece of rich text. Slack shows it as it is: no markup in it
// has a meaning.
type run struct {
	text       string
	bold, code bool
}

func runs(rs ...run) map[string]any {
	els := []map[string]any{}
	for _, r := range rs {
		if r.text == "" {
			continue
		}
		e := map[string]any{"type": "text", "text": r.text}
		if r.bold || r.code {
			style := map[string]bool{}
			if r.bold {
				style["bold"] = true
			}
			if r.code {
				style["code"] = true
			}
			e["style"] = style
		}
		els = append(els, e)
	}
	if len(els) == 0 {
		els = append(els, map[string]any{"type": "text", "text": " "})
	}
	return map[string]any{"type": "rich_text_section", "elements": els}
}

func pre(s string) map[string]any {
	if s == "" {
		s = " "
	}
	return map[string]any{"type": "rich_text_preformatted", "elements": []map[string]any{{"type": "text", "text": s}}}
}

func rich(els ...map[string]any) block { return block{"type": "rich_text", "elements": els} }

func button(action, text, value, style string) map[string]any {
	b := map[string]any{"type": "button", "action_id": action, "text": plain(text, maxOptionText)}
	if value != "" {
		b["value"] = value
	}
	if style != "" {
		b["style"] = style
	}
	return b
}

func linkButton(text, url string) map[string]any {
	b := button(actOpen, text, "", "")
	b["url"] = url
	return b
}

func option(text, value, detail string) map[string]any {
	o := map[string]any{"text": plain(flat(text), maxOptionText), "value": value}
	if detail = flat(detail); detail != "" {
		o["description"] = plain(detail, maxOptionText)
	}
	return o
}

// input is an input block. hint and optional are left out when empty.
func input(id, label, hint string, optional bool, element map[string]any) block {
	b := block{"type": "input", "block_id": id, "label": plain(label, maxLabel), "element": element, "optional": optional}
	if hint = strings.TrimSpace(hint); hint != "" {
		b["hint"] = plain(hint, maxLabel)
	}
	return b
}

func textInput(multiline bool, maxLen int, initial string) map[string]any {
	e := map[string]any{"type": "plain_text_input", "action_id": actValue, "multiline": multiline}
	if maxLen > 0 {
		e["max_length"] = min(maxLen, maxInputText)
	}
	if initial != "" && utf8.RuneCountInString(initial) <= maxInputText {
		e["initial_value"] = initial
	}
	return e
}

// budget is what is left of the characters Slack allows in the markdown
// blocks of one payload.
type budget struct{ left int }

// maxParts is how many blocks one text of the agent may take.
const maxParts = 20

// message shows a text that an agent wrote in Markdown. A code block is
// shown as it is (a diff that changes a link must show both addresses); the
// rest goes through messageText. A text with very many code blocks is shown
// as it is from the start to the end.
func (b *budget) message(s string) []block {
	var out []block
	for _, p := range codeParts(s) {
		if !p.code {
			out = append(out, b.markdown(messageText(p.text))...)
			continue
		}
		for _, c := range chunks(visible(p.text), preChunk) {
			out = append(out, rich(pre(c)))
		}
	}
	if len(out) <= maxParts {
		return out
	}
	out = nil
	for _, c := range chunks(visible(strings.TrimSpace(s)), preChunk) {
		out = append(out, rich(runs(run{text: c})))
	}
	return out
}

// part is a piece of Markdown: the inside of a fenced code block, or the
// text between two of them.
type part struct {
	text string
	code bool
}

// codeParts splits Markdown at its fenced code blocks. A fence that it does
// not know (inside a list or a quote) stays text.
func codeParts(s string) []part {
	var out []part
	var lines []string
	open := "" // the fence that started the code block
	end := func(code bool) {
		if t := strings.Join(lines, "\n"); strings.TrimSpace(t) != "" {
			out = append(out, part{t, code})
		}
		lines = nil
	}
	for _, line := range strings.Split(s, "\n") {
		fence, rest := fenceOf(line)
		switch {
		case open == "" && fence != "" && (fence[0] == '~' || !strings.Contains(rest, "`")):
			end(false)
			open = fence
		case open != "" && strings.HasPrefix(fence, open) && strings.TrimSpace(rest) == "":
			end(true)
			open = ""
		default:
			lines = append(lines, line)
		}
	}
	end(open != "")
	return out
}

// fenceOf is the code fence at the start of a line, and what follows it.
func fenceOf(line string) (fence, rest string) {
	t := strings.TrimLeft(line, " ")
	if len(line)-len(t) > 3 {
		return "", ""
	}
	for _, c := range []string{"`", "~"} {
		if rest = strings.TrimLeft(t, c); len(t)-len(rest) >= 3 {
			return t[:len(t)-len(rest)], rest
		}
	}
	return "", ""
}

// markdown shows agent-written Markdown. What goes over the limit follows as
// plain text, so nothing of it is missing.
func (b *budget) markdown(s string) []block {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	n := utf8.RuneCountInString(s)
	if n <= b.left {
		b.left -= n
		return []block{{"type": "markdown", "text": s}}
	}
	var out []block
	head := ""
	if b.left > 500 {
		parts := chunks(s, b.left)
		head = parts[0]
		b.left = 0
		out = append(out, block{"type": "markdown", "text": head})
	}
	for _, p := range chunks(strings.TrimPrefix(s, head), preChunk) {
		if strings.TrimSpace(p) != "" {
			out = append(out, rich(runs(run{text: p})))
		}
	}
	return out
}
