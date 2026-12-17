package agentcore

import (
	"context"
	"errors"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/receipt"
)

// TestToolLoop_ReadOnlyRepeatReadNotSuppressed verifies that a read-only MCP
// tool invoked with identical arguments in successive turns is executed
// EVERY time — receipt suppression must never gate repeated reads, or
// proactive re-reads (e.g. a scheduled briefing re-checking a calendar)
// would silently degrade to "already read this" no-ops. The fixture is a
// non-calendar Google-service-shaped tool (gmail_search) to pin that the
// receipt/replay layer is provider-neutral: read semantics come from the
// server-declared readOnlyHint annotation, never from tool-name routing.
func TestToolLoop_ReadOnlyRepeatReadNotSuppressed(t *testing.T) {
	store := newMemoryReceiptStore()

	args := map[string]any{"query": "from:family subject:dinner"}

	pool, tool, mcpCalls := receiptMCPFixture(t, "gmail_search", true)

	for turn := 1; turn <= 2; turn++ {
		tr := &Turn{
			User:   &config.UserConfig{Name: "parent", Role: "parent"},
			ConvID: "conv-1",
			Tools:  []Tool{tool},
		}
		tr.SetMeta("pending_tool_calls", []llm.ToolCall{
			{ID: "read_1", Function: llm.ToolCallFunction{Name: tool.Name, Arguments: args}},
		})
		tr.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "check mail"}})
		chatter := &bareNameMockChatter{responses: []llm.Message{{Content: "ok"}}}
		deps := ToolLoopDeps{
			MaxIterations: 1,
			ClientFactory: func(*Turn) llm.Chatter { return chatter },
			Pool:          pool,
			ReceiptStore:  store,
		}
		if err := NewStageToolLoop(deps)(context.Background(), tr); err != nil {
			t.Fatalf("turn %d: %v", turn, err)
		}
		if len(tr.ToolCalls) != 1 || tr.ToolCalls[0].Outcome != OutcomeSuccess {
			t.Fatalf("turn %d: ToolCalls=%+v, want one successful read", turn, tr.ToolCalls)
		}
		if errors.Is(tr.ToolCalls[0].Error, ErrReceiptSuppressed) {
			t.Fatalf("turn %d: identical repeat read was receipt-suppressed", turn)
		}
		if want := turn; *mcpCalls != want {
			t.Fatalf("turn %d: mcpCalls=%d, want %d (repeat reads must re-execute)", turn, *mcpCalls, want)
		}
	}

	got, err := receipt.HasReceipt(context.Background(), store, "parent", "conv-1", tool.Name, args)
	if err != nil {
		t.Fatalf("HasReceipt: %v", err)
	}
	if got != nil {
		t.Fatalf("read-only tool recorded a receipt across repeat reads: %+v", got)
	}
}

// TestToolLoop_CrossConversationReceiptNoLeak verifies receipt scoping
// end to end at the loop level: a confirmed mutation in one conversation
// must not suppress the same (user, tool, args) mutation issued from a
// DIFFERENT conversation of the same user. The fingerprint unit test pins
// conversation-scoped identity; this test pins that the tool loop actually
// consults the (user, conversation)-scoped receipt, so a fresh conversation
// can legitimately repeat a mutation the old conversation already made.
func TestToolLoop_CrossConversationReceiptNoLeak(t *testing.T) {
	store := newMemoryReceiptStore()

	args := map[string]any{"to": "family@example.com", "subject": "dinner"}

	pool, tool, mcpCalls := receiptMCPFixture(t, "gmail_send", false)

	// Turn in conv-1: mutation executes once and records a confirmed receipt.
	turn1 := &Turn{
		User:   &config.UserConfig{Name: "parent", Role: "parent"},
		ConvID: "conv-1",
		Tools:  []Tool{tool},
	}
	turn1.SetMeta("pending_tool_calls", []llm.ToolCall{
		{ID: "m1", Function: llm.ToolCallFunction{Name: tool.Name, Arguments: args}},
	})
	turn1.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "send"}})
	chatter1 := &bareNameMockChatter{responses: []llm.Message{{Content: "sent"}}}
	deps1 := ToolLoopDeps{
		MaxIterations: 1,
		ClientFactory: func(*Turn) llm.Chatter { return chatter1 },
		Pool:          pool,
		ReceiptStore:  store,
	}
	if err := NewStageToolLoop(deps1)(context.Background(), turn1); err != nil {
		t.Fatal(err)
	}
	if *mcpCalls != 1 || len(turn1.ToolCalls) != 1 || turn1.ToolCalls[0].Outcome != OutcomeSuccess {
		t.Fatalf("conv-1 turn: ToolCalls=%+v mcpCalls=%d, want one success", turn1.ToolCalls, *mcpCalls)
	}
	got, err := receipt.HasReceipt(context.Background(), store, "parent", "conv-1", tool.Name, args)
	if err != nil {
		t.Fatalf("HasReceipt: %v", err)
	}
	if got == nil || got.Outcome != receipt.OutcomeConfirmed {
		t.Fatalf("conv-1 turn: receipt = %+v, want confirmed", got)
	}

	// Same user, same tool, same args, DIFFERENT conversation: must execute.
	turn2 := &Turn{
		User:   &config.UserConfig{Name: "parent", Role: "parent"},
		ConvID: "conv-2",
		Tools:  []Tool{tool},
	}
	turn2.SetMeta("pending_tool_calls", []llm.ToolCall{
		{ID: "m2", Function: llm.ToolCallFunction{Name: tool.Name, Arguments: args}},
	})
	turn2.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "send again"}})
	chatter2 := &bareNameMockChatter{responses: []llm.Message{{Content: "sent"}}}
	deps2 := ToolLoopDeps{
		MaxIterations: 1,
		ClientFactory: func(*Turn) llm.Chatter { return chatter2 },
		Pool:          pool,
		ReceiptStore:  store,
	}
	if err := NewStageToolLoop(deps2)(context.Background(), turn2); err != nil {
		t.Fatal(err)
	}
	if *mcpCalls != 2 {
		t.Fatalf("conv-2 turn: mcpCalls=%d, want 2 — conv-1's receipt must not suppress conv-2", *mcpCalls)
	}
	if len(turn2.ToolCalls) != 1 || turn2.ToolCalls[0].Outcome != OutcomeSuccess {
		t.Fatalf("conv-2 turn: ToolCalls=%+v, want one success", turn2.ToolCalls)
	}
	if errors.Is(turn2.ToolCalls[0].Error, ErrReceiptSuppressed) {
		t.Fatal("conv-2 turn: mutation wrongly receipt-suppressed across conversations")
	}
}
