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
	// Fail-closed arg retention: the stored row must NOT contain the raw
	// args (a credential passed as an argument would otherwise survive in
	// SQLite). The legacy args_json column is written empty.
	var storedArgs string
	if err := db.SQL().QueryRow(`SELECT args_json FROM receipts WHERE id = ?`, id).Scan(&storedArgs); err != nil {
		t.Fatalf("reading raw args_json column: %v", err)
	}
	if storedArgs != "" {
		t.Errorf("stored args_json = %q, want empty (raw args must not be persisted)", storedArgs)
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
		ToolName: "calendar_update",
		Outcome:  receipt.OutcomeFailed, CreatedAt: time.Now().UTC(),
	}
	if err := db.RecordReceipt(ctx, r); err != nil {
		t.Fatalf("first record: %v", err)
	}

	// Replay: same ID, different outcome — must be rejected.
	r2 := &receipt.Receipt{
		ID: id, UserName: "child", ConversationID: "conv-X",
		ToolName: "calendar_update",
		Outcome:  receipt.OutcomeConfirmed, CreatedAt: time.Now().UTC(),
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
		ToolName: "calendar_create",
		Outcome:  receipt.OutcomeConfirmed, CreatedAt: time.Now().UTC(),
	}
	rb := &receipt.Receipt{
		ID: idB, UserName: "bob", ConversationID: "conv-1",
		ToolName: "calendar_create",
		Outcome:  receipt.OutcomeFailed, CreatedAt: time.Now().UTC(),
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
		ToolName: "calendar_create",
		Outcome:  receipt.OutcomeUnknown, CreatedAt: time.Now().UTC(),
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

// TestReceiptMigration_RedactsLegacyArgs is the regression for raw-arg
// retention in existing deployments: receipt rows written before
// fail-closed receipt storage persisted the canonical args JSON verbatim
// (a credential passed as a mutation argument survived in SQLite). The
// startup migration must redact the args_json content of every existing
// row while preserving fingerprint-based replay dedup: the receipt stays
// findable by ID and a second insert of the same ID is still rejected.
func TestReceiptMigration_RedactsLegacyArgs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	ctx := context.Background()
	args := map[string]any{"object": "event", "calendar": "work", "timezone": "UTC", "api_token": "legacy-secret-value"}
	id := receipt.Fingerprint("parent", "conv-1", "calendar_create", args)

	// Seed a legacy DB: one receipt row carrying raw args content, written
	// the old way (verbatim args_json). The redaction migration is
	// marker-gated, so remove the marker this Open stamped to simulate a
	// database that predates the migration.
	legacy, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.SQL().ExecContext(ctx,
		`INSERT INTO receipts (id, user_name, conversation_id, tool_name, args_json, outcome, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, "parent", "conv-1", "calendar_create", `{"api_token":"legacy-secret-value"}`, 1,
		time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.SQL().ExecContext(ctx,
		`DELETE FROM migration_markers WHERE name = 'receipts_args_redacted'`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen: migrate() runs and must redact the legacy args content.
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var storedArgs string
	if err := db.SQL().QueryRowContext(ctx, `SELECT args_json FROM receipts WHERE id = ?`, id).Scan(&storedArgs); err != nil {
		t.Fatalf("reading raw args_json column: %v", err)
	}
	if storedArgs != "" {
		t.Errorf("legacy args_json = %q after migration, want empty (redacted)", storedArgs)
	}

	// The redaction is marker-gated: exactly one marker row records that it
	// ran, so later Opens skip the scan instead of re-scanning the table.
	var markers int
	if err := db.SQL().QueryRowContext(ctx,
		`SELECT count(*) FROM migration_markers WHERE name = 'receipts_args_redacted'`).Scan(&markers); err != nil {
		t.Fatalf("reading migration marker: %v", err)
	}
	if markers != 1 {
		t.Errorf("migration_markers rows = %d, want 1", markers)
	}

	// Fingerprint-based replay dedup survives: the receipt is still
	// findable by ID, and a duplicate insert is still rejected.
	got, err := db.LookupReceipt(ctx, id)
	if err != nil {
		t.Fatalf("LookupReceipt after migration: %v", err)
	}
	if got == nil {
		t.Fatal("receipt disappeared after migration; fingerprint dedup must survive")
	}
	if got.Outcome != receipt.OutcomeConfirmed {
		t.Errorf("Outcome = %v, want confirmed (migration must not alter outcome)", got.Outcome)
	}
	dup := &receipt.Receipt{
		ID: id, UserName: "parent", ConversationID: "conv-1",
		ToolName: "calendar_create",
		Outcome:  receipt.OutcomeConfirmed, CreatedAt: time.Now().UTC(),
	}
	if err := db.RecordReceipt(ctx, dup); !errors.Is(err, receipt.ErrExists) {
		t.Errorf("RecordReceipt after migration = %v, want receipt.ErrExists (replay still deduplicated)", err)
	}

	// Migration is idempotent: a second Open re-runs the redaction and
	// matches nothing.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	got2, err := db2.LookupReceipt(ctx, id)
	if err != nil || got2 == nil {
		t.Fatalf("receipt lost after re-Open: (%+v, %v)", got2, err)
	}
}
