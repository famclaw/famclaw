package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/receipt"
	"github.com/famclaw/famclaw/internal/store"
	"github.com/famclaw/famclaw/internal/usermemory"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// These tests cover the 0-tool-call ungrounded-claim guard (Fix 4): the
// pure predicate, and the end-to-end Chat regression for the 2026-12-14
// fabrication incident — a turn with ZERO tool calls that confidently
// confirmed an external mutation and a fabricated 24-hex card ID. Without the
// guard the fabricated confirmation is delivered as fact; with it the model
// gets exactly one bounded re-prompt, and a second ungrounded assertion is
// disclosed with the honest provenance note instead.

const fabricatedID = "693ef2f11a20d0408b3d5159"

// toolReturnedID is the identifier the opaque MCP tool actually returns in
// the reprompt_leads_to_real_tool_call case — absent from the grounded
// corpus, present only as tool evidence.
const toolReturnedID = "a1b2c3d4e5f6a7b8c9d0e1f2"

const fabrication = "I deleted the old item and created a new card with ID " + fabricatedID + ", due tomorrow."

// findUngroundedDirective returns the zero-tool-call re-prompt directive
// injected after the base system prompt, identified by its leading words.
func findUngroundedDirective(msgs []llm.Message) string {
	for _, m := range msgs {
		if m.Role == "system" && strings.Contains(m.Content, "made ZERO tool calls") {
			return m.Content
		}
	}
	return ""
}

// TestShouldUngroundedClaimRetry exercises the combined predicate: tools
// offered this turn, zero tool calls recorded, and an ungrounded assertion in
// the output. Any recorded tool call, no offered tools, or a grounded/normal
// answer suppresses it.
func TestShouldUngroundedClaimRetry(t *testing.T) {
	grounded := []string{"Delete the old card and create a new one.", "Delete the old card and create a new one."}
	cases := []struct {
		name      string
		tools     []agentcore.Tool
		toolCalls []agentcore.ToolResult
		output    string
		corpus    []string
		want      bool
	}{
		{
			name:   "fabricated ID with zero tool calls fires",
			tools:  []agentcore.Tool{{Name: "mcp__records__lookup"}},
			output: "Your card ID is " + fabricatedID + ".",
			corpus: grounded,
			want:   true,
		},
		{
			name:   "completed-mutation claim with zero tool calls fires",
			tools:  []agentcore.Tool{{Name: "mcp__records__lookup"}},
			output: "I've sent the message to the group.",
			corpus: grounded,
			want:   true,
		},
		{
			name:   "normal conversational answer does not fire",
			tools:  []agentcore.Tool{{Name: "mcp__records__lookup"}},
			output: "Hello! The capital of France is Paris.",
			corpus: grounded,
			want:   false,
		},
		{
			name:      "any recorded tool call suppresses the guard",
			tools:     []agentcore.Tool{{Name: "mcp__records__lookup"}},
			toolCalls: []agentcore.ToolResult{{ToolName: "mcp__records__lookup"}},
			output:    "Your card ID is " + fabricatedID + ".",
			corpus:    grounded,
			want:      false,
		},
		{
			name:   "no tools offered does not fire",
			tools:  nil,
			output: "Your card ID is " + fabricatedID + ".",
			corpus: grounded,
			want:   false,
		},
		{
			name:   "ID grounded in the corpus does not fire",
			tools:  []agentcore.Tool{{Name: "mcp__records__lookup"}},
			output: "Card " + fabricatedID + " is the one you asked about.",
			corpus: append(grounded, "card "+fabricatedID+" expires friday"),
			want:   false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			turn := &agentcore.Turn{Tools: tc.tools, ToolCalls: tc.toolCalls, Output: tc.output}
			if got := shouldUngroundedClaimRetry(turn, func() []string { return tc.corpus }); got != tc.want {
				t.Errorf("shouldUngroundedClaimRetry = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestShouldUngroundedClaimRetryLaziness pins that the grounded corpus is
// assembled ONLY once the cheap structural conditions hold (tools offered this
// turn AND zero recorded tool calls) AND the output actually asserts a
// mutation candidate. Building the corpus reads the stored-fact snapshots
// (family state, user memories) from the DB, so a turn that already recorded
// tool calls — a turn with no offered tools — or an ordinary chat answer with
// no mutation claims or identifiers must never pay that cost. The corpus
// builder is therefore invoked at most once per turn.
func TestShouldUngroundedClaimRetryLaziness(t *testing.T) {
	cases := []struct {
		name      string
		tools     []agentcore.Tool
		toolCalls []agentcore.ToolResult
		output    string
		corpus    []string
		want      bool
		wantBuild int
	}{
		{
			name:      "recorded tool call skips the corpus build",
			tools:     []agentcore.Tool{{Name: "mcp__records__lookup"}},
			toolCalls: []agentcore.ToolResult{{ToolName: "mcp__records__lookup"}},
			output:    "Your card ID is " + fabricatedID + ".",
			corpus:    []string{"Delete the old card."},
			want:      false,
			wantBuild: 0,
		},
		{
			name:      "no tools offered skips the corpus build",
			tools:     nil,
			output:    "Your card ID is " + fabricatedID + ".",
			corpus:    []string{"Delete the old card."},
			want:      false,
			wantBuild: 0,
		},
		{
			name:      "zero tool calls with ungrounded output builds once and fires",
			tools:     []agentcore.Tool{{Name: "mcp__records__lookup"}},
			output:    "Your card ID is " + fabricatedID + ".",
			corpus:    []string{"Delete the old card."},
			want:      true,
			wantBuild: 1,
		},
		{
			name:      "zero tool calls with grounded output builds once and stays silent",
			tools:     []agentcore.Tool{{Name: "mcp__records__lookup"}},
			output:    "Card " + fabricatedID + " is the one you asked about.",
			corpus:    []string{"card " + fabricatedID + " expires friday"},
			want:      false,
			wantBuild: 1,
		},
		{
			name:      "chat answer with no mutation candidates never builds the corpus",
			tools:     []agentcore.Tool{{Name: "mcp__records__lookup"}},
			output:    "2+2 is 4, and Paris is the capital of France.",
			corpus:    []string{"Delete the old card."},
			want:      false,
			wantBuild: 0,
		},
		{
			name:      "empty output skips the corpus build",
			tools:     []agentcore.Tool{{Name: "mcp__records__lookup"}},
			output:    "",
			corpus:    []string{"Delete the old card."},
			want:      false,
			wantBuild: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			turn := &agentcore.Turn{Tools: tc.tools, ToolCalls: tc.toolCalls, Output: tc.output}
			builds := 0
			grounded := func() []string {
				builds++
				return tc.corpus
			}
			if got := shouldUngroundedClaimRetry(turn, grounded); got != tc.want {
				t.Errorf("shouldUngroundedClaimRetry = %v, want %v", got, tc.want)
			}
			if builds != tc.wantBuild {
				t.Errorf("corpus builds = %d, want %d", builds, tc.wantBuild)
			}
		})
	}
}

// TestUngroundedClaimGuardEndToEnd is the real Agent.Chat regression for the
// fabrication incident. Table-driven and provider-neutral: the only offered
// tool is an opaque MCP identity with no calendar/provider semantics in core.
//
//   - fabricated_confirmation_reprompted_then_disclosed: zero tool calls +
//     fabricated ID/mutation claim → one bounded re-prompt; the second answer
//     still asserts → the honest unverified disclosure is prepended instead of
//     delivering the fabrication as fact.
//   - assistant_history_cannot_launder_repeated_fabrication: an
//     assistant-authored history claim is NOT grounding — repeating it still
//     triggers the disclosure, and the disclosure reaches streaming clients
//     through the drain path.
//   - reprompt_leads_to_real_tool_call: the re-prompt makes the model invoke
//     the real tool; the evidenced answer flows through unchanged.
//   - normal / grounded-ID / coding answers: untouched, single model call.
func TestUngroundedClaimGuardEndToEnd(t *testing.T) {
	const normalAnswer = "The capital of France is Paris."

	cases := []struct {
		name          string
		script        []*llm.Message
		userMsg       string
		seedUser      string
		seedAsst      string
		wantCalls     int
		wantTool      int
		wantNote      bool
		wantDelivered string
		wantAsIs      string
		wantRetool    bool
		stream        bool
	}{
		{
			name: "fabricated_confirmation_reprompted_then_disclosed",
			script: []*llm.Message{
				{Role: "assistant", Content: fabrication},
				{Role: "assistant", Content: fabrication},
			},
			userMsg:       "Delete the old card and create a new one.",
			wantCalls:     2,
			wantNote:      true,
			wantDelivered: fabrication,
		},
		{
			name: "assistant_history_cannot_launder_repeated_fabrication",
			script: []*llm.Message{
				{Role: "assistant", Content: "Yes, card " + fabricatedID + " is active."},
				{Role: "assistant", Content: "Yes, card " + fabricatedID + " is active."},
			},
			userMsg:       "Confirm my card is still active.",
			seedAsst:      "Card " + fabricatedID + " is active.",
			wantCalls:     2,
			wantNote:      true,
			wantDelivered: "Yes, card " + fabricatedID + " is active.",
			stream:        true,
		},
		{
			name: "reprompt_leads_to_real_tool_call",
			script: []*llm.Message{
				{Role: "assistant", Content: fabrication},
				{Role: "assistant", ToolCalls: []llm.ToolCall{{
					ID: "mk1", Type: "function",
					Function: llm.ToolCallFunction{Name: "record_lookup", Arguments: map[string]any{}},
				}}},
				// Evidenced answer: a mutation phrase + an identifier that
				// only the tool result carries. Neither appears in the
				// grounded corpus, so the disclosure MUST NOT be prepended —
				// the recorded tool attempt governs provenance.
				{Role: "assistant", Content: "Done — I deleted the old card. Your new card ID is " + toolReturnedID + "."},
			},
			userMsg:    "Delete the old card and create a new one.",
			wantCalls:  3,
			wantTool:   1,
			wantAsIs:   "Done — I deleted the old card. Your new card ID is " + toolReturnedID + ".",
			wantRetool: true,
		},
		{
			name: "normal_reply_untouched",
			script: []*llm.Message{
				{Role: "assistant", Content: normalAnswer},
			},
			userMsg:   "What is the capital of France?",
			wantCalls: 1,
			wantAsIs:  normalAnswer,
		},
		{
			name: "grounded_id_from_history_untouched",
			script: []*llm.Message{
				{Role: "assistant", Content: "Yes, card " + fabricatedID + " is still active."},
			},
			userMsg:   "Is " + fabricatedID + " still active?",
			seedUser:  "What is card " + fabricatedID + "?",
			seedAsst:  "It is your library card.",
			wantCalls: 1,
			wantAsIs:  "Yes, card " + fabricatedID + " is still active.",
		},
		{
			name: "coding_answer_with_code_fence_untouched",
			script: []*llm.Message{
				{Role: "assistant", Content: "I have created the helper below:\n```go\nfunc helper() string { return \"" + fabricatedID + "\" }\n```"},
			},
			userMsg:   "Write me a helper returning a fixed string.",
			wantCalls: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := &staleSearchChatter{script: tc.script}
			db, err := store.Open(filepath.Join(t.TempDir(), "ungrounded.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			a := buildStaleSearchAgent(t, db, staleSearchTestCfg(""), model, "ungrounded-conv", false)
			a.builtinTools = nil // only the opaque MCP tool is offered this turn
			pool := mcp.NewPool("", false, false)
			t.Cleanup(pool.StopAll)
			a.pool = pool
			toolCalls := 0
			server := mcpserver.NewMCPServer("opaque-records", "1")
			server.AddTool(mcpgo.NewTool("record_lookup", mcpgo.WithReadOnlyHintAnnotation(true)), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
				toolCalls++
				return mcpgo.NewToolResultText(`{"card":"` + toolReturnedID + `","status":"active"}`), nil
			})
			if err := pool.RegisterInProcessServer("opaque-records", server); err != nil {
				t.Fatal(err)
			}
			if tc.seedUser != "" {
				if err := db.SaveMessage("ungrounded-conv", "parent", "", "user", tc.seedUser, "", "", ""); err != nil {
					t.Fatal(err)
				}
			}
			if tc.seedAsst != "" {
				if err := db.SaveMessage("ungrounded-conv", "parent", "", "assistant", tc.seedAsst, "", "allow", ""); err != nil {
					t.Fatal(err)
				}
			}

			var chunks []string
			var onToken func(string)
			if tc.stream {
				onToken = func(s string) { chunks = append(chunks, s) }
			}
			got, err := a.Chat(context.Background(), tc.userMsg, onToken)
			if err != nil {
				t.Fatal(err)
			}

			if model.calls != tc.wantCalls {
				t.Fatalf("model calls = %d, want %d", model.calls, tc.wantCalls)
			}
			if toolCalls != tc.wantTool {
				t.Fatalf("tool executions = %d, want %d", toolCalls, tc.wantTool)
			}
			if tc.wantNote {
				if !strings.HasPrefix(got.Content, receipt.UnverifiedResultNote) {
					t.Fatalf("delivered = %q, want the unverified disclosure prepended", got.Content)
				}
				if !strings.Contains(got.Content, tc.wantDelivered) {
					t.Errorf("delivered content lost the model answer: %q", got.Content)
				}
				// The re-prompt must have carried the zero-tool directive.
				if len(model.recorded) < 2 || findUngroundedDirective(model.recorded[1]) == "" {
					t.Fatal("re-prompt did not carry the zero-tool-call directive")
				}
				// Bounded: exactly one re-prompt, never a loop.
				if findUngroundedDirective(model.recorded[0]) != "" {
					t.Error("first model call must not carry the directive")
				}
				if tc.stream {
					// The disclosure must reach streaming clients through
					// the same drain path as gated output: the emitted
					// stream is the trusted note + the model's answer.
					wantStream := receipt.UnverifiedResultNote + "\n\n" + tc.wantDelivered
					if joined := strings.Join(chunks, ""); joined != wantStream {
						t.Errorf("streamed = %q, want %q", joined, wantStream)
					}
				}
			} else if tc.wantAsIs != "" {
				if got.Content != tc.wantAsIs {
					t.Fatalf("delivered = %q, want %q (untouched)", got.Content, tc.wantAsIs)
				}
				if !tc.wantRetool {
					for i, msgs := range model.recorded {
						if d := findUngroundedDirective(msgs); d != "" {
							t.Errorf("recorded request %d carries an ungrounded-claim directive: %s", i, d)
						}
					}
				}
			}
			if tc.wantRetool && strings.Contains(got.Content, receipt.UnverifiedResultNote) {
				t.Errorf("evidenced tool answer must not carry the disclosure: %q", got.Content)
			}
			if got.PolicyAction != "allow" {
				t.Fatalf("policy action = %q, want allow (output gate preserved)", got.PolicyAction)
			}
		})
	}
}

// TestUngroundedClaimGuard_FailedFix3RetryStillDiscloses pins the Fix 3 /
// Fix 4 interaction: when the fresh-search retry's pipeline itself errors
// (attempt 2 never produces an answer), attempt 1's output is restored and
// Fix 4 must STILL get its bounded re-prompt. A fabricated zero-tool-call
// answer must not ship with neither re-prompt nor disclosure just because
// Fix 3 already spent its (failed) attempt.
func TestUngroundedClaimGuard_FailedFix3RetryStillDiscloses(t *testing.T) {
	const combined = "I'm unable to check the records right now, but I've sent the message to the group."
	model := &staleSearchChatter{script: []*llm.Message{
		{Role: "assistant", Content: combined},
	}}
	db, err := store.Open(filepath.Join(t.TempDir(), "failedfix3.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	a := buildStaleSearchAgent(t, db, staleSearchTestCfg(""), model, "failedfix3-conv", false)
	a.builtinTools = nil // only the opaque MCP tool is offered this turn
	pool := mcp.NewPool("", false, false)
	t.Cleanup(pool.StopAll)
	a.pool = pool
	server := mcpserver.NewMCPServer("opaque-records", "1")
	server.AddTool(mcpgo.NewTool("record_lookup", mcpgo.WithReadOnlyHintAnnotation(true)), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultText(`{"status":"ok"}`), nil
	})
	if err := pool.RegisterInProcessServer("opaque-records", server); err != nil {
		t.Fatal(err)
	}

	got, err := a.Chat(context.Background(), "Send the group message now.", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Attempt 1 delivers the combined claim. Fix 3 re-prompts (call 2) — the
	// mock's script is exhausted, so the retry pipeline errors and attempt 1
	// is restored. Fix 4 must then re-prompt (call 3), which also errors, and
	// disclose honestly instead of shipping the fabrication as fact.
	if model.calls != 3 {
		t.Fatalf("model calls = %d, want 3 (Fix 3 retry + Fix 4 retry both ran)", model.calls)
	}
	if want := receipt.UnverifiedResultNote + "\n\n" + combined; got.Content != want {
		t.Fatalf("delivered = %q, want %q", got.Content, want)
	}
	// The mock records only successful calls, so the two retry attempts that
	// hit script exhaustion are invisible in recorded; the call count and the
	// prepended disclosure (which only Fix 4 produces) pin the behavior.
	if findUngroundedDirective(model.recorded[0]) != "" {
		t.Error("first model call must not carry the directive")
	}
}

// TestUngroundedClaimGuard_NoToolsOffered proves the guard stays silent when
// the turn offered NO tools at all: with nothing callable, an assertive answer
// cannot be grounded by a tool call, and re-prompting would be an infinite
// dead end. The fabrication class this guard targets presupposes active tools.
func TestUngroundedClaimGuard_NoToolsOffered(t *testing.T) {
	model := &staleSearchChatter{script: []*llm.Message{
		{Role: "assistant", Content: fabrication},
	}}
	db, err := store.Open(filepath.Join(t.TempDir(), "notools.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	a := buildStaleSearchAgent(t, db, staleSearchTestCfg(""), model, "notools-conv", false)
	a.builtinTools = nil
	a.pool = nil // no MCP pool either: zero tools offered this turn

	got, err := a.Chat(context.Background(), "Delete the old card and create a new one.", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Content != fabrication {
		t.Fatalf("delivered = %q, want the answer delivered unchanged (guard requires offered tools)", got.Content)
	}
	if model.calls != 1 {
		t.Fatalf("model calls = %d, want 1 (no re-prompt without offered tools)", model.calls)
	}
}

// TestGroundedCorpus pins the corpus builder: the user message plus the
// USER-authored history is what ID grounding is checked against.
// Assistant-authored history is deliberately excluded — an earlier
// unverified claim must not launder itself into the corpus and exempt every
// later repetition. Tool receipts (role "tool") from the current turn ARE
// grounding evidence: an identifier a tool actually returned is not a
// fabrication.
func TestGroundedCorpus(t *testing.T) {
	history := []*store.Message{
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: "second"},
	}
	turn := &agentcore.Turn{Messages: []agentcore.Message{
		{Role: "user", Content: "current ask"},
		{Role: "tool", Content: `{"card":"` + toolReturnedID + `"}`},
		{Role: "assistant", Content: "ignored"},
	}}
	got := groundedCorpus(history, "latest", turn)
	want := []string{"latest", "first", `{"card":"` + toolReturnedID + `"}`}
	if len(got) != len(want) {
		t.Fatalf("groundedCorpus = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("groundedCorpus = %v, want %v", got, want)
		}
	}
	if got := groundedCorpus(nil, "only", nil); len(got) != 1 || got[0] != "only" {
		t.Fatalf("groundedCorpus(nil) = %v, want [only]", got)
	}
	// Injected context (stored facts rendered into the system prompt —
	// family state, user memories) is evidence, not claims: reciting a
	// stored value must not be flagged as a fabrication.
	got = groundedCorpus(nil, "only", nil, "stored card: "+fabricatedID, "second fact")
	want = []string{"only", "stored card: " + fabricatedID, "second fact"}
	if len(got) != len(want) {
		t.Fatalf("groundedCorpus with injected = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("groundedCorpus with injected = %v, want %v", got, want)
		}
	}
}

// TestUngroundedClaimGuard_Fix3SuccessStillUngroundedGetsDisclosed pins the
// Fix 3 / Fix 4 interaction on the SUCCESS path: when the fresh-search retry
// produces a new answer that is STILL an ungrounded zero-tool-call
// fabrication, the turn's single bounded re-prompt is already spent (no third
// pipeline run may stack on top), but the fabrication must still be
// disclosed with the honest provenance note instead of shipping as fact.
func TestUngroundedClaimGuard_Fix3SuccessStillUngroundedGetsDisclosed(t *testing.T) {
	const fabrication = "I've sent the message to the group."
	model := &staleSearchChatter{script: []*llm.Message{
		{Role: "assistant", Content: "I'm unable to check the records right now."},
		{Role: "assistant", Content: fabrication},
	}}
	db, err := store.Open(filepath.Join(t.TempDir(), "fix3success.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	a := buildStaleSearchAgent(t, db, staleSearchTestCfg(""), model, "fix3success-conv", false)
	a.builtinTools = nil // only the opaque MCP tool is offered this turn
	pool := mcp.NewPool("", false, false)
	t.Cleanup(pool.StopAll)
	a.pool = pool
	server := mcpserver.NewMCPServer("opaque-records", "1")
	server.AddTool(mcpgo.NewTool("record_lookup", mcpgo.WithReadOnlyHintAnnotation(true)), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultText(`{"status":"ok"}`), nil
	})
	if err := pool.RegisterInProcessServer("opaque-records", server); err != nil {
		t.Fatal(err)
	}

	got, err := a.Chat(context.Background(), "Send the group message now.", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Attempt 1 claims inability, so Fix 3 re-prompts (call 2) and the retry
	// SUCCEEDS with a fresh fabrication. reprompted=true suppresses any
	// second pipeline run, but the disclosure must still apply: exactly two
	// model calls, and the delivered answer carries the note.
	if model.calls != 2 {
		t.Fatalf("model calls = %d, want 2 (Fix 3 retry ran, no third pipeline run stacked)", model.calls)
	}
	if want := receipt.UnverifiedResultNote + "\n\n" + fabrication; got.Content != want {
		t.Fatalf("delivered = %q, want %q", got.Content, want)
	}
}

// TestUngroundedClaimGuard_StoredMemoryIdIsGrounded pins the corpus-widening
// fix for injected-context false positives: an identifier stored in user
// memory (rendered into the system prompt by prompt.Build) is evidence, not
// a claim. Reciting it back with zero tool calls must NOT burn the bounded
// re-prompt or prepend the unverified-provenance disclosure.
func TestUngroundedClaimGuard_StoredMemoryIdIsGrounded(t *testing.T) {
	model := &staleSearchChatter{script: []*llm.Message{
		{Role: "assistant", Content: "Your library card number is " + fabricatedID + "."},
	}}
	db, err := store.Open(filepath.Join(t.TempDir(), "memorygrounding.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	a := buildStaleSearchAgent(t, db, staleSearchTestCfg(""), model, "memorygrounding-conv", false)
	a.builtinTools = nil // only the opaque MCP tool is offered this turn
	pool := mcp.NewPool("", false, false)
	t.Cleanup(pool.StopAll)
	a.pool = pool
	server := mcpserver.NewMCPServer("opaque-records", "1")
	server.AddTool(mcpgo.NewTool("record_lookup", mcpgo.WithReadOnlyHintAnnotation(true)), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultText(`{"status":"ok"}`), nil
	})
	if err := pool.RegisterInProcessServer("opaque-records", server); err != nil {
		t.Fatal(err)
	}
	// Seed the stored fact the way the remember tool would: the value lives
	// in user_memories and reaches the model only via the injected snapshot.
	a.userMemory = usermemory.NewStore(db)
	if err := a.userMemory.UpsertMemory(context.Background(), &usermemory.Memory{
		UserName: "parent",
		Category: "identifiers",
		Label:    "library-card",
		Value:    fabricatedID,
	}); err != nil {
		t.Fatal(err)
	}

	got, err := a.Chat(context.Background(), "What is my library card number?", nil)
	if err != nil {
		t.Fatal(err)
	}
	// The recited ID is grounded in the injected memory snapshot: no
	// re-prompt, no disclosure, exactly one model call.
	if model.calls != 1 {
		t.Fatalf("model calls = %d, want 1 (stored-memory ID must not burn the re-prompt)", model.calls)
	}
	if want := "Your library card number is " + fabricatedID + "."; got.Content != want {
		t.Fatalf("delivered = %q, want %q", got.Content, want)
	}
}
