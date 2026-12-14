package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/store"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// These tests cover the cross-turn repeat guard (Slice A): the normalized
// duplicate predicate, the receipt-based grounding exemption, and the
// end-to-end Agent.Chat behavior for the incident shape in which the model
// re-emits a stale assistant answer verbatim across DIFFERENT user messages
// with zero tool attempts. Provider-neutral throughout: the duplicate
// detection is string-structural and the grounding check keys on recorded
// success receipts, never tool names, so MCP tool renames are invariant.

// repeatGuardStaleText is a sanitized fixture for the stale verification
// answer the model re-emitted verbatim in the incident.
const repeatGuardStaleText = "OK, I just verified — there are two events on the calendar for tomorrow (Sunday). Both are on your primary calendar, 10:00 AM to 12:15 PM. This is likely a sync delay. Want me to delete the duplicate?"

// repeatGuardStuckWant is the honest assistant-voice stuck message expected
// on the second offense. It must never contain the duplicate.
const repeatGuardStuckWant = "I caught myself repeating an earlier answer without re-verifying it — I can't confirm the current state right now. Ask me to re-check, or verify manually."

// repeatGuardDirectiveWant is the pinned system directive expected in the
// single bounded re-prompt.
const repeatGuardDirectiveWant = "Your previous output repeated an earlier answer verbatim without new verification this turn. Do not repeat it. Re-verify using the tools actually offered this turn; if none can verify, say so plainly."

func TestNormalizeForRepeatCompare(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "lowercases", in: "Hello World", want: "hello world"},
		{name: "collapses inner whitespace", in: "a   b\tc", want: "a b c"},
		{name: "trims leading and trailing", in: "  spaced out  ", want: "spaced out"},
		{name: "empty stays empty", in: "", want: ""},
		{name: "whitespace-only becomes empty", in: " \t\n ", want: ""},
		{name: "multibyte casefold", in: "CAFÉ DÉJÀ VU", want: "café déjà vu"},
		{name: "emoji preserved", in: "verified ☕ twice", want: "verified ☕ twice"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeForRepeatCompare(tc.in); got != tc.want {
				t.Errorf("normalizeForRepeatCompare(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestOutputDuplicatesAssistantHistory(t *testing.T) {
	cases := []struct {
		name    string
		history []*store.Message
		output  string
		want    bool
	}{
		{name: "exact duplicate of trailing assistant", history: []*store.Message{{Role: "assistant", Content: "Answer X"}}, output: "Answer X", want: true},
		{name: "duplicate two turns back", history: []*store.Message{{Role: "assistant", Content: "Answer X"}, {Role: "user", Content: "q"}, {Role: "assistant", Content: "Answer Y"}, {Role: "user", Content: "q2"}}, output: "Answer X", want: true},
		{name: "case and whitespace variant", history: []*store.Message{{Role: "assistant", Content: "Answer X"}}, output: "  answer   x ", want: true},
		{name: "multibyte variant", history: []*store.Message{{Role: "assistant", Content: "Café ☕ vérifié"}}, output: "CAFÉ  ☕ VÉRIFIÉ", want: true},
		{name: "novel text", history: []*store.Message{{Role: "assistant", Content: "Answer X"}}, output: "A different answer.", want: false},
		{name: "empty history", history: nil, output: "Answer X", want: false},
		{name: "empty output never duplicates", history: []*store.Message{{Role: "assistant", Content: ""}}, output: "", want: false},
		{name: "user-role text does not count", history: []*store.Message{{Role: "user", Content: "Answer X"}}, output: "Answer X", want: false},
		{name: "nil message in history tolerated", history: []*store.Message{nil, {Role: "assistant", Content: "Answer X"}}, output: "Answer X", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := outputDuplicatesAssistantHistory(tc.history, tc.output); got != tc.want {
				t.Errorf("outputDuplicatesAssistantHistory = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTurnHasGroundedSuccess(t *testing.T) {
	cases := []struct {
		name string
		turn *agentcore.Turn
		want bool
	}{
		{name: "nil turn", turn: nil, want: false},
		{name: "no tool calls", turn: &agentcore.Turn{}, want: false},
		{name: "real tool_ok with evidence grounds the turn", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "record_lookup", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeSuccess, Evidence: `{"records":["a","b"]}`}}}, want: true},
		{name: "success with empty evidence does not ground", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "record_lookup", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeSuccess, Evidence: "   "}}}, want: false},
		{name: "failed attempt does not ground", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "record_lookup", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeFailure}}}, want: false},
		{name: "unknown outcome does not ground", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "record_lookup", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeUnknown}}}, want: false},
		{name: "skipped does not ground", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "record_lookup", Disposition: agentcore.DispositionSkipped}}}, want: false},
		{name: "denied does not ground", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "record_lookup", Disposition: agentcore.DispositionDenied}}}, want: false},
		{name: "pending does not ground", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "record_lookup", Disposition: agentcore.DispositionPending}}}, want: false},
		{name: "one success with evidence among failures grounds", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "a", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeFailure}, {ToolName: "b", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeSuccess, Evidence: "result"}}}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := turnHasGroundedSuccess(tc.turn); got != tc.want {
				t.Errorf("turnHasGroundedSuccess = %v, want %v", got, tc.want)
			}
		})
	}
}

// countRepeatGuardDirectives counts entries in a recorded LLM message list
// that carry the repeat-guard directive (role + exact content).
func countRepeatGuardDirectives(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == "system" && m.Content == repeatGuardDirectiveWant {
			n++
		}
	}
	return n
}

// setupRepeatGuardChat builds an Agent with a fresh DB, the given seeded
// conversation history, the scripted chatter, and (optionally) one opaque
// in-process MCP tool offered under toolName. No builtin tools are offered.
func setupRepeatGuardChat(t *testing.T, mock *staleSearchChatter, seed [][2]string, toolName string) (*Agent, *store.DB) {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "repeat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	const convID = "repeat-guard-conv"
	for _, s := range seed {
		if err := db.SaveMessage(convID, "parent", s[0], s[1], "", "allow", ""); err != nil {
			t.Fatal(err)
		}
	}
	a := buildStaleSearchAgent(t, db, staleSearchTestCfg("http://127.0.0.1:1"), mock, convID, false)
	a.builtinTools = nil
	if toolName != "" {
		pool := mcp.NewPool("", false, false)
		t.Cleanup(pool.StopAll)
		a.pool = pool
		server := mcpserver.NewMCPServer("opaque-lookup", "1")
		server.AddTool(mcpgo.NewTool(toolName, mcpgo.WithReadOnlyHintAnnotation(true)), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return mcpgo.NewToolResultText(`{"records":["a","b"]}`), nil
		})
		if err := pool.RegisterInProcessServer("opaque-lookup", server); err != nil {
			t.Fatal(err)
		}
	}
	return a, db
}

func TestRepeatGuard_RealChat(t *testing.T) {
	stale := repeatGuardStaleText
	stuck := repeatGuardStuckWant
	cases := []struct {
		name     string
		seed     [][2]string
		userMsg  string
		toolName string
		script   []*llm.Message
		want     string
		wantCall int
		// wantDirectiveOnce asserts the pinned directive appears exactly once
		// in the re-prompt input (recorded[1]).
		wantDirectiveOnce bool
		// wantNoDirective asserts NO directive reached the model at all.
		wantNoDirective bool
		// wantSavedNotDuplicate asserts the stored assistant message for this
		// turn is not the duplicate.
		wantSavedNotDuplicate bool
	}{
		{
			name:     "stale_duplicate_blocked_on_first_offense_cycle",
			seed:     [][2]string{{"user", "I don't see the event on my calendar"}, {"assistant", stale}, {"user", "You are lying. There are no events."}, {"assistant", stale}},
			userMsg:  "Update the calendar event for tomorrow.",
			script:   []*llm.Message{{Role: "assistant", Content: stale}, {Role: "assistant", Content: stale}},
			want:     stuck,
			wantCall: 2,
			// The duplicate must never be delivered or saved: the honest stuck
			// message replaces it, breaking the identical-pairs anchoring chain.
			wantSavedNotDuplicate: true,
		},
		{
			name:              "incident_shape_new_unrelated_question",
			seed:              [][2]string{{"user", "I don't see the event on my calendar"}, {"assistant", stale}, {"user", "You are lying. There are no events."}, {"assistant", stale}},
			userMsg:           "Is trello working?",
			script:            []*llm.Message{{Role: "assistant", Content: stale}, {Role: "assistant", Content: stale}},
			want:              stuck,
			wantCall:          2,
			wantDirectiveOnce: true,
		},
		{
			name:                  "grounded_repeat_delivered_unchanged",
			seed:                  [][2]string{{"assistant", stale}},
			userMsg:               "Check the records again.",
			toolName:              "record_lookup",
			script:                []*llm.Message{{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "lk1", Type: "function", Function: llm.ToolCallFunction{Name: "record_lookup", Arguments: map[string]any{}}}}}, {Role: "assistant", Content: stale}},
			want:                  stale,
			wantCall:              2,
			wantNoDirective:       true,
			wantSavedNotDuplicate: false,
		},
		{
			name:                  "renamed_mcp_tool_invariance",
			seed:                  [][2]string{{"assistant", stale}},
			userMsg:               "Check the records again.",
			toolName:              "record_lookup_v2",
			script:                []*llm.Message{{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "lk2", Type: "function", Function: llm.ToolCallFunction{Name: "record_lookup_v2", Arguments: map[string]any{}}}}}, {Role: "assistant", Content: stale}},
			want:                  stale,
			wantCall:              2,
			wantNoDirective:       true,
			wantSavedNotDuplicate: false,
		},
		{
			name:            "pure_conversation_untouched",
			seed:            [][2]string{{"assistant", "The show starts at 11:30 AM."}},
			userMsg:         "tell me a fun fact",
			script:          []*llm.Message{{Role: "assistant", Content: "Cats sleep 12 to 16 hours a day."}},
			want:            "Cats sleep 12 to 16 hours a day.",
			wantCall:        1,
			wantNoDirective: true,
		},
		{
			name: "duplicate_outside_history_window_delivered",
			// 12 seeded pairs; the window keeps the most recent 20 messages,
			// so the oldest assistant answer falls out and repeating it is
			// legitimate fresh context, not a stale re-emission.
			seed: append([][2]string{{"user", "old question"}, {"assistant", stale}},
				func() [][2]string {
					pairs := make([][2]string, 0, 22)
					for i := 0; i < 11; i++ {
						pairs = append(pairs, [2]string{"user", "filler q"}, [2]string{"assistant", "filler a"})
					}
					return pairs
				}()...),
			userMsg:  "what did you say before?",
			script:   []*llm.Message{{Role: "assistant", Content: stale}},
			want:     stale,
			wantCall: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := &staleSearchChatter{script: tc.script}
			a, db := setupRepeatGuardChat(t, mock, tc.seed, tc.toolName)
			got, err := a.Chat(context.Background(), tc.userMsg, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got.Content != tc.want {
				t.Fatalf("delivered = %q, want %q", got.Content, tc.want)
			}
			if mock.calls != tc.wantCall {
				t.Fatalf("model calls = %d, want %d", mock.calls, tc.wantCall)
			}
			if tc.wantDirectiveOnce {
				if len(mock.recorded) < 2 {
					t.Fatalf("recorded inputs = %d, want >= 2", len(mock.recorded))
				}
				if n := countRepeatGuardDirectives(mock.recorded[1]); n != 1 {
					t.Errorf("repeat-guard directive count in re-prompt input = %d, want 1", n)
				}
			}
			if tc.wantNoDirective {
				for i, msgs := range mock.recorded {
					if n := countRepeatGuardDirectives(msgs); n != 0 {
						t.Errorf("recorded input %d carries the repeat-guard directive: %d occurrences", i, n)
					}
				}
			}
			if tc.wantSavedNotDuplicate {
				hist, err := db.GetConversationHistory("repeat-guard-conv", 100)
				if err != nil {
					t.Fatal(err)
				}
				dupCount := 0
				lastAssistant := ""
				for _, m := range hist {
					if m.Role == "assistant" {
						lastAssistant = m.Content
						if normalizeForRepeatCompare(m.Content) == normalizeForRepeatCompare(stale) {
							dupCount++
						}
					}
				}
				if dupCount != 2 {
					t.Errorf("stored copies of the stale duplicate = %d, want exactly 2 (seeded only; the turn must save the stuck message, not a third copy)", dupCount)
				}
				if lastAssistant != stuck {
					t.Errorf("stored assistant message = %q, want the stuck message %q", lastAssistant, stuck)
				}
			}
		})
	}
}

// TestRepeatGuard_StreamingEmitsStuckMessageNotDuplicate pins the token path:
// when the guard replaces a second duplicate with the stuck message, the
// gateway receives the stuck message through onToken — never the duplicate.
func TestRepeatGuard_StreamingEmitsStuckMessageNotDuplicate(t *testing.T) {
	stale := repeatGuardStaleText
	mock := &staleSearchChatter{script: []*llm.Message{
		{Role: "assistant", Content: stale},
		{Role: "assistant", Content: stale},
	}}
	a, _ := setupRepeatGuardChat(t, mock, [][2]string{{"assistant", stale}}, "")
	var emitted strings.Builder
	got, err := a.Chat(context.Background(), "anything?", func(tok string) { emitted.WriteString(tok) })
	if err != nil {
		t.Fatal(err)
	}
	if emitted.String() != repeatGuardStuckWant {
		t.Errorf("streamed emission = %q, want the stuck message", emitted.String())
	}
	if strings.Contains(emitted.String(), "verified") {
		t.Errorf("stale duplicate leaked into the stream: %q", emitted.String())
	}
	if got.Content != repeatGuardStuckWant {
		t.Errorf("delivered content = %q, want the stuck message", got.Content)
	}
}
