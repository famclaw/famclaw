package agent

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/receipt"
	"github.com/famclaw/famclaw/internal/store"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// TestFailedToolUnverifiedGate_RealChat is the real Agent.Chat regression for
// the Dec 8 answer-reliability incident: a read-only tool call fails (or its
// outcome is unverified) and the model still stops with a definitive factual
// answer. The composed answer must surface the unverified stance instead of a
// bare confident negation: the per-tool outcome warning leads, the language-
// neutral provenance disclosure sits immediately above the model's text, and
// nothing re-executes the failed call or runs a second pipeline.
//
// Table-driven and provider-neutral: the tool is an opaque MCP identity with
// no calendar, provider, or domain semantics in core; the renamed-tool case
// proves the gate keys on recorded success flags, not tool names. The success
// case proves a working tool still delivers its answer unchanged.
func TestFailedToolUnverifiedGate_RealChat(t *testing.T) {
	const failedAnswer = "There are no records."
	const successAnswer = "Found two records."
	cases := []struct {
		name     string
		toolName string
		mode     string // "fail" | "success"
		userMsg  string
		want     string
	}{
		{
			name:     "failed_readonly_tool_softens_definitive_answer",
			toolName: "record_lookup",
			mode:     "fail",
			userMsg:  "Check my records.",
			want: fmt.Sprintf("%q (marked read-only) reported a failure; its effects are not verified.\n\n%s\n\n%s",
				"record_lookup", receipt.UnverifiedResultNote, failedAnswer),
		},
		{
			name:     "renamed_failed_tool_behaves_identically",
			toolName: "record_lookup_v2",
			mode:     "fail",
			userMsg:  "Check my records.",
			want: fmt.Sprintf("%q (marked read-only) reported a failure; its effects are not verified.\n\n%s\n\n%s",
				"record_lookup_v2", receipt.UnverifiedResultNote, failedAnswer),
		},
		{
			name:     "successful_tool_answer_flows_unchanged",
			toolName: "record_lookup",
			mode:     "success",
			userMsg:  "Check my records.",
			want:     successAnswer,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			final := failedAnswer
			if tc.mode == "success" {
				final = successAnswer
			}
			model := &staleSearchChatter{script: []*llm.Message{
				{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "lk1", Type: "function", Function: llm.ToolCallFunction{Name: tc.toolName, Arguments: map[string]any{}}}}},
				{Role: "assistant", Content: final},
			}}
			db, err := store.Open(filepath.Join(t.TempDir(), "failgate.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			a := buildStaleSearchAgent(t, db, staleSearchTestCfg(""), model, "failgate-conv", false)
			a.builtinTools = nil // only the opaque MCP tool is offered this turn
			pool := mcp.NewPool("", false, false)
			t.Cleanup(pool.StopAll)
			a.pool = pool
			calls := 0
			server := mcpserver.NewMCPServer("opaque-lookup", "1")
			server.AddTool(mcpgo.NewTool(tc.toolName, mcpgo.WithReadOnlyHintAnnotation(true)), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
				calls++
				if tc.mode == "fail" {
					return mcpgo.NewToolResultError("synthetic lookup failure"), nil
				}
				return mcpgo.NewToolResultText(`{"records":["a","b"]}`), nil
			})
			if err := pool.RegisterInProcessServer("opaque-lookup", server); err != nil {
				t.Fatal(err)
			}

			got, err := a.Chat(context.Background(), tc.userMsg, nil)
			if err != nil {
				t.Fatal(err)
			}
			// No replay: the call ran exactly once; no automatic second
			// pipeline run: the model was called exactly twice (tool call +
			// final). Holds for both the failed and the successful tool.
			if calls != 1 || model.calls != 2 {
				t.Fatalf("tool=%d model=%d, want 1/2 (attempted tool must not enter recovery)", calls, model.calls)
			}
			// No reconsideration directive after an attempted tool — the
			// guard stays keyed on zero attempted tools.
			for i, msgs := range model.recorded {
				if d := findDirective(msgs); d != "" {
					t.Errorf("recorded request %d carries a reconsideration directive after an attempted tool:\n%s", i, d)
				}
			}
			if got.PolicyAction != "allow" {
				t.Fatalf("policy action = %q, want allow (output gate preserved, not bypassed)", got.PolicyAction)
			}
			if got.Content != tc.want {
				t.Fatalf("delivered = %q, want %q", got.Content, tc.want)
			}
			if tc.mode == "fail" {
				// The confident negation must not pass through bare, and the
				// untrusted error payload must not leak into the delivery.
				if got.Content == final {
					t.Fatalf("definitive answer delivered without the unverified stance")
				}
				if len(got.Content) <= len(final) {
					t.Fatalf("delivered content shorter than the model answer: %q", got.Content)
				}
				if strings.Contains(got.Content, "synthetic lookup failure") {
					t.Errorf("untrusted tool error payload leaked into the delivery: %q", got.Content)
				}
			}
		})
	}
}
