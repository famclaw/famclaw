package agentcore

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/receipt"
)

// TestToolLoop_UnreadableReceiptFailsClosed is the regression for the
// fail-open receipt guard: when the replay state cannot be read (transient
// database failure), the tool loop MUST block dispatch of the mutation
// instead of treating "unreadable" as "no prior receipt" and executing a
// mutation that may already have run in a prior turn.
func TestToolLoop_UnreadableReceiptFailsClosed(t *testing.T) {
	args := map[string]any{"object": "event", "calendar": "work", "timezone": "UTC", "summary": "Meeting"}

	cases := []struct {
		name         string
		store        receipt.Store
		readOnly     bool
		wantDispatch bool
	}{
		{
			name:         "unreadable replay state blocks dispatch",
			store:        &memoryReceiptStore{receipts: map[string]*receipt.Receipt{}, lookupErr: errors.New("disk I/O timeout")},
			wantDispatch: false,
		},
		{
			name:         "no prior receipt proceeds",
			store:        newMemoryReceiptStore(),
			wantDispatch: true,
		},
		{
			name:         "nil store proceeds (receipt tracking not configured)",
			store:        nil,
			wantDispatch: true,
		},
		{
			name:         "read-only tool proceeds even when store errors",
			store:        &memoryReceiptStore{receipts: map[string]*receipt.Receipt{}, lookupErr: errors.New("disk I/O timeout")},
			readOnly:     true,
			wantDispatch: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pool, tool, mcpCalls := receiptMCPFixture(t, "cal_create", c.readOnly)

			turn := &Turn{
				User:   &config.UserConfig{Name: "parent", Role: "parent"},
				ConvID: "conv-1",
				Tools:  []Tool{tool},
			}
			turn.SetMeta("pending_tool_calls", []llm.ToolCall{
				{ID: "call_1", Function: llm.ToolCallFunction{Name: tool.Name, Arguments: args}},
			})
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "create event"}})

			chatter := &bareNameMockChatter{responses: []llm.Message{{Content: "done"}}}
			deps := ToolLoopDeps{
				MaxIterations: 1,
				ClientFactory: func(*Turn) llm.Chatter { return chatter },
				Pool:          pool,
				ReceiptStore:  c.store,
			}
			if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
				t.Fatal(err)
			}

			if c.wantDispatch && *mcpCalls != 1 {
				t.Fatalf("mcpCalls = %d, want 1 (dispatch must proceed)", *mcpCalls)
			}
			if !c.wantDispatch {
				if *mcpCalls != 0 {
					t.Fatalf("mcpCalls = %d, want 0 (unreadable replay state must fail closed)", *mcpCalls)
				}
				if len(turn.ToolCalls) != 1 {
					t.Fatalf("ToolCalls len = %d, want 1 blocked entry", len(turn.ToolCalls))
				}
				tr := turn.ToolCalls[0]
				if !errors.Is(tr.Error, ErrReceiptUnavailable) {
					t.Errorf("error = %v, want ErrReceiptUnavailable", tr.Error)
				}
				if tr.Disposition != DispositionDenied {
					t.Errorf("disposition = %v, want denied", tr.Disposition)
				}
			}
		})
	}
}

// TestReceiptHasReceipt_LookupErrorIsReturned verifies that HasReceipt
// surfaces a store read failure as an error instead of collapsing it into
// "no receipt" — the caller-side contract the fail-closed dispatch relies on.
func TestReceiptHasReceipt_LookupErrorIsReturned(t *testing.T) {
	cases := []struct {
		name    string
		store   receipt.Store
		wantErr bool
	}{
		{"read failure surfaces", &memoryReceiptStore{receipts: map[string]*receipt.Receipt{}, lookupErr: errors.New("disk I/O timeout")}, true},
		{"missing receipt is not an error", newMemoryReceiptStore(), false},
		{"nil store is not an error", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			args := map[string]any{"object": "event"}
			got, err := receipt.HasReceipt(context.Background(), c.store, "parent", "conv-1", "cal_create", args)
			if c.wantErr && err == nil {
				t.Fatal("want error from unreadable store, got nil")
			}
			if !c.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if err != nil && got != nil {
				t.Errorf("error path must not return a receipt, got %+v", got)
			}
		})
	}
}

// TestReceiptLookupFailureReason verifies that a cancelled/expired turn
// context is not mislabelled as an unreadable replay state — the same
// shutdown-vs-timeout misclassification the resolveSubagentOutcome helper
// avoids. Every case still fails closed; only the wording differs.
func TestReceiptLookupFailureReason(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"cancelled context", fmt.Errorf("looking up receipt: %w", context.Canceled), "turn ended before the mutation replay check completed"},
		{"deadline exceeded", fmt.Errorf("looking up receipt: %w", context.DeadlineExceeded), "turn ended before the mutation replay check completed"},
		{"bare cancelled context", context.Canceled, "turn ended before the mutation replay check completed"},
		{"genuine store failure", errors.New("disk I/O timeout"), "mutation replay state unavailable"},
		{"wrapped store failure", fmt.Errorf("query: %w", errors.New("database is locked")), "mutation replay state unavailable"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := receiptLookupFailureReason(c.err); got != c.want {
				t.Errorf("receiptLookupFailureReason(%v) = %q, want %q", c.err, got, c.want)
			}
		})
	}
}
