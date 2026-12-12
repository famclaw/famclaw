package mcp

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/config"
)

// waitForLifecycleClear polls the server's lifecycle fence until it is fully
// released (no closing fence, zero counters) or the deadline passes. Terminal
// paths (reload replacement, failed-call detach, StopAll) release the fence
// asynchronously, so tests assert the settled invariant rather than a race.
func waitForLifecycleClear(t *testing.T, p *Pool, name string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		life := p.lifecycle(name)
		life.mu.Lock()
		closing, starts, closes := life.closing != nil, life.starts, life.closes
		life.mu.Unlock()
		if !closing && starts == 0 && closes == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("lifecycle fence not released: closing=%t starts=%d closes=%d", closing, starts, closes)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestPoolConcurrentAccessFindingRegression pins the deadlock and
// double-decrement scenarios reported for PR #431 against the current pool
// implementation. Each case drives one terminal path concurrently and
// requires termination within a deadline plus a fully released lifecycle
// fence; a regression to lock-held waiting or a negative closes counter
// turns one of these cases into a deadline failure instead of a hang.
func TestPoolConcurrentAccessFindingRegression(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			// Finding: UpdateFromConfig waited on lifecycle.closing while
			// holding p.mu and StopAll closed under p.mu, deadlocking every
			// concurrent reader. Disproof: readers stay responsive while a
			// transport Close blocks, and the queued update, call and StopAll
			// all terminate once the Close is released.
			name: "mixed_operations_terminate_without_deadlock",
			run: func(t *testing.T) {
				c := newTestClient(t)
				inner := &blockedCloseClient{MCPClient: c.inner, entered: make(chan struct{}), release: make(chan struct{})}
				c.inner = inner
				p := NewPool("", false, false)
				p.clients["server"] = &managedClient{name: "server", client: c}
				var releaseOnce sync.Once
				t.Cleanup(func() { releaseOnce.Do(func() { close(inner.release) }) })

				stopDone := make(chan struct{})
				go func() { p.StopAll(); close(stopDone) }()
				select {
				case <-inner.entered:
				case <-time.After(2 * time.Second):
					t.Fatal("Close did not start")
				}

				// Deterministic precondition: StopAll replaces the client in
				// place and holds the lifecycle fence until the transport
				// Close returns, so a queued removal cannot complete before
				// release. Assert the fence is held explicitly instead of
				// relying on scheduling, which makes the queued-update check
				// below a deterministic regression guard rather than a timing
				// race.
				life := p.lifecycle("server")
				life.mu.Lock()
				fenced := life.closing != nil
				life.mu.Unlock()
				if !fenced {
					t.Fatal("precondition: lifecycle fence not held during blocked Close")
				}

				for i := 0; i < 5; i++ {
					lookup := make(chan bool, 1)
					go func() { lookup <- p.HasTool("server") }()
					select {
					case <-lookup:
					case <-time.After(time.Second):
						t.Fatal("HasTool blocked while a transport Close was in flight")
					}
				}

				// With the fence verified held above, the update must queue
				// behind it; completing before release would mean the
				// fence-wait regressed into lock-held or skipped waiting.
				updateDone := make(chan struct{})
				go func() { p.UpdateFromConfig(nil, nil); close(updateDone) }()
				select {
				case <-updateDone:
					t.Fatal("update completed before the blocked Close was released")
				case <-time.After(100 * time.Millisecond):
				}

				callDone := make(chan struct{})
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
					defer cancel()
					_, _ = p.CallTool(ctx, "server", nil)
					close(callDone)
				}()

				releaseOnce.Do(func() { close(inner.release) })
				for _, done := range []chan struct{}{callDone, updateDone, stopDone} {
					select {
					case <-done:
					case <-time.After(3 * time.Second):
						t.Fatal("concurrent operation deadlocked")
					}
				}
				waitForLifecycleClear(t, p, "server")
			},
		},
		{
			// Finding: a successful UpdateFromConfig replacement decremented
			// the reserved lifecycle counter twice, driving closes negative so
			// the fence never closed and later replacements hung. Disproof:
			// counters settle at zero and the fence releases after each
			// replacement cycle and after removal.
			name: "counters_clear_after_successful_replacement",
			run: func(t *testing.T) {
				p := NewPool("", false, false)
				p.RegisterFromConfig(map[string]config.MCPServerConfig{
					"server": {Transport: "http", URL: "http://127.0.0.1:1/first"},
				}, nil)
				changed := p.UpdateFromConfig(map[string]config.MCPServerConfig{
					"server": {Transport: "http", URL: "http://127.0.0.1:1/second"},
				}, nil)
				if len(changed) != 1 || changed[0] != "server" {
					t.Fatalf("replacement not reported as changed: %v", changed)
				}
				waitForLifecycleClear(t, p, "server")
				if removed := p.UpdateFromConfig(nil, nil); len(removed) != 0 {
					t.Fatalf("removal reported changes: %v", removed)
				}
				waitForLifecycleClear(t, p, "server")
			},
		},
		{
			// Finding: the same double decrement also applied when a failed
			// call detached its transport. Disproof: the original call error
			// is preserved and the fence settles fully released.
			name: "counters_clear_after_failed_call_detach",
			run: func(t *testing.T) {
				c := newTestClient(t)
				inner := &failingCallAndClose{MCPClient: c.inner}
				c.inner = inner
				p := NewPool("", false, false)
				p.clients["server"] = &managedClient{name: "server", client: c}
				_, err := p.CallTool(context.Background(), "server", nil)
				if err == nil {
					t.Fatal("expected the original call error")
				}
				waitForLifecycleClear(t, p, "server")
			},
		},
		{
			// Disproof for a permanently-fenced pool after shutdown: StopAll
			// releases every fence, so counters never accumulate below zero
			// across the terminal path.
			name: "counters_clear_after_stop_all",
			run: func(t *testing.T) {
				p := NewPool("", false, false)
				p.clients["server"] = &managedClient{name: "server", client: newTestClient(t)}
				p.clients["other"] = &managedClient{name: "other", client: newTestClient(t)}
				p.StopAll()
				waitForLifecycleClear(t, p, "server")
				waitForLifecycleClear(t, p, "other")
			},
		},
	} {
		t.Run(tc.name, tc.run)
	}
}
