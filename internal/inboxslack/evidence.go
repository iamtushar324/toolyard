package inboxslack

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/tusharbhardwaj/toolyard/internal/inbox"
)

// maxEvidenceBytes is how much of a window the attachments may take. What
// does not fit stays on the Toolyard page, and the window says so.
const maxEvidenceBytes = 90 << 10

// wherePictures is true also when Slack did not take a picture.
const wherePictures = "see the thread of the message, or the Toolyard page."

// evidence shows the request's attachments in at most room blocks. Pictures
// are in the thread of the card.
func evidence(it item, left *budget, room int) []block {
	var out []block
	size, missing, pictures := 0, 0, 0
	for _, a := range it.R.Attachments {
		if a.Type == "image" {
			pictures++
			continue
		}
		bs := attachment(a, left)
		b, _ := json.Marshal(bs)
		if len(out)+len(bs) > room-1 || size+len(b) > maxEvidenceBytes {
			missing++
			continue
		}
		size += len(b)
		out = append(out, bs...)
	}
	var notes []string
	if pictures > 0 {
		notes = append(notes, plural(pictures, "picture", "pictures")+": "+wherePictures)
	}
	if missing > 0 {
		notes = append(notes, "*"+plural(missing, "attachment does", "attachments do")+" not fit here:* open the request on the Toolyard page to see it all.")
	}
	if len(notes) > 0 && room > 0 {
		out = append(out, contextLine(strings.Join(notes, " ")))
	}
	return out
}

func attachment(a inbox.Attachment, left *budget) []block {
	title := a.Title
	if title == "" {
		title = first(a.File, a.Name, a.Label, a.Alt, strings.ToUpper(a.Type[:1])+a.Type[1:])
	}
	head := []run{{text: flat(title), bold: true}}
	if a.File != "" && a.Title != "" {
		head = append(head, run{text: " " + a.File, code: true})
	}
	if c := flat(a.Caption); c != "" {
		head = append(head, run{text: " · " + c})
	}
	out := []block{rich(runs(head...))}
	fenced := func(s string) {
		for _, p := range chunks(visible(s), preChunk) {
			out = append(out, rich(pre(p)))
		}
	}
	switch a.Type {
	case "markdown":
		out = append(out, left.markdown(messageText(a.Body))...)
	case "code", "log":
		fenced(a.Body)
	case "diff":
		fenced(a.Patch)
	case "table":
		fenced(tableText(a.Columns, a.Rows))
	case "chart":
		cols := []string{""}
		for _, s := range a.Series {
			name := s.Name
			if a.Unit != "" {
				name = strings.TrimSpace(name + " (" + a.Unit + ")")
			}
			cols = append(cols, name)
		}
		points := len(a.X)
		for _, s := range a.Series {
			points = max(points, len(s.Values))
		}
		rows := make([][]any, points)
		for i := range rows {
			row := []any{strconv.Itoa(i + 1)}
			if i < len(a.X) {
				row[0] = a.X[i]
			}
			for _, s := range a.Series {
				if i < len(s.Values) {
					row = append(row, s.Values[i])
				} else {
					row = append(row, "")
				}
			}
			rows[i] = row
		}
		fenced(tableText(cols, rows))
	case "link":
		if a.URL != "" {
			// The address itself, so the text cannot name another site.
			out = append(out, rich(map[string]any{"type": "rich_text_section", "elements": []map[string]any{{"type": "link", "url": a.URL}}}))
		}
	default: // video, file
		out = append(out, contextLine("This "+esc(a.Type)+" is on the Toolyard page."))
	}
	return out
}

func first(vs ...string) string {
	for _, v := range vs {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}

func cellText(v any) string {
	switch c := v.(type) {
	case nil:
		return ""
	case string:
		return flat(c)
	case float64:
		return numberText(c)
	case bool:
		return strconv.FormatBool(c)
	}
	return flat(jsonText(v, false))
}

// tableText shows rows as aligned text; a table that is too wide for a
// Slack window is written as one entry per row.
func tableText(cols []string, rows [][]any) string {
	width := make([]int, len(cols))
	text := make([][]string, len(rows)+1)
	text[0] = cols
	for i, r := range rows {
		cells := make([]string, len(cols))
		for j := range cols {
			if j < len(r) {
				cells[j] = cellText(r[j])
			}
		}
		text[i+1] = cells
	}
	total := 0
	for j := range cols {
		for _, r := range text {
			width[j] = max(width[j], utf8.RuneCountInString(r[j]))
		}
		total += width[j] + 2
	}
	var b strings.Builder
	if total > 92 {
		for i, r := range text[1:] {
			fmt.Fprintf(&b, "%d.", i+1)
			for j, c := range r {
				if c != "" {
					fmt.Fprintf(&b, "\n   %s: %s", first(cols[j], "-"), c)
				}
			}
			b.WriteString("\n")
		}
		return strings.TrimRight(b.String(), "\n")
	}
	for i, r := range text {
		var line strings.Builder
		for j, c := range r {
			line.WriteString(c)
			line.WriteString(strings.Repeat(" ", width[j]+2-utf8.RuneCountInString(c)))
		}
		b.WriteString(strings.TrimRight(line.String(), " ") + "\n")
		if i == 0 {
			b.WriteString(strings.Repeat("-", max(total-2, 1)) + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
