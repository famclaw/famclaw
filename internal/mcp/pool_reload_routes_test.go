package mcp

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/server"

	"github.com/famclaw/famclaw/internal/config"
)

func writeScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatalf("writing fake script %s: %v", path, err)
	}
}

func readMarker(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading marker %s: %v", path, err)
	}
	return strings.TrimSpace(string(data))
}

// newFixturePoolWithRoutes stands up a real stdio-free fixture over HTTP so
// the tool routes exist before the update under test replaces the client. It
// returns the backend server too so a test can close it and force the
// replacement's respawn to fail.
func newFixturePoolWithRoutes(t *testing.T) (*Pool, *httptest.Server) {
	t.Helper()
	httpServer := httptest.NewServer(server.NewStreamableHTTPServer(newMockServer()))
	t.Cleanup(httpServer.Close)
	pool := NewPool(t.TempDir(), false, false)
	t.Cleanup(pool.StopAll)
	cfg := &config.Config{}
	cfg.Skills.MCPServers = map[string]config.MCPServerConfig{
		"fixture": {Transport: "http", URL: httpServer.URL},
	}
	if results := pool.ReloadConfig(cfg); results["fixture"] != nil {
		t.Fatalf("registering fixture: %v", results["fixture"])
	}
	if !pool.HasTool("echo") || !pool.HasTool("add") {
		t.Fatalf("fixture routes missing before test: %v", pool.ListTools())
	}
	return pool, httpServer
}

func TestUpdateFromConfig_CredentialOnlyChangeKeepsRoutesOnFailedRespawn(t *testing.T) {
	pool, backend := newFixturePoolWithRoutes(t)
	// Identity-preserving credential-only change against a now-dead backend:
	// the replacement respawn must fail, but the routes must survive and the
	// first call must surface the honest respawn error, not "unknown tool".
	backend.Close()

	changed := pool.UpdateFromConfig(
		map[string]config.MCPServerConfig{
			"fixture": {Transport: "http", URL: backend.URL},
		},
		map[string]map[string]string{"fixture": {"API_TOKEN": "fresh-token"}},
	)
	if len(changed) == 0 {
		t.Fatal("expected credential change to schedule a respawn")
	}

	if mc := pool.clients["fixture"]; mc == nil || mc.env["API_TOKEN"] != "fresh-token" {
		t.Fatalf("replacement client did not pick up new credentials: %#v", mc)
	}
	if !pool.HasTool("echo") || !pool.HasTool("add") {
		t.Fatalf("credential-only change dropped tool routes: %v", pool.ListTools())
	}

	_, err := pool.CallTool(context.Background(), "echo", map[string]any{"text": "hi"})
	if err == nil {
		t.Fatal("expected honest respawn error against closed backend")
	}
	if strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("route vanished instead of surfacing respawn failure: %v", err)
	}
	if !strings.Contains(err.Error(), "starting MCP server") {
		t.Fatalf("expected wrapped start error, got: %v", err)
	}
}

func TestReloadConfig_IdentityChangeSpawnFailureStaysHonestAndDropsStaleRoutes(t *testing.T) {
	tests := []struct {
		name    string
		command func(t *testing.T) string
		skip    bool
	}{
		{
			name:    "missing binary",
			command: func(*testing.T) string { return "/definitely/not/a/real/mcp-server" },
		},
		{
			name: "permission denied",
			command: func(t *testing.T) string {
				path := filepath.Join(t.TempDir(), "denied.sh")
				if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
					t.Fatalf("writing script: %v", err)
				}
				return path
			},
			skip: os.Geteuid() == 0,
		},
		{
			name: "child dies on spawn",
			command: func(t *testing.T) string {
				path := filepath.Join(t.TempDir(), "dies.sh")
				writeScript(t, path, "exit 1\n")
				return path
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.skip {
				t.Skip("running as root; permission bits do not gate execution")
			}
			pool, _ := newFixturePoolWithRoutes(t)

			// Identity change (http fixture -> broken stdio command): the old
			// tool surface described the previous backend and must not be
			// advertised against the new one; the failure stays honest via the
			// per-server result and ServerStates.
			cfg := &config.Config{}
			cfg.Skills.MCPServers = map[string]config.MCPServerConfig{
				"fixture": {Transport: "stdio", Command: tt.command(t)},
			}
			results := pool.ReloadConfig(cfg)
			if results["fixture"] == nil {
				t.Fatal("expected per-server start error, got none")
			}
			states := pool.ServerStates()
			if len(states) != 1 || states[0].Name != "fixture" || states[0].Status != "failed" || states[0].Error == "" {
				t.Fatalf("spawn failure not reported honestly: %#v", states)
			}
			if pool.HasTool("echo") || pool.HasTool("add") {
				t.Fatalf("stale routes from the previous backend survived an identity change: %v", pool.ListTools())
			}
		})
	}
}

func TestReloadConfig_CredentialChangeRespawnsWithCurrentBinary(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fakeserver.sh")
	marker := filepath.Join(dir, "marker.txt")
	writeScript(t, script, "echo v1 > "+marker+"\nexit 0\n")

	pool := NewPool(t.TempDir(), false, false)
	t.Cleanup(pool.StopAll)

	cfg := &config.Config{}
	cfg.Skills.MCPServers = map[string]config.MCPServerConfig{
		"swapper": {Transport: "stdio", Command: script},
	}
	cfg.Skills.Credentials = map[string]map[string]string{"swapper": {"API_TOKEN": "one"}}
	if results := pool.ReloadConfig(cfg); results["swapper"] == nil {
		t.Fatalf("expected handshake failure for non-MCP script: %#v", results)
	}
	if got := readMarker(t, marker); got != "v1" {
		t.Fatalf("first spawn marker = %q, want v1", got)
	}

	writeScript(t, script, "echo v2 > "+marker+"\nexit 0\n")
	cfg.Skills.Credentials = map[string]map[string]string{"swapper": {"API_TOKEN": "two"}}
	if results := pool.ReloadConfig(cfg); results["swapper"] == nil {
		t.Fatalf("expected respawn handshake failure: %#v", results)
	}
	if got := readMarker(t, marker); got != "v2" {
		t.Fatalf("respawn did not use current on-disk binary: marker = %q, want v2", got)
	}
	if mc := pool.clients["swapper"]; mc == nil || mc.env["API_TOKEN"] != "two" {
		t.Fatalf("respawned client did not receive new credentials: %#v", mc)
	}
}
