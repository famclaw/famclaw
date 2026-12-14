package agentcore

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/policy"
	"github.com/famclaw/famclaw/internal/receipt"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpgoserver "github.com/mark3labs/mcp-go/server"
)

// emptyResultNote is the honest tool-role message a successful MCP call with
// no content must hand the model. Pinned as a literal so the regression test
// fails against the old behavior (an empty tool message) instead of merely
// failing to compile against a not-yet-existing constant.
const emptyResultNote = "Tool completed successfully but returned no content."

// evidenceMCPFixture builds an in-process MCP pool whose single tool returns
// the test-supplied result, plus a chatter that captures the messages the
// tool loop hands the model.
func evidenceMCPFixture(t *testing.T, toolName string, result *mcpgo.CallToolResult, finalAnswer string) (*mcp.Pool, Tool, *mockChatter) {
	t.Helper()
	srv := mcpgoserver.NewMCPServer("evidencefix", "1")
	srv.AddTool(mcpgo.NewTool(toolName, mcpgo.WithReadOnlyHintAnnotation(true)),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return result, nil
		})
	pool := mcp.NewPool("", false, false)
	if err := pool.RegisterInProcessServer("evidencefix", srv); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.StopAll)
	infos := pool.ListToolInfos()
	if len(infos) != 1 {
		t.Fatalf("expected 1 tool info, got %d", len(infos))
	}
	chatter := &mockChatter{responses: []llm.Message{{Content: finalAnswer}}}
	return pool, Tool{Name: infos[0].Name, Source: "mcp", ReadOnly: true}, chatter
}

// toolMessageContent returns the single tool-role message the loop sent the
// model on its last ChatWithTools call.
func toolMessageContent(t *testing.T, ch *mockChatter) string {
	t.Helper()
	var contents []string
	for _, m := range ch.lastMsgs {
		if m.Role == "tool" {
			contents = append(contents, m.Content)
		}
	}
	if len(contents) != 1 {
		t.Fatalf("expected 1 tool-role message, got %d (msgs=%+v)", len(contents), ch.lastMsgs)
	}
	return contents[0]
}

// runEvidenceTurn executes one tool-loop turn for the fixture tool and
// returns the turn and chatter for assertions.
func runEvidenceTurn(t *testing.T, pool *mcp.Pool, tool Tool, chatter llm.Chatter) *Turn {
	t.Helper()
	turn := &Turn{
		User:  &config.UserConfig{Name: "tester", Role: "child"},
		Tools: []Tool{tool},
	}
	turn.SetMeta("pending_tool_calls", []llm.ToolCall{{
		ID:       "call1",
		Function: llm.ToolCallFunction{Name: tool.Name, Arguments: map[string]any{}},
	}})
	turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "hello"}})
	deps := ToolLoopDeps{
		MaxIterations: 1,
		Pool:          pool,
		ClientFactory: func(*Turn) llm.Chatter { return chatter },
	}
	if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	return turn
}

// TestStageToolLoop_EmptySuccessDoesNotGroundClaim pins the evidence-binding
// fix: a tool_ok that returned no content supplies no evidence, so it must
// not clear the outbound provenance gate, and the model must receive an
// honest no-content notice instead of an empty tool message. The receipt
// semantics (OutcomeSuccess on an attempted call) are unchanged. Behavior is
// identical under a renamed tool — the gate inspects evidence, never names.
func TestStageToolLoop_EmptySuccessDoesNotGroundClaim(t *testing.T) {
	cases := []struct {
		name           string
		registeredName string
		result         *mcpgo.CallToolResult
	}{
		{
			name:           "empty result supplies no evidence; English claim is gated",
			registeredName: "real_query",
			result:         &mcpgo.CallToolResult{},
		},
		{
			name:           "renamed tool behaves identically",
			registeredName: "totally_different_v2",
			result:         &mcpgo.CallToolResult{},
		},
		{
			name:           "whitespace-only content counts as no evidence",
			registeredName: "ws_query",
			result:         mcpgo.NewToolResultText("   "),
		},
		{
			name:           "empty-object structured content supplies no evidence",
			registeredName: "empty_obj_tool",
			result:         &mcpgo.CallToolResult{StructuredContent: map[string]any{}},
		},
		{
			name:           "empty-array structured content supplies no evidence",
			registeredName: "empty_arr_tool",
			result:         &mcpgo.CallToolResult{StructuredContent: []any{}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool, tool, chatter := evidenceMCPFixture(t, tc.registeredName, tc.result, "Done! Found 3 records.")
			turn := runEvidenceTurn(t, pool, tool, chatter)

			if got := toolMessageContent(t, chatter); got != emptyResultNote {
				t.Errorf("tool message = %q, want the honest no-content note %q", got, emptyResultNote)
			}
			if len(turn.ToolCalls) != 1 {
				t.Fatalf("ToolCalls len = %d, want 1", len(turn.ToolCalls))
			}
			tr := turn.ToolCalls[0]
			if tr.Outcome != OutcomeSuccess || tr.Disposition != DispositionAttempted {
				t.Errorf("receipt semantics changed: outcome=%v disposition=%v, want OutcomeSuccess/DispositionAttempted", tr.Outcome, tr.Disposition)
			}
			if tr.Output != emptyResultNote {
				t.Errorf("recorded Output = %q, want the honest notice the model received (%q)", tr.Output, emptyResultNote)
			}
			if tr.Evidence != "" {
				t.Errorf("empty result recorded evidence %q, want empty — a notice must not clear the gate", tr.Evidence)
			}
			want := receipt.UnverifiedResultNote + "\n\nDone! Found 3 records."
			if turn.Output != want {
				t.Errorf("output = %q, want %q", turn.Output, want)
			}
		})
	}
}

// TestStageToolLoop_StructuredOnlyResultPreserved pins the structured-evidence
// fix: a tool returning its answer solely as structuredContent must hand that
// evidence to the model and to the provenance gate instead of an empty tool
// message. Rename-invariant like the rest of the gate.
func TestStageToolLoop_StructuredOnlyResultPreserved(t *testing.T) {
	cases := []struct {
		name           string
		registeredName string
	}{
		{name: "structured-only answer reaches the model and grounds the claim", registeredName: "records_tool"},
		{name: "renamed tool behaves identically", registeredName: "records_tool_v2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool, tool, chatter := evidenceMCPFixture(t, tc.registeredName,
				&mcpgo.CallToolResult{StructuredContent: map[string]any{"records": 3}}, "All set.")
			turn := runEvidenceTurn(t, pool, tool, chatter)

			got := toolMessageContent(t, chatter)
			if !strings.Contains(got, `"records":3`) {
				t.Errorf("tool message = %q, want it to carry the structured evidence", got)
			}
			if len(turn.ToolCalls) != 1 {
				t.Fatalf("ToolCalls len = %d, want 1", len(turn.ToolCalls))
			}
			tr := turn.ToolCalls[0]
			if tr.Outcome != OutcomeSuccess {
				t.Errorf("outcome = %v, want OutcomeSuccess", tr.Outcome)
			}
			if !strings.Contains(tr.Output, `"records":3`) {
				t.Errorf("recorded evidence = %q, want the structured content preserved", tr.Output)
			}
			if turn.Output != "All set." {
				t.Errorf("output = %q, want the ungated answer (structured evidence grounds the claim)", turn.Output)
			}
		})
	}
}

// imageDescribeChatter serves the vision describe call (ChatWithTools with
// nil tool defs, see describeImageIfPresent) separately from the tool-loop
// follow-up call: the describe outcome is injected, and every other call
// gets the model's final answer.
type imageDescribeChatter struct {
	describeResp   string
	describeErr    error
	answer         string
	describeCalled bool
}

func (c *imageDescribeChatter) ChatWithTools(_ context.Context, _ []llm.Message, _ float64, _ int, toolDefs []llm.ToolDef) (*llm.Message, error) {
	if len(toolDefs) == 0 {
		c.describeCalled = true
		if c.describeErr != nil {
			return nil, c.describeErr
		}
		return &llm.Message{Content: c.describeResp}, nil
	}
	return &llm.Message{Content: c.answer}, nil
}

func (c *imageDescribeChatter) Chat(context.Context, []llm.Message, float64, int, func(string)) (string, error) {
	return c.answer, nil
}

func (c *imageDescribeChatter) ChatMessage(context.Context, []llm.Message, float64, int) (*llm.Message, error) {
	return &llm.Message{Content: c.answer}, nil
}

func (c *imageDescribeChatter) ChatSync(context.Context, []llm.Message, float64, int) (string, error) {
	return c.answer, nil
}

// TestStageToolLoop_ImageOnlyResultGroundsOnlyAfterDescribe pins the review
// finding that the synthetic screenshot note could masquerade as evidence:
// an image-only MCP result must not clear the provenance gate until the
// describe step confirms a textual description actually reached the model,
// and a failed describe must leave the claim ungrounded.
func TestStageToolLoop_ImageOnlyResultGroundsOnlyAfterDescribe(t *testing.T) {
	cases := []struct {
		name        string
		describeErr error
		wantGated   bool
	}{
		{name: "successful describe grounds the claim"},
		{name: "failed describe leaves the claim ungrounded", describeErr: fmt.Errorf("LLM provider returned 401"), wantGated: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool, tool, _ := evidenceMCPFixture(t, "screenshot_tool",
				&mcpgo.CallToolResult{Content: []mcpgo.Content{mcpgo.NewImageContent("QUJD", "image/png")}}, "")
			chatter := &imageDescribeChatter{describeResp: "A cat sits on a mat.", describeErr: tc.describeErr, answer: "All set."}
			turn := runEvidenceTurn(t, pool, tool, chatter)

			if !chatter.describeCalled {
				t.Error("the describe step must run for an image-only result")
			}
			if len(turn.ToolCalls) != 1 {
				t.Fatalf("ToolCalls len = %d, want 1", len(turn.ToolCalls))
			}
			tr := turn.ToolCalls[0]
			if tr.Outcome != OutcomeSuccess {
				t.Errorf("outcome = %v, want OutcomeSuccess", tr.Outcome)
			}
			if !strings.Contains(tr.Output, "screenshot returned by") {
				t.Errorf("recorded Output = %q, want the screenshot notice the model received", tr.Output)
			}
			if tc.wantGated {
				if tr.Evidence != "" {
					t.Errorf("failed describe recorded evidence %q, want empty", tr.Evidence)
				}
				want := receipt.UnverifiedResultNote + "\n\nAll set."
				if turn.Output != want {
					t.Errorf("output = %q, want %q", turn.Output, want)
				}
				return
			}
			if !strings.Contains(tr.Evidence, "A cat sits on a mat.") {
				t.Errorf("recorded evidence = %q, want the vision description", tr.Evidence)
			}
			if turn.Output != "All set." {
				t.Errorf("output = %q, want the ungated answer (describe success grounds the claim)", turn.Output)
			}
		})
	}
}

// TestStageToolLoop_UnrenderableContentIsNamedNotDenied pins the review
// finding that the empty-result notice also covered results that DID return
// content the parent loop cannot render (audio, binary embedded resources):
// the model was told nothing came back while the payload was silently
// discarded. The notice must name the unrenderable blocks — the subagent
// dispatch path applies the same rule — and still record no evidence, so
// the provenance gate fires exactly as for a truly empty result.
func TestStageToolLoop_UnrenderableContentIsNamedNotDenied(t *testing.T) {
	cases := []struct {
		name           string
		registeredName string
		result         *mcpgo.CallToolResult
		wantNote       string
	}{
		{
			name:           "audio block is named in the notice",
			registeredName: "voice_note",
			result:         &mcpgo.CallToolResult{Content: []mcpgo.Content{mcpgo.AudioContent{Type: "audio", Data: "QUJD", MIMEType: "audio/wav"}}},
			wantNote:       "[voice_note returned 1 content block(s) with no renderable text in this context: audio]",
		},
		{
			name:           "binary embedded resource is named in the notice",
			registeredName: "doc_scan",
			result:         &mcpgo.CallToolResult{Content: []mcpgo.Content{mcpgo.EmbeddedResource{Type: "resource", Resource: mcpgo.BlobResourceContents{URI: "file:///scan.pdf", MIMEType: "application/pdf", Blob: "QUJD"}}}},
			wantNote:       "[doc_scan returned 1 content block(s) with no renderable text in this context: resource]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool, tool, chatter := evidenceMCPFixture(t, tc.registeredName, tc.result, "Done! Found 3 records.")
			turn := runEvidenceTurn(t, pool, tool, chatter)

			if got := toolMessageContent(t, chatter); got != tc.wantNote {
				t.Errorf("tool message = %q, want %q", got, tc.wantNote)
			}
			if len(turn.ToolCalls) != 1 {
				t.Fatalf("ToolCalls len = %d, want 1", len(turn.ToolCalls))
			}
			tr := turn.ToolCalls[0]
			if tr.Output != tc.wantNote {
				t.Errorf("recorded Output = %q, want the notice the model received", tr.Output)
			}
			if tr.Evidence != "" {
				t.Errorf("unrenderable content recorded evidence %q, want empty — the notice must not clear the gate", tr.Evidence)
			}
			want := receipt.UnverifiedResultNote + "\n\nDone! Found 3 records."
			if turn.Output != want {
				t.Errorf("output = %q, want %q", turn.Output, want)
			}
		})
	}
}

// TestStageToolLoop_WhitespaceTextWithImageGroundsAfterDescribe pins the
// review finding that the image-only deferral checked raw `evidence == ""`
// while the ledger treats whitespace-only evidence as empty: a
// whitespace-only text block next to an image kept evidence "   ", skipped
// the deferral, and left the turn ungrounded even when the describe step
// succeeded and the description reached the model.
func TestStageToolLoop_WhitespaceTextWithImageGroundsAfterDescribe(t *testing.T) {
	pool, tool, _ := evidenceMCPFixture(t, "screenshot_with_ws_text",
		&mcpgo.CallToolResult{Content: []mcpgo.Content{
			mcpgo.NewTextContent("   "),
			mcpgo.NewImageContent("QUJD", "image/png"),
		}}, "")
	chatter := &imageDescribeChatter{describeResp: "A cat sits on a mat.", answer: "All set."}
	turn := runEvidenceTurn(t, pool, tool, chatter)

	if !chatter.describeCalled {
		t.Error("the describe step must run for an image result")
	}
	if len(turn.ToolCalls) != 1 {
		t.Fatalf("ToolCalls len = %d, want 1", len(turn.ToolCalls))
	}
	tr := turn.ToolCalls[0]
	if tr.Outcome != OutcomeSuccess {
		t.Errorf("outcome = %v, want OutcomeSuccess", tr.Outcome)
	}
	if !strings.Contains(tr.Evidence, "A cat sits on a mat.") {
		t.Errorf("recorded evidence = %q, want the vision description (whitespace-only text must not skip the deferral)", tr.Evidence)
	}
	if turn.Output != "All set." {
		t.Errorf("output = %q, want the ungated answer (describe success grounds the claim)", turn.Output)
	}
}

// TestStageToolLoop_BuiltinEmptySuccessDoesNotGroundClaim pins that every
// success path obeys the evidence rule: a builtin tool_ok that returned no
// content gives the model the same honest notice an empty MCP result gets,
// records it as no evidence, and cannot clear the outbound provenance gate.
func TestStageToolLoop_BuiltinEmptySuccessDoesNotGroundClaim(t *testing.T) {
	chatter := &mockChatter{responses: []llm.Message{{Content: "Done! Found 3 records."}}}
	builtinCalled := false
	deps := ToolLoopDeps{
		MaxIterations: 1,
		BuiltinHandler: func(context.Context, string, map[string]any) (string, error) {
			builtinCalled = true
			return "", nil
		},
		ClientFactory: func(*Turn) llm.Chatter { return chatter },
	}
	turn := &Turn{
		User:  &config.UserConfig{Name: "tester", Role: "child"},
		Tools: []Tool{{Name: "builtin__widget", Source: "builtin", ReadOnly: true}},
	}
	turn.SetMeta("pending_tool_calls", []llm.ToolCall{{
		ID:       "call1",
		Function: llm.ToolCallFunction{Name: "builtin__widget", Arguments: map[string]any{}},
	}})
	turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "hello"}})

	if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if !builtinCalled {
		t.Error("the builtin handler must run")
	}
	if len(turn.ToolCalls) != 1 {
		t.Fatalf("ToolCalls len = %d, want 1", len(turn.ToolCalls))
	}
	tr := turn.ToolCalls[0]
	if tr.Outcome != OutcomeSuccess || tr.Disposition != DispositionAttempted {
		t.Errorf("receipt semantics changed: outcome=%v disposition=%v, want OutcomeSuccess/DispositionAttempted", tr.Outcome, tr.Disposition)
	}
	if got := toolMessageContent(t, chatter); got != mcpEmptyResultNote {
		t.Errorf("tool message = %q, want the honest no-content note %q", got, mcpEmptyResultNote)
	}
	if tr.Output != mcpEmptyResultNote {
		t.Errorf("recorded Output = %q, want the honest notice the model received", tr.Output)
	}
	if tr.Evidence != "" {
		t.Errorf("empty builtin result recorded evidence %q, want empty — a notice must not clear the gate", tr.Evidence)
	}
	want := receipt.UnverifiedResultNote + "\n\nDone! Found 3 records."
	if turn.Output != want {
		t.Errorf("output = %q, want %q", turn.Output, want)
	}
}

// TestStageToolLoop_BuiltinSuccessWithConfirmationClearsGate pins the
// complement of the empty-result rule: a mutation-style builtin that
// confirms its side effect with a result string — as every production
// builtin mutation does (todo "Marked todo #%d as complete.", memory "ok —
// remembered #%d", family fact "ok — fact #%d applied") — grounds the
// model's accurate answer, so a genuinely completed action is never falsely
// disclosed as unverified.
func TestStageToolLoop_BuiltinSuccessWithConfirmationClearsGate(t *testing.T) {
	chatter := &mockChatter{responses: []llm.Message{{Content: "Marked your todo as complete."}}}
	builtinCalled := false
	deps := ToolLoopDeps{
		MaxIterations: 1,
		BuiltinHandler: func(context.Context, string, map[string]any) (string, error) {
			builtinCalled = true
			return "Marked todo #5 as complete.", nil
		},
		ClientFactory: func(*Turn) llm.Chatter { return chatter },
	}
	turn := &Turn{
		User:  &config.UserConfig{Name: "tester", Role: "child"},
		Tools: []Tool{{Name: "builtin__todo", Source: "builtin"}},
	}
	turn.SetMeta("pending_tool_calls", []llm.ToolCall{{
		ID:       "call1",
		Function: llm.ToolCallFunction{Name: "builtin__todo", Arguments: map[string]any{"action": "complete", "id": float64(5)}},
	}})
	turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "hello"}})

	if err := NewStageToolLoop(deps)(context.Background(), turn); err != nil {
		t.Fatal(err)
	}
	if !builtinCalled {
		t.Error("the builtin handler must run")
	}
	if len(turn.ToolCalls) != 1 {
		t.Fatalf("ToolCalls len = %d, want 1", len(turn.ToolCalls))
	}
	if turn.ToolCalls[0].Evidence == "" {
		t.Error("the confirmation string must be recorded as evidence")
	}
	if turn.Output != "Marked your todo as complete." {
		t.Errorf("output = %q, want the ungated answer (a confirmed mutation clears the gate)", turn.Output)
	}
}

// TestToolLoop_PendingApprovalReportsOnlyConfirmedState pins the pending-
// approval honesty fix: the pending branch may report only what is confirmed
// — an approval is awaiting a decision and the tool did not run. It must not
// claim a parent was notified (no delivery receipt exists on this path) nor
// promise a retry (none is scheduled), and it must not execute the tool or
// re-request the approval.
func TestToolLoop_PendingApprovalReportsOnlyConfirmedState(t *testing.T) {
	eval := &approvalToolEval{
		decisions: map[string]policy.ToolDecision{
			"file_read": {Allow: false, Action: "pending"},
		},
	}
	store := &fakeApprovalStore{}
	chatter := &mockChatter{responses: []llm.Message{{Content: "done"}}}
	builtinCalled := false
	deps := &ToolLoopDeps{
		MaxIterations:   1,
		PolicyEvaluator: eval,
		ApprovalStore:   store,
		BuiltinHandler: func(_ context.Context, _ string, _ map[string]any) (string, error) {
			builtinCalled = true
			return "ok", nil
		},
		ClientFactory: func(*Turn) llm.Chatter { return chatter },
	}
	turn := makeApprovalTurn("child", "age_8_12", "file_read")

	if err := NewStageToolLoop(*deps)(context.Background(), turn); err != nil {
		t.Fatalf("stage error: %v", err)
	}
	if builtinCalled {
		t.Error("pending tool must not execute")
	}
	if len(store.created) != 0 {
		t.Errorf("pending branch must not re-request the approval, created %d", len(store.created))
	}
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Disposition != DispositionPending {
		t.Fatalf("expected one DispositionPending result, got %+v", turn.ToolCalls)
	}

	got := strings.ToLower(toolMessageContent(t, chatter))
	for _, forbidden := range []string{"notified", "try again"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("pending message claims unconfirmed state %q: %q", forbidden, got)
		}
	}
	if !strings.Contains(got, "awaiting") && !strings.Contains(got, "pending") && !strings.Contains(got, "waiting") {
		t.Errorf("pending message should report the confirmed awaiting-decision state, got %q", got)
	}
}
