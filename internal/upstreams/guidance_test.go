package upstreams

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tusharbhardwaj/toolyard/internal/approval"
	"github.com/tusharbhardwaj/toolyard/internal/audit"
	"github.com/tusharbhardwaj/toolyard/internal/gateway"
	"github.com/tusharbhardwaj/toolyard/internal/guidance"
	"github.com/tusharbhardwaj/toolyard/internal/memory"
	"github.com/tusharbhardwaj/toolyard/internal/policy"
	"github.com/tusharbhardwaj/toolyard/internal/realtime"
	"github.com/tusharbhardwaj/toolyard/internal/toolsearch"
)

// TestGuidanceRoundTrip: the admin's notes are stored, read back by every
// reader, survive other edits and a restart, and never reconnect the
// server.
func TestGuidanceRoundTrip(t *testing.T) {
	ctx := context.Background()
	svc, db, gw := newServiceFixture(t)
	ts := newMCPTestServer(t)
	// Notes come only through SetGuidance: Add drops the ones in its body.
	if _, err := svc.Add(ctx, Server{Name: "tracker", Transport: "http", URL: ts.URL, Guidance: &guidance.Set{Note: "smuggled"}}); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.Get(ctx, "tracker"); err != nil || got.Guidance != nil {
		t.Fatalf("a new server = %+v, %v", got, err)
	}
	want := guidance.Set{Note: "Agents write here.", Preferred: true, Tools: map[string]string{"get_status": "Ids are keys."}}
	set, err := svc.SetGuidance(ctx, "tracker", guidance.Set{Note: " Agents write here. ", Preferred: true, Tools: map[string]string{"get_status": "Ids are keys.", "x": " "}})
	if err != nil || set == nil || !reflect.DeepEqual(*set, want) {
		t.Fatalf("SetGuidance = %+v, %v", set, err)
	}
	if n := gw.UpstreamToolCount("tracker"); n != 1 {
		t.Fatalf("tool count after saving notes = %d, want 1", n)
	}
	if _, err := svc.Update(ctx, "tracker", Patch{Description: strp("the tracker")}); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]*Service{"this service": svc, "another replica": New(db, nil)} {
		got, err := s.Get(ctx, "tracker")
		if err != nil || got.Guidance == nil || !reflect.DeepEqual(*got.Guidance, want) {
			t.Errorf("%s: Get = %+v, %v", name, got, err)
		}
		all, err := s.List(ctx)
		if err != nil || len(all) != 1 || all[0].Guidance == nil || !reflect.DeepEqual(*all[0].Guidance, want) {
			t.Errorf("%s: List = %+v, %v", name, all, err)
		}
	}

	if _, err := svc.SetGuidance(ctx, "tracker", guidance.Set{Note: strings.Repeat("x", guidance.MaxNote+1)}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a long note = %v", err)
	}
	if _, err := svc.SetGuidance(ctx, "missing", want); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown server = %v", err)
	}
	if set, err := svc.SetGuidance(ctx, "tracker", guidance.Set{}); err != nil || set != nil {
		t.Errorf("clear = %+v, %v", set, err)
	}
	if got, err := svc.Get(ctx, "tracker"); err != nil || got.Guidance != nil {
		t.Errorf("after clearing = %+v, %v", got, err)
	}
}

// TestBuiltinGuidance: the notes on a built-in server, which toolyard adds
// again at every start, survive the start and reach the other replicas.
func TestBuiltinGuidance(t *testing.T) {
	ctx := context.Background()
	svc, db, gw := newServiceFixture(t)
	ts := newMCPTestServer(t)
	notes := Server{Name: "notes", Transport: "http", URL: ts.URL}
	// shown is the note agents see on the server.
	shown := func(gw *gateway.Gateway) string {
		t.Helper()
		body, err := gw.SearchTools(ctx, gateway.SearchRequest{Query: "status", Detail: "compact", Upstream: "notes"})
		if err != nil {
			t.Fatal(err)
		}
		servers, _ := body["servers"].(map[string]toolsearch.ServerNote)
		return servers["notes"].Note
	}
	start := func(s *Service) {
		t.Helper()
		if err := s.LoadAll(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := s.UpsertBuiltin(ctx, notes); err != nil {
			t.Fatal(err)
		}
	}
	start(svc)
	if _, err := svc.SetGuidance(ctx, "notes", guidance.Set{Note: "One note for each topic."}); err != nil {
		t.Fatal(err)
	}
	if got := shown(gw); got != "One note for each topic." {
		t.Fatalf("after saving: %q", got)
	}

	// Another process with the same database: a restart, or a replica.
	bus, err := approval.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	gw2 := gateway.New(gateway.Options{Policy: policy.New(db), Approval: bus, Audit: audit.New(db), Memory: memory.New(db), Hub: realtime.NewHub()})
	t.Cleanup(func() { _ = gw2.Close() })
	svc2 := New(db, gw2)
	start(svc2)
	if got := shown(gw2); got != "One note for each topic." {
		t.Fatalf("after a start: %q", got)
	}
	if got, err := svc2.Get(ctx, "notes"); err != nil || got.Guidance == nil {
		t.Fatalf("the row after a start = %+v, %v", got, err)
	}
	for i, catchUp := range map[string]func(){
		"told":   func() { svc2.applyRemote(ctx, upstreamMsg{Op: opGuidance, Name: "notes"}) },
		"resync": func() { svc2.resync(ctx) },
	} {
		if _, err := svc.SetGuidance(ctx, "notes", guidance.Set{Note: i}); err != nil {
			t.Fatal(err)
		}
		catchUp()
		if got := shown(gw2); got != i {
			t.Errorf("%s: the replica shows %q", i, got)
		}
		if n := gw2.UpstreamToolCount("notes"); n != 1 {
			t.Errorf("%s: %d tools, want 1", i, n)
		}
	}
}
