package api

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strconv"

	"github.com/tusharbhardwaj/toolyard/internal/inbox"
)

// callView is what the approval card shows of one call in toolyard's own
// words, next to the summary, target and effects, which are the agent's: how
// the tool is protected, and every value the approval covers. A right-looking
// summary over a wrong value is then two lines a person can compare.
type callView struct {
	// Protected is "ask" or "human" for a call to a protected tool. It comes
	// from the gateway's catalog, never from the agent.
	Protected string `json:"protected,omitempty"`
	// NotInCatalog says that toolyard does not have the tool now, so it
	// cannot tell whether the tool is protected.
	NotInCatalog bool        `json:"not_in_catalog,omitempty"`
	Values       []callValue `json:"values"`
}

// callValue is one line: one value of one parameter. Text is JSON, so a
// string is told from a number, spaces at its ends show, and a number too
// large for the browser keeps every digit.
type callValue struct {
	Param string `json:"param"`
	// Name is Param, with the path to the value inside a list or an object.
	// It is plain ASCII: other characters are written as \uXXXX.
	Name string `json:"name"`
	// Kind is exact, one_of, starts_with, at_least, at_most, any (any value
	// is allowed), or later (Text says in the agent's words what the value
	// will be) with matches (the pattern it must match).
	Kind string `json:"kind"`
	Text string `json:"text,omitempty"`
	// Choice is, for one_of, which choice of the list the line belongs to,
	// from 1: a choice that is a list or an object has several lines.
	Choice int `json:"choice,omitempty"`
}

// callViews has one entry for each call of req, nil for a call that the card
// shows as before: one to a tool that is not protected and whose parameters
// are not all pinned to one value.
func (s *Server) callViews(req *inbox.Request) []*callView {
	if s.gateway == nil || len(req.Tools) == 0 {
		return nil
	}
	out := make([]*callView, len(req.Tools))
	for i, t := range req.Tools {
		protect, known := s.gateway.ToolProtection(t.Tool)
		pinned := len(t.Params) > 0
		for _, c := range t.Params {
			pinned = pinned && c.Op == "eq"
		}
		if protect == "" && known && !pinned {
			continue
		}
		out[i] = &callView{Protected: protect, NotInCatalog: !known, Values: callValues(t.Params)}
	}
	return out
}

func callValues(params map[string]inbox.Constraint) []callValue {
	out := []callValue{}
	for _, p := range sortedKeys(params) {
		c, name := params[p], valueKey("", p)
		add := func(kind, text string) {
			out = append(out, callValue{Param: p, Name: name, Kind: kind, Text: text})
		}
		switch c.Op {
		case "eq":
			valuesInside(callValue{Param: p, Name: name, Kind: "exact"}, c.Eq, &out)
		case "in":
			for i, v := range c.In {
				valuesInside(callValue{Param: p, Name: name, Kind: "one_of", Choice: i + 1}, v, &out)
			}
		case "prefix":
			add("starts_with", valueJSON(c.Prefix))
		case "range":
			if c.Gte != nil {
				add("at_least", valueJSON(*c.Gte))
			}
			if c.Lte != nil {
				add("at_most", valueJSON(*c.Lte))
			}
		case "limit":
			add("later", valueJSON(c.Limit))
			if c.Pattern != "" {
				add("matches", valueJSON(c.Pattern))
			}
		default:
			add("any", "")
		}
	}
	return out
}

// valuesInside appends one line like l for each value inside v, named by its
// path. The dashboard does the same for a parameter that the owner narrows on
// the card (ibValuesInside in app.js).
func valuesInside(l callValue, v any, out *[]callValue) {
	path := l.Name
	switch x := v.(type) {
	case map[string]any:
		if len(x) > 0 {
			for _, k := range sortedKeys(x) {
				l.Name = valueKey(path, k)
				valuesInside(l, x[k], out)
			}
			return
		}
	case []any:
		if len(x) > 0 {
			for i, e := range x {
				l.Name = path + "[" + strconv.Itoa(i) + "]"
				valuesInside(l, e, out)
			}
			return
		}
	}
	l.Text = valueJSON(v)
	*out = append(*out, l)
}

var plainKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

// valueKey is the path of key k under the value at path. A key that could
// pass for a path, or that is not plain ASCII, is quoted.
func valueKey(path, k string) string {
	if !plainKey.MatchString(k) {
		return path + "[" + strconv.QuoteToASCII(k) + "]"
	}
	if path == "" {
		return k
	}
	return path + "." + k
}

// valueJSON is v as JSON text, with <, > and & as they are.
func valueJSON(v any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "(toolyard cannot show this value)"
	}
	return string(bytes.TrimSpace(b.Bytes()))
}
