package agentcore

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/receipt"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpgoserver "github.com/mark3labs/mcp-go/server"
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

// TestStageToolLoop_AttemptedFailureClaimUnverified pins the outbound
// provenance gate on the attempted-but-failed shape: a read-only tool was
// actually invoked and failed (or its outcome is uncertain), yet the model
// stopped with a definitive result-bearing answer. The composed answer must
// lead with the per-tool outcome warning, then the unverified disclosure
// immediately above the model's text — a confident negation never passes
// through bare. The success control proves a working tool still flows
// unchanged, and the renamed-tool case proves the gate keys on success
// flags, not tool names (provider-neutral).
func TestStageToolLoop_AttemptedFailureClaimUnverified(t *testing.T) {
	const answer = "There are no records."
	cases := []struct {
		name     string
		toolName string
		mode     string // "fail" | "uncertain" | "success"
	}{
		{name: "failed_readonly_tool_softens_definitive_answer", toolName: "record_lookup", mode: "fail"},
		{name: "renamed_readonly_tool_behaves_identically", toolName: "record_lookup_v2", mode: "fail"},
		{name: "uncertain_readonly_tool_outcome_stays_unverified", toolName: "record_lookup", mode: "uncertain"},
		{name: "successful_readonly_tool_flows_unchanged", toolName: "record_lookup", mode: "success"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			executions := 0
			srv := mcpgoserver.NewMCPServer("lookupfix", "1")
			srv.AddTool(mcpgo.NewTool(tc.toolName, mcpgo.WithReadOnlyHintAnnotation(true)),
				func(ctx context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
					executions++
					switch tc.mode {
					case "fail":
						return mcpgo.NewToolResultError("synthetic lookup failure"), nil
					case "uncertain":
						<-ctx.Done()
						return nil, ctx.Err()
					default:
						return mcpgo.NewToolResultText(`{"records":[]}`), nil
					}
				})
			pool := mcp.NewPool("", false, false)
			if err := pool.RegisterInProcessServer("lookupfix", srv); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.StopAll)

			turnCtx := context.Background()
			if tc.mode == "uncertain" {
				// Pre-cancelled context: the transport call fails without a
				// protocol result, so the recorded outcome is unknown.
				var cancel context.CancelFunc
				turnCtx, cancel = context.WithCancel(context.Background())
				cancel()
				t.Cleanup(cancel)
			}

			turn := &Turn{
				User:  &config.UserConfig{Name: "parent", Role: "parent"},
				Tools: []Tool{{Name: tc.toolName, Source: "mcp", ReadOnly: true}},
			}
			turn.SetMeta("pending_tool_calls", []llm.ToolCall{{
				ID:       "call1",
				Function: llm.ToolCallFunction{Name: tc.toolName, Arguments: map[string]any{}},
			}})
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "check my records"}})

			chatter := &mockChatter{responses: []llm.Message{{Content: answer}}}
			deps := ToolLoopDeps{MaxIterations: 1, Pool: pool, ClientFactory: func(*Turn) llm.Chatter { return chatter }}
			if err := NewStageToolLoop(deps)(turnCtx, turn); err != nil {
				t.Fatal(err)
			}

			// The uncertain case fails at the transport (pre-cancelled
			// context), so the handler is never entered; the attempted call
			// is still recorded with an unknown outcome.
			wantExecutions := 1
			if tc.mode == "uncertain" {
				wantExecutions = 0
			}
			if executions != wantExecutions {
				t.Fatalf("executions = %d, want %d (no replay, no suppression)", executions, wantExecutions)
			}
			if len(turn.ToolCalls) != 1 {
				t.Fatalf("ToolCalls len = %d, want 1", len(turn.ToolCalls))
			}
			tr := turn.ToolCalls[0]
			if tr.Disposition != DispositionAttempted {
				t.Errorf("disposition = %v, want attempted", tr.Disposition)
			}
			var wantOutcome ExecutionOutcome
			switch tc.mode {
			case "fail":
				wantOutcome = OutcomeFailure
			case "uncertain":
				wantOutcome = OutcomeUnknown
			default:
				wantOutcome = OutcomeSuccess
			}
			if tr.Outcome != wantOutcome {
				t.Errorf("outcome = %v, want %v", tr.Outcome, wantOutcome)
			}

			wantOutput := answer
			if tc.mode == "fail" {
				wantOutput = fmt.Sprintf("%q (marked read-only) reported a failure; its effects are not verified.\n\n%s\n\n%s",
					tc.toolName, receipt.UnverifiedResultNote, answer)
			} else if tc.mode == "uncertain" {
				wantOutput = fmt.Sprintf("%q (marked read-only) outcome is uncertain; its effects are not verified.\n\n%s\n\n%s",
					tc.toolName, receipt.UnverifiedResultNote, answer)
			}
			if turn.Output != wantOutput {
				t.Errorf("output = %q, want %q", turn.Output, wantOutput)
			}
			if tc.mode != "success" && !strings.Contains(turn.Output, "unverified") {
				t.Errorf("definitive answer passed without an unverified stance: %q", turn.Output)
			}
		})
	}
}
