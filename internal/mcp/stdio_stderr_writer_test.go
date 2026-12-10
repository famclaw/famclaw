package mcp

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"
)

// TestStdioOptionPrecedence_StderrWriterAppliesWithCommandFunc pins the contract
// that WithCommandStderrWriter mirrors the child's stderr on BOTH mcp-go exec
// paths: the default spawn path and a custom WithCommandFunc factory (which is
// how famclaw routes sandboxed MCP servers through the launcher). The
// reviewer's "Capture May Not Apply" finding assumed the cmdFunc path bypasses
// the configured stderr writer; it does not — spawnCommand builds the
// *exec.Cmd from cmdFunc and then, regardless of which factory produced it,
// pipes stderr when cmd.Stderr is nil and runs
// drainStderrIntoRing(ring, stderr, c.stderrWriter, ...) on both paths.
func TestStdioOptionPrecedence_StderrWriterAppliesWithCommandFunc(t *testing.T) {
	t.Parallel()

	const marker = "child stderr diagnostic: capture contract"

	tests := []struct {
		name    string
		cmdFunc bool
	}{
		{name: "default exec path", cmdFunc: false},
		{name: "custom command func path (sandbox launcher pattern)", cmdFunc: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// sleep 5 keeps the child's stdout open so Start does not race
			// the transport-closed path before the stderr contract is checked.
			// Exec an inline `sh -c` child rather than a freshly written
			// script file: under parallel load the kernel can still hold a
			// write reference on a just-written file and fork/exec fails
			// with ETXTBSY ("text file busy"). The child contract under test
			// is only "a separate process writing to stderr", which sh -c
			// provides without any filesystem dependency.
			const child = "echo '" + marker + "' >&2; sleep 5"

			capture := stderrWriterForServer("cmdfunc-capture-test")

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)

			opts := []transport.StdioOption{
				transport.WithCommandStderrWriter(capture),
			}
			if tt.cmdFunc {
				opts = append(opts, transport.WithCommandFunc(func(ctx context.Context, command string, env []string, args []string) (*exec.Cmd, error) {
					// Mirror famclaw's sandbox launcher factory: build the
					// exec.Cmd, set ONLY Env, and leave Stderr nil so the
					// transport's stderr drain owns the pipe.
					cmd := exec.CommandContext(ctx, command, args...)
					cmd.Env = env
					return cmd, nil
				}))
			}

			st := transport.NewStdioWithOptions("/bin/sh", []string{"HOME=" + t.TempDir()}, []string{"-c", child}, opts...)

			// Cleanups run LIFO: cancel first (kills the sleeping child via
			// exec.CommandContext), then Close returns promptly.
			t.Cleanup(func() { _ = st.Close() })
			t.Cleanup(cancel)

			if err := st.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}

			if !waitForStderr(t, capture, marker, 2*time.Second) {
				t.Fatalf("stderr writer never received %q; captured=%q", marker, capture.snapshot())
			}
		})
	}
}

// waitForStderr polls the capture until a line containing want appears or the
// timeout elapses. The mirror goroutine is asynchronous by design (a blocked
// writer must not stall the pipe drain), so a single read would be racy.
func waitForStderr(t *testing.T, w *stderrCapture, want string, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, line := range w.snapshot() {
			if strings.Contains(line, want) {
				return true
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}
