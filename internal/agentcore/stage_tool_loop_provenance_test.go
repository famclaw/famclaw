package agentcore

import (
	"context"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/receipt"
)

// TestStageToolLoop_InventedToolClaimGated pins the outbound provenance gate
// (DEP-145 b): a model that invents a tool name the closed-world manifest does
// not offer gets no execution for it, and when it stops with a result-bearing
// answer that answer is flagged as unverified. The gate inspects receipts only
// (success flags), never tool names or answer text, so it behaves identically
// in every language and is unaffected by renaming an offered tool.
func TestStageToolLoop_InventedToolClaimGated(t *testing.T) {
	cases := []struct {
		name            string
		requestedName   string // empty = the offered tool itself
		finalAnswer     string
		wantExecutions  int
		wantDisposition ToolDisposition
		wantOutcome     ExecutionOutcome
		wantOutput      string
	}{
		{
			name:            "invented bare tool name is not executed; English claim is gated",
			requestedName:   "book_flight",
			finalAnswer:     "Done! The flight is booked.",
			wantExecutions:  0,
			wantDisposition: DispositionDenied,
			wantOutcome:     OutcomeUnknown,
			wantOutput: "A tool call was denied and was not run.\n\n" +
				receipt.UnverifiedResultNote + "\n\n" +
				"Done! The flight is booked.",
		},
		{
			name:            "invented namespaced tool name is not executed; non-English claim is gated too",
			requestedName:   "mcp__invented__book_flight",
			finalAnswer:     "Reise gebucht. Fertig.",
			wantExecutions:  0,
			wantDisposition: DispositionDenied,
			wantOutcome:     OutcomeUnknown,
			wantOutput: "A tool call was denied and was not run.\n\n" +
				receipt.UnverifiedResultNote + "\n\n" +
				"Reise gebucht. Fertig.",
		},
		{
			name:            "offered tool that succeeds grounds the claim; no gate",
			requestedName:   "",
			finalAnswer:     "All set.",
			wantExecutions:  1,
			wantDisposition: DispositionAttempted,
			wantOutcome:     OutcomeSuccess,
			wantOutput:      "All set.",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool, tool, executions := receiptMCPFixture(t, "real_query", true)

			requested := tc.requestedName
			if requested == "" {
				requested = tool.Name
			}

			turn := &Turn{
				User:  &config.UserConfig{Name: "tester", Role: "child"},
				Tools: []Tool{tool},
			}
			turn.SetMeta("pending_tool_calls", []llm.ToolCall{{
				ID:       "call1",
				Function: llm.ToolCallFunction{Name: requested, Arguments: map[string]any{}},
			}})
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "hello"}})

			deps := ToolLoopDeps{
				MaxIterations: 1,
				Pool:          pool,
				ClientFactory: func(*Turn) llm.Chatter {
					return &mockChatter{responses: []llm.Message{{Content: tc.finalAnswer}}}
				},
			}
			if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
				t.Fatal(err)
			}

			if *executions != tc.wantExecutions {
				t.Errorf("executions = %d, want %d (invented tool must not run)", *executions, tc.wantExecutions)
			}
			if len(turn.ToolCalls) != 1 {
				t.Fatalf("ToolCalls len = %d, want 1", len(turn.ToolCalls))
			}
			tr := turn.ToolCalls[0]
			if tr.Disposition != tc.wantDisposition {
				t.Errorf("disposition = %v, want %v", tr.Disposition, tc.wantDisposition)
			}
			if tr.Outcome != tc.wantOutcome {
				t.Errorf("outcome = %v, want %v", tr.Outcome, tc.wantOutcome)
			}
			if tr.ToolName != requested {
				t.Errorf("recorded tool name = %q, want %q", tr.ToolName, requested)
			}
			if turn.Output != tc.wantOutput {
				t.Errorf("output = %q, want %q", turn.Output, tc.wantOutput)
			}
		})
	}
}
