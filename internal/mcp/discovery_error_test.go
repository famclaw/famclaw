package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	protocol "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/famclaw/famclaw/internal/config"
)

// newFlakyDiscoveryServer starts an HTTP MCP endpoint whose FIRST
// tools/list fails with the given status and body; later tools/list calls
// (e.g. after a restart) succeed. Every other request (initialize, ping,
// tools/call) is served normally throughout.
func newFlakyDiscoveryServer(t *testing.T, listStatus int, listBody string) *httptest.Server {
	t.Helper()
	backend := server.NewMCPServer("fixture", "1", server.WithToolCapabilities(true))
	backend.AddTool(protocol.NewTool("echo"), func(context.Context, protocol.CallToolRequest) (*protocol.CallToolResult, error) {
		return protocol.NewToolResultText("ok"), nil
	})
	handler := server.NewStreamableHTTPServer(backend)
	var failedOnce atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(b))
			var req struct {
				Method string `json:"method"`
			}
			_ = json.Unmarshal(b, &req)
			if req.Method == "tools/list" && failedOnce.CompareAndSwap(false, true) {
				http.Error(w, listBody, listStatus)
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestToolsListFailureIsVisibleToCallers is the regression test for the
// audit finding that a tools/list failure was logged and then discarded:
// the startup caller saw success and the client masqueraded as a ready
// client with no tools. The tolerant-startup contract is preserved (Start
// returns nil; the transport stays up; cached tools are retained), but
// the discovery failure must be visible separately: via
// Client.DiscoveryError and via the pool's ServerStates snapshot.
func TestToolsListFailureIsVisibleToCallers(t *testing.T) {
	const plantedSecret = "sk-test-LEAKCHECK-0123456789abcdef"

	tests := []struct {
		name     string
		listBody string
	}{
		{name: "plain failure", listBody: "fixture unavailable"},
		{name: "failure body echoing a secret", listBody: fmt.Sprintf("upstream error: api_key=%s", plantedSecret)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newFlakyDiscoveryServer(t, http.StatusServiceUnavailable, tt.listBody)
			cfg := config.MCPServerConfig{Transport: "http", URL: srv.URL}

			c := NewTransportClient("fixture", cfg, "", false, false)
			p := NewPool("", false, false)
			p.clients["fixture"] = &managedClient{name: "fixture", cfg: cfg, client: c}

			// Tolerant-startup contract: a tools/list failure does not
			// fail Start — the transport is up and may serve later.
			if err := c.Start(context.Background()); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if !c.started() {
				t.Fatal("transport should remain ready after a discovery failure")
			}

			// The discovery failure must be visible, separately from
			// transport readiness.
			if c.DiscoveryError() == nil {
				t.Fatal("DiscoveryError() = nil after tools/list failure; failure is lost to callers")
			}

			// The pool snapshot (session-protected /api/mcp surface) must
			// carry it, redacted so a server-echoed secret cannot leak.
			states := p.ServerStates()
			var found *ServerState
			for i := range states {
				if states[i].Name == "fixture" {
					found = &states[i]
					break
				}
			}
			if found == nil {
				t.Fatal("fixture missing from ServerStates")
			}
			if found.Status != StatusStarted {
				t.Errorf("Status = %q, want %q (transport readiness is unchanged)", found.Status, StatusStarted)
			}
			if found.Error == "" {
				t.Error("ServerStates.Error is empty; discovery failure not surfaced to callers")
			}
			if strings.Contains(found.Error, plantedSecret) {
				t.Errorf("server-echoed secret leaked through ServerStates.Error: %q", found.Error)
			}

			// Health() (unauthenticated surface) must keep withholding it.
			for _, st := range p.Health() {
				if st.Name == "fixture" && st.Error != "" {
					t.Errorf("unauthenticated Health() exposed discovery error: %q", st.Error)
				}
			}

			// A successful restart redisovers tools and clears the
			// recorded failure.
			c.Stop()
			c2 := NewTransportClient("fixture", cfg, "", false, false)
			p.clients["fixture"] = &managedClient{name: "fixture", cfg: cfg, client: c2}
			if err := c2.Start(context.Background()); err != nil {
				t.Fatalf("restart Start: %v", err)
			}
			if err := c2.DiscoveryError(); err != nil {
				t.Errorf("DiscoveryError() = %v after successful restart; want nil", err)
			}
			if len(c2.Tools()) == 0 {
				t.Error("restart discovered no tools; expected echo")
			}
			c2.Stop()
		})
	}
}
