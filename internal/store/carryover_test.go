package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// TestSaveMessageRegistersConversation pins the invariant PreviousConversationTail
// relies on (review finding on PR #543): SaveMessage registers the
// conversations row (INSERT OR IGNORE) before inserting the message row, so
// every conversation that has messages also has a conversations row with the
// owning user_name. Without that row the user+gateway join would silently
// drop the messages.
func TestSaveMessageRegistersConversation(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "carry.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.SaveMessage("conv-x", "parent", "", "user", "hello", "", "allow", "telegram"); err != nil {
		t.Fatal(err)
	}

	var userName string
	err = db.SQL().QueryRow(`SELECT user_name FROM conversations WHERE id = ?`, "conv-x").Scan(&userName)
	if err != nil {
		t.Fatalf("SaveMessage must register a conversations row: %v", err)
	}
	if userName != "parent" {
		t.Errorf("conversations.user_name = %q, want %q", userName, "parent")
	}

	// The registered row is what makes the carry-over join resolve: a fresh
	// conversation on the same gateway finds the tail with no extra setup.
	got, err := db.PreviousConversationTail(context.Background(), "parent", "telegram", "", "conv-new", time.Now().Add(-24*time.Hour), 8)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Content != "hello" {
		t.Fatalf("PreviousConversationTail via SaveMessage-registered conversation: got %+v", got)
	}
}
