package agent

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/agent/tools/admin"
	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/classifier"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/policy"
	"github.com/famclaw/famclaw/internal/store"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// defTool is a test tool constructor with an explicit group.
func defTool(name, group string, roles []string) agentcore.Tool {
	return agentcore.Tool{
		Name:        "builtin__" + name,
		Description: name + " desc",
		InputSchema: map[string]any{"type": "object"},
		Source:      "builtin",
		Roles:       roles,
		Group:       group,
	}
}

func TestPartitionTools(t *testing.T) {
	t.Parallel()
	tools := []agentcore.Tool{
		{Name: "builtin__web_search"},
		defTool("approve_request", "admin", []string{"parent"}),
		defTool("browser_navigate", "browser", nil),
		{Name: "builtin__get_family_state"},
		defTool("calendar_list", "mcp:calendar", nil),
	}
	core, deferred := partitionTools(tools)
	if len(core) != 2 {
		t.Fatalf("core = %d tools, want 2 (web_search, get_family_state)", len(core))
	}
	if len(deferred) != 3 {
		t.Fatalf("deferred = %d tools, want 3", len(deferred))
	}
	for _, ttool := range core {
		if ttool.Group != "" {
			t.Errorf("core tool %q carries group %q", ttool.Name, ttool.Group)
		}
	}
}

func TestParseActivateGroups(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		args    map[string]any
		want    []string
		wantErr bool
	}{
		{name: "json array", args: map[string]any{"groups": []any{"admin", "browser"}}, want: []string{"admin", "browser"}},
		{name: "typed slice", args: map[string]any{"groups": []string{"all"}}, want: []string{"all"}},
		{name: "single string", args: map[string]any{"groups": "admin"}, want: []string{"admin"}},
		{name: "missing", args: map[string]any{}, wantErr: true},
		{name: "empty array", args: map[string]any{"groups": []any{}}, wantErr: true},
		{name: "blank string", args: map[string]any{"groups": "  "}, wantErr: true},
		{name: "wrong type", args: map[string]any{"groups": 42}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseActivateGroups(tc.args)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseActivateGroups(%v) = %v, want error", tc.args, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseActivateGroups(%v): %v", tc.args, err)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Fatalf("parseActivateGroups(%v) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}

func TestRenderToolCatalog(t *testing.T) {
	t.Parallel()
	if got := renderToolCatalog(nil); got != "" {
		t.Fatalf("renderToolCatalog(nil) = %q, want empty", got)
	}
	catalog := renderToolCatalog([]agentcore.Tool{
		defTool("approve_request", "admin", nil),
		defTool("browser_navigate", "browser", nil),
		{Name: "mcp__calendar__list", Group: "mcp:calendar"},
	})
	for _, want := range []string{"admin", "approve_request", "browser", "browser_navigate", "mcp:calendar", "activate_tools"} {
		if !strings.Contains(catalog, want) {
			t.Errorf("catalog missing %q:\n%s", want, catalog)
		}
	}
}

func TestMCPGroupFor(t *testing.T) {
	t.Parallel()
	tests := []struct{ server, want string }{
		{"calendar", "mcp:calendar"},
		{"", ""},
		{"   ", ""},
	}
	for _, tc := range tests {
		if got := mcpGroupFor(tc.server); got != tc.want {
			t.Errorf("mcpGroupFor(%q) = %q, want %q", tc.server, got, tc.want)
		}
	}
}

func TestAdminDefinitionsAreGrouped(t *testing.T) {
	t.Parallel()
	defs := admin.AllDefinitions()
	if len(defs) == 0 {
		t.Fatal("admin.AllDefinitions() returned no tools")
	}
	for _, d := range defs {
		if d.Group != "admin" {
			t.Errorf("admin tool %q has group %q, want %q", d.Name, d.Group, "admin")
		}
	}
}

func newDisclosureAgent(t *testing.T, role string, builtins []agentcore.Tool, chatter llm.Chatter) *Agent {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ev, err := policy.NewEvaluator("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		LLM: config.LLMConfig{Temperature: 0.7, MaxResponseTokens: 100},
		Users: []config.UserConfig{
			{Name: "tester", DisplayName: "Tester", Role: role},
		},
	}
	a, err := NewAgent(&cfg.Users[0], cfg, chatter, ev, classifier.New(), db, AgentDeps{
		BuiltinTools: builtins,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	return a
}

func deferredFor(a *Agent, _ *agentcore.Turn) []agentcore.Tool {
	_, deferred := partitionTools(a.roleAllowedTools())
	return deferred
}

func TestHandleActivateTools(t *testing.T) {
	t.Parallel()
	builtins := []agentcore.Tool{
		{Name: "builtin__get_family_state", Description: "d", InputSchema: map[string]any{"type": "object"}, Source: "builtin"},
		defTool("approve_request", "admin", []string{"parent"}),
		defTool("browser_navigate", "browser", nil),
	}
	a := newDisclosureAgent(t, "parent", builtins, nil)

	t.Run("activates named group onto the turn", func(t *testing.T) {
		turn := &agentcore.Turn{User: a.user, Tools: []agentcore.Tool{{Name: "builtin__get_family_state"}}}
		out, err := a.handleActivateTools(turn, deferredFor(a, turn), map[string]any{"groups": []any{"admin"}})
		if err != nil {
			t.Fatalf("handleActivateTools: %v", err)
		}
		if !strings.Contains(out, "admin") {
			t.Errorf("output %q does not confirm activation", out)
		}
		found := false
		for _, tl := range turn.Tools {
			if tl.Name == "builtin__approve_request" {
				found = true
			}
		}
		if !found {
			t.Errorf("turn.Tools after activation = %v, want builtin__approve_request", turn.Tools)
		}
	})

	t.Run("activates all groups", func(t *testing.T) {
		turn := &agentcore.Turn{User: a.user}
		if _, err := a.handleActivateTools(turn, deferredFor(a, turn), map[string]any{"groups": []any{ActivateAllGroups}}); err != nil {
			t.Fatalf("handleActivateTools(all): %v", err)
		}
		names := make(map[string]bool)
		for _, tl := range turn.Tools {
			names[tl.Name] = true
		}
		if !names["builtin__approve_request"] || !names["builtin__browser_navigate"] {
			t.Errorf("turn.Tools = %v, want both admin and browser tools", turn.Tools)
		}
	})

	t.Run("already-active group is reported honestly", func(t *testing.T) {
		turn := &agentcore.Turn{User: a.user}
		if _, err := a.handleActivateTools(turn, deferredFor(a, turn), map[string]any{"groups": []any{"admin"}}); err != nil {
			t.Fatalf("first activation: %v", err)
		}
		out, err := a.handleActivateTools(turn, deferredFor(a, turn), map[string]any{"groups": []any{"admin"}})
		if err != nil {
			t.Fatalf("second activation: %v", err)
		}
		if out != "all requested groups are already active this turn" {
			t.Errorf("out = %q, want the already-active notice", out)
		}
	})

	t.Run("unknown group is an honest error", func(t *testing.T) {
		turn := &agentcore.Turn{User: a.user}
		_, err := a.handleActivateTools(turn, deferredFor(a, turn), map[string]any{"groups": []any{"nope"}})
		if err == nil || !strings.Contains(err.Error(), "unknown tool group") {
			t.Fatalf("err = %v, want unknown tool group", err)
		}
	})

	t.Run("mixed valid+unknown group fails atomically", func(t *testing.T) {
		turn := &agentcore.Turn{User: a.user}
		_, err := a.handleActivateTools(turn, deferredFor(a, turn), map[string]any{"groups": []any{"admin", "nope"}})
		if err == nil || !strings.Contains(err.Error(), "unknown tool group") {
			t.Fatalf("err = %v, want unknown tool group", err)
		}
		for _, tl := range turn.Tools {
			if tl.Name == "builtin__approve_request" {
				t.Error("valid group was appended before the unknown-group error; activation is not atomic")
			}
		}
	})

	t.Run("all branch reports only groups that changed", func(t *testing.T) {
		turn := &agentcore.Turn{User: a.user}
		if _, err := a.handleActivateTools(turn, deferredFor(a, turn), map[string]any{"groups": []any{"admin"}}); err != nil {
			t.Fatalf("first activation: %v", err)
		}
		out, err := a.handleActivateTools(turn, deferredFor(a, turn), map[string]any{"groups": []any{ActivateAllGroups}})
		if err != nil {
			t.Fatalf("all activation: %v", err)
		}
		if !strings.Contains(out, "browser") || strings.Contains(out, "admin") {
			t.Errorf("out = %q, want only the newly changed group (browser)", out)
		}
	})

	t.Run("nil turn refuses", func(t *testing.T) {
		if _, err := a.handleActivateTools(nil, nil, map[string]any{"groups": []any{"admin"}}); err == nil {
			t.Fatal("expected error for nil turn")
		}
	})

	t.Run("child role cannot activate parent-only group", func(t *testing.T) {
		kid := newDisclosureAgent(t, "age_8_12", builtins, nil)
		turn := &agentcore.Turn{User: kid.user}
		_, err := kid.handleActivateTools(turn, deferredFor(kid, turn), map[string]any{"groups": []any{"admin"}})
		if err == nil {
			t.Fatal("expected child to be unable to activate admin group")
		}
	})

	t.Run("no deferred groups is an honest error", func(t *testing.T) {
		// A child never receives the parent-only admin set, so an agent
		// wired with only core builtins has no deferred groups at all.
		a2 := newDisclosureAgent(t, "age_8_12", []agentcore.Tool{
			{Name: "builtin__get_family_state", Description: "d", InputSchema: map[string]any{"type": "object"}, Source: "builtin"},
		}, nil)
		turn := &agentcore.Turn{User: a2.user}
		if _, err := a2.handleActivateTools(turn, deferredFor(a2, turn), map[string]any{"groups": []any{"admin"}}); err == nil {
			t.Fatal("expected error when no deferred groups exist")
		}
	})
}

// disclosureChatter captures the tool definitions and system prompt of
// each ChatWithTools call so tests can assert what rode the wire.
type disclosureChatter struct {
	calls    int
	defNames [][]string
	prompts  []string
}

func (m *disclosureChatter) Chat(_ context.Context, _ []llm.Message, _ float64, _ int, _ func(string)) (string, error) {
	return "", errors.New("Chat should not be called")
}
func (m *disclosureChatter) ChatMessage(_ context.Context, _ []llm.Message, _ float64, _ int) (*llm.Message, error) {
	return nil, errors.New("ChatMessage should not be called")
}
func (m *disclosureChatter) ChatSync(_ context.Context, _ []llm.Message, _ float64, _ int) (string, error) {
	return "", errors.New("ChatSync should not be called")
}
func (m *disclosureChatter) ChatWithTools(_ context.Context, msgs []llm.Message, _ float64, _ int, defs []llm.ToolDef) (*llm.Message, error) {
	m.calls++
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Function.Name)
	}
	m.defNames = append(m.defNames, names)
	for _, msg := range msgs {
		if msg.Role == "system" {
			m.prompts = append(m.prompts, msg.Content)
			break
		}
	}
	switch m.calls {
	case 1:
		return &llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID:       "call_activate",
			Function: llm.ToolCallFunction{Name: ActivateToolsName, Arguments: map[string]any{"groups": []any{"admin"}}},
		}}}, nil
	case 2:
		return &llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID:       "call_state",
			Function: llm.ToolCallFunction{Name: "builtin__get_family_state", Arguments: map[string]any{}},
		}}}, nil
	default:
		return &llm.Message{Role: "assistant", Content: "done"}, nil
	}
}

func hasToolName(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// TestChatProgressiveDisclosure verifies the issue #540 contract end to
// end: a casual turn offers only the small core set plus activate_tools
// (never the 14+ admin schemas); an activate_tools call cleanly loads the
// admin group mid-turn and the follow-up iteration offers it.
func TestChatProgressiveDisclosure(t *testing.T) {
	t.Parallel()
	builtins := []agentcore.Tool{
		{Name: "builtin__get_family_state", Description: "d", InputSchema: map[string]any{"type": "object"}, Source: "builtin"},
		defTool("approve_request", "admin", []string{"parent"}),
		defTool("deny_request", "admin", []string{"parent"}),
		defTool("set_user_role", "admin", []string{"parent"}),
		defTool("browser_navigate", "browser", nil),
	}
	mock := &disclosureChatter{}
	a := newDisclosureAgent(t, "parent", builtins, mock)

	resp, err := a.Chat(context.Background(), "hi", nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if !strings.Contains(resp.Content, "done") {
		t.Errorf("resp.Content = %q, want it to contain %q", resp.Content, "done")
	}
	if mock.calls < 3 {
		t.Fatalf("ChatWithTools called %d times, want >= 3 (activate, core call, final)", mock.calls)
	}

	// The wire strips the builtin__ namespace (toolsToLLMDefs), so assert
	// on the bare names the model actually sees.
	first := mock.defNames[0]
	if hasToolName(first, "approve_request") || hasToolName(first, "deny_request") || hasToolName(first, "set_user_role") {
		t.Errorf("casual first call offered deferred admin tools: %v", first)
	}
	if hasToolName(first, "browser_navigate") {
		t.Errorf("casual first call offered deferred browser tools: %v", first)
	}
	if !hasToolName(first, "activate_tools") {
		t.Errorf("first call missing %q: %v", "activate_tools", first)
	}
	if !hasToolName(first, "get_family_state") {
		t.Errorf("first call missing core tool get_family_state: %v", first)
	}

	second := mock.defNames[1]
	if !hasToolName(second, "approve_request") {
		t.Errorf("post-activation call missing approve_request: %v", second)
	}
	if hasToolName(second, "browser_navigate") {
		t.Errorf("activation of admin also offered browser tools: %v", second)
	}

	if len(mock.prompts) == 0 || !strings.Contains(mock.prompts[0], "Deferred groups") {
		t.Errorf("system prompt missing deferred-group catalog; prompt[0] len=%d", len(mock.prompts))
	}
}

// TestActivatedMCPToolKeepsSchema is the regression for the PR #545
// review finding: activation must append the FULL pool definition
// (description + input schema), never a schema-stripped reconstruction —
// otherwise the model gets no parameter information for the very tool it
// just activated.
func TestActivatedMCPToolKeepsSchema(t *testing.T) {
	t.Parallel()
	a := newDisclosureAgent(t, "parent", []agentcore.Tool{
		{Name: "builtin__get_family_state", Description: "d", InputSchema: map[string]any{"type": "object"}, Source: "builtin"},
	}, nil)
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
	a.pool = pool

	turn := &agentcore.Turn{User: a.user}
	if _, err := a.handleActivateTools(turn, deferredFor(a, turn), map[string]any{"groups": []any{"mcp:records"}}); err != nil {
		t.Fatalf("handleActivateTools: %v", err)
	}
	var found bool
	for _, tl := range turn.Tools {
		if tl.Name != "record_lookup" {
			continue
		}
		found = true
		if tl.Description == "" {
			t.Error("activated MCP tool has empty description")
		}
		raw, err := json.Marshal(tl.InputSchema)
		if err != nil || !strings.Contains(string(raw), "query") {
			t.Errorf("activated MCP tool input schema = %s (err=%v), want a schema carrying the 'query' parameter", raw, err)
		}
		if tl.Source != "mcp" || tl.ServerName != "records" {
			t.Errorf("activated MCP tool source/server = %q/%q, want mcp/records", tl.Source, tl.ServerName)
		}
	}
	if !found {
		t.Fatal("record_lookup was not activated")
	}
}

// directChatter calls a deferred builtin directly, without activating the
// group first — the implicit-activation path must run it anyway.
type directChatter struct{ calls int }

func (m *directChatter) Chat(_ context.Context, _ []llm.Message, _ float64, _ int, _ func(string)) (string, error) {
	return "", errors.New("Chat should not be called")
}
func (m *directChatter) ChatMessage(_ context.Context, _ []llm.Message, _ float64, _ int) (*llm.Message, error) {
	return nil, errors.New("ChatMessage should not be called")
}
func (m *directChatter) ChatSync(_ context.Context, _ []llm.Message, _ float64, _ int) (string, error) {
	return "", errors.New("ChatSync should not be called")
}
func (m *directChatter) ChatWithTools(_ context.Context, _ []llm.Message, _ float64, _ int, _ []llm.ToolDef) (*llm.Message, error) {
	m.calls++
	if m.calls == 1 {
		return &llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID:       "direct",
			Function: llm.ToolCallFunction{Name: "approve_request", Arguments: map[string]any{"request_id": "r1", "action": "approve"}},
		}}}, nil
	}
	return &llm.Message{Role: "assistant", Content: "handled directly"}, nil
}

// postActivateChatter calls activate_tools first, then CALLS one of the
// tools it activated (approve_request) — proving the primary activation
// path makes tools callable in the next iteration, not just visible in
// the wire definitions (turnAllowed is rebuilt from turn.Tools per
// iteration in stage_tool_loop.go).
type postActivateChatter struct {
	calls      int
	toolResult string
}

func (m *postActivateChatter) Chat(_ context.Context, _ []llm.Message, _ float64, _ int, _ func(string)) (string, error) {
	return "", errors.New("Chat should not be called")
}
func (m *postActivateChatter) ChatMessage(_ context.Context, _ []llm.Message, _ float64, _ int) (*llm.Message, error) {
	return nil, errors.New("ChatMessage should not be called")
}
func (m *postActivateChatter) ChatSync(_ context.Context, _ []llm.Message, _ float64, _ int) (string, error) {
	return "", errors.New("ChatSync should not be called")
}
func (m *postActivateChatter) ChatWithTools(_ context.Context, msgs []llm.Message, _ float64, _ int, _ []llm.ToolDef) (*llm.Message, error) {
	m.calls++
	for _, msg := range msgs {
		if msg.Role == "tool" && msg.ToolCallID == "call_approve" {
			m.toolResult = msg.Content
		}
	}
	switch m.calls {
	case 1:
		return &llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID:       "call_activate",
			Function: llm.ToolCallFunction{Name: ActivateToolsName, Arguments: map[string]any{"groups": []any{"admin"}}},
		}}}, nil
	case 2:
		return &llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{{
			ID:       "call_approve",
			Function: llm.ToolCallFunction{Name: "approve_request", Arguments: map[string]any{"request_id": "r1", "action": "approve"}},
		}}}, nil
	}
	return &llm.Message{Role: "assistant", Content: "activated tool ran"}, nil
}

// TestChatCallsToolAfterActivateTools proves the explicit activation path:
// after activate_tools loads the admin group, the very next iteration's
// call to an activated tool EXECUTES (no "not available" denial), because
// the tool loop rebuilds its allowlist from turn.Tools each iteration.
func TestChatCallsToolAfterActivateTools(t *testing.T) {
	t.Parallel()
	builtins := []agentcore.Tool{
		{Name: "builtin__get_family_state", Description: "d", InputSchema: map[string]any{"type": "object"}, Source: "builtin"},
		defTool("approve_request", "admin", []string{"parent"}),
	}
	mock := &postActivateChatter{}
	a := newDisclosureAgent(t, "parent", builtins, mock)
	resp, err := a.Chat(context.Background(), "approve r1", nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if !strings.Contains(resp.Content, "activated tool ran") {
		t.Errorf("resp.Content = %q, want it to contain %q", resp.Content, "activated tool ran")
	}
	if mock.calls < 3 {
		t.Fatalf("ChatWithTools called %d times, want >= 3 (activate, approve, final)", mock.calls)
	}
	if strings.Contains(mock.toolResult, "not available") {
		t.Errorf("activated tool was denied by the allowlist: %q", mock.toolResult)
	}
}

func TestChatImplicitActivationOfDeferredBuiltin(t *testing.T) {
	t.Parallel()
	builtins := []agentcore.Tool{
		{Name: "builtin__get_family_state", Description: "d", InputSchema: map[string]any{"type": "object"}, Source: "builtin"},
		defTool("approve_request", "admin", []string{"parent"}),
	}
	mock := &directChatter{}
	a := newDisclosureAgent(t, "parent", builtins, mock)
	resp, err := a.Chat(context.Background(), "approve r1", nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if !strings.Contains(resp.Content, "handled directly") {
		t.Errorf("resp.Content = %q, want it to contain %q", resp.Content, "handled directly")
	}
	if mock.calls < 2 {
		t.Fatalf("ChatWithTools called %d times, want >= 2", mock.calls)
	}
}

// TestActivateDeferredByName verifies the implicit-activation hook: it
// activates role-allowed deferred tools (both bare and prefixed spellings)
// and never widens a role.
func TestActivateDeferredByName(t *testing.T) {
	t.Parallel()
	builtins := []agentcore.Tool{
		{Name: "builtin__get_family_state", Description: "d", InputSchema: map[string]any{"type": "object"}, Source: "builtin"},
		defTool("approve_request", "admin", []string{"parent"}),
	}
	parent := newDisclosureAgent(t, "parent", builtins, nil)
	child := newDisclosureAgent(t, "age_8_12", builtins, nil)

	t.Run("parent activates bare name", func(t *testing.T) {
		turn := &agentcore.Turn{User: parent.user}
		got, ok := parent.activateDeferredByName(turn, deferredFor(parent, turn), "approve_request")
		if !ok || got != "builtin__approve_request" {
			t.Fatalf("got (%q, %v), want (builtin__approve_request, true)", got, ok)
		}
		if len(turn.Tools) != 1 || turn.Tools[0].Name != "builtin__approve_request" {
			t.Errorf("turn.Tools = %v", turn.Tools)
		}
	})

	t.Run("prefixed spelling activates too", func(t *testing.T) {
		turn := &agentcore.Turn{User: parent.user}
		if _, ok := parent.activateDeferredByName(turn, deferredFor(parent, turn), "builtin__approve_request"); !ok {
			t.Fatal("prefixed spelling was not activated")
		}
	})

	t.Run("child cannot activate parent-only tool", func(t *testing.T) {
		turn := &agentcore.Turn{User: child.user}
		if _, ok := child.activateDeferredByName(turn, deferredFor(child, turn), "approve_request"); ok {
			t.Fatal("child activated a parent-only tool")
		}
	})

	t.Run("unknown name is false", func(t *testing.T) {
		turn := &agentcore.Turn{User: parent.user}
		if _, ok := parent.activateDeferredByName(turn, deferredFor(parent, turn), "no_such_tool"); ok {
			t.Fatal("unknown name reported as activated")
		}
	})

	t.Run("nil turn refuses", func(t *testing.T) {
		if _, ok := parent.activateDeferredByName(nil, deferredFor(parent, nil), "approve_request"); ok {
			t.Fatal("nil turn reported activation")
		}
	})
}

// TestChatChildSeesNoActivateTool verifies role filtering survives the
// split: a child user with only parent-gated deferred tools sees neither
// the admin tools nor activate_tools.
func TestChatChildSeesNoActivateTool(t *testing.T) {
	t.Parallel()
	builtins := []agentcore.Tool{
		{Name: "builtin__get_family_state", Description: "d", InputSchema: map[string]any{"type": "object"}, Source: "builtin"},
		defTool("approve_request", "admin", []string{"parent"}),
	}
	mock := &disclosureChatter{}
	a := newDisclosureAgent(t, "age_8_12", builtins, mock)

	if _, err := a.Chat(context.Background(), "hi", nil); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	first := mock.defNames[0]
	if hasToolName(first, ActivateToolsName) {
		t.Errorf("child turn offered %q: %v", ActivateToolsName, first)
	}
	if hasToolName(first, "builtin__approve_request") {
		t.Errorf("child turn offered builtin__approve_request: %v", first)
	}
}
