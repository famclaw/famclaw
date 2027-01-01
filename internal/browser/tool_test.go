package browser

import "testing"

// TestToolsFlagDeclarations pins which browser tools are declared read-only
// and which are declared repeatable. Observation-only tools (snapshot,
// wait_for, extract, screenshot) must be ReadOnly so the tool loop's
// same-turn mutation idempotency guard (issue #578) exempts legitimate
// repeats and their failures never warn about state changes. Page-mutating
// actions stay conservatively mutating; press_key and navigate are additionally
// Repeatable — identical key presses (ArrowDown to scroll, Tab to walk fields)
// and revisiting a URL already visited this turn (A→B→A) are legitimate
// intent within one turn — while a repeated identical click or submit can
// double-perform the action.
func TestToolsFlagDeclarations(t *testing.T) {
	tools := Tools([]string{"parent"})
	byName := make(map[string]bool, len(tools))
	byRepeatable := make(map[string]bool, len(tools))
	for _, tl := range tools {
		byName[tl.Name] = tl.ReadOnly
		byRepeatable[tl.Name] = tl.Repeatable
	}
	cases := []struct {
		name       string
		want       bool
		wantRepeat bool
	}{
		{"builtin__browser_navigate", false, true},
		{"builtin__browser_snapshot", true, false},
		{"builtin__browser_click", false, false},
		{"builtin__browser_fill", false, false},
		{"builtin__browser_select", false, false},
		{"builtin__browser_press_key", false, true},
		{"builtin__browser_wait_for", true, false},
		{"builtin__browser_extract", true, false},
		{"builtin__browser_screenshot", true, false},
		{"builtin__browser_fill_form", false, false},
		{"builtin__browser_done", false, false},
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
		if gotRepeat := byRepeatable[tc.name]; gotRepeat != tc.wantRepeat {
			t.Errorf("%s Repeatable = %v, want %v", tc.name, gotRepeat, tc.wantRepeat)
		}
	}
	if len(tools) != len(cases) {
		t.Errorf("Tools() declared %d tools, want %d", len(tools), len(cases))
	}
}
