package upstreams

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/tusharbhardwaj/toolyard/internal/guidance"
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
