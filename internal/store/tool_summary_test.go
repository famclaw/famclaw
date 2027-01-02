package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const toolReceipt = "[Tools executed this turn: generate_image (ok), builtin__send_file (ok)]"

// TestSaveMessageWithToolSummaryRoundTrip pins the persistence contract of
// the tool-execution receipt: SaveMessageWithToolSummary stores it, and
// every read path that feeds LLM context replay (GetConversationHistory,
// PreviousConversationTail) returns it verbatim.
func TestSaveMessageWithToolSummaryRoundTrip(t *testing.T) {
	t.Parallel()
	db, cleanup := newTestDB(t)
	defer cleanup()

	if err := db.SaveMessageWithToolSummary("conv-ts", "parent", "", "assistant", "Here is your image.", "", "allow", "telegram", toolReceipt); err != nil {
		t.Fatalf("SaveMessageWithToolSummary: %v", err)
	}

	history, err := db.GetConversationHistory("conv-ts", 10)
	if err != nil {
		t.Fatalf("GetConversationHistory: %v", err)
	}
	if len(history) != 1 {
		t.Fatalf("history len = %d, want 1", len(history))
	}
	if history[0].ToolSummary != toolReceipt {
		t.Errorf("ToolSummary = %q, want %q", history[0].ToolSummary, toolReceipt)
	}
	if history[0].Content != "Here is your image." {
		t.Errorf("Content = %q, want the untouched assistant text", history[0].Content)
	}

	// The carry-over tail must carry the receipt too: a conversation
	// rollover must not lose the "tools ran" evidence.
	if err := db.SaveMessageWithToolSummary("conv-prev", "parent", "", "assistant", "Earlier work.", "", "allow", "telegram", toolReceipt); err != nil {
		t.Fatalf("seed previous conversation: %v", err)
	}
	tail, err := db.PreviousConversationTail(context.Background(), "parent", "telegram", "", "conv-new", time.Now().Add(-24*time.Hour), 8)
	if err != nil {
		t.Fatalf("PreviousConversationTail: %v", err)
	}
	var found bool
	for _, m := range tail {
		if m.ConversationID == "conv-prev" {
			found = true
			if m.ToolSummary != toolReceipt {
				t.Errorf("carry-over ToolSummary = %q, want %q", m.ToolSummary, toolReceipt)
			}
		}
	}
	if !found {
		t.Error("PreviousConversationTail did not return the seeded previous-conversation row")
	}
}

// TestToolSummaryLegacyAndEmptyRows pins the no-op paths: rows saved
// through the unchanged SaveMessage signature, and rows predating the
// migration (raw INSERT without the column), both read back as "".
func TestToolSummaryLegacyAndEmptyRows(t *testing.T) {
	t.Parallel()

	t.Run("SaveMessage without summary", func(t *testing.T) {
		t.Parallel()
		db, cleanup := newTestDB(t)
		defer cleanup()
		if err := db.SaveMessage("conv-legacy", "parent", "", "assistant", "plain reply", "", "allow", "web"); err != nil {
			t.Fatalf("SaveMessage: %v", err)
		}
		history, err := db.GetConversationHistory("conv-legacy", 10)
		if err != nil {
			t.Fatalf("GetConversationHistory: %v", err)
		}
		if len(history) != 1 || history[0].ToolSummary != "" {
			t.Errorf("legacy SaveMessage row ToolSummary = %q, want empty", history[0].ToolSummary)
		}
	})

	t.Run("pre-migration row", func(t *testing.T) {
		t.Parallel()
		db, cleanup := newTestDB(t)
		defer cleanup()
		// Simulate a deployment that saved the row before the migration:
		// the INSERT omits tool_summary entirely, so the column stays NULL.
		if _, err := db.SQL().Exec(`INSERT OR IGNORE INTO conversations (id, user_name) VALUES ('conv-old', 'parent')`); err != nil {
			t.Fatalf("seed conversations row: %v", err)
		}
		if _, err := db.SQL().Exec(`
			INSERT INTO messages (conversation_id, role, content, category, policy_action, gateway)
			VALUES ('conv-old', 'assistant', 'old reply', '', 'allow', 'telegram')`); err != nil {
			t.Fatalf("seed pre-migration row: %v", err)
		}
		history, err := db.GetConversationHistory("conv-old", 10)
		if err != nil {
			t.Fatalf("GetConversationHistory: %v", err)
		}
		if len(history) != 1 || history[0].ToolSummary != "" {
			t.Errorf("pre-migration row ToolSummary = %q, want empty (NULL normalized)", history[0].ToolSummary)
		}
	})
}

// TestToolSummarySurvivesReopen pins migration idempotence and durability:
// a second Open over the same database file must not fail on the guarded
// ALTER and must keep the stored receipt readable.
func TestToolSummarySurvivesReopen(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "reopen.db")

	db, err := Open(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if err := db.SaveMessageWithToolSummary("conv-r", "parent", "", "assistant", "done", "", "allow", "discord", toolReceipt); err != nil {
		t.Fatalf("SaveMessageWithToolSummary: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	history, err := db2.GetConversationHistory("conv-r", 10)
	if err != nil {
		t.Fatalf("GetConversationHistory after reopen: %v", err)
	}
	if len(history) != 1 || history[0].ToolSummary != toolReceipt {
		t.Errorf("ToolSummary after reopen = %q, want %q", history[0].ToolSummary, toolReceipt)
	}
}

// TestToolSummaryNotSerialized pins the user-facing exclusion: the receipt
// is LLM-context evidence only, so marshaling a Message (the /api/
// conversations path) must never expose it.
func TestToolSummaryNotSerialized(t *testing.T) {
	t.Parallel()
	db, cleanup := newTestDB(t)
	defer cleanup()

	if err := db.SaveMessageWithToolSummary("conv-json", "parent", "", "assistant", "hi", "", "allow", "web", toolReceipt); err != nil {
		t.Fatalf("SaveMessageWithToolSummary: %v", err)
	}
	msgs, err := db.RecentMessagesByUser(context.Background(), "parent", 10)
	if err != nil {
		t.Fatalf("RecentMessagesByUser: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("RecentMessagesByUser len = %d, want 1", len(msgs))
	}
	blob, err := json.Marshal(msgs[0])
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(blob), "Tools executed") || strings.Contains(string(blob), "tool_summary") || strings.Contains(string(blob), "ToolSummary") {
		t.Errorf("Message JSON must not expose the tool receipt, got: %s", blob)
	}
}
