package agentcore

import (
	"context"
	"fmt"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/receipt"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpgoserver "github.com/mark3labs/mcp-go/server"
)

// mcpOutcomeMode selects how the in-process MCP tool handler answers, so the
// tool loop's outcome mapping (success → confirmed, IsError → failed,
// transport error → unknown) can be driven end to end.
type mcpOutcomeMode int

const (
	modeSuccess mcpOutcomeMode = iota
	modeToolError
	modeTransportError
)

// outcomeMCPFixture creates an in-process MCP pool with a single mutating
// tool whose handler behavior is chosen by mode. Returns the pool, a Tool
// descriptor, and a pointer to the invocation counter.
func outcomeMCPFixture(t *testing.T, toolName string, mode mcpOutcomeMode) (*mcp.Pool, Tool, *int) {
	t.Helper()
	calls := new(int)
	srv := mcpgoserver.NewMCPServer("outcomesfix", "1")
	srv.AddTool(mcpgo.NewTool(toolName, mcpgo.WithReadOnlyHintAnnotation(false)),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			*calls++
			switch mode {
			case modeToolError:
				return mcpgo.NewToolResultError("backend rejected the mutation"), nil
			case modeTransportError:
				// A plain Go error surfaces as a JSON-RPC internal error,
				// which the client reports as a transport-level CallTool
				// failure — the outcome-unknown path.
				return nil, fmt.Errorf("simulated transport failure")
			default:
				return mcpgo.NewToolResultText("ok"), nil
			}
		})
	pool := mcp.NewPool("", false, false)
	if err := pool.RegisterInProcessServer("outcomesfix", srv); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.StopAll)
	infos := pool.ListToolInfos()
	if len(infos) != 1 {
		t.Fatalf("expected 1 tool info, got %d", len(infos))
	}
	return pool, Tool{Name: infos[0].Name, Source: "mcp", ReadOnly: false}, calls
}

// TestToolLoop_ReceiptOutcomeMatrix drives the receipt-recording contract
// for every outcome the tool loop can record:
//
//   - the outcome mapping (turn outcome → receipt outcome) for confirmed,
//     failed, and unknown;
//   - provider neutrality: a calendar-shaped tool name and a non-calendar
//     tool name behave identically (no domain-specific routing);
//   - arg preservation: the receipt keeps object/calendar/timezone args
//     verbatim (canonical JSON round-trip);
//   - non-gating: a repeat of the same (user, conv, tool, args) in a later
//     turn re-executes — receipts are recorded for the feedback/audit path,
//     never to block dispatch (issue #578).
func TestToolLoop_ReceiptOutcomeMatrix(t *testing.T) {
	args := map[string]any{
		"object":   "event",
		"calendar": "work",
		"timezone": "America/New_York",
		"summary":  "Dentist",
	}

	cases := []struct {
		name         string
		toolName     string
		mode         mcpOutcomeMode
		wantReceipt  receipt.Outcome
		wantToolCall ExecutionOutcome
	}{
		{
			name:         "calendar mutation success records confirmed",
			toolName:     "cal_create",
			mode:         modeSuccess,
			wantReceipt:  receipt.OutcomeConfirmed,
			wantToolCall: OutcomeSuccess,
		},
		{
			name:         "calendar mutation IsError records failed",
			toolName:     "cal_create",
			mode:         modeToolError,
			wantReceipt:  receipt.OutcomeFailed,
			wantToolCall: OutcomeFailure,
		},
		{
			name:         "calendar mutation transport error records unknown",
			toolName:     "cal_create",
			mode:         modeTransportError,
			wantReceipt:  receipt.OutcomeUnknown,
			wantToolCall: OutcomeUnknown,
		},
		{
			name:         "non-calendar mutation success records confirmed (provider-neutral)",
			toolName:     "gmail_send",
			mode:         modeSuccess,
			wantReceipt:  receipt.OutcomeConfirmed,
			wantToolCall: OutcomeSuccess,
		},
		{
			name:         "non-calendar mutation IsError records failed (provider-neutral)",
			toolName:     "gmail_send",
			mode:         modeToolError,
			wantReceipt:  receipt.OutcomeFailed,
			wantToolCall: OutcomeFailure,
		},
		{
			name:         "non-calendar mutation transport error records unknown (provider-neutral)",
			toolName:     "gmail_send",
			mode:         modeTransportError,
			wantReceipt:  receipt.OutcomeUnknown,
			wantToolCall: OutcomeUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemoryReceiptStore()
			pool, tool, mcpCalls := outcomeMCPFixture(t, tc.toolName, tc.mode)

			// Turn 1: the mutation executes once and records a receipt.
			turn1 := &Turn{
				User:   &config.UserConfig{Name: "parent", Role: "parent"},
				ConvID: "conv-1",
				Tools:  []Tool{tool},
			}
			turn1.SetMeta("pending_tool_calls", []llm.ToolCall{
				{ID: "call_1", Function: llm.ToolCallFunction{Name: tool.Name, Arguments: args}},
			})
			turn1.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "create"}})
			chatter1 := &bareNameMockChatter{responses: []llm.Message{{Content: "done"}}}
			deps1 := ToolLoopDeps{
				MaxIterations: 1,
				ClientFactory: func(*Turn) llm.Chatter { return chatter1 },
				Pool:          pool,
				ReceiptStore:  store,
			}
			if err := NewStageToolLoop(deps1)(context.Background(), turn1); err != nil {
				t.Fatal(err)
			}
			if *mcpCalls != 1 {
				t.Fatalf("turn1: mcpCalls=%d, want 1", *mcpCalls)
			}
			if len(turn1.ToolCalls) != 1 || turn1.ToolCalls[0].Outcome != tc.wantToolCall {
				t.Fatalf("turn1: ToolCalls=%+v, want outcome %v", turn1.ToolCalls, tc.wantToolCall)
			}

			got, err := store.LookupReceipt(context.Background(), receipt.Fingerprint("parent", "conv-1", tool.Name, args))
			if err != nil {
				t.Fatalf("turn1: LookupReceipt: %v", err)
			}
			if got == nil {
				t.Fatal("turn1: no receipt recorded")
			}
			if got.Outcome != tc.wantReceipt {
				t.Errorf("turn1: receipt outcome = %v, want %v", got.Outcome, tc.wantReceipt)
			}

			// Turn 2: the same (user, conv, tool, args) in a later turn is
			// NOT receipt-suppressed — the repeat is dispatched and reports
			// its own outcome. The first receipt stays authoritative for
			// feedback; the duplicate record is rejected with ErrExists and
			// ignored.
			//
			// The transport variants exercise the pool's effect-unknown
			// fence: after a transport-level failure the failed call is
			// never reissued on the replaced client ("A failed call is never
			// reissued: its effect may already have occurred",
			// mcp.Pool.CallTool), and this in-process fixture server has no
			// reconnect configuration, so the handler is not reached a second
			// time. The retry still records attempted+unknown rather than
			// being blocked by the earlier receipt.
			wantTurn2Calls := 2
			if tc.mode == modeTransportError {
				wantTurn2Calls = 1
			}
			turn2 := &Turn{
				User:   &config.UserConfig{Name: "parent", Role: "parent"},
				ConvID: "conv-1",
				Tools:  []Tool{tool},
			}
			turn2.SetMeta("pending_tool_calls", []llm.ToolCall{
				{ID: "call_2", Function: llm.ToolCallFunction{Name: tool.Name, Arguments: args}},
			})
			turn2.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "create again"}})
			chatter2 := &bareNameMockChatter{responses: []llm.Message{{Content: "done"}}}
			deps2 := ToolLoopDeps{
				MaxIterations: 1,
				ClientFactory: func(*Turn) llm.Chatter { return chatter2 },
				Pool:          pool,
				ReceiptStore:  store,
			}
			if err := NewStageToolLoop(deps2)(context.Background(), turn2); err != nil {
				t.Fatal(err)
			}
			if *mcpCalls != wantTurn2Calls {
				t.Fatalf("turn2: mcpCalls=%d, want %d — a later turn's retry must not be receipt-suppressed", *mcpCalls, wantTurn2Calls)
			}
			if len(turn2.ToolCalls) != 1 {
				t.Fatalf("turn2: ToolCalls len=%d, want 1 executed entry", len(turn2.ToolCalls))
			}
			tr := turn2.ToolCalls[0]
			if tr.Disposition != DispositionAttempted {
				t.Errorf("turn2: disposition = %v, want attempted (executed)", tr.Disposition)
			}
			if tr.Outcome != tc.wantToolCall {
				t.Errorf("turn2: outcome = %v, want %v", tr.Outcome, tc.wantToolCall)
			}
			if tc.mode == modeTransportError && tr.Error == nil {
				t.Error("turn2: transport retry recorded without an error")
			}
		})
	}
}
