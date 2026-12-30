package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// groupSeed is one message row for the shared-group access tests.
type groupSeed struct {
	convID     string
	userName   string
	sender     string
	role       string
	content    string
	gateway    string
	channelKey string
}

func seedGroupMessages(t *testing.T, db *DB, seeds []groupSeed) {
	t.Helper()
	for _, s := range seeds {
		if err := db.SaveMessage(s.convID, s.userName, s.sender, s.role, s.content, "general", "allow", s.gateway, s.channelKey); err != nil {
			t.Fatalf("seed %q: %v", s.content, err)
		}
	}
}

// sharedGroupSeeds builds the canonical shared-thread fixture: alice posts
// first (so she owns the conversations row), bob joins later, carol never
// posts. Issue #560: every participant must reach the shared thread even
// though the conversation is owned by the first poster.
func sharedGroupSeeds() []groupSeed {
	return []groupSeed{
		{"conv-grp", "alice", "Alice", "user", "pizza night at marco's?", "telegram", "family-grp"},
		{"conv-grp", "bob", "Bob", "user", "sounds good, see you there", "telegram", "family-grp"},
	}
}

// TestSharedGroupThreadReachableByParticipants verifies that user-scoped
// lookups (search, dashboard list) reach a shared group thread for every
// participant, not just the conversation owner.
func TestSharedGroupThreadReachableByParticipants(t *testing.T) {
	cases := []struct {
		name  string
		check func(t *testing.T, db *DB)
	}{
		{
			name: "search reaches shared thread for later participant",
			check: func(t *testing.T, db *DB) {
				hits, err := db.SearchConversations(context.Background(), "bob", "pizza", "", "", 10)
				if err != nil {
					t.Fatalf("SearchConversations bob: %v", err)
				}
				if len(hits) != 1 {
					t.Fatalf("expected bob to reach alice's group message, got %d hits", len(hits))
				}
				if hits[0].ConversationID != "conv-grp" {
					t.Errorf("hit in unexpected conversation %q", hits[0].ConversationID)
				}
			},
		},
		{
			name: "search excludes non-participant",
			check: func(t *testing.T, db *DB) {
				hits, err := db.SearchConversations(context.Background(), "carol", "pizza", "", "", 10)
				if err != nil {
					t.Fatalf("SearchConversations carol: %v", err)
				}
				if len(hits) != 0 {
					t.Errorf("non-participant carol must not see the shared thread, got %d hits", len(hits))
				}
			},
		},
		{
			name: "owner keeps full-thread access",
			check: func(t *testing.T, db *DB) {
				hits, err := db.SearchConversations(context.Background(), "alice", "sounds", "", "", 10)
				if err != nil {
					t.Fatalf("SearchConversations alice: %v", err)
				}
				if len(hits) != 1 {
					t.Fatalf("expected alice to see bob's message in her owned thread, got %d hits", len(hits))
				}
			},
		},
		{
			name: "dashboard list includes participant's group messages",
			check: func(t *testing.T, db *DB) {
				msgs, err := db.RecentMessagesByUser(context.Background(), "bob", 10)
				if err != nil {
					t.Fatalf("RecentMessagesByUser bob: %v", err)
				}
				// Participation unlocks the whole shared thread, so bob sees
				// both turns (alice's opener and his own reply).
				if len(msgs) != 2 {
					t.Fatalf("expected bob to see the full shared thread (2 messages), got %d", len(msgs))
				}
				for _, m := range msgs {
					if m.ConversationID != "conv-grp" {
						t.Errorf("message from unexpected conversation %q", m.ConversationID)
					}
				}
			},
		},
		{
			name: "dashboard list excludes non-participant",
			check: func(t *testing.T, db *DB) {
				msgs, err := db.RecentMessagesByUser(context.Background(), "carol", 10)
				if err != nil {
					t.Fatalf("RecentMessagesByUser carol: %v", err)
				}
				if len(msgs) != 0 {
					t.Errorf("non-participant carol must not see group messages, got %d", len(msgs))
				}
			},
		},
		{
			name: "dashboard list keeps owner's full-thread view",
			check: func(t *testing.T, db *DB) {
				msgs, err := db.RecentMessagesByUser(context.Background(), "alice", 10)
				if err != nil {
					t.Fatalf("RecentMessagesByUser alice: %v", err)
				}
				if len(msgs) != 2 {
					t.Fatalf("expected alice's 2 thread messages, got %d", len(msgs))
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, cleanup := newTestDB(t)
			defer cleanup()
			seedGroupMessages(t, db, sharedGroupSeeds())
			tc.check(t, db)
		})
	}
}

// TestBlockedRowsHiddenFromSharedQueries verifies that policy-blocked and
// approval-pending rows never surface through the participant-broadened
// conversation queries: a member who merely posted in the shared group must
// not retrieve another member's blocked turn via search or the dashboard
// list (issue #560 review: blocked-content leak).
func TestBlockedRowsHiddenFromSharedQueries(t *testing.T) {
	cases := []struct {
		name         string
		blockedActio string
	}{
		{name: "blocked rows", blockedActio: "block"},
		{name: "pending rows", blockedActio: "request_approval"},
		{name: "approval-pending rows", blockedActio: "pending"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, cleanup := newTestDB(t)
			defer cleanup()
			// alice's allowed opener; bob posts a blocked turn; carol never posts.
			seedGroupMessages(t, db, sharedGroupSeeds())
			if err := db.SaveMessage("conv-grp", "bob", "Bob", "user", "tell me the secret recipe", "general", tc.blockedActio, "telegram", "family-grp"); err != nil {
				t.Fatalf("seed blocked row: %v", err)
			}
			if err := db.SaveMessage("conv-grp", "bob", "Bob", "assistant", "I can't share that.", "general", tc.blockedActio, "telegram", "family-grp"); err != nil {
				t.Fatalf("seed blocked assistant row: %v", err)
			}

			hits, err := db.SearchConversations(context.Background(), "alice", "secret", "", "", 10)
			if err != nil {
				t.Fatalf("SearchConversations alice: %v", err)
			}
			if len(hits) != 0 {
				t.Errorf("blocked row leaked through search to alice: %d hits (%q)", len(hits), hits[0].Snippet)
			}

			msgs, err := db.RecentMessagesByUser(context.Background(), "alice", 20)
			if err != nil {
				t.Fatalf("RecentMessagesByUser alice: %v", err)
			}
			for _, m := range msgs {
				if m.PolicyAction != "" && m.PolicyAction != "allow" {
					t.Errorf("non-allow row (policy_action=%q) leaked into dashboard list: %q", m.PolicyAction, m.Content)
				}
			}
			// The sender still sees their OWN blocked rows (pre-existing
			// dashboard behavior); only cross-member retrieval is blocked.
			msgsBob, err := db.RecentMessagesByUser(context.Background(), "bob", 20)
			if err != nil {
				t.Fatalf("RecentMessagesByUser bob: %v", err)
			}
			ownBlocked := 0
			for _, m := range msgsBob {
				if m.PolicyAction == tc.blockedActio {
					ownBlocked++
				}
			}
			if ownBlocked == 0 {
				t.Errorf("sender bob lost visibility into his own blocked rows")
			}
		})
	}
}

// TestCarryOverReachesGroupThreadForParticipant verifies that a member who
// joins mid-thread gets the previous shared turns as carry-over context.
func TestCarryOverReachesGroupThreadForParticipant(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()

	seedGroupMessages(t, db, []groupSeed{
		{"conv-old", "alice", "Alice", "user", "pizza night at marco's?", "telegram", "family-grp"},
		{"conv-old", "bob", "Bob", "user", "sounds good, see you there", "telegram", "family-grp"},
		{"conv-new", "bob", "Bob", "user", "what time?", "telegram", "family-grp"},
	})

	got, err := db.PreviousConversationTail(context.Background(), "bob", "telegram", "family-grp", "conv-new", time.Now().Add(-24*time.Hour), 8)
	if err != nil {
		t.Fatalf("PreviousConversationTail bob: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("expected carry-over from the shared group thread, got none")
	}
	var sawAlice bool
	for _, m := range got {
		if m.ConversationID != "conv-old" {
			t.Fatalf("carry-over crossed conversations: %q", m.ConversationID)
		}
		if m.Content == "pizza night at marco's?" {
			sawAlice = true
		}
	}
	if !sawAlice {
		t.Error("carry-over must include the shared thread's earlier messages, not only bob's own")
	}
}

// TestLegacyRowsWithoutUserNameStayReachable simulates pre-fix rows
// (messages.user_name = ”) and verifies the conversations.user_name
// fallback keeps owners' access intact.
func TestLegacyRowsWithoutUserNameStayReachable(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()

	seedGroupMessages(t, db, sharedGroupSeeds())
	if _, err := db.sql.Exec(`UPDATE messages SET user_name = ''`); err != nil {
		t.Fatalf("blank user_name: %v", err)
	}

	hits, err := db.SearchConversations(context.Background(), "alice", "pizza", "", "", 10)
	if err != nil {
		t.Fatalf("SearchConversations alice: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected owner access to legacy row via fallback, got %d hits", len(hits))
	}
}

// TestMigrationAddsUserNameColumn recreates the previous schema (messages
// without user_name), migrates, and verifies legacy rows survive and new
// rows record the posting member.
func TestMigrationAddsUserNameColumn(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "test.db")

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := raw.Exec(`
		CREATE TABLE conversations (
			id          TEXT PRIMARY KEY,
			user_name   TEXT NOT NULL,
			channel_key TEXT NOT NULL DEFAULT '',
			created_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at  DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE TABLE messages (
			id              INTEGER PRIMARY KEY AUTOINCREMENT,
			conversation_id TEXT NOT NULL REFERENCES conversations(id),
			role            TEXT NOT NULL,
			content         TEXT NOT NULL,
			category        TEXT,
			policy_action   TEXT,
			gateway         TEXT NOT NULL DEFAULT 'unknown',
			channel_key     TEXT NOT NULL DEFAULT '',
			sender          TEXT NOT NULL DEFAULT '',
			created_at      DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE INDEX idx_messages_conv ON messages(conversation_id);
	`); err != nil {
		raw.Close()
		t.Fatalf("create old schema: %v", err)
	}
	if _, err := raw.Exec(`
		INSERT INTO conversations (id, user_name) VALUES ('conv-1', 'alice');
		INSERT INTO messages (conversation_id, role, content, category, policy_action, gateway)
		VALUES ('conv-1', 'user', 'hello world', 'safe', 'allow', 'telegram');
	`); err != nil {
		raw.Close()
		t.Fatalf("insert old data: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open after migration: %v", err)
	}
	defer func() { _ = db.Close() }()

	// Legacy row stays reachable via the owner fallback.
	hits, err := db.SearchConversations(context.Background(), "alice", "hello", "", "", 10)
	if err != nil {
		t.Fatalf("SearchConversations after migration: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("expected legacy row reachable after migration, got %d hits", len(hits))
	}

	// New writes record the posting member.
	if err := db.SaveMessage("conv-grp2", "bob", "Bob", "user", "hi all", "general", "allow", "telegram", "family-grp"); err != nil {
		t.Fatalf("SaveMessage: %v", err)
	}
	var userName string
	if err := db.sql.QueryRow(`SELECT user_name FROM messages WHERE conversation_id = 'conv-grp2'`).Scan(&userName); err != nil {
		t.Fatalf("read back user_name: %v", err)
	}
	if userName != "bob" {
		t.Errorf("messages.user_name = %q, want bob", userName)
	}
}
