package admin

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/diag"
)

const toolNameDiagReport = "builtin__diag_report"

// maxDiagCalls bounds how many recent MCP call traces a chat-invoked
// report may return, so a huge trace excerpt cannot blow up the model
// context. Arbitrary text is deliberately NOT part of the chat report:
// the tool result is sent to the configured LLM provider, and
// diag.Redact is pattern-based (unrecognized secret shapes can pass
// through), so captured log lines and raw MCP error details must not
// take the chat path at all — only internally generated error classes,
// their plain-language explanations, and redacted length-capped
// identifiers do. Both remain available on the
// session-gated /api/diagnostics JSON and dashboard.
const maxDiagCalls = 50

// maxDiagNameLen caps how many runes of a server or tool name the chat
// report renders. Tool names come from each MCP server's tools/list
// response, so they are server-controlled and untrusted: an overlong name
// must not bloat the model context.
const maxDiagNameLen = 64

// sanitizeControlChars replaces every C0 control character (0x00–0x1F,
// including NUL, tab, newline, CR and ESC) and DEL (0x7F) with its visible
// Unicode "control picture" symbol (U+2400 block; DEL → ␡). Server and
// tool names are attacker-chosen: a name carrying raw newlines or ANSI
// escapes could otherwise forge report lines or fake status fields in the
// LLM-bound chat result. The replacement is 1 rune → 1 rune, so it cannot
// change length-cap semantics, and each control character stays visible
// as a symbol instead of silently disappearing. Replacing ESC neutralizes
// ANSI escape sequences (the remaining printable bytes render as inert
// text). Runs before diag.Redact so hidden bytes cannot defeat its
// patterns.
func sanitizeControlChars(s string) string {
	if !strings.ContainsFunc(s, isControlRune) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if isControlRune(r) {
			b.WriteRune(controlPicture(r))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isControlRune(r rune) bool { return r < 0x20 || r == 0x7F }

// controlPicture maps a control character to its U+2400-range control
// picture symbol: C0 0x00–0x1F → U+2400–U+241F, DEL → U+2421 (␡).
func controlPicture(r rune) rune {
	if r == 0x7F {
		return '␡'
	}
	return r + 0x2400
}

// diagName renders a server or tool identifier for the chat report.
// Identifiers can carry attacker-chosen content: control characters are
// replaced with visible symbols first (line/ANSI-forging guard), then
// diag.Redact strips secret-shaped substrings, then the result is capped
// at maxDiagNameLen runes at a rune boundary. The cap is deliberately
// 64+1: it keeps maxDiagNameLen runes AND appends '…', so an overlong
// name renders as maxDiagNameLen+1 runes — the ellipsis is an addition on
// top of the cap, not a replacement for its last rune (existing behavior
// and tests pin this).
func diagName(s string) string {
	r := []rune(diag.Redact(sanitizeControlChars(s)))
	if len(r) > maxDiagNameLen {
		r = append(r[:maxDiagNameLen], '…')
	}
	return string(r)
}

// DiagReportDefinition returns the parent-only self-diagnostics tool:
// tool health and recent MCP call traces in plain language. Because the
// chat result is sent to the configured external LLM provider, the tool
// ships only internally generated text — failure classes with their
// plain-language explanations — plus server and tool identifiers after
// diag.Redact and a length cap, since tool names come from each MCP
// server's tools/list response and are server-controlled. Arbitrary
// content that merely passed through diag.Redact (raw MCP error
// details, captured log lines) is excluded from this chat tool and only
// served to the authenticated local web UI, since pattern-based
// redaction cannot guarantee safety for unrecognized secret shapes.
func DiagReportDefinition() agentcore.Tool {
	return agentcore.Tool{
		Name:     toolNameDiagReport,
		ReadOnly: true, // read-only tool: failures must not warn about state changes
		Description: "Show self-diagnostics: MCP tool health per server (status, call success/failure counts) " +
			"and recent MCP call traces. Failures come with a plain-language explanation. Use this when " +
			"something seems broken or a tool keeps failing or you are asked to check whether an " +
			"integration is healthy. Raw error details and recent application log lines are shown on the " +
			"local dashboard, not here.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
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
		return "Diagnostics are not wired on this instance — no health or trace data is available.", nil
	}

	callLimit := clampIntArg(args, "call_limit", 10, maxDiagCalls)
	// The service still fills RecentLogs and error details (the web
	// endpoint uses them); the chat path deliberately never renders any
	// arbitrary text — only internal classes and explanations.
	rep := deps.Diag.Report(0, callLimit)

	var b strings.Builder
	b.WriteString("Self-diagnostics report\n")
	b.WriteString("Generated: " + rep.GeneratedAt.UTC().Format(time.RFC3339) + "\n\n")

	b.WriteString(fmt.Sprintf("Tool health (%d MCP servers):\n", len(rep.Servers)))
	if len(rep.Servers) == 0 {
		b.WriteString("  (no MCP servers configured)\n")
	}
	for _, s := range rep.Servers {
		b.WriteString(fmt.Sprintf("  • %s — status=%s, tools=%d, calls=%d, failures=%d",
			diagName(s.Name), s.Status, s.Tools, s.Calls, s.Failures))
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
	}

	b.WriteString(fmt.Sprintf("\nRecent MCP calls (newest %d):\n", callLimit))
	if len(rep.RecentCalls) == 0 {
		b.WriteString("  (no MCP calls recorded yet)\n")
	}
	for _, c := range rep.RecentCalls {
		if c.OK {
			b.WriteString(fmt.Sprintf("  • %s %s/%s — ok in %dms\n",
				c.Time.UTC().Format(time.RFC3339), diagName(c.Server), diagName(c.Tool), c.DurationMS))
			continue
		}
		b.WriteString(fmt.Sprintf("  • %s %s/%s — FAILED after %dms (%s): %s\n",
			c.Time.UTC().Format(time.RFC3339), diagName(c.Server), diagName(c.Tool), c.DurationMS, c.ErrorClass, c.Explanation))
	}

	b.WriteString("\nRaw error details and log lines are not included in this chat report; view them on the local dashboard (session-gated).\n")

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
