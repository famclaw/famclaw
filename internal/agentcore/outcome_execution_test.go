package agentcore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/policy"
	"github.com/famclaw/famclaw/internal/receipt"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpgoserver "github.com/mark3labs/mcp-go/server"
	"io/fs"
	"log"
	"strings"
	"testing"
	"time"
)

func TestLaterQualifiedApprovalRequiresOrderedValidDecision(t *testing.T) {
	now := time.Now()
	legacy := map[string]any{"status": "denied", "decided_by": "parent", "decision_sequence": int64(4)}
	valid := map[string]any{"status": "approved", "decided_by": "parent-link", "decision_sequence": int64(5), "expires_at": now.Add(time.Hour)}
	tests := []struct {
		name   string
		change func(map[string]any, map[string]any)
		want   bool
	}{
		{"later", func(_, _ map[string]any) {}, true},
		{"reverse", func(l, q map[string]any) { l["decision_sequence"] = int64(6) }, false},
		{"tie", func(l, q map[string]any) { q["decision_sequence"] = int64(4) }, false},
		{"historical denial and new grant", func(l, q map[string]any) { l["decision_sequence"] = int64(0) }, true},
		{"two historical decisions", func(l, q map[string]any) { l["decision_sequence"] = int64(0); q["decision_sequence"] = int64(0) }, false},
		{"negative legacy", func(l, q map[string]any) { l["decision_sequence"] = int64(-1) }, false},
		{"pending", func(l, q map[string]any) { q["status"] = "pending" }, false},
		{"denied", func(l, q map[string]any) { q["status"] = "denied" }, false},
		{"expired", func(l, q map[string]any) { q["expires_at"] = now }, false},
		{"missing expiry", func(l, q map[string]any) { delete(q, "expires_at") }, false},
		{"malformed sequence", func(l, q map[string]any) { q["decision_sequence"] = "5" }, false},
		{"missing decision actor", func(l, q map[string]any) { q["decided_by"] = "" }, false},
		{"missing legacy actor", func(l, q map[string]any) { delete(l, "decided_by") }, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := map[string]any{}
			q := map[string]any{}
			for k, v := range legacy {
				l[k] = v
			}
			for k, v := range valid {
				q[k] = v
			}
			tt.change(l, q)
			if got := laterQualifiedApproval(q, l, now); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuiltinFailureClassificationInToolLoop(t *testing.T) {
	for _, tc := range []struct {
		name, class string
		cause       error
		readOnly    bool
	}{
		{"timeout", "Error class: timeout.", context.DeadlineExceeded, false},
		{"cancelled", "Error class: cancelled.", context.Canceled, true},
		{"not_found", "Error class: not found.", fs.ErrNotExist, false},
		{"permission", "Error class: permission denied.", fs.ErrPermission, true},
		{"unknown", "", errors.New("other"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const secret = "fake-private-host-or-path"
			cause := fmt.Errorf("%s: %w", secret, tc.cause)
			chatter := &bareNameMockChatter{responses: []llm.Message{{Content: "done"}}}
			calls := 0
			turn := &Turn{User: &config.UserConfig{Name: "tester"}, Tools: []Tool{{Name: "builtin__operation", ReadOnly: tc.readOnly}}}
			turn.SetMeta("pending_tool_calls", []llm.ToolCall{
				{ID: "one", Function: llm.ToolCallFunction{Name: "builtin__operation", Arguments: map[string]any{"x": "same"}}},
				{ID: "two", Function: llm.ToolCallFunction{Name: "builtin__operation", Arguments: map[string]any{"x": "same"}}},
			})
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "go"}})
			stage := NewStageToolLoop(ToolLoopDeps{MaxIterations: 1, ClientFactory: func(*Turn) llm.Chatter { return chatter },
				BuiltinHandler: func(context.Context, string, map[string]any) (string, error) { calls++; return secret, cause }})
			if err := stage(context.Background(), turn); err != nil {
				t.Fatal(err)
			}
			if calls != 1 || len(turn.ToolCalls) != 2 || !errors.Is(turn.ToolCalls[1].Error, ErrToolAlreadyFailed) {
				t.Fatalf("retry/dispatch: calls=%d results=%+v", calls, turn.ToolCalls)
			}
			first := turn.ToolCalls[0]
			if first.Disposition != DispositionAttempted || first.Outcome != OutcomeFailure || !errors.Is(first.Error, tc.cause) {
				t.Fatalf("outcome = %+v", first)
			}
			if strings.Contains(first.Output, secret) || (tc.class != "" && !strings.Contains(first.Output, tc.class)) {
				t.Errorf("unsafe or missing class: %q", first.Output)
			}
			if tc.class == "" && first.Output != ToolErrorDisplayChangesMayHaveOccurred {
				t.Errorf("unknown class = %q", first.Output)
			}
			if !tc.readOnly && !strings.Contains(first.Output, "some changes may still have occurred") {
				t.Errorf("write uncertainty lost: %q", first.Output)
			}
			if tc.readOnly && !strings.Contains(first.Output, "effects are not verified") {
				t.Errorf("read-only caveat lost: %q", first.Output)
			}
			var sawClass bool
			for _, msg := range chatter.messages {
				if strings.Contains(msg.Content, secret) {
					t.Fatal("private detail leaked to model")
				}
				if tc.class != "" && strings.Contains(msg.Content, tc.class) {
					sawClass = true
				}
			}
			if tc.class != "" && !sawClass {
				t.Fatal("classified tool result did not reach model")
			}
		})
	}
}

func TestBuiltinSearchSafeMarkerPrecedesErrorClass(t *testing.T) {
	chatter := &bareNameMockChatter{responses: []llm.Message{{Content: "done"}}}
	turn := &Turn{User: &config.UserConfig{Name: "tester"}, Tools: []Tool{{Name: "builtin__web_search", ReadOnly: true}}}
	turn.SetMeta("pending_tool_calls", []llm.ToolCall{{ID: "one", Function: llm.ToolCallFunction{Name: "builtin__web_search"}}})
	turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "go"}})
	stage := NewStageToolLoop(ToolLoopDeps{MaxIterations: 1, ClientFactory: func(*Turn) llm.Chatter { return chatter }, BuiltinHandler: func(context.Context, string, map[string]any) (string, error) {
		return WebSearchMarkerRateLimited, context.DeadlineExceeded
	}})
	if err := stage(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Output != WebSearchMarkerRateLimited {
		t.Fatalf("search marker changed: %+v", turn.ToolCalls)
	}
}

func TestOutcomeBuiltinSinks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure bool
		rebuild bool
	}{
		{"failure_legacy", true, false}, {"failure_rebuilt", true, true}, {"success", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// "fake-*" fixture: synthetic test marker, not a live secret. The
			// check-private-details guard (CREDENTIAL shape) only exempts the
			// documented placeholder conventions (fake-*/test-*/changeme/...),
			// so keep this value inside that allowlist.
			const secret = "fake-private-marker"
			var logs bytes.Buffer
			old := log.Writer()
			log.SetOutput(&logs)
			defer log.SetOutput(old)
			chatter := &leakChatter{}
			turn := &Turn{User: &config.UserConfig{Name: "tester", Role: "child"}, Tools: []Tool{{Name: "builtin__operation"}}}
			turn.SetMeta("pending_tool_calls", []llm.ToolCall{{ID: "test-id", Function: llm.ToolCallFunction{Name: "builtin__operation", Arguments: map[string]any{"token": secret}}}})
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "go"}})
			deps := ToolLoopDeps{RebuildHistory: tc.rebuild, MaxIterations: 1, ClientFactory: func(*Turn) llm.Chatter { return chatter }, BuiltinHandler: func(context.Context, string, map[string]any) (string, error) {
				if tc.failure {
					return "", errors.New(secret)
				}
				return "safe-success", nil
			}}
			if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
				t.Fatal(err)
			}
			if len(turn.ToolCalls) != 1 {
				t.Fatal("missing result")
			}
			if tc.failure {
				if turn.ToolCalls[0].Error == nil {
					t.Error("failure recorded as success")
				}
				if strings.Contains(logs.String(), secret) {
					t.Error("private cause leaked to logs")
				}
				for _, call := range chatter.calls {
					for _, msg := range call.msgs {
						if strings.Contains(msg.Content, secret) {
							t.Error("private cause leaked to model")
						}
					}
				}
			} else if turn.ToolCalls[0].Error != nil || turn.ToolCalls[0].Output != "safe-success" {
				t.Error("success not preserved")
			}
		})
	}
}

func TestOutcomeCapPendingCalls(t *testing.T) {
	for _, tc := range []struct {
		name string
		cap  bool
	}{{"cap", true}, {"stopped", false}} {
		t.Run(tc.name, func(t *testing.T) {
			call := llm.ToolCall{ID: "one", Function: llm.ToolCallFunction{Name: "builtin__operation", Arguments: map[string]any{}}}
			reply := llm.Message{Content: "Everything is complete."}
			if tc.cap {
				reply.ToolCalls = []llm.ToolCall{call}
			}
			count := 0
			execs := 0
			chatter := &mockChatter{responses: []llm.Message{reply}, callCount: &count}
			turn := &Turn{User: &config.UserConfig{Name: "tester", Role: "child"}, Tools: []Tool{{Name: "builtin__operation"}}}
			turn.SetMeta("pending_tool_calls", []llm.ToolCall{call})
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "go"}})
			deps := ToolLoopDeps{MaxIterations: 1, ClientFactory: func(*Turn) llm.Chatter { return chatter }, BuiltinHandler: func(context.Context, string, map[string]any) (string, error) { execs++; return "ok", nil }}
			if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
				t.Fatal(err)
			}
			if execs != 1 {
				t.Fatalf("got %d executions; want 1", execs)
			}
			if tc.cap && !strings.Contains(strings.ToLower(turn.Output), "wasn't able to finish") {
				t.Error("cap response failed to disclose unexecuted request")
			}
			if tc.cap && !strings.Contains(strings.ToLower(turn.Output), "everything is complete.") {
				t.Errorf("cap hit must preserve the model's last response text, got %q", turn.Output)
			}
			if !tc.cap && turn.Output != "Everything is complete." {
				t.Error("stopped success changed")
			}
		})
	}
}

func TestOutcomeDispositionFinalAnswer(t *testing.T) {
	for _, tc := range []struct {
		name, action, want string
		called             bool
	}{{"denied", "block", "denied", false}, {"pending", "request_approval", "pending", false}, {"success", "allow", "", true}} {
		t.Run(tc.name, func(t *testing.T) {
			eval := &approvalToolEval{decisions: map[string]policy.ToolDecision{"file_write": {Action: tc.action, Allow: tc.called}}}
			deps, called := makeApprovalDeps(t, eval, &fakeApprovalStore{})
			turn := makeApprovalTurn("child", "child", "file_write")
			if err := NewStageToolLoop(*deps)(context.Background(), turn); err != nil {
				t.Fatal(err)
			}
			if *called != tc.called {
				t.Error("wrong execution disposition")
			}
			if tc.want != "" {
				// Issue #578: the not-run status banner no longer prefixes the
				// reply; the fail-closed provenance note leads instead, and the
				// per-call disposition stays in the tool-role message and the
				// audit log.
				if !strings.Contains(turn.Output, receipt.UnverifiedResultNote) {
					t.Errorf("final answer omitted the unverified disclosure for a %s call", tc.want)
				}
			}
			if tc.want != "" && strings.Contains(strings.ToLower(turn.Output), "tool reported a failure") {
				t.Error("not-run call claimed as execution failure")
			}
			if tc.called && turn.Output != "done" {
				t.Error("success answer changed")
			}
		})
	}
}

func TestOutcomeMixedResults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failed bool
	}{{"mixed", true}, {"success", false}} {
		t.Run(tc.name, func(t *testing.T) {
			calls := []llm.ToolCall{
				{ID: "one", Function: llm.ToolCallFunction{Name: "builtin__operation", Arguments: map[string]any{"index": "one"}}},
				{ID: "two", Function: llm.ToolCallFunction{Name: "builtin__operation", Arguments: map[string]any{"index": "two"}}},
			}
			turn := &Turn{User: &config.UserConfig{Name: "tester", Role: "child"}, Tools: []Tool{{Name: "builtin__operation"}}}
			turn.SetMeta("pending_tool_calls", calls)
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "go"}})
			count := 0
			deps := ToolLoopDeps{MaxIterations: 1, ClientFactory: func(*Turn) llm.Chatter {
				return &mockChatter{responses: []llm.Message{{Content: "Everything completed."}}, callCount: &count}
			}, BuiltinHandler: func(_ context.Context, _ string, args map[string]any) (string, error) {
				if tc.failed && args["index"] == "two" {
					return "", errors.New("partial operation")
				}
				return "ok", nil
			}}
			if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
				t.Fatal(err)
			}
			if len(turn.ToolCalls) != 2 {
				t.Fatal("expected two tool calls")
			}
			if tc.failed {
				// Issue #578: the verified success grounds the turn, so the
				// model's answer flows through without a prefixed banner; the
				// failed call's detail stays in its tool-role result and the
				// audit log.
				if turn.Output != "Everything completed." {
					t.Errorf("mixed execution output = %q, want the model's answer unchanged", turn.Output)
				}
				if turn.ToolCalls[1].Outcome != OutcomeFailure || turn.ToolCalls[1].Error == nil {
					t.Errorf("failed call not recorded as failed: %+v", turn.ToolCalls[1])
				}
			} else if turn.Output != "Everything completed." {
				t.Error("success response changed")
			}
		})
	}
}

func TestOutcomePartialEffects(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail bool
	}{{"partial", true}, {"success", false}} {
		t.Run(tc.name, func(t *testing.T) {
			effects := 0
			turn := &Turn{User: &config.UserConfig{Name: "tester", Role: "child"}, Tools: []Tool{{Name: "builtin__write"}}}
			turn.SetMeta("pending_tool_calls", []llm.ToolCall{{ID: "call1", Function: llm.ToolCallFunction{Name: "builtin__write", Arguments: map[string]any{}}}})
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "write"}})
			count := 0
			deps := ToolLoopDeps{MaxIterations: 1, ClientFactory: func(*Turn) llm.Chatter {
				return &mockChatter{responses: []llm.Message{{Content: "Done."}}, callCount: &count}
			}, BuiltinHandler: func(context.Context, string, map[string]any) (string, error) {
				effects++
				if tc.fail {
					return "", errors.New("partial failure")
				}
				return "ok", nil
			}}
			if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
				t.Fatal(err)
			}
			if effects != 1 {
				t.Fatalf("effects=%d; want 1", effects)
			}
			if tc.fail && strings.Contains(turn.Output, "No action was completed") {
				t.Error("partial effect incorrectly described as no action completed")
			}
			if !tc.fail && turn.Output != "Done." {
				t.Errorf("success output = %q", turn.Output)
			}
		})
	}
}

func TestReadOnlyOutcomeDoesNotAssertUnverifiedEffects(t *testing.T) {
	registry := []Tool{{Name: "write"}, {Name: "lookup", ReadOnly: true}}
	for _, tc := range []struct {
		name  string
		calls []ToolResult
		want  []string
	}{
		{
			name: "successful mutation and uncertain lookup",
			calls: []ToolResult{
				{ToolName: "write", Disposition: DispositionAttempted, Outcome: OutcomeSuccess},
				{ToolName: "lookup", Disposition: DispositionAttempted, Outcome: OutcomeUnknown},
			},
			want: []string{"succeeded", "marked read-only", "uncertain"},
		},
		{
			name: "both mutations and lookup fail",
			calls: []ToolResult{
				{ToolName: "write", Disposition: DispositionAttempted, Outcome: OutcomeFailure},
				{ToolName: "lookup", Disposition: DispositionAttempted, Outcome: OutcomeFailure},
			},
			want: []string{"changes may", "marked read-only", "failure"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user, internal := classifyOutcomeNotes(tc.calls, buildReadOnlyIndex(registry))
			got := strings.ToLower(user + " " + internal)
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("notes %q lack %q", got, want)
				}
			}
			if strings.Contains(strings.ToLower(user), "no changes") {
				t.Errorf("user warning asserts unverified absence of changes: %q", user)
			}
			if strings.Contains(strings.ToLower(user), "marked read-only") {
				t.Errorf("read-only jargon leaked to user warning: %q", user)
			}
		})
	}
}

// TestOutcomeWarning_BothFailureCategories is the regression test for the
// co-occurring attempted-category gap: a turn containing both a mutating
// tool failure and a read-only tool failure must mention BOTH categories
// (previously the else-if chain emitted only the mutation note and silently
// dropped the read-only one), with the more important mutation note first.
func TestOutcomeWarning_BothFailureCategories(t *testing.T) {
	registry := []Tool{
		{Name: "builtin__web_search", ReadOnly: true},
		{Name: "builtin__file_write"},
	}
	calls := []ToolResult{
		{ToolName: "builtin__web_search", Disposition: DispositionAttempted, Outcome: OutcomeFailure},
		{ToolName: "builtin__file_write", Disposition: DispositionAttempted, Outcome: OutcomeFailure},
	}
	// The mutation note reaches the user; the read-only diagnostic is logged
	// internally but must never appear in the user-facing warning.
	user := strings.ToLower(outcomeWarning(calls, registry))
	if !strings.Contains(user, "some changes may still have occurred") {
		t.Errorf("user warning must contain the mutation note, got: %q", user)
	}
	if strings.Contains(user, "marked read-only") {
		t.Errorf("read-only jargon leaked to user warning: %q", user)
	}
	internal := strings.ToLower(outcomeInternalNotes(calls, buildReadOnlyIndex(registry)))
	if !strings.Contains(internal, "marked read-only") {
		t.Errorf("internal notes must retain the read-only diagnostic, got: %q", internal)
	}
	// Same assertion with a co-occurring success in the turn: both notes are
	// re-worded for the success case, so check the success-qualified forms.
	calls = append([]ToolResult{{ToolName: "builtin__web_fetch", Disposition: DispositionAttempted, Outcome: OutcomeSuccess}}, calls...)
	user = strings.ToLower(outcomeWarning(calls, registry))
	if !strings.Contains(user, "reported a failure; some changes may have occurred") {
		t.Errorf("with a success present the user warning must still contain the mutation note, got: %q", user)
	}
	internal = strings.ToLower(outcomeInternalNotes(calls, buildReadOnlyIndex(registry)))
	if !strings.Contains(internal, "(marked read-only) reported a failure") {
		t.Errorf("with a success present the internal notes must retain the read-only diagnostic, got: %q", internal)
	}
}

func TestOutcomeWarningStates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		calls  []ToolResult
		tools  []Tool
		want   []string
		absent []string
	}{
		{"all success", []ToolResult{{Disposition: DispositionAttempted, Outcome: OutcomeSuccess}}, nil, nil, []string{"fail", "uncertain"}},
		{"success and failure", []ToolResult{{Disposition: DispositionAttempted, Outcome: OutcomeSuccess}, {Disposition: DispositionAttempted, Outcome: OutcomeFailure}}, nil, []string{"succeeded", "failure"}, nil},
		{"failure and unknown", []ToolResult{{Disposition: DispositionAttempted, Outcome: OutcomeFailure}, {Disposition: DispositionAttempted, Outcome: OutcomeUnknown}}, nil, []string{"failure", "uncertain"}, nil},
		{"all three", []ToolResult{{Disposition: DispositionAttempted, Outcome: OutcomeSuccess}, {Disposition: DispositionAttempted, Outcome: OutcomeFailure}, {Disposition: DispositionAttempted, Outcome: OutcomeUnknown}}, nil, []string{"succeeded", "failure", "uncertain"}, nil},
		{"policy and dedup", []ToolResult{{Disposition: DispositionDenied}, {Disposition: DispositionPending}, {Disposition: DispositionSkipped}}, nil, []string{"denied", "pending", "skipped"}, []string{"failure", "succeeded"}},
		// Read-only scoping: a rate-limited web_search (or any tool declared
		// ReadOnly in the registry) must not emit the "changes may have
		// occurred" mutation warning.
		{
			"read-only failure",
			[]ToolResult{{ToolName: "builtin__web_search", Disposition: DispositionAttempted, Outcome: OutcomeFailure}},
			[]Tool{{Name: "builtin__web_search", ReadOnly: true}},
			[]string{"failure", "marked read-only"},
			[]string{"changes may"},
		},
		{
			"read-only failure via bare name",
			[]ToolResult{{ToolName: "web_search", Disposition: DispositionAttempted, Outcome: OutcomeFailure}},
			[]Tool{{Name: "builtin__web_search", ReadOnly: true}},
			[]string{"failure", "marked read-only"},
			[]string{"changes may"},
		},
		{
			"unmarked failure stays conservative",
			[]ToolResult{{ToolName: "builtin__web_search", Disposition: DispositionAttempted, Outcome: OutcomeFailure}},
			[]Tool{{Name: "builtin__web_search"}},
			[]string{"failure", "changes may still have occurred"},
			[]string{"no changes were made"},
		},
		{
			"mutation failure still warns",
			[]ToolResult{{ToolName: "builtin__file_write", Disposition: DispositionAttempted, Outcome: OutcomeFailure}},
			[]Tool{{Name: "builtin__file_write"}},
			[]string{"failure", "changes may still have occurred"},
			[]string{"no changes were made"},
		},
		{
			"mixed read-only and mutation failure",
			[]ToolResult{
				{ToolName: "builtin__web_search", Disposition: DispositionAttempted, Outcome: OutcomeFailure},
				{ToolName: "builtin__file_write", Disposition: DispositionAttempted, Outcome: OutcomeFailure},
			},
			[]Tool{{Name: "builtin__web_search", ReadOnly: true}, {Name: "builtin__file_write"}},
			[]string{"failure", "changes may still have occurred", "marked read-only"},
			nil,
		},
		{
			"mixed mutation and read-only unknown",
			[]ToolResult{
				{ToolName: "builtin__file_write", Disposition: DispositionAttempted, Outcome: OutcomeUnknown},
				{ToolName: "builtin__web_search", Disposition: DispositionAttempted, Outcome: OutcomeUnknown},
			},
			[]Tool{{Name: "builtin__web_search", ReadOnly: true}, {Name: "builtin__file_write"}},
			[]string{"changes may have occurred", "marked read-only"},
			nil,
		},
		{
			"read-only failure with success",
			[]ToolResult{
				{ToolName: "builtin__web_fetch", Disposition: DispositionAttempted, Outcome: OutcomeSuccess},
				{ToolName: "builtin__web_search", Disposition: DispositionAttempted, Outcome: OutcomeFailure},
			},
			[]Tool{{Name: "builtin__web_fetch", ReadOnly: true}, {Name: "builtin__web_search", ReadOnly: true}},
			[]string{"succeeded", "marked read-only"},
			[]string{"changes may"},
		},
		{
			"read-only unknown",
			[]ToolResult{{ToolName: "builtin__web_search", Disposition: DispositionAttempted, Outcome: OutcomeUnknown}},
			[]Tool{{Name: "builtin__web_search", ReadOnly: true}},
			[]string{"uncertain", "marked read-only"},
			[]string{"changes may"},
		},
		{
			"mutation unknown still warns",
			[]ToolResult{{ToolName: "mcp__android__tap", Disposition: DispositionAttempted, Outcome: OutcomeUnknown}},
			[]Tool{{Name: "mcp__android__tap"}},
			[]string{"uncertain", "changes may"},
			[]string{"no changes were made"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Both renderings are checked together (the read-only diagnostic
			// is internal, the mutation warning is user-facing); the user
			// warning must never carry read-only jargon.
			user := strings.ToLower(outcomeWarning(tc.calls, tc.tools))
			s := strings.ToLower(user + " " + outcomeInternalNotes(tc.calls, buildReadOnlyIndex(tc.tools)))
			if strings.Contains(user, "marked read-only") || strings.Contains(user, "was not run") && !strings.Contains(user, "denied") && !strings.Contains(user, "pending") {
				t.Errorf("state-machine jargon leaked to user warning: %q", user)
			}
			for _, w := range tc.want {
				if !strings.Contains(s, w) {
					t.Errorf("notes lack %q", w)
				}
			}
			for _, w := range tc.absent {
				if strings.Contains(s, w) {
					t.Errorf("notes incorrectly contain %q", w)
				}
			}
		})
	}
}

func TestUnavailableToolRetryAndHistoryRemainSkipped(t *testing.T) {
	for _, rebuild := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "rebuilt"}[rebuild], func(t *testing.T) {
			const name, secret = "mcp__missing", "fake-private-argument"
			args := map[string]any{"token": secret}
			chatter := &dedupChatter{responses: []llm.Message{
				{Role: "assistant", ToolCalls: []llm.ToolCall{{ID: "retry", Function: llm.ToolCallFunction{Name: name, Arguments: args}}}},
				{Role: "assistant", Content: "done"},
			}}
			turn := &Turn{User: &config.UserConfig{Name: "tester", Role: "child"}, Tools: []Tool{{Name: name}}}
			turn.SetMeta("pending_tool_calls", []llm.ToolCall{{ID: "first", Function: llm.ToolCallFunction{Name: name, Arguments: args}}})
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "go"}})
			backendCalls := 0
			deps := ToolLoopDeps{MaxIterations: 3, RebuildHistory: rebuild, ClientFactory: func(*Turn) llm.Chatter { return chatter },
				BuiltinHandler: func(context.Context, string, map[string]any) (string, error) { backendCalls++; return "", nil }}
			if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
				t.Fatal(err)
			}
			if backendCalls != 0 || len(turn.ToolCalls) != 2 {
				t.Fatalf("executions=%d results=%d", backendCalls, len(turn.ToolCalls))
			}
			if turn.ToolCalls[0].Disposition != DispositionSkipped || !errors.Is(turn.ToolCalls[0].Error, ErrUnknownTool) ||
				turn.ToolCalls[1].Disposition != DispositionSkipped || !errors.Is(turn.ToolCalls[1].Error, ErrToolAlreadyFailed) ||
				!errors.Is(turn.ToolCalls[1].Error, ErrUnknownTool) {
				t.Fatal("unavailable/duplicate error or skipped disposition was lost")
			}
			if len(chatter.captured) != 2 {
				t.Fatalf("model calls=%d", len(chatter.captured))
			}
			var text strings.Builder
			for _, message := range chatter.captured[1] {
				if rebuild || message.Role == "tool" && message.ToolCallID == "retry" {
					text.WriteString(message.Content)
				}
			}
			if !strings.Contains(text.String(), "tool unavailable; not run") || strings.Contains(text.String(), "blocked by policy") || strings.Contains(text.String(), secret) {
				t.Errorf("unavailable feedback missing or unsafe: %q", text.String())
			}
		})
	}
}

// TestOutcomeWarningNamesSpecificTools verifies that the outcome warning
// names the exact tool(s) that failed or produced an uncertain outcome,
// instead of the generic "another reported a failure".
func TestOutcomeWarningNamesSpecificTools(t *testing.T) {
	for _, tc := range []struct {
		name    string
		calls   []ToolResult
		tools   []Tool
		present []string
		absent  []string
	}{
		{
			name: "single mutation failure names the tool",
			calls: []ToolResult{
				{ToolName: "builtin__file_write", Disposition: DispositionAttempted, Outcome: OutcomeFailure},
			},
			tools:   []Tool{{Name: "builtin__file_write"}},
			present: []string{`"builtin__file_write"`, "reported a failure", "some changes may still have occurred"},
			absent:  []string{"another reported"},
		},
		{
			name: "single read-only failure names the tool",
			calls: []ToolResult{
				{ToolName: "builtin__web_search", Disposition: DispositionAttempted, Outcome: OutcomeFailure},
			},
			tools:   []Tool{{Name: "builtin__web_search", ReadOnly: true}},
			present: []string{`"builtin__web_search"`, "(marked read-only)", "its effects are not verified"},
			absent:  []string{"changes may"},
		},
		{
			name: "multiple mutation failures name all tools",
			calls: []ToolResult{
				{ToolName: "builtin__file_write", Disposition: DispositionAttempted, Outcome: OutcomeFailure},
				{ToolName: "mcp__db_update", Disposition: DispositionAttempted, Outcome: OutcomeFailure},
			},
			tools:   []Tool{{Name: "builtin__file_write"}, {Name: "mcp__db_update"}},
			present: []string{`"builtin__file_write"`, `"mcp__db_update"`, "and"},
			absent:  []string{"another reported"},
		},
		{
			name: "mutation uncertain names the tool",
			calls: []ToolResult{
				{ToolName: "mcp__db_write", Disposition: DispositionAttempted, Outcome: OutcomeUnknown},
			},
			tools:   []Tool{{Name: "mcp__db_write"}},
			present: []string{`"mcp__db_write"`, "outcome is uncertain", "some changes may have occurred"},
			absent:  []string{"another"},
		},
		{
			name: "read-only uncertain names the tool",
			calls: []ToolResult{
				{ToolName: "builtin__web_fetch", Disposition: DispositionAttempted, Outcome: OutcomeUnknown},
			},
			tools:   []Tool{{Name: "builtin__web_fetch", ReadOnly: true}},
			present: []string{`"builtin__web_fetch"`, "(marked read-only)", "outcome is uncertain"},
			absent:  []string{"changes may have occurred"},
		},
		{
			name: "success plus mutation failure names the failed tool",
			calls: []ToolResult{
				{ToolName: "builtin__web_search", Disposition: DispositionAttempted, Outcome: OutcomeSuccess},
				{ToolName: "builtin__file_write", Disposition: DispositionAttempted, Outcome: OutcomeFailure},
			},
			tools:   []Tool{{Name: "builtin__web_search", ReadOnly: true}, {Name: "builtin__file_write"}},
			present: []string{"succeeded", `"builtin__file_write"`, "some changes may have occurred"},
			absent:  []string{"another reported"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Read-only diagnostics are internal; check both renderings so the
			// tool-naming invariant is verified regardless of audience.
			s := outcomeWarning(tc.calls, tc.tools) + " " + outcomeInternalNotes(tc.calls, buildReadOnlyIndex(tc.tools))
			for _, p := range tc.present {
				if !strings.Contains(s, p) {
					t.Errorf("warning missing %q: %q", p, s)
				}
			}
			for _, a := range tc.absent {
				if strings.Contains(s, a) {
					t.Errorf("warning should not contain %q: %q", a, s)
				}
			}
		})
	}
}

// TestFormatToolNames verifies the formatToolNames helper.
func TestFormatToolNames(t *testing.T) {
	for _, tc := range []struct {
		names []string
		want  string
	}{
		{nil, "a tool"},
		{[]string{}, "a tool"},
		{[]string{""}, "a tool"},
		{[]string{"foo"}, `"foo"`},
		{[]string{"foo", "bar"}, `"foo" and "bar"`},
		{[]string{"foo", "bar", "baz"}, `"foo", "bar", and "baz"`},
		{[]string{"foo", "foo"}, `"foo"`},
	} {
		t.Run(tc.want, func(t *testing.T) {
			if got := formatToolNames(tc.names); got != tc.want {
				t.Errorf("formatToolNames(%v) = %q, want %q", tc.names, got, tc.want)
			}
		})
	}
}

// TestRecoveredUnknownToolSkipOmitsUserBanner is the issue #550 fix: when a
// deferred-tool ErrUnknownTool skip is recovered later in the same turn by a
// successful call to the same tool, the user-facing "couldn't be run"
// disclosure must not fire (the action did run), while the internal audit
// note stays honest about the skip having occurred.
func TestRecoveredUnknownToolSkipOmitsUserBanner(t *testing.T) {
	t.Parallel()
	skipErr := fmt.Errorf("%w %q", ErrUnknownTool, "record_lookup")
	for _, tc := range []struct {
		name       string
		calls      []ToolResult
		wantBanner bool
	}{
		{
			name: "recovery by later success suppresses banner",
			calls: []ToolResult{
				{ToolName: "record_lookup", Disposition: DispositionSkipped, Error: skipErr},
				{ToolName: "record_lookup", Disposition: DispositionAttempted, Outcome: OutcomeSuccess},
			},
			wantBanner: false,
		},
		{
			name: "recovery matches namespaced spelling",
			calls: []ToolResult{
				{ToolName: "builtin__record_lookup", Disposition: DispositionSkipped, Error: skipErr},
				{ToolName: "record_lookup", Disposition: DispositionAttempted, Outcome: OutcomeSuccess},
			},
			wantBanner: false,
		},
		{
			name: "unrecovered skip still warns",
			calls: []ToolResult{
				{ToolName: "record_lookup", Disposition: DispositionSkipped, Error: skipErr},
			},
			wantBanner: true,
		},
		{
			name: "success on a different tool does not recover",
			calls: []ToolResult{
				{ToolName: "record_lookup", Disposition: DispositionSkipped, Error: skipErr},
				{ToolName: "other_tool", Disposition: DispositionAttempted, Outcome: OutcomeSuccess},
			},
			wantBanner: true,
		},
		{
			name: "failed retry does not recover",
			calls: []ToolResult{
				{ToolName: "record_lookup", Disposition: DispositionSkipped, Error: skipErr},
				{ToolName: "record_lookup", Disposition: DispositionAttempted, Outcome: OutcomeFailure},
			},
			wantBanner: true,
		},
		{
			name: "non-unknown-tool skip is never recovered",
			calls: []ToolResult{
				{ToolName: "record_lookup", Disposition: DispositionSkipped, Error: errors.New("quarantined")},
				{ToolName: "record_lookup", Disposition: DispositionAttempted, Outcome: OutcomeSuccess},
			},
			wantBanner: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user, internal := classifyOutcomeNotes(tc.calls, buildReadOnlyIndex(nil))
			gotBanner := strings.Contains(strings.ToLower(user), "couldn't be run")
			if gotBanner != tc.wantBanner {
				t.Errorf("user banner present = %v (user=%q), want %v", gotBanner, user, tc.wantBanner)
			}
			if !strings.Contains(internal, "skipped") {
				t.Errorf("internal note %q should stay honest about the skip", internal)
			}
		})
	}
}

// TestUncertainMutationReported pins the predicate behind the answered-turn
// disclosure exception (PR #579 review disposition on issue #578): only an
// attempted mutating call with an uncertain outcome stays user-facing when
// the model already answered. OutcomeUnknown is the zero value, so every
// not-executed disposition must be excluded explicitly.
func TestUncertainMutationReported(t *testing.T) {
	readOnly := map[string]bool{"lookup": true}
	for _, tc := range []struct {
		name string
		call ToolResult
		want bool
	}{
		{"attempted mutating unknown", ToolResult{ToolName: "write", Disposition: DispositionAttempted, Outcome: OutcomeUnknown}, true},
		{"undeclared tool defaults to mutating", ToolResult{ToolName: "external__write", Disposition: DispositionAttempted, Outcome: OutcomeUnknown}, true},
		{"attempted read-only unknown", ToolResult{ToolName: "lookup", Disposition: DispositionAttempted, Outcome: OutcomeUnknown}, false},
		{"attempted success", ToolResult{ToolName: "write", Disposition: DispositionAttempted, Outcome: OutcomeSuccess}, false},
		{"attempted failure", ToolResult{ToolName: "write", Disposition: DispositionAttempted, Outcome: OutcomeFailure}, false},
		{"denied call never executed", ToolResult{ToolName: "write", Disposition: DispositionDenied}, false},
		{"pending call never executed", ToolResult{ToolName: "write", Disposition: DispositionPending}, false},
		{"skipped duplicate never re-executed", ToolResult{ToolName: "write", Disposition: DispositionSkipped, Error: ErrMutationAlreadyRun}, false},
		{"undispatched call never executed", ToolResult{ToolName: "write", Disposition: DispositionUnknown}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := uncertainMutationReported([]ToolResult{tc.call}, readOnly); got != tc.want {
				t.Errorf("uncertainMutationReported = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestOutcomeUncertainMutationDisclosure drives the real tool loop against
// an in-process MCP pool whose handler fails at the transport level — the
// dispatch path that records Attempted+OutcomeUnknown (the pool wraps a
// client error as toolCallError, and the loop records it as uncertain).
// The answered-turn disclosure exception keeps that one class user-facing;
// read-only calls stay banner-free, and an unanswered turn still leads with
// the warning.
func TestOutcomeUncertainMutationDisclosure(t *testing.T) {
	newTransportPool := func(t *testing.T, toolName string) *mcp.Pool {
		t.Helper()
		srv := mcpgoserver.NewMCPServer("test", "1")
		srv.AddTool(mcpgo.NewTool(toolName), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return nil, errors.New("transport boom")
		})
		pool := mcp.NewPool("", false, false)
		if err := pool.RegisterInProcessServer("test", srv); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.StopAll)
		return pool
	}
	for _, tc := range []struct {
		name       string
		toolName   string
		readOnly   bool
		answer     string
		wantShown  string
		wantHidden []string
	}{
		{
			name:      "answered mutating transport error still discloses",
			toolName:  "mutate",
			answer:    "I could not confirm that; I'm verifying before retrying.",
			wantShown: "outcome is uncertain",
		},
		{
			name:       "answered read-only transport error stays banner-free",
			toolName:   "lookup",
			readOnly:   true,
			answer:     "I checked the lookup and will hold off for now.",
			wantHidden: []string{"outcome is uncertain", "Verify before trying again"},
		},
		{
			name:      "unanswered mutating transport error still leads with the warning",
			toolName:  "mutate",
			answer:    "",
			wantShown: `"mutate" outcome is uncertain`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := newTransportPool(t, tc.toolName)
			turn := &Turn{User: &config.UserConfig{Name: "tester", Role: "child"}, Tools: []Tool{{Name: tc.toolName, ReadOnly: tc.readOnly}}}
			turn.SetMeta("pending_tool_calls", []llm.ToolCall{{ID: "one", Function: llm.ToolCallFunction{Name: tc.toolName, Arguments: map[string]any{}}}})
			turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "go"}})
			chatter := &mockChatter{responses: []llm.Message{{Content: tc.answer}}}
			deps := ToolLoopDeps{Pool: pool, MaxIterations: 1, ClientFactory: func(*Turn) llm.Chatter { return chatter }}
			if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
				t.Fatal(err)
			}
			if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Disposition != DispositionAttempted || turn.ToolCalls[0].Outcome != OutcomeUnknown {
				t.Fatalf("fixture did not record an attempted uncertain call: %+v", turn.ToolCalls)
			}
			if tc.wantShown != "" && !strings.Contains(turn.Output, tc.wantShown) {
				t.Errorf("output = %q, want it to contain %q", turn.Output, tc.wantShown)
			}
			for _, hidden := range tc.wantHidden {
				if strings.Contains(turn.Output, hidden) {
					t.Errorf("output = %q, want it to exclude %q", turn.Output, hidden)
				}
			}
			if tc.answer != "" && !strings.Contains(turn.Output, tc.answer) {
				t.Errorf("output = %q, want it to preserve the model answer %q", turn.Output, tc.answer)
			}
		})
	}
}

// TestOutcomeAnsweredMutationFailureStaysBannerFree pins the other side of
// the exception boundary: a definitive mutating failure on an answered turn
// keeps the model's answer banner-free (issue #578) even though the warning
// text is non-empty — only the uncertain class is excepted.
func TestOutcomeAnsweredMutationFailureStaysBannerFree(t *testing.T) {
	turn := &Turn{User: &config.UserConfig{Name: "tester", Role: "child"}, Tools: []Tool{{Name: "builtin__write"}}}
	turn.SetMeta("pending_tool_calls", []llm.ToolCall{{ID: "one", Function: llm.ToolCallFunction{Name: "builtin__write", Arguments: map[string]any{}}}})
	turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "go"}})
	chatter := &mockChatter{responses: []llm.Message{{Content: "The write did not go through; I'll retry shortly."}}}
	deps := ToolLoopDeps{MaxIterations: 1, ClientFactory: func(*Turn) llm.Chatter { return chatter }, BuiltinHandler: func(context.Context, string, map[string]any) (string, error) {
		return "", errors.New("provider refused")
	}}
	if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Disposition != DispositionAttempted || turn.ToolCalls[0].Outcome != OutcomeFailure {
		t.Fatalf("fixture did not record an attempted failure: %+v", turn.ToolCalls)
	}
	if strings.Contains(turn.Output, "reported a failure") || strings.Contains(turn.Output, "Verify before trying again") {
		t.Errorf("output = %q, want the failure disclosure suppressed on an answered turn", turn.Output)
	}
	if !strings.Contains(turn.Output, "I'll retry shortly.") {
		t.Errorf("output = %q, want the model answer preserved", turn.Output)
	}
}
