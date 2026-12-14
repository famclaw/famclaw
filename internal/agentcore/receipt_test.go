package agentcore

import (
	"context"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/receipt"
)

// TestReceiptFingerprint_Deterministic verifies that the same
// (user, conversation, tool, args) tuple always produces the same receipt ID.
func TestReceiptFingerprint_Deterministic(t *testing.T) {
	args := map[string]any{
		"object":   "event",
		"calendar": "primary",
		"timezone": "America/New_York",
		"summary":  "Dentist",
		"start":    "2026-12-15T09:00:00",
	}
	id1 := receipt.Fingerprint("alice", "conv-1", "calendar_create", args)
	id2 := receipt.Fingerprint("alice", "conv-1", "calendar_create", args)
	if id1 != id2 {
		t.Fatalf("fingerprint not deterministic: %q != %q", id1, id2)
	}
	if len(id1) != 16 {
		t.Errorf("fingerprint length = %d, want 16 (hex-encoded 8 bytes)", len(id1))
	}
}

// TestReceiptFingerprint_PreservesObjectCalendarTimezone verifies that the
// receipt args preserve object, calendar, and timezone fields so later turns
// can identify the exact mutation.
func TestReceiptFingerprint_PreservesObjectCalendarTimezone(t *testing.T) {
	base := map[string]any{
		"object":   "event",
		"calendar": "work",
		"timezone": "Europe/Berlin",
	}
	diffTz := map[string]any{"object": "event", "calendar": "work", "timezone": "America/Chicago"}
	diffCal := map[string]any{"object": "event", "calendar": "personal", "timezone": "Europe/Berlin"}
	diffObj := map[string]any{"object": "task", "calendar": "work", "timezone": "Europe/Berlin"}
	reordered := map[string]any{"timezone": "Europe/Berlin", "calendar": "work", "object": "event"}

	idBase := receipt.Fingerprint("bob", "conv-2", "calendar_update", base)
	if receipt.Fingerprint("bob", "conv-2", "calendar_update", diffTz) == idBase {
		t.Error("different timezone must produce different fingerprint")
	}
	if receipt.Fingerprint("bob", "conv-2", "calendar_update", diffCal) == idBase {
		t.Error("different calendar must produce different fingerprint")
	}
	if receipt.Fingerprint("bob", "conv-2", "calendar_update", diffObj) == idBase {
		t.Error("different object must produce different fingerprint")
	}
	if receipt.Fingerprint("bob", "conv-2", "calendar_update", reordered) != idBase {
		t.Error("key reordering must not change fingerprint")
	}
}

// TestReceiptFingerprint_CrossUser verifies that the same mutation by a
// different user produces a different receipt ID, preventing cross-user reuse.
func TestReceiptFingerprint_CrossUser(t *testing.T) {
	args := map[string]any{"object": "event", "calendar": "shared", "timezone": "UTC"}
	idA := receipt.Fingerprint("alice", "conv-1", "calendar_create", args)
	idB := receipt.Fingerprint("bob", "conv-1", "calendar_create", args)
	if idA == idB {
		t.Fatal("cross-user: different users must produce different fingerprints")
	}

	idC := receipt.Fingerprint("alice", "conv-2", "calendar_create", args)
	if idA == idC {
		t.Fatal("cross-conversation: different conversations must produce different fingerprints")
	}

	idD := receipt.Fingerprint("alice", "conv-1", "calendar_update", args)
	if idA == idD {
		t.Fatal("different tool: different tool names must produce different fingerprints")
	}
}

// TestReceiptFingerprint_ReplayPrevention verifies that the same user issuing
// the same mutation twice gets the same receipt ID — the tool loop uses this
// to detect and suppress the replay.
func TestReceiptFingerprint_ReplayPrevention(t *testing.T) {
	args := map[string]any{"object": "event", "calendar": "primary", "timezone": "US/Eastern", "summary": "Standup"}
	first := receipt.Fingerprint("carol", "conv-9", "calendar_create", args)
	second := receipt.Fingerprint("carol", "conv-9", "calendar_create", args)
	if first != second {
		t.Fatalf("replay: same mutation must produce same fingerprint (%q != %q)", first, second)
	}
}

// memoryReceiptStore is an in-memory receipt.Store for unit tests.
// lookupErr, when set, makes every LookupReceipt fail — it simulates a
// transient database read failure so callers can be tested for fail-closed
// behavior (a prior mutation must not become dispatchable again).
type memoryReceiptStore struct {
	receipts  map[string]*receipt.Receipt
	lookupErr error
}

func newMemoryReceiptStore() *memoryReceiptStore {
	return &memoryReceiptStore{receipts: make(map[string]*receipt.Receipt)}
}

func (s *memoryReceiptStore) RecordReceipt(_ context.Context, r *receipt.Receipt) error {
	if _, exists := s.receipts[r.ID]; exists {
		return receipt.ErrExists
	}
	s.receipts[r.ID] = r
	return nil
}

func (s *memoryReceiptStore) LookupReceipt(_ context.Context, receiptID string) (*receipt.Receipt, error) {
	if s.lookupErr != nil {
		return nil, s.lookupErr
	}
	r, ok := s.receipts[receiptID]
	if !ok {
		return nil, nil
	}
	return r, nil
}

func (s *memoryReceiptStore) ForConversation(_ context.Context, userName, convID string) ([]*receipt.Receipt, error) {
	var out []*receipt.Receipt
	for _, r := range s.receipts {
		if r.UserName == userName && r.ConversationID == convID {
			out = append(out, r)
		}
	}
	return out, nil
}

// TestReceiptRecordAndLookup verifies the record-then-lookup path:
// a confirmed mutation is recordable, lookable by its ID, and findable
// by the same (user, conv) scope.
func TestReceiptRecordAndLookup(t *testing.T) {
	ctx := context.Background()
	store := newMemoryReceiptStore()

	args := map[string]any{"object": "event", "calendar": "home", "timezone": "Australia/Sydney"}
	id := receipt.Fingerprint("dave", "conv-A", "calendar_create", args)
	r := &receipt.Receipt{
		ID:             id,
		UserName:       "dave",
		ConversationID: "conv-A",
		ToolName:       "calendar_create",
		Outcome:        receipt.OutcomeConfirmed,
		CreatedAt:      time.Now(),
	}
	if err := store.RecordReceipt(ctx, r); err != nil {
		t.Fatalf("RecordReceipt: %v", err)
	}
	got, err := store.LookupReceipt(ctx, id)
	if err != nil {
		t.Fatalf("LookupReceipt: %v", err)
	}
	if got == nil {
		t.Fatal("LookupReceipt returned nil for existing receipt")
	}
	if got.Outcome != receipt.OutcomeConfirmed {
		t.Errorf("Outcome = %v, want confirmed", got.Outcome)
	}
	if got.UserName != "dave" {
		t.Errorf("UserName = %q, want dave", got.UserName)
	}

	convReceipts, err := store.ForConversation(ctx, "dave", "conv-A")
	if err != nil {
		t.Fatal(err)
	}
	if len(convReceipts) != 1 {
		t.Fatalf("ForConversation returned %d, want 1", len(convReceipts))
	}

	// Cross-user: dave's receipt is invisible to erin.
	otherReceipts, err := store.ForConversation(ctx, "erin", "conv-A")
	if err != nil {
		t.Fatal(err)
	}
	if len(otherReceipts) != 0 {
		t.Errorf("cross-user leak: erin sees %d of dave's receipts", len(otherReceipts))
	}
}

// TestReceiptReplaySuppression verifies that a second attempt to record the
// same receipt (same user, conv, tool, args) returns ErrExists.
func TestReceiptReplaySuppression(t *testing.T) {
	ctx := context.Background()
	store := newMemoryReceiptStore()

	args := map[string]any{"object": "event", "calendar": "work", "timezone": "UTC"}
	id := receipt.Fingerprint("frank", "conv-B", "calendar_update", args)
	r := &receipt.Receipt{
		ID:             id,
		UserName:       "frank",
		ConversationID: "conv-B",
		ToolName:       "calendar_update",
		Outcome:        receipt.OutcomeFailed,
		CreatedAt:      time.Now(),
	}
	if err := store.RecordReceipt(ctx, r); err != nil {
		t.Fatalf("first record: %v", err)
	}
	r2 := &receipt.Receipt{
		ID:             id,
		UserName:       "frank",
		ConversationID: "conv-B",
		ToolName:       "calendar_update",
		Outcome:        receipt.OutcomeConfirmed,
		CreatedAt:      time.Now(),
	}
	if err := store.RecordReceipt(ctx, r2); err != receipt.ErrExists {
		t.Fatalf("replay not suppressed: got %v, want ErrExists", err)
	}
	got, _ := store.LookupReceipt(ctx, id)
	if got.Outcome != receipt.OutcomeFailed {
		t.Errorf("original receipt overwritten: outcome=%v, want failed", got.Outcome)
	}
}

// TestReceiptOutcomeDistinction verifies that confirmed, failed, and unknown
// outcomes are all representable and distinguishable.
func TestReceiptOutcomeDistinction(t *testing.T) {
	outcomes := []receipt.Outcome{receipt.OutcomeConfirmed, receipt.OutcomeFailed, receipt.OutcomeUnknown}
	seen := make(map[receipt.Outcome]bool)
	for _, o := range outcomes {
		if seen[o] {
			t.Fatalf("duplicate outcome value %v", o)
		}
		seen[o] = true
	}
	if len(outcomes) != 3 {
		t.Errorf("want exactly 3 outcome states, got %d", len(outcomes))
	}

	store := newMemoryReceiptStore()
	ctx := context.Background()
	for i, o := range outcomes {
		args := map[string]any{"object": "event", "calendar": "cal", "timezone": "UTC"}
		toolName := "tool" + string(rune('0'+i))
		id := receipt.Fingerprint("user", "conv-x", toolName, args)
		r := &receipt.Receipt{
			ID:             id,
			UserName:       "user",
			ConversationID: "conv-x",
			ToolName:       toolName,
			Outcome:        o,
			CreatedAt:      time.Now(),
		}
		if err := store.RecordReceipt(ctx, r); err != nil {
			t.Fatalf("record outcome %v: %v", o, err)
		}
		got, _ := store.LookupReceipt(ctx, id)
		if got.Outcome != o {
			t.Errorf("outcome %d: got %v, want %v", i, got.Outcome, o)
		}
	}
}

// TestReceiptLookup_NonExistent verifies that looking up a non-existent
// receipt returns (nil, nil) — not an error.
func TestReceiptLookup_NonExistent(t *testing.T) {
	store := newMemoryReceiptStore()
	ctx := context.Background()
	r, err := store.LookupReceipt(ctx, "nonexistent")
	if err != nil {
		t.Fatalf("LookupReceipt for non-existent: %v", err)
	}
	if r != nil {
		t.Fatalf("LookupReceipt for non-existent returned non-nil: %+v", r)
	}
}

// TestReceiptHasReceipt verifies the convenience helper: returns nil for
// unknown receipts and the receipt for known ones.
func TestReceiptHasReceipt(t *testing.T) {
	ctx := context.Background()
	store := newMemoryReceiptStore()
	args := map[string]any{"object": "event", "calendar": "primary", "timezone": "UTC"}
	id := receipt.Fingerprint("gina", "conv-G", "calendar_create", args)
	r := &receipt.Receipt{
		ID: id, UserName: "gina", ConversationID: "conv-G",
		ToolName: "calendar_create",
		Outcome:  receipt.OutcomeConfirmed, CreatedAt: time.Now(),
	}
	if err := store.RecordReceipt(ctx, r); err != nil {
		t.Fatal(err)
	}

	// Known receipt: found.
	got, err := receipt.HasReceipt(ctx, store, "gina", "conv-G", "calendar_create", args)
	if err != nil {
		t.Fatalf("HasReceipt for known: %v", err)
	}
	if got == nil || got.Outcome != receipt.OutcomeConfirmed {
		t.Errorf("HasReceipt for known = %+v, want confirmed", got)
	}

	// Unknown: not found.
	missing, err := receipt.HasReceipt(ctx, store, "gina", "conv-G", "calendar_update", args)
	if err != nil {
		t.Fatalf("HasReceipt for unknown: %v", err)
	}
	if missing != nil {
		t.Errorf("HasReceipt for unknown = %+v, want nil", missing)
	}

	// Cross-user: not found.
	crossUser, err := receipt.HasReceipt(ctx, store, "henry", "conv-G", "calendar_create", args)
	if err != nil {
		t.Fatalf("HasReceipt cross-user: %v", err)
	}
	if crossUser != nil {
		t.Errorf("HasReceipt cross-user = %+v, want nil", crossUser)
	}

	// Nil store: nil, nil.
	gotNil, err := receipt.HasReceipt(ctx, nil, "gina", "conv-G", "calendar_create", args)
	if err != nil || gotNil != nil {
		t.Errorf("HasReceipt with nil store = (%+v, %v), want (nil, nil)", gotNil, err)
	}
}
