package store

import (
	"testing"
)

// TestConversationSummaryRoundTrip pins the persistence contract for the
// compact conversation summary (issue #549): default is empty, a written
// summary round-trips with its coverage count, and overwriting replaces
// both fields atomically.
func TestConversationSummaryRoundTrip(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()

	if err := db.SaveMessage("conv-sum", "parent", "", "user", "hi", "", "allow", "telegram"); err != nil {
		t.Fatal(err)
	}

	t.Run("default is empty", func(t *testing.T) {
		summary, upto, err := db.ConversationSummary("conv-sum")
		if err != nil {
			t.Fatal(err)
		}
		if summary != "" || upto != 0 {
			t.Errorf("got (%q, %d), want (\"\", 0)", summary, upto)
		}
	})

	t.Run("write round-trips", func(t *testing.T) {
		if err := db.SetConversationSummary("conv-sum", "Hotel confirmed for June 2.", 10); err != nil {
			t.Fatal(err)
		}
		summary, upto, err := db.ConversationSummary("conv-sum")
		if err != nil {
			t.Fatal(err)
		}
		if summary != "Hotel confirmed for June 2." || upto != 10 {
			t.Errorf("got (%q, %d), want (%q, 10)", summary, upto, "Hotel confirmed for June 2.")
		}
	})

	t.Run("overwrite replaces both fields", func(t *testing.T) {
		if err := db.SetConversationSummary("conv-sum", "Updated digest.", 24); err != nil {
			t.Fatal(err)
		}
		summary, upto, err := db.ConversationSummary("conv-sum")
		if err != nil {
			t.Fatal(err)
		}
		if summary != "Updated digest." || upto != 24 {
			t.Errorf("got (%q, %d), want (%q, 24)", summary, upto, "Updated digest.")
		}
	})

	t.Run("unknown conversation is a no-op", func(t *testing.T) {
		summary, upto, err := db.ConversationSummary("conv-missing")
		if err != nil {
			t.Fatal(err)
		}
		if summary != "" || upto != 0 {
			t.Errorf("got (%q, %d), want (\"\", 0)", summary, upto)
		}
		if err := db.SetConversationSummary("conv-missing", "x", 1); err != nil {
			t.Fatal(err)
		}
	})
}

// TestConversationMessageCount pins the total-message count used to decide
// when the verbatim window has overflowed.
func TestConversationMessageCount(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()

	n, err := db.ConversationMessageCount("conv-empty")
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("empty conversation count = %d, want 0", n)
	}

	for i := 0; i < 5; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		if err := db.SaveMessage("conv-count", "parent", "", role, "msg", "", "allow", "telegram"); err != nil {
			t.Fatal(err)
		}
	}
	n, err = db.ConversationMessageCount("conv-count")
	if err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Errorf("count = %d, want 5", n)
	}
}

// TestConversationMessagesRange pins the chronological raw-offset range used
// for incremental summary ingestion, including the exclusion of messages
// recorded under non-allow policy actions.
func TestConversationMessagesRange(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()

	seed := []struct{ role, content, action string }{
		{"user", "first", "allow"},
		{"assistant", "second", "allow"},
		{"user", "forbidden", "block"},
		{"assistant", "fourth", "allow"},
		{"user", "fifth", ""},
	}
	for _, s := range seed {
		if err := db.SaveMessage("conv-range", "parent", "", s.role, s.content, "", s.action, "telegram"); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name          string
		offset, limit int
		want          []string
	}{
		{name: "full range skips gated", offset: 0, limit: 10, want: []string{"first", "second", "fourth", "fifth"}},
		{name: "offset skips leading raw messages", offset: 2, limit: 10, want: []string{"fourth", "fifth"}},
		{name: "limit bounds the batch", offset: 0, limit: 2, want: []string{"first", "second"}},
		{name: "offset past the end is empty", offset: 9, limit: 2, want: nil},
		{name: "non-positive limit is empty", offset: 0, limit: 0, want: nil},
		{name: "negative offset clamps", offset: -1, limit: 1, want: []string{"first"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			msgs, err := db.ConversationMessagesRange("conv-range", tc.offset, tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			if len(msgs) != len(tc.want) {
				t.Fatalf("got %d messages, want %d", len(msgs), len(tc.want))
			}
			for i, m := range msgs {
				if m.Content != tc.want[i] {
					t.Errorf("msg[%d] = %q, want %q", i, m.Content, tc.want[i])
				}
			}
		})
	}
}

// TestConversationSummaryMigrationLegacyRow verifies a conversations row
// created before the summary columns exists still reads as ("", 0) — the
// ALTER guards keep legacy deployments on the no-op path.
func TestConversationSummaryMigrationLegacyRow(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()

	if _, err := db.SQL().Exec(`INSERT INTO conversations (id, user_name) VALUES ('conv-legacy', 'parent')`); err != nil {
		t.Fatal(err)
	}
	summary, upto, err := db.ConversationSummary("conv-legacy")
	if err != nil {
		t.Fatal(err)
	}
	if summary != "" || upto != 0 {
		t.Errorf("legacy row got (%q, %d), want (\"\", 0)", summary, upto)
	}
}
