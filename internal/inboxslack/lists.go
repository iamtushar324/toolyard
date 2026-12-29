package inboxslack

import (
	"strings"

	"github.com/tusharbhardwaj/toolyard/internal/inbox"
)

const (
	maxDigest = 20
	maxHome   = 45
)

// digestForms is the message with the updates that need no decision. Its
// button names the updates that it reads: the unread ones in this message,
// whatever the next version of the message lists.
func digestForms(items []item, page string) []message {
	var unread []string
	for _, it := range items {
		if it.R.IsOpen() {
			unread = append(unread, it.R.ID)
		}
	}
	bs := []block{header("Updates from your agents")}
	for _, it := range items {
		line := "*" + esc(flat(it.R.Title)) + "*\n" + esc(clip(flat(first(it.R.Summary, it.R.Message)), 400)) + "\n_" + esc(flat(it.Agent)) + "_"
		b := section(line)
		if it.R.IsOpen() {
			b["accessory"] = button(actReview, "Open", it.R.ID, "")
		} else {
			b["text"] = mrkdwn("✅ " + line)
		}
		bs = append(bs, b)
	}
	var els []map[string]any
	if len(unread) > 0 {
		els = append(els, button(actReadAll, "Mark all as read", strings.Join(unread, ","), "primary"))
	}
	if page != "" {
		els = append(els, linkButton("Open in Toolyard", page))
	}
	if len(els) > 0 {
		bs = append(bs, block{"type": "actions", "elements": els})
	}
	return []message{{Text: plural(len(items), "update", "updates") + " from your agents", Blocks: bs}}
}

// homeBlocks is the Home tab: every open item, those that need an answer
// first.
func homeBlocks(items []item, page string) []block {
	var asks, updates []item
	for _, it := range items {
		if it.R.Kind == inbox.KindUpdate {
			updates = append(updates, it)
		} else {
			asks = append(asks, it)
		}
	}
	bs := []block{header("Waiting for you")}
	if len(asks) == 0 {
		bs = append(bs, section("Nothing waits for your answer."))
	}
	left := maxHome
	rows := func(list []item) {
		for _, it := range list {
			if left == 0 {
				bs = append(bs, contextLine("There are more items on the Toolyard page."))
				return
			}
			left--
			label := "Open"
			if it.R.Kind != inbox.KindUpdate {
				label = reviewLabel(it.R)
			}
			mark := ""
			if inbox.HighRisk(it.R) {
				mark = "🔴 "
			}
			b := section(mark + "*" + esc(flat(it.R.Title)) + "*\n" + esc(clip(flat(it.R.Summary), 300)) + "\n" + it.origin())
			b["accessory"] = button(actReview, label, it.R.ID, "")
			bs = append(bs, b)
			if it.snoozed() {
				bs = append(bs, contextLine("Reminder set for "+at(it.R.SnoozedUntil, it.Loc)))
			}
		}
	}
	rows(asks)
	if len(updates) > 0 {
		bs = append(bs, divider(), header("Updates"))
		rows(updates)
	}
	if page != "" {
		bs = append(bs, divider(), block{"type": "actions", "elements": []map[string]any{linkButton("Open the Inbox in Toolyard", page)}})
	}
	return bs
}

// goneCard replaces a card whose item the person cannot see any more.
func goneCard(text string) message {
	return message{Text: text, Blocks: []block{contextLine(esc(text))}}
}

// bare is the smallest message that still reaches the person.
func bare(it item) message {
	if !it.R.IsOpen() {
		word, icon := outcome(it.R)
		return message{Text: word, Blocks: []block{section(icon + " *" + esc(flat(it.R.Title)) + "*: " + word + esc(who(it.R)))}}
	}
	els := []map[string]any{button(actReview, reviewLabel(it.R), it.R.ID, "primary")}
	if it.URL != "" {
		els = append(els, linkButton("Open in Toolyard", it.URL))
	}
	return message{Text: clip(strings.TrimSpace(it.Agent+": "+flat(it.R.Title)), 300), Blocks: []block{
		section("*" + esc(flat(it.R.Title)) + "*\n" + it.origin()), {"type": "actions", "elements": els},
	}}
}
