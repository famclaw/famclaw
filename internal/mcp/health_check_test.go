package mcp

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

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

// TestPoolHealth_StdioFailureStderrSurfacing pins the two-sided surface of a
// failed stdio server: Pool.Health() — consumed by the unauthenticated
// /api/health endpoint — reports the failure status but redacts both the child
// stderr tail and the child error string (a crashing child or failing transport
// may echo secrets and paths), while the session-protected ServerStates
// surface carries them so operators can still diagnose connector-side failures
// from /api/mcp.
func TestPoolHealth_StdioFailureStderrSurfacing(t *testing.T) {
	t.Parallel()

	// Inline sh -c child, not a script file: under parallel load the kernel may
	// still hold a write reference on a just-written file and fork/exec fails
	// with ETXTBSY ("text file busy"). The sleep keeps the child alive briefly
	// after writing stderr so mcp-go's stderr drain goroutine reads the chunk
	// before the child's exit triggers the transport Close that discards the
	// pipe; without it the diagnostic can be lost on loaded CI runners.
	const childScript = "echo 'stdio child diagnostic: initialization refused' >&2; sleep 1; exit 1"

	pool := NewPool("", false, false)
	t.Cleanup(pool.StopAll)
	pool.RegisterFromConfig(map[string]config.MCPServerConfig{
		"stdio-fail": {Transport: "stdio", Command: "/bin/sh", Args: []string{"-c", childScript}},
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
	if len(st.Stderr) != 0 {
		t.Errorf("public Health() must redact child stderr, got %q", st.Stderr)
	}
	if st.Error != "" {
		t.Errorf("public Health() must redact child error strings, got %q", st.Error)
	}

	// The child's stderr is mirrored into the capture ring asynchronously
	// (mcp-go documents the mirror goroutine as intentionally not waited for),
	// so poll ServerStates() within a bounded deadline instead of reading once.
	var fullSt *ServerState
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		full := pool.ServerStates()
		for i := range full {
			if full[i].Name == "stdio-fail" {
				fullSt = &full[i]
				break
			}
		}
		if fullSt != nil && strings.Contains(strings.Join(fullSt.Stderr, "\n"), "initialization refused") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if fullSt == nil {
		t.Fatalf("stdio-fail missing from server states: %+v", pool.ServerStates())
	}
	joined := strings.Join(fullSt.Stderr, "\n")
	if !strings.Contains(joined, "initialization refused") {
		t.Errorf("stderr tail = %q, want it to mention 'initialization refused'", fullSt.Stderr)
	}
	if fullSt.Error == "" {
		t.Errorf("ServerStates() must carry the failure text so operators can diagnose via /api/mcp")
	}
}

// TestPoolHealth_FullRingDoesNotForceStderrCopy pins that the public Health()
// surface never copies a child's stderr ring: /api/health discards the tail,
// so copying up to maxStderrLines*maxStderrLineLen bytes per server on every
// poll would waste allocations and hold the pool read lock longer, blocking
// write-lock writers such as StartAll/StopAll. ServerStates() must still copy.
func TestPoolHealth_FullRingDoesNotForceStderrCopy(t *testing.T) {
	// Not t.Parallel: testing.AllocsPerRun forbids parallel tests.
	pool := NewPool("", false, false)

	const numServers = 4
	fullLine := strings.Repeat("x", maxStderrLineLen) + "\n"
	for i := 0; i < numServers; i++ {
		name := fmt.Sprintf("chatty-%d", i)
		capture := &stderrCapture{}
		for w := 0; w < maxStderrLines; w++ {
			if _, err := capture.Write([]byte(fullLine)); err != nil {
				t.Fatalf("filling stderr ring: %v", err)
			}
		}
		if got := len(capture.snapshot()); got != maxStderrLines {
			t.Fatalf("ring len = %d, want %d (test must exercise a full ring)", got, maxStderrLines)
		}
		pool.clients[name] = &managedClient{name: name, client: &Client{stderrCapture: capture}}
	}

	// Each full-ring copy is one allocation, so ServerStates() must allocate at
	// least one more time per server than Health() does. If Health() starts
	// copying rings again, the gap collapses to zero and this fires.
	healthAllocs := testing.AllocsPerRun(5, func() { _ = pool.Health() })
	fullAllocs := testing.AllocsPerRun(5, func() { _ = pool.ServerStates() })
	if gap := fullAllocs - healthAllocs; gap < numServers {
		t.Fatalf("Health() copied full stderr rings: %.0f allocs/run vs ServerStates %.0f (gap %.0f, want >= %d); Health must skip the ring copy", healthAllocs, fullAllocs, gap, numServers)
	}
}

// TestStderrCapture_LineCap pins the bounded-memory guarantees of the stderr
// ring: multi-line writes become separate entries, individual lines are capped
// at maxStderrLineLen and truncated at a rune boundary with a marker, and the
// ring is bounded at maxStderrLines.
func TestStderrCapture_LineCap(t *testing.T) {
	t.Parallel()

	// 301 lines through the 256-slot ring: the oldest 45 are evicted, so a
	// full-ring snapshot must read line-45 .. line-300 in chronological order.
	const overflowLines = 45
	var overflow strings.Builder
	for i := 0; i < maxStderrLines+overflowLines; i++ {
		fmt.Fprintf(&overflow, "line-%d\n", i)
	}

	tests := []struct {
		name  string
		write string
		check func(t *testing.T, w *stderrCapture)
	}{
		{
			name:  "short line stored intact",
			write: "hello stderr\n",
			check: func(t *testing.T, w *stderrCapture) {
				got := w.snapshot()
				if len(got) != 1 || got[0] != "hello stderr" {
					t.Errorf("snapshot = %q, want [\"hello stderr\"]", got)
				}
			},
		},
		{
			name:  "multi-line write becomes separate entries",
			write: "line-one\nline-two\nline-three",
			check: func(t *testing.T, w *stderrCapture) {
				want := []string{"line-one", "line-two", "line-three"}
				got := w.snapshot()
				if len(got) != len(want) {
					t.Fatalf("snapshot = %q, want %q", got, want)
				}
				for i := range want {
					if got[i] != want[i] {
						t.Errorf("entry %d = %q, want %q", i, got[i], want[i])
					}
				}
			},
		},
		{
			name:  "overlong line truncated with marker",
			write: strings.Repeat("a", maxStderrLineLen*2),
			check: func(t *testing.T, w *stderrCapture) {
				got := w.snapshot()
				if len(got) != 1 {
					t.Fatalf("snapshot = %d entries, want 1", len(got))
				}
				if !strings.HasSuffix(got[0], "…(truncated)") {
					t.Errorf("truncated line missing marker: %q", got[0])
				}
				if len(got[0]) > maxStderrLineLen+len("…(truncated)") {
					t.Errorf("line length %d exceeds cap %d + marker", len(got[0]), maxStderrLineLen)
				}
			},
		},
		{
			name:  "cut lands mid-rune: truncation backs off to rune boundary",
			write: strings.Repeat("日", maxStderrLineLen),
			check: func(t *testing.T, w *stderrCapture) {
				got := w.snapshot()
				if len(got) != 1 {
					t.Fatalf("snapshot = %d entries, want 1", len(got))
				}
				if !utf8.ValidString(got[0]) {
					t.Errorf("truncation split a multi-byte rune: %q", got[0])
				}
				if !strings.HasSuffix(got[0], "…(truncated)") {
					t.Errorf("truncated line missing marker: %q", got[0])
				}
			},
		},
		{
			name:  "ring bounded at maxStderrLines",
			write: strings.Repeat("x\n", maxStderrLines+50),
			check: func(t *testing.T, w *stderrCapture) {
				got := w.snapshot()
				if len(got) != maxStderrLines {
					t.Fatalf("ring len = %d, want %d", len(got), maxStderrLines)
				}
			},
		},
		{
			name:  "full ring snapshot keeps rotation order, oldest first",
			write: overflow.String(),
			check: func(t *testing.T, w *stderrCapture) {
				got := w.snapshot()
				if len(got) != maxStderrLines {
					t.Fatalf("ring len = %d, want %d", len(got), maxStderrLines)
				}
				for i, line := range got {
					if want := fmt.Sprintf("line-%d", overflowLines+i); line != want {
						t.Fatalf("entry %d = %q, want %q (snapshot must read oldest-first across the wrap)", i, line, want)
					}
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			w := &stderrCapture{}
			if _, err := w.Write([]byte(tt.write)); err != nil {
				t.Fatalf("Write: %v", err)
			}
			tt.check(t, w)
		})
	}
}

// TestClient_StderrRotationOrphansPreviousGeneration pins the generation
// isolation of the stderr ring: a restarting stdio generation swaps in a fresh
// capture, so late writes from the previous generation's drain goroutine land
// in an orphaned ring nobody reads and cannot mix into the new generation's
// diagnostics.
func TestClient_StderrRotationOrphansPreviousGeneration(t *testing.T) {
	t.Parallel()

	c := &Client{name: "rotating", transportType: "stdio", stderrCapture: &stderrCapture{}}
	first := c.stderrTail()
	if _, err := first.Write([]byte("gen-1 boot trace\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	second := c.rotateStderrCapture()
	if second == first {
		t.Fatal("rotateStderrCapture returned the same capture; generations would mix")
	}
	if got := c.stderrTail().snapshot(); len(got) != 0 {
		t.Fatalf("fresh generation snapshot = %q, want empty", got)
	}

	// The dying generation's drain goroutine flushes after the swap; those
	// bytes must stay in the orphaned ring.
	if _, err := first.Write([]byte("gen-1 late flush\n")); err != nil {
		t.Fatalf("stale Write: %v", err)
	}
	if _, err := second.Write([]byte("gen-2 ready\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	want := []string{"gen-2 ready"}
	if got := c.stderrTail().snapshot(); len(got) != len(want) || got[0] != want[0] {
		t.Errorf("snapshot = %q, want %q", got, want)
	}
}
