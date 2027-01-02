package agent

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/famclaw/famclaw/internal/agentcore"
)

// toolSummaryPrefix and toolSummarySuffix delimit the compact
// tool-execution receipt persisted on assistant rows and replayed into LLM
// context with them. Local models that see a prior assistant turn
// describing tool output — with no tool calls recorded anywhere in the
// replayed history — start imitating results as plain text instead of
// calling tools; the receipt is the honest "tools actually ran" signal.
const (
	toolSummaryPrefix = "[Tools executed this turn: "
	toolSummarySuffix = "]"
	// toolSummaryMaxEntries bounds the annotation so a pathological tool
	// loop cannot grow a single receipt without limit. Entries beyond the
	// cap are replaced by a "+N more" count.
	toolSummaryMaxEntries = 32
	// toolSummaryMaxNameChars bounds one tool name inside the annotation.
	// MCP servers declare their own tool names, so they are untrusted
	// input at this rendering boundary.
	toolSummaryMaxNameChars = 64
	// toolSummaryFallbackName stands in for a name that sanitizes away
	// to nothing, keeping the entry count honest.
	toolSummaryFallbackName = "unnamed_tool"
)

// renderToolExecutionSummary renders the compact receipt persisted
// alongside an assistant row: "[Tools executed this turn: name (status),
// ...]". It returns "" when no tool call was recorded that turn — the
// no-op path — so rows without tools stay byte-identical. Identical
// name+status entries are deduplicated: the receipt's purpose is to show
// that a tool ran with a given outcome, not to be a complete log.
func renderToolExecutionSummary(calls []agentcore.ToolResult) string {
	if len(calls) == 0 {
		return ""
	}
	seen := make(map[string]bool, len(calls))
	entries := make([]string, 0, len(calls))
	for _, c := range calls {
		name := sanitizeToolSummaryName(c.ToolName)
		if name == "" {
			name = toolSummaryFallbackName
		}
		entry := name + " (" + toolCallStatus(c) + ")"
		if seen[entry] {
			continue
		}
		seen[entry] = true
		entries = append(entries, entry)
	}
	if len(entries) > toolSummaryMaxEntries {
		omitted := len(entries) - toolSummaryMaxEntries
		entries = entries[:toolSummaryMaxEntries]
		return toolSummaryPrefix + strings.Join(entries, ", ") + fmt.Sprintf(", +%d more%s", omitted, toolSummarySuffix)
	}
	return toolSummaryPrefix + strings.Join(entries, ", ") + toolSummarySuffix
}

// toolCallStatus maps one recorded tool call to its compact status word.
// It reports only what the protocol establishes: a denied or pending call
// did NOT run, a skipped call was not run (or recovered later), and an
// attempted call reports success, error, or uncertainty — never a guessed
// outcome.
func toolCallStatus(c agentcore.ToolResult) string {
	switch c.Disposition {
	case agentcore.DispositionDenied:
		return "denied"
	case agentcore.DispositionPending:
		return "pending"
	case agentcore.DispositionSkipped:
		return "skipped"
	case agentcore.DispositionAttempted:
		switch c.Outcome {
		case agentcore.OutcomeSuccess:
			return "ok"
		case agentcore.OutcomeFailure:
			return "error"
		default:
			return "uncertain"
		}
	default:
		return "unknown"
	}
}

// sanitizeToolSummaryName makes an externally supplied tool name safe to
// embed in the receipt: control characters and tabs become spaces,
// bracket/angle characters are dropped (they delimit the annotation and
// the structural tags injected into prompts), and the result is length-
// capped. Empty input stays empty for the caller's fallback.
func sanitizeToolSummaryName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		switch {
		case r == '\n' || r == '\r' || r == '\t' || r < 0x20 || r == 0x7f:
			b.WriteByte(' ')
		case r == '[' || r == ']' || r == '<' || r == '>':
			// dropped: these delimit the receipt or forge prompt structure
		default:
			b.WriteRune(r)
		}
	}
	s := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(s) > toolSummaryMaxNameChars {
		r := []rune(s)
		s = string(r[:toolSummaryMaxNameChars])
	}
	return s
}
