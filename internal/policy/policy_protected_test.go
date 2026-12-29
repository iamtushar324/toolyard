package policy

import (
	"context"
	"testing"
)

func TestParseProtection(t *testing.T) {
	for in, want := range map[string]Protection{
		"ask": ProtectAsk, "human": ProtectHuman,
		"": ProtectHuman, "ASK": ProtectHuman, " ask": ProtectHuman, "none": ProtectHuman, "false": ProtectHuman,
	} {
		if got := ParseProtection(in); got != want {
			t.Errorf("ParseProtection(%q) = %q, want %q", in, got, want)
		}
	}
}

// The whole table: each rule on the tool with each rule on its server, for
// both marks. "" is no rule.
func TestEvalProtected(t *testing.T) {
	const tool, up = "rel.start_release", "rel"
	rules := []string{"", "allow", "ask", "deny"}
	for _, p := range []Protection{ProtectAsk, ProtectHuman} {
		for _, onTool := range rules {
			for _, onServer := range rules {
				e := newTestEngine(t)
				ctx := context.Background()
				if onTool != "" {
					if _, err := e.Set(ctx, ScopeTool, tool, onTool, "", true); err != nil {
						t.Fatal(err)
					}
				}
				if onServer != "" {
					if _, err := e.Set(ctx, ScopeUpstream, up, onServer, "", true); err != nil {
						t.Fatal(err)
					}
				}
				want := ActionApprove
				switch {
				case onTool == "deny" || onServer == "deny":
					want = ActionDeny
				case onTool == "allow" && p == ProtectAsk:
					want = ActionAllow
				}
				d := e.EvalProtected(p, tool, up)
				if d.Action != want {
					t.Errorf("%s, tool %q, server %q: %s, want %s", p, onTool, onServer, d.Action, want)
				}
				if d.Action == ActionApprove && !d.RequireHuman {
					t.Errorf("%s, tool %q, server %q: a learned rule could answer this ask: %+v", p, onTool, onServer, d)
				}
				if d.RuleID == "" || d.Reason == "" {
					t.Errorf("%s, tool %q, server %q: no reason: %+v", p, onTool, onServer, d)
				}
			}
		}
	}
}

// A rule on another tool, or on another server, does not count, and neither
// does a read-shaped name.
func TestEvalProtectedReadsItsOwnRules(t *testing.T) {
	e := newTestEngine(t)
	ctx := context.Background()
	for _, r := range [][3]string{
		{ScopeTool, "rel.get_release", "allow"}, {ScopeTool, "other.list_releases", "allow"},
		{ScopeUpstream, "other", "deny"}, {ScopeUpstream, "re", "deny"},
	} {
		if _, err := e.Set(ctx, r[0], r[1], r[2], "", true); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []Protection{ProtectAsk, ProtectHuman} {
		if d := e.EvalProtected(p, "rel.list_releases", "rel"); d.Action != ActionApprove || !d.RequireHuman || d.RuleID != RuleProtected {
			t.Errorf("%s: %+v", p, d)
		}
	}
}

// While the stored rules are unknown a deny may be among them, so nothing
// runs and nothing asks.
func TestEvalProtectedFailsClosed(t *testing.T) {
	db := openRulesDB(t)
	hideRules(t, db)
	e := New(db)
	for _, p := range []Protection{ProtectAsk, ProtectHuman} {
		if d := e.EvalProtected(p, "rel.start_release", "rel"); d.Action != ActionDeny || d.RuleID != RuleUnavailable {
			t.Errorf("%s with unreadable rules: %+v", p, d)
		}
	}
	restoreRules(t, db)
}
