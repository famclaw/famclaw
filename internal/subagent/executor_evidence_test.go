package subagent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/receipt"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpgoserver "github.com/mark3labs/mcp-go/server"
)

// TestDispatchSubagentTool_EvidenceBinding pins the evidence each dispatch
// path reports to the provenance ledger: only a real result the call
// returned counts as evidence. Runtime placeholders ("OK" for a successful
// call with no output) and failures are NOT evidence, so they cannot clear
// the outbound provenance gate. Structured-only MCP results are preserved
// as evidence instead of being dropped.
func TestDispatchSubagentTool_EvidenceBinding(t *testing.T) {
	srv := mcpgoserver.NewMCPServer("evfix", "1")
	srv.AddTool(mcpgo.NewTool("empty_result", mcpgo.WithReadOnlyHintAnnotation(true)),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return &mcpgo.CallToolResult{}, nil
		})
	srv.AddTool(mcpgo.NewTool("structured_result", mcpgo.WithReadOnlyHintAnnotation(true)),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return &mcpgo.CallToolResult{StructuredContent: map[string]any{"records": 3}}, nil
		})
	srv.AddTool(mcpgo.NewTool("text_result", mcpgo.WithReadOnlyHintAnnotation(true)),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return mcpgo.NewToolResultText("hello"), nil
		})
	srv.AddTool(mcpgo.NewTool("image_only", mcpgo.WithReadOnlyHintAnnotation(true)),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return &mcpgo.CallToolResult{Content: []mcpgo.Content{mcpgo.NewImageContent("QUJD", "image/png")}}, nil
		})
	srv.AddTool(mcpgo.NewTool("image_with_text", mcpgo.WithReadOnlyHintAnnotation(true)),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return mcpgo.NewToolResultImage("Screenshot: 42 bytes of PNG.", "QUJD", "image/png"), nil
		})
	srv.AddTool(mcpgo.NewTool("audio_only", mcpgo.WithReadOnlyHintAnnotation(true)),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return &mcpgo.CallToolResult{Content: []mcpgo.Content{mcpgo.AudioContent{Type: "audio", Data: "QUJD", MIMEType: "audio/wav"}}}, nil
		})
	srv.AddTool(mcpgo.NewTool("embedded_text", mcpgo.WithReadOnlyHintAnnotation(true)),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return &mcpgo.CallToolResult{Content: []mcpgo.Content{mcpgo.EmbeddedResource{Type: "resource", Resource: mcpgo.TextResourceContents{URI: "file:///note.txt", MIMEType: "text/plain", Text: "resource payload"}}}}, nil
		})
	pool := mcp.NewPool("", false, false)
	if err := pool.RegisterInProcessServer("evfix", srv); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.StopAll)
	_, allowedTools, mcpReadOnly := filterTools(pool.ListToolInfos(),
		[]string{"empty_result", "structured_result", "text_result", "image_only", "image_with_text", "audio_only", "embedded_text"}, nil)
	allowedBuiltins := map[string]bool{"builtin__web_search": true}

	cases := []struct {
		name                 string
		call                 llm.ToolCall
		deps                 ExecutorDeps
		wantOK               bool
		wantSucceeded        bool
		wantEvidence         string // exact match when wantEvidenceSet
		wantEvidenceSet      bool
		wantEvidenceContains string
		wantDisplay          string // exact match when wantDisplaySet
		wantDisplaySet       bool
		wantDisplayLacks     string // must not appear in the tool message
	}{
		{
			name:            "builtin empty output is a placeholder, not evidence",
			call:            llm.ToolCall{Function: llm.ToolCallFunction{Name: "web_search"}},
			deps:            ExecutorDeps{BuiltinHandler: func(context.Context, string, map[string]any) (string, error) { return "", nil }},
			wantOK:          true,
			wantSucceeded:   true,
			wantEvidence:    "",
			wantEvidenceSet: true,
		},
		{
			name:            "builtin text output is evidence",
			call:            llm.ToolCall{Function: llm.ToolCallFunction{Name: "web_search"}},
			deps:            ExecutorDeps{BuiltinHandler: func(context.Context, string, map[string]any) (string, error) { return "data-42", nil }},
			wantOK:          true,
			wantSucceeded:   true,
			wantEvidenceSet: true,
			wantEvidence:    "data-42",
		},
		{
			name:            "builtin failure is not evidence",
			call:            llm.ToolCall{Function: llm.ToolCallFunction{Name: "web_search"}},
			deps:            ExecutorDeps{BuiltinHandler: func(context.Context, string, map[string]any) (string, error) { return "", context.DeadlineExceeded }},
			wantOK:          true,
			wantSucceeded:   false,
			wantEvidence:    "",
			wantEvidenceSet: true,
		},
		{
			name:            "MCP empty result is a placeholder, not evidence",
			call:            llm.ToolCall{Function: llm.ToolCallFunction{Name: "empty_result"}},
			deps:            ExecutorDeps{Pool: pool},
			wantOK:          true,
			wantSucceeded:   true,
			wantEvidence:    "",
			wantEvidenceSet: true,
		},
		{
			name:                 "MCP structured-only result is evidence",
			call:                 llm.ToolCall{Function: llm.ToolCallFunction{Name: "structured_result"}},
			deps:                 ExecutorDeps{Pool: pool},
			wantOK:               true,
			wantSucceeded:        true,
			wantEvidenceContains: `"records":3`,
		},
		{
			name:                 "MCP text result is evidence",
			call:                 llm.ToolCall{Function: llm.ToolCallFunction{Name: "text_result"}},
			deps:                 ExecutorDeps{Pool: pool},
			wantOK:               true,
			wantSucceeded:        true,
			wantEvidenceContains: "hello",
		},
		{
			name:            "MCP image-only result is not evidence and carries no base64",
			call:            llm.ToolCall{Function: llm.ToolCallFunction{Name: "image_only"}},
			deps:            ExecutorDeps{Pool: pool},
			wantOK:          true,
			wantSucceeded:   true,
			wantEvidence:    "",
			wantEvidenceSet: true,
			wantDisplay:     "[screenshot returned by image_only; image content not viewable in this context]",
			wantDisplaySet:  true,
		},
		{
			name:                 "MCP image+text result is grounded by its text and carries no base64",
			call:                 llm.ToolCall{Function: llm.ToolCallFunction{Name: "image_with_text"}},
			deps:                 ExecutorDeps{Pool: pool},
			wantOK:               true,
			wantSucceeded:        true,
			wantEvidenceContains: "Screenshot: 42 bytes of PNG.",
			wantDisplayLacks:     "QUJD",
		},
		{
			name:             "MCP audio-only result carries an explicit note, not the OK placeholder",
			call:             llm.ToolCall{Function: llm.ToolCallFunction{Name: "audio_only"}},
			deps:             ExecutorDeps{Pool: pool},
			wantOK:           true,
			wantSucceeded:    true,
			wantEvidence:     "",
			wantEvidenceSet:  true,
			wantDisplay:      "[audio_only returned 1 content block(s) with no renderable text in this context: audio]",
			wantDisplaySet:   true,
			wantDisplayLacks: "QUJD",
		},
		{
			name:                 "MCP embedded text resource is delivered and grounds its claim",
			call:                 llm.ToolCall{Function: llm.ToolCallFunction{Name: "embedded_text"}},
			deps:                 ExecutorDeps{Pool: pool},
			wantOK:               true,
			wantSucceeded:        true,
			wantEvidenceContains: "resource payload",
			wantDisplay:          "resource payload",
			wantDisplaySet:       true,
		},
		{
			name:            "unknown tool is not evidence",
			call:            llm.ToolCall{Function: llm.ToolCallFunction{Name: "invented_tool"}},
			deps:            ExecutorDeps{Pool: pool},
			wantOK:          false,
			wantSucceeded:   false,
			wantEvidence:    "",
			wantEvidenceSet: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, ok, succeeded, evidence := dispatchSubagentTool(context.Background(), tc.call, tc.deps,
				allowedTools, allowedBuiltins, mcpReadOnly, time.Now())
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (text=%q)", ok, tc.wantOK, text)
			}
			if succeeded != tc.wantSucceeded {
				t.Errorf("succeeded = %v, want %v", succeeded, tc.wantSucceeded)
			}
			if tc.wantEvidenceSet && evidence != tc.wantEvidence {
				t.Errorf("evidence = %q, want %q", evidence, tc.wantEvidence)
			}
			if tc.wantEvidenceContains != "" && !strings.Contains(evidence, tc.wantEvidenceContains) {
				t.Errorf("evidence = %q, want it to contain %q", evidence, tc.wantEvidenceContains)
			}
			if tc.wantDisplaySet && text != tc.wantDisplay {
				t.Errorf("tool message = %q, want %q", text, tc.wantDisplay)
			}
			if tc.wantDisplayLacks != "" && strings.Contains(text, tc.wantDisplayLacks) {
				t.Errorf("tool message %q must not contain %q (raw image data reached the model)", text, tc.wantDisplayLacks)
			}
		})
	}
}

// TestExecute_EmptySuccessDoesNotGroundClaim pins the subagent side of the
// evidence-binding fix end to end: a builtin that succeeds with empty output
// gives the gate no evidence, so the subagent's result-bearing final answer
// is flagged unverified instead of being cleared by the "OK" placeholder.
func TestExecute_EmptySuccessDoesNotGroundClaim(t *testing.T) {
	turn := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turn++
		var msg map[string]any
		if turn == 1 {
			msg = map[string]any{
				"role":    "assistant",
				"content": "",
				"tool_calls": []map[string]any{{
					"id":   "call_1",
					"type": "function",
					"function": map[string]any{
						"name":      "web_search",
						"arguments": map[string]any{"q": "anything"},
					},
				}},
			}
		} else {
			msg = map[string]any{"role": "assistant", "content": "Done — the value is 42."}
		}
		resp := map[string]any{"choices": []map[string]any{{"message": msg, "finish_reason": "stop"}}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	cfg := Config{Prompt: "do a thing", LLMProfile: "test-local", MaxTurns: 5, Tools: []string{"web_search"}}
	deps := ExecutorDeps{
		Config:      testConfig(server.URL),
		MaxTokens:   100,
		BuiltinDefs: []llm.ToolDef{{Function: llm.ToolDefFunc{Name: "builtin__web_search"}}},
		BuiltinHandler: func(context.Context, string, map[string]any) (string, error) {
			return "", nil
		},
		BuiltinReadOnly: map[string]bool{"builtin__web_search": true, "web_search": true},
	}

	out, err := Execute(context.Background(), cfg, deps)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	want := receipt.UnverifiedResultNote + "\n\nDone — the value is 42."
	if out != want {
		t.Errorf("output = %q, want %q", out, want)
	}
}
