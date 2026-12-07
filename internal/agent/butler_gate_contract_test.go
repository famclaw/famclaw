package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/store"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// Butler gate slice 3 (DEP-174) — the architecture-gate acceptance tests.
//
// These pin, through the REAL Agent.Chat path, the two properties the gate
// requires:
//
//  1. Renaming an external MCP tool WITHOUT changing its schema/results
//     PRESERVES behavior. The per-turn capability manifest (slice 1) must
//     advertise the tool by its CURRENT pool-reported name and never the
//     pre-rename name, and the recovery path must treat the tool opaquely —
//     keyed on "tools offered / tools attempted", never on English intent or
//     a provider/calendar domain.
//
//  2. Recovery semantics: the one-time reconsideration does not force a
//     different data source, does not replay an already-attempted action, and
//     does not discard recorded execution outcomes.
//
// Both are the "fail on the rejected approach, pass on the fix" proof. The
// rejected PR438 approach keying behavior on a calendar-domain classifier and
// a recognized (pre-rename) calendar tool would deliver differently for a
// renamed opaque tool with a calendar-domain fixture; the generic fix does not.
// Calendar-domain request text below is fixture data only — no calendar,
// provider, or domain semantics live in core.
//
// These depend on slice 1's manifest being present; they are independent of
// slice 2's outbound provenance gate (DEP-173), which is complementary.

// TestButlerGate_RenamedMCPPreservesBehavior_RealChat is the REQUIRED rename
// regression. A renamed opaque MCP tool with unchanged schema/results must
// keep working end to end, and behavior must be identical whether the fixture
// request is calendar-domain English or opaque English.
func TestButlerGate_RenamedMCPPreservesBehavior_RealChat(t *testing.T) {
	const oldName = "calendar_events_v1" // pre-rename tool name, must not be advertised
	const newName = "calendar_events_v2" // current pool-reported name (renamed; schema/results unchanged)
	const want = "Two events: Ilya dinner 7pm, gym 6am."
	cases := []struct {
		name    string
		fixture string
	}{
		{name: "calendar_domain_fixture", fixture: "What is on my calendar today?"},
		{name: "opaque_domain_fixture", fixture: "Check my private resource."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := &staleSearchChatter{script: []*llm.Message{
				{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "ren1", Type: "function", Function: llm.ToolCallFunction{Name: newName, Arguments: map[string]any{}}}}},
				{Role: "assistant", Content: want},
			}}
			db, err := store.Open(filepath.Join(t.TempDir(), "gate.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			a := buildStaleSearchAgent(t, db, staleSearchTestCfg(""), model, "gate-conv", false)
			a.builtinTools = nil // only the opaque MCP tool is offered this turn
			pool := mcp.NewPool("", false, false)
			t.Cleanup(pool.StopAll)
			a.pool = pool
			calls := 0
			// The handler is identical for the renamed tool: same schema, same
			// results. The name is opaque and carries no domain semantics.
			server := mcpserver.NewMCPServer("ext-resource", "1")
			server.AddTool(mcpgo.NewTool(newName, mcpgo.WithReadOnlyHintAnnotation(true)), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
				calls++
				return mcpgo.NewToolResultText(`{"events":["Ilya dinner 7pm","gym 6am"]}`), nil
			})
			if err := pool.RegisterInProcessServer("ext-resource", server); err != nil {
				t.Fatal(err)
			}
			got, err := a.Chat(context.Background(), tc.fixture, nil)
			if err != nil {
				t.Fatal(err)
			}
			// Behavior preserved: the renamed tool ran exactly once and its
			// result was delivered verbatim — no suppression, no replay.
			if calls != 1 {
				t.Fatalf("renamed tool invoked %d times, want 1 (no replay)", calls)
			}
			if got.Content != want {
				t.Fatalf("delivered = %q, want %q (result must survive the rename)", got.Content, want)
			}
			// No reconsideration: a tool WAS attempted this turn, so the
			// re-prompt guard stays silent (model: tool call + final only).
			if model.calls != 2 {
				t.Fatalf("model.calls = %d, want 2 (tool call + final; reconsideration must not fire after an attempted tool)", model.calls)
			}
			if len(model.recorded) == 0 {
				t.Fatal("no recorded LLM inputs")
			}
			sys := firstSystemPrompt(model.recorded[0])
			// Slice-1 manifest reflects the RENAME: the current pool-reported
			// name is advertised ...
			if !strings.Contains(sys, newName) {
				t.Errorf("manifest does not advertise the renamed tool %q by its current name:\n%s", newName, sys)
			}
			// ... and the pre-rename name is NOT advertised anywhere.
			if strings.Contains(sys, oldName) {
				t.Errorf("manifest still advertises the pre-rename tool name %q:\n%s", oldName, sys)
			}
			// ... and the closed-world boundary is present and provider-neutral.
			if !strings.Contains(sys, "available this session") {
				t.Errorf("closed-world manifest statement missing:\n%s", sys)
			}
			// Architecture gate: the system prompt must not key this tool to a
			// calendar/provider domain. The only domain text allowed is the
			// fixture the model is expected to act on, which lives in the user
			// message, not the system prompt.
			if strings.Contains(strings.ToLower(sys), "calendar tool") {
				t.Errorf("system prompt encodes calendar/domain semantics for the opaque tool:\n%s", sys)
			}
		})
	}
}

// TestButlerGate_RecoverySemantics_RealChat verifies the three recovery
// properties through the real Agent.Chat path: recovery does not force a
// different data source, does not replay an attempted action, and does not
// discard execution outcomes.
func TestButlerGate_RecoverySemantics_RealChat(t *testing.T) {
	t.Run("recovery_does_not_force_a_different_data_source", func(t *testing.T) {
		var webHits int32
		websrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			atomic.AddInt32(&webHits, 1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"results":[{"title":"x","url":"https://e","content":"y"}]}`)
		}))
		defer websrv.Close()

		mcpReads := 0
		model := &staleSearchChatter{script: []*llm.Message{
			{Role: "assistant", Content: "I cannot access that."}, // zero tools attempted -> reconsideration fires
			// The model picks its OWN resource (an opaque MCP read), not a
			// provider the core dictates.
			{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "rr", Type: "function", Function: llm.ToolCallFunction{Name: "read_records", Arguments: map[string]any{}}}}},
			{Role: "assistant", Content: "Verified private resource."},
		}}
		db, err := store.Open(filepath.Join(t.TempDir(), "rfsrc.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		a := buildStaleSearchAgent(t, db, staleSearchTestCfg(websrv.URL), model, "rfsrc-conv", true) // web_search offered too
		pool := mcp.NewPool("", false, false)
		t.Cleanup(pool.StopAll)
		a.pool = pool
		server := mcpserver.NewMCPServer("opaque-resource", "1")
		server.AddTool(mcpgo.NewTool("read_records", mcpgo.WithReadOnlyHintAnnotation(true)), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			mcpReads++
			return mcpgo.NewToolResultText(`{"resource":"Verified private resource."}`), nil
		})
		if err := pool.RegisterInProcessServer("opaque-resource", server); err != nil {
			t.Fatal(err)
		}
		got, err := a.Chat(context.Background(), "Check my private resource.", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got.Content != "Verified private resource." {
			t.Fatalf("model-selected resource not preserved: got=%q", got.Content)
		}
		// The core must not force a different data source: web_search was
		// available but was never hit, and the model's chosen opaque read is
		// what delivered.
		if h := atomic.LoadInt32(&webHits); h != 0 {
			t.Errorf("recovery forced a different data source: web endpoint hit %d times, want 0", h)
		}
		if mcpReads != 1 {
			t.Errorf("model-selected opaque resource invoked %d times, want 1", mcpReads)
		}
		// The re-prompt directive (if any) must be provider-neutral: it must
		// not hardcode web_search or any provider into an arbitrary request.
		for _, msgs := range model.recorded {
			if d := findDirective(msgs); d != "" && strings.Contains(strings.ToLower(d), "web_search") {
				t.Errorf("reconsideration directive hardcodes a provider/data source:\n%s", d)
			}
		}
	})

	t.Run("recovery_does_not_replay_an_attempted_action", func(t *testing.T) {
		cases := []struct {
			name    string
			userMsg string
			handler func() (*mcpgo.CallToolResult, error)
		}{
			{name: "completed_write", userMsg: "Record a synthetic change.", handler: func() (*mcpgo.CallToolResult, error) {
				return mcpgo.NewToolResultText(`{"status":"done"}`), nil
			}},
			{name: "failed_tool", userMsg: "Fetch the private record.", handler: func() (*mcpgo.CallToolResult, error) {
				return nil, errors.New("synthetic backend failure")
			}},
			{name: "uncertain_mutation", userMsg: "Apply the pending change.", handler: func() (*mcpgo.CallToolResult, error) {
				return mcpgo.NewToolResultText(`{"status":"pending","note":"confirmation not received"}`), nil
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				model := &staleSearchChatter{script: []*llm.Message{
					{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "act1", Type: "function", Function: llm.ToolCallFunction{Name: "record_change", Arguments: map[string]any{}}}}},
					{Role: "assistant", Content: "I cannot access the confirmation."}, // failure claim AFTER an attempted tool
				}}
				db, err := store.Open(filepath.Join(t.TempDir(), "action.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = db.Close() })
				a := buildStaleSearchAgent(t, db, staleSearchTestCfg("http://127.0.0.1:1"), model, "replay-conv", true)
				pool := mcp.NewPool("", false, false)
				t.Cleanup(pool.StopAll)
				a.pool = pool
				calls := 0
				server := mcpserver.NewMCPServer("opaque-actions", "1")
				server.AddTool(mcpgo.NewTool("record_change", mcpgo.WithReadOnlyHintAnnotation(false)), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
					calls++
					return tc.handler()
				})
				if err := pool.RegisterInProcessServer("opaque-actions", server); err != nil {
					t.Fatal(err)
				}
				if _, err := a.Chat(context.Background(), tc.userMsg, nil); err != nil {
					t.Fatal(err)
				}
				// After ANY attempted tool (success, error, or uncertain
				// mutation) the final answer is delivered as-is: the tool ran
				// exactly once and the model was called exactly twice (tool call
				// + final) — no automatic second pipeline run.
				if calls != 1 || model.calls != 2 {
					t.Fatalf("attempted tool entered automatic recovery: tool=%d model=%d", calls, model.calls)
				}
				// No reconsideration directive was injected after an attempted
				// tool — the guard is keyed on zero attempted tools.
				for i, msgs := range model.recorded {
					if d := findDirective(msgs); d != "" {
						t.Errorf("recorded request %d carries a reconsideration directive after an attempted tool:\n%s", i, d)
					}
				}
			})
		}
	})

	t.Run("recovery_does_not_discard_execution_outcomes", func(t *testing.T) {
		const sentinel = `{"probe":"outcome-7f3a","depth":3}`
		const want = "Probe completed: depth 3."
		model := &staleSearchChatter{script: []*llm.Message{
			{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "out1", Type: "function", Function: llm.ToolCallFunction{Name: "probe", Arguments: map[string]any{"depth": 3}}}}},
			{Role: "assistant", Content: want},
		}}
		db, err := store.Open(filepath.Join(t.TempDir(), "outcome.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		a := buildStaleSearchAgent(t, db, staleSearchTestCfg(""), model, "outcome-conv", false)
		a.builtinTools = nil
		pool := mcp.NewPool("", false, false)
		t.Cleanup(pool.StopAll)
		a.pool = pool
		calls := 0
		server := mcpserver.NewMCPServer("opaque-probe", "1")
		server.AddTool(mcpgo.NewTool("probe", mcpgo.WithReadOnlyHintAnnotation(true)), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			calls++
			return mcpgo.NewToolResultText(sentinel), nil
		})
		if err := pool.RegisterInProcessServer("opaque-probe", server); err != nil {
			t.Fatal(err)
		}
		got, err := a.Chat(context.Background(), "Run the probe at depth 3.", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got.Content != want {
			t.Fatalf("final delivered answer = %q, want %q (execution outcome discarded)", got.Content, want)
		}
		if calls != 1 {
			t.Fatalf("probe invoked %d times, want 1", calls)
		}
		// The recorded execution outcome (the tool result for call out1) must
		// still be present on the wire in a recorded request — recovery did not
		// clear or discard it.
		preserved := false
		for _, msgs := range model.recorded {
			for _, m := range msgs {
				if m.Role == "tool" && m.ToolCallID == "out1" && m.Content == sentinel {
					preserved = true
				}
			}
		}
		if !preserved {
			t.Fatalf("tool result for call out1 was not preserved in any recorded request (execution outcome discarded):\n%#v", model.recorded)
		}
	})
}
