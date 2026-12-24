package subagent

import (
	"fmt"
	"strings"

	"github.com/famclaw/famclaw/internal/llm"
)

// Preset names accepted on the spawn_agent tool.
const (
	PresetResearch    = "research"
	PresetBrowserTask = "browser_task"
)

// browserToolPrefix is the bare-name prefix shared by every browser_*
// builtin (browser_navigate, browser_click, ...). The browser_task preset
// enumerates the browser tools that actually exist in the parent's builtin
// defs rather than hardcoding names, so a new browser tool is picked up
// automatically.
const browserToolPrefix = "browser_"

// browserTaskExtraTools are the non-browser tools the browser_task preset
// adds on top of the browser_* family.
var browserTaskExtraTools = []string{"web_search", "file_write", "send_file"}

// browserTaskSafetyDirective is appended to the subagent's system prompt
// when the browser_task preset is used: purchases and checkouts must stop
// for human approval instead of being completed by the subagent.
const browserTaskSafetyDirective = "SAFETY RULE: ALWAYS pause before payment or final " +
	"checkout submit. Take a browser_screenshot, send it with the exact total via " +
	"send_file, and ask the user for approval before proceeding. Never complete a " +
	"purchase, booking, or checkout on your own."

// presetToolLists maps each preset name to its curated builtin tool
// allowlist (bare names; filterBuiltinDefs matches both bare and
// "builtin__"-namespaced forms). The browser_task preset's browser_* tools
// are resolved dynamically against the parent's defs — see presetTools.
var presetToolLists = map[string][]string{
	PresetResearch: {
		"web_search",
		"web_fetch",
		"browser_navigate",
		"browser_snapshot",
		"browser_extract",
		"file_write",
		"send_file",
	},
}

// presetTools resolves a preset name to a tool allowlist. "research" is a
// fixed curated list; "browser_task" is every browser_* tool present in
// defs plus the fixed non-browser extras. An unknown (or empty) preset is
// an error listing the valid names, so a typo never silently spawns a
// zero-tool subagent. DenyTools is NOT subtracted here: the allow/deny
// filters in Execute apply cfg.DenyTools uniformly after expansion.
func presetTools(preset string, defs []llm.ToolDef) ([]string, error) {
	if fixed, ok := presetToolLists[preset]; ok {
		out := make([]string, len(fixed))
		copy(out, fixed)
		return out, nil
	}
	if preset == PresetBrowserTask {
		seen := make(map[string]bool, len(defs))
		var out []string
		for _, def := range defs {
			name := strings.TrimPrefix(def.Function.Name, "builtin__")
			if strings.HasPrefix(name, browserToolPrefix) && !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
		out = append(out, browserTaskExtraTools...)
		return out, nil
	}
	return nil, fmt.Errorf("unknown subagent preset %q (valid: %s, %s)", preset, PresetResearch, PresetBrowserTask)
}

// presetDirective returns the extra system-prompt text a preset contributes
// ("" for presets without one).
func presetDirective(preset string) string {
	if preset == PresetBrowserTask {
		return browserTaskSafetyDirective
	}
	return ""
}
