package mcp

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/config"
)

// TestPoolHealth_VerifiesInitializedAndResponding pins the health-check
// requirement: Pool.Health() reports a server as "started" only when its
// transport completed the initialize handshake and tools/list succeeded
// (i.e. it is initialized AND responding). A server that never started,
// failed at boot, or is pending must not report "started".
//
// This is provider-neutral — it does not mention calendar or any specific MCP
// server; it verifies the generic liveness surface the /api/health endpoint
// relies on for ANY stdio/HTTP/SSE MCP child.
func TestPoolHealth_VerifiesInitializedAndResponding(t *testing.T) {
	t.Parallel()

	pool := NewPool("", false, false)
	t.Cleanup(pool.StopAll)

	// A started, healthy in-process server should report "started".
	srv := newMockServer()
	if err := pool.RegisterInProcessServer("healthy", srv); err != nil {
		t.Fatal(err)
	}

	// An unstarted (registered via config but never started) server should
	// report "pending" or "failed", never "started".
	pool.RegisterFromConfig(map[string]config.MCPServerConfig{
		"unstarted": {Transport: "stdio", Command: "/nonexistent-failing-mcp-server"},
	}, nil)

	states := pool.Health()
	got := map[string]string{}
	for _, st := range states {
		got[st.Name] = st.Status
	}

	if got["healthy"] != "started" {
		t.Errorf("healthy server status = %q, want %q\nstates: %+v", got["healthy"], "started", states)
	}

	// Start the unstarted server; it should fail (command does not exist) and
	// never report "started".
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool.StartAll(ctx)

	states = pool.Health()
	got = map[string]string{}
	for _, st := range states {
		got[st.Name] = st.Status
	}
	if got["unstarted"] == "started" {
		t.Errorf("unstarted/failed server reported %q; must not claim started", got["unstarted"])
	}
	if got["unstarted"] == "" {
		t.Errorf("unstarted server missing from health states: %+v", states)
	}
}

// TestPoolHealth_StdioFailureExposesStderr pins that a failed stdio server's
// health entry carries the captured child stderr (see
// TestCalendarMCPConnector_StderrCapturedOnStartupFailure for the calendar
// framing; this test keeps the assertion in the pool package itself).
func TestPoolHealth_StdioFailureExposesStderr(t *testing.T) {
	t.Parallel()

	script := "#!/bin/sh\necho 'stdio child diagnostic: initialization refused' >&2\nexit 1\n"
	scriptPath := writeTempScript(t, script)

	pool := NewPool("", false, false)
	t.Cleanup(pool.StopAll)
	pool.RegisterFromConfig(map[string]config.MCPServerConfig{
		"stdio-fail": {Transport: "stdio", Command: scriptPath},
	}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool.StartAll(ctx)

	states := pool.Health()
	var st *ServerState
	for i := range states {
		if states[i].Name == "stdio-fail" {
			st = &states[i]
		}
	}
	if st == nil {
		t.Fatalf("stdio-fail missing from health states: %+v", states)
	}
	if st.Status != "failed" {
		t.Fatalf("status = %q, want %q", st.Status, "failed")
	}
	if len(st.Stderr) == 0 {
		t.Fatal("stderr tail not populated on failure")
	}
	joined := ""
	for _, l := range st.Stderr {
		joined += l + "\n"
	}
	if !strings.Contains(joined, "initialization refused") {
		t.Errorf("stderr tail = %q, want it to mention 'initialization refused'", st.Stderr)
	}
}

// writeTempScript writes a 0755 shell script to a temp dir and returns its path.
func writeTempScript(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := dir + "/child.sh"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatalf("write script: %v", err)
	}
	return path
}
