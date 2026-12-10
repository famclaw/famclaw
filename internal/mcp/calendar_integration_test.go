package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"

	"github.com/famclaw/famclaw/internal/config"
)

// TestCalendarMCPConnector_ListCalendarsAndEvents mounts a fake calendar MCP
// server (modeling the depohmel/google-calendar-mcp fork configured with a
// service account) and verifies the famclaw connector can call
// list_calendars and list_events through Pool.CallTool. This is an
// integration test: it exercises the real in-process transport path
// (RegisterInProcessServer → initialize handshake → tools/list → CallTool)
// rather than the agent pipeline, so it stays green without a live
// Google service account while still pinning the connector contract.
//
// The calendar integration is an EXTERNAL MCP server (see AGENTS.md
// "Architecture boundary"). Core never encodes calendar semantics; the tool
// names here are opaque fixtures that happen to be calendar-shaped, mirroring
// how the real calendar MCP would be discovered and called.
func TestCalendarMCPConnector_ListCalendarsAndEvents(t *testing.T) {
	t.Parallel()

	var listCalendarsCalls int32
	var listEventsCalls int32
	var listEventsArgCalendarID string

	srv := mcpserver.NewMCPServer("google-calendar-mcp", "2.0.0",
		mcpserver.WithToolCapabilities(true),
	)

	srv.AddTool(mcpgo.NewTool("list_calendars"),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			atomic.AddInt32(&listCalendarsCalls, 1)
			return mcpgo.NewToolResultText(`{"calendars":[{"id":"primary","summary":"Primary"},{"id":"family-shared-1234@gmail.com","summary":"Family Shared"}]}`), nil
		})

	srv.AddTool(mcpgo.NewTool("list_events",
		mcpgo.WithString("calendarId", mcpgo.Description("Calendar ID; omit to use the configured default")),
		mcpgo.WithString("timeMin", mcpgo.Description("Lower bound (RFC3339)")),
		mcpgo.WithString("timeMax", mcpgo.Description("Upper bound (RFC3339)")),
	), func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		atomic.AddInt32(&listEventsCalls, 1)
		listEventsArgCalendarID = req.GetString("calendarId", "")
		return mcpgo.NewToolResultText(`{"events":[{"id":"evt-1","summary":"Dentist","start":"2026-12-15T09:00:00Z"}]}`), nil
	})

	pool := NewPool("", false, false)
	t.Cleanup(pool.StopAll)
	if err := pool.RegisterInProcessServer("google-calendar", srv); err != nil {
		t.Fatalf("RegisterInProcessServer: %v", err)
	}
	if !pool.HasTool("list_calendars") || !pool.HasTool("list_events") {
		t.Fatalf("calendar tools not registered: %v", pool.ListTools())
	}

	// list_calendars
	res, err := pool.CallTool(context.Background(), "list_calendars", nil)
	if err != nil {
		t.Fatalf("list_calendars: %v", err)
	}
	if res == nil || res.IsError {
		t.Fatalf("list_calendars result not successful")
	}
	if atomic.LoadInt32(&listCalendarsCalls) != 1 {
		t.Fatalf("list_calendars call count = %d, want 1", listCalendarsCalls)
	}

	// list_events with an explicit calendar ID (the configured service-account
	// shared calendar). A real deployment points the MCP at this ID via
	// calendarId or relies on GOOGLE_CALENDAR_MCP_DEFAULT_CALENDAR_ID.
	res2, err := pool.CallTool(context.Background(), "list_events", map[string]any{
		"calendarId": "family-shared-1234@gmail.com",
		"timeMin":    "2026-12-01T00:00:00Z",
		"timeMax":    "2026-12-31T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("list_events: %v", err)
	}
	if res2.IsError {
		t.Fatalf("list_events result not successful")
	}
	if listEventsArgCalendarID != "family-shared-1234@gmail.com" {
		t.Fatalf("list_events calendarId = %q, want the configured shared calendar", listEventsArgCalendarID)
	}
	if atomic.LoadInt32(&listEventsCalls) != 1 {
		t.Fatalf("list_events call count = %d, want 1", listEventsCalls)
	}

	// Validate the event content is well-formed so the connector path is
	// pinned end-to-end, not just the call routing.
	var wrap struct {
		Events []struct {
			ID      string `json:"id"`
			Summary string `json:"summary"`
			Start   string `json:"start"`
		} `json:"events"`
	}
	tc, ok := res2.Content[0].(mcpgo.TextContent)
	if !ok {
		t.Fatalf("list_events content type = %T, want TextContent", res2.Content[0])
	}
	if err := json.Unmarshal([]byte(tc.Text), &wrap); err != nil {
		t.Fatalf("list_events payload not JSON: %v\nbody: %s", err, tc.Text)
	}
	if len(wrap.Events) != 1 || wrap.Events[0].Summary != "Dentist" {
		t.Fatalf("list_events events = %+v, want one Dentist event", wrap.Events)
	}
}

// TestCalendarMCPConnector_OmittedCalendarIdUsesDefault models the PR #219
// opt-in behavior: when calendarId is omitted, the calendar MCP server
// resolves it to its configured default (the service-account shared calendar).
// The family connector must let the omission reach the server unchanged so the
// server-side default applies — core stays out of the routing.
func TestCalendarMCPConnector_OmittedCalendarIdUsesDefault(t *testing.T) {
	t.Parallel()

	var gotCalendarID string
	var omitted int32

	srv := mcpserver.NewMCPServer("google-calendar-mcp", "2.0.0",
		mcpserver.WithToolCapabilities(true),
	)
	srv.AddTool(mcpgo.NewTool("list_events",
		mcpgo.WithString("calendarId", mcpgo.Description("Omit to use the server default")),
	), func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		if cal := req.GetString("calendarId", ""); cal == "" {
			atomic.AddInt32(&omitted, 1)
		} else {
			gotCalendarID = cal
		}
		return mcpgo.NewToolResultText(`{"events":[]}`), nil
	})

	pool := NewPool("", false, false)
	t.Cleanup(pool.StopAll)
	if err := pool.RegisterInProcessServer("google-calendar", srv); err != nil {
		t.Fatal(err)
	}

	// Omit calendarId entirely.
	if _, err := pool.CallTool(context.Background(), "list_events", map[string]any{}); err != nil {
		t.Fatalf("list_events: %v", err)
	}
	if atomic.LoadInt32(&omitted) != 1 {
		t.Fatalf("calendarId was forwarded as %q; expected omission to reach the server", gotCalendarID)
	}
}

// TestCalendarMCPConnector_StderrCapturedOnStartupFailure verifies that when a
// stdio calendar MCP child exits before the initialize handshake (the
// "transport closed during initialize" failure from the Dec-2026 incident),
// the child's stderr is captured and surfaced via Pool.Health so operators can
// diagnose the crash instead of seeing only "MCP initialize". This pins the
// stdout-transport fix in client.go (stderr forwarding).
func TestCalendarMCPConnector_StderrCapturedOnStartupFailure(t *testing.T) {
	t.Parallel()

	// A real (failing) stdio child: writes a diagnostic to stderr and exits
	// non-zero immediately, exactly like the real calendar MCP did when its
	// service account was misconfigured. We use a shell one-liner so there is
	// no separate binary to build.
	script := "#!/bin/sh\n" +
		`echo 'calendar MCP child crashed before initialize: missing GOOGLE_SERVICE_ACCOUNT_KEY' >&2` + "\n" +
		"exit 1\n"
	scriptPath := filepath.Join(t.TempDir(), "failing-calendar.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write failing child script: %v", err)
	}

	pool := NewPool("", false, false)
	pool.RegisterFromConfig(map[string]config.MCPServerConfig{
		"google-calendar": {Transport: "stdio", Command: scriptPath},
	}, nil)
	t.Cleanup(pool.StopAll)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool.StartAll(ctx) // failure is non-fatal; recorded in server state

	states := pool.Health()
	if len(states) == 0 {
		t.Fatalf("no server states reported for google-calendar")
	}
	var found *ServerState
	for i := range states {
		if states[i].Name == "google-calendar" {
			found = &states[i]
		}
	}
	if found == nil {
		t.Fatalf("server google-calendar missing from health states: %+v", states)
	}
	if found.Status != "failed" {
		t.Fatalf("server status = %q, want %q", found.Status, "failed")
	}
	joined := strings.TrimSpace(fmt.Sprint(found.Stderr))
	want := "calendar MCP child crashed before initialize: missing GOOGLE_SERVICE_ACCOUNT_KEY"
	if !strings.Contains(joined, want) {
		t.Fatalf("stderr tail = %q, want it to contain %q", joined, want)
	}
}

// keep exec import used for potential future direct-subprocess assertions.
var _ = exec.Command
