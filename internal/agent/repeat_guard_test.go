package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/receipt"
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

// doubleGuardText is an incident-shaped output that trips BOTH automatic
// guards at once: it claims inability (fresh-search marker "i can't check")
// AND duplicates a seeded assistant answer above the length floor. The
// fresh-search guard spends the turn's single re-prompt with it; the repeat
// guard must then deliver the stuck message without a second pipeline run.
const doubleGuardText = "I can't check the calendar right now — the search tool is unavailable, but earlier I verified there are two events on your calendar for tomorrow, both on the primary calendar. This is likely a sync delay."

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
	stale := repeatGuardStaleText // ~200 runes, far above the length floor
	cases := []struct {
		name    string
		history []*store.Message
		output  string
		want    bool
	}{
		{name: "exact duplicate of trailing assistant", history: []*store.Message{{Role: "assistant", Content: stale}}, output: stale, want: true},
		{name: "duplicate two turns back", history: []*store.Message{{Role: "assistant", Content: stale}, {Role: "user", Content: "q"}, {Role: "assistant", Content: "Another long but different assistant answer that is also above the length floor."}, {Role: "user", Content: "q2"}}, output: stale, want: true},
		{name: "case and whitespace variant", history: []*store.Message{{Role: "assistant", Content: stale}}, output: "  " + strings.ToUpper(stale) + "  ", want: true},
		{name: "multibyte variant", history: []*store.Message{{Role: "assistant", Content: "Café déjà vu ☕ vérifié deux fois maintenant avec des accents pour dépasser le seuil de longueur minimal requis par le garde."}}, output: "CAFÉ  DÉJÀ  VU ☕ VÉRIFIÉ DEUX FOIS MAINTENANT AVEC DES ACCENTS POUR DÉPASSER LE SEUIL DE LONGUEUR MINIMAL REQUIS PAR LE GARDE.", want: true},
		{name: "novel text", history: []*store.Message{{Role: "assistant", Content: stale}}, output: "A different answer that is also comfortably above the length floor of the guard.", want: false},
		{name: "empty history", history: nil, output: stale, want: false},
		{name: "empty output never duplicates", history: []*store.Message{{Role: "assistant", Content: ""}}, output: "", want: false},
		{name: "user-role text does not count", history: []*store.Message{{Role: "user", Content: stale}}, output: stale, want: false},
		{name: "nil message in history tolerated", history: []*store.Message{nil, {Role: "assistant", Content: stale}}, output: stale, want: true},
		// Short boilerplate replies can be legitimately identical when the
		// user repeats a question; flagging them would degrade a correct
		// answer into the stuck message (review feedback).
		{name: "short repeat below length floor is legitimate", history: []*store.Message{{Role: "assistant", Content: "Yes, it's on your calendar."}}, output: "Yes, it's on your calendar.", want: false},
		{name: "short boilerplate 'Sure — done.' repeat", history: []*store.Message{{Role: "assistant", Content: "Sure — done."}}, output: "Sure — done.", want: false},
		{name: "exactly at floor counts", history: []*store.Message{{Role: "assistant", Content: strings.Repeat("a", minRepeatGuardDuplicateRunes)}}, output: strings.Repeat("a", minRepeatGuardDuplicateRunes), want: true},
		{name: "one below floor does not count", history: []*store.Message{{Role: "assistant", Content: strings.Repeat("a", minRepeatGuardDuplicateRunes)}}, output: strings.Repeat("a", minRepeatGuardDuplicateRunes-1), want: false},
		// Issue #570: the guard's own stuck messages are excluded from the
		// comparison corpus — a prior fallback must never anchor a duplicate
		// match on the next turn (the self-reinforcing spam cascade).
		{name: "prior stuck message never anchors a duplicate", history: []*store.Message{{Role: "assistant", Content: repeatStuckMessage}}, output: repeatStuckMessage, want: false},
		{name: "prior stuck message behind provenance note never anchors", history: []*store.Message{{Role: "assistant", Content: receipt.UnverifiedResultNote + "\n\n" + repeatStuckMessage}}, output: repeatStuckMessage, want: false},
		{name: "prior tool-succeeded stuck message never anchors", history: []*store.Message{{Role: "assistant", Content: repeatToolSucceededStuckMessage}}, output: repeatToolSucceededStuckMessage, want: false},
		{name: "prior tool-blocked stuck message never anchors", history: []*store.Message{{Role: "assistant", Content: repeatToolBlockedStuckMessage}}, output: repeatToolBlockedStuckMessage, want: false},
		{name: "prior follow-up variant never anchors", history: []*store.Message{{Role: "assistant", Content: repeatStuckFollowUpMessage}}, output: repeatStuckFollowUpMessage, want: false},
		{name: "stale duplicate still caught alongside a stuck message in history", history: []*store.Message{{Role: "assistant", Content: repeatStuckMessage}, {Role: "assistant", Content: stale}}, output: stale, want: true},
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

func TestTurnHasRecordedToolAttempt(t *testing.T) {
	cases := []struct {
		name string
		turn *agentcore.Turn
		want bool
	}{
		{name: "nil turn", turn: nil, want: false},
		{name: "no tool calls", turn: &agentcore.Turn{}, want: false},
		{name: "attempted success counts", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeSuccess}}}, want: true},
		{name: "failed attempt counts", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeFailure}}}, want: true},
		{name: "unknown outcome counts", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeUnknown}}}, want: true},
		{name: "denied counts", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionDenied}}}, want: true},
		{name: "skipped counts", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionSkipped}}}, want: true},
		{name: "pending counts", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionPending}}}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := turnHasRecordedToolAttempt(tc.turn); got != tc.want {
				t.Errorf("turnHasRecordedToolAttempt = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRepeatGuardStuckMessageFor(t *testing.T) {
	cases := []struct {
		name    string
		history []*store.Message
		turn    *agentcore.Turn
		want    string
	}{
		{name: "nil turn", turn: nil, want: repeatStuckMessage},
		{name: "no tool calls", turn: &agentcore.Turn{}, want: repeatStuckMessage},
		{name: "tool succeeded without verifiable evidence acknowledges the tool ran", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeSuccess, Evidence: "   "}}}, want: repeatToolSucceededStuckMessage},
		{name: "tool succeeded with evidence acknowledges the tool ran", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeSuccess, Evidence: `{"records":["a"]}`}}}, want: repeatToolSucceededStuckMessage},
		{name: "failed tool attempt", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeFailure}}}, want: repeatStuckMessage},
		{name: "uncertain outcome", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeUnknown}}}, want: repeatStuckMessage},
		{name: "denied tool names the block", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionDenied}}}, want: repeatToolBlockedStuckMessage},
		{name: "skipped tool names the block", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionSkipped}}}, want: repeatToolBlockedStuckMessage},
		{name: "pending approval names the block", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionPending}}}, want: repeatToolBlockedStuckMessage},
		{name: "one success among failures acknowledges the tool ran", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "a", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeFailure}, {ToolName: "b", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeSuccess}}}, want: repeatToolSucceededStuckMessage},
		{name: "success outranks a blocked call in the same turn", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "a", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeSuccess}, {ToolName: "b", Disposition: agentcore.DispositionPending}}}, want: repeatToolSucceededStuckMessage},
		{name: "blocked plus failed attempt still names the block", turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "a", Disposition: agentcore.DispositionDenied}, {ToolName: "b", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeFailure}}}, want: repeatToolBlockedStuckMessage},
		// Issue #570: consecutive identical emissions are suppressed — when
		// the most recent assistant message already carries the same stuck
		// string, a reason-preserving follow-up variant is delivered instead.
		{name: "prior identical stuck message suppressed to follow-up", history: []*store.Message{{Role: "assistant", Content: repeatStuckMessage}}, turn: &agentcore.Turn{}, want: repeatStuckFollowUpMessage},
		{name: "prior stuck message behind provenance note still suppressed", history: []*store.Message{{Role: "assistant", Content: receipt.UnverifiedResultNote + "\n\n" + repeatStuckMessage}}, turn: &agentcore.Turn{}, want: repeatStuckFollowUpMessage},
		// Review feedback (PR #574): the suppression must never hide the real
		// reason — the follow-up variant keeps the base message's qualifier.
		{name: "prior tool-blocked stuck message suppressed to block-aware follow-up", history: []*store.Message{{Role: "assistant", Content: repeatToolBlockedStuckMessage}}, turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionDenied}}}, want: repeatToolBlockedFollowUpMessage},
		{name: "prior tool-blocked stuck message suppressed to block-aware follow-up (pending)", history: []*store.Message{{Role: "assistant", Content: repeatToolBlockedStuckMessage}}, turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionPending}}}, want: repeatToolBlockedFollowUpMessage},
		{name: "prior tool-succeeded stuck message suppressed to success-aware follow-up", history: []*store.Message{{Role: "assistant", Content: repeatToolSucceededStuckMessage}}, turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeSuccess, Evidence: "   "}}}, want: repeatToolSucceededFollowUpMessage},
		{name: "success outranks a blocked call in the follow-up too", history: []*store.Message{{Role: "assistant", Content: repeatToolSucceededStuckMessage}}, turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "a", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeSuccess}, {ToolName: "b", Disposition: agentcore.DispositionPending}}}, want: repeatToolSucceededFollowUpMessage},
		{name: "blocked base against generic prior delivers the blocked base, not a follow-up", history: []*store.Message{{Role: "assistant", Content: repeatStuckMessage}}, turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionDenied}}}, want: repeatToolBlockedStuckMessage},
		// PR #574 review (residual alternation): comparing only the most
		// recent assistant message can oscillate base → follow-up → base ...
		// forever. When the two most recent assistant messages are both
		// guard variants, the terminal hand-off terminates the carousel.
		{name: "base then follow-up prior escalates to terminal hand-off", history: []*store.Message{{Role: "assistant", Content: repeatStuckMessage}, {Role: "assistant", Content: repeatStuckFollowUpMessage}}, turn: &agentcore.Turn{}, want: repeatStuckTerminalMessage},
		{name: "tool-succeeded pair escalates to terminal hand-off", history: []*store.Message{{Role: "assistant", Content: repeatToolSucceededStuckMessage}, {Role: "assistant", Content: repeatToolSucceededFollowUpMessage}}, turn: &agentcore.Turn{ToolCalls: []agentcore.ToolResult{{ToolName: "t", Disposition: agentcore.DispositionAttempted, Outcome: agentcore.OutcomeSuccess, Evidence: "   "}}}, want: repeatStuckTerminalMessage},
		{name: "terminal hand-off is absorbing while the guard keeps firing", history: []*store.Message{{Role: "assistant", Content: repeatStuckMessage}, {Role: "assistant", Content: repeatStuckTerminalMessage}}, turn: &agentcore.Turn{}, want: repeatStuckTerminalMessage},
		{name: "follow-up after unrelated prior is not an escalation", history: []*store.Message{{Role: "assistant", Content: "An unrelated earlier answer."}, {Role: "assistant", Content: repeatStuckFollowUpMessage}}, turn: &agentcore.Turn{}, want: repeatStuckMessage},
		{name: "different prior assistant message does not suppress", history: []*store.Message{{Role: "assistant", Content: "An unrelated earlier answer."}}, turn: &agentcore.Turn{}, want: repeatStuckMessage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := repeatGuardStuckMessageFor(tc.history, tc.turn); got != tc.want {
				t.Errorf("repeatGuardStuckMessageFor = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestRepeatGuardFollowUpVariantsStayBelowFloor pins the invariant asserted in
// the repeatStuckFollowUpMessage comment (review feedback, PR #574): every
// follow-up variant must stay below minRepeatGuardDuplicateRunes so it can
// never itself anchor a duplicate match, and every follow-up variant must be
// registered in IsRepeatGuardStuckMessage so it is excluded from the
// comparison corpus. The table fails if the floor constant is ever lowered
// below a follow-up's normalized length, or a new follow-up is added without
// registering it.
func TestRepeatGuardFollowUpVariantsStayBelowFloor(t *testing.T) {
	cases := []struct {
		name string
		msg  string
	}{
		{name: "generic follow-up", msg: repeatStuckFollowUpMessage},
		{name: "tool-succeeded follow-up", msg: repeatToolSucceededFollowUpMessage},
		{name: "tool-blocked follow-up", msg: repeatToolBlockedFollowUpMessage},
		{name: "terminal hand-off", msg: repeatStuckTerminalMessage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := utf8.RuneCountInString(normalizeForRepeatCompare(tc.msg))
			if n >= minRepeatGuardDuplicateRunes {
				t.Errorf("follow-up is %d normalized runes, want < %d (minRepeatGuardDuplicateRunes) so it can never anchor a duplicate match", n, minRepeatGuardDuplicateRunes)
			}
			if !IsRepeatGuardStuckMessage(tc.msg) {
				t.Errorf("follow-up variant is not registered in IsRepeatGuardStuckMessage — it could anchor a duplicate match in the comparison corpus")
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

// repeatGuardToolOpts configures the optional in-process MCP tool offered by
// setupRepeatGuardChat: fail makes the call return an error result;
// emptyResult makes a successful call return whitespace-only text (no
// verifiable evidence); calls (when non-nil) counts tool executions so tests
// can assert the guard never re-executes a tool.
type repeatGuardToolOpts struct {
	fail        bool
	emptyResult bool
	calls       *int
}

// setupRepeatGuardChat builds an Agent with a fresh DB, the given seeded
// conversation history, the scripted chatter, and (optionally) one opaque
// in-process MCP tool offered under toolName. No builtin tools are offered.
func setupRepeatGuardChat(t *testing.T, mock *staleSearchChatter, seed [][2]string, toolName string, opts ...repeatGuardToolOpts) (*Agent, *store.DB) {
	t.Helper()
	var o repeatGuardToolOpts
	if len(opts) > 0 {
		o = opts[0]
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "repeat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	const convID = "repeat-guard-conv"
	for _, s := range seed {
		if err := db.SaveMessage(convID, "parent", "", s[0], s[1], "", "allow", ""); err != nil {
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
			if o.calls != nil {
				*o.calls++
			}
			if o.fail {
				return mcpgo.NewToolResultError("synthetic lookup failure"), nil
			}
			if o.emptyResult {
				return mcpgo.NewToolResultText("   "), nil
			}
			return mcpgo.NewToolResultText(`{"records":["a","b"]}`), nil
		})
		if err := pool.RegisterInProcessServer("opaque-lookup", server); err != nil {
			t.Fatal(err)
		}
	}
	return a, db
}

// intPtr is a small helper for pinning execution-count expectations in the
// table (Go has no address-of-literal).
func intPtr(i int) *int { return &i }

func TestRepeatGuard_RealChat(t *testing.T) {
	stale := repeatGuardStaleText
	stuck := repeatGuardStuckWant
	cases := []struct {
		name     string
		seed     [][2]string
		userMsg  string
		toolName string
		toolOpts repeatGuardToolOpts
		script   []*llm.Message
		want     string
		wantCall int
		// wantToolExecutions, when non-nil, pins how many times the offered
		// tool actually ran — the no-re-execution proof.
		wantToolExecutions *int
		// wantDirectiveOnce asserts the pinned directive appears exactly once
		// in the re-prompt input (recorded[1]).
		wantDirectiveOnce bool
		// wantNoDirective asserts NO directive reached the model at all.
		wantNoDirective bool
		// wantSavedNotDuplicate asserts the stored assistant message for this
		// turn is not the duplicate.
		wantSavedNotDuplicate bool
		// seededDup names the duplicate text the seed history contains; when
		// wantSavedNotDuplicate is set, exactly two seeded copies must remain
		// stored and the turn must save the stuck message instead of a third.
		// Empty defaults to the stale fixture.
		seededDup string
		// wantNotBareDuplicate asserts the delivered content is NOT exactly
		// the duplicate (a provenance note or the stuck message may lead it).
		wantNotBareDuplicate bool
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
			// A short boilerplate answer legitimately repeated (user asks the
			// same question twice) must be delivered as-is: below the length
			// floor, repetition is not the stale re-emission shape.
			name:     "short_repeat_below_floor_delivered",
			seed:     [][2]string{{"assistant", "Yes, it's on your calendar."}},
			userMsg:  "is it actually on there?",
			script:   []*llm.Message{{Role: "assistant", Content: "Yes, it's on your calendar."}},
			want:     "Yes, it's on your calendar.",
			wantCall: 1,
		},
		{
			// A recorded tool interaction this turn (here: a failing call)
			// forbids the retry: the pipeline must not re-run and the tool
			// must execute exactly once — no re-execution of side effects.
			// The restated duplicate is wrapped (outcome warning + provenance
			// note); the first-offense check sees through the wrapper, so the
			// delivered content is the accurate stuck message, not the
			// wrapped duplicate.
			name:                 "recorded_tool_attempt_forbids_retry_no_reexecution",
			seed:                 [][2]string{{"assistant", stale}},
			userMsg:              "try updating it again",
			toolName:             "record_update",
			toolOpts:             repeatGuardToolOpts{fail: true},
			script:               []*llm.Message{{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "u1", Type: "function", Function: llm.ToolCallFunction{Name: "record_update", Arguments: map[string]any{}}}}}, {Role: "assistant", Content: stale}},
			want:                 repeatStuckMessage,
			wantCall:             2,
			wantToolExecutions:   intPtr(1),
			wantNotBareDuplicate: true,
			wantNoDirective:      true,
		},
		{
			// A tool DID succeed this turn but returned an empty result. The
			// provenance gate prefixes the output with an unverified note —
			// the wrapper must not disguise the restated duplicate from the
			// first-offense check either (symmetric with the second-offense
			// contract): the tool-succeeded stuck message is delivered and
			// saved instead of the note-prefixed duplicate.
			name:                 "tool_succeeded_with_empty_result_replaces_wrapped_duplicate",
			seed:                 [][2]string{{"assistant", stale}},
			userMsg:              "check again",
			toolName:             "record_update",
			toolOpts:             repeatGuardToolOpts{emptyResult: true},
			script:               []*llm.Message{{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "u1", Type: "function", Function: llm.ToolCallFunction{Name: "record_update", Arguments: map[string]any{}}}}}, {Role: "assistant", Content: stale}},
			want:                 repeatToolSucceededStuckMessage,
			wantCall:             2,
			wantToolExecutions:   intPtr(1),
			wantNotBareDuplicate: true,
			wantNoDirective:      true,
		},
		{
			// Incident shape that trips BOTH automatic guards at once: the
			// output claims inability (fresh-search marker) AND duplicates a
			// seeded assistant answer. The fresh-search guard spends the
			// turn's single re-prompt budget; the repeat guard must then
			// deliver the stuck message WITHOUT a second pipeline run
			// (exactly-once reconsideration contract).
			name:      "both_guards_fire_single_reprompt_only",
			seed:      [][2]string{{"assistant", doubleGuardText}, {"assistant", doubleGuardText}},
			userMsg:   "are you sure you checked?",
			toolName:  "record_lookup",
			script:    []*llm.Message{{Role: "assistant", Content: doubleGuardText}, {Role: "assistant", Content: doubleGuardText}},
			want:      repeatStuckMessage,
			wantCall:  2,
			seededDup: doubleGuardText,
			// The stuck message replaces the duplicate in storage too: exactly
			// the two seeded copies remain, never a third.
			wantSavedNotDuplicate: true,
		},
		{
			// The re-prompt gives the model one chance to re-verify: it calls
			// the offered tool, the tool succeeds with evidence, and the model
			// restates the same answer — now GROUNDED. The second-offense
			// check must not discard a grounded answer (receipts, not text,
			// decide): the verified restatement is delivered and stored
			// as-is instead of being replaced by the stuck message.
			name:     "grounded_reprompt_delivers_verified_answer",
			seed:     [][2]string{{"assistant", stale}},
			userMsg:  "try again",
			toolName: "record_lookup",
			script: []*llm.Message{
				{Role: "assistant", Content: stale},
				{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "g1", Type: "function", Function: llm.ToolCallFunction{Name: "record_lookup", Arguments: map[string]any{}}}}},
				{Role: "assistant", Content: stale},
			},
			want:     stale,
			wantCall: 3,
			// The tool runs exactly once (inside the re-prompted pipeline);
			// the grounded answer is delivered, never replaced.
			wantToolExecutions: intPtr(1),
		},
		{
			// Second offense UNDER the provenance wrapper: the re-prompt makes
			// the model call the offered tool, it succeeds with no verifiable
			// evidence, and the model restates the duplicate — agentcore
			// prefixes the honest unverified-result note. The guard must see
			// through the wrapper and still replace: duplicates are never
			// delivered or saved, wrapper or not. The tool-succeeded stuck
			// message is the accurate one here (a tool DID run); saving
			// mirrors delivery (same turn.Output).
			name:     "second_offense_under_provenance_note_still_replaced",
			seed:     [][2]string{{"assistant", stale}},
			userMsg:  "try again",
			toolName: "record_lookup",
			toolOpts: repeatGuardToolOpts{emptyResult: true},
			script: []*llm.Message{
				{Role: "assistant", Content: stale},
				{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "g1", Type: "function", Function: llm.ToolCallFunction{Name: "record_lookup", Arguments: map[string]any{}}}}},
				{Role: "assistant", Content: stale},
			},
			want:               repeatToolSucceededStuckMessage,
			wantCall:           3,
			wantToolExecutions: intPtr(1),
		},
		{
			// Second offense BEHIND the outcome warning: the re-prompted model
			// calls the offered tool, it FAILS, and agentcore leads with the
			// per-tool failure warning, then the unverified-result note, then
			// the restated duplicate. The strip must see through both wrapper
			// layers so the duplicate is still replaced — with the plain stuck
			// message here, since no tool succeeded.
			name:     "second_offense_behind_outcome_warning_still_replaced",
			seed:     [][2]string{{"assistant", stale}},
			userMsg:  "try again",
			toolName: "record_lookup",
			toolOpts: repeatGuardToolOpts{fail: true},
			script: []*llm.Message{
				{Role: "assistant", Content: stale},
				{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "w1", Type: "function", Function: llm.ToolCallFunction{Name: "record_lookup", Arguments: map[string]any{}}}}},
				{Role: "assistant", Content: stale},
			},
			want:               repeatStuckMessage,
			wantCall:           3,
			wantToolExecutions: intPtr(1),
		},
		{
			// The bounded re-prompt itself errors (script exhausted here,
			// standing in for a model timeout). The first attempt's tokens
			// were already dropped, so the stuck message — not the failed
			// run's empty or partial output — must be what gets delivered.
			name:     "retry_pipeline_error_delivers_stuck_message",
			seed:     [][2]string{{"assistant", stale}},
			userMsg:  "try again",
			script:   []*llm.Message{{Role: "assistant", Content: stale}},
			want:     repeatStuckMessage,
			wantCall: 2,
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
			opts := tc.toolOpts
			executions := 0
			if tc.wantToolExecutions != nil {
				opts.calls = &executions
			}
			a, db := setupRepeatGuardChat(t, mock, tc.seed, tc.toolName, opts)
			got, err := a.Chat(context.Background(), tc.userMsg, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want != "" && got.Content != tc.want {
				t.Fatalf("delivered = %q, want %q", got.Content, tc.want)
			}
			if tc.wantNotBareDuplicate && got.Content == repeatGuardStaleText {
				t.Fatalf("bare stale duplicate delivered: %q — a provenance note or the stuck message must lead", got.Content)
			}
			if mock.calls != tc.wantCall {
				t.Fatalf("model calls = %d, want %d", mock.calls, tc.wantCall)
			}
			if tc.wantToolExecutions != nil {
				if executions != *tc.wantToolExecutions {
					t.Errorf("tool executions = %d, want %d (the guard must never re-execute a recorded tool interaction)", executions, *tc.wantToolExecutions)
				}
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
				dupText := tc.seededDup
				if dupText == "" {
					dupText = stale
				}
				hist, err := db.GetConversationHistory("repeat-guard-conv", 100)
				if err != nil {
					t.Fatal(err)
				}
				dupCount := 0
				lastAssistant := ""
				for _, m := range hist {
					if m.Role == "assistant" {
						lastAssistant = m.Content
						if normalizeForRepeatCompare(m.Content) == normalizeForRepeatCompare(dupText) {
							dupCount++
						}
					}
				}
				if dupCount != 2 {
					t.Errorf("stored copies of the duplicate = %d, want exactly 2 (seeded only; the turn must save the stuck message, not a third copy)", dupCount)
				}
				if lastAssistant != stuck {
					t.Errorf("stored assistant message = %q, want the stuck message %q", lastAssistant, stuck)
				}
			}
		})
	}
}

// TestRepeatGuard_PriorStuckMessageNoCascade is the issue #570 regression:
// once repeatStuckMessage is persisted as an assistant message, subsequent
// turns must not cascade. Three shapes are pinned:
//   - the model ECHOES the prior stuck message: the guard must not fire at
//     all (stuck messages are excluded from the comparison corpus), so the
//     echo is delivered with a single model call and no directive;
//   - the model re-duplicates a stale answer after a stuck-message turn:
//     the guard fires, but the consecutive-identical emission is suppressed
//     into the concise follow-up variant — the exact same canned string is
//     never delivered back-to-back;
//   - the model keeps duplicating after a base THEN follow-up turn: the
//     carousel must terminate into the terminal hand-off instead of
//     oscillating base → follow-up → base forever (PR #574 review —
//     residual alternation).
func TestRepeatGuard_PriorStuckMessageNoCascade(t *testing.T) {
	stale := repeatGuardStaleText
	cases := []struct {
		name     string
		seed     [][2]string
		userMsg  string
		script   []*llm.Message
		want     string
		wantCall int
	}{
		{
			name:     "echo_of_prior_stuck_message_does_not_cascade",
			seed:     [][2]string{{"user", "I don't see the event on my calendar"}, {"assistant", stale}, {"user", "You are lying. There are no events."}, {"assistant", repeatStuckMessage}},
			userMsg:  "is it working now?",
			script:   []*llm.Message{{Role: "assistant", Content: repeatStuckMessage}},
			want:     repeatStuckMessage,
			wantCall: 1,
		},
		{
			name:     "second_consecutive_duplicate_delivers_follow_up_variant",
			seed:     [][2]string{{"assistant", stale}, {"user", "what about now?"}, {"assistant", repeatStuckMessage}},
			userMsg:  "and now?",
			script:   []*llm.Message{{Role: "assistant", Content: stale}, {Role: "assistant", Content: stale}},
			want:     repeatStuckFollowUpMessage,
			wantCall: 2,
		},
		{
			name:     "third_consecutive_guard_emission_terminates_into_hand_off",
			seed:     [][2]string{{"assistant", stale}, {"user", "what about now?"}, {"assistant", repeatStuckMessage}, {"user", "still stuck?"}, {"assistant", repeatStuckFollowUpMessage}},
			userMsg:  "and now?",
			script:   []*llm.Message{{Role: "assistant", Content: stale}, {Role: "assistant", Content: stale}},
			want:     repeatStuckTerminalMessage,
			wantCall: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := &staleSearchChatter{script: tc.script}
			a, _ := setupRepeatGuardChat(t, mock, tc.seed, "")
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
			for i, msgs := range mock.recorded {
				if n := countRepeatGuardDirectives(msgs); tc.wantCall == 1 && n != 0 {
					t.Errorf("recorded input %d carries the repeat-guard directive: %d occurrences (echo must not cascade)", i, n)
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

// TestStripProvenanceNote pins the wrapper-position contract of
// stripProvenanceNote: only a note leading the output (or sitting directly
// behind agentcore's single-paragraph outcome warning) is stripped; any
// other echo of the note text stays part of the compared text.
func TestStripProvenanceNote(t *testing.T) {
	note := receipt.UnverifiedResultNote
	const sep = "\n\n"
	cases := []struct {
		name   string
		output string
		want   string
	}{
		{"no_note_unchanged", "The two events are on your primary calendar.", "The two events are on your primary calendar."},
		{"empty_unchanged", "", ""},
		{"leading_note_stripped", note + sep + "the answer", "the answer"},
		{"warning_leading_note_stripped", "record_lookup (marked read-only) reported a failure; its effects are not verified." + sep + note + sep + "the answer", "the answer"},
		{"mid_sentence_echo_unchanged", "As noted, " + note + " — still true.", "As noted, " + note + " — still true."},
		{"later_paragraph_echo_unchanged", "First paragraph." + sep + "Second paragraph quoting " + note + " inline." + sep + "Third.", "First paragraph." + sep + "Second paragraph quoting " + note + " inline." + sep + "Third."},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripProvenanceNote(tc.output); got != tc.want {
				t.Errorf("stripProvenanceNote(%q) = %q, want %q", tc.output, got, tc.want)
			}
		})
	}
}
