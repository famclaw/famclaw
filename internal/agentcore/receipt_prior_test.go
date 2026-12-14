package agentcore

import (
	"context"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/receipt"
)

// seedReceipt records a confirmed receipt for (user, conv, tool, args) so the
// lookup helper can find it in the "matched" case.
func seedReceipt(t *testing.T, store receipt.Store, user, conv, tool string, args map[string]any) {
	t.Helper()
	id := receipt.Fingerprint(user, conv, tool, args)
	r := &receipt.Receipt{
		ID:             id,
		UserName:       user,
		ConversationID: conv,
		ToolName:       tool,
		Outcome:        receipt.OutcomeConfirmed,
		CreatedAt:      time.Now().UTC(),
	}
	if err := store.RecordReceipt(context.Background(), r); err != nil {
		t.Fatalf("seed receipt: %v", err)
	}
}

// TestReceiptPrior_NilUserNoPanic is the regression for the cross-turn receipt
// lookup: a turn with a non-empty ConvID but a nil User must be treated as
// "no receipt activity" rather than panicking on turn.User.Name. It mirrors
// recordMutationReceipt's turn.User == nil guard so the two receipt paths keep
// consistent preconditions.
func TestReceiptPrior_NilUserNoPanic(t *testing.T) {
	store := newMemoryReceiptStore()
	args := map[string]any{"object": "event", "calendar": "work", "timezone": "UTC"}
	seedReceipt(t, store, "parent", "conv-1", "cal_create", args)

	turn := &Turn{User: nil, ConvID: "conv-1"}
	got, err := receiptPrior(context.Background(), store, turn, map[string]bool{}, "cal_create", args)
	if err != nil {
		t.Fatalf("nil user lookup returned error: %v", err)
	}
	if got != nil {
		t.Fatalf("nil user must not look up receipts, got %+v", got)
	}
}

// TestReceiptPrior_Preconditions is the table-driven form of every precondition
// that must hold before a cross-turn receipt lookup happens. A nil store, nil
// user, empty conversation, or read-only tool short-circuits to nil without
// touching the store.
func TestReceiptPrior_Preconditions(t *testing.T) {
	store := newMemoryReceiptStore()
	args := map[string]any{"object": "event", "calendar": "work", "timezone": "UTC"}
	seedReceipt(t, store, "parent", "conv-1", "cal_create", args)

	parent := &config.UserConfig{Name: "parent", Role: "parent"}
	impostor := &config.UserConfig{Name: "impostor", Role: "parent"}
	otherArgs := map[string]any{"object": "event", "calendar": "other", "timezone": "UTC"}

	cases := []struct {
		name      string
		store     receipt.Store
		turn      *Turn
		readOnly  map[string]bool
		toolName  string
		args      map[string]any
		wantFound bool
	}{
		{"nil store", nil, &Turn{User: parent, ConvID: "conv-1"}, map[string]bool{}, "cal_create", args, false},
		{"nil user", store, &Turn{User: nil, ConvID: "conv-1"}, map[string]bool{}, "cal_create", args, false},
		{"empty conversation", store, &Turn{User: parent, ConvID: ""}, map[string]bool{}, "cal_create", args, false},
		{"read-only tool", store, &Turn{User: parent, ConvID: "conv-1"}, map[string]bool{"cal_create": true}, "cal_create", args, false},
		{"matched prior", store, &Turn{User: parent, ConvID: "conv-1"}, map[string]bool{}, "cal_create", args, true},
		{"different user no leak", store, &Turn{User: impostor, ConvID: "conv-1"}, map[string]bool{}, "cal_create", args, false},
		{"different args no match", store, &Turn{User: parent, ConvID: "conv-1"}, map[string]bool{}, "cal_create", otherArgs, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := receiptPrior(context.Background(), c.store, c.turn, c.readOnly, c.toolName, c.args)
			if err != nil {
				t.Fatalf("receiptPrior returned error: %v", err)
			}
			if c.wantFound && got == nil {
				t.Fatalf("want matched receipt, got nil")
			}
			if !c.wantFound && got != nil {
				t.Fatalf("want no receipt, got %+v", got)
			}
		})
	}
}

// TestRecordMutationReceipt_NilUserNoOp verifies the record side of the same
// invariant: a turn with a nil User records nothing and does not panic, even
// when the disposition and store are otherwise eligible.
func TestRecordMutationReceipt_NilUserNoOp(t *testing.T) {
	store := newMemoryReceiptStore()
	turn := &Turn{User: nil, ConvID: "conv-1"}
	tr := &ToolResult{
		ToolName:    "cal_create",
		Args:        map[string]any{"object": "event"},
		Disposition: DispositionAttempted,
		Outcome:     OutcomeSuccess,
	}
	recordMutationReceipt(context.Background(), store, turn, map[string]bool{}, tr)
	if len(store.receipts) != 0 {
		t.Fatalf("nil user recorded %d receipts, want 0", len(store.receipts))
	}
}
