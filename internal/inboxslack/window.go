package inboxslack

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tusharbhardwaj/toolyard/internal/inbox"
)

// Callback ids of the app's windows.
const (
	viewReview = "ty_review" // decide the calls, answer the questions
	viewNote   = "ty_note"   // deny or dismiss, with an optional note
)

// Block ids of the fields that are not per question or call.
const (
	fieldNote    = "note"
	fieldTTL     = "ttl"
	fieldOldPick = "old:pick"
	fieldOldText = "old:text"
)

const (
	pickAccept = "accept"
	pickReject = "reject"
)

// meta travels with a window (private_metadata) and comes back with its
// submission.
type meta struct {
	ID       string `json:"i"`
	Revision int    `json:"r"`
	// Submission is the decision's submission id: pressing the button twice
	// decides once.
	Submission string `json:"s"`
	// Seen is the fingerprint of the calls and their warnings on the screen.
	Seen string `json:"f,omitempty"`
	// All is the choice of "Accept all" or "Reject all"; Gen counts these,
	// because Slack keeps a field's old choice until its id changes.
	All string `json:"b,omitempty"`
	Gen int    `json:"g,omitempty"`
}

func (m meta) json() string { b, _ := json.Marshal(m); return string(b) }

// errPage says that a Slack window cannot show a request in full: it is
// decided on the Toolyard page.
var errPage = errors.New("Slack cannot show this request in full")

// seen is what the person saw of the calls: their values and their warnings.
// The background check can add a warning after a window opened.
func seen(r *inbox.Request) string {
	b, _ := json.Marshal([]any{r.Revision, r.Tools, r.Flags})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:12])
}

func verdictField(m meta, i int) string { return fmt.Sprintf("call:%d:%d", m.Gen, i) }
func reasonField(i int) string          { return fmt.Sprintf("why:%d", i) }
func answerField(i int) string          { return fmt.Sprintf("q:%d", i) }
func otherField(i int) string           { return fmt.Sprintf("q:%d:other", i) }
func placeField(i, place int) string    { return fmt.Sprintf("q:%d:place:%d", i, place) }

func modal(title, callback string, m meta, submit string, blocks []block) view {
	v := view{"type": "modal", "title": plain(title, maxViewTitle), "close": plain("Close", maxViewTitle), "blocks": blocks}
	if callback != "" {
		v["callback_id"] = callback
		v["private_metadata"] = m.json()
	}
	if submit != "" {
		v["submit"] = plain(submit, maxViewTitle)
	}
	return v
}

// notice is a window that only says something.
func notice(title, text, url string) view {
	bs := []block{section(esc(text))}
	if url != "" {
		bs = append(bs, block{"type": "actions", "elements": []map[string]any{linkButton("Open in Toolyard", url)}})
	}
	return modal(title, "", meta{}, "", bs)
}

// noteWindow asks for an optional note before a request is denied or
// dismissed.
func noteWindow(it item, m meta) view {
	title, submit := "Deny the request", "Deny"
	if it.R.Kind != inbox.KindAccess {
		title, submit = "Dismiss", "Dismiss"
	}
	return modal(title, viewNote, m, submit, []block{
		section("*" + esc(flat(it.R.Title)) + "*"),
		input(fieldNote, "Note for the agent (optional)", "The agent reads this before it tries again.", true, textInput(true, maxInputText, "")),
	})
}

// reviewWindow is the full window of a request: everything the agent wrote,
// the exact values of each call, and the fields of the decision. It returns
// errPage when Slack cannot show the whole of it.
func reviewWindow(it item, m meta, warning string) (view, error) {
	for _, reasons := range []bool{true, false} {
		v, err := buildReview(it, m, warning, reasons)
		if err == nil || !errors.Is(err, errPage) {
			return v, err
		}
	}
	return nil, errPage
}

func buildReview(it item, m meta, warning string, reasons bool) (view, error) {
	r := it.R
	left := it.markdownBudget()
	var top, bottom []block
	if warning != "" {
		top = append(top, section("⚠️ *"+esc(warning)+"*"))
	}
	origin := []string{it.origin()}
	if r.ExpiresAt > 0 && r.Kind != inbox.KindUpdate {
		origin = append(origin, "answer before "+at(r.ExpiresAt, it.Loc))
	}
	top = append(top, header(r.Title), contextLine(origin...))
	top = append(top, flagLines(r.Flags, 20)...)
	if r.Task != nil && strings.TrimSpace(r.Task.Objective) != "" {
		top = append(top, facts([][2]string{{"Task", r.Task.Objective}}))
	}
	top = append(top, left.message(r.Message)...)
	if f := r.Facts; f != nil {
		top = append(top, facts([][2]string{{"Why now", f.WhyNow}, {"If it goes wrong", f.IfItGoesWrong}, {"Undo", f.Undo}}))
	}

	if r.Kind == inbox.KindAccess {
		bottom = append(bottom, divider(), section("*"+plural(len(r.Tools), "call", "calls")+" to decide*"), contextLine(whoRuns(r)))
		if len(r.Tools) > 1 {
			bottom = append(bottom, block{"type": "actions", "elements": []map[string]any{
				button(actAcceptAll, "Accept all", r.ID, ""), button(actRejectAll, "Reject all", r.ID, ""),
			}})
		}
		for i, t := range r.Tools {
			bottom = append(bottom, callBlocks(m, i, t, reasons)...)
		}
	}
	if len(r.Questions) > 0 && r.Kind != inbox.KindUpdate {
		bottom = append(bottom, divider())
		for i := range r.Questions {
			if lookAlike(r.Questions[i].Options) {
				return nil, errPage
			}
			bs, err := questionFields(i, &r.Questions[i], r.Kind == inbox.KindAccess, it.Loc)
			if err != nil {
				return nil, err
			}
			bottom = append(bottom, bs...)
		}
	} else if r.Kind == inbox.KindQuestion || r.Kind == inbox.KindBlocker {
		q := oldQuestion(r)
		if lookAlike(q.Options) {
			return nil, errPage
		}
		bottom = append(bottom, divider())
		bottom = append(bottom, oldQuestionFields(q)...)
	}
	submit := "Send answer"
	switch r.Kind {
	case inbox.KindAccess:
		submit = "Submit decision"
		if f := ttlField(r); f != nil {
			bottom = append(bottom, f)
		}
		bottom = append(bottom, input(fieldNote, "Note for the agent (optional)", "", true, textInput(true, maxInputText, "")))
	case inbox.KindUpdate:
		submit = "Mark as read"
	}

	room := maxViewBlocks - len(top) - len(bottom)
	if room < 0 || room == 0 && len(r.Attachments) > 0 {
		return nil, errPage
	}
	blocks := append(top, evidence(it, left, room)...)
	blocks = append(blocks, bottom...)
	title := map[string]string{inbox.KindAccess: "Review the request", inbox.KindUpdate: "Update"}[r.Kind]
	if title == "" {
		title = "Answer"
	}
	v := modal(title, viewReview, m, submit, blocks)
	if b, err := json.Marshal(v); err != nil || len(b) > maxViewBytes-(10<<10) {
		return nil, errPage
	}
	return v, nil
}

// whoRuns says what accepting a call does, as the page does: an item of the
// old approvals runs at once.
func whoRuns(r *inbox.Request) string {
	if r.ExecutionMode == "legacy" {
		return "⚠️ *Toolyard runs an accepted call right after you submit.* No separate permission is given."
	}
	return "The agent runs the accepted calls, with one permission for each call that works once."
}

func callBlocks(m meta, i int, t inbox.ToolRequest, reasons bool) []block {
	hint := "optional for the task"
	if t.Required {
		hint = "required for the task"
	}
	els := []map[string]any{runs(run{text: strconv.Itoa(i+1) + ". ", bold: true}, run{text: visible(t.Tool), bold: true, code: true}, run{text: " · " + hint})}
	for _, f := range t.Flags {
		icon := "🟠 "
		if f.Level == inbox.LevelRed {
			icon = "🔴 "
		}
		els = append(els, runs(run{text: icon + visible(f.Label), bold: true}, run{text: ": " + visible(flat(f.Why))}))
	}
	for _, row := range [][2]string{{"What it does", t.Summary}, {"Target", t.Target}, {"Expected effects", t.ExpectedEffects},
		{"Affected scope", t.AffectedScope}, {"Risks", t.MaterialRisks}, {"Undo", t.Undo}} {
		if v := strings.TrimSpace(row[1]); v != "" {
			els = append(els, runs(run{text: row[0] + ": ", bold: true}, run{text: visible(v)}))
		}
	}
	els = append(els, runs(run{text: "Exact values", bold: true}))
	parts := chunks(callValues(t), preChunk)
	out := []block{rich(append(els, pre(parts[0]))...)}
	for _, p := range parts[1:] {
		out = append(out, rich(pre(p)))
	}
	acceptDetail := ""
	if highRisk(t) {
		acceptDetail = "High risk: read the warning and the values first."
	}
	accept, reject := option("Accept", pickAccept, acceptDetail), option("Reject", pickReject, "")
	pick := map[string]any{"type": "radio_buttons", "action_id": actValue, "options": []map[string]any{accept, reject}}
	switch m.All {
	case pickAccept:
		pick["initial_option"] = accept
	case pickReject:
		pick["initial_option"] = reject
	}
	out = append(out, input(verdictField(m, i), "Call "+strconv.Itoa(i+1)+": "+clip(visible(t.Tool), 200), "", false, pick))
	if reasons {
		out = append(out, input(reasonField(i), "Reason for call "+strconv.Itoa(i+1)+" (optional)", "", true, textInput(false, maxInputText, "")))
	}
	return out
}

// ttlChoices are the times the permissions can last: what the agent asked
// for, and shorter ones (the same list as on the page).
func ttlChoices(r *inbox.Request) []int {
	if r.ExecutionMode == "legacy" || r.TTLSeconds <= 0 {
		return nil
	}
	out := []int{r.TTLSeconds}
	for _, s := range []int{3600, 1800, 900, 300, 120} {
		if s < r.TTLSeconds {
			out = append(out, s)
		}
	}
	if len(out) == 1 {
		return nil
	}
	return out
}

func ttlField(r *inbox.Request) block {
	choices := ttlChoices(r)
	if choices == nil {
		return nil
	}
	opts := make([]map[string]any, len(choices))
	for i, s := range choices {
		label := fmt.Sprintf("%d minutes", (s+59)/60)
		if s >= 3600 && s%3600 == 0 {
			label = plural(s/3600, "hour", "hours")
		}
		if i == 0 {
			label += " (as the agent asks)"
		}
		opts[i] = option(label, strconv.Itoa(s), "")
	}
	return input(fieldTTL, "How long the permissions last", "", false,
		map[string]any{"type": "static_select", "action_id": actValue, "options": opts, "initial_option": opts[0]})
}

// ---- questions ----

func required(q *inbox.QuestionSpec) bool { return q.Required == nil || *q.Required }

func optionIDs(v any) map[string]bool {
	out := map[string]bool{}
	switch a := v.(type) {
	case string:
		out[a] = true
	case []string:
		for _, s := range a {
			out[s] = true
		}
	case []any:
		for _, s := range a {
			if id, ok := s.(string); ok {
				out[id] = true
			}
		}
	}
	return out
}

// choices are Slack options for the options of a question; the value is the
// option's place in the list. recommended marks options by id.
func choices(opts []inbox.Option, recommended map[string]bool) []map[string]any {
	numbered := longLabels(opts)
	out := make([]map[string]any, len(opts))
	for i, o := range opts {
		label, detail := visible(flat(o.Label)), visible(flat(o.Detail))
		if numbered {
			label = strconv.Itoa(i+1) + ". " + label
		}
		if o.Recommended || recommended[o.ID] {
			detail = strings.TrimSpace("Recommended. " + detail)
		}
		out[i] = option(label, strconv.Itoa(i), detail)
	}
	return out
}

// picker is one choice from opts: radio buttons, or a menu for a long list.
func picker(opts []map[string]any, initial int) map[string]any {
	e := map[string]any{"type": "radio_buttons", "action_id": actValue, "options": opts}
	if len(opts) > 10 {
		e["type"] = "static_select"
	}
	if initial >= 0 && initial < len(opts) {
		e["initial_option"] = opts[initial]
	}
	return e
}

func multiPicker(opts []map[string]any, initial []map[string]any, most int) map[string]any {
	e := map[string]any{"type": "checkboxes", "action_id": actValue, "options": opts}
	if len(opts) > 10 {
		e["type"] = "multi_static_select"
		if most > 0 {
			e["max_selected_items"] = most
		}
	}
	if len(initial) > 0 {
		e["initial_options"] = initial
	}
	return e
}

func number(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

func numberText(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// suggestion is the agent's recommended answer in words, for the types that
// have no option to mark.
func suggestion(q *inbox.QuestionSpec, loc *time.Location) string {
	var s string
	switch v := q.Recommended.(type) {
	case nil:
		return ""
	case bool:
		s = map[bool]string{true: "Yes", false: "No"}[v]
	case string:
		s = v
		if t, err := time.Parse(time.RFC3339, v); err == nil && q.Type == inbox.QuestionDateTime {
			s = t.In(loc).Format("2 Jan 2006 15:04 MST")
		}
	case []string, []any:
		if q.Type != inbox.QuestionRanking {
			return ""
		}
		var labels []string
		for _, id := range orderedIDs(q.Recommended) {
			for _, o := range q.Options {
				if o.ID == id {
					labels = append(labels, flat(o.Label))
				}
			}
		}
		s = strings.Join(labels, " > ")
	default:
		f, ok := number(v)
		if !ok {
			return ""
		}
		s = strings.TrimSpace(numberText(f) + " " + q.Unit)
	}
	switch q.Type {
	case inbox.QuestionSingleChoice, inbox.QuestionMultipleChoice, "":
		return ""
	}
	return "Recommended: " + clip(flat(s), 400) + "."
}

func orderedIDs(v any) []string {
	switch a := v.(type) {
	case []string:
		return a
	case []any:
		var out []string
		for _, s := range a {
			if id, ok := s.(string); ok {
				out = append(out, id)
			}
		}
		return out
	}
	return nil
}

// questionFields are the blocks of one question. withCalls: the question
// goes with calls, and a person who rejects them all may leave it open, so
// Slack does not insist on an answer (the Inbox does when a call is
// accepted).
func questionFields(i int, q *inbox.QuestionSpec, withCalls bool, loc *time.Location) ([]block, error) {
	label, hint := q.Prompt, strings.TrimSpace(q.Help)
	optional := !required(q) || q.AllowOther || withCalls
	if required(q) && optional {
		if withCalls {
			label += " (needs an answer if you accept a call)"
		} else {
			label += " (choose, or write your own answer)"
		}
	}
	add := func(s string) {
		if s != "" {
			hint = strings.TrimSpace(hint + "\n" + s)
		}
	}
	add(suggestion(q, loc))
	var out []block
	field := func(e map[string]any) { out = append(out, input(answerField(i), label, hint, optional, e)) }
	switch q.Type {
	case inbox.QuestionFreeText:
		if q.MinLength > maxInputText {
			return nil, errPage
		}
		if q.MinLength > 0 {
			add(fmt.Sprintf("At least %d characters.", q.MinLength))
		}
		def, _ := q.Default.(string)
		if utf8.RuneCountInString(def) > maxInputText {
			return nil, errPage
		}
		field(textInput(q.Multiline || q.MaxLength == 0 || q.MaxLength > 200, q.MaxLength, def))
	case inbox.QuestionSingleChoice:
		out = append(out, optionDetails(q.Options, maxOptionText-13)...)
		initial := -1
		for n, o := range q.Options {
			if q.Default == o.ID {
				initial = n
			}
		}
		field(picker(choices(q.Options, optionIDs(q.Recommended)), initial))
	case inbox.QuestionMultipleChoice:
		out = append(out, optionDetails(q.Options, maxOptionText-13)...)
		switch {
		case q.MinSelections > 0 && q.MaxSelections > 0 && q.MaxSelections < len(q.Options):
			add(fmt.Sprintf("Choose %d to %d.", q.MinSelections, q.MaxSelections))
		case q.MinSelections > 1:
			add(fmt.Sprintf("Choose at least %d.", q.MinSelections))
		case q.MaxSelections > 0 && q.MaxSelections < len(q.Options):
			add(fmt.Sprintf("Choose at most %d.", q.MaxSelections))
		}
		opts, def := choices(q.Options, optionIDs(q.Recommended)), optionIDs(q.Default)
		var initial []map[string]any
		for n, o := range q.Options {
			if def[o.ID] {
				initial = append(initial, opts[n])
			}
		}
		field(multiPicker(opts, initial, q.MaxSelections))
	case inbox.QuestionYesNo:
		initial := -1
		if d, ok := q.Default.(bool); ok {
			initial = map[bool]int{true: 0, false: 1}[d]
		}
		field(picker([]map[string]any{option("Yes", "yes", ""), option("No", "no", "")}, initial))
	case inbox.QuestionNumber:
		e := map[string]any{"type": "number_input", "action_id": actValue, "is_decimal_allowed": true}
		if q.Min != nil {
			e["min_value"] = numberText(*q.Min)
		}
		if q.Max != nil {
			e["max_value"] = numberText(*q.Max)
		}
		if f, ok := number(q.Default); ok {
			e["initial_value"] = numberText(f)
		}
		if q.Unit != "" {
			label += " (" + q.Unit + ")"
		}
		if q.Step != nil {
			add("In steps of " + numberText(*q.Step) + ".")
		}
		field(e)
	case inbox.QuestionDate:
		e := map[string]any{"type": "datepicker", "action_id": actValue}
		if d, ok := q.Default.(string); ok && d != "" {
			e["initial_date"] = d
		}
		field(e)
	case inbox.QuestionDateTime:
		e := map[string]any{"type": "datetimepicker", "action_id": actValue}
		if d, ok := q.Default.(string); ok {
			if t, err := time.Parse(time.RFC3339, d); err == nil {
				if n := t.Unix(); n >= 1e9 && n < 1e10 { // Slack takes ten digits
					e["initial_date_time"] = n
				} else {
					add("Default: " + t.In(loc).Format("2 Jan 2006 15:04 MST") + ".")
				}
			}
		}
		field(e)
	case inbox.QuestionScale:
		opts := make([]map[string]any, q.Scale)
		for n := range opts {
			detail := ""
			switch n {
			case 0:
				detail = q.MinLabel
			case q.Scale - 1:
				detail = q.MaxLabel
			}
			opts[n] = option(strconv.Itoa(n+1), strconv.Itoa(n+1), detail)
		}
		initial := -1
		if f, ok := number(q.Default); ok {
			initial = int(f) - 1
		}
		field(picker(opts, initial))
	case inbox.QuestionRanking:
		head := []map[string]any{runs(run{text: label, bold: true})}
		if hint != "" {
			head = append(head, runs(run{text: hint}))
		}
		out = append(out, rich(head...))
		out = append(out, optionDetails(q.Options, maxOptionText)...)
		opts := choices(q.Options, nil)
		def := orderedIDs(q.Default)
		for place := range q.Options {
			e := map[string]any{"type": "static_select", "action_id": actValue, "options": opts}
			if place < len(def) {
				for n, o := range q.Options {
					if o.ID == def[place] {
						e["initial_option"] = opts[n]
					}
				}
			}
			name := "Place " + strconv.Itoa(place+1)
			if place == 0 {
				name += " (the one you prefer most)"
			}
			out = append(out, input(placeField(i, place), name, "", optional, e))
		}
	default:
		return nil, errPage
	}
	if q.AllowOther {
		out = append(out, input(otherField(i), "Your own answer (optional)", "", true, textInput(true, maxInputText, "")))
	}
	return out, nil
}

func oldQuestionFields(q inbox.Question) []block {
	var out []block
	hasChoices := len(q.Options) > 0 && q.Type != inbox.QuestionFreeText
	if hasChoices {
		out = append(out, optionDetails(q.Options, maxOptionText-13)...)
		opts := choices(q.Options, nil)
		if q.Type == inbox.QuestionMultipleChoice {
			hint := ""
			if q.MinSelections > 1 {
				hint = fmt.Sprintf("Choose at least %d.", q.MinSelections)
			}
			if q.MaxSelections > 0 && q.MaxSelections < len(q.Options) {
				hint = strings.TrimSpace(hint + fmt.Sprintf(" Choose at most %d.", q.MaxSelections))
			}
			out = append(out, input(fieldOldPick, "Your choice", hint, true, multiPicker(opts, nil, q.MaxSelections)))
		} else {
			out = append(out, input(fieldOldPick, "Your choice", "", true, picker(opts, -1)))
		}
	}
	label := "Your answer"
	if hasChoices {
		label = "Or answer in your own words"
	}
	return append(out, input(fieldOldText, label, "", hasChoices, textInput(true, maxInputText, "")))
}
