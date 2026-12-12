package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	mcpclient "github.com/mark3labs/mcp-go/client"
)

type fakePingClient struct {
	mcpclient.MCPClient
	ping func(ctx context.Context) error
}

func (c *fakePingClient) Ping(ctx context.Context) error { return c.ping(ctx) }

func newProbeClient(t *testing.T, ping func(ctx context.Context) error) *Client {
	t.Helper()
	c := &Client{name: "probe-target", ready: true}
	c.inner = &fakePingClient{ping: ping}
	return c
}

func TestProbeFailureClassification(t *testing.T) {
	blockOnCtx := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	okPing := func(context.Context) error { return nil }
	resetPing := func(context.Context) error { return errors.New("connection reset by peer") }

	tests := []struct {
		name          string
		client        *Client
		parent        context.Context
		timeout       time.Duration
		wantErrSubstr string
		wantForbidden string
		wantRespond   bool
	}{
		{
			name:          "no transport",
			client:        &Client{name: "probe-target"},
			parent:        context.Background(),
			timeout:       time.Second,
			wantErrSubstr: "no transport attached",
			wantRespond:   false,
		},
		{
			name:          "probe deadline",
			client:        newProbeClient(t, blockOnCtx),
			parent:        context.Background(),
			timeout:       100 * time.Millisecond,
			wantErrSubstr: "probe timed out",
			wantForbidden: "probe cancelled",
			wantRespond:   false,
		},
		{
			name:          "parent cancelled",
			client:        newProbeClient(t, blockOnCtx),
			parent:        func() context.Context { ctx, cancel := context.WithCancel(context.Background()); cancel(); return ctx }(),
			timeout:       time.Second,
			wantErrSubstr: "probe cancelled",
			wantForbidden: "probe timed out",
			wantRespond:   false,
		},
		{
			name:          "ping error",
			client:        newProbeClient(t, resetPing),
			parent:        context.Background(),
			timeout:       time.Second,
			wantErrSubstr: "connection reset by peer",
			wantForbidden: "probe timed out",
			wantRespond:   false,
		},
		{
			name:        "responding",
			client:      newProbeClient(t, okPing),
			parent:      context.Background(),
			timeout:     time.Second,
			wantRespond: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.client.Probe(tc.parent, tc.timeout)
			if got.Responding != tc.wantRespond {
				t.Fatalf("Responding = %v, want %v (err %q)", got.Responding, tc.wantRespond, got.Err)
			}
			if tc.wantErrSubstr != "" && !strings.Contains(got.Err, tc.wantErrSubstr) {
				t.Errorf("Err = %q, want it to contain %q", got.Err, tc.wantErrSubstr)
			}
			if tc.wantForbidden != "" && strings.Contains(got.Err, tc.wantForbidden) {
				t.Errorf("Err = %q, must not contain %q", got.Err, tc.wantForbidden)
			}
			if tc.wantRespond && got.Err != "" {
				t.Errorf("Err = %q, want empty on success", got.Err)
			}
		})
	}
}

func TestHealthCheckProbesConcurrently(t *testing.T) {
	const servers = 4
	var arrived sync.WaitGroup
	arrived.Add(servers)
	barrier := make(chan struct{})
	go func() {
		arrived.Wait()
		close(barrier)
	}()

	pool := &Pool{clients: make(map[string]*managedClient, servers)}
	for i := range servers {
		name := fmt.Sprintf("srv-%d", i)
		c := &Client{name: name, ready: true}
		c.inner = &fakePingClient{ping: func(ctx context.Context) error {
			arrived.Done()
			select {
			case <-barrier:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}}
		pool.clients[name] = &managedClient{name: name, client: c}
	}

	got := pool.HealthCheck(context.Background(), 500*time.Millisecond)
	if len(got) != servers {
		t.Fatalf("HealthCheck returned %d results, want %d", len(got), servers)
	}
	for name, l := range got {
		if !l.Responding {
			t.Errorf("%s: Responding = false (%q); probes must overlap so all arrive before any times out", name, l.Err)
		}
	}
}

func TestHealthCheckHungProbeReturnsPromptly(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	pool := &Pool{clients: map[string]*managedClient{
		"hung": {name: "hung", client: &Client{name: "hung", ready: true,
			inner: &fakePingClient{ping: func(context.Context) error {
				<-release
				return errors.New("released")
			}}},
		}}}

	start := time.Now()
	got := pool.HealthCheck(context.Background(), 100*time.Millisecond)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("HealthCheck took %s; hung probe not bounded by overall deadline", elapsed)
	}
	l, ok := got["hung"]
	if !ok {
		t.Fatal("HealthCheck returned no result for hung server")
	}
	if l.Responding {
		t.Error("Responding = true for hung probe")
	}
	if !strings.Contains(l.Err, "timed out") {
		t.Errorf("Err = %q, want it to contain %q", l.Err, "timed out")
	}
}

func TestHealthCheckNonPositiveTimeoutUsesDefault(t *testing.T) {
	pool := &Pool{clients: map[string]*managedClient{
		"slow": {name: "slow", client: &Client{name: "slow", ready: true,
			inner: &fakePingClient{ping: func(ctx context.Context) error {
				select {
				case <-time.After(200 * time.Millisecond):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}},
		}}}

	got := pool.HealthCheck(context.Background(), 0)
	l, ok := got["slow"]
	if !ok {
		t.Fatal("HealthCheck returned no result for slow server")
	}
	if !l.Responding {
		t.Errorf("Responding = false with timeout 0 (%q); a non-positive timeout must use the 5s default, not collapse the wall-clock cap to ~50ms", l.Err)
	}
}

func TestHealthCheckCancelledParentReturnsPromptly(t *testing.T) {
	const servers = 4
	pool := &Pool{clients: make(map[string]*managedClient, servers)}
	for i := range servers {
		name := fmt.Sprintf("srv-%d", i)
		c := &Client{name: name, ready: true}
		c.inner = &fakePingClient{ping: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}}
		pool.clients[name] = &managedClient{name: name, client: c}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan map[string]Liveness, 1)
	go func() { done <- pool.HealthCheck(ctx, 30*time.Second) }()
	select {
	case got := <-done:
		if len(got) != servers {
			t.Fatalf("HealthCheck returned %d results, want %d", len(got), servers)
		}
		for name, l := range got {
			if l.Responding {
				t.Errorf("%s: Responding = true on cancelled probe", name)
			}
			if !strings.Contains(l.Err, "probe cancelled") {
				t.Errorf("%s: Err = %q, want it to contain %q", name, l.Err, "probe cancelled")
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatal("HealthCheck did not return after parent cancellation")
	}
}
