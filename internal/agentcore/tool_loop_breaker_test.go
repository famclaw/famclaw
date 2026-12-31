package agentcore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/diag"
	"github.com/famclaw/famclaw/internal/llm"
)

// callTool builds a tool call with the given id, name, and arguments.
func callTool(id, name string, args map[string]any) llm.ToolCall {
	return llm.ToolCall{ID: id, Function: llm.ToolCallFunction{Name: name, Arguments: args}}
}

// transcriptCheck asserts that the transcript fed to LLM call #callIdx+1
// contains at least one tool message including substr.
type transcriptCheck struct {
	callIdx int
	substr  string
}

// TestToolLoopBreaker covers the deterministic in-turn loop breaker: a hint
// on the second execution failure of a tool, a block+break on the third, a
// block+break when an identical call repeats a failure, and a block+break
// when consecutive failures alternate between tools. Every break grants the
// model exactly one corrective cycle (its new tool calls are not run) and
// prepends an honest summary instead of the iteration-limit note. Normal
// multi-step turns and corrected retries are unaffected.
func TestToolLoopBreaker(t *testing.T) {
	const searchFail = "simulated search failure"

	cases := []struct {
		name             string
		tools            []string
		initial          []llm.ToolCall
		responses        []llm.Message
		handler          func(callNum int, name string, args map[string]any) (string, error)
		wantHandlerCalls int
		wantLLMCalls     int
		transcriptChecks []transcriptCheck
		wantOutputHas    []string
		wantOutputNot    []string
		wantFailures     int
		wantSkipErrs     []error
		wantSkipOutputs  []string
	}{
		{
			name:  "identical repeat blocks the tool and breaks",
			tools: []string{"builtin__search"},
			initial: []llm.ToolCall{
				callTool("c1", "builtin__search", map[string]any{"query": "cats"}),
				callTool("c2", "builtin__search", map[string]any{"query": "cats"}),
				callTool("c3", "builtin__search", map[string]any{"query": "cats"}),
			},
			responses: []llm.Message{{
				Role:      "assistant",
				Content:   "retrying",
				ToolCalls: []llm.ToolCall{callTool("c4", "builtin__search", map[string]any{"query": "cats"})},
			}},
			handler: func(int, string, map[string]any) (string, error) { return "", errors.New(searchFail) },
			// c1 executes and fails; c2 is the identical repeat (dedup +
			// breaker); c3 is refused because the tool is blocked. The
			// single corrective LLM call carries the dedup correction and
			// its retry request is dropped.
			wantHandlerCalls: 1,
			wantLLMCalls:     1,
			transcriptChecks: []transcriptCheck{{callIdx: 0, substr: "already failed earlier in this turn"}},
			wantOutputHas:    []string{"Stopped calling", "identical call already failed"},
			wantFailures:     1,
			wantSkipErrs:     []error{ErrToolAlreadyFailed, ErrToolLoopBlocked},
			// The dedup skip carries no Output; the breaker refusal records
			// the refusal text so the ToolResult is self-describing.
			wantSkipOutputs: []string{"", toolBlockedRefusal},
		},
		{
			name:    "hint on second failure, break on third",
			tools:   []string{"builtin__search"},
			initial: []llm.ToolCall{callTool("c1", "builtin__search", map[string]any{"query": "q1"})},
			responses: []llm.Message{
				{Role: "assistant", Content: "r1", ToolCalls: []llm.ToolCall{callTool("c2", "builtin__search", map[string]any{"query": "q2"})}},
				{Role: "assistant", Content: "r2", ToolCalls: []llm.ToolCall{callTool("c3", "builtin__search", map[string]any{"query": "q3"})}},
				{Role: "assistant", Content: "giving up"},
			},
			handler: func(int, string, map[string]any) (string, error) { return "", errors.New(searchFail) },
			// Three distinct failing executions: the second carries the
			// corrective hint in the transcript fed to LLM call #2, the
			// third trips the break; one corrective call closes the turn.
			wantHandlerCalls: 3,
			wantLLMCalls:     3,
			transcriptChecks: []transcriptCheck{{callIdx: 1, substr: "Re-plan before continuing"}},
			wantOutputHas:    []string{"3 failed attempts"},
			wantFailures:     3,
		},
		{
			name:  "oscillating failures break the loop",
			tools: []string{"builtin__alpha", "builtin__beta"},
			initial: []llm.ToolCall{
				callTool("a1", "builtin__alpha", map[string]any{"q": "1"}),
			},
			responses: []llm.Message{
				{Role: "assistant", Content: "r1", ToolCalls: []llm.ToolCall{callTool("b1", "builtin__beta", map[string]any{"q": "1"})}},
				{Role: "assistant", Content: "r2", ToolCalls: []llm.ToolCall{callTool("a2", "builtin__alpha", map[string]any{"q": "2"})}},
				{Role: "assistant", Content: "r3", ToolCalls: []llm.ToolCall{callTool("b2", "builtin__beta", map[string]any{"q": "2"})}},
			},
			handler: func(int, string, map[string]any) (string, error) { return "", errors.New(searchFail) },
			// A,B,A,B with differing args: four executions, all failures.
			// The oscillation detector breaks on the fourth; one corrective
			// call closes the turn.
			wantHandlerCalls: 4,
			wantLLMCalls:     4,
			wantOutputHas:    []string{"alternating"},
			wantFailures:     4,
		},
		{
			name:  "success resets the oscillation run",
			tools: []string{"builtin__alpha", "builtin__beta"},
			initial: []llm.ToolCall{
				callTool("a1", "builtin__alpha", map[string]any{"q": "1"}),
			},
			responses: []llm.Message{
				{Role: "assistant", Content: "r1", ToolCalls: []llm.ToolCall{callTool("b1", "builtin__beta", map[string]any{"q": "1"})}},
				{Role: "assistant", Content: "r2", ToolCalls: []llm.ToolCall{callTool("a2", "builtin__alpha", map[string]any{"q": "2"})}},
				{Role: "assistant", Content: "r3", ToolCalls: []llm.ToolCall{callTool("b2", "builtin__beta", map[string]any{"q": "2"})}},
				{Role: "assistant", Content: "recovered"},
			},
			handler: func(_ int, name string, args map[string]any) (string, error) {
				if name == "builtin__alpha" && args["q"] == "2" {
					return "ok", nil
				}
				return "", errors.New(searchFail)
			},
			// A,B fail; A then succeeds (resets the run); B fails twice.
			// No oscillation, no break: the turn completes normally.
			wantHandlerCalls: 4,
			wantLLMCalls:     4,
			wantOutputHas:    []string{"recovered"},
			wantOutputNot:    []string{"Stopped calling", "alternating"},
			wantFailures:     3,
		},
		{
			name:    "normal multi-step turn is unaffected",
			tools:   []string{"builtin__alpha", "builtin__beta"},
			initial: []llm.ToolCall{callTool("a1", "builtin__alpha", map[string]any{"x": "1"})},
			responses: []llm.Message{
				{Role: "assistant", Content: "r1", ToolCalls: []llm.ToolCall{callTool("b1", "builtin__beta", map[string]any{"x": "1"})}},
				{Role: "assistant", Content: "all done"},
			},
			handler:          func(int, string, map[string]any) (string, error) { return "ok", nil },
			wantHandlerCalls: 2,
			wantLLMCalls:     2,
			wantOutputHas:    []string{"all done"},
			wantOutputNot:    []string{"Stopped calling"},
		},
		{
			name:  "corrected retry is unaffected",
			tools: []string{"builtin__alpha"},
			initial: []llm.ToolCall{
				callTool("a1", "builtin__alpha", map[string]any{"q": "bad"}),
			},
			responses: []llm.Message{
				{Role: "assistant", Content: "r1", ToolCalls: []llm.ToolCall{callTool("a2", "builtin__alpha", map[string]any{"q": "good"})}},
				{Role: "assistant", Content: "recovered"},
			},
			handler: func(_ int, _ string, args map[string]any) (string, error) {
				if args["q"] == "bad" {
					return "", errors.New(searchFail)
				}
				return "ok", nil
			},
			// One failure, then a corrected success: no hint (only one
			// failure), no break, no summary.
			wantHandlerCalls: 2,
			wantLLMCalls:     2,
			wantOutputHas:    []string{"recovered"},
			wantOutputNot:    []string{"Stopped calling", "failed twice this turn"},
			wantFailures:     1,
		},
		{
			name:    "flaky tool recovers after a success",
			tools:   []string{"builtin__search"},
			initial: []llm.ToolCall{callTool("c1", "builtin__search", map[string]any{"query": "q1"})},
			responses: []llm.Message{
				{Role: "assistant", Content: "r1", ToolCalls: []llm.ToolCall{callTool("c2", "builtin__search", map[string]any{"query": "q2"})}},
				{Role: "assistant", Content: "r2", ToolCalls: []llm.ToolCall{callTool("c3", "builtin__search", map[string]any{"query": "q3"})}},
				{Role: "assistant", Content: "r3", ToolCalls: []llm.ToolCall{callTool("c4", "builtin__search", map[string]any{"query": "q4"})}},
				{Role: "assistant", Content: "done"},
			},
			handler: func(_ int, _ string, args map[string]any) (string, error) {
				if args["query"] == "q3" {
					return "ok", nil
				}
				return "", errors.New(searchFail)
			},
			// q1 and q2 fail (the second carries the hint); the q3 success
			// resets the counter, so the later q4 failure counts as the
			// first again: no break, the turn completes normally.
			wantHandlerCalls: 4,
			wantLLMCalls:     4,
			transcriptChecks: []transcriptCheck{{callIdx: 1, substr: "Re-plan before continuing"}},
			wantOutputHas:    []string{"done"},
			wantOutputNot:    []string{"Stopped calling"},
			wantFailures:     3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The detailed break summary is a diagnostic: it is logged, not
			// shown. Capture logs so wantOutputHas can assert on either the
			// user output or the audit log.
			var logs bytes.Buffer
			oldLog := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(oldLog)
			chatter := &dedupChatter{responses: tc.responses}
			var handlerCalls int
			deps := ToolLoopDeps{
				MaxIterations: 10,
				BuiltinHandler: func(_ context.Context, name string, args map[string]any) (string, error) {
					handlerCalls++
					return tc.handler(handlerCalls, name, args)
				},
				ClientFactory: func(*Turn) llm.Chatter { return chatter },
			}
			tools := make([]Tool, 0, len(tc.tools))
			for _, name := range tc.tools {
				tools = append(tools, Tool{Name: name})
			}
			turn := &Turn{
				User:  &config.UserConfig{Name: "tester", Role: "child"},
				Tools: tools,
			}
			turn.SetMeta("pending_tool_calls", tc.initial)
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "go"}})

			stage := NewStageToolLoop(deps)
			if err := stage(context.Background(), turn); err != nil {
				t.Fatalf("stage error: %v", err)
			}

			if handlerCalls != tc.wantHandlerCalls {
				t.Errorf("handler calls = %d, want %d", handlerCalls, tc.wantHandlerCalls)
			}
			if chatter.callCount != tc.wantLLMCalls {
				t.Errorf("LLM calls = %d, want %d", chatter.callCount, tc.wantLLMCalls)
			}
			for _, check := range tc.transcriptChecks {
				if check.callIdx >= len(chatter.captured) {
					t.Fatalf("LLM call #%d not made; captured %d calls", check.callIdx+1, len(chatter.captured))
				}
				found := false
				for _, m := range chatter.captured[check.callIdx] {
					if m.Role == "tool" && strings.Contains(m.Content, check.substr) {
						found = true
					}
				}
				if !found {
					t.Errorf("tool message containing %q missing from LLM call #%d transcript", check.substr, check.callIdx+1)
				}
			}
			for _, want := range tc.wantOutputHas {
				if !strings.Contains(turn.Output, want) && !strings.Contains(logs.String(), want) {
					t.Errorf("output/log missing %q; output = %q logs = %q", want, turn.Output, logs.String())
				}
			}
			for _, absent := range tc.wantOutputNot {
				if strings.Contains(turn.Output, absent) {
					t.Errorf("output must not contain %q; output = %q", absent, turn.Output)
				}
			}
			if strings.Contains(turn.Output, "Stopped calling") {
				t.Errorf("break summary jargon leaked to user output: %q", turn.Output)
			}
			var fails int
			var skipErrs []error
			var skipOutputs []string
			for _, tr := range turn.ToolCalls {
				if tr.Outcome == OutcomeFailure && tr.Disposition == DispositionAttempted {
					fails++
				}
				if tr.Disposition == DispositionSkipped && tr.Error != nil {
					skipErrs = append(skipErrs, tr.Error)
					skipOutputs = append(skipOutputs, tr.Output)
				}
			}
			if fails != tc.wantFailures {
				t.Errorf("attempted failures = %d, want %d (results: %+v)", fails, tc.wantFailures, turn.ToolCalls)
			}
			if len(skipErrs) != len(tc.wantSkipErrs) {
				t.Fatalf("skipped results = %+v, want %d", skipErrs, len(tc.wantSkipErrs))
			}
			for i, want := range tc.wantSkipErrs {
				if !errors.Is(skipErrs[i], want) {
					t.Errorf("skipped result %d = %v, want %v", i, skipErrs[i], want)
				}
			}
			for i, want := range tc.wantSkipOutputs {
				if want == "" {
					continue
				}
				if skipOutputs[i] != want {
					t.Errorf("skipped result %d Output = %q, want %q", i, skipOutputs[i], want)
				}
			}
		})
	}
}

// TestReplanHint table-tests error-aware hint generation: the hint names the
// failing tool, carries the sanitized failure category, and never leaks raw
// error text or secrets to the model.
func TestReplanHint(t *testing.T) {
	cases := []struct {
		name      string
		tool      string
		err       error
		wantHas   []string
		wantNot   []string
		wantCateg string
	}{
		{
			name:      "http 403 classifies as authentication",
			tool:      "builtin__web_fetch",
			err:       errors.New("fetch failed: HTTP 403 forbidden"),
			wantHas:   []string{"builtin__web_fetch", "rejected the credentials or permission", "Re-plan before continuing"},
			wantCateg: diag.ClassAuth,
		},
		{
			name:      "http 404 classifies as not found",
			tool:      "builtin__web_fetch",
			err:       fmt.Errorf("GET https://example/x returned status code 404"),
			wantHas:   []string{"was not found"},
			wantCateg: diag.ClassNotFound,
		},
		{
			name:      "timeout sentinel classifies as timeout",
			tool:      "mcp__search",
			err:       fmt.Errorf("calling tool: %w", context.DeadlineExceeded),
			wantHas:   []string{"timed out"},
			wantCateg: diag.ClassTimeout,
		},
		{
			name:      "invalid argument error gets argument category",
			tool:      "mcp__calendar",
			err:       errors.New("invalid date format in 'start' argument"),
			wantHas:   []string{"arguments were invalid or missing"},
			wantCateg: "invalid_arguments",
		},
		{
			name:      "missing activation error gets activation category",
			tool:      "mcp__phone",
			err:       errors.New("tool group not activated for this turn"),
			wantHas:   []string{"tool or its activation is missing"},
			wantCateg: "missing_activation",
		},
		{
			name:      "unclassified error gets generic guidance",
			tool:      "builtin__search",
			err:       errors.New("simulated search failure"),
			wantHas:   []string{"the call failed"},
			wantCateg: diag.ClassUnknown,
		},
		{
			name:    "secrets in the error never reach the hint",
			tool:    "builtin__web_fetch",
			err:     errors.New("unauthorized: invalid api key sk-test-1111111111111111 for Bearer token abcdef"),
			wantHas: []string{"rejected the credentials or permission"},
			wantNot: []string{"sk-test-1111111111111111", "abcdef"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hint := replanHint(tc.tool, toolFailHintThreshold, tc.err)
			for _, want := range tc.wantHas {
				if !strings.Contains(hint, want) {
					t.Errorf("hint %q missing %q", hint, want)
				}
			}
			for _, absent := range tc.wantNot {
				if strings.Contains(hint, absent) {
					t.Errorf("hint leaked secret/raw text %q: %q", absent, hint)
				}
			}
			if tc.wantCateg != "" && failureCategory(tc.err) != tc.wantCateg {
				t.Errorf("failureCategory(%v) = %q, want %q", tc.err, failureCategory(tc.err), tc.wantCateg)
			}
		})
	}
}

// TestReplanHintSingleRetryCap verifies the one-shot recovery budget: the
// hint fires exactly once per tool (at the hint threshold), a further
// failure with a different error still breaks on the third strike, and no
// second hint is ever issued.
func TestReplanHintSingleRetryCap(t *testing.T) {
	b := newToolLoopBreaker("tester")
	err1 := errors.New("invalid date format")
	err2 := errors.New("HTTP 403 forbidden")
	err3 := errors.New("connection refused")

	hints := 0
	for _, err := range []error{err1, err2, err3, err3} {
		if h := b.recordFailure("mcp__calendar", err); strings.Contains(h, "Re-plan before continuing") {
			hints++
		}
	}
	if hints != 1 {
		t.Errorf("hint count = %d, want exactly 1 (one-shot re-plan budget)", hints)
	}
	if !b.isBlocked("mcp__calendar") || !b.brokeOut {
		t.Errorf("tool not blocked after %d failures: blocked=%v brokeOut=%v", 3, b.isBlocked("mcp__calendar"), b.brokeOut)
	}
}

// TestToolLoopBreakerOscillationPeriod table-tests the cycle detector over
// the consecutive-failure run: a repeating pattern of >= 2 tools is detected
// only once the run is at least oscillationMinRun long.
func TestToolLoopBreakerOscillationPeriod(t *testing.T) {
	cases := []struct {
		name string
		run  []string
		want int
	}{
		{"two-tool cycle", []string{"A", "B", "A", "B"}, 2},
		{"three-tool cycle", []string{"A", "B", "C", "A", "B", "C"}, 3},
		{"four-tool cycle", []string{"A", "B", "C", "D", "A", "B", "C", "D"}, 4},
		{"repeated cycle", []string{"A", "B", "A", "B", "A", "B"}, 2},
		{"too short", []string{"A", "B"}, 0},
		{"near miss", []string{"A", "B", "A"}, 0},
		{"non-cyclic tail", []string{"A", "B", "A", "A"}, 0},
		{"single tool run", []string{"A", "A", "A", "A"}, 2},
		{"empty run", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newToolLoopBreaker("tester")
			b.failureRun = append(b.failureRun, tc.run...)
			if got := b.oscillationPeriod(); got != tc.want {
				t.Errorf("oscillationPeriod() = %d, want %d (run %v)", got, tc.want, tc.run)
			}
		})
	}
}

// TestToolLoopBreakerRecordSuccessResetsRun verifies a successful call clears
// the consecutive-failure run so the oscillation detector starts over, and
// clears the successful tool's own failure counter while leaving other
// tools' counters untouched.
func TestToolLoopBreakerRecordSuccessResetsRun(t *testing.T) {
	b := newToolLoopBreaker("tester")
	b.failures["A"] = 2
	b.failures["B"] = 1
	b.failureRun = []string{"A", "B", "A", "B"}
	if b.oscillationPeriod() != 2 {
		t.Fatalf("expected cycle detection before reset, got %d", b.oscillationPeriod())
	}
	b.recordSuccess("A")
	if len(b.failureRun) != 0 {
		t.Errorf("failure run = %v, want empty after success", b.failureRun)
	}
	if b.oscillationPeriod() != 0 {
		t.Errorf("oscillationPeriod() = %d after reset, want 0", b.oscillationPeriod())
	}
	if _, ok := b.failures["A"]; ok {
		t.Errorf("failures[A] still present after a successful call; want counter cleared")
	}
	if b.failures["B"] != 1 {
		t.Errorf("failures[B] = %d, want 1 (other tools' counters untouched)", b.failures["B"])
	}
}

// TestToolLoopBreakerRepetitionNudge is a table-driven suite over the merged
// repetition tracker (issue #578, from ActionLoopDetector): each case feeds a
// sequence of executed actions to observeAction on a fresh breaker and
// asserts on the resulting repetitionNudge() output. The tracker is
// non-blocking — observeAction never refuses an action.
func TestToolLoopBreakerRepetitionNudge(t *testing.T) {
	cases := []struct {
		name        string
		push        func(b *toolLoopBreaker)
		wantInNudge string // "" means expect an empty nudge
	}{
		{
			name: "no repetition",
			push: func(b *toolLoopBreaker) {
				for i, name := range []string{"navigate", "click", "fill", "extract", "snapshot"} {
					b.observeAction(name, map[string]any{"i": i})
				}
			},
			wantInNudge: "",
		},
		{
			name: "five same triggers 5-threshold",
			push: func(b *toolLoopBreaker) {
				for range 5 {
					b.observeAction("builtin__browser_click", map[string]any{"ref": "e1"})
				}
			},
			wantInNudge: "If this repetition is intentional",
		},
		{
			name: "eight same triggers 8-threshold",
			push: func(b *toolLoopBreaker) {
				for range 8 {
					b.observeAction("builtin__browser_click", map[string]any{"ref": "e1"})
				}
			},
			wantInNudge: "Reconsider — call browser_extract",
		},
		{
			name: "twelve same triggers STOP",
			push: func(b *toolLoopBreaker) {
				for range 12 {
					b.observeAction("builtin__browser_click", map[string]any{"ref": "e1"})
				}
			},
			wantInNudge: "STOP",
		},
		{
			name: "alternating unique actions — no nudge",
			push: func(b *toolLoopBreaker) {
				// Each push has a distinct args map ({"i": i}) so every hash
				// is unique — no action accumulates a repetition count.
				for i := range 30 {
					name := "action_a"
					if i%2 == 1 {
						name = "action_b"
					}
					b.observeAction(name, map[string]any{"i": i})
				}
			},
			wantInNudge: "",
		},
		{
			name: "key-order-normalized args hash identically",
			push: func(b *toolLoopBreaker) {
				// {a,b} and {b,a} must produce the same hash — 10 identical
				// hashes total, enough for the 8-threshold.
				for range 5 {
					b.observeAction("builtin__browser_fill", map[string]any{"a": 1, "b": 2})
				}
				for range 5 {
					b.observeAction("builtin__browser_fill", map[string]any{"b": 2, "a": 1})
				}
			},
			wantInNudge: "Reconsider — call browser_extract",
		},
		{
			name: "evicted repetition no longer nudges",
			push: func(b *toolLoopBreaker) {
				for range 12 {
					b.observeAction("builtin__browser_click", map[string]any{"ref": "e1"})
				}
				// 20 distinct actions fill the window and evict every click
				// hash: the repetition count drops below the stop threshold.
				for i := range 20 {
					b.observeAction("unique", map[string]any{"i": i})
				}
			},
			wantInNudge: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newToolLoopBreaker("tester")
			tc.push(b)
			got := b.repetitionNudge()
			if tc.wantInNudge == "" {
				if got != "" {
					t.Errorf("expected empty nudge, got %q", got)
				}
				return
			}
			if !strings.Contains(got, tc.wantInNudge) {
				t.Errorf("expected nudge containing %q, got %q", tc.wantInNudge, got)
			}
		})
	}
}

// TestToolLoopBreakerRepetitionDefaultCap verifies the rolling window defaults
// to repWindowCap entries — including on a zero-value breaker constructed
// without newToolLoopBreaker, where observeAction applies the defensive cap
// default instead of panicking — and that the STOP threshold still fires at
// the cap.
func TestToolLoopBreakerRepetitionDefaultCap(t *testing.T) {
	b := &toolLoopBreaker{} // zero value: repCap == 0
	for range 25 {
		b.observeAction("act", map[string]any{})
	}
	if len(b.repWindow) != repWindowCap {
		t.Errorf("zero-value breaker: expected window size %d after default, got %d", repWindowCap, len(b.repWindow))
	}
	if !strings.Contains(b.repetitionNudge(), "STOP") {
		t.Errorf("zero-value breaker: expected STOP nudge after 25 same-action pushes, got %q", b.repetitionNudge())
	}
}
