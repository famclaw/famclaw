package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/skillbridge"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// newRecordsPool returns an in-process MCP pool exposing server
// "records" with a single record_lookup tool.
func newRecordsPool(t *testing.T) *mcp.Pool {
	t.Helper()
	pool := mcp.NewPool("", false, false)
	t.Cleanup(pool.StopAll)
	server := mcpserver.NewMCPServer("records", "1")
	server.AddTool(mcpgo.NewTool("record_lookup",
		mcpgo.WithDescription("look up records"),
		mcpgo.WithString("query", mcpgo.Required(), mcpgo.Description("search query")),
	), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultText("ok"), nil
	})
	if err := pool.RegisterInProcessServer("records", server); err != nil {
		t.Fatal(err)
	}
	return pool
}

func toolNames(tools []agentcore.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}
	return names
}

func TestPreactivateGroupsForSkills(t *testing.T) {
	t.Parallel()
	builtins := []agentcore.Tool{
		{Name: "builtin__get_family_state", Description: "d", InputSchema: map[string]any{"type": "object"}, Source: "builtin"},
		defTool("approve_request", "admin", []string{"parent"}),
		defTool("browser_navigate", "browser", nil),
	}
	parent := newDisclosureAgent(t, "parent", builtins, nil)
	child := newDisclosureAgent(t, "age_8_12", builtins, nil)

	t.Run("skill name matches mcp-prefixed group", func(t *testing.T) {
		parent.pool = newRecordsPool(t)
		turn := &agentcore.Turn{User: parent.user}
		activated := preactivateGroupsForSkills(turn, deferredFor(parent, turn),
			[]*skillbridge.Skill{{Name: "records"}})
		if len(activated) != 1 || activated[0] != "mcp:records" {
			t.Fatalf("activated = %v, want [mcp:records]", activated)
		}
		if !hasToolName(toolNames(turn.Tools), "record_lookup") {
			t.Errorf("turn.Tools = %v, want record_lookup offered", toolNames(turn.Tools))
		}
	})

	t.Run("skill name matches exact group name", func(t *testing.T) {
		turn := &agentcore.Turn{User: parent.user}
		activated := preactivateGroupsForSkills(turn, deferredFor(parent, turn),
			[]*skillbridge.Skill{{Name: "admin"}})
		if len(activated) != 1 || activated[0] != "admin" {
			t.Fatalf("activated = %v, want [admin]", activated)
		}
		if !hasToolName(toolNames(turn.Tools), "builtin__approve_request") {
			t.Errorf("turn.Tools = %v, want builtin__approve_request offered", toolNames(turn.Tools))
		}
	})

	t.Run("child role cannot be widened by a skill", func(t *testing.T) {
		turn := &agentcore.Turn{User: child.user}
		activated := preactivateGroupsForSkills(turn, deferredFor(child, turn),
			[]*skillbridge.Skill{{Name: "admin"}})
		if len(activated) != 0 {
			t.Fatalf("activated = %v, want none (admin group is parent-only)", activated)
		}
		if hasToolName(toolNames(turn.Tools), "approve_request") {
			t.Errorf("child turn gained parent-only tool: %v", toolNames(turn.Tools))
		}
	})

	t.Run("no skills or no deferred groups is a no-op", func(t *testing.T) {
		turn := &agentcore.Turn{User: parent.user}
		if got := preactivateGroupsForSkills(turn, deferredFor(parent, turn), nil); len(got) != 0 {
			t.Errorf("nil skills activated %v", got)
		}
		turn2 := &agentcore.Turn{User: parent.user}
		if got := preactivateGroupsForSkills(turn2, nil, []*skillbridge.Skill{{Name: "admin"}}); len(got) != 0 {
			t.Errorf("nil deferred activated %v", got)
		}
	})

	t.Run("matching is case- and whitespace-insensitive", func(t *testing.T) {
		turn := &agentcore.Turn{User: parent.user}
		activated := preactivateGroupsForSkills(turn, deferredFor(parent, turn),
			[]*skillbridge.Skill{{Name: "  RECORDS "}})
		if len(activated) != 1 || activated[0] != "mcp:records" {
			t.Fatalf("activated = %v, want [mcp:records]", activated)
		}
		if !hasToolName(toolNames(turn.Tools), "record_lookup") {
			t.Errorf("turn.Tools = %v, want record_lookup offered", toolNames(turn.Tools))
		}
	})

	t.Run("skill matching nothing is a no-op", func(t *testing.T) {
		turn := &agentcore.Turn{User: parent.user}
		got := preactivateGroupsForSkills(turn, deferredFor(parent, turn),
			[]*skillbridge.Skill{{Name: "nonexistent"}})
		if len(got) != 0 {
			t.Fatalf("activated = %v, want none", got)
		}
	})

	t.Run("explicit activate_tools after pre-activation does not duplicate defs", func(t *testing.T) {
		turn := &agentcore.Turn{User: parent.user}
		preactivateGroupsForSkills(turn, deferredFor(parent, turn),
			[]*skillbridge.Skill{{Name: "records"}})
		out, err := parent.handleActivateTools(turn, deferredFor(parent, turn),
			map[string]any{"groups": []any{"mcp:records"}})
		if err != nil {
			t.Fatalf("handleActivateTools: %v", err)
		}
		if out != "all requested groups are already active this turn" {
			t.Errorf("out = %q, want the already-active notice", out)
		}
		count := 0
		for _, name := range toolNames(turn.Tools) {
			if name == "record_lookup" {
				count++
			}
		}
		if count != 1 {
			t.Errorf("record_lookup appears %d times in turn.Tools, want exactly 1", count)
		}
	})
}

// preactivateChatter records the wire definitions of each ChatWithTools
// call and calls record_lookup directly on the first iteration — the
// skill-matched pre-activation must already have offered it.
type preactivateChatter struct {
	calls    int
	defNames [][]string
}

func (m *preactivateChatter) Chat(_ context.Context, _ []llm.Message, _ float64, _ int, _ func(string)) (string, error) {
	return "", errors.New("Chat should not be called")
}
func (m *preactivateChatter) ChatMessage(_ context.Context, _ []llm.Message, _ float64, _ int) (*llm.Message, error) {
	return nil, errors.New("ChatMessage should not be called")
}
func (m *preactivateChatter) ChatSync(_ context.Context, _ []llm.Message, _ float64, _ int) (string, error) {
	return "", errors.New("ChatSync should not be called")
}
func (m *preactivateChatter) ChatWithTools(_ context.Context, _ []llm.Message, _ float64, _ int, defs []llm.ToolDef) (*llm.Message, error) {
	m.calls++
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Function.Name)
	}
	m.defNames = append(m.defNames, names)
	if m.calls == 1 {
		return &llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID:       "call_records",
			Function: llm.ToolCallFunction{Name: "record_lookup", Arguments: map[string]any{"query": "q"}},
		}}}, nil
	}
	return &llm.Message{Role: "assistant", Content: "looked up"}, nil
}

// TestChatSkillMatchedGroupPrepared is the end-to-end issue #550 fix: a
// skill whose name matches a deferred MCP group pre-activates it, so the
// FIRST wire call already offers the group's tools and a direct call runs
// without any activate_tools round-trip.
func TestChatSkillMatchedGroupPrepared(t *testing.T) {
	t.Parallel()
	mock := &preactivateChatter{}
	a := newDisclosureAgent(t, "parent", []agentcore.Tool{
		{Name: "builtin__get_family_state", Description: "d", InputSchema: map[string]any{"type": "object"}, Source: "builtin"},
	}, mock)
	a.pool = newRecordsPool(t)
	a.skillResolver = func() []*skillbridge.Skill {
		return []*skillbridge.Skill{{Name: "records", Description: "records skill"}}
	}

	resp, err := a.Chat(context.Background(), "look up my records", nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "looked up" {
		t.Errorf("resp.Content = %q, want %q", resp.Content, "looked up")
	}
	if len(mock.defNames) == 0 {
		t.Fatal("ChatWithTools was never called")
	}
	if !hasToolName(mock.defNames[0], "record_lookup") {
		t.Errorf("first wire call did not offer pre-activated record_lookup: %v", mock.defNames[0])
	}
}
