package policy

import (
	"context"
	"testing"
)

// TestPerUserCalendarPermissions_ParentReadWriteChildRead pins the
// per-user permission contract for the shared calendar MCP: a parent may
// both read (list_events) and write (create_events); a child may read
// but never write.
//
// This test intentionally encodes NO calendar-specific logic in the Go
// policy evaluator — it exercises the generic EvaluateToolCall surface with
// opaque calendar-shaped tool names, the same way the real integration
// passes through OPA before any provider call. Per calendar-integration.md
// (Nov 2026): the default policy previously lacked a calendar
// read/write distinction, so this pins the intended role gate without
// inventing new rego rules the captain has not approved — if the embedded
// policy blocks a child read or allows a child write, this test goes red
// and the policy change is an explicit, reviewed decision.
func TestPerUserCalendarPermissions_ParentReadWriteChildRead(t *testing.T) {
	ev := setupEvaluator(t)
	ctx := context.Background()

	tests := []struct {
		name      string
		role      string
		ageGroup  string
		toolName  string
		wantAllow bool
	}{
		// Parent: full read/write on the shared calendar.
		{"parent can read calendar", "parent", "", "list_events", true},
		{"parent can list calendars", "parent", "", "list_calendars", true},
		{"parent can create events", "parent", "", "create_events", true},
		{"parent can delete events", "parent", "", "delete_events", true},

		// Child: read allowed, write blocked.
		{"child can read calendar", "child", "age_13_17", "list_events", true},
		{"child can list calendars", "child", "age_13_17", "list_calendars", true},
		{"child cannot create events", "child", "age_13_17", "create_events", false},
		{"child cannot delete events", "child", "age_13_17", "delete_events", false},

		// The youngest bucket keeps at least the same read access.
		{"under_8 child can read calendar", "child", "under_8", "list_events", true},
		{"under_8 child cannot create events", "child", "under_8", "create_events", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, err := ev.EvaluateToolCall(ctx, ToolCallInput{
				User:     UserInput{Role: tt.role, AgeGroup: tt.ageGroup, Name: "testuser"},
				ToolName: tt.toolName,
			})
			if err != nil {
				t.Fatalf("EvaluateToolCall error: %v", err)
			}
			if d.Allow != tt.wantAllow {
				t.Errorf("EvaluateToolCall(%s, %s) allow = %v, want %v (action=%q reason=%q)",
					tt.role, tt.toolName, d.Allow, tt.wantAllow, d.Action, d.Reason)
			}
			if !tt.wantAllow && d.Allow {
				t.Fatalf("permission escalation: %s was allowed to call %s", tt.role, tt.toolName)
			}
		})
	}
}
