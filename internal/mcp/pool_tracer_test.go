package mcp

import (
	"context"
	"errors"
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
	pool.traceCall("srv", "tool", time.Millisecond, errors.New("boom"))
}
