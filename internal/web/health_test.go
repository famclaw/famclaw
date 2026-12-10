package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/mcp"
)

// /api/health is registered as an always-public route (see server.go), so it
// must expose only non-sensitive MCP aggregates — never server names,
// transports, command paths, error strings, or child stderr tails. Per-server
// detail (including the servers skipped at boot) lives behind the
// session-protected /api/mcp endpoint.

func newHealthTestServer() *Server {
	return &Server{cfg: &config.Config{}, cfgMu: sync.RWMutex{}}
}

func getHealthBody(t *testing.T, s *Server) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	rec := httptest.NewRecorder()
	s.handleHealth(rec, req)
	return rec.Code, rec.Body.String()
}

// TestHealth_DoesNotLeakMCPServerDetails pins the public /api/health contract:
// a failed MCP server must not expose its name, transport, command path, or
// error text to unauthenticated callers — only aggregate counts.
func TestHealth_DoesNotLeakMCPServerDetails(t *testing.T) {
	s := newHealthTestServer()
	s.pool = mcp.NewPool("", false, false)
	t.Cleanup(s.pool.StopAll)
	s.pool.RegisterFromConfig(map[string]config.MCPServerConfig{
		"inventory": {Transport: "stdio", Command: "/nonexistent-secret-mcp-server"},
	}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.pool.StartAll(ctx)

	code, body := getHealthBody(t, s)
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	for _, forbidden := range []string{
		"inventory",
		"stdio",
		"/nonexistent-secret-mcp-server",
		`"error"`,
		`"stderr"`,
		`"mcp_skipped"`,
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("public /api/health must not leak %q\nbody: %s", forbidden, body)
		}
	}
	var got struct {
		MCP struct {
			Total   int  `json:"total"`
			Started int  `json:"started"`
			Failed  int  `json:"failed"`
			Pending int  `json:"pending"`
			Healthy bool `json:"healthy"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("unmarshal: %v\nbody: %s", err, body)
	}
	if got.MCP.Total != 1 || got.MCP.Started != 0 || got.MCP.Failed != 1 || got.MCP.Pending != 0 || got.MCP.Healthy {
		t.Errorf("mcp aggregate = %+v, want {total:1 started:0 failed:1 pending:0 healthy:false}", got.MCP)
	}
}

// TestHealth_MCPAggregateWithoutPool pins the nil-pool case: /api/health must
// still answer with a well-formed zero aggregate. This MUST assert on RAW JSON:
// json.Unmarshal collapses null and [] into the same nil slice, so an
// unmarshalling test cannot tell them apart - which is the whole point here.
func TestHealth_MCPAggregateWithoutPool(t *testing.T) {
	_, body := getHealthBody(t, newHealthTestServer())
	if !strings.Contains(body, `"mcp":{"total":0,"started":0,"failed":0,"pending":0,"healthy":true}`) {
		t.Errorf("raw body must contain the zero mcp aggregate, never null\nbody: %s", body)
	}
	if strings.Contains(body, `"mcp":null`) {
		t.Errorf("mcp serialised as null\nbody: %s", body)
	}
}

func TestHealth_KeepsExistingKeys(t *testing.T) {
	_, body := getHealthBody(t, newHealthTestServer())
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("unmarshal: %v\nbody: %s", err, body)
	}
	for _, k := range []string{"status", "version", "time", "needs_setup", "mcp"} {
		if _, ok := got[k]; !ok {
			t.Errorf("missing key %q\nbody: %s", k, body)
		}
	}
	if _, ok := got["mcp_skipped"]; ok {
		t.Errorf("public /api/health must not expose mcp_skipped\nbody: %s", body)
	}
}
