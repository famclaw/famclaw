package agentcore

import "time"

// Tool describes a callable tool available to the LLM.
type Tool struct {
	Name        string         // namespaced: "mcp__weather__forecast" or "builtin__spawn_agent"
	Description string         // one-line description for LLM context
	InputSchema map[string]any // JSON Schema for parameters
	Source      string         // "mcp", "builtin", "plugin"
	ServerName  string         // which MCP server owns this tool (empty for builtins)
	ScanTarget  string         // URL or path for security scanning (empty = skip)
	Roles       []string       // allowed roles (empty = all roles)
	// ReadOnly marks tools declared to perform no external state mutation.
	// A declaration does not verify the effects of a call. Unset tools are
	// conservatively treated as potentially mutating.
	ReadOnly bool
	// Repeatable marks a mutating tool whose identical repeat within one turn
	// is a legitimate intent (issue #578 review): pressing ArrowDown five
	// times to scroll is one action, not five accidents. The tool loop's
	// same-turn mutation idempotency guard exempts declared-repeatable tools;
	// unset tools stay conservatively guarded. Like ReadOnly, this is a
	// declaration by the owning package — core never infers it from tool
	// names — and it never marks the tool read-only: mutation receipts,
	// failure disclosure, and policy gating all still apply.
	Repeatable bool
	// Group names a deferred tool group (issue #540). Tools with a non-empty
	// Group are withheld from the turn's tool set until the model calls
	// builtin__activate_tools for that group, keeping casual turns cheap on
	// local models. Empty Group means the tool is always-on (core). The
	// grouping is structural (owning package / MCP server), never a
	// tool-name-based business routing decision.
	Group string
}

// ExecutionOutcome reports only what the tool protocol establishes. Its zero
// value is unknown, not success.
type ExecutionOutcome uint8

const (
	OutcomeUnknown ExecutionOutcome = iota
	OutcomeSuccess
	OutcomeFailure
)

// ToolDisposition distinguishes an attempted call from one not run.
type ToolDisposition uint8

const (
	DispositionUnknown ToolDisposition = iota
	DispositionAttempted
	DispositionDenied
	DispositionPending
	DispositionSkipped
)

// ToolResult captures one tool call and its outcome.
type ToolResult struct {
	ToolName string
	// The tool loop records arguments with best-effort snapshots; unsupported
	// values may retain aliases. Treat Args as turn-owned: map identity and
	// concurrent access are not guaranteed.
	Args map[string]any
	// Output carries what the model actually received, including honest
	// notices (empty-result, screenshot). Evidence is the textual result a
	// successful call actually returned, recorded separately so a notice can
	// never clear the outbound provenance gate. Empty means no evidence.
	Evidence    string
	Output      string
	Error       error // private diagnostic; never render directly
	Outcome     ExecutionOutcome
	Disposition ToolDisposition
	Duration    time.Duration
}

// AllowedForRole returns true if the tool is available for the given role.
// An empty Roles list means the tool is available to all roles.
func (t *Tool) AllowedForRole(role string) bool {
	if len(t.Roles) == 0 {
		return true
	}
	for _, r := range t.Roles {
		if r == role {
			return true
		}
	}
	return false
}
