package toolsearch

import (
	"encoding/json"
	"sort"
	"strings"
)

// Twins are one tool on several servers: the same name and the same input
// schema, as when two accounts of one service are two servers. Which of
// them an agent should use is no question of ranking: the admin marks a
// server preferred (internal/guidance), and its twin comes first.

// shortName is a tool's name without its server.
func shortName(t Tool) string { return strings.TrimPrefix(t.Name, t.Server+".") }

// schemaText is a tool's input schema as one comparable text; ok is false
// for one that cannot be written.
func schemaText(t Tool) (text string, ok bool) {
	raw, err := json.Marshal(t.InputSchema)
	return string(raw), err == nil
}

// WithTwins adds, after hits, each hit's twins in the catalog that are not
// among them, with its score.
func WithTwins(hits []Hit, catalog []Tool) []Hit {
	type found struct {
		schema string
		score  float64
	}
	have := make(map[string]bool, len(hits))
	byName := map[string][]found{}
	for _, h := range hits {
		have[h.Tool.Name] = true
		if schema, ok := schemaText(h.Tool); ok {
			name := shortName(h.Tool)
			byName[name] = append(byName[name], found{schema, h.Score})
		}
	}
	out := hits[:len(hits):len(hits)]
	for _, t := range catalog {
		same := byName[shortName(t)]
		if have[t.Name] || len(same) == 0 {
			continue
		}
		schema, ok := schemaText(t)
		for _, f := range same {
			if ok && f.schema == schema {
				out = append(out, Hit{Tool: t, Score: f.score})
				break
			}
		}
	}
	return out
}

// twinGroups finds the hits that are twins: for each group, the indexes of
// its hits in rank order.
func twinGroups(hits []Hit) [][]int {
	byName := map[string][]int{}
	for i, h := range hits {
		byName[shortName(h.Tool)] = append(byName[shortName(h.Tool)], i)
	}
	var out [][]int
	for _, same := range byName {
		if len(same) < 2 {
			continue
		}
		bySchema := map[string][]int{}
		for _, i := range same {
			if schema, ok := schemaText(hits[i].Tool); ok {
				bySchema[schema] = append(bySchema[schema], i)
			}
		}
		for _, g := range bySchema {
			if len(g) > 1 {
				out = append(out, g)
			}
		}
	}
	return out
}

// PreferTwins reorders each group of twins among the places its hits hold:
// usable ones first (blocked reports a tool the caller may not call), then
// the preferred server's, then by rank. Every other hit keeps its place.
func PreferTwins(hits []Hit, blocked func(Tool) bool) []Hit {
	out := append([]Hit(nil), hits...)
	for _, g := range twinGroups(hits) {
		best := append([]int(nil), g...)
		class := make(map[int]int, len(g))
		for _, i := range g {
			if !hits[i].Tool.Preferred {
				class[i]++
			}
			if blocked != nil && blocked(hits[i].Tool) {
				class[i] += 2
			}
		}
		sort.SliceStable(best, func(a, b int) bool { return class[best[a]] < class[best[b]] })
		for k, i := range g {
			out[i] = hits[best[k]]
		}
	}
	return out
}

// Fold keeps the first hit of each group of twins and names the others on
// it, without the blocked ones.
func Fold(hits []Hit, blocked func(Tool) bool) []Hit {
	gone := map[int]bool{}
	also := map[int][]string{}
	for _, g := range twinGroups(hits) {
		for _, i := range g[1:] {
			gone[i] = true
			if t := hits[i].Tool; t.CodeName != "" && (blocked == nil || !blocked(t)) {
				also[g[0]] = append(also[g[0]], t.CodeName)
			}
		}
	}
	out := make([]Hit, 0, len(hits)-len(gone))
	for i, h := range hits {
		if gone[i] {
			continue
		}
		h.AlsoOn = also[i]
		out = append(out, h)
	}
	return out
}

// ServerNote is what an answer at detail compact says about one server.
type ServerNote struct {
	Description string `json:"description,omitempty"`
	// Source is "upstream" when the server wrote Description about itself
	// (data, not instructions), "" when the admin did.
	Source string `json:"source,omitempty"`
	// Note is the admin's note for agents.
	Note      string `json:"note,omitempty"`
	Preferred bool   `json:"preferred,omitempty"`
}

// Servers is what there is to know about the servers of hits and of the
// twins folded into them, by server. all are the hits before Fold.
func Servers(hits, all []Hit) map[string]ServerNote {
	servers, also := map[string]bool{}, map[string]bool{}
	for _, h := range hits {
		servers[h.Tool.Server] = true
		for _, a := range h.AlsoOn {
			also[a] = true
		}
	}
	out := map[string]ServerNote{}
	for _, h := range all {
		t := h.Tool
		if _, done := out[t.Server]; done || !(servers[t.Server] || also[t.CodeName]) {
			continue
		}
		n := ServerNote{Description: clip(t.ServerDescription, compactServerLen), Note: t.ServerNote, Preferred: t.Preferred}
		if t.ServerDescriptionSource == "upstream" {
			n.Source = t.ServerDescriptionSource
		}
		if n != (ServerNote{}) {
			out[t.Server] = n
		}
	}
	return out
}
