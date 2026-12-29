package inboxslack

import (
	"strconv"
	"strings"
	"time"

	"github.com/tusharbhardwaj/toolyard/internal/inbox"
)

// fieldValue is what Slack returns of one input.
type fieldValue struct {
	Value          *string `json:"value"`
	SelectedOption *struct {
		Value string `json:"value"`
	} `json:"selected_option"`
	SelectedOptions []struct {
		Value string `json:"value"`
	} `json:"selected_options"`
	SelectedDate     *string `json:"selected_date"`
	SelectedDateTime *int64  `json:"selected_date_time"`
}

// fields is the state of a window: block id, then action id.
type fields map[string]map[string]fieldValue

func (f fields) text(id string) string {
	if v := f[id][actValue].Value; v != nil {
		return *v
	}
	return ""
}

func (f fields) picked(id string) string {
	if o := f[id][actValue].SelectedOption; o != nil {
		return o.Value
	}
	return ""
}

func (f fields) place(id string, opts []inbox.Option) (string, bool) {
	return optionAt(f.picked(id), opts)
}

func (f fields) places(id string, opts []inbox.Option) []string {
	var out []string
	for _, o := range f[id][actValue].SelectedOptions {
		if v, ok := optionAt(o.Value, opts); ok {
			out = append(out, v)
		}
	}
	return out
}

func optionAt(value string, opts []inbox.Option) (string, bool) {
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 || n >= len(opts) {
		return "", false
	}
	return opts[n].ID, true
}

// decisionFrom reads a submitted review window. problems says, per block id,
// what the person must correct; the decision counts only without problems.
func decisionFrom(r *inbox.Request, m meta, f fields, loc *time.Location) (d inbox.Decision, problems map[string]string) {
	problems = map[string]string{}
	d = inbox.Decision{RequestRevision: m.Revision, SubmissionID: m.Submission, Note: f.text(fieldNote)}
	accepted := false
	switch r.Kind {
	case inbox.KindUpdate:
		return inbox.Decision{Action: "read"}, problems
	case inbox.KindAccess:
		d.Action = "submit" // as the page sends it, so the audit rows are equal
		d.Verdicts = map[string]inbox.CallVerdict{}
		for i, t := range r.Tools {
			v := inbox.CallVerdict{Reason: strings.TrimSpace(f.text(reasonField(i)))}
			switch f.picked(verdictField(m, i)) {
			case pickAccept:
				v.Verdict, accepted = inbox.VerdictAccepted, true
			case pickReject:
				v.Verdict = inbox.VerdictRejected
			default:
				problems[verdictField(m, i)] = "Accept or reject this call"
			}
			d.Verdicts[t.CallID] = v
		}
		// Always as picked: Slack can deliver a submission twice, and the
		// first one can change r.TTLSeconds.
		if s, err := strconv.Atoi(f.picked(fieldTTL)); err == nil {
			d.TTLSeconds = s
		}
	default:
		d.Action = "answer"
	}
	if len(r.Questions) == 0 {
		if d.Action == "answer" {
			d.Response = oldAnswer(oldQuestion(r), f)
			if len(d.Response.SelectedOptionIDs) == 0 && strings.TrimSpace(d.Response.Text) == "" {
				problems[fieldOldText] = "Choose an option or write an answer"
			}
		}
		return d, problems
	}
	d.Answers = map[string]inbox.Answer{}
	fieldOf := map[string]string{}
	for i := range r.Questions {
		q := &r.Questions[i]
		fieldOf[q.ID] = answerField(i)
		if q.Type == inbox.QuestionRanking {
			fieldOf[q.ID] = placeField(i, 0)
		}
		a, bad := answer(i, q, f, loc)
		for id, msg := range bad {
			problems[id] = msg
		}
		if a != nil && len(bad) == 0 {
			d.Answers[q.ID] = *a
		}
	}
	if len(problems) > 0 {
		return d, problems
	}
	for id, msg := range inbox.AnswerProblems(r, d.Answers, r.Kind != inbox.KindAccess || accepted) {
		problems[fieldOf[id]] = msg
	}
	return d, problems
}

// answer reads one question's fields; nil when they are empty.
func answer(i int, q *inbox.QuestionSpec, f fields, loc *time.Location) (*inbox.Answer, map[string]string) {
	id := answerField(i)
	var a inbox.Answer
	switch q.Type {
	case inbox.QuestionFreeText:
		if s := f.text(id); s != "" {
			a.Value = s
		}
	case inbox.QuestionSingleChoice:
		if v, ok := f.place(id, q.Options); ok {
			a.Value = v
		}
	case inbox.QuestionMultipleChoice:
		if vs := f.places(id, q.Options); len(vs) > 0 {
			a.Value = vs
		}
	case inbox.QuestionYesNo:
		switch f.picked(id) {
		case "yes":
			a.Value = true
		case "no":
			a.Value = false
		}
	case inbox.QuestionNumber:
		if s := strings.TrimSpace(f.text(id)); s != "" {
			n, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return nil, map[string]string{id: "Give a number"}
			}
			a.Value = n
		}
	case inbox.QuestionDate:
		if d := f[id][actValue].SelectedDate; d != nil && *d != "" {
			a.Value = *d
		}
	case inbox.QuestionDateTime:
		if t := f[id][actValue].SelectedDateTime; t != nil && *t != 0 {
			a.Value = time.Unix(*t, 0).In(loc).Format(time.RFC3339)
		}
	case inbox.QuestionScale:
		if n, err := strconv.Atoi(f.picked(id)); err == nil {
			a.Value = float64(n)
		}
	case inbox.QuestionRanking:
		var order []string
		empty, bad, at := []string{}, map[string]string{}, map[string]int{}
		for place := range q.Options {
			field := placeField(i, place)
			v, ok := f.place(field, q.Options)
			if !ok {
				empty = append(empty, field)
				continue
			}
			if p, twice := at[v]; twice {
				bad[field] = "This option is already in place " + strconv.Itoa(p+1)
			}
			at[v] = place
			order = append(order, v)
		}
		if len(order) == 0 {
			return nil, nil
		}
		for _, field := range empty {
			bad[field] = "Give every place an option"
		}
		if len(bad) > 0 {
			return nil, bad
		}
		a.Value = order
	}
	if q.AllowOther {
		a.Text = strings.TrimSpace(f.text(otherField(i)))
	}
	if a.Value == nil && a.Text == "" {
		return nil, nil
	}
	return &a, nil
}

func oldAnswer(q inbox.Question, f fields) *inbox.Response {
	out := &inbox.Response{Text: strings.TrimSpace(f.text(fieldOldText))}
	if q.Type == inbox.QuestionMultipleChoice {
		out.SelectedOptionIDs = f.places(fieldOldPick, q.Options)
	} else if v, ok := f.place(fieldOldPick, q.Options); ok {
		out.SelectedOptionIDs = []string{v}
	}
	return out
}
