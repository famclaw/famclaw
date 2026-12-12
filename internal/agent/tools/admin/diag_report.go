package admin

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/famclaw/famclaw/internal/agentcore"
)

const toolNameDiagReport = "builtin__diag_report"

// maxDiagLogLines / maxDiagCalls / maxDiagLogBytes bound what a
// chat-invoked report may return, so a huge log excerpt cannot blow up
// the model context. maxDiagLogBytes caps the TOTAL rendered excerpt:
// the per-line cap in diag.LogRing bounds one record, but 100 lines ×
// ~2KB could still be ~200KB (~50k tokens) in a single tool result.
const (
	maxDiagLogLines = 100
	maxDiagCalls    = 50
	maxDiagLogBytes = 32 * 1024
)

// DiagReportDefinition returns the parent-only self-diagnostics tool:
// tool health, recent MCP call traces, and recent application log lines,
// all in plain language. Error details and log lines pass through
// diag.Redact, which strips known secret shapes (URLs, emails, vendor
// tokens, bearer/basic credentials, secret-like assignments); content
// matching no known shape can pass through, so the report is a
// convenience, never a guaranteed-safe channel for arbitrary text.
func DiagReportDefinition() agentcore.Tool {
	return agentcore.Tool{
		Name: toolNameDiagReport,
		Description: "Show self-diagnostics: MCP tool health per server (status, call success/failure counts), " +
			"recent MCP call traces, and recent application log lines. Failures come with a plain-language " +
			"explanation. Use this when something seems broken, a tool keeps failing, or you are asked " +
			"to inspect logs or check whether an integration is healthy.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"log_lines": map[string]any{
					"type":        "integer",
					"description": "How many recent log lines to include (default 20, max 100).",
				},
				"call_limit": map[string]any{
					"type":        "integer",
					"description": "How many recent MCP calls to include (default 10, max 50).",
				},
			},
		},
		Source: "builtin",
		Roles:  []string{"parent"},
	}
}

// HandleDiagReport renders the self-diagnostics report as plain text for
// the invoking parent. Every source is optional: with no diagnostics
// wiring the tool says so instead of failing.
func HandleDiagReport(ctx context.Context, deps Deps, args map[string]any) (string, error) {
	if err := logAudit(ctx, deps, toolNameDiagReport, args); err != nil {
		fmt.Fprintf(os.Stderr, "[admin] audit log failed: %v\n", err)
	}
	if deps.Diag == nil {
		return "Diagnostics are not wired on this instance — no health, trace, or log data is available.", nil
	}

	logLines := clampIntArg(args, "log_lines", 20, maxDiagLogLines)
	callLimit := clampIntArg(args, "call_limit", 10, maxDiagCalls)
	rep := deps.Diag.Report(logLines, callLimit)

	var b strings.Builder
	b.WriteString("Self-diagnostics report\n")
	b.WriteString("Generated: " + rep.GeneratedAt.UTC().Format(time.RFC3339) + "\n\n")

	b.WriteString(fmt.Sprintf("Tool health (%d MCP servers):\n", len(rep.Servers)))
	if len(rep.Servers) == 0 {
		b.WriteString("  (no MCP servers configured)\n")
	}
	for _, s := range rep.Servers {
		b.WriteString(fmt.Sprintf("  • %s — status=%s, tools=%d, calls=%d, failures=%d",
			s.Name, s.Status, s.Tools, s.Calls, s.Failures))
		if s.ConsecutiveFailures > 0 {
			b.WriteString(fmt.Sprintf(", consecutive_failures=%d", s.ConsecutiveFailures))
		}
		if s.LastCall != nil {
			b.WriteString(", last_call=" + s.LastCall.UTC().Format(time.RFC3339))
		}
		b.WriteString("\n")
		if s.LastErrorClass != "" {
			b.WriteString(fmt.Sprintf("    last failure: %s — %s\n", s.LastErrorClass, s.Explanation))
		}
		if s.LastError != "" {
			b.WriteString("    detail (redacted): " + s.LastError + "\n")
		}
	}

	b.WriteString(fmt.Sprintf("\nRecent MCP calls (newest %d):\n", callLimit))
	if len(rep.RecentCalls) == 0 {
		b.WriteString("  (no MCP calls recorded yet)\n")
	}
	for _, c := range rep.RecentCalls {
		if c.OK {
			b.WriteString(fmt.Sprintf("  • %s %s/%s — ok in %dms\n",
				c.Time.UTC().Format(time.RFC3339), c.Server, c.Tool, c.DurationMS))
			continue
		}
		b.WriteString(fmt.Sprintf("  • %s %s/%s — FAILED after %dms (%s): %s\n",
			c.Time.UTC().Format(time.RFC3339), c.Server, c.Tool, c.DurationMS, c.ErrorClass, c.Explanation))
		if c.ErrorDetail != "" {
			b.WriteString("    detail (redacted): " + c.ErrorDetail + "\n")
		}
	}

	b.WriteString(fmt.Sprintf("\nRecent log lines (newest %d, redacted):\n", logLines))
	if len(rep.RecentLogs) == 0 {
		b.WriteString("  (no log lines captured)\n")
	}
	used, included := 0, 0
	for _, line := range rep.RecentLogs {
		if used+len(line) > maxDiagLogBytes {
			break
		}
		b.WriteString("  " + line + "\n")
		used += len(line)
		included++
	}
	if included < len(rep.RecentLogs) {
		b.WriteString(fmt.Sprintf("  … excerpt truncated: %d of %d lines fit the %d-byte budget\n",
			included, len(rep.RecentLogs), maxDiagLogBytes))
	}

	return b.String(), nil
}

// clampIntArg reads an optional integer argument (LLM tool args arrive as
// float64 from JSON), applies the default when absent, and caps it at max.
func clampIntArg(args map[string]any, key string, def, max int) int {
	v := def
	if raw, ok := args[key]; ok {
		if f, ok := raw.(float64); ok && f > 0 {
			v = int(f)
		}
	}
	if v > max {
		v = max
	}
	return v
}
