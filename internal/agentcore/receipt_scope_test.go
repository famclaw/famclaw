package agentcore

import (
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/receipt"
)

// TestToolLoop_ReadOnlyRepeatReadNotSuppressed verifies that a read-only MCP
// tool invoked with identical arguments — repeatedly within one turn and
// again in a later turn — is executed EVERY time: the same-turn mutation
// idempotency guard exempts read-only tools and no receipt is ever recorded
// for them, or proactive re-reads (e.g. a scheduled briefing re-checking a
// calendar) would silently degrade to "already read this" no-ops. The
// fixture is a non-calendar Google-service-shaped tool (gmail_search) to pin
// that the receipt/replay layer is provider-neutral: read semantics come
// from the server-declared readOnlyHint annotation, never from tool-name
// routing.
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
		if err := NewStageToolLoop(deps)(t.Context(), tr); err != nil {
			t.Fatalf("turn %d: %v", turn, err)
		}
		if len(tr.ToolCalls) != 1 {
			t.Fatalf("turn %d: ToolCalls=%+v, want exactly one entry", turn, tr.ToolCalls)
		}
		if tr.ToolCalls[0].Outcome != OutcomeSuccess {
			t.Fatalf("turn %d: ToolCalls[0] outcome=%v, want success", turn, tr.ToolCalls[0].Outcome)
		}
		if want := turn; *mcpCalls != want {
			t.Fatalf("turn %d: mcpCalls=%d, want %d (repeat reads must re-execute)", turn, *mcpCalls, want)
		}
	}

	got, err := store.LookupReceipt(t.Context(), receipt.Fingerprint("parent", "conv-1", tool.Name, args))
	if err != nil {
		t.Fatalf("LookupReceipt: %v", err)
	}
	if got != nil {
		t.Fatalf("read-only tool recorded a receipt across repeat reads: %+v", got)
	}
}

// TestToolLoop_CrossTurnRetryNotSuppressed verifies the receipt scoping and
// non-gating contract end to end at the loop level: a confirmed mutation in
// one conversation records a receipt under that conversation's fingerprint
// (for the feedback/audit path), but receipts never gate dispatch — a repeat
// of the same (user, tool, args) mutation in a later turn, whether in the
// SAME conversation or a DIFFERENT one, always re-executes (issue #578 AC3:
// an explicit user retry must never be blocked by a prior turn's receipt).
// Within-loop duplicate-mutation protection is the same-turn idempotency
// guard, which reads only this turn's recorded results.
func TestToolLoop_CrossTurnRetryNotSuppressed(t *testing.T) {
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
	if err := NewStageToolLoop(deps1)(t.Context(), turn1); err != nil {
		t.Fatal(err)
	}
	if *mcpCalls != 1 || len(turn1.ToolCalls) != 1 || turn1.ToolCalls[0].Outcome != OutcomeSuccess {
		t.Fatalf("conv-1 turn: ToolCalls=%+v mcpCalls=%d, want one success", turn1.ToolCalls, *mcpCalls)
	}
	got, err := store.LookupReceipt(t.Context(), receipt.Fingerprint("parent", "conv-1", tool.Name, args))
	if err != nil {
		t.Fatalf("LookupReceipt: %v", err)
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
	if err := NewStageToolLoop(deps2)(t.Context(), turn2); err != nil {
		t.Fatal(err)
	}
	if *mcpCalls != 2 {
		t.Fatalf("conv-2 turn: mcpCalls=%d, want 2 — a later turn's retry must always execute", *mcpCalls)
	}
	if len(turn2.ToolCalls) != 1 || turn2.ToolCalls[0].Outcome != OutcomeSuccess || turn2.ToolCalls[0].Error != nil {
		t.Fatalf("conv-2 turn: ToolCalls=%+v, want one success", turn2.ToolCalls)
	}
	got2, err := store.LookupReceipt(t.Context(), receipt.Fingerprint("parent", "conv-2", tool.Name, args))
	if err != nil {
		t.Fatalf("LookupReceipt: %v", err)
	}
	if got2 == nil || got2.Outcome != receipt.OutcomeConfirmed {
		t.Fatalf("conv-2 turn: receipt = %+v, want confirmed under conv-2's fingerprint", got2)
	}

	// Repeat the same mutation INSIDE conv-2 (a later turn, same conversation):
	// still executes — receipts never suppress across turns.
	turn3 := &Turn{
		User:   &config.UserConfig{Name: "parent", Role: "parent"},
		ConvID: "conv-2",
		Tools:  []Tool{tool},
	}
	turn3.SetMeta("pending_tool_calls", []llm.ToolCall{
		{ID: "m3", Function: llm.ToolCallFunction{Name: tool.Name, Arguments: args}},
	})
	turn3.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "send again"}})
	chatter3 := &bareNameMockChatter{responses: []llm.Message{{Content: "sent"}}}
	deps3 := ToolLoopDeps{
		MaxIterations: 1,
		ClientFactory: func(*Turn) llm.Chatter { return chatter3 },
		Pool:          pool,
		ReceiptStore:  store,
	}
	if err := NewStageToolLoop(deps3)(t.Context(), turn3); err != nil {
		t.Fatal(err)
	}
	if *mcpCalls != 3 {
		t.Fatalf("conv-2 repeat: mcpCalls=%d, want 3 — a later turn's retry must never be receipt-blocked", *mcpCalls)
	}
	if len(turn3.ToolCalls) != 1 {
		t.Fatalf("conv-2 repeat: ToolCalls=%+v, want one executed entry", turn3.ToolCalls)
	}
	if turn3.ToolCalls[0].Disposition != DispositionAttempted {
		t.Errorf("conv-2 repeat: disposition=%v, want attempted (executed)", turn3.ToolCalls[0].Disposition)
	}
	if turn3.ToolCalls[0].Outcome != OutcomeSuccess {
		t.Errorf("conv-2 repeat: outcome=%v, want success", turn3.ToolCalls[0].Outcome)
	}
}
