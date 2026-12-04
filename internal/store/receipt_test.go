package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/receipt"
)

func TestReceiptStore_RecordAndLookup(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "receipt.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	args := map[string]any{"object": "event", "calendar": "work", "timezone": "America/Chicago"}
	id := receipt.Fingerprint("parent", "conv-1", "calendar_create", args)
	r := &receipt.Receipt{
		ID:             id,
		UserName:       "parent",
		ConversationID: "conv-1",
		ToolName:       "calendar_create",
		ArgsJSON:       receipt.CanonicalArgsJSON(args),
		Outcome:        receipt.OutcomeConfirmed,
		CreatedAt:      time.Now().UTC(),
	}
	if err := db.RecordReceipt(ctx, r); err != nil {
		t.Fatalf("RecordReceipt: %v", err)
	}

	got, err := db.LookupReceipt(ctx, id)
	if err != nil {
		t.Fatalf("LookupReceipt: %v", err)
	}
	if got == nil {
		t.Fatal("LookupReceipt returned nil")
	}
	if got.UserName != "parent" || got.ConversationID != "conv-1" || got.ToolName != "calendar_create" {
		t.Errorf("receipt fields mismatch: %+v", got)
	}
	if got.Outcome != receipt.OutcomeConfirmed {
		t.Errorf("Outcome = %v, want confirmed", got.Outcome)
	}
	if got.ArgsJSON != receipt.CanonicalArgsJSON(args) {
		t.Errorf("ArgsJSON = %q, want %q", got.ArgsJSON, receipt.CanonicalArgsJSON(args))
	}
}

func TestReceiptStore_ReplayRejected(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "replay.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	args := map[string]any{"object": "event", "calendar": "shared", "timezone": "UTC"}
	id := receipt.Fingerprint("child", "conv-X", "calendar_update", args)
	r := &receipt.Receipt{
		ID: id, UserName: "child", ConversationID: "conv-X",
		ToolName: "calendar_update", ArgsJSON: receipt.CanonicalArgsJSON(args),
		Outcome: receipt.OutcomeFailed, CreatedAt: time.Now().UTC(),
	}
	if err := db.RecordReceipt(ctx, r); err != nil {
		t.Fatalf("first record: %v", err)
	}

	// Replay: same ID, different outcome — must be rejected.
	r2 := &receipt.Receipt{
		ID: id, UserName: "child", ConversationID: "conv-X",
		ToolName: "calendar_update", ArgsJSON: receipt.CanonicalArgsJSON(args),
		Outcome: receipt.OutcomeConfirmed, CreatedAt: time.Now().UTC(),
	}
	if err := db.RecordReceipt(ctx, r2); !errors.Is(err, receipt.ErrExists) {
		t.Fatalf("replay not rejected: got %v, want ErrExists", err)
	}

	// Original is preserved.
	got, _ := db.LookupReceipt(ctx, id)
	if got.Outcome != receipt.OutcomeFailed {
		t.Errorf("original overwritten: outcome=%v, want failed", got.Outcome)
	}
}

func TestReceiptStore_CrossUserIsolation(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "xuser.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	args := map[string]any{"object": "event", "calendar": "family", "timezone": "Europe/London"}
	idA := receipt.Fingerprint("alice", "conv-1", "calendar_create", args)
	idB := receipt.Fingerprint("bob", "conv-1", "calendar_create", args)

	if idA == idB {
		t.Fatal("precondition: different users must have different receipt IDs")
	}

	ra := &receipt.Receipt{
		ID: idA, UserName: "alice", ConversationID: "conv-1",
		ToolName: "calendar_create", ArgsJSON: receipt.CanonicalArgsJSON(args),
		Outcome: receipt.OutcomeConfirmed, CreatedAt: time.Now().UTC(),
	}
	rb := &receipt.Receipt{
		ID: idB, UserName: "bob", ConversationID: "conv-1",
		ToolName: "calendar_create", ArgsJSON: receipt.CanonicalArgsJSON(args),
		Outcome: receipt.OutcomeFailed, CreatedAt: time.Now().UTC(),
	}
	if err := db.RecordReceipt(ctx, ra); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordReceipt(ctx, rb); err != nil {
		t.Fatal(err)
	}

	// Alice's conversation: only her receipt.
	aliceReceipts, err := db.ForConversation(ctx, "alice", "conv-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(aliceReceipts) != 1 || aliceReceipts[0].ID != idA {
		t.Errorf("alice: got %d receipts, want 1 (ID %s)", len(aliceReceipts), idA)
	}

	// Bob's conversation: only his receipt.
	bobReceipts, err := db.ForConversation(ctx, "bob", "conv-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(bobReceipts) != 1 || bobReceipts[0].ID != idB {
		t.Errorf("bob: got %d receipts, want 1 (ID %s)", len(bobReceipts), idB)
	}

	// Different conversation for alice: empty.
	aliceOther, err := db.ForConversation(ctx, "alice", "conv-2")
	if err != nil {
		t.Fatal(err)
	}
	if len(aliceOther) != 0 {
		t.Errorf("cross-conversation leak: alice conv-2 has %d receipts", len(aliceOther))
	}
}

func TestReceiptStore_UnknownOutcome(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "unknown.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()

	args := map[string]any{"object": "event", "calendar": "primary", "timezone": "UTC"}
	id := receipt.Fingerprint("user1", "conv-U", "calendar_create", args)
	r := &receipt.Receipt{
		ID: id, UserName: "user1", ConversationID: "conv-U",
		ToolName: "calendar_create", ArgsJSON: receipt.CanonicalArgsJSON(args),
		Outcome: receipt.OutcomeUnknown, CreatedAt: time.Now().UTC(),
	}
	if err := db.RecordReceipt(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, _ := db.LookupReceipt(ctx, id)
	if got.Outcome != receipt.OutcomeUnknown {
		t.Errorf("Outcome = %v, want unknown", got.Outcome)
	}
}

func TestReceiptStore_NonExistentLookup(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "none.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	r, err := db.LookupReceipt(context.Background(), "does-not-exist")
	if err != nil {
		t.Fatalf("LookupReceipt for non-existent: %v", err)
	}
	if r != nil {
		t.Fatalf("LookupReceipt for non-existent returned: %+v", r)
	}
}
