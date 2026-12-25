package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/receipt"
)

func openFeedbackDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "feedback.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// seedAnswer stores an assistant message and returns its id.
func seedAnswer(t *testing.T, db *DB, convID, userName, content string) int64 {
	t.Helper()
	if err := db.SaveMessage(convID, userName, "", "assistant", content, "", "allow", "web"); err != nil {
		t.Fatalf("SaveMessage: %v", err)
	}
	m, err := db.LatestAssistantMessage(context.Background(), userName, convID)
	if err != nil {
		t.Fatalf("LatestAssistantMessage: %v", err)
	}
	if m == nil {
		t.Fatal("seeded assistant message not found")
	}
	return m.ID
}

func feedbackEntry(t *testing.T, db *DB, messageID int64) *FeedbackEntry {
	t.Helper()
	entries, err := db.RecentAnswerFeedback(context.Background(), 100)
	if err != nil {
		t.Fatalf("RecentAnswerFeedback: %v", err)
	}
	for _, e := range entries {
		if e.MessageID == messageID {
			return e
		}
	}
	return nil
}

func TestRecordAnswerFeedback(t *testing.T) {
	note := receipt.UnverifiedResultNote
	stuck := "I caught myself repeating an earlier answer without re-verifying it — I can't confirm the current state right now. Ask me to re-check, or verify manually."

	cases := []struct {
		name           string
		userName       string
		seedUser       string
		seedRole       string
		content        string
		messageIDHack  int64 // non-zero: rate this id instead of seeding
		rating         string
		signals        FeedbackSignals
		receipts       []*receipt.Receipt
		wantErr        string
		wantRating     string
		wantProvenance bool
		wantGuard      bool
		wantReceipt    string
		wantToolFails  int
	}{
		{
			name:       "up rating on a plain answer",
			userName:   "alice",
			content:    "The library closes at 9.",
			rating:     RatingUp,
			wantRating: RatingUp,
		},
		{
			name:          "down rating carries caller signals",
			userName:      "alice",
			content:       "Wrong hour.",
			rating:        RatingDown,
			signals:       FeedbackSignals{RepeatGuardHit: true, ToolFailuresSince: 3},
			wantRating:    RatingDown,
			wantGuard:     true,
			wantToolFails: 3,
		},
		{
			name:           "provenance disclosure in the answer is detected",
			userName:       "alice",
			content:        note + "\n\n" + "I could not confirm the reservation.",
			rating:         RatingDown,
			wantRating:     RatingDown,
			wantProvenance: true,
		},
		{
			name:           "provenance disclosure tolerates leading whitespace",
			userName:       "alice",
			content:        "   " + note + "\n\n" + "I could not confirm the reservation.",
			rating:         RatingDown,
			wantRating:     RatingDown,
			wantProvenance: true,
		},
		{
			name:       "repeat-guard stuck message flagged by caller signal",
			userName:   "alice",
			content:    stuck,
			rating:     RatingDown,
			signals:    FeedbackSignals{RepeatGuardHit: true},
			wantRating: RatingDown,
			wantGuard:  true,
		},
		{
			name:     "invalid rating is rejected",
			userName: "alice",
			content:  "hi",
			rating:   "sideways",
			wantErr:  "invalid rating",
		},
		{
			name:          "missing message is rejected",
			userName:      "alice",
			rating:        RatingUp,
			messageIDHack: -1,
			wantErr:       "not found",
		},
		{
			name:     "non-assistant message is rejected",
			userName: "alice",
			seedRole: "user",
			rating:   RatingUp,
			wantErr:  "not an assistant answer",
		},
		{
			name:     "cross-user rating is rejected",
			userName: "bob",
			seedUser: "alice",
			content:  "alice's answer",
			rating:   RatingUp,
			wantErr:  "outside bob's conversations",
		},
		{
			name:        "latest receipt outcome is snapshotted (failed)",
			userName:    "alice",
			content:     "The event was not created.",
			rating:      RatingDown,
			receipts:    []*receipt.Receipt{{ID: "r1", UserName: "alice", ConversationID: "conv-1", ToolName: "calendar_create", Outcome: receipt.OutcomeFailed, CreatedAt: time.Now().UTC()}},
			wantRating:  RatingDown,
			wantReceipt: "failed",
		},
		{
			name:     "newest receipt wins (confirmed after failed)",
			userName: "alice",
			content:  "Done.",
			rating:   RatingUp,
			receipts: []*receipt.Receipt{
				{ID: "r1", UserName: "alice", ConversationID: "conv-1", ToolName: "calendar_create", Outcome: receipt.OutcomeFailed, CreatedAt: time.Now().UTC()},
				{ID: "r2", UserName: "alice", ConversationID: "conv-1", ToolName: "calendar_update", Outcome: receipt.OutcomeConfirmed, CreatedAt: time.Now().UTC().Add(time.Second)},
			},
			wantRating:  RatingUp,
			wantReceipt: "confirmed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := openFeedbackDB(t)
			ctx := context.Background()

			seedUser := tc.seedUser
			if seedUser == "" {
				seedUser = tc.userName
			}
			var messageID int64
			switch {
			case tc.messageIDHack != 0:
				messageID = tc.messageIDHack
			case tc.seedRole == "user":
				if err := db.SaveMessage("conv-1", seedUser, "", "user", "question", "", "", "web"); err != nil {
					t.Fatalf("SaveMessage user: %v", err)
				}
				msgs, err := db.GetConversationHistory("conv-1", 10)
				if err != nil {
					t.Fatalf("GetConversationHistory: %v", err)
				}
				messageID = msgs[0].ID
			case tc.content != "":
				messageID = seedAnswer(t, db, "conv-1", seedUser, tc.content)
			default:
				t.Fatal("test case misconfigured")
			}

			for _, r := range tc.receipts {
				if err := db.RecordReceipt(ctx, r); err != nil {
					t.Fatalf("RecordReceipt: %v", err)
				}
			}

			err := db.RecordAnswerFeedback(ctx, tc.userName, messageID, tc.rating, tc.signals)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("err = nil, want containing %q", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				if e := feedbackEntry(t, db, messageID); e != nil {
					t.Fatalf("ledger row written despite error: %+v", e)
				}
				return
			}
			if err != nil {
				t.Fatalf("RecordAnswerFeedback: %v", err)
			}
			e := feedbackEntry(t, db, messageID)
			if e == nil {
				t.Fatal("no ledger row recorded")
			}
			if e.Rating != tc.wantRating {
				t.Errorf("rating = %q, want %q", e.Rating, tc.wantRating)
			}
			if e.ProvenanceHit != tc.wantProvenance {
				t.Errorf("provenance_hit = %v, want %v", e.ProvenanceHit, tc.wantProvenance)
			}
			if e.RepeatGuardHit != tc.wantGuard {
				t.Errorf("repeat_guard_hit = %v, want %v", e.RepeatGuardHit, tc.wantGuard)
			}
			if e.ReceiptOutcome != tc.wantReceipt {
				t.Errorf("receipt_outcome = %q, want %q", e.ReceiptOutcome, tc.wantReceipt)
			}
			if e.ToolFailuresSince != tc.wantToolFails {
				t.Errorf("tool_failures_since = %d, want %d", e.ToolFailuresSince, tc.wantToolFails)
			}
			if e.UserName != tc.userName {
				t.Errorf("user_name = %q, want %q", e.UserName, tc.userName)
			}
			if e.ConversationID == "" {
				t.Error("conversation_id is empty")
			}
		})
	}
}

func TestRecordAnswerFeedback_RerateReplacesRow(t *testing.T) {
	db := openFeedbackDB(t)
	ctx := context.Background()
	messageID := seedAnswer(t, db, "conv-1", "alice", "The library closes at 9.")

	if err := db.RecordAnswerFeedback(ctx, "alice", messageID, RatingUp, FeedbackSignals{}); err != nil {
		t.Fatalf("first rating: %v", err)
	}
	if err := db.RecordAnswerFeedback(ctx, "alice", messageID, RatingDown, FeedbackSignals{ToolFailuresSince: 2}); err != nil {
		t.Fatalf("re-rating: %v", err)
	}

	entries, err := db.RecentAnswerFeedback(ctx, 100)
	if err != nil {
		t.Fatalf("RecentAnswerFeedback: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("ledger rows = %d, want 1 (re-rating must replace)", len(entries))
	}
	if entries[0].Rating != RatingDown || entries[0].ToolFailuresSince != 2 {
		t.Errorf("entry = %+v, want down with 2 tool failures", entries[0])
	}

	summary, err := db.AnswerFeedbackSummary(ctx)
	if err != nil {
		t.Fatalf("AnswerFeedbackSummary: %v", err)
	}
	if summary.Total != 1 || summary.Downs != 1 || summary.Ups != 0 {
		t.Errorf("summary = %+v, want 1 total / 1 down / 0 up", summary)
	}
}

func TestAnswerFeedbackSummary_Empty(t *testing.T) {
	db := openFeedbackDB(t)
	summary, err := db.AnswerFeedbackSummary(context.Background())
	if err != nil {
		t.Fatalf("AnswerFeedbackSummary: %v", err)
	}
	if summary.Total != 0 || summary.DownRate != 0 {
		t.Errorf("summary = %+v, want zeroed", summary)
	}
}

func TestAnswerFeedbackSummary_CorrelationCounters(t *testing.T) {
	db := openFeedbackDB(t)
	ctx := context.Background()

	up := seedAnswer(t, db, "conv-a", "alice", "fine")
	downProv := seedAnswer(t, db, "conv-b", "alice", receipt.UnverifiedResultNote+"\n\nunverified")
	downGuard := seedAnswer(t, db, "conv-c", "alice", "stuck")
	downFail := seedAnswer(t, db, "conv-d", "alice", "failed receipt conversation")

	if err := db.RecordAnswerFeedback(ctx, "alice", up, RatingUp, FeedbackSignals{}); err != nil {
		t.Fatalf("up: %v", err)
	}
	if err := db.RecordAnswerFeedback(ctx, "alice", downProv, RatingDown, FeedbackSignals{}); err != nil {
		t.Fatalf("downProv: %v", err)
	}
	if err := db.RecordAnswerFeedback(ctx, "alice", downGuard, RatingDown, FeedbackSignals{RepeatGuardHit: true}); err != nil {
		t.Fatalf("downGuard: %v", err)
	}
	if err := db.RecordReceipt(ctx, &receipt.Receipt{ID: "rf1", UserName: "alice", ConversationID: "conv-d", ToolName: "t", Outcome: receipt.OutcomeFailed, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("RecordReceipt: %v", err)
	}
	if err := db.RecordAnswerFeedback(ctx, "alice", downFail, RatingDown, FeedbackSignals{ToolFailuresSince: 1}); err != nil {
		t.Fatalf("downFail: %v", err)
	}

	summary, err := db.AnswerFeedbackSummary(ctx)
	if err != nil {
		t.Fatalf("AnswerFeedbackSummary: %v", err)
	}
	want := FeedbackSummary{
		Total: 4, Ups: 1, Downs: 3, DownRate: 0.75,
		DownProvenanceHits: 1, DownRepeatGuardHits: 1,
		DownReceiptFailed: 1, DownToolFailures: 1,
	}
	if *summary != want {
		t.Errorf("summary = %+v, want %+v", *summary, want)
	}
}

func TestLatestAssistantMessage(t *testing.T) {
	db := openFeedbackDB(t)
	ctx := context.Background()

	got, err := db.LatestAssistantMessage(ctx, "alice", "conv-empty")
	if err != nil {
		t.Fatalf("LatestAssistantMessage: %v", err)
	}
	if got != nil {
		t.Errorf("message = %+v, want nil for unknown conversation", got)
	}

	first := seedAnswer(t, db, "conv-1", "alice", "first")
	second := seedAnswer(t, db, "conv-1", "alice", "second")
	if first == second {
		t.Fatal("expected distinct message ids")
	}
	got, err = db.LatestAssistantMessage(ctx, "alice", "conv-1")
	if err != nil {
		t.Fatalf("LatestAssistantMessage: %v", err)
	}
	if got == nil || got.ID != second {
		t.Fatalf("latest = %+v, want message %d", got, second)
	}

	// Cross-user scope: bob never sees alice's conversation.
	got, err = db.LatestAssistantMessage(ctx, "bob", "conv-1")
	if err != nil {
		t.Fatalf("LatestAssistantMessage bob: %v", err)
	}
	if got != nil {
		t.Errorf("bob resolved %+v, want nil (cross-user scope)", got)
	}
}

func TestLatestUserMessageBefore(t *testing.T) {
	db := openFeedbackDB(t)
	ctx := context.Background()

	got, err := db.LatestUserMessageBefore(ctx, "alice", "conv-empty", 10)
	if err != nil {
		t.Fatalf("LatestUserMessageBefore: %v", err)
	}
	if got != nil {
		t.Errorf("message = %+v, want nil for unknown conversation", got)
	}

	saveQuestion := func(convID, userName, content string) int64 {
		t.Helper()
		if err := db.SaveMessage(convID, userName, "", "user", content, "", "", "web"); err != nil {
			t.Fatalf("SaveMessage: %v", err)
		}
		var id int64
		if err := db.SQL().QueryRowContext(ctx,
			`SELECT id FROM messages WHERE conversation_id = ? AND role = 'user' ORDER BY id DESC LIMIT 1`,
			convID).Scan(&id); err != nil {
			t.Fatalf("resolving user message id: %v", err)
		}
		return id
	}

	q1 := saveQuestion("conv-1", "alice", "first question")
	seedAnswer(t, db, "conv-1", "alice", "first answer")
	q2 := saveQuestion("conv-1", "alice", "second question")
	a2 := seedAnswer(t, db, "conv-1", "alice", "second answer")

	cases := []struct {
		name     string
		userName string
		convID   string
		beforeID int64
		wantID   int64 // 0 means (nil, nil)
	}{
		{
			name:     "picks the newest question before the rated answer",
			userName: "alice", convID: "conv-1", beforeID: a2, wantID: q2,
		},
		{
			name:     "strictly-before excludes the boundary row itself",
			userName: "alice", convID: "conv-1", beforeID: q2, wantID: q1,
		},
		{
			name:     "no earlier question returns nil",
			userName: "alice", convID: "conv-1", beforeID: q1, wantID: 0,
		},
		{
			name:     "id at or below every row returns nil",
			userName: "alice", convID: "conv-1", beforeID: 1, wantID: 0,
		},
		{
			name:     "cross-user scope returns nil",
			userName: "bob", convID: "conv-1", beforeID: a2, wantID: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := db.LatestUserMessageBefore(ctx, tc.userName, tc.convID, tc.beforeID)
			if err != nil {
				t.Fatalf("LatestUserMessageBefore: %v", err)
			}
			if tc.wantID == 0 {
				if got != nil {
					t.Errorf("message = %+v, want nil", got)
				}
				return
			}
			if got == nil || got.ID != tc.wantID {
				t.Errorf("message = %+v, want id %d", got, tc.wantID)
			}
		})
	}
}

func TestRecentAnswerFeedback_OrderAndLimit(t *testing.T) {
	db := openFeedbackDB(t)
	ctx := context.Background()

	var ids []int64
	for _, conv := range []string{"c1", "c2", "c3"} {
		id := seedAnswer(t, db, conv, "alice", "answer")
		if err := db.RecordAnswerFeedback(ctx, "alice", id, RatingUp, FeedbackSignals{}); err != nil {
			t.Fatalf("record: %v", err)
		}
		ids = append(ids, id)
	}

	entries, err := db.RecentAnswerFeedback(ctx, 2)
	if err != nil {
		t.Fatalf("RecentAnswerFeedback: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2 (limit)", len(entries))
	}
	if entries[0].MessageID != ids[2] || entries[1].MessageID != ids[1] {
		t.Errorf("order = [%d %d], want newest first [%d %d]",
			entries[0].MessageID, entries[1].MessageID, ids[2], ids[1])
	}

	capped, err := db.RecentAnswerFeedback(ctx, 10000)
	if err != nil {
		t.Fatalf("RecentAnswerFeedback capped: %v", err)
	}
	if len(capped) > maxRecentFeedback {
		t.Errorf("capped entries = %d, want <= %d", len(capped), maxRecentFeedback)
	}
}
