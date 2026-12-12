package main

import (
	"bytes"
	"context"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/mcp"
)

type fakeProber struct {
	mu      sync.Mutex
	states  []mcp.ServerState
	results []map[string]mcp.Liveness
	calls   int
	onCall  func(call int)
}

func (f *fakeProber) ServerStates() []mcp.ServerState { return f.states }

func (f *fakeProber) HealthCheck(_ context.Context, _ time.Duration) map[string]mcp.Liveness {
	f.mu.Lock()
	f.calls++
	n := f.calls
	f.mu.Unlock()
	if f.onCall != nil {
		f.onCall(n)
	}
	if len(f.results) == 0 {
		return map[string]mcp.Liveness{}
	}
	// Copy: the real Pool.HealthCheck builds a fresh map per call, and the
	// production retry merge mutates the first-pass map in place. Calls
	// beyond the scripted results repeat the last one.
	idx := n - 1
	if idx >= len(f.results) {
		idx = len(f.results) - 1
	}
	src := f.results[idx]
	out := make(map[string]mcp.Liveness, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

func TestCheckMCPResponsivenessDelay(t *testing.T) {
	started := mcp.ServerState{Name: "srv", Transport: "stdio", Status: mcp.StatusStarted, Tools: 3}
	responding := map[string]mcp.Liveness{"srv": {Responding: true, Tools: 3}}
	hung := map[string]mcp.Liveness{"srv": {Responding: false, Tools: 3, Err: "probe timed out after 5s: transport ignored context cancellation"}}
	cancelled := map[string]mcp.Liveness{"srv": {Responding: false, Tools: 3, Err: "probe cancelled: context canceled"}}
	auxStarted := mcp.ServerState{Name: "aux", Transport: "stdio", Status: mcp.StatusStarted, Tools: 2}

	cases := []struct {
		name              string
		states            []mcp.ServerState
		cancelBefore      bool
		cancelDuringFirst bool
		results           []map[string]mcp.Liveness
		wantCalls         int
		wantContains      []string
		wantAbsent        []string
	}{
		{
			name:         "pre-cancelled boot context skips probing",
			states:       []mcp.ServerState{started},
			cancelBefore: true,
			results:      []map[string]mcp.Liveness{responding},
			wantCalls:    0,
			wantContains: []string{"skipping startup responsiveness check"},
			wantAbsent:   []string{"ERROR", "NOT responding"},
		},
		{
			name:       "no started servers means no probing",
			states:     []mcp.ServerState{{Name: "srv", Transport: "stdio", Status: mcp.StatusPending}},
			results:    []map[string]mcp.Liveness{responding},
			wantCalls:  0,
			wantAbsent: []string{"ERROR", "NOT responding", "responding ("},
		},
		{
			name:         "all respond on first pass",
			states:       []mcp.ServerState{started},
			results:      []map[string]mcp.Liveness{responding},
			wantCalls:    1,
			wantContains: []string{"responding (3 tools)"},
			wantAbsent:   []string{"ERROR", "NOT responding"},
		},
		{
			name:         "slow server recovers on retry pass",
			states:       []mcp.ServerState{started},
			results:      []map[string]mcp.Liveness{hung, responding},
			wantCalls:    2,
			wantContains: []string{`server "srv" responding (3 tools)`},
			wantAbsent:   []string{"ERROR", "NOT responding"},
		},
		{
			name:   "retry does not downgrade a first-pass success",
			states: []mcp.ServerState{started, auxStarted},
			results: []map[string]mcp.Liveness{
				{
					"srv": {Responding: true, Tools: 3},
					"aux": {Responding: false, Tools: 2, Err: "probe timed out after 5s: transport ignored context cancellation"},
				},
				{
					"srv": {Responding: false, Tools: 3, Err: "probe timed out after 5s: transport ignored context cancellation"},
					"aux": {Responding: true, Tools: 2},
				},
			},
			wantCalls:    2,
			wantContains: []string{`server "srv" responding (3 tools)`, `server "aux" responding (2 tools)`},
			wantAbsent:   []string{"ERROR", "NOT responding"},
		},
		{
			name:   "server omitted from retry pass keeps its first-pass result",
			states: []mcp.ServerState{started, auxStarted},
			results: []map[string]mcp.Liveness{
				{
					"srv": {Responding: true, Tools: 3},
					"aux": {Responding: false, Tools: 2, Err: "probe timed out after 5s: transport ignored context cancellation"},
				},
				{"aux": {Responding: true, Tools: 2}},
			},
			wantCalls:    2,
			wantContains: []string{`server "srv" responding (3 tools)`, `server "aux" responding (2 tools)`},
			wantAbsent:   []string{"ERROR", "NOT responding"},
		},
		{
			name:      "persistent hang reports ERROR after two passes",
			states:    []mcp.ServerState{started},
			results:   []map[string]mcp.Liveness{hung},
			wantCalls: 2,
			wantContains: []string{
				"ERROR",
				`server "srv" is running but NOT responding`,
				"probe timed out after 5s",
			},
		},
		{
			name:              "shutdown during first pass does not report ERROR",
			states:            []mcp.ServerState{started},
			cancelDuringFirst: true,
			results:           []map[string]mcp.Liveness{cancelled},
			wantCalls:         1,
			wantContains:      []string{"interrupted by shutdown"},
			wantAbsent:        []string{"ERROR", "NOT responding"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureLog(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelBefore {
				cancel()
			}
			f := &fakeProber{states: tc.states, results: tc.results}
			if tc.cancelDuringFirst {
				f.onCall = func(n int) {
					if n == 1 {
						cancel()
					}
				}
			}
			checkMCPResponsivenessDelay(ctx, f, 10*time.Millisecond)
			if f.calls != tc.wantCalls {
				t.Errorf("HealthCheck calls = %d, want %d", f.calls, tc.wantCalls)
			}
			out := buf.String()
			for _, want := range tc.wantContains {
				if !strings.Contains(out, want) {
					t.Errorf("log output missing %q; got: %q", want, out)
				}
			}
			for _, absent := range tc.wantAbsent {
				if strings.Contains(out, absent) {
					t.Errorf("log output unexpectedly contains %q; got: %q", absent, out)
				}
			}
		})
	}
}
