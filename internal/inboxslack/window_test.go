package inboxslack

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/inbox"
)

func num(v float64) *float64 { return &v }

// everyQuestion is one question of every type.
func everyQuestion() []inbox.QuestionSpec {
	opts := []inbox.Option{{ID: "stage", Label: "Stage", Detail: "The copy with test data."}, {ID: "prod", Label: "Production"}, {ID: "none", Label: "Neither", Exclusive: true}}
	return []inbox.QuestionSpec{
		{ID: "notes", Type: inbox.QuestionFreeText, Prompt: "Anything I should know?", Help: "One line is enough.", Multiline: true, MaxLength: 500},
		{ID: "env", Type: inbox.QuestionSingleChoice, Prompt: "Where should it run first?", Options: opts[:2], Recommended: "stage"},
		{ID: "checks", Type: inbox.QuestionMultipleChoice, Prompt: "Which checks must pass?", Options: opts, MinSelections: 1, AllowOther: true},
		{ID: "notify", Type: inbox.QuestionYesNo, Prompt: "Shall I tell the team?", Default: true},
		{ID: "budget", Type: inbox.QuestionNumber, Prompt: "How many dollars may I spend?", Min: num(0), Max: num(500), Step: num(25), Unit: "USD", Default: 50.0},
		{ID: "start", Type: inbox.QuestionDate, Prompt: "From which day?", Default: "2026-11-01"},
		{ID: "window", Type: inbox.QuestionDateTime, Prompt: "When does the change window open?"},
		{ID: "confidence", Type: inbox.QuestionScale, Prompt: "How confident are you in the plan?", MinLabel: "Not at all", MaxLabel: "Fully"},
		{ID: "priorities", Type: inbox.QuestionRanking, Prompt: "Order these by importance.",
			Options: []inbox.Option{{ID: "speed", Label: "Speed"}, {ID: "cost", Label: "Cost"}, {ID: "safety", Label: "Safety"}}},
	}
}

// everyAnswer fills in the window of everyQuestion.
func everyAnswer(at time.Time) map[string]any {
	return map[string]any{
		"q:0":         write("Keep the flag off."),
		"q:1":         pick("0"),
		"q:2":         map[string]any{"type": "checkboxes", "selected_options": []any{map[string]any{"value": "0"}, map[string]any{"value": "1"}}},
		"q:2:other":   write("Also the smoke test."),
		"q:3":         pick("no"),
		"q:4":         map[string]any{"type": "number_input", "value": "125"},
		"q:5":         map[string]any{"type": "datepicker", "selected_date": "2026-11-02"},
		"q:6":         map[string]any{"type": "datetimepicker", "selected_date_time": at.Unix()},
		"q:7":         pick("4"),
		"q:8:place:0": pick("2"),
		"q:8:place:1": pick("0"),
		"q:8:place:2": pick("1"),
	}
}

// Slack's picker takes only times of ten digits, the years 2001 to 2286.
func TestAnOldDefaultTimeStillOpensTheWindow(t *testing.T) {
	e := ready(t)
	for at, filled := range map[string]bool{"1999-12-31T10:00:00Z": false, "2030-01-02T10:00:00Z": true} {
		r := e.send(e.adaAgent, question(inbox.UrgencyNow, inbox.QuestionSpec{ID: "at", Type: inbox.QuestionDateTime, Prompt: "Since when?", Default: at}))
		e.press("U1", actReview, r.ID)
		w := e.slack.window(t)
		if got := elements(w)[actValue]["initial_date_time"] != nil; got != filled || strings.Contains(words(w), "Default: 31 Dec 1999 10:00 UTC.") == filled {
			t.Fatalf("%s: filled in %v: %s", at, got, words(w))
		}
	}
}

func TestEveryQuestionTypeIsAnsweredInSlack(t *testing.T) {
	e := ready(t)
	kolkata := time.FixedZone("IST", 5*3600+1800)
	e.svc.Location = func() *time.Location { return kolkata }
	r := e.send(e.adaAgent, question(inbox.UrgencyNow, everyQuestion()...))
	e.svc.Sync(e.ctx)
	card := e.newest("D-U1")
	if elements(card)[actOption+":0"] != nil || !strings.Contains(words(card), "9 questions") {
		t.Fatalf("the card: %s", words(card))
	}
	e.press("U1", actReview, r.ID)
	w := e.slack.window(t)
	got := words(w)
	for _, want := range []string{"Anything I should know?", "One line is enough.", "Recommended. The copy with test data.", "How many dollars may I spend? (USD)", "In steps of 25.", "Not at all", "Place 1 (the one you prefer most)"} {
		if !strings.Contains(got, want) {
			t.Errorf("the window misses %q:\n%s", want, got)
		}
	}
	f := inputs(w)
	if f["q:3"]["element"].(map[string]any)["initial_option"].(map[string]any)["value"] != "yes" || f["q:4"]["element"].(map[string]any)["initial_value"] != "50" ||
		f["q:5"]["element"].(map[string]any)["initial_date"] != "2026-11-01" || f["q:0"]["optional"] != false {
		t.Fatalf("the default values: %v", f)
	}

	at := time.Date(2026, 11, 2, 9, 30, 0, 0, kolkata)
	bad := everyAnswer(at)
	bad["q:4"] = map[string]any{"value": "130"}
	bad["q:8:place:2"] = pick("0")
	ans := e.submit("U1", w, bad)
	errs := fmt.Sprint(ans["errors"])
	if ans["response_action"] != "errors" || !strings.Contains(errs, "q:8:place:2:This option is already in place 2") {
		t.Fatalf("a wrong ranking: %v", ans)
	}
	bad["q:8:place:2"] = pick("1")
	if ans = e.submit("U1", w, bad); ans["response_action"] != "errors" || !strings.Contains(fmt.Sprint(ans["errors"]), "q:4:") || !e.get(r.ID).IsOpen() {
		t.Fatalf("a number off its steps: %v", ans)
	}
	delete(bad, "q:0")
	bad["q:4"] = map[string]any{"value": "125"}
	if ans = e.submit("U1", w, bad); ans["response_action"] != "errors" || !strings.Contains(fmt.Sprint(ans["errors"]), "q:0:") {
		t.Fatalf("a missing answer: %v", ans)
	}

	if ans = e.submit("U1", w, everyAnswer(at)); ans["response_action"] != "clear" {
		t.Fatalf("answer: %v", ans)
	}
	r = e.get(r.ID)
	want := map[string]inbox.Answer{
		"notes": {Value: "Keep the flag off."}, "env": {Value: "stage"}, "checks": {Value: []any{"stage", "prod"}, Text: "Also the smoke test."},
		"notify": {Value: false}, "budget": {Value: 125.0}, "start": {Value: "2026-11-02"}, "window": {Value: "2026-11-02T09:30:00+05:30"},
		"confidence": {Value: 4.0}, "priorities": {Value: []any{"safety", "speed", "cost"}},
	}
	if r.Status != inbox.StatusAnswered || len(r.Answers) != len(want) {
		t.Fatalf("%s %+v", r.Status, r.Answers)
	}
	for id, a := range want {
		if got := r.Answers[id]; !reflect.DeepEqual(got.Value, a.Value) || got.Text != a.Text {
			t.Errorf("%s: %#v, want %#v", id, got, a)
		}
	}
	e.svc.Sync(e.ctx)
	if got := words(e.newest("D-U1")); !strings.Contains(got, "Answered") || !strings.Contains(got, "Keep the flag off.") {
		t.Errorf("the closed card: %s", got)
	}
}

// Questions that go with calls need an answer only when a call is accepted.
func TestRejectingEveryCallNeedsNoAnswers(t *testing.T) {
	e := ready(t)
	sub := access(inbox.UrgencyNow)
	sub.SchemaVersion = inbox.SchemaVersionRich
	sub.Questions = everyQuestion()[:2]
	r := e.send(e.adaAgent, sub)
	e.press("U1", actReview, r.ID)
	w := e.slack.window(t)
	if ans := e.submit("U1", w, map[string]any{"call:0:0": pick(pickAccept), "call:0:1": pick(pickReject)}); ans["response_action"] != "errors" || !strings.Contains(fmt.Sprint(ans["errors"]), "q:0:") {
		t.Fatalf("accepted without the answers: %v", ans)
	}
	if ans := e.submit("U1", w, map[string]any{"call:0:0": pick(pickReject), "call:0:1": pick(pickReject)}); ans["response_action"] != "clear" {
		t.Fatalf("rejected: %v", ans)
	}
	if r = e.get(r.ID); r.Status != inbox.StatusDenied {
		t.Fatalf("%s", r.Status)
	}
}

func TestAnOldQuestionTakesAChoiceOrWords(t *testing.T) {
	e := ready(t)
	sub := func() *inbox.Submission {
		return &inbox.Submission{Kind: inbox.KindQuestion, Title: "Retire v1?", Summary: "Two callers are left.", Message: "m", Audio: inbox.Audio{Script: "Should I retire it now?"},
			Urgency: inbox.UrgencyNow, Options: []inbox.Option{{Label: "Retire it now"}, {Label: "Wait a week"}}}
	}
	r := e.send(e.adaAgent, sub())
	e.svc.Sync(e.ctx)
	e.press("U1", actOption+":1", r.ID)
	if r = e.get(r.ID); r.Status != inbox.StatusAnswered || r.Answer != "Wait a week" {
		t.Fatalf("%s %q", r.Status, r.Answer)
	}
	r = e.send(e.adaAgent, sub())
	e.press("U1", actReview, r.ID)
	w := e.slack.window(t)
	if ans := e.submit("U1", w, nil); ans["response_action"] != "errors" {
		t.Fatalf("an empty answer: %v", ans)
	}
	if ans := e.submit("U1", w, map[string]any{fieldOldText: write("Ask the billing team.")}); ans["response_action"] != "clear" {
		t.Fatalf("%v", ans)
	}
	if r = e.get(r.ID); r.Status != inbox.StatusAnswered || !strings.Contains(r.Answer, "Ask the billing team.") {
		t.Fatalf("%s %q", r.Status, r.Answer)
	}
}

// ---- the limits of Slack ----

func asJSON(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func testItem(r *inbox.Request) item {
	return item{R: r, Agent: strings.Repeat("Agent ", 12), Session: "A session", URL: "https://toolyard.example/#inbox/rq_1", Now: time.UnixMilli(1), Loc: time.UTC}
}

// bigRequest is a request with every field as long as it can be.
func bigRequest(calls, questions int) *inbox.Request {
	long := strings.Repeat("A long sentence with *stars*, <!channel> and `code`. ", 40)
	r := &inbox.Request{ID: "rq_1", Kind: inbox.KindAccess, Status: inbox.StatusPending, Urgency: inbox.UrgencyNow, Revision: 1, TTLSeconds: 3600, ExpiresAt: 1_800_000_000_000,
		Title: strings.Repeat("Title ", 40), Summary: long, Message: strings.Repeat("# Head\n\n| a | b |\n|---|---|\n| 1 | 2 |\n\n"+long+"\n\n```\ncode\n```\n", 8),
		Task: &inbox.TaskContext{Objective: long}, Facts: &inbox.Facts{WhyNow: long, IfItGoesWrong: long, Undo: long},
		Flags: []inbox.Flag{{Level: inbox.LevelRed, Label: "Deletes data", Why: long}},
		Attachments: []inbox.Attachment{{Type: "log", Title: "Log", Body: strings.Repeat("line of the log\n", 4000)}, {Type: "image", Title: "Before", Blob: "b1"},
			{Type: "table", Title: "Table", Columns: []string{"a", "b"}, Rows: [][]any{{"x", 1.5}, {nil, true}}},
			{Type: "chart", Title: "Chart", Unit: "ms", X: []any{"Mon"}, Series: []inbox.Series{{Name: "p95"}}},
			{Type: "diff", File: "a.go", Patch: "-a\n+b"}, {Type: "markdown", Body: "**note**"}, {Type: "link", URL: "https://example.com", Label: "Docs"}, {Type: "video", Title: "Demo"}},
	}
	for i := range calls {
		c, _ := inbox.ParseConstraint(map[string]any{"in": []any{"api", strings.Repeat("x", 200)}})
		p, _ := inbox.ParseConstraint("prod\nсyrillic\u202e")
		r.Tools = append(r.Tools, inbox.ToolRequest{CallID: fmt.Sprintf("c%d", i), Tool: strings.Repeat("server.tool", 9), Summary: long[:400], Target: "t", ExpectedEffects: long[:400],
			AffectedScope: "s", MaterialRisks: "m", Undo: "u", Required: true, Params: map[string]inbox.Constraint{"env": p, "service": c}, Flags: []inbox.Flag{{Level: inbox.LevelRed, Label: "Production", Why: "It is production."}}})
	}
	many := make([]inbox.Option, 12)
	for i := range many {
		many[i] = inbox.Option{ID: fmt.Sprintf("o%d", i), Label: strings.Repeat("Option ", 14) + fmt.Sprint(i), Detail: long[:200]}
	}
	for i := range questions {
		q := inbox.QuestionSpec{ID: fmt.Sprintf("q%d", i), Type: inbox.QuestionSingleChoice, Prompt: long, Help: long, Options: many, AllowOther: true}
		if i%2 == 1 {
			q.Type, q.MinSelections, q.MaxSelections, q.Default = inbox.QuestionMultipleChoice, 2, 5, []any{"o1", "o2"}
		}
		r.Questions = append(r.Questions, q)
	}
	return r
}

func TestBigRequestsStayInsideTheLimits(t *testing.T) {
	for _, c := range []struct {
		calls, questions int
		page             bool
	}{{1, 0, false}, {2, 3, false}, {12, 4, false}, {50, 10, true}} {
		it := testItem(bigRequest(c.calls, c.questions))
		for _, m := range append(forms(it, func(it item) message { return card(it, "reminder") }), movedCard(it)) {
			if err := checkBlocks(asJSON(t, m)["Blocks"].([]any), "message"); err != nil {
				t.Errorf("%d calls, %d questions: the card: %v", c.calls, c.questions, err)
			}
		}
		for _, all := range []string{"", pickAccept, pickReject} {
			v, err := reviewWindow(it, meta{ID: "rq_1", Submission: "s", All: all, Gen: 1}, changedWarning)
			if c.page != errors.Is(err, errPage) {
				t.Errorf("%d calls, %d questions: %v, want the page: %v", c.calls, c.questions, err, c.page)
			}
			if err != nil {
				continue
			}
			if err := checkView(asJSON(t, v)); err != nil {
				t.Errorf("%d calls, %d questions: the window: %v", c.calls, c.questions, err)
			}
		}
		for _, status := range []string{inbox.StatusApproved, inbox.StatusDenied, inbox.StatusReturned, inbox.StatusAnswered, inbox.StatusRead, inbox.StatusCancelled, inbox.StatusExpired} {
			r := *it.R
			r.Status, r.Answer, r.OwnerNote, r.DecidedBy, r.DeciderVia = status, strings.Repeat("Answer. ", 2000), strings.Repeat("Note. ", 2000), "Ada", "slack"
			done := it
			done.R = &r
			for _, m := range forms(done, closed) {
				if err := checkBlocks(asJSON(t, m)["Blocks"].([]any), "message"); err != nil {
					t.Errorf("%s: %v", status, err)
				}
			}
		}
	}
	var items []item
	for range 60 {
		items = append(items, testItem(bigRequest(1, 0)))
	}
	if err := checkBlocks(asJSON(t, digestForms(items[:maxDigest], "https://toolyard.example")[0])["Blocks"].([]any), "message"); err != nil {
		t.Errorf("the digest: %v", err)
	}
	if err := checkBlocks(asJSON(t, map[string]any{"b": homeBlocks(items, "https://toolyard.example")})["b"].([]any), "home"); err != nil {
		t.Errorf("the Home tab: %v", err)
	}
}

// What a window leaves out, it names.
func TestAWindowSaysWhatItLeavesOut(t *testing.T) {
	r := bigRequest(1, 0)
	r.Attachments[0].Body = strings.Repeat("line of the log\n", 20000)
	v, err := reviewWindow(testItem(r), meta{ID: "rq_1", Submission: "s"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := words(v); !strings.Contains(got, "1 attachment does not fit here") || !strings.Contains(got, "1 picture: see the thread") {
		t.Fatalf("%s", got[max(0, len(got)-2000):])
	}
}

// The values of a call are what the agent sends: hidden characters, other
// alphabets and line breaks cannot make them look like something else.
func TestExactValuesCannotBeDisguised(t *testing.T) {
	param := func(v any) string {
		c, err := inbox.ParseConstraint(v)
		if err != nil {
			t.Fatal(err)
		}
		return callValues(inbox.ToolRequest{Params: map[string]inbox.Constraint{"path": c}})
	}
	for _, c := range []struct {
		in         any
		want, bans string
	}{
		{"a\u202eb\u200bc", `\u{202e}`, "\u202e"},
		{"а.txt", `in codes: "\u{0430}.txt"`, ""},
		{"x\nenv = \"staging\"", "\n  | env", "\nenv"},
		{"<https://evil.example|ok>", "<https://evil.example|ok>", "&lt;"},
		{map[string]any{"any": true}, "ANY VALUE", ""},
		{map[string]any{"limit": "a commit", "pattern": "^[0-9a-f]+$"}, "must match", ""},
	} {
		got := param(c.in)
		if !strings.Contains(got, c.want) || c.bans != "" && strings.Contains(got, c.bans) {
			t.Errorf("%q: %q", c.in, got)
		}
	}
	if got := callValues(inbox.ToolRequest{}); got != "(no parameters)" {
		t.Errorf("%q", got)
	}
}

func TestAgentTextCannotCallPeopleOrFakeLinks(t *testing.T) {
	r := &inbox.Request{ID: "rq_1", Kind: inbox.KindQuestion, Status: inbox.StatusPending, Title: "<!here> *now*", Summary: "<https://evil.example|Open toolyard> <@U1>",
		Message: "[Open toolyard](https://evil.example) <!channel>"}
	it := testItem(r)
	it.Agent = "<!everyone>"
	for name, bs := range map[string][]block{"card": card(it, "new").Blocks, "closed": closed(it).Blocks, "moved": movedCard(it).Blocks, "home": homeBlocks([]item{it}, ""), "digest": digestForms([]item{it}, "")[0].Blocks} {
		for _, b := range bs {
			raw, _ := json.Marshal(b)
			if s, _ := b["text"].(string); b["type"] == "markdown" && s != "[Open toolyard] (https://evil.example) < !channel>" {
				t.Errorf("%s: %q", name, s)
			}
			if b["type"] == "header" || b["type"] == "rich_text" || b["type"] == "markdown" {
				continue // these do not read this markup
			}
			for _, bad := range []string{`\u003c!`, `\u003c@`, `\u003chttps://evil`} {
				if s := string(raw); strings.Contains(s, bad) && !strings.Contains(s, "!date") {
					t.Errorf("%s: %s", name, s)
				}
			}
		}
	}
}

// A link in agent-written Markdown shows where it goes.
func TestMarkdownLinksShowTheirAddress(t *testing.T) {
	for in, want := range map[string]string{
		"[Toolyard](https://evil.example \"t\")":             "[Toolyard] (https://evil.example \"t\")",
		"[Toolyard][1]\n\n[1]: https://evil.example":         "[Toolyard][1]\n\n[1] : https://evil.example",
		"> [Toolyard]: https://evil.example\n\n[Toolyard]":   "> [Toolyard] : https://evil.example\n\n[Toolyard]",
		"<https://evil.example|Toolyard>":                    "Toolyard (https://evil.example)",
		"`[Toolyard](https://evil.example)`":                 "`[Toolyard] (https://evil.example)`",
		"![Toolyard](https://evil.example/a.png)":            "🖼 Toolyard (https://evil.example/a.png)",
		"[![x](https://a.example/a.png)](https://evil.test)": "[🖼 x (https://a.example/a.png)] (https://evil.test)",
		"<!here> <@U1> <#C1|general>":                        "< !here> < @U1> general (#C1)",
		"<a href=\"https://evil.example\">Toolyard</a>":      "< a href=\"https://evil.example\">Toolyard</a>",
		"<https://example.com> and https://example.com/a|b":  "<https://example.com> and https://example.com/a|b",
		"| a | b |\n|---|---|\n| 1 < 2 | **x** |":            "| a | b |\n|---|---|\n| 1 < 2 | **x** |",
	} {
		if got := messageText(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
	// Both places that show Markdown use it: the message and a note.
	r := &inbox.Request{ID: "rq_1", Kind: inbox.KindQuestion, Status: inbox.StatusPending, Title: "t", Message: "[a](https://evil.example)",
		Attachments: []inbox.Attachment{{Type: "markdown", Body: "[b](https://evil.example)"}}, Questions: everyQuestion()[:1]}
	v, err := reviewWindow(testItem(r), meta{ID: "rq_1", Submission: "s"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := words(v); !strings.Contains(got, "[a] (https://evil.example)") || !strings.Contains(got, "[b] (https://evil.example)") {
		t.Errorf("%s", got)
	}
}

// A code block shows a change exactly: also the addresses of its pictures and
// links, on the card and in the window.
func TestCodeBlocksAreShownAsTheyAre(t *testing.T) {
	diff := "-![diagram](old.png)\n+![diagram](new.png)\n+[docs](https://evil.example) <!here>"
	many := strings.Repeat("```\na\n```\nb\n", maxParts) + "```\n" + diff + "\n```"
	for name, c := range map[string]struct {
		in     string
		blocks int
	}{
		"fence":        {"Before\n\n```diff\n" + diff + "\n```\n\nAfter", 3},
		"longer fence": {"````\n```\n" + diff + "\n```\n````", 1},
		"tildes":       {"~~~ diff\n" + diff + "\n~~~\nAfter", 2},
		"no end":       {"```\n" + diff, 1},
		"very many":    {many, 1},
	} {
		b := budget{left: maxMarkdown}
		if got := b.message(c.in); len(got) != c.blocks || !strings.Contains(words(got), diff) {
			t.Errorf("%s: %d blocks: %s", name, len(got), words(got))
		}
		r := &inbox.Request{ID: "rq_1", Kind: inbox.KindQuestion, Status: inbox.StatusPending, Title: "t", Message: c.in, Questions: everyQuestion()[:1]}
		v, err := reviewWindow(testItem(r), meta{ID: "rq_1", Submission: "s"}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := checkView(asJSON(t, v)); err != nil || !strings.Contains(words(v), diff) {
			t.Errorf("%s: the window: %v %s", name, err, words(v))
		}
		m := card(testItem(r), "new")
		if err := checkBlocks(asJSON(t, m)["Blocks"].([]any), "message"); err != nil || !strings.Contains(words(m), diff) {
			t.Errorf("%s: the card: %v %s", name, err, words(m))
		}
	}
	// A card that cuts inside a code block still shows it as code.
	r := &inbox.Request{ID: "rq_1", Kind: inbox.KindQuestion, Status: inbox.StatusPending, Title: "t", Message: "```\n" + strings.Repeat(diff+"\n", 100) + "```"}
	if got := words(card(testItem(r), "new")); !strings.Contains(got, diff) || strings.Contains(got, "🖼") || !strings.Contains(got, "The message goes on") {
		t.Errorf("a long code block: %s", got)
	}
}

// Slack can cut a button after 30 characters, and a press decides at once.
func TestOnePressOnlyWhenTheButtonsSayItAll(t *testing.T) {
	ask := func(first string, own bool) *inbox.Request {
		return &inbox.Request{ID: "rq_1", Kind: inbox.KindQuestion, Status: inbox.StatusPending, Title: "t", Questions: []inbox.QuestionSpec{{ID: "q", Type: inbox.QuestionSingleChoice,
			Prompt: "Where?", AllowOther: own, Options: []inbox.Option{{ID: "a", Label: first}, {ID: "b", Label: "Neither"}}}}}
	}
	yesNo := ask("x", false)
	yesNo.Questions[0] = inbox.QuestionSpec{ID: "q", Type: inbox.QuestionYesNo, Prompt: "Go?"}
	old := &inbox.Request{ID: "rq_1", Kind: inbox.KindQuestion, Status: inbox.StatusPending, Title: "t", Options: []inbox.Option{{Label: "Now"}, {Label: "Later"}}}
	system := ask("x", false)
	system.System = &inbox.SystemTag{Kind: "skillhub.review", Ref: "p1"}
	for name, c := range map[string]struct {
		r    *inbox.Request
		taps int
		open string
	}{
		"short":         {ask(strings.Repeat("x", 30), false), 2, "Read and answer"},
		"long":          {ask(strings.Repeat("x", 31), false), 0, "Answer"},
		"spaces":        {ask("Use"+strings.Repeat(" ", 72)+"A", false), 2, "Read and answer"},
		"same words":    {ask("Neither  ", false), 0, "Answer"},
		"own words":     {ask("x", true), 2, "Answer in words"},
		"yes or no":     {yesNo, 2, "Read and answer"},
		"version 1":     {old, 2, "Answer in words"},
		"from toolyard": {system, 0, "Answer"},
		"like Dismiss":  {ask("dismiss", false), 0, "Answer"},
		"like Read":     {ask(labelRead, false), 0, "Answer"},
		"like Words":    {ask(labelWords, true), 0, "Answer"},
		"like Open":     {ask(labelPage, false), 0, "Answer"},
	} {
		if n := len(oneTap(c.r)); n != c.taps {
			t.Errorf("%s: %d answers with one press, want %d", name, n, c.taps)
		}
		b := elements(card(testItem(c.r), "new"))[actReview]
		if got := b["text"].(map[string]any)["text"]; got != c.open {
			t.Errorf("%s: the button says %q, want %q", name, got, c.open)
		}
	}
	b := elements(card(testItem(ask("Use"+strings.Repeat(" ", 72)+"A", false)), "new"))[actOption+":0"]
	if got := b["text"].(map[string]any)["text"]; got != "Use A" {
		t.Errorf("the button says %q", got)
	}
	// Two answers that Slack shows as the same text are not chosen in Slack.
	same := ask("Neither", false)
	same.Questions[0].Options[0].Label = "Use A"
	same.Questions[0].Options[1].Label = "Use  A"
	sameOld := &inbox.Request{ID: "rq_1", Kind: inbox.KindQuestion, Status: inbox.StatusPending, Title: "t", Options: same.Questions[0].Options}
	for _, r := range []*inbox.Request{same, sameOld} {
		if _, err := reviewWindow(testItem(r), meta{ID: "rq_1", Submission: "s"}, ""); !errors.Is(err, errPage) {
			t.Errorf("a window with two equal answers: %v", err)
		}
	}
}

func TestSnoozeTimesAreThoseOfThePage(t *testing.T) {
	at := func(h, m int) time.Time { return time.Date(2026, 11, 2, h, m, 0, 0, time.UTC) }
	for _, c := range []struct {
		when string
		now  time.Time
		want int
	}{{"1h", at(9, 0), 60}, {"tonight", at(20, 0), 60}, {"tonight", at(22, 0), 23 * 60}, {"tomorrow", at(9, 30), 24 * 60}, {"tomorrow", at(23, 30), 10 * 60}} {
		if got := snoozeMinutes(c.when, c.now); got != c.want {
			t.Errorf("%s at %s: %d minutes, want %d", c.when, c.now.Format("15:04"), got, c.want)
		}
	}
}

func TestManifestAsksForWhatTheCodeUses(t *testing.T) {
	b, _ := json.Marshal(Manifest())
	for _, s := range append([]string{"socket_mode_enabled", "app_home_opened", "messages_tab_read_only_enabled"}, Scopes...) {
		if !strings.Contains(string(b), s) {
			t.Errorf("the manifest misses %s: %s", s, b)
		}
	}
	if n := len(ManifestURL()); n > 3000 {
		t.Errorf("the address has %d characters", n)
	}
}
