package subagent

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpgoserver "github.com/mark3labs/mcp-go/server"
)

// captureLogOutput redirects the standard logger into a buffer for the
// duration of the test.
func captureLogOutput(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

// TestSubagentFailureLogsAttributeToolWithoutLeakingCause pins the logging
// contract for failed subagent tool dispatch (PR #431 finding: error logs
// carried no tool identity). Failure lines must name the tool so operators
// can attribute the failure, and must never carry the error cause text or
// call arguments, which may contain secrets. Tool names are routing-neutral
// identifiers, not sensitive data; success lines keep their existing
// attribution.
func TestSubagentFailureLogsAttributeToolWithoutLeakingCause(t *testing.T) {
	// "fake-secret-token": synthetic marker per the repo placeholder
	// conventions; stands in for a credential that must not reach logs.
	const secret = "fake-secret-token"
	for _, tc := range []struct {
		name       string
		builtin    bool
		cancelCtx  bool
		wantPhrase string
	}{
		{name: "builtin_error", builtin: true, wantPhrase: "reported an error"},
		{name: "mcp_error_result", wantPhrase: "reported an error"},
		{name: "mcp_transport_error", cancelCtx: true, wantPhrase: "outcome uncertain"},
		{name: "builtin_success", builtin: true, wantPhrase: "tool_ok"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogOutput(t)
			deps := ExecutorDeps{}
			toolName := "operation"
			allowedTools := map[string]bool{}
			allowedBuiltins := map[string]bool{}
			if tc.builtin {
				toolName = "builtin__operation"
				allowedBuiltins[toolName] = true
				deps.BuiltinHandler = func(context.Context, string, map[string]any) (string, error) {
					if tc.name == "builtin_success" {
						return "safe-success", nil
					}
					return "", errors.New(secret)
				}
			} else {
				allowedTools["operation"] = true
				srv := mcpgoserver.NewMCPServer("attribution-fixture", "1")
				srv.AddTool(mcpgo.NewTool("operation"), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
					if tc.cancelCtx {
						t.Error("cancelled context reached the MCP tool")
						return mcpgo.NewToolResultText("unreachable"), nil
					}
					return mcpgo.NewToolResultError(secret), nil
				})
				deps.Pool = mcp.NewPool("", false, false)
				if err := deps.Pool.RegisterInProcessServer("attribution-fixture", srv); err != nil {
					t.Fatalf("RegisterInProcessServer: %v", err)
				}
			}
			ctx := context.Background()
			if tc.cancelCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			call := llm.ToolCall{Function: llm.ToolCallFunction{
				Name:      toolName,
				Arguments: map[string]any{"token": secret},
			}}
			if _, ok, _, _ := dispatchSubagentTool(ctx, call, deps, allowedTools, allowedBuiltins, nil, time.Now()); !ok {
				t.Fatal("tool not dispatched")
			}
			out := logs.String()
			if !strings.Contains(out, toolName) {
				t.Errorf("log lacks tool attribution %q: %q", toolName, out)
			}
			if !strings.Contains(out, tc.wantPhrase) {
				t.Errorf("log lacks %q: %q", tc.wantPhrase, out)
			}
			if strings.Contains(out, secret) {
				t.Error("log leaked the error cause or argument secret")
			}
		})
	}
}
