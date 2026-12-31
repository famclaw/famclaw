package browser

import "testing"

// TestToolsReadOnlyDeclarations pins which browser tools are declared
// read-only. Observation-only tools (snapshot, wait_for, extract, screenshot)
// must be ReadOnly so the tool loop's same-turn mutation idempotency guard
// (issue #578) exempts legitimate repeats and their failures never warn about
// state changes. Page-mutating actions stay conservatively mutating.
func TestToolsReadOnlyDeclarations(t *testing.T) {
	tools := Tools([]string{"parent"})
	byName := make(map[string]bool, len(tools))
	for _, tl := range tools {
		byName[tl.Name] = tl.ReadOnly
	}
	cases := []struct {
		name string
		want bool
	}{
		{"builtin__browser_navigate", false},
		{"builtin__browser_snapshot", true},
		{"builtin__browser_click", false},
		{"builtin__browser_fill", false},
		{"builtin__browser_select", false},
		{"builtin__browser_press_key", false},
		{"builtin__browser_wait_for", true},
		{"builtin__browser_extract", true},
		{"builtin__browser_screenshot", true},
		{"builtin__browser_fill_form", false},
		{"builtin__browser_done", false},
	}
	for _, tc := range cases {
		got, ok := byName[tc.name]
		if !ok {
			t.Errorf("tool %q not declared by Tools()", tc.name)
			continue
		}
		if got != tc.want {
			t.Errorf("%s ReadOnly = %v, want %v", tc.name, got, tc.want)
		}
	}
	if len(tools) != len(cases) {
		t.Errorf("Tools() declared %d tools, want %d", len(tools), len(cases))
	}
}
