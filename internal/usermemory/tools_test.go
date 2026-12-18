package usermemory

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/store"
)

func TestValidMemoryValue_CountsRunesNotBytes(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  bool
	}{
		{"empty refused", "", false},
		{"ascii at cap accepted", strings.Repeat("a", MaxValueChars), true},
		{"ascii over cap refused", strings.Repeat("a", MaxValueChars+1), false},
		{"multibyte at rune cap accepted", strings.Repeat("é", MaxValueChars), true},
		{"multibyte over rune cap refused", strings.Repeat("é", MaxValueChars+1), false},
		{"emoji at rune cap accepted", strings.Repeat("👍", MaxValueChars), true},
		{"cjk well under cap accepted", strings.Repeat("家", 100), true},
		{"tabs and newlines allowed", "line one\nline two\tfine", true},
		{"control char refused", "bad\x00value", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidMemoryValue(tc.value); got != tc.want {
				t.Errorf("ValidMemoryValue(%d runes, %d bytes) = %v, want %v",
					len([]rune(tc.value)), len(tc.value), got, tc.want)
			}
		})
	}
}

func TestHandleRemember_LengthLimits(t *testing.T) {
	dbPath := "/tmp/usermemory_remember_len_test_" + time.Now().Format("20060102150405") + ".db"
	defer os.Remove(dbPath)

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	s := NewStore(db)
	ctx := context.Background()

	cases := []struct {
		name    string
		label   string
		value   string
		wantOK  bool
		wantSub string
	}{
		{name: "multibyte label at rune cap accepted", label: strings.Repeat("家", MaxLabelChars), value: "ok", wantOK: true},
		{name: "multibyte label over rune cap refused", label: strings.Repeat("家", MaxLabelChars+1), value: "ok", wantSub: fmt.Sprintf("label too long (max %d chars)", MaxLabelChars)},
		{name: "multibyte value at rune cap accepted", label: "coffee", value: strings.Repeat("é", MaxValueChars), wantOK: true},
		{name: "multibyte value over rune cap refused", label: "coffee", value: strings.Repeat("é", MaxValueChars+1), wantSub: fmt.Sprintf("value too long (max %d chars)", MaxValueChars)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := HandleRemember(ctx, s, "alice", "prefs", tc.label, tc.value)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantOK {
				if !strings.HasPrefix(msg, "ok — remembered") {
					t.Fatalf("expected acceptance, got %q", msg)
				}
				return
			}
			if !strings.Contains(msg, tc.wantSub) {
				t.Fatalf("expected %q in message, got %q", tc.wantSub, msg)
			}
		})
	}
}

func TestHandleRemember_RejectsControlChars(t *testing.T) {
	cases := []struct{ name, category, label, value string }{
		{"null in label", "prefs", "co\x00ffee", "black"},
		{"unit separator in value", "prefs", "coffee", "black\x1fsugar"},
		{"control char in category", "pr\x07efs", "coffee", "black"},
		{"control char at start of value", "prefs", "coffee", "\x01black"},
		{"control char at end of value", "prefs", "coffee", "black\x1b"},
		{"control char at start of label", "prefs", "\x02coffee", "black"},
		{"control char at end of category", "prefs\x1f", "coffee", "black"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := HandleRemember(context.Background(), nil, "user1", tc.category, tc.label, tc.value)
			if err != nil {
				t.Fatalf("expected nil error, got %v", err)
			}
			if !strings.Contains(msg, "control character") {
				t.Fatalf("expected control-character rejection, got %q", msg)
			}
		})
	}
}

func TestHandleRecall(t *testing.T) {
	dbPath := "/tmp/usermemory_recall_test_" + time.Now().Format("20060102150405") + ".db"
	defer os.Remove(dbPath)

	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	s := NewStore(db)
	ctx := context.Background()

	// Seed two users: alice has memories, bob has one.
	for _, m := range []*Memory{
		{UserName: "alice", Category: "preferences", Label: "coffee", Value: "black, no sugar"},
		{UserName: "alice", Category: "projects", Label: "website", Value: "building a personal site"},
		{UserName: "bob", Category: "preferences", Label: "coffee", Value: "with milk"},
	} {
		if err := s.UpsertMemory(ctx, m); err != nil {
			t.Fatalf("upsert: %v", err)
		}
	}

	cases := []struct {
		name            string
		userName        string
		category        string
		query           string
		wantEqual       string
		wantContains    []string
		wantNotContains []string
	}{
		{
			name:         "no query lists all grouped",
			userName:     "alice",
			query:        "",
			wantContains: []string{"All memories:", "Preferences:", "coffee: black, no sugar", "Projects:", "website: building a personal site"},
		},
		{
			name:            "query by label returns grouped format",
			userName:        "alice",
			query:           "coffee",
			wantContains:    []string{"All memories:", "Preferences:", "coffee: black, no sugar"},
			wantNotContains: []string{"Projects:", "website", "building a personal site"},
		},
		{
			name:         "query by value returns grouped format",
			userName:     "alice",
			query:        "building",
			wantContains: []string{"All memories:", "Projects:", "website: building a personal site"},
		},
		{
			name:      "query no results without category",
			userName:  "alice",
			query:     "nonexistent",
			wantEqual: fmt.Sprintf("No memories matching %q.", "nonexistent"),
		},
		{
			name:      "query no results with category",
			userName:  "alice",
			category:  "projects",
			query:     "coffee",
			wantEqual: fmt.Sprintf("No memories in category %q matching %q.", "projects", "coffee"),
		},
		{
			name:      "no query no category empty",
			userName:  "nobody",
			query:     "",
			wantEqual: "No memories stored yet.",
		},
		{
			name:      "query no memories for user",
			userName:  "nobody",
			query:     "anything",
			wantEqual: fmt.Sprintf("No memories matching %q.", "anything"),
		},
		{
			name:      "query no memories for user with category",
			userName:  "nobody",
			category:  "projects",
			query:     "anything",
			wantEqual: fmt.Sprintf("No memories in category %q matching %q.", "projects", "anything"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			msg, err := HandleRecall(ctx, s, tc.userName, tc.category, tc.query)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantEqual != "" {
				if msg != tc.wantEqual {
					t.Errorf("expected %q, got %q", tc.wantEqual, msg)
				}
				return
			}
			for _, sub := range tc.wantContains {
				if !strings.Contains(msg, sub) {
					t.Errorf("expected output to contain %q, got %q", sub, msg)
				}
			}
			for _, sub := range tc.wantNotContains {
				if strings.Contains(msg, sub) {
					t.Errorf("expected output to NOT contain %q, got %q", sub, msg)
				}
			}
		})
	}
}
