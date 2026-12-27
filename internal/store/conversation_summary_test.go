package store

import (
	"testing"
	"time"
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

// TestSummaryBackoff pins the consecutive-failure backoff contract: each
// recorded failure pushes the next attempt further out (exponential, capped),
// a successful save clears the window, and an unknown conversation is never
// suppressed.
func TestSummaryBackoff(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()

	base := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	if err := db.SaveMessage("conv-bo", "parent", "", "user", "hi", "", "allow", "telegram"); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMessage("conv-bo2", "parent", "", "user", "hi", "", "allow", "telegram"); err != nil {
		t.Fatal(err)
	}

	t.Run("unknown conversation is never suppressed", func(t *testing.T) {
		suppressed, err := db.SummaryRefreshSuppressed("conv-nope", base)
		if err != nil {
			t.Fatal(err)
		}
		if suppressed {
			t.Error("unknown conversation must not be suppressed")
		}
		if err := db.RecordSummaryFailure("conv-nope", base); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("first failure suppresses for one base interval", func(t *testing.T) {
		if err := db.RecordSummaryFailure("conv-bo", base); err != nil {
			t.Fatal(err)
		}
		suppressed, err := db.SummaryRefreshSuppressed("conv-bo", base.Add(summaryBackoffBase-time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if !suppressed {
			t.Error("expected suppression inside the first backoff window")
		}
		suppressed, err = db.SummaryRefreshSuppressed("conv-bo", base.Add(summaryBackoffBase))
		if err != nil {
			t.Fatal(err)
		}
		if suppressed {
			t.Error("expected no suppression once the window elapses")
		}
	})

	t.Run("consecutive failures stretch the interval, capped", func(t *testing.T) {
		for i := 2; i <= 20; i++ {
			if err := db.RecordSummaryFailure("conv-bo2", base); err != nil {
				t.Fatal(err)
			}
		}
		// 20 failures: uncapped delay would be 40m, capped at 30m.
		suppressed, err := db.SummaryRefreshSuppressed("conv-bo2", base.Add(30*time.Minute-time.Second))
		if err != nil {
			t.Fatal(err)
		}
		if !suppressed {
			t.Error("expected suppression inside the capped backoff window")
		}
		suppressed, err = db.SummaryRefreshSuppressed("conv-bo2", base.Add(30*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if suppressed {
			t.Error("expected no suppression at the cap boundary")
		}
	})

	t.Run("successful save clears the window", func(t *testing.T) {
		if err := db.SetConversationSummary("conv-bo", "digest", 5); err != nil {
			t.Fatal(err)
		}
		suppressed, err := db.SummaryRefreshSuppressed("conv-bo", base)
		if err != nil {
			t.Fatal(err)
		}
		if suppressed {
			t.Error("a successful summary save must clear the backoff")
		}
	})
}
