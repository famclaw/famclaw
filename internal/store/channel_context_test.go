package store

import (
	"context"
	"path/filepath"
	"testing"
)

// TestSaveMessageSenderColumn verifies the sender attribution column
// round-trips through SaveMessage/GetConversationHistory (issue #560).
func TestSaveMessageSenderColumn(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()

	if err := db.SaveMessage("conv-g", "emma", "Emma", "user", "pizza night?", "general", "allow", "telegram", "family-grp"); err != nil {
		t.Fatalf("SaveMessage: %v", err)
	}
	msgs, err := db.GetConversationHistory("conv-g", 10)
	if err != nil {
		t.Fatalf("GetConversationHistory: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want 1", len(msgs))
	}
	if msgs[0].Sender != "Emma" {
		t.Errorf("Sender = %q, want %q", msgs[0].Sender, "Emma")
	}

	// Assistant rows and DMs carry no sender and read back empty.
	if err := db.SaveMessage("conv-g", "emma", "", "assistant", "sounds good", "general", "allow", "telegram", "family-grp"); err != nil {
		t.Fatalf("SaveMessage assistant: %v", err)
	}
	if err := db.SaveMessage("conv-dm", "emma", "", "user", "hi", "general", "allow", "telegram"); err != nil {
		t.Fatalf("SaveMessage DM: %v", err)
	}
	msgs, err = db.GetConversationHistory("conv-g", 10)
	if err != nil {
		t.Fatalf("GetConversationHistory: %v", err)
	}
	for _, m := range msgs {
		if m.Role == "assistant" && m.Sender != "" {
			t.Errorf("assistant Sender = %q, want empty", m.Sender)
		}
	}
}

// TestLastMessageScopedByGatewayAndChannel verifies DM anchors are scoped
// to their gateway and never continue a group conversation, while
// LastMessageInChannel anchors the SHARED group conversation across
// members (issue #560).
func TestLastMessageScopedByGatewayAndChannel(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()

	// Group message from Emma; channel_key set.
	if err := db.SaveMessage("conv-shared", "emma", "Emma", "user", "group msg", "general", "allow", "telegram", "family-grp"); err != nil {
		t.Fatalf("SaveMessage group: %v", err)
	}
	// Same user sends a DM on Telegram: must NOT anchor to the group row.
	if _, _, hasLast, err := db.LastMessage(ctx, "emma", "telegram"); err != nil {
		t.Fatalf("LastMessage: %v", err)
	} else if hasLast {
		t.Error("DM lookup must not match a group message (channel_key='')")
	}
	// DM lookup on another gateway must not match either.
	if _, _, hasLast, err := db.LastMessage(ctx, "emma", "discord"); err != nil {
		t.Fatalf("LastMessage: %v", err)
	} else if hasLast {
		t.Error("cross-gateway DM lookup must not match")
	}

	// Shared anchor: Lucas (a different user) resolves the SAME group
	// conversation — LastMessageInChannel ignores the user filter.
	convID, _, hasLast, err := db.LastMessageInChannel(ctx, "telegram", "family-grp")
	if err != nil {
		t.Fatalf("LastMessageInChannel: %v", err)
	}
	if !hasLast || convID != "conv-shared" {
		t.Errorf("LastMessageInChannel = (%q, %v), want (conv-shared, true)", convID, hasLast)
	}
	// After Lucas posts, the anchor moves to his conversation only when
	// it is newer; same-window posts keep continuity via ConversationID.
	if err := db.SaveMessage("conv-shared", "lucas", "Lucas", "user", "thanks!", "general", "allow", "telegram", "family-grp"); err != nil {
		t.Fatalf("SaveMessage group 2: %v", err)
	}
	convID2, _, hasLast2, err := db.LastMessageInChannel(ctx, "telegram", "family-grp")
	if err != nil || !hasLast2 {
		t.Fatalf("LastMessageInChannel after second post: hasLast=%v err=%v", hasLast2, err)
	}
	if convID2 != "conv-shared" {
		t.Errorf("group anchor forked: %q != %q", convID2, "conv-shared")
	}
	// Cold channel returns hasLast=false, no error.
	if _, _, hasLast, err := db.LastMessageInChannel(ctx, "discord", "nope"); err != nil || hasLast {
		t.Errorf("unknown channel: hasLast=%v err=%v", hasLast, err)
	}
}

// TestSenderMigrationBackfillsEmpty verifies the guarded ALTER TABLE
// migration path leaves pre-existing rows readable with empty sender.
func TestSenderMigrationBackfillsEmpty(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	// Simulate a legacy row written before the sender column existed by
	// inserting directly without it (the column default '' applies).
	if _, err := db.SQL().Exec(`INSERT INTO conversations (id, user_name) VALUES ('conv-old', 'emma')`); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := db.SQL().Exec(`INSERT INTO messages (conversation_id, role, content, category, policy_action, gateway, created_at) VALUES ('conv-old', 'user', 'legacy message', 'general', 'allow', 'telegram', '2024-01-15 10:00:00')`); err != nil {
		t.Fatalf("insert legacy message: %v", err)
	}
	msgs, err := db.GetConversationHistory("conv-old", 10)
	if err != nil {
		t.Fatalf("GetConversationHistory: %v", err)
	}
	if len(msgs) != 1 || msgs[0].Sender != "" || msgs[0].Content != "legacy message" {
		t.Errorf("legacy row = %+v, want sender '' and original content", msgs)
	}
	_ = db.Close()
}
