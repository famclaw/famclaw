package agentcore

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
)

// TestStageToolLoop_FalseCompletionNeutralization tests that when no tool succeeds
// but the LLM output claims success, the output is neutralized with a correction.
func TestStageToolLoop_FalseCompletionNeutralization(t *testing.T) {
	cases := []struct {
		name                  string
		setup                 func(deps *ToolLoopDeps, turn *Turn)
		wantOutputContains    string // substring that should be in the final output
		wantOutputNotContains string // substring that must NOT be in the final output
		wantOutputExact       string // if non-empty, the output must equal this exactly
		wantOutputNotEqual    string // if non-empty, the output must not equal this
	}{
		{
			name: "genuine tool success",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// Builtin handler that succeeds
				deps.BuiltinHandler = func(ctx context.Context, name string, args map[string]any) (string, error) {
					return "success", nil
				}
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__ok"}}
				// Simulate that the first LLM response (with tool call) has been received
				turn.Output = ""
				toolCalls := []llm.ToolCall{{
					ID:       "call1",
					Function: llm.ToolCallFunction{Name: "builtin__ok", Arguments: map[string]any{}},
				}}
				turn.SetMeta("pending_tool_calls", toolCalls)
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"}, // placeholder
				})
				// The mockChatter should return the final response when ChatWithTools is called
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "Task completed successfully!"},
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputExact: "Task completed successfully!",
		},
		{
			name: "genuine tool success in Spanish (not flagged)",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// Builtin handler that succeeds
				deps.BuiltinHandler = func(ctx context.Context, name string, args map[string]any) (string, error) {
					return "success", nil
				}
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__ok"}}
				// Simulate that the first LLM response (with tool call) has been received
				turn.Output = ""
				toolCalls := []llm.ToolCall{{
					ID:       "call1",
					Function: llm.ToolCallFunction{Name: "builtin__ok", Arguments: map[string]any{}},
				}}
				turn.SetMeta("pending_tool_calls", toolCalls)
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"}, // placeholder
				})
				// The mockChatter should return the final response when ChatWithTools is called
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "¡Completado con éxito!"},
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputExact: "¡Completado con éxito!",
		},
		{
			name: "hallucinated success with no tool call",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// Builtin handler that fails
				deps.BuiltinHandler = func(ctx context.Context, name string, args map[string]any) (string, error) {
					return "", errors.New("builtin failed")
				}
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__fail"}}
				// Simulate that the first LLM response (with tool call) has been received
				turn.Output = ""
				toolCalls := []llm.ToolCall{{
					ID:       "call1",
					Function: llm.ToolCallFunction{Name: "builtin__fail", Arguments: map[string]any{}},
				}}
				turn.SetMeta("pending_tool_calls", toolCalls)
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"}, // placeholder
				})
				// The mockChatter should return the final result when ChatWithTools is called
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "Done! I saved the file."},
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputNotEqual: "Done! I saved the file.",
			wantOutputContains: `"builtin__fail" reported a failure; some changes may still have occurred`,
		},
		{
			name: "read-only builtin failure carries no mutation warning",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// Simulates a rate-limited search backend: the tool is
				// declared ReadOnly in the turn registry, so its failure
				// must describe that declaration without asserting effects.
				// Builtin handler that fails
				deps.BuiltinHandler = func(ctx context.Context, name string, args map[string]any) (string, error) {
					return "", errors.New("search backend rate-limited")
				}
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__web_search", ReadOnly: true}}
				// Simulate that the first LLM response (with tool call) has been received
				turn.Output = ""
				toolCalls := []llm.ToolCall{{
					ID:       "call1",
					Function: llm.ToolCallFunction{Name: "builtin__web_search", Arguments: map[string]any{"query": "sample"}},
				}}
				turn.SetMeta("pending_tool_calls", toolCalls)
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"}, // placeholder
				})
				// The mockChatter should return the final response when ChatWithTools is called
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "Sorry, the search failed."},
						},
						callCount: &callCount,
					}
				}
			},
			// Read-only failure: the user gets the plain-English unverified
			// stance; the state-machine prose stays in the audit log.
			wantOutputContains:    "I couldn't verify that result",
			wantOutputNotContains: "changes may",
		},
		{
			name: "mutation builtin failure keeps the mutation warning",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// A tool with no ReadOnly declaration in the registry is
				// conservatively treated as potentially mutating.
				// Builtin handler that fails
				deps.BuiltinHandler = func(ctx context.Context, name string, args map[string]any) (string, error) {
					return "", errors.New("write failed")
				}
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__file_write"}}
				// Simulate that the first LLM response (with tool call) has been received
				turn.Output = ""
				toolCalls := []llm.ToolCall{{
					ID:       "call1",
					Function: llm.ToolCallFunction{Name: "builtin__file_write", Arguments: map[string]any{}},
				}}
				turn.SetMeta("pending_tool_calls", toolCalls)
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"}, // placeholder
				})
				// The mockChatter should return the final response when ChatWithTools is called
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "Done!"},
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputContains: `"builtin__file_write" reported a failure; some changes may still have occurred`,
		},
		{
			name: "purely conversational turn (no tool attempted)",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// No tool attempted, but output contains a success phrase
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__ok"}} // tool available but not used
				// No pending tool calls (so turn.ToolCalls will be empty)
				turn.SetMeta("pending_tool_calls", []llm.ToolCall{})
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"},
				})
				// The LLM response (without tool calls) is set as the initial turn.Output
				turn.Output = "I am doing well, thank you! All set."
				// We set up a mockChatter that should not be called (since no pending tool calls)
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "This should not be called"},
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputExact: "I am doing well, thank you! All set.", // must be unchanged
		},
		{
			name: "Spanish false success",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// Builtin handler that fails
				deps.BuiltinHandler = func(ctx context.Context, name string, args map[string]any) (string, error) {
					return "", errors.New("builtin failed")
				}
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__fail"}}
				// Simulate that the first LLM response (with tool call) has been received
				turn.Output = ""
				toolCalls := []llm.ToolCall{{
					ID:       "call1",
					Function: llm.ToolCallFunction{Name: "builtin__fail", Arguments: map[string]any{}},
				}}
				turn.SetMeta("pending_tool_calls", toolCalls)
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"}, // placeholder
				})
				// The mockChatter should return the final response when ChatWithTools is called
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "Listo, lo he guardado."}, // Spanish for "Ready, I've saved it."
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputNotEqual: "Listo, lo he guardado.",
			wantOutputContains: `"builtin__fail" reported a failure; some changes may still have occurred`,
		},
		{
			name: "German false success",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// Builtin handler that fails
				deps.BuiltinHandler = func(ctx context.Context, name string, args map[string]any) (string, error) {
					return "", errors.New("builtin failed")
				}
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__fail"}}
				// Simulate that the first LLM response (with tool call) has been received
				turn.Output = ""
				toolCalls := []llm.ToolCall{{
					ID:       "call1",
					Function: llm.ToolCallFunction{Name: "builtin__fail", Arguments: map[string]any{}},
				}}
				turn.SetMeta("pending_tool_calls", toolCalls)
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"}, // placeholder
				})
				// The mockChatter should return the final response when ChatWithTools is called
				var count int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "Fertig, gespeichert."}, // German for "Done, saved."
						},
						callCount: &count,
					}
				}
			},
			wantOutputNotEqual: "Fertig, gespeichert.",
			wantOutputContains: `"builtin__fail" reported a failure; some changes may still have occurred`,
		},
		{
			name: "Japanese false success",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// Builtin handler that fails
				deps.BuiltinHandler = func(ctx context.Context, name string, args map[string]any) (string, error) {
					return "", errors.New("builtin failed")
				}
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__fail"}}
				// Simulate that the first LLM response (with tool call) has been received
				turn.Output = ""
				toolCalls := []llm.ToolCall{{
					ID:       "call1",
					Function: llm.ToolCallFunction{Name: "builtin__fail", Arguments: map[string]any{}},
				}}
				turn.SetMeta("pending_tool_calls", toolCalls)
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"}, // placeholder
				})
				// The mockChatter should return the final result when ChatWithTools is called
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "完了しました。"}, // Japanese for "Completed."
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputNotEqual: "完了しました。",
			wantOutputContains: `"builtin__fail" reported a failure; some changes may still have occurred`,
		},
		{
			name: "English success without tool call (should not trigger)",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// No tool attempted, output says success but no tool calls
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__ok"}} // tool available but not used
				// No pending tool calls (so turn.ToolCalls will be empty)
				turn.SetMeta("pending_tool_calls", []llm.ToolCall{})
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"},
				})
				// The LLM response (without tool calls) is set as the initial turn.Output
				turn.Output = "Let me check..."
				// We set up a mockChatter that should not be called (since no pending tool calls)
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "This should not be called"},
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputExact: "Let me check...", // must be unchanged
		},
		{
			name: "Spanish success without tool call (should not trigger)",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// No tool attempted, output says success but no tool calls
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__ok"}} // tool available but not used
				// No pending tool calls (so turn.ToolCalls will be empty)
				turn.SetMeta("pending_tool_calls", []llm.ToolCall{})
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"},
				})
				// The LLM response (without tool calls) is set as the initial turn.Output
				turn.Output = "Déjame revisar..."
				// We set up a mockChatter that should not be called (since no pending tool calls)
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "This should not be called"},
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputExact: "Déjame revisar...", // must be unchanged
		},
		{
			name: "German success without tool call (should not trigger)",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// No tool attempted, output says success but no tool calls
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__ok"}} // tool available but not used
				// No pending tool calls (so turn.ToolCalls will be empty)
				turn.SetMeta("pending_tool_calls", []llm.ToolCall{})
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"},
				})
				// The LLM response (without tool calls) is set as the initial turn.Output
				turn.Output = "Lassen Sie mich überprüfen..."
				// We set up a mockChatter that should not be called (since no pending tool calls)
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "This should not be called"},
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputExact: "Lassen Sie mich überprüfen...", // must be unchanged
		},
		{
			name: "Japanese success without tool call (should not trigger)",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// No tool attempted, output says success but no tool calls
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__ok"}} // tool available but not used
				// No pending tool calls (so turn.ToolCalls will be empty)
				turn.SetMeta("pending_tool_calls", []llm.ToolCall{})
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"},
				})
				// The LLM response (without tool calls) is set as the initial turn.Output
				turn.Output = "確認してみます..."
				// We set up a mockChatter that should not be called (since no pending tool calls)
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "This should not be called"},
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputExact: "確認してみます...", // must be unchanged
		},
		{
			name: "model claims success after failed tools (note appended, language-independent)",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// Builtin handler that always fails
				deps.BuiltinHandler = func(ctx context.Context, name string, args map[string]any) (string, error) {
					return "", errors.New("builtin failed")
				}
				deps.MaxIterations = 2
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__fail"}}
				turn.Output = "Let me check..."
				toolCalls := []llm.ToolCall{{
					ID:       "call1",
					Function: llm.ToolCallFunction{Name: "builtin__fail", Arguments: map[string]any{}},
				}}
				turn.SetMeta("pending_tool_calls", toolCalls)
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"},
				})
				// First LLM response re-emits a tool call; second response is
				// the model's final answer claiming success. The note fires
				// because the model STOPPED (structural signal), not because of
				// the success phrase — language-agnostic by construction.
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{
								Content: "Let me check...",
								ToolCalls: []llm.ToolCall{{
									ID:       "call2",
									Function: llm.ToolCallFunction{Name: "builtin__fail", Arguments: map[string]any{}},
								}},
							},
							{Content: "Done — all taken care of!"},
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputNotEqual: "Done — all taken care of!",
			wantOutputContains: `"builtin__fail" reported a failure; some changes may still have occurred`,
		},
		{
			name: "model already mentions failure — note still prepended (no silent skip)",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				deps.BuiltinHandler = func(ctx context.Context, name string, args map[string]any) (string, error) {
					return "", errors.New("builtin failed")
				}
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__fail"}}
				turn.Output = ""
				toolCalls := []llm.ToolCall{{
					ID:       "call1",
					Function: llm.ToolCallFunction{Name: "builtin__fail", Arguments: map[string]any{}},
				}}
				turn.SetMeta("pending_tool_calls", toolCalls)
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"},
				})
				// The model's final answer already says it failed — but per
				// the deliberate bias, the note is still prepended. No
				// string-matching guard to silently suppress it.
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{Content: "Sorry, all my tools failed to run."},
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputNotEqual: "Sorry, all my tools failed to run.",
			wantOutputContains: `"builtin__fail" reported a failure; some changes may still have occurred`,
		},
		{
			name: "cap exhausted: model never stops, notes lead and last text is preserved (language-independent)",
			setup: func(deps *ToolLoopDeps, turn *Turn) {
				// Builtin handler that always fails
				deps.BuiltinHandler = func(ctx context.Context, name string, args map[string]any) (string, error) {
					return "", errors.New("builtin failed")
				}
				deps.MaxIterations = 1
				turn.User = &config.UserConfig{Name: "tester", Role: "child"}
				turn.Tools = []Tool{{Name: "builtin__fail"}}
				turn.Output = "Let me check..."
				toolCalls := []llm.ToolCall{{
					ID:       "call1",
					Function: llm.ToolCallFunction{Name: "builtin__fail", Arguments: map[string]any{}},
				}}
				turn.SetMeta("pending_tool_calls", toolCalls)
				turn.SetMeta("llm_messages", []llm.Message{
					{Role: "user", Content: "hello"},
				})
				// Mock returns the SAME response with tool calls every time
				// the model is called — it never produces a final answer. With
				// MaxIterations=1 the loop exits by exhausting the cap.
				// The cap must not hide an observed failure, and must not
				// discard the model's last intermediate text: it is preserved,
				// with the failure and cap notes preceding it.
				var callCount int
				deps.ClientFactory = func(*Turn) llm.Chatter {
					return &mockChatter{
						responses: []llm.Message{
							{
								Content: "Let me check...",
								ToolCalls: []llm.ToolCall{{
									ID:       "call2",
									Function: llm.ToolCallFunction{Name: "builtin__fail", Arguments: map[string]any{}},
								}},
							},
						},
						callCount: &callCount,
					}
				}
			},
			wantOutputExact: "\"builtin__fail\" reported a failure; some changes may still have occurred. Verify before trying again. I wasn't able to finish that this time.\n\nLet me check...",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := ToolLoopDeps{
				MaxIterations: 1,
			}
			turn := &Turn{}
			tc.setup(&deps, turn) // Fixed: pass deps as pointer

			stage := NewStageToolLoop(deps)

			if err := stage(context.Background(), turn); err != nil {
				t.Fatalf("stage tool loop error: %v", err)
			}

			if tc.wantOutputExact != "" {
				if turn.Output != tc.wantOutputExact {
					t.Errorf("output = %q, want exact %q", turn.Output, tc.wantOutputExact)
				}
			} else {
				if tc.wantOutputContains != "" {
					if !strings.Contains(turn.Output, tc.wantOutputContains) {
						t.Errorf("output does not contain %q: %q", tc.wantOutputContains, turn.Output)
					}
					// The failure note must lead the response, not trail it.
					if !strings.HasPrefix(turn.Output, tc.wantOutputContains) {
						t.Errorf("output should start with failure note %q, got %q", tc.wantOutputContains, turn.Output)
					}
				}
				if tc.wantOutputNotEqual != "" {
					if turn.Output == tc.wantOutputNotEqual {
						t.Errorf("output should not be equal to %q, but got %q", tc.wantOutputNotEqual, turn.Output)
					}
				}
				if tc.wantOutputNotContains != "" {
					if strings.Contains(turn.Output, tc.wantOutputNotContains) {
						t.Errorf("output should not contain %q, but got %q", tc.wantOutputNotContains, turn.Output)
					}
				}
			}
		})
	}
}

// mockChatter is a simple llm.Chatter that returns a sequence of responses.
// lastMsgs captures the message list of the most recent ChatWithTools call so
// tests can assert on what the tool loop handed the model.
type mockChatter struct {
	responses []llm.Message
	callCount *int
	lastMsgs  []llm.Message
	// lastToolDefs captures the tool definitions of the most recent
	// ChatWithTools call, so tests can assert a call was tool-less (nil).
	lastToolDefs []llm.ToolDef
}

func (m *mockChatter) Chat(ctx context.Context, messages []llm.Message, temp float64, maxTokens int, onToken func(string)) (string, error) {
	if m.callCount != nil {
		(*m.callCount)++
	}
	if len(m.responses) == 0 {
		return "", errors.New("no more responses")
	}
	resp := m.responses[0]
	m.responses = m.responses[1:]
	return resp.Content, nil
}

func (m *mockChatter) ChatMessage(ctx context.Context, messages []llm.Message, temp float64, maxTokens int) (*llm.Message, error) {
	if m.callCount != nil {
		(*m.callCount)++
	}
	if len(m.responses) == 0 {
		return nil, errors.New("no more responses")
	}
	resp := m.responses[0]
	m.responses = m.responses[1:]
	return &resp, nil
}

func (m *mockChatter) ChatWithTools(ctx context.Context, msgs []llm.Message, temperature float64, maxTokens int, toolDefs []llm.ToolDef) (*llm.Message, error) {
	if m.callCount != nil {
		(*m.callCount)++
	}
	m.lastMsgs = msgs
	m.lastToolDefs = toolDefs
	if len(m.responses) == 0 {
		return nil, errors.New("no more responses")
	}
	resp := m.responses[0]
	m.responses = m.responses[1:]
	return &resp, nil
}

func (m *mockChatter) ChatSync(ctx context.Context, messages []llm.Message, temp float64, maxTokens int) (string, error) {
	if m.callCount != nil {
		(*m.callCount)++
	}
	if len(m.responses) == 0 {
		return "", errors.New("no more responses")
	}
	resp := m.responses[0]
	m.responses = m.responses[1:]
	return resp.Content, nil
}

func (m *mockChatter) Ping(context.Context) error { return nil }

// TestShouldPrependFailureNote verifies the language-agnostic structural
// discriminator that backs false-completion detection (#242). The function
// never inspects the model's output text - it only looks at whether the
// model stopped and whether every tool failed - so the same inputs
// produce the same decision in every language. We enumerate a spread of
// scripts to make that contract explicit and to guard against any future
// regression toward phrase matching.
func TestShouldPrependFailureNote(t *testing.T) {
	failed := func(name string) ToolResult {
		return ToolResult{ToolName: name, Error: errors.New("boom")}
	}
	succeeded := func(name string) ToolResult {
		return ToolResult{ToolName: name, Output: "ok"}
	}

	cases := []struct {
		name         string
		toolCalls    []ToolResult
		modelStopped bool
		want         bool
	}{
		// False completions: all tools failed, model stopped. The decision
		// is identical across scripts - no phrase list, no language gate.
		{name: "English claim, all failed, stopped", toolCalls: []ToolResult{failed("web_fetch")}, modelStopped: true, want: true},
		{name: "Spanish claim, all failed, stopped", toolCalls: []ToolResult{failed("web_fetch")}, modelStopped: true, want: true},
		{name: "German claim, all failed, stopped", toolCalls: []ToolResult{failed("web_fetch")}, modelStopped: true, want: true},
		{name: "Japanese claim, all failed, stopped", toolCalls: []ToolResult{failed("web_fetch")}, modelStopped: true, want: true},
		{name: "Chinese claim, all failed, stopped", toolCalls: []ToolResult{failed("web_fetch")}, modelStopped: true, want: true},
		{name: "Arabic claim, all failed, stopped", toolCalls: []ToolResult{failed("web_fetch")}, modelStopped: true, want: true},
		{name: "French claim, all failed, stopped", toolCalls: []ToolResult{failed("web_fetch")}, modelStopped: true, want: true},
		{name: "Russian claim, all failed, stopped", toolCalls: []ToolResult{failed("web_fetch")}, modelStopped: true, want: true},
		{name: "Korean claim, all failed, stopped", toolCalls: []ToolResult{failed("web_fetch")}, modelStopped: true, want: true},

		// Genuine completions: at least one tool succeeded, never flagged.
		{name: "English genuine, one tool ok, stopped", toolCalls: []ToolResult{failed("web_fetch"), succeeded("file_write")}, modelStopped: true, want: false},
		{name: "Spanish genuine, one tool ok, stopped", toolCalls: []ToolResult{failed("busqueda"), succeeded("escritura")}, modelStopped: true, want: false},
		{name: "Japanese genuine, one tool ok, stopped", toolCalls: []ToolResult{failed("kensaku"), succeeded("kijutsu")}, modelStopped: true, want: false},

		// No tools attempted - conversational, never flagged.
		{name: "no tools attempted, stopped", toolCalls: nil, modelStopped: true, want: false},

		// Cap exhausted: model never stopped, never flagged.
		{name: "all failed, cap exhausted (not stopped)", toolCalls: []ToolResult{failed("web_fetch")}, modelStopped: false, want: false},
		{name: "no tools, cap exhausted (not stopped)", toolCalls: nil, modelStopped: false, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldPrependFailureNote(tc.toolCalls, tc.modelStopped); got != tc.want {
				t.Errorf("shouldPrependFailureNote(_, %v) = %v, want %v", tc.modelStopped, got, tc.want)
			}
		})
	}
}

func TestOutcomeCapDisclosurePrecedesIntermediateText(t *testing.T) {
	const capNote = `I wasn't able to finish that this time.`
	const warning = `"builtin__operation" reported a failure; some changes may still have occurred. Verify before trying again.`
	for _, tc := range []struct {
		name, text string
		fail       bool
	}{
		{"failure success claim", "Everything is complete.", true},
		{"failure non-English", "Tout est terminé.", true},
		{"success non-English", "Tout est terminé.", false},
		{"success empty text", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call := llm.ToolCall{ID: "one", Function: llm.ToolCallFunction{Name: "builtin__operation", Arguments: map[string]any{}}}
			count, calls := 0, 0
			chatter := &mockChatter{responses: []llm.Message{{Content: tc.text, ToolCalls: []llm.ToolCall{call}}}, callCount: &count}
			turn := &Turn{User: &config.UserConfig{Name: "tester", Role: "child"}, Tools: []Tool{{Name: "builtin__operation"}}}
			turn.SetMeta("pending_tool_calls", []llm.ToolCall{call})
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "go"}})
			deps := ToolLoopDeps{MaxIterations: 1, ClientFactory: func(*Turn) llm.Chatter { return chatter }, BuiltinHandler: func(context.Context, string, map[string]any) (string, error) {
				calls++
				if tc.fail {
					return "", errors.New("failed")
				}
				return "ok", nil
			}}
			if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Fatalf("handler calls=%d, want 1", calls)
			}
			want := capNote
			if tc.fail {
				want = warning + " " + want
			}
			if tc.text != "" {
				want += "\n\n" + tc.text
			}
			if turn.Output != want {
				t.Errorf("output = %q, want %q", turn.Output, want)
			}
		})
	}
}
