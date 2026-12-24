// Package prompt assembles the FamClaw system prompt from a set of
// conditional components. Each component returns (text, included);
// excluded components contribute nothing. Component order is fixed
// in Build.
package prompt

import (
	"strings"
	"time"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/familystate"
	"github.com/famclaw/famclaw/internal/usermemory"
)

// BuildContext is the input to every component. Components only
// read from it — never mutate.
type BuildContext struct {
	Cfg             *config.Config     // family config (users list, etc.)
	User            *config.UserConfig // the user this prompt is for
	Gateway         string             // "telegram" | "discord" | "web" | ""
	Skills          []string           // skill names loaded for this user; can be empty
	HardBlocked     []string           // hard-blocked policy categories for this user
	BuiltinTools    []string           // builtin tool bare names (e.g. "spawn_agent", "web_fetch")
	BuiltinRegistry []string           // every builtin tool bare name the process registers, unfiltered; the manifest lists registry tools not offered this session as explicitly unavailable
	// MCPTools are the bare names of the configured MCP tools the model can
	// call directly this turn. The pool offers every configured MCP tool to
	// all roles (no per-role restriction), so this is the same set the turn
	// loop makes callable. Naming them in the capabilities section gives the
	// model a truthful statement that it owns those tools (e.g. a configured
	// calendar tool) so it calls them directly instead of spawning a research
	// subagent to "find" them. Provider-neutral: no tool-name allowlists or
	// domain routing live here.
	MCPTools      []string
	FamilyState   *familystate.Snapshot // Phase 3.3 — may be nil (legacy callers) or UnavailableSnapshot
	FamilyContext *familystate.Snapshot // issue #553 — compact household summary (<family_context>); may be nil
	UserMemory    *usermemory.Snapshot  // Phase 4 — per-user memory; may be nil
	Now           func() time.Time      // optional clock for the date component; nil falls back to time.Now()
}

// component returns (text, included). Empty text or included=false → skipped.
type component func(BuildContext) (string, bool)

// Build runs every component in order and joins included results
// with a blank line. Component order is fixed for token economy:
// identity first (always), then progressively narrower context.
func Build(ctx BuildContext) string {
	components := []component{
		identityComponent,
		userComponent,
		familyComponent,
		ageComponent,
		dateComponent,
		capabilitiesComponent,
		skillsComponent,
		policyComponent,
		approvalsComponent,
		gatewayComponent,
		outputComponent,
		memoryComponent,
		familyContextComponent,
		userMemoryComponent,
	}
	var parts []string
	for _, c := range components {
		if text, ok := c(ctx); ok && text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// identityComponent — always present. Establishes who FamClaw is.
func identityComponent(_ BuildContext) (string, bool) {
	return "You are FamClaw, a private family AI assistant. " +
		"Every message routes through a policy engine before reaching you, " +
		"and every response is scanned before reaching the user. " +
		"You can hold normal conversations, answer questions, and use any " +
		"tools that have been provided to you in this session.", true
}
