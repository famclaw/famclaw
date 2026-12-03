package todo

import (
	"testing"
)

func TestTool(t *testing.T) {
	tests := []struct {
		name         string
		allowedRoles []string
		wantName     string
		wantSource   string
		wantRoles    []string
		wantErr      func(t *testing.T, roles []string)
	}{
		{
			name:         "nil roles allows all",
			allowedRoles: nil,
			wantName:     "builtin__todo",
			wantSource:   "builtin",
			wantRoles:    nil,
		},
		{
			name:         "empty roles allows all",
			allowedRoles: []string{},
			wantName:     "builtin__todo",
			wantSource:   "builtin",
			wantRoles:    []string{},
		},
		{
			name:         "single role",
			allowedRoles: []string{"parent"},
			wantName:     "builtin__todo",
			wantSource:   "builtin",
			wantRoles:    []string{"parent"},
		},
		{
			name:         "multiple roles",
			allowedRoles: []string{"parent", "child"},
			wantName:     "builtin__todo",
			wantSource:   "builtin",
			wantRoles:    []string{"parent", "child"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool := Tool(tt.allowedRoles)

			if tool.Name != tt.wantName {
				t.Errorf("Name = %q, want %q", tool.Name, tt.wantName)
			}
			if tool.Source != tt.wantSource {
				t.Errorf("Source = %q, want %q", tool.Source, tt.wantSource)
			}
			if len(tool.Roles) != len(tt.wantRoles) {
				t.Errorf("Roles length = %d, want %d", len(tool.Roles), len(tt.wantRoles))
			}
			for i, r := range tt.wantRoles {
				if tool.Roles[i] != r {
					t.Errorf("Roles[%d] = %q, want %q", i, tool.Roles[i], r)
				}
			}
			if tool.Description == "" {
				t.Error("Description is empty, want non-empty")
			}
			if tool.InputSchema == nil {
				t.Fatal("InputSchema is nil, want non-nil")
			}
			// Verify schema structure
			if tool.InputSchema["type"] != "object" {
				t.Errorf("InputSchema type = %v, want object", tool.InputSchema["type"])
			}
			props, ok := tool.InputSchema["properties"].(map[string]any)
			if !ok {
				t.Fatal("InputSchema properties missing or wrong type")
			}
			if _, ok := props["action"]; !ok {
				t.Error("InputSchema missing 'action' property")
			}
			if _, ok := props["text"]; !ok {
				t.Error("InputSchema missing 'text' property")
			}
			if _, ok := props["id"]; !ok {
				t.Error("InputSchema missing 'id' property")
			}
			if _, ok := props["filter"]; !ok {
				t.Error("InputSchema missing 'filter' property")
			}
			req, ok := tool.InputSchema["required"].([]string)
			if !ok {
				t.Fatal("InputSchema required missing or wrong type")
			}
			if len(req) != 1 || req[0] != "action" {
				t.Errorf("required = %v, want [action]", req)
			}
		})
	}
}

func TestToolAllowedForRole(t *testing.T) {
	tests := []struct {
		name     string
		roles    []string
		role     string
		wantBool bool
	}{
		{
			name:     "nil roles allows any role",
			roles:    nil,
			role:     "child",
			wantBool: true,
		},
		{
			name:     "role in list",
			roles:    []string{"parent", "child"},
			role:     "child",
			wantBool: true,
		},
		{
			name:     "role not in list",
			roles:    []string{"parent"},
			role:     "child",
			wantBool: false,
		},
		{
			name:     "empty roles allows any role",
			roles:    []string{},
			role:     "grandparent",
			wantBool: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool := Tool(tt.roles)
			if got := tool.AllowedForRole(tt.role); got != tt.wantBool {
				t.Errorf("AllowedForRole(%q) = %v, want %v", tt.role, got, tt.wantBool)
			}
		})
	}
}
