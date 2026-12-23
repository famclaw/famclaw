package agent

import (
	"fmt"
	"sort"
	"strings"

	"github.com/famclaw/famclaw/internal/agentcore"
)

// Progressive tool disclosure (issue #540).
//
// Every chat turn used to carry the FULL tool set (all MCP servers + all
// admin tools + all builtins, ~60 schemas) into the prompt. On local
// 30B-35B models that burns thousands of prompt tokens per turn, slows
// TTFT, degrades tool selection, and lets unrelated tools bleed into
// casual conversation.
//
// Tools whose agentcore.Tool.Group is non-empty are DEFERRED: they are
// withheld from turn.Tools until the model calls builtin__activate_tools
// for that group. Activation appends the group's (already role-filtered)
// tools to the live turn, so the tool loop's next iteration offers them
// within the same turn. The grouping is structural — the owning package
// (admin, browser) or the MCP server name — never a tool-name-based
// business routing decision, keeping the core provider-neutral.
//
// OPA role and per-call policy gates are untouched: partitioning happens
// AFTER AllowedForRole filtering, and stage_tool_loop still evaluates
// every call through tool_policy.

// ActivateToolsName is the namespaced name of the lightweight activation
// tool the model calls to load deferred groups on demand.
const ActivateToolsName = "builtin__activate_tools"

// mcpGroupPrefix namespaces MCP-server groups so they cannot collide with
// builtin group names.
const mcpGroupPrefix = "mcp:"

// ActivateAllGroups is the sentinel group value that activates every
// deferred group the user's role may access.
const ActivateAllGroups = "all"

// activateToolsDefinition returns the lightweight activate_tools tool.
// Its single parameter carries group names; it holds no tool schemas of
// its own, so it costs almost nothing to include every turn.
func activateToolsDefinition() agentcore.Tool {
	return agentcore.Tool{
		Name:        ActivateToolsName,
		Description: "Load deferred tool groups that are not active this turn. Call this FIRST, before using any tool from a deferred group; the activated tools become callable for the rest of this turn.",
		Source:      "builtin",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"groups": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"description": "Group names to activate (see the tool-group catalog). Use \"all\" to activate every available group.",
				},
			},
			"required": []string{"groups"},
		},
	}
}

// mcpGroupFor returns the deferred-group name for an MCP tool owned by
// serverName. An empty serverName yields no group (the tool stays core)
// so an unattributed tool is never silently hidden.
func mcpGroupFor(serverName string) string {
	if strings.TrimSpace(serverName) == "" {
		return ""
	}
	return mcpGroupPrefix + serverName
}

// partitionTools splits role-allowed tools into always-on core tools and
// deferred group tools. Role filtering is the caller's responsibility:
// partitioning never widens what a role may call.
func partitionTools(tools []agentcore.Tool) (core, deferred []agentcore.Tool) {
	core = make([]agentcore.Tool, 0, len(tools))
	for _, t := range tools {
		if t.Group != "" {
			deferred = append(deferred, t)
		} else {
			core = append(core, t)
		}
	}
	return core, deferred
}

// groupDeferred indexes deferred tools by group name with deterministic
// (sorted) group order for stable catalogs and tests.
func groupDeferred(deferred []agentcore.Tool) map[string][]agentcore.Tool {
	groups := make(map[string][]agentcore.Tool)
	names := make([]string, 0, len(deferred))
	seen := make(map[string]bool, len(deferred))
	for _, t := range deferred {
		if !seen[t.Group] {
			seen[t.Group] = true
			names = append(names, t.Group)
		}
		groups[t.Group] = append(groups[t.Group], t)
	}
	sort.Strings(names)
	out := make(map[string][]agentcore.Tool, len(groups))
	for _, n := range names {
		out[n] = groups[n]
	}
	return out
}

// bareToolNameForPrompt strips the builtin__ namespace for a compact
// catalog: the tool loop normalizes bare builtin names, and MCP names are
// already fully qualified.
func bareToolNameForPrompt(name string) string {
	return strings.TrimPrefix(name, "builtin__")
}

// renderToolCatalog renders the compact group catalog appended to the
// system prompt. It names each group and its bare tool names — no
// schemas — so the model knows what activate_tools can load without
// paying for the schemas up front. Returns "" when there are no deferred
// groups (nothing to advertise).
func renderToolCatalog(deferred []agentcore.Tool) string {
	if len(deferred) == 0 {
		return ""
	}
	groups := groupDeferred(deferred)
	names := make([]string, 0, len(groups))
	for n := range groups {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	b.WriteString("Some tool groups are loaded on demand to keep this conversation lightweight. ")
	b.WriteString("Before using a tool from a deferred group, call activate_tools with {\"groups\":[\"<group>\"]} (or [\"all\"]). Activated tools are callable for the rest of this turn.")
	b.WriteString("\nDeferred groups:")
	for _, n := range names {
		tools := groups[n]
		bare := make([]string, 0, len(tools))
		for _, t := range tools {
			bare = append(bare, bareToolNameForPrompt(t.Name))
		}
		sort.Strings(bare)
		fmt.Fprintf(&b, "\n- %s (%d tools): %s", n, len(tools), strings.Join(bare, ", "))
	}
	return b.String()
}

// roleAllowedTools returns the FULL, role-allowed tool set for this
// agent's user: builtin tools (as registered) plus every pool tool built
// from its authoritative definition (each MCP server is one deferred
// group). This is the single construction source — the turn partition
// (Chat), the activation handler, and the prompt catalog all derive from
// it, so no lossy second reconstruction can drift from the real
// definitions.
func (a *Agent) roleAllowedTools() []agentcore.Tool {
	var tools []agentcore.Tool
	for _, t := range a.builtinTools {
		if t.AllowedForRole(a.user.Role) {
			tools = append(tools, t)
		}
	}
	if a.pool != nil {
		for _, info := range a.pool.ListToolInfos() {
			t := agentcore.Tool{
				Name:        info.Name,
				Description: info.Description,
				InputSchema: info.InputSchema,
				Source:      "mcp",
				ServerName:  info.ServerName,
				Group:       mcpGroupFor(info.ServerName),
				Roles:       nil, // pool MCP tools carry no per-role restriction
				ReadOnly:    info.ReadOnly,
				ScanTarget:  info.ScanTarget,
			}
			if t.AllowedForRole(a.user.Role) {
				tools = append(tools, t)
			}
		}
	}
	return tools
}

// roleAllowedDeferredTools returns the subset of roleAllowedTools that
// carries a Group — the tools activation can load on demand.
func (a *Agent) roleAllowedDeferredTools() []agentcore.Tool {
	var deferred []agentcore.Tool
	for _, t := range a.roleAllowedTools() {
		if t.Group != "" {
			deferred = append(deferred, t)
		}
	}
	return deferred
}

// toolGroupCatalog renders the system-prompt catalog of deferred groups,
// or "" when no group is deferred for this user.
func (a *Agent) toolGroupCatalog() string {
	return renderToolCatalog(a.roleAllowedDeferredTools())
}

// handleActivateTools activates the requested deferred groups on the live
// turn: every role-allowed tool of each named group is appended to
// turn.Tools (unless already offered), so the tool loop's next iteration
// offers them within this same turn. Candidates are computed from the
// agent's own tool set AFTER the role gate — activation can never widen
// what a role may call, and the per-call OPA tool_policy gate still
// evaluates each activated tool individually.
//
// turn == nil (e.g. the subagent dispatch path) is refused honestly.
func (a *Agent) handleActivateTools(turn *agentcore.Turn, args map[string]any) (string, error) {
	if turn == nil {
		return "", fmt.Errorf("activate_tools is not available in this context")
	}
	groups, err := parseActivateGroups(args)
	if err != nil {
		return "", err
	}
	available := groupDeferred(a.roleAllowedDeferredTools())
	if len(available) == 0 {
		return "", fmt.Errorf("no deferred tool groups are available")
	}

	offer := func(t agentcore.Tool) {
		turn.Tools = append(turn.Tools, t)
	}
	already := make(map[string]bool, len(turn.Tools))
	for _, t := range turn.Tools {
		already[t.Name] = true
	}

	// offered counts only newly appended tools: the activation reply must
	// be honest about what actually changed this turn.
	offered := 0
	var activated []string
	if len(groups) == 1 && groups[0] == ActivateAllGroups {
		for _, name := range sortedGroupNames(available) {
			for _, t := range available[name] {
				if !already[t.Name] {
					already[t.Name] = true
					offer(t)
					offered++
				}
			}
			activated = append(activated, name)
		}
	} else {
		for _, g := range groups {
			tools, ok := available[g]
			if !ok {
				return "", fmt.Errorf("unknown tool group %q; available groups: %s",
					g, strings.Join(sortedGroupNames(available), ", "))
			}
			for _, t := range tools {
				if !already[t.Name] {
					already[t.Name] = true
					offer(t)
					offered++
				}
			}
			activated = append(activated, g)
		}
	}
	if offered == 0 {
		return "all requested groups are already active this turn", nil
	}
	return fmt.Sprintf("Activated group(s): %s. The tools are now callable for the rest of this turn.",
		strings.Join(activated, ", ")), nil
}

// activateDeferredByName is the ToolLoopDeps.ActivateDeferred hook: a
// direct call to a deferred tool (the model read its name in the catalog
// and skipped activate_tools) implicitly activates it on the live turn.
// Both the bare and builtin__-prefixed spellings are tried. The tool must
// pass the role gate first (roleAllowedDeferredTools), so implicit
// activation can never widen what a role may call. Returns false when the
// name matches nothing this role may use — the standard denial path then
// runs unchanged.
func (a *Agent) activateDeferredByName(turn *agentcore.Turn, name string) (string, bool) {
	if turn == nil {
		return "", false
	}
	already := make(map[string]bool, len(turn.Tools))
	for _, t := range turn.Tools {
		already[t.Name] = true
	}
	// One pool walk per call, not per candidate spelling.
	deferred := a.roleAllowedDeferredTools()
	for _, candidate := range []string{name, "builtin__" + name} {
		for _, t := range deferred {
			if t.Name != candidate || already[t.Name] {
				continue
			}
			turn.Tools = append(turn.Tools, t)
			return t.Name, true
		}
	}
	return "", false
}

// sortedGroupNames returns the group names of a grouping in stable order.
func sortedGroupNames(groups map[string][]agentcore.Tool) []string {
	names := make([]string, 0, len(groups))
	for n := range groups {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// parseActivateGroups extracts the requested group names from the tool
// call arguments. Accepts a JSON array of strings or a single string;
// empty/missing arguments are an honest error, never a silent no-op.
func parseActivateGroups(args map[string]any) ([]string, error) {
	switch v := args["groups"].(type) {
	case []string:
		if len(v) == 0 {
			return nil, fmt.Errorf("activate_tools requires at least one group name")
		}
		return v, nil
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok || strings.TrimSpace(s) == "" {
				continue
			}
			out = append(out, s)
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("activate_tools requires at least one group name")
		}
		return out, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return nil, fmt.Errorf("activate_tools requires at least one group name")
		}
		return []string{v}, nil
	default:
		return nil, fmt.Errorf("activate_tools requires a \"groups\" argument")
	}
}
