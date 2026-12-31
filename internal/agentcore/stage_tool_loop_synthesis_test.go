package agentcore

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/receipt"
)

// synthesisCall returns the tool call the fake model issues to drive one more
// iteration (cap) or to repeat a failed call (breaker via dedup).
func synthesisCall(id, name string) llm.ToolCall {
	return llm.ToolCall{ID: id, Function: llm.ToolCallFunction{Name: name, Arguments: map[string]any{}}}
}

// TestStageToolLoop_CapSynthesis pins issue #575: hitting maxToolIterations
// with an empty final answer triggers exactly one tool-less synthesis call
// and replies with the model's progress summary instead of the bare
// "I wasn't able to finish that this time." dead end.
func TestStageToolLoop_CapSynthesis(t *testing.T) {
	cases := []struct {
		name          string
		synthResponse *llm.Message // nil = synthesis call errors (no responses left)
		wantOutput    string
		forbidOutput  string
	}{
		{
			name:          "cap with empty answer synthesizes a progress summary",
			synthResponse: &llm.Message{Content: "Summary: the search found 3 results and the file was saved."},
			wantOutput:    "Summary: the search found 3 results and the file was saved.",
			forbidOutput:  userCapNote,
		},
		{
			name:          "synthesis error falls back to the cap note",
			synthResponse: nil,
			wantOutput:    userCapNote,
		},
		{
			name:          "empty synthesis text falls back to the cap note",
			synthResponse: &llm.Message{Content: "   "},
			wantOutput:    userCapNote,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			count := 0
			chatter := &mockChatter{
				responses: []llm.Message{
					// Iteration-0 follow-up: requests more calls the budget
					// will not run, with no text (the dead-end shape).
					{Content: "", ToolCalls: []llm.ToolCall{synthesisCall("call2", "builtin__next_step")}},
				},
				callCount: &count,
			}
			if tc.synthResponse != nil {
				chatter.responses = append(chatter.responses, *tc.synthResponse)
			}
			turn := &Turn{
				User:  &config.UserConfig{Name: "tester", Role: "child"},
				Tools: []Tool{{Name: "builtin__search_step", ReadOnly: true}},
			}
			turn.SetMeta("pending_tool_calls", []llm.ToolCall{synthesisCall("call1", "builtin__search_step")})
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "go"}})
			deps := ToolLoopDeps{
				MaxIterations: 1,
				ClientFactory: func(*Turn) llm.Chatter { return chatter },
				BuiltinHandler: func(context.Context, string, map[string]any) (string, error) {
					return "found 3 results", nil
				},
			}
			if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
				t.Fatal(err)
			}

			if count != 2 {
				t.Fatalf("ChatWithTools calls = %d, want 2 (iteration follow-up + one synthesis)", count)
			}
			if chatter.lastToolDefs != nil {
				t.Errorf("synthesis call offered %d tool defs, want 0 (tool-less)", len(chatter.lastToolDefs))
			}
			if last := chatter.lastMsgs[len(chatter.lastMsgs)-1]; !strings.Contains(last.Content, "tool budget") {
				t.Errorf("synthesis directive not appended to the final call (last msg %q)", last.Content)
			}
			if turn.Output != tc.wantOutput {
				t.Errorf("output = %q, want %q", turn.Output, tc.wantOutput)
			}
			if tc.forbidOutput != "" && strings.Contains(turn.Output, tc.forbidOutput) {
				t.Errorf("output %q must not contain %q", turn.Output, tc.forbidOutput)
			}
		})
	}
}

// TestStageToolLoop_BreakSynthesis pins issue #575 on the loop-breaker path:
// tool_loop_break with an empty final answer triggers the same single
// tool-less synthesis call instead of the bare break note.
func TestStageToolLoop_BreakSynthesis(t *testing.T) {
	cases := []struct {
		name          string
		synthResponse *llm.Message
		wantContains  string
		wantAbsent    string
	}{
		{
			name:          "break with empty answer synthesizes a progress summary",
			synthResponse: &llm.Message{Content: "Summary: the first lookup succeeded; the retry kept failing."},
			wantContains:  "Summary: the first lookup succeeded; the retry kept failing.",
			wantAbsent:    userBreakNote,
		},
		{
			name:          "empty synthesis text falls back to the break note",
			synthResponse: &llm.Message{Content: ""},
			wantContains:  userBreakNote,
			wantAbsent:    "Summary:",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			count := 0
			chatter := &mockChatter{
				responses: []llm.Message{
					// Identical repeat of the failed call: dedup escalates to
					// a breaker break.
					{Content: "", ToolCalls: []llm.ToolCall{synthesisCall("call1", "builtin__flaky")}},
					// The breaker's single corrective cycle closes with no text.
					{Content: ""},
				},
				callCount: &count,
			}
			if tc.synthResponse != nil {
				chatter.responses = append(chatter.responses, *tc.synthResponse)
			}
			turn := &Turn{
				User:  &config.UserConfig{Name: "tester", Role: "child"},
				Tools: []Tool{{Name: "builtin__flaky"}},
			}
			turn.SetMeta("pending_tool_calls", []llm.ToolCall{synthesisCall("call1", "builtin__flaky")})
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "go"}})
			deps := ToolLoopDeps{
				MaxIterations: 2,
				ClientFactory: func(*Turn) llm.Chatter { return chatter },
				BuiltinHandler: func(context.Context, string, map[string]any) (string, error) {
					return "", errors.New("upstream exploded")
				},
			}
			if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
				t.Fatal(err)
			}

			if count != 3 {
				t.Fatalf("ChatWithTools calls = %d, want 3 (repeat, corrective close, one synthesis)", count)
			}
			if chatter.lastToolDefs != nil {
				t.Errorf("synthesis call offered %d tool defs, want 0 (tool-less)", len(chatter.lastToolDefs))
			}
			if !strings.Contains(turn.Output, tc.wantContains) {
				t.Errorf("output = %q, want it to contain %q", turn.Output, tc.wantContains)
			}
			if tc.wantAbsent != "" && strings.Contains(turn.Output, tc.wantAbsent) {
				t.Errorf("output = %q, must not contain %q", turn.Output, tc.wantAbsent)
			}
		})
	}
}

// TestStageToolLoop_SynthesisProvenanceGate pins that the outbound provenance
// gate still runs on synthesized output: a summary asserting a result that no
// evidenced tool_ok this turn backs is flagged unverified.
func TestStageToolLoop_SynthesisProvenanceGate(t *testing.T) {
	count := 0
	chatter := &mockChatter{
		responses: []llm.Message{
			{Content: "", ToolCalls: []llm.ToolCall{synthesisCall("call2", "builtin__next_step")}},
			{Content: "Done! Everything is complete."},
		},
		callCount: &count,
	}
	turn := &Turn{
		User:  &config.UserConfig{Name: "tester", Role: "child"},
		Tools: []Tool{{Name: "builtin__search_step", ReadOnly: true}},
	}
	turn.SetMeta("pending_tool_calls", []llm.ToolCall{synthesisCall("call1", "builtin__search_step")})
	turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "go"}})
	deps := ToolLoopDeps{
		MaxIterations: 1,
		ClientFactory: func(*Turn) llm.Chatter { return chatter },
		BuiltinHandler: func(context.Context, string, map[string]any) (string, error) {
			return "", errors.New("upstream exploded")
		},
	}
	if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(turn.Output, receipt.UnverifiedResultNote) {
		t.Errorf("synthesized unverified claim not gated; output = %q", turn.Output)
	}
	if !strings.Contains(turn.Output, "Done! Everything is complete.") {
		t.Errorf("synthesized text lost; output = %q", turn.Output)
	}
}
