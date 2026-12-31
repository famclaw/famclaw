package agentcore

import (
	"context"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/receipt"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpgoserver "github.com/mark3labs/mcp-go/server"
)

// receiptMCPFixture creates an in-process MCP pool with a single tool that
// counts invocations. Returns the pool, a Tool descriptor, and a pointer
// to the call counter.
func receiptMCPFixture(t *testing.T, toolName string, readOnly bool) (*mcp.Pool, Tool, *int) {
	t.Helper()
	calls := new(int)
	srv := mcpgoserver.NewMCPServer("receiptfix", "1")
	srv.AddTool(mcpgo.NewTool(toolName, mcpgo.WithReadOnlyHintAnnotation(readOnly)),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			*calls++
			return mcpgo.NewToolResultText("ok"), nil
		})
	pool := mcp.NewPool("", false, false)
	if err := pool.RegisterInProcessServer("receiptfix", srv); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.StopAll)
	infos := pool.ListToolInfos()
	if len(infos) != 1 {
		t.Fatalf("expected 1 tool info, got %d", len(infos))
	}
	return pool, Tool{Name: infos[0].Name, Source: "mcp", ReadOnly: readOnly}, calls
}

// TestToolLoop_CrossTurnRetryReExecutes verifies that after a mutation tool
// completes in turn 1 (recording a receipt), the same mutation in turn 2 (new
// pipeline run, same user+conv) is NOT suppressed — the handler executes
// again. Receipts feed the feedback/audit path; only the same-turn
// idempotency guard blocks duplicate mutations, and it never sees prior
// turns (issue #578 AC3: an explicit user retry must not be receipt-blocked).
func TestToolLoop_CrossTurnRetryReExecutes(t *testing.T) {
	store := newMemoryReceiptStore()

	args := map[string]any{"object": "event", "calendar": "work", "timezone": "UTC", "summary": "Meeting"}

	// Turn 1: model calls mcp tool → handler executes → receipt recorded.
	pool, tool, mcpCalls := receiptMCPFixture(t, "cal_create", false)

	turn1 := &Turn{
		User:   &config.UserConfig{Name: "parent", Role: "parent"},
		ConvID: "conv-1",
		Tools:  []Tool{tool},
	}
	turn1.SetMeta("pending_tool_calls", []llm.ToolCall{
		{ID: "call_1", Function: llm.ToolCallFunction{Name: tool.Name, Arguments: args}},
	})
	turn1.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "create event"}})

	chatter := &bareNameMockChatter{responses: []llm.Message{{Content: "done"}}}
	deps1 := ToolLoopDeps{
		MaxIterations: 1,
		ClientFactory: func(*Turn) llm.Chatter { return chatter },
		Pool:          pool,
		ReceiptStore:  store,
	}
	if err := NewStageToolLoop(deps1)(context.Background(), turn1); err != nil {
		t.Fatal(err)
	}
	if *mcpCalls != 1 {
		t.Fatalf("turn1: mcpCalls=%d, want 1", *mcpCalls)
	}
	if len(turn1.ToolCalls) != 1 || turn1.ToolCalls[0].Outcome != OutcomeSuccess {
		t.Fatalf("turn1: ToolCalls=%+v", turn1.ToolCalls)
	}

	// Verify a receipt was recorded.
	got, err := store.LookupReceipt(context.Background(), receipt.Fingerprint("parent", "conv-1", tool.Name, args))
	if err != nil {
		t.Fatalf("turn1: LookupReceipt: %v", err)
	}
	if got == nil {
		t.Fatal("turn1: no receipt recorded after successful mutation")
	}
	if got.Outcome != receipt.OutcomeConfirmed {
		t.Fatalf("turn1: receipt outcome = %v, want confirmed", got.Outcome)
	}

	// Turn 2: same user, same conv, same tool, same args → re-executes.
	turn2 := &Turn{
		User:   &config.UserConfig{Name: "parent", Role: "parent"},
		ConvID: "conv-1",
		Tools:  []Tool{tool},
	}
	turn2.SetMeta("pending_tool_calls", []llm.ToolCall{
		{ID: "call_2", Function: llm.ToolCallFunction{Name: tool.Name, Arguments: args}},
	})
	turn2.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "create event again"}})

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
	if *mcpCalls != 2 {
		t.Fatalf("turn2: mcpCalls=%d, want 2 — a later turn's retry must always execute", *mcpCalls)
	}
	if len(turn2.ToolCalls) != 1 {
		t.Fatalf("turn2: ToolCalls len=%d, want 1 (executed entry)", len(turn2.ToolCalls))
	}
	tr := turn2.ToolCalls[0]
	if tr.Disposition != DispositionAttempted {
		t.Errorf("turn2: disposition = %v, want attempted (executed)", tr.Disposition)
	}
	if tr.Outcome != OutcomeSuccess {
		t.Errorf("turn2: outcome = %v, want success", tr.Outcome)
	}
	if tr.Error != nil {
		t.Errorf("turn2: error = %v, want nil (retry must not be blocked)", tr.Error)
	}
}

// TestToolLoop_CrossUserReceiptNoLeak verifies that a receipt recorded for
// user A has no effect on user B's identical mutation: receipts are scoped
// per user (fingerprint) and never gate dispatch.
func TestToolLoop_CrossUserReceiptNoLeak(t *testing.T) {
	store := newMemoryReceiptStore()

	args := map[string]any{"object": "event", "calendar": "shared", "timezone": "UTC"}

	pool, tool, _ := receiptMCPFixture(t, "cal_create", false)

	// User A executes and records.
	turnA := &Turn{
		User:   &config.UserConfig{Name: "alice", Role: "parent"},
		ConvID: "conv-1",
		Tools:  []Tool{tool},
	}
	turnA.SetMeta("pending_tool_calls", []llm.ToolCall{
		{ID: "ca", Function: llm.ToolCallFunction{Name: tool.Name, Arguments: args}},
	})
	turnA.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "create"}})
	chatterA := &bareNameMockChatter{responses: []llm.Message{{Content: "ok"}}}
	depsA := ToolLoopDeps{
		MaxIterations: 1,
		ClientFactory: func(*Turn) llm.Chatter { return chatterA },
		Pool:          pool,
		ReceiptStore:  store,
	}
	_ = NewStageToolLoop(depsA)(context.Background(), turnA)

	// User B with the same args: Alice's receipt must not affect B's call.
	turnB := &Turn{
		User:   &config.UserConfig{Name: "bob", Role: "parent"},
		ConvID: "conv-1",
		Tools:  []Tool{tool},
	}
	turnB.SetMeta("pending_tool_calls", []llm.ToolCall{
		{ID: "cb", Function: llm.ToolCallFunction{Name: tool.Name, Arguments: args}},
	})
	turnB.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "create"}})
	chatterB := &bareNameMockChatter{responses: []llm.Message{{Content: "ok"}}}
	depsB := ToolLoopDeps{
		MaxIterations: 1,
		ClientFactory: func(*Turn) llm.Chatter { return chatterB },
		Pool:          pool,
		ReceiptStore:  store,
	}
	if err := NewStageToolLoop(depsB)(context.Background(), turnB); err != nil {
		t.Fatal(err)
	}

	// Bob's call must have executed (Alice's receipt has no effect on it).
	if len(turnB.ToolCalls) != 1 || turnB.ToolCalls[0].Outcome != OutcomeSuccess {
		t.Fatalf("cross-user: bob's mutation was suppressed by alice's receipt: %+v", turnB.ToolCalls)
	}
}

// TestToolLoop_ReadOnlyNoReceipt verifies that read-only tools do NOT get
// receipts recorded (they never mutate state).
func TestToolLoop_ReadOnlyNoReceipt(t *testing.T) {
	store := newMemoryReceiptStore()
	args := map[string]any{"query": "check"}

	pool, tool, _ := receiptMCPFixture(t, "cal_read", true)

	turn := &Turn{
		User:   &config.UserConfig{Name: "parent", Role: "parent"},
		ConvID: "conv-1",
		Tools:  []Tool{tool},
	}
	turn.SetMeta("pending_tool_calls", []llm.ToolCall{
		{ID: "cr", Function: llm.ToolCallFunction{Name: tool.Name, Arguments: args}},
	})
	turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "read"}})
	chatter := &bareNameMockChatter{responses: []llm.Message{{Content: "ok"}}}
	deps := ToolLoopDeps{
		MaxIterations: 1,
		ClientFactory: func(*Turn) llm.Chatter { return chatter },
		Pool:          pool,
		ReceiptStore:  store,
	}
	_ = NewStageToolLoop(deps)(context.Background(), turn)

	// No receipt should be recorded for a read-only tool.
	got, err := store.LookupReceipt(context.Background(), receipt.Fingerprint("parent", "conv-1", tool.Name, args))
	if err != nil {
		t.Fatalf("LookupReceipt: %v", err)
	}
	if got != nil {
		t.Fatalf("read-only tool recorded a receipt: %+v", got)
	}
}

// TestToolLoop_NilReceiptStoreNoEffect verifies that a nil ReceiptStore is a
// no-op: the tool loop runs normally without receipts.
func TestToolLoop_NilReceiptStoreNoEffect(t *testing.T) {
	pool, tool, mcpCalls := receiptMCPFixture(t, "cal_create", false)

	turn := &Turn{
		User:   &config.UserConfig{Name: "parent", Role: "parent"},
		ConvID: "conv-1",
		Tools:  []Tool{tool},
	}
	args := map[string]any{"object": "event"}
	turn.SetMeta("pending_tool_calls", []llm.ToolCall{
		{ID: "c1", Function: llm.ToolCallFunction{Name: tool.Name, Arguments: args}},
	})
	turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "create"}})
	chatter := &bareNameMockChatter{responses: []llm.Message{{Content: "ok"}}}
	deps := ToolLoopDeps{
		MaxIterations: 1,
		ClientFactory: func(*Turn) llm.Chatter { return chatter },
		Pool:          pool,
		// ReceiptStore is nil — no receipts.
	}
	if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if *mcpCalls != 1 {
		t.Fatalf("nil store: mcpCalls=%d, want 1", *mcpCalls)
	}
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Outcome != OutcomeSuccess {
		t.Fatalf("nil store: ToolCalls=%+v", turn.ToolCalls)
	}
}
