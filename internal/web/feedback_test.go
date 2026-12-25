package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/famclaw/famclaw/internal/diag"
	"github.com/famclaw/famclaw/internal/receipt"
	"github.com/famclaw/famclaw/internal/store"
)

// wsFeedbackSend writes a raw feedback frame and waits for the server's
// feedback_ack, returning its payload.
func wsFeedbackSend(t *testing.T, conn *websocket.Conn, payload json.RawMessage) map[string]any {
	t.Helper()
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("write deadline: %v", err)
	}
	if err := conn.WriteJSON(WsMessage{Type: "feedback", Payload: payload}); err != nil {
		t.Fatalf("write feedback frame: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("read deadline: %v", err)
	}
	for i := 0; i < 50; i++ {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("waiting for feedback_ack: %v", err)
		}
		var msg struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil || msg.Type != "feedback_ack" {
			continue
		}
		var out map[string]any
		if err := json.Unmarshal(msg.Payload, &out); err != nil {
			t.Fatalf("feedback_ack payload: %v", err)
		}
		return out
	}
	t.Fatal("no feedback_ack within 50 frames")
	return nil
}

// seedWebAnswer stores a user question + assistant answer for userName on a
// fixed conversation and returns the answer's id. The user message is what
// LastMessage keys on (assistant rows never reset the idle timer), so
// seeding it before the socket connects makes the handler's connect-time
// conversation resolution reuse this conversation.
func seedWebAnswer(t *testing.T, deps *joinSecurityDeps, convID, userName, content string) int64 {
	t.Helper()
	if err := deps.db.SaveMessage(convID, userName, "", "user", "what time does the library close?", "", "", "web"); err != nil {
		t.Fatalf("SaveMessage user: %v", err)
	}
	if err := deps.db.SaveMessage(convID, userName, "", "assistant", content, "", "allow", "web"); err != nil {
		t.Fatalf("SaveMessage: %v", err)
	}
	m, err := deps.db.LatestAssistantMessage(context.Background(), userName, convID)
	if err != nil || m == nil {
		t.Fatalf("LatestAssistantMessage: %v / %v", m, err)
	}
	return m.ID
}

func TestWebChatFeedbackFrame(t *testing.T) {
	note := receipt.UnverifiedResultNote

	cases := []struct {
		name          string
		userName      string
		convID        string
		content       string // "" seeds nothing
		frame         json.RawMessage
		wantOK        bool
		wantErrSubstr string
		// ledger expectations (only when wantOK)
		wantRating        string
		wantProvenanceHit bool
		wantRepeatGuard   bool
	}{
		{
			name:       "child rates own latest answer up",
			userName:   "emma",
			convID:     "conv-fb-up",
			content:    "The library closes at 9.",
			frame:      json.RawMessage(`{"rating":"up"}`),
			wantOK:     true,
			wantRating: store.RatingUp,
		},
		{
			name:       "down rating on a provenance-flagged answer",
			userName:   "emma",
			convID:     "conv-fb-prov",
			content:    note + "\n\nI could not confirm the reservation.",
			frame:      json.RawMessage(`{"rating":"down"}`),
			wantOK:     true,
			wantRating: store.RatingDown,
			// provenance_hit is derived in the store from the stored content.
			wantProvenanceHit: true,
		},
		{
			name:          "invalid rating is rejected",
			userName:      "emma",
			convID:        "conv-fb-bad",
			content:       "hi",
			frame:         json.RawMessage(`{"rating":"sideways"}`),
			wantOK:        false,
			wantErrSubstr: "rating must be up or down",
		},
		{
			name:          "malformed rating type is rejected",
			userName:      "olivia",
			convID:        "conv-fb-malformed",
			frame:         json.RawMessage(`{"rating":5}`),
			wantOK:        false,
			wantErrSubstr: "invalid feedback payload",
		},
		{
			name:          "conversation without an answer is rejected",
			userName:      "olivia",
			convID:        "conv-fb-empty",
			frame:         json.RawMessage(`{"rating":"up"}`),
			wantOK:        false,
			wantErrSubstr: "no answer to rate",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts, deps := newJoinSecurityServer(t, "")
			ctx := context.Background()

			var messageID int64
			if tc.content != "" {
				messageID = seedWebAnswer(t, deps, tc.convID, tc.userName, tc.content)
			}

			conn := wsChatConnect(t, ts, deps, tc.userName)
			defer conn.Close()

			ack := wsFeedbackSend(t, conn, tc.frame)
			ok, _ := ack["ok"].(bool)
			if ok != tc.wantOK {
				t.Fatalf("ack ok = %v (ack=%v), want %v", ok, ack, tc.wantOK)
			}
			if !tc.wantOK {
				errStr, _ := ack["error"].(string)
				if tc.wantErrSubstr != "" && !strings.Contains(errStr, tc.wantErrSubstr) {
					t.Fatalf("ack error = %q, want containing %q", errStr, tc.wantErrSubstr)
				}
			}

			entries, err := deps.db.RecentAnswerFeedback(ctx, 50)
			if err != nil {
				t.Fatalf("RecentAnswerFeedback: %v", err)
			}
			if tc.wantOK {
				if len(entries) != 1 {
					t.Fatalf("ledger entries = %d, want 1", len(entries))
				}
				e := entries[0]
				if e.UserName != tc.userName {
					t.Errorf("user_name = %q, want %q", e.UserName, tc.userName)
				}
				if e.MessageID != messageID {
					t.Errorf("message_id = %d, want %d", e.MessageID, messageID)
				}
				if e.Rating != tc.wantRating {
					t.Errorf("rating = %q, want %q", e.Rating, tc.wantRating)
				}
				if e.ProvenanceHit != tc.wantProvenanceHit {
					t.Errorf("provenance_hit = %v, want %v", e.ProvenanceHit, tc.wantProvenanceHit)
				}
				if e.RepeatGuardHit != tc.wantRepeatGuard {
					t.Errorf("repeat_guard_hit = %v, want %v", e.RepeatGuardHit, tc.wantRepeatGuard)
				}
				if e.ConversationID != tc.convID {
					t.Errorf("conversation_id = %q, want %q", e.ConversationID, tc.convID)
				}
			} else if len(entries) != 0 {
				t.Fatalf("ledger entries = %d despite rejected frame: %+v", len(entries), entries)
			}

			conn.Close()
			waitForWsHandlerExit(t, deps, tc.userName)
		})
	}
}

// TestWebChatFeedbackFrame_Rerate pins that rating the same conversation
// twice records one ledger row (the latest rating wins) — the UNIQUE
// message_id key targets the same latest assistant answer only while no
// newer answer arrived; a second frame after a new answer rates that one.
func TestWebChatFeedbackFrame_RerateSameAnswer(t *testing.T) {
	ts, deps := newJoinSecurityServer(t, "")
	ctx := context.Background()

	messageID := seedWebAnswer(t, deps, "conv-fb-rr", "emma", "The library closes at 9.")
	conn := wsChatConnect(t, ts, deps, "emma")
	defer conn.Close()

	if ack := wsFeedbackSend(t, conn, json.RawMessage(`{"rating":"up"}`)); ack["ok"] != true {
		t.Fatalf("first rating ack = %v, want ok", ack)
	}
	if ack := wsFeedbackSend(t, conn, json.RawMessage(`{"rating":"down"}`)); ack["ok"] != true {
		t.Fatalf("re-rating ack = %v, want ok", ack)
	}

	entries, err := deps.db.RecentAnswerFeedback(ctx, 50)
	if err != nil {
		t.Fatalf("RecentAnswerFeedback: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("ledger entries = %d, want 1 (same answer re-rated)", len(entries))
	}
	if entries[0].MessageID != messageID || entries[0].Rating != store.RatingDown {
		t.Errorf("entry = %+v, want message %d rated down", entries[0], messageID)
	}

	conn.Close()
	waitForWsHandlerExit(t, deps, "emma")
}

// TestWebChatFeedbackFrame_CountsSameTurnToolFailures pins the turn-start
// cutoff: one traced MCP failure recorded DURING the rated answer's turn
// (after the question was saved, before the answer row existed) counts
// against the feedback. With the old answer-timestamp cutoff the failure
// precedes the cutoff and the ledger would record 0, so this test fails
// before the fix and passes after it. messages.created_at is
// second-resolution, so each step crosses a second boundary to keep the
// failure strictly between the question's and the answer's created_at.
func TestWebChatFeedbackFrame_CountsSameTurnToolFailures(t *testing.T) {
	ts, deps := newJoinSecurityServer(t, "")
	tr := diag.NewTracer(0, nil)
	deps.s.SetDiagService(diag.NewService(tr, nil, nil, nil))

	ctx := context.Background()
	convID := "conv-fb-turn"

	if err := deps.db.SaveMessage(convID, "emma", "", "user", "what's the weather?", "", "", "web"); err != nil {
		t.Fatalf("SaveMessage question: %v", err)
	}
	// Cross into the next second so the tracer failure lands strictly
	// after the question's created_at.
	time.Sleep(1100 * time.Millisecond)
	tr.RecordMCPCall("weather-mcp", "forecast", 5*time.Millisecond, errors.New("connection refused"))
	// Cross another second boundary so the answer's created_at is
	// strictly after the failure's real timestamp.
	time.Sleep(1100 * time.Millisecond)
	if err := deps.db.SaveMessage(convID, "emma", "", "assistant", "I could not check the weather.", "", "allow", "web"); err != nil {
		t.Fatalf("SaveMessage answer: %v", err)
	}

	conn := wsChatConnect(t, ts, deps, "emma")
	defer conn.Close()

	if ack := wsFeedbackSend(t, conn, json.RawMessage(`{"rating":"down"}`)); ack["ok"] != true {
		t.Fatalf("feedback ack = %v, want ok", ack)
	}

	entries, err := deps.db.RecentAnswerFeedback(ctx, 50)
	if err != nil {
		t.Fatalf("RecentAnswerFeedback: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("ledger entries = %d, want 1", len(entries))
	}
	if entries[0].ToolFailuresSince != 1 {
		t.Errorf("tool_failures_since = %d, want 1 (the during-turn failure must count)",
			entries[0].ToolFailuresSince)
	}

	conn.Close()
	waitForWsHandlerExit(t, deps, "emma")
}

func TestHandleDiagnostics_IncludesFeedbackSummary(t *testing.T) {
	s := newDiagTestServer(t)
	db, err := store.Open(filepath.Join(t.TempDir(), "diagfb.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s.db = db
	s.SetDiagService(diag.NewService(nil, nil, nil, nil))

	ctx := context.Background()
	if err := db.SaveMessage("conv-d", "alice", "", "assistant", receipt.UnverifiedResultNote+"\n\nunverified", "", "allow", "web"); err != nil {
		t.Fatalf("SaveMessage: %v", err)
	}
	m, err := db.LatestAssistantMessage(ctx, "alice", "conv-d")
	if err != nil || m == nil {
		t.Fatalf("LatestAssistantMessage: %v / %v", m, err)
	}
	if err := db.RecordAnswerFeedback(ctx, "alice", m.ID, store.RatingDown, store.FeedbackSignals{RepeatGuardHit: true}); err != nil {
		t.Fatalf("RecordAnswerFeedback: %v", err)
	}

	code, body := getDiagnostics(t, s, "/api/diagnostics")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200\nbody: %s", code, body)
	}
	var rep struct {
		diag.Report
		Feedback       *store.FeedbackSummary `json:"feedback"`
		RecentFeedback []store.FeedbackEntry  `json:"recent_feedback"`
	}
	if err := json.Unmarshal([]byte(body), &rep); err != nil {
		t.Fatalf("unmarshal: %v\nbody: %s", err, body)
	}
	if rep.Feedback == nil {
		t.Fatalf("feedback section missing\nbody: %s", body)
	}
	if rep.Feedback.Total != 1 || rep.Feedback.Downs != 1 ||
		rep.Feedback.DownProvenanceHits != 1 || rep.Feedback.DownRepeatGuardHits != 1 {
		t.Errorf("feedback = %+v, want 1 down with provenance + repeat-guard correlation", rep.Feedback)
	}
	if len(rep.RecentFeedback) != 1 || rep.RecentFeedback[0].MessageID != m.ID {
		t.Errorf("recent_feedback = %+v, want the one recorded entry", rep.RecentFeedback)
	}
}

// TestHandleDiagnostics_NoDBServesPlainReport pins the additive contract:
// without a ledger the report keeps its exact previous shape (no feedback
// keys), so existing consumers never see a new null section.
func TestHandleDiagnostics_NoDBServesPlainReport(t *testing.T) {
	s := newDiagTestServer(t)
	s.SetDiagService(diag.NewService(nil, nil, nil, nil))
	code, body := getDiagnostics(t, s, "/api/diagnostics")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200\nbody: %s", code, body)
	}
	if strings.Contains(body, "feedback") {
		t.Errorf("body contains a feedback section without a ledger:\n%s", body)
	}
}
