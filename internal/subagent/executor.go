package subagent

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/receipt"
)

// ExecutorDeps holds the dependencies needed to run a subagent.
type ExecutorDeps struct {
	Pool        *mcp.Pool      // MCP tool pool (shared with parent)
	Config      *config.Config // full config (for profile resolution)
	Temperature float64
	MaxTokens   int

	// ReasoningCache is the shared gateway reasoning auto-detect cache,
	// attached to the subagent's LLM client (nil = heuristic only).
	ReasoningCache *llm.ReasoningCache

	// BuiltinDefs are the OpenAI-style tool definitions for parent
	// builtins (web_fetch, spawn_agent, admin tools) that should be
	// exposed to the subagent. Without these the subagent only has
	// MCP tools — most deployments have no MCP servers configured,
	// so the subagent would have ZERO tools and just regurgitate
	// training data, defeating the point of spawn_agent.
	BuiltinDefs []llm.ToolDef
	// BuiltinHandler dispatches a builtin tool call by namespaced name
	// (e.g. "builtin__web_fetch") and returns the tool's stringified
	// result. Mirrors the parent agent's makeBuiltinHandler shape so the
	// subagent shares the parent's tool implementations and policy
	// posture (the parent already passed the OPA tool gate to even reach
	// here).
	BuiltinHandler func(ctx context.Context, name string, args map[string]any) (string, error)
	// BuiltinReadOnly records which builtin tools are declared ReadOnly in
	// the parent's tool registry. It is keyed by both the namespaced tool
	// name ("builtin__web_search") and its bare form ("web_search")
	// (agent.handleSpawnAgent builds it that way, mirroring turnReadOnly in
	// the main tool loop), because dispatchSubagentTool looks it up with
	// the name as emitted by the LLM and local models may emit either form.
	// Lets
	// dispatchSubagentTool apply the same truthful failure display as the
	// parent's tool loop (agentcore.ToolErrorDisplay): a ReadOnly tool
	// failure reports the declaration without asserting the call's effects,
	// and a web_search failure renders its safe classification marker verbatim.
	// Callers supply declared flags; nil maps and missing names are treated as
	// unknown and use the conservative failure display.
	BuiltinReadOnly map[string]bool
}

// filterBuiltinDefs applies the same allowlist/denylist as filterTools
// but to builtin tool defs. Caller's allow entries may be in bare form
// ("web_fetch") or namespaced ("builtin__web_fetch") — both match, so a
// model that emits either name shape gets the same outcome. Returns the
// subset of defs allowed AND a name-set for call-time enforcement
// against the namespaced name (defense in depth: blocks hallucinated
// builtin names even if the LLM tries one not in the def list).
func filterBuiltinDefs(defs []llm.ToolDef, allow, deny []string) ([]llm.ToolDef, map[string]bool) {
	if len(defs) == 0 || len(allow) == 0 {
		return nil, map[string]bool{}
	}
	allowSet := make(map[string]bool, len(allow)*2)
	for _, a := range allow {
		allowSet[a] = true
		allowSet["builtin__"+a] = true
	}
	denySet := make(map[string]bool, len(deny)*2)
	for _, d := range deny {
		denySet[d] = true
		denySet["builtin__"+d] = true
	}
	var out []llm.ToolDef
	allowed := make(map[string]bool)
	for _, def := range defs {
		name := def.Function.Name
		if !allowSet[name] {
			continue
		}
		if denySet[name] {
			continue
		}
		allowed[name] = true
		out = append(out, def)
	}
	return out, allowed
}

// filterTools applies the default-deny allowlist + denylist to MCP tool infos.
// Empty allow yields zero tools and empty maps (so the subagent has NO MCP
// tools by default). Denied entries are subtracted after the allowlist
// filter. Also returns the subset of allowed tools that are declared
// ReadOnly (mcp.ToolInfo.ReadOnly, from the server's readOnlyHint
// annotation) so dispatchSubagentTool can apply the same truthful failure
// display as the main tool loop: a read-only MCP tool failure reports the
// declaration without asserting effects. Tools without the hint stay out
// of the map (conservative).
func filterTools(infos []mcp.ToolInfo, allow, deny []string) ([]llm.ToolDef, map[string]bool, map[string]bool) {
	allowed := make(map[string]bool)
	readOnly := make(map[string]bool)
	if len(allow) == 0 {
		return nil, allowed, readOnly
	}
	allowSet := make(map[string]bool, len(allow))
	for _, a := range allow {
		allowSet[a] = true
	}
	denied := make(map[string]bool, len(deny))
	for _, d := range deny {
		denied[d] = true
	}
	var tools []llm.ToolDef
	for _, info := range infos {
		if !allowSet[info.Name] {
			continue
		}
		if denied[info.Name] {
			continue
		}
		allowed[info.Name] = true
		if info.ReadOnly {
			readOnly[info.Name] = true
		}
		tools = append(tools, llm.ToolDef{
			Type: "function",
			Function: llm.ToolDefFunc{
				Name:        info.Name,
				Description: info.Description,
				Parameters:  info.InputSchema,
			},
		})
	}
	return tools, allowed, readOnly
}

// buildSystemPrompt assembles the subagent's system prompt. The honesty line
// is the prompt-side counterpart of the outbound provenance gate: it tells the
// model that results must come from its own tool calls, so a fabrication is
// less likely in the first place. The gate (below) remains the enforcement —
// prompt steering alone is never the guarantee.
func buildSystemPrompt(prompt string) string {
	return "You are a focused task agent. Complete the following task and return your result.\n" +
		"Be concise. Do not ask clarifying questions. Use available tools if they help.\n" +
		"Report only results your own tool calls actually returned. Never invent URLs, " +
		"IDs, task confirmations, or tool availability; if the task needs a tool you were " +
		"not given, say so plainly instead of describing results you did not obtain.\n" +
		"Task: " + prompt
}

// Execute runs a subagent conversation and returns the final output.
// It creates an LLM client for the specified profile, builds a system
// prompt, runs a tool loop, and returns the result.
//
// Profile resolution (see Config.SubagentEndpointFor): an explicit
// cfg.LLMProfile always wins; when it is empty, the configured
// llm.subagent_profile is used if set; otherwise the subagent falls back
// to the default endpoint exactly as before.
func Execute(ctx context.Context, cfg Config, deps ExecutorDeps) (string, error) {
	ep := deps.Config.SubagentEndpointFor(cfg.LLMProfile)
	if ep.BaseURL == "" || ep.Model == "" {
		// Name the profile that actually failed to resolve: when the call
		// omitted it, the configured llm.subagent_profile is the source an
		// operator needs to check (an empty name here would be cryptic).
		name := cfg.LLMProfile
		if name == "" {
			name = deps.Config.LLM.SubagentProfile
		}
		if name == "" {
			return "", fmt.Errorf("LLM endpoint not configured: no profile resolved for subagent (check llm.base_url, llm.default, llm.subagent_profile)")
		}
		return "", fmt.Errorf("LLM profile %q not found or incomplete", name)
	}

	client := llm.NewClient(ep.BaseURL, ep.Model, ep.APIKey).WithTimeout(ep.Timeout).WithReasoningCache(deps.ReasoningCache)

	// Preset names are validated unconditionally, so a typo surfaces even
	// when an explicit tools list is also passed. A preset expands to a
	// curated builtin allowlist only when the caller did not pass an
	// explicit tools list (explicit tools always win — availability guards
	// like "no browser_* tools" therefore only fire on that path), and its
	// safety directive joins the system prompt only when the preset actually
	// determined the allowlist.
	allow := cfg.Tools
	presetApplied := false
	if cfg.Preset != "" {
		if err := validatePreset(cfg.Preset); err != nil {
			return "", fmt.Errorf("resolving subagent preset %q: %w", cfg.Preset, err)
		}
		if len(allow) == 0 {
			expanded, err := presetTools(cfg.Preset, deps.BuiltinDefs)
			if err != nil {
				return "", err
			}
			allow = expanded
			presetApplied = true
		}
	}

	systemPrompt := buildSystemPrompt(cfg.Prompt)
	if presetApplied {
		if directive := presetDirective(cfg.Preset); directive != "" {
			systemPrompt += "\n" + directive
		}
	}

	messages := []llm.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: cfg.Prompt},
	}

	// Build tool definitions from the MCP pool. Default-deny: only tools
	// explicitly listed in cfg.Tools (or expanded from cfg.Preset) are
	// exposed to the subagent. DenyTools is subtracted from that allowlist.
	// Empty allowlist = no MCP tools. allowedTools also enforces at CallTool
	// time — even if the LLM hallucinates a tool name not in the definitions,
	// the executor won't call it.
	var tools []llm.ToolDef
	allowedTools := make(map[string]bool)
	mcpReadOnly := make(map[string]bool)
	if deps.Pool != nil {
		tools, allowedTools, mcpReadOnly = filterTools(deps.Pool.ListToolInfos(), allow, cfg.DenyTools)
	}
	// Builtin tools (web_fetch, etc.) are also gated by the same allow/deny
	// lists. Without this branch the subagent is limited to MCP tools only,
	// which on a default Mac/Pi deploy (no MCP servers configured) means
	// ZERO tools — the model just answers from training. Wiring builtins
	// in lets `tools: ["web_fetch"]` on the spawn call actually work.
	var allowedBuiltins map[string]bool
	if len(deps.BuiltinDefs) > 0 && deps.BuiltinHandler != nil {
		var bdefs []llm.ToolDef
		bdefs, allowedBuiltins = filterBuiltinDefs(deps.BuiltinDefs, allow, cfg.DenyTools)
		tools = append(tools, bdefs...)
	}

	maxTurns := cfg.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 10
	}

	temp := deps.Temperature
	maxTokens := deps.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 2048
	}

	var calledToolNames []string
	// The subagent's final narration reaches the parent as its spawn
	// result, so it obeys the same outbound provenance gate as the
	// parent's own answer (DEP-145 b): a result-bearing final answer must
	// map to a real tool_ok whose evidence the call actually returned. The
	// ledger tracks success plus evidence-emptiness — never tool names or
	// semantics — so the rule is identical to the parent's and
	// language-neutral.
	led := receipt.NewClaimLedger()
	// The grounded corpus for the zero-tool-call fabrication check below:
	// the task prompt is everything a tool-less subagent legitimately knows.
	// Tool receipts need no entry here — a receipt only exists alongside a
	// recorded attempt, and that case is governed by the ledger note.
	grounded := []string{cfg.Prompt}
	for i := 0; i < maxTurns; i++ {
		var msg *llm.Message
		var err error

		if len(tools) > 0 {
			msg, err = client.ChatWithTools(ctx, messages, temp, maxTokens, tools)
		} else {
			msg, err = client.ChatMessage(ctx, messages, temp, maxTokens)
		}
		if err != nil {
			return "", fmt.Errorf("subagent LLM call (turn %d): %w", i+1, err)
		}

		// No tool calls — we're done.
		//
		// Outbound provenance gate (DEP-145 b): if the subagent requested at
		// least one tool but none completed with a real tool_ok, its
		// result-bearing final answer is unverified and is flagged with the
		// same language-neutral disclosure the parent tool loop uses.
		//
		// Zero-tool-call fabrication check: the ledger only inspects recorded
		// attempts, so a subagent that called NO tool could still deliver
		// fabricated URLs, identifiers, tool-state claims, or task
		// confirmations unflagged. Mirror the parent's guard: when no tool
		// was attempted, an assertion the grounded corpus does not carry is
		// disclosed with the same note instead of delivered as fact. An
		// evidenced answer (AnySuccess) is governed by the receipt gate and
		// must not receive a disclosure that would itself be false.
		if len(msg.ToolCalls) == 0 {
			if note := led.Note(true, strings.TrimSpace(msg.Content) != ""); note != "" {
				return note + "\n\n" + msg.Content, nil
			}
			if !led.AnyAttempt() && receipt.HasUngroundedClaim(msg.Content, grounded) {
				return receipt.UnverifiedResultNote + "\n\n" + msg.Content, nil
			}
			return msg.Content, nil
		}

		// Track tool names for the partial-result summary at turn cap.
		for _, tc := range msg.ToolCalls {
			calledToolNames = append(calledToolNames, tc.Function.Name)
		}

		// Append assistant message with tool calls
		messages = append(messages, *msg)

		// Execute each tool call
		for _, tc := range msg.ToolCalls {
			log.Printf("[subagent] tool_call: %s", tc.Function.Name)
			start := time.Now()
			toolText, ok, succeeded, evidence := dispatchSubagentTool(ctx, tc, deps, allowedTools, allowedBuiltins, mcpReadOnly, start)
			if !ok {
				toolText = fmt.Sprintf("Error: unknown tool %q", tc.Function.Name)
			}
			led.Record(succeeded, evidence)
			messages = append(messages, llm.Message{
				Role:       "tool",
				Content:    toolText,
				ToolCallID: tc.ID,
			})
		}
	}

	// Exhausted max turns — return whatever we have
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" && messages[i].Content != "" {
			return messages[i].Content, nil
		}
	}
	// No assistant text: build a truthful partial summary from tool calls.
	unique := uniqueStrings(calledToolNames)
	if len(unique) > 0 {
		summary := fmt.Sprintf("Subagent exhausted %d turns. Tools called: %s. No final answer was produced; continue from this point.", maxTurns, strings.Join(unique, ", "))
		return summary, fmt.Errorf("subagent exhausted %d turns without a final answer", maxTurns)
	}
	return fmt.Sprintf("Subagent exhausted %d turns without producing output or calling tools.", maxTurns), fmt.Errorf("subagent exhausted %d turns without producing output", maxTurns)
}

// dispatchSubagentTool routes one tool call to either the parent's builtin
// handler or the MCP pool, applying the call-time allowlist. Returns the
// stringified tool reply, ok=false when the name matches neither path (so
// the caller can emit a uniform "unknown tool" reply to the model),
// succeeded=true only for a real tool_ok — a builtin or MCP tool that
// dispatched and reported success — and the evidence string: the result text
// the call actually returned, or "" when it returned none (the "OK"
// placeholder for an empty output is a runtime placeholder, not evidence).
// Failures and uncertain outcomes report ok=true, succeeded=false, evidence=""
// so the caller's provenance ledger can tell an executed-then-failed tool
// apart from a result that was never obtained.
func dispatchSubagentTool(
	ctx context.Context,
	tc llm.ToolCall,
	deps ExecutorDeps,
	allowedTools, allowedBuiltins map[string]bool,
	mcpReadOnly map[string]bool,
	start time.Time,
) (string, bool, bool, string) {
	name := tc.Function.Name

	// Local LLMs occasionally emit the bare tool name ("web_search")
	// instead of the namespaced registry form ("builtin__web_search").
	// Normalize to the canonical form before the allowlist gate,
	// dispatch and ToolErrorDisplay, mirroring the main tool loop
	// (agentcore/stage_tool_loop.go): rewrite only when the namespaced
	// builtin form is in the allowlist and the bare MCP name is not
	// offered, so exact MCP tool names are untouched. Otherwise a bare builtin
	// call is rejected as unknown, and a bare web_search failure cannot match
	// ToolErrorDisplay's builtin__web_search-specific safe-marker
	// branch.
	// An explicitly qualified builtin name selects that builtin even when an
	// allowed MCP tool has the same bare name; bare offered names stay exact.
	if !allowedTools[name] && !strings.HasPrefix(name, "builtin__") && !strings.HasPrefix(name, "mcp__") {
		if allowedBuiltins["builtin__"+name] {
			log.Printf("[subagent] tool_call normalized: %s -> builtin__%s", name, name)
			name = "builtin__" + name
		}
	}

	if allowedBuiltins[name] && deps.BuiltinHandler != nil {
		out, err := deps.BuiltinHandler(ctx, name, tc.Function.Arguments)
		duration := time.Since(start)
		if err != nil {
			log.Printf("[subagent] builtin tool %s reported an error (%s)", name, duration)
			return agentcore.ToolErrorDisplayWithCause(name, deps.BuiltinReadOnly[name], out, err), true, false, ""
		}
		log.Printf("[subagent] tool_ok: %s (%s)", name, duration)
		if out == "" {
			return "OK", true, true, ""
		}
		return out, true, true, out
	}

	if allowedTools[name] && deps.Pool != nil && deps.Pool.HasTool(name) {
		result, err := deps.Pool.CallTool(ctx, name, tc.Function.Arguments)
		duration := time.Since(start)
		if err != nil || result == nil {
			log.Printf("[subagent] tool %s outcome uncertain (%s)", name, duration)
			cause := ""
			if err != nil {
				cause = agentcore.MCPUncertainCauseSuffix(err)
			}
			if mcpReadOnly[name] {
				return fmt.Sprintf("Tool %q outcome uncertain. It is marked read-only; its effects are not verified. Verify before trying again.%s", name, cause), true, false, ""
			}
			return fmt.Sprintf("Tool %q outcome uncertain; some changes may have occurred. Verify before trying again.%s", name, cause), true, false, ""
		}
		if result.IsError {
			log.Printf("[subagent] tool %s reported an error (%s)", name, duration)
			// This branch dispatched an MCP tool, so only its own metadata applies.
			return agentcore.ToolErrorDisplay(name, mcpReadOnly[name], ""), true, false, ""
		}
		if result != nil && len(result.Content) > 0 {
			// Image blocks must never be marshaled into the tool message:
			// the raw base64 would reach the subagent's LLM and its
			// transcript. The subagent has no vision describe step, so
			// images are dropped with an honest note and only textual
			// content is evidence.
			text, images := agentcore.SplitMCPContent(result.Content)
			display := text
			if len(images) > 0 {
				note := fmt.Sprintf("[screenshot returned by %s; image content not viewable in this context]", name)
				if display != "" {
					display = note + ": " + display
				} else {
					display = note
				}
			}
			if strings.TrimSpace(display) != "" {
				log.Printf("[subagent] tool_ok: %s (%s)", name, duration)
				evidence := ""
				if strings.TrimSpace(text) != "" {
					evidence = text
				}
				return display, true, true, evidence
			}
			// Content blocks carried no textual result: fall through so the
			// structured-content and no-output paths below classify the
			// result instead of swallowing it.
			log.Printf("[subagent] tool %s returned no textual content (%s)", name, duration)
		}
		// A tool may return its answer solely as structured content;
		// preserve it as evidence instead of dropping it.
		if structured := agentcore.StructuredEvidenceText(result); structured != "" {
			log.Printf("[subagent] tool_ok: %s (structured, %s)", name, duration)
			return structured, true, true, structured
		}
		if result != nil && len(result.Content) > 0 {
			// The blocks carried payloads this context cannot render
			// (audio, binary resources, unknown types). Surface an
			// explicit note instead of the bare "OK" placeholder so the
			// payload is never silently discarded. The note is
			// scaffolding, not tool output, so it is not evidence and
			// cannot clear the provenance gate.
			if note := agentcore.UnrenderableContentNote(name, result.Content); note != "" {
				log.Printf("[subagent] tool %s returned unrenderable content (%s)", name, duration)
				return note, true, true, ""
			}
		}
		log.Printf("[subagent] tool_ok: %s (no output, %s)", name, duration)
		return "OK", true, true, ""
	}

	log.Printf("[subagent] tool_unknown: %s", name)
	return "", false, false, ""
}

// uniqueStrings returns the input slice with duplicates removed, preserving
// first-occurrence order.
func uniqueStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
