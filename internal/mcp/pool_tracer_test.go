package mcp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/config"
)

// recordingTracer is a test double for CallTracer.
type recordingTracer struct {
	mu    sync.Mutex
	calls []tracedCall
}

type tracedCall struct {
	server   string
	tool     string
	duration time.Duration
	err      error
}

func (t *recordingTracer) RecordMCPCall(server, tool string, duration time.Duration, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls = append(t.calls, tracedCall{server, tool, duration, err})
}

func (t *recordingTracer) snapshot() []tracedCall {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]tracedCall, len(t.calls))
	copy(out, t.calls)
	return out
}

// TestPoolCallTool_TracesSuccess verifies a successful pool call reaches
// the installed tracer with the server name, tool name and no error.
func TestPoolCallTool_TracesSuccess(t *testing.T) {
	pool := NewPool("", false, false)
	c := newTestClient(t)
	pool.mu.Lock()
	pool.clients["echo"] = &managedClient{name: "mock", client: c}
	pool.mu.Unlock()

	tr := &recordingTracer{}
	pool.SetCallTracer(tr)

	result, err := pool.CallTool(context.Background(), "echo", map[string]any{"text": "hi"})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if result == nil {
		t.Fatal("CallTool returned nil result")
	}
	calls := tr.snapshot()
	if len(calls) != 1 {
		t.Fatalf("tracer recorded %d calls, want 1", len(calls))
	}
	if calls[0].server != "mock" || calls[0].tool != "echo" || calls[0].err != nil {
		t.Errorf("traced call = %+v, want {mock echo <nil>}", calls[0])
	}
	if calls[0].duration < 0 {
		t.Errorf("duration = %v, want >= 0", calls[0].duration)
	}
}

// TestPoolCallTool_TracesStartFailure verifies that a server whose lazy
// start fails is traced too — start failures are the most common way an
// MCP server becomes unusable and must not be invisible to diagnostics.
func TestPoolCallTool_TracesStartFailure(t *testing.T) {
	pool := NewPool("", false, false)
	// A stdio client pointing at a binary that cannot exist: start fails.
	c := NewTransportClient("broken", config.MCPServerConfig{Transport: "stdio", Command: "/nonexistent-famclaw-test-binary"}, "", false, false)
	pool.mu.Lock()
	pool.clients["broken-tool"] = &managedClient{name: "broken", client: c}
	pool.mu.Unlock()

	tr := &recordingTracer{}
	pool.SetCallTracer(tr)

	_, err := pool.CallTool(context.Background(), "broken-tool", nil)
	if err == nil {
		t.Fatal("CallTool on broken server succeeded, want error")
	}
	calls := tr.snapshot()
	if len(calls) != 1 {
		t.Fatalf("tracer recorded %d calls, want 1", len(calls))
	}
	if calls[0].err == nil {
		t.Error("start failure not traced (err = nil)")
	}
	if calls[0].server != "broken" || calls[0].tool != "broken-tool" {
		t.Errorf("traced call = %+v, want server=broken tool=broken-tool", calls[0])
	}
}

// TestPool_TraceCall_NoTracerIsNoop pins that tracing is optional: with no
// tracer installed (the default) the call path must work unchanged.
func TestPool_TraceCall_NoTracerIsNoop(t *testing.T) {
	pool := NewPool("", false, false)
	c := newTestClient(t)
	pool.mu.Lock()
	pool.clients["echo"] = &managedClient{name: "mock", client: c}
	pool.mu.Unlock()

	if _, err := pool.CallTool(context.Background(), "echo", map[string]any{"text": "hi"}); err != nil {
		t.Fatalf("CallTool without tracer: %v", err)
	}
}

// TestPool_SetCallTracer_NilSafe covers SetCallTracer(nil): tracing turns
// off without panicking on later calls.
func TestPool_SetCallTracer_NilSafe(t *testing.T) {
	pool := NewPool("", false, false)
	pool.SetCallTracer(nil)
	pool.traceCall(context.Background(), "srv", "tool", time.Millisecond, errors.New("boom"))
}

// TestPoolCallTool_CallerCancellationNotTraced pins the failure-attribution
// contract: when the CALLER's context is cancelled or its deadline expires
// mid-call (turn abort, client disconnect, per-turn deadline), the outcome is
// a caller-side abort, not an MCP-server failure. Such outcomes must not
// reach the tracer, or a perfectly healthy server would accumulate lifetime
// Failures/ConsecutiveFailures and show a false "N in a row" degradation
// badge. Errors from the server itself under a live caller context are still
// traced (see TestPoolCallTool_TracesStartFailure).
func TestPoolCallTool_CallerCancellationNotTraced(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration // >0 = per-turn deadline; 0 = explicit cancel after the call enters
	}{
		{name: "turn aborted with context.Canceled", timeout: 0},
		{name: "per-turn deadline context.DeadlineExceeded", timeout: time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, entered := newBlockingSSEServer(t)
			t.Cleanup(srv.Close)

			pool := NewPool("", false, false)
			c := NewTransportClient("mock", config.MCPServerConfig{Transport: "sse", URL: srv.URL + "/sse"}, "", false, false)
			pool.mu.Lock()
			pool.clients["echo"] = &managedClient{name: "mock", client: c}
			pool.mu.Unlock()

			tr := &recordingTracer{}
			pool.SetCallTracer(tr)

			var ctx context.Context
			var cancel context.CancelFunc
			if tc.timeout > 0 {
				ctx, cancel = context.WithTimeout(context.Background(), tc.timeout)
			} else {
				ctx, cancel = context.WithCancel(context.Background())
			}
			defer cancel()

			done := make(chan error, 1)
			go func() {
				_, err := pool.CallTool(ctx, "echo", nil)
				done <- err
			}()

			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("tool call did not enter the server handler before the caller context ended")
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for the tool call to enter the server handler")
			}
			if tc.timeout == 0 {
				cancel()
			}

			select {
			case err := <-done:
				if err == nil {
					t.Fatal("CallTool succeeded despite caller-side cancellation")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("CallTool did not return after caller-side cancellation")
			}

			if calls := tr.snapshot(); len(calls) != 0 {
				t.Fatalf("tracer recorded %d call(s) for a caller-side cancellation, want 0: %+v", len(calls), calls)
			}
		})
	}
}

// TestPool_TraceCall_Classification is the table-driven unit-level companion:
// traceCall must forward genuine server failures and successes to the tracer,
// but skip outcomes caused by the caller's own cancelled/expired context.
func TestPool_TraceCall_Classification(t *testing.T) {
	cancelled := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	expired := func() context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), 0)
		defer cancel()
		return ctx
	}
	tests := []struct {
		name     string
		ctx      context.Context
		err      error
		wantSkip bool
	}{
		{name: "success is traced", ctx: context.Background(), err: nil},
		{name: "server error under live caller ctx is traced", ctx: context.Background(), err: errors.New("boom")},
		{name: "caller-cancelled ctx with Canceled error is skipped", ctx: cancelled(), err: fmt.Errorf("calling tool: %w", context.Canceled), wantSkip: true},
		{name: "expired caller ctx with DeadlineExceeded error is skipped", ctx: expired(), err: fmt.Errorf("calling tool: %w", context.DeadlineExceeded), wantSkip: true},
		{name: "server-side DeadlineExceeded under live ctx is traced", ctx: context.Background(), err: context.DeadlineExceeded},
		{name: "non-context error under cancelled ctx is traced", ctx: cancelled(), err: errors.New("server exploded")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pool := NewPool("", false, false)
			tr := &recordingTracer{}
			pool.SetCallTracer(tr)
			pool.traceCall(tc.ctx, "srv", "tool", time.Millisecond, tc.err)
			calls := tr.snapshot()
			if tc.wantSkip {
				if len(calls) != 0 {
					t.Fatalf("tracer recorded %d call(s), want 0 for caller-side cancellation", len(calls))
				}
				return
			}
			if len(calls) != 1 {
				t.Fatalf("tracer recorded %d call(s), want 1", len(calls))
			}
		})
	}
}
