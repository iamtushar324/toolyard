package gateway_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tusharbhardwaj/toolyard/internal/callnote"
	"github.com/tusharbhardwaj/toolyard/internal/upstreams"
)

// A server's own configuration can never set the call note header, in any
// letter case, on any request; its other headers stay as they are.
func TestServerConfigCannotSetTheCallNoteHeader(t *testing.T) {
	m := server.NewMCPServer("rel", "1.0.0")
	m.AddTool(mcp.NewTool("get_plain"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ran"), nil
	})
	inner := server.NewStreamableHTTPServer(m)
	var mu sync.Mutex
	posts, kept := 0, 0
	var notes []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.Method == http.MethodPost {
			posts++
			if r.Header.Get("X-Static") == "kept" {
				kept++
			}
		}
		notes = append(notes, r.Header.Values(callnote.Header)...)
		mu.Unlock()
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(up.Close)

	f := newForwardFixture(t, nil)
	if _, err := f.svc.Add(context.Background(), upstreams.Server{Name: "rel", Transport: "http", URL: up.URL,
		Headers: map[string]string{"toolyard-call-note": "forged", "TOOLYARD-CALL-NOTE": "forged too", "X-Static": "kept"}}); err != nil {
		t.Fatal(err)
	}
	if res := f.call(t, callerCtx(alice), "rel.get_plain"); res.IsError || text(res) != "ran" {
		t.Fatalf("call: %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(notes) != 0 {
		t.Errorf("the configured note header went out: %v", notes)
	}
	if posts == 0 || kept != posts {
		t.Errorf("X-Static on %d of %d requests", kept, posts)
	}
}
