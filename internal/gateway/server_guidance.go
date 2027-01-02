package gateway

import (
	"github.com/tusharbhardwaj/toolyard/internal/guidance"
)

// Guidance (XFN-61): the administrator's notes for agents on a server and
// its tools, and which of several servers with the same tools they use first
// (internal/guidance). Agents see it in tools.search, servers.list and
// getToolDocs, and in the error of a call that went wrong.

// SetServerGuidance records the admin's guidance on the upstream name (nil
// for none). The upstreams service calls it beside SetServerDescription.
func (g *Gateway) SetServerGuidance(name string, set *guidance.Set) {
	var clean guidance.Set
	if set != nil {
		clean = guidance.Set{Note: sanitizeDescription(set.Note), Preferred: set.Preferred}
		for tool, note := range set.Tools {
			if note = sanitizeDescription(note); note == "" {
				continue
			}
			if clean.Tools == nil {
				clean.Tools = make(map[string]string, len(set.Tools))
			}
			clean.Tools[tool] = note
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if clean.IsZero() {
		delete(g.serverGuidance, name)
		return
	}
	if g.serverGuidance == nil {
		g.serverGuidance = map[string]guidance.Set{}
	}
	g.serverGuidance[name] = clean
}

// guidanceFor is the admin's notes on one tool and its server. The caller
// holds g.mu, and must not change the set.
func (g *Gateway) guidanceFor(e toolEntry) (toolNote string, server guidance.Set) {
	set := g.serverGuidance[e.upstream]
	return set.Tools[e.originalName], set
}

// serverGuidanceOf is the admin's guidance on a server.
func (g *Gateway) serverGuidanceOf(name string) guidance.Set {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.serverGuidance[name]
}
