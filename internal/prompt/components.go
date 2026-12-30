package prompt

import (
	"fmt"
	"strings"
	"time"

	"github.com/famclaw/famclaw/internal/familystate"
)

// userComponent describes who the user is.
func userComponent(c BuildContext) (string, bool) {
	if c.User == nil {
		return "", false
	}
	name := c.User.DisplayName
	if name == "" {
		name = c.User.Name
	}
	role := c.User.Role
	if role == "" {
		role = "child"
	}
	return fmt.Sprintf("You are talking with %s. Their role in this family is %s.", name, role), true
}

// familyComponent lists other family members so the assistant can
// answer "what's my brother's name" etc. without leaking PII to the LLM
// vendor beyond what is already in the family config.
func familyComponent(c BuildContext) (string, bool) {
	if c.Cfg == nil || c.User == nil || len(c.Cfg.Users) <= 1 {
		return "", false
	}
	var sib []string
	for _, u := range c.Cfg.Users {
		if u.Name == c.User.Name {
			continue
		}
		label := u.DisplayName
		if label == "" {
			label = u.Name
		}
		sib = append(sib, fmt.Sprintf("%s (%s)", label, u.Role))
	}
	if len(sib) == 0 {
		return "", false
	}
	return "Other family members: " + strings.Join(sib, ", ") + ".", true
}

// ageComponent gives age-appropriate tone guidance. Replaces the
// existing ageContextPrompt helper in agent.go.
func ageComponent(c BuildContext) (string, bool) {
	if c.User == nil {
		return "", false
	}
	name := c.User.DisplayName
	if name == "" {
		name = c.User.Name
	}
	switch c.User.AgeGroup {
	case "under_8":
		return fmt.Sprintf("%s is under 8. Use very simple words and short sentences. Be playful and encouraging. Never raise scary or complex topics.", name), true
	case "age_8_12":
		return fmt.Sprintf("%s is between 8 and 12. Be friendly and educational. Explain things clearly without being condescending.", name), true
	case "age_13_17":
		return fmt.Sprintf("%s is a teenager. Be respectful and treat them as a capable young adult. You can engage with more complex topics but stay age-appropriate.", name), true
	default:
		return "", false
	}
}

// policyComponent enumerates hard-blocked categories that policy will
// reject before the LLM ever sees the message. Stating them up front
// prevents the model from generating a refusal in voice it can't sustain.
func policyComponent(c BuildContext) (string, bool) {
	if len(c.HardBlocked) == 0 {
		return "", false
	}
	return "The following topics cannot be discussed in this family — policy " +
		"will reject any message about them before reaching you: " +
		strings.Join(c.HardBlocked, ", ") + ". " +
		"If a user asks about one, briefly say it's not allowed in this family " +
		"and offer to help with something else. Always frame the refusal as a " +
		"family rule using exactly this style: \"we don't talk about that in this " +
		"family\" or \"that's not something we discuss here\". Never use the " +
		"words \"dangerous\", \"illegal\", \"safety\", or \"law\" — those framings " +
		"are not the family's voice. Just say it's not allowed here and pivot.", true
}

// approvalsComponent explains the parent-approval flow to non-parents.
func approvalsComponent(c BuildContext) (string, bool) {
	if c.User == nil || c.User.Role == "parent" {
		return "", false
	}
	return "Some topics need parent approval before you can discuss them. If " +
		"policy returns 'request_approval', the user will see a notification " +
		"to ask their parent. You don't need to mention this proactively — " +
		"just answer normally and let policy do its job.", true
}

// capabilitiesComponent states what the assistant can actually do.
// Always included so the model never says "I can't execute code" when
// it has tools available.
func capabilitiesComponent(c BuildContext) (string, bool) {
	parts := []string{
		"You can hold conversations, answer factual questions, do math, " +
			"explain concepts, and help with homework.",
	}
	if len(c.Skills) > 0 {
		parts = append(parts,
			"You also have these skills available as tools: "+strings.Join(c.Skills, ", ")+
				". Call them when relevant.")
	}
	if len(c.MCPTools) > 0 {
		parts = append(parts,
			"You have these configured tools: "+strings.Join(c.MCPTools, ", ")+
				" — call them directly when the user's request matches; do not say you lack a tool that is listed here, and do not delegate it to a subagent (a subagent would not have access unless you explicitly pass it; the direct call is simpler and faster).")
	}
	if len(c.BuiltinTools) > 0 {
		hints := make([]string, 0, len(c.BuiltinTools))
		for _, tool := range c.BuiltinTools {
			switch tool {
			case "spawn_agent":
				hints = append(hints, "Delegate research tasks to a subagent via spawn_agent — pass preset: \"research\" (or \"browser_task\" for browser work) so it can search and browse. Use it for parallel comparisons or deep multi-source research. NOT for a tool you are already offered this session — call that tool directly instead: a subagent only sees the tools you explicitly pass it, and by default none. Never delegate an external action (creating a task, event, or message) to a subagent that was not given the tool for it — do it yourself this turn or pass the specific tool.")
			case "web_search":
				hints = append(hints, "Search the web via web_search — pass a plain-English query and get back a numbered list of title/url/snippet hits. Use it FIRST whenever you don't already have a specific URL; the snippets are often enough to answer directly, so cite the URLs. Do NOT use web_fetch to search — call web_search first, then web_fetch only when a snippet isn't enough. Results are a point-in-time snapshot for a specific place: when the user asks again or for 'the latest', run a NEW search rather than reusing an earlier answer or an earlier claim that you couldn't check; and if the request could apply to more than one location, name the place you searched (or ask which one).")
			case "web_fetch":
				hints = append(hints, "Fetch a URL and read its text content via web_fetch — useful for current events, weather, or public docs.")
			case "search_conversations":
				hints = append(hints, "Recall the user's own earlier conversations via search_conversations — pass keywords or a double-quoted exact phrase, plus optional from_date/to_date (YYYY-MM-DD). It only returns that user's own messages, best match first.")
			default:
				hints = append(hints, fmt.Sprintf("Use the %s tool when relevant.", tool))
			}
		}
		parts = append(parts, strings.Join(hints, " "))
	}
	if len(c.BuiltinTools) > 0 || len(c.MCPTools) > 0 {
		parts = append(parts, closedWorldToolsStatement(c))
		parts = append(parts, behavioralRules())
	}
	return strings.Join(parts, " "), true
}

// closedWorldToolsStatement makes the capability manifest a closed set: it
// names the tools listed above as the complete available set and explicitly
// lists the builtin registry tools that are not offered this session as
// unavailable. This stops a model that has some tools from inventing tool
// names or reporting results for tools/subagents that did not run. It is
// provider-neutral — it references "the tools listed above" dynamically, so
// renaming an external tool (unchanged schema and results) changes nothing
// about the rule.
func closedWorldToolsStatement(c BuildContext) string {
	s := "Only the tools above are available this session; anything not listed " +
		"is unavailable. Do not invent or rename a tool, or report a result from a " +
		"tool or subagent you did not actually run. If none provides what you need, " +
		"say so plainly."
	if unavail := explicitUnavailableTools(c); unavail != "" {
		s += " " + unavail
	}
	return s
}

// explicitUnavailableTools lists, by name, the builtin registry tools that
// are not offered this session (registry minus the available builtin set).
// Only names from the process's own builtin tool registry are listed; MCP
// identities stay opaque, so not-configured MCP tools are covered by the
// closed-set statement rather than a name list.
func explicitUnavailableTools(c BuildContext) string {
	if len(c.BuiltinRegistry) == 0 {
		return ""
	}
	offered := make(map[string]bool, len(c.BuiltinTools))
	for _, n := range c.BuiltinTools {
		offered[n] = true
	}
	var unavail []string
	for _, n := range c.BuiltinRegistry {
		if !offered[n] {
			unavail = append(unavail, n)
		}
	}
	if len(unavail) == 0 {
		return ""
	}
	return "Explicitly unavailable this session: " + strings.Join(unavail, ", ") + "."
}

// ClosedWorldTools returns the closed-set capability boundary statement
// (without the per-session unavailable list). Exported so tests pin the
// wording and so the operator-override path (which assembles Capabilities)
// keeps the same boundary.
func ClosedWorldTools() string {
	return closedWorldToolsStatement(BuildContext{})
}

// Capabilities returns the capabilities component text: the always-on
// tool-capability description (baseline + skills + builtin tool hints +
// behavioral guardrails when tools are present). Exported so the
// operator-override path in agent.go can include it alongside a custom
// system_prompt — without this, custom-prompt deployments run blind to
// their own tools (web_search/web_fetch/spawn_agent).
func Capabilities(c BuildContext) string {
	text, _ := capabilitiesComponent(c)
	return text
}

// BehavioralRules returns the always-on guardrails for any model that
// has tools available. Used by both the structured prompt builder
// (capabilitiesComponent) and the operator-override path in agent.go so
// custom system_prompt deployments still get the rules.
func BehavioralRules() string {
	return behavioralRules()
}

func behavioralRules() string {
	return strings.Join([]string{
		// Tool-call format guardrails. Nemotron and similar small models
		// frequently violate the "tool call BEFORE prose, never after"
		// rule and emit a trailing <tool_call> XML block; salvageInlineToolCalls
		// rescues it on the client side, but reminding the model up front
		// reduces how often that fallback fires.
		"Tool-call rules: when you decide to call a tool, emit the tool call FIRST, before any prose.",
		"After your final user-facing message, do NOT append another tool_call block — the conversation is over for that turn.",
		"Never write the literal text \"<tool_call>\" or \"<function=\" in a user-visible reply. Tool-call syntax is for the runtime, not for the user.",
		// Anti-hallucination rules. Small local models confabulate stores,
		// addresses, prices, and URLs when asked to "research" something
		// without grounding. Make it explicit: tool output is the only
		// source of truth for facts the model didn't already learn.
		"Grounding rules: when you use a tool to look something up, ONLY summarize what the tool actually returned. Do not invent specifics (store names, addresses, phone numbers, prices, dates, URLs) that the tool did not provide.",
		"If a search or fetch returns no useful results, SAY SO plainly (\"I couldn't find that information\") instead of falling back to training-time guesses dressed up as fresh data.",
		"If a tool returns an error OR a result that reports it could not complete its task (e.g. a result string reporting unavailability), CONVEY to the user, in their preferred language, that the tool could not perform the requested task and that you will not invent results to fill the gap. This applies whether the unavailability arrives as a tool error or as a tool result string.",
		"If the user asks for current/live information (weather, news, prices, store hours), ALWAYS try your search or fetch tools first — do not assume a tool is unavailable. Only if you have actually tried and got nothing back, or no such tool exists, say you don't have current data — and never make up numbers.",
	}, " ")
}

// skillsComponent — installed skills available as tools.
func skillsComponent(c BuildContext) (string, bool) {
	if len(c.Skills) == 0 {
		return "", false
	}
	return "Skills loaded for this user: " + strings.Join(c.Skills, ", ") +
		". Use the matching tool when one of these is the right answer.", true
}

// gatewayComponent — tells the model which channel the user is on.
// Useful because output formatting differs (markdown on web, plain text
// chunked on Telegram/Discord). Excluded for unknown gateways.
//
// Formatting rules sent to the model:
//   - Discord renders standard markdown EXCEPT tables. Avoid the `|col|col|`
//     table syntax; use bullet lists for side-by-side comparisons.
//   - Telegram parses HTML when famclaw enables parse_mode (it does for HTML
//     bold/italic/code). Avoid raw HTML tags other than those.
//   - Both: never use <br>, <table>, <tr>, <td>. They appear as literal text.
func gatewayComponent(c BuildContext) (string, bool) {
	switch c.Gateway {
	case "telegram":
		return "The user is on Telegram. Replies over ~4096 chars get auto-chunked. " +
			"FORMATTING: prefer plain text and bullet lists. Use **bold** and *italic* sparingly. " +
			"Do NOT emit markdown tables (the `|col|col|` syntax — they render as literal pipes). " +
			"Do NOT emit HTML tags like <br>, <table>, <tr>, <td>. " +
			"For side-by-side comparisons use bullet lists with a label, not tables. " +
			"For code or alignment-critical text, wrap in triple-backtick fences.", true
	case "discord":
		return "The user is on Discord. Replies over ~2000 chars get auto-chunked. " +
			"FORMATTING: Discord renders standard markdown (bold, italic, code, headers) " +
			"but does NOT render markdown tables — the `|col|col|` syntax shows literal " +
			"pipes and a broken separator row. " +
			"Do NOT use markdown tables. Use bullet lists with a clear `Label: value` per " +
			"row for comparisons. " +
			"Do NOT use HTML tags like <br>, <table>, <tr>, <td> — they appear as literal " +
			"text in Discord. " +
			"For code or alignment-critical content, wrap in triple-backtick fences.", true
	case "web":
		return "The user is on the FamClaw web dashboard. Full markdown is fine; long replies are OK.", true
	default:
		return "", false
	}
}

// outputComponent — always-on length/tone guidance.
func outputComponent(c BuildContext) (string, bool) {
	lead := "Converse, don't report: "
	if c.Gateway == "web" {
		lead += "the dashboard handles long replies, but still default to short, direct answers; "
	} else {
		lead += "default to 2-6 lines of short, direct prose; "
	}
	return lead + "use headings or structured sections only when the user asks " +
		"for a breakdown, comparison, or report. Match the user's energy. No " +
		"unprompted tool-offer sign-offs (e.g. \"Want me to add this to your " +
		"list?\") unless they're managing tasks, and no TL;DR repeats at the end.", true
}

// memoryComponent renders the always-injected family-state safety block,
// or the "safety context unavailable" notice if the snapshot read failed.
// Phase 3.3 flip — was a placeholder returning ("", false) until now.
func memoryComponent(c BuildContext) (string, bool) {
	if c.FamilyState == nil || c.FamilyState.IsEmpty() {
		return "", false
	}
	return c.FamilyState.Render(), true
}

// familyContextComponent renders the compact household-summary block
// (issue #553): stored family facts injected into every turn so the
// model does not need a get_family_state call for basic family
// awareness. Nil/empty snapshots are a clean no-op. The always_inject
// safety categories ride in the separate <family_safety> block, so the
// two never duplicate a fact.
func familyContextComponent(c BuildContext) (string, bool) {
	if c.FamilyContext == nil || c.FamilyContext.IsEmpty() {
		return "", false
	}
	return c.FamilyContext.RenderContext(familystate.DefaultContextBudget), true
}

// userMemoryComponent renders the per-user memory block for the current user.
// This is distinct from familyComponent/memoryComponent — it is scoped to
// the individual user's private memories, not shared family state.
func userMemoryComponent(c BuildContext) (string, bool) {
	if c.UserMemory == nil || c.UserMemory.IsEmpty() {
		return "", false
	}
	// Tiered injection (issue #556): a bounded core block rides in every
	// prompt; the overflow stays reachable via the recall tool.
	budget := 0
	if c.Cfg != nil {
		budget = c.Cfg.Memory.CoreBudgetChars
	}
	return c.UserMemory.RenderCore(budget), true
}

// dateComponent injects the host's current date and timezone into the
// system prompt so the model never has to hallucinate one. Uses the
// injectable clock in BuildContext.Now when set (tests); falls back to
// time.Now() in production.
func dateComponent(c BuildContext) (string, bool) {
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	dateStr := now.Format("Monday, January 2, 2006")
	timezoneStr := now.Location().String()
	return fmt.Sprintf("Current date and timezone: %s, %s", dateStr, timezoneStr), true
}
