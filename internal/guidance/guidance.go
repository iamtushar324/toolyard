// Package guidance is what a toolyard administrator tells agents about a
// server and its tools: a note on the server, a note on single tools, and
// which of several servers with the same tools agents use first. It is the
// place for the rule an agent otherwise learns by breaking it ("writes go
// through the agent account", "ids here are numbers, not keys"). Agents see
// it where they choose a tool (tools.search, servers.list, getToolDocs) and
// where a call went wrong. It grants and forbids nothing: policies and
// access do that.
package guidance

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// MaxNote is the longest note, in characters.
	MaxNote = 400
	// MaxTools caps the tools of one server with a note of their own.
	MaxTools = 200
	// maxToolName caps a tool's name.
	maxToolName = 200
)

// ErrInvalid wraps every validation error.
var ErrInvalid = errors.New("invalid guidance")

// Set is one server's guidance.
type Set struct {
	// Note is about the whole server.
	Note string `json:"note,omitempty"`
	// Preferred puts this server's tools before the same tools of other
	// servers in a search.
	Preferred bool `json:"preferred,omitempty"`
	// Tools are notes on single tools, by the tool's own name on the
	// server.
	Tools map[string]string `json:"tools,omitempty"`
}

// IsZero reports a set that says nothing.
func (s Set) IsZero() bool { return s.Note == "" && !s.Preferred && len(s.Tools) == 0 }

// Normalized is the set with its notes trimmed and the empty ones dropped.
func (s Set) Normalized() Set {
	out := Set{Note: strings.TrimSpace(s.Note), Preferred: s.Preferred}
	for name, note := range s.Tools {
		name, note = strings.TrimSpace(name), strings.TrimSpace(note)
		if name == "" || note == "" {
			continue
		}
		if out.Tools == nil {
			out.Tools = make(map[string]string, len(s.Tools))
		}
		out.Tools[name] = note
	}
	return out
}

// Validate checks the lengths and the tool names.
func (s Set) Validate() error {
	if n := utf8.RuneCountInString(strings.TrimSpace(s.Note)); n > MaxNote {
		return fmt.Errorf("%w: the note has %d characters, at most %d", ErrInvalid, n, MaxNote)
	}
	if len(s.Tools) > MaxTools {
		return fmt.Errorf("%w: at most %d tool notes", ErrInvalid, MaxTools)
	}
	names := make([]string, 0, len(s.Tools))
	for name := range s.Tools {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if t := strings.TrimSpace(name); t == "" || len(t) > maxToolName || strings.ContainsFunc(t, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
			return fmt.Errorf("%w: %q is no tool name", ErrInvalid, name)
		}
		if n := utf8.RuneCountInString(strings.TrimSpace(s.Tools[name])); n > MaxNote {
			return fmt.Errorf("%w: the note on %s has %d characters, at most %d", ErrInvalid, name, n, MaxNote)
		}
	}
	return nil
}
