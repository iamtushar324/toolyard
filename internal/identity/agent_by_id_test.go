package identity

import (
	"context"
	"errors"
	"testing"
)

// AgentByID names an agent and its owner for a record of what the agent
// did, also once the agent is disabled.
func TestAgentByID(t *testing.T) {
	s, _ := newTestIdentity(t)
	ctx := context.Background()
	u := clerkUser(t, s, "user_ana", "ana@example.com", "")
	_, made, err := s.CreateAgentWithToken(ctx, u.ID, "release helper")
	if err != nil {
		t.Fatal(err)
	}
	check := func(disabled bool) {
		t.Helper()
		ag, err := s.AgentByID(ctx, made.ID)
		if err != nil {
			t.Fatal(err)
		}
		if ag.ID != made.ID || ag.Name != "release helper" || ag.Kind != AgentKindAgent || ag.Disabled != disabled ||
			ag.Owner != u.ID || ag.OwnerEmail != "ana@example.com" || ag.OwnerName() != "Name user_ana" {
			t.Fatalf("agent = %+v (owner %q)", ag, ag.OwnerName())
		}
	}
	check(false)
	if _, err := s.db.ExecContext(ctx, `UPDATE agents SET disabled = 1 WHERE id = ?`, made.ID); err != nil {
		t.Fatal(err)
	}
	check(true)
	if _, err := s.AgentByID(ctx, "ag_missing"); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("a missing agent: %v", err)
	}
}
