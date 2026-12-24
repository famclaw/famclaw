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

// browserTaskReadOnlyTools enumerates the browser_* builtins the
// browser_task preset grants. Mutating browser actions (browser_click,
// browser_fill, browser_fill_form, browser_select, browser_press_key,
// browser_done) are deliberately excluded: the preset must not be able to
// complete a checkout on its own, so an interaction step requires the parent
// to pass those tools explicitly via `tools`.
var browserTaskReadOnlyTools = map[string]bool{
	"browser_navigate":   true,
	"browser_snapshot":   true,
	"browser_extract":    true,
	"browser_wait_for":   true,
	"browser_screenshot": true,
}

// browserTaskExtraTools are the non-browser tools the browser_task preset
// adds on top of the browser_* family.
var browserTaskExtraTools = []string{"web_search", "file_write", "send_file"}

// browserTaskSafetyDirective is appended to the subagent's system prompt
// when the browser_task preset is used: the preset is read-only, so the
// subagent must report interaction needs instead of attempting them.
const browserTaskSafetyDirective = "SAFETY RULE: this browser_task preset is " +
	"read-only — you can navigate, snapshot, extract, wait_for, and screenshot " +
	"pages, but you CANNOT fill forms, click, or submit anything. If the task " +
	"requires interaction or completion of a purchase, booking, or checkout, " +
	"report the exact action needed and STOP. Never attempt to complete a " +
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

// validatePreset checks a preset name without touching deps. It is called
// unconditionally (even when an explicit tools list is supplied) so a typo'd
// name is always rejected, while availability guards like "no browser_* tools"
// only fire when the preset actually expands (see presetTools).
func validatePreset(preset string) error {
	if _, ok := presetToolLists[preset]; ok || preset == PresetBrowserTask {
		return nil
	}
	return fmt.Errorf("unknown subagent preset %q (valid: %s, %s)", preset, PresetResearch, PresetBrowserTask)
}

// presetTools resolves a preset name to a tool allowlist. "research" is a
// fixed curated list; "browser_task" is the read-only browser_* tools present
// in defs plus the fixed non-browser extras. An unknown (or empty) preset is
// an error listing the valid names, so a typo never silently spawns a
// zero-tool subagent — and neither does a browser_task with no browser tools
// available (browser tooling disabled). DenyTools is NOT subtracted here: the
// allow/deny filters in Execute apply cfg.DenyTools uniformly after expansion.
func presetTools(preset string, defs []llm.ToolDef) ([]string, error) {
	if err := validatePreset(preset); err != nil {
		return nil, err
	}
	if fixed, ok := presetToolLists[preset]; ok {
		out := make([]string, len(fixed))
		copy(out, fixed)
		return out, nil
	}
	seen := make(map[string]bool, len(defs))
	var out []string
	for _, def := range defs {
		name := strings.TrimPrefix(def.Function.Name, "builtin__")
		if browserTaskReadOnlyTools[name] && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("browser_task preset: no browser_* tools available (browser tooling disabled?)")
	}
	out = append(out, browserTaskExtraTools...)
	return out, nil
}

// presetDirective returns the extra system-prompt text a preset contributes
// ("" for presets without one).
func presetDirective(preset string) string {
	if preset == PresetBrowserTask {
		return browserTaskSafetyDirective
	}
	return ""
}
