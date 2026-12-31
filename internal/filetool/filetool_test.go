package filetool

import (
	"reflect"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/agentcore"
)

func TestToolDefinitions(t *testing.T) {
	tests := []struct {
		name         string
		tool         agentcore.Tool
		wantName     string
		wantSource   string
		wantReadOnly bool
		wantRoles    []string
		wantProps    []string
		wantRequired []string
	}{
		{
			name:         "file_read",
			tool:         FileReadTool(),
			wantName:     "builtin__file_read",
			wantSource:   "builtin",
			wantReadOnly: true,
			wantRoles:    []string{"parent", "child"},
			wantProps:    []string{"path"},
			wantRequired: []string{"path"},
		},
		{
			name:         "file_write",
			tool:         FileWriteTool(),
			wantName:     "builtin__file_write",
			wantSource:   "builtin",
			wantReadOnly: false,
			wantRoles:    []string{"parent", "child"},
			wantProps:    []string{"path", "content"},
			wantRequired: []string{"path", "content"},
		},
		{
			name:         "file_stat",
			tool:         FileStatTool(),
			wantName:     "builtin__file_stat",
			wantSource:   "builtin",
			wantReadOnly: true,
			wantRoles:    []string{"parent", "child"},
			wantProps:    []string{"path"},
			wantRequired: []string{"path"},
		},
		{
			name:         "file_list",
			tool:         FileListTool(),
			wantName:     "builtin__file_list",
			wantSource:   "builtin",
			wantReadOnly: true,
			wantRoles:    []string{"parent", "child"},
			wantProps:    []string{"path"},
			wantRequired: []string{"path"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.tool.Name != tt.wantName {
				t.Errorf("Name = %q, want %q", tt.tool.Name, tt.wantName)
			}
			if tt.tool.Source != tt.wantSource {
				t.Errorf("Source = %q, want %q", tt.tool.Source, tt.wantSource)
			}
			if tt.tool.ReadOnly != tt.wantReadOnly {
				t.Errorf("ReadOnly = %v, want %v", tt.tool.ReadOnly, tt.wantReadOnly)
			}
			if !reflect.DeepEqual(tt.tool.Roles, tt.wantRoles) {
				t.Errorf("Roles = %v, want %v", tt.tool.Roles, tt.wantRoles)
			}
			if tt.tool.Description == "" {
				t.Error("Description is empty")
			}

			schema := tt.tool.InputSchema
			if schema["type"] != "object" {
				t.Errorf("schema type = %v, want %q", schema["type"], "object")
			}

			props, ok := schema["properties"].(map[string]any)
			if !ok {
				t.Fatal("schema missing 'properties'")
			}
			for _, p := range tt.wantProps {
				if _, ok := props[p]; !ok {
					t.Errorf("schema properties missing %q", p)
				}
			}

			req, ok := schema["required"].([]string)
			if !ok {
				t.Fatal("schema missing 'required'")
			}
			if !reflect.DeepEqual(req, tt.wantRequired) {
				t.Errorf("required = %v, want %v", req, tt.wantRequired)
			}

			if pp, ok := props["path"].(map[string]any); !ok || pp["type"] != "string" {
				t.Error("path property missing or not type string")
			}
		})
	}
}

func TestAllowedForRole(t *testing.T) {
	tests := []struct {
		tool      agentcore.Tool
		role      string
		wantAllow bool
	}{
		{FileReadTool(), "parent", true},
		{FileReadTool(), "child", true},
		{FileReadTool(), "admin", false},
		{FileReadTool(), "", false},
		{FileWriteTool(), "parent", true},
		{FileWriteTool(), "child", true},
		{FileWriteTool(), "admin", false},
		{FileWriteTool(), "", false},
		{FileStatTool(), "parent", true},
		{FileStatTool(), "child", true},
		{FileStatTool(), "admin", false},
		{FileStatTool(), "", false},
		{FileListTool(), "parent", true},
		{FileListTool(), "child", true},
		{FileListTool(), "admin", false},
		{FileListTool(), "", false},
	}

	for _, tt := range tests {
		t.Run(tt.tool.Name+"_"+tt.role, func(t *testing.T) {
			if got := tt.tool.AllowedForRole(tt.role); got != tt.wantAllow {
				t.Errorf("AllowedForRole(%q) = %v, want %v", tt.role, got, tt.wantAllow)
			}
		})
	}
}

func TestFileWriteToolContentProperty(t *testing.T) {
	tool := FileWriteTool()
	props, _ := tool.InputSchema["properties"].(map[string]any)
	content, ok := props["content"].(map[string]any)
	if !ok {
		t.Fatal("content property missing")
	}
	if content["type"] != "string" {
		t.Errorf("content type = %v, want string", content["type"])
	}
	if content["description"] == "" {
		t.Error("content description is empty")
	}
}

func TestFileListToolEmptyPathDescription(t *testing.T) {
	tool := FileListTool()
	props, _ := tool.InputSchema["properties"].(map[string]any)
	path, ok := props["path"].(map[string]any)
	if !ok {
		t.Fatal("path property missing")
	}
	desc, _ := path["description"].(string)
	if !strings.Contains(desc, "Empty") {
		t.Errorf("path description should mention empty string behavior, got: %q", desc)
	}
}
