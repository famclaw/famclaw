package subagent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/llm"
)

// captureServer returns an httptest server that records the request bodies
// it receives (used to assert which tools/system prompt the executor
// actually offers the model).
func captureServer(t *testing.T, responses []string) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var bodies []map[string]any
	idx := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		content := "done"
		if idx < len(responses) {
			content = responses[idx]
		}
		idx++
		resp := map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(server.Close)
	return server, &bodies
}

func offeredToolNames(body map[string]any) []string {
	raw, ok := body["tools"].([]any)
	if !ok {
		return nil
	}
	var names []string
	for _, t := range raw {
		tool, ok := t.(map[string]any)
		if !ok {
			continue
		}
		fn, ok := tool["function"].(map[string]any)
		if !ok {
			continue
		}
		if name, ok := fn["name"].(string); ok {
			names = append(names, name)
		}
	}
	return names
}

func systemPromptOf(body map[string]any) string {
	msgs, ok := body["messages"].([]any)
	if !ok || len(msgs) == 0 {
		return ""
	}
	first, ok := msgs[0].(map[string]any)
	if !ok {
		return ""
	}
	content, _ := first["content"].(string)
	return content
}

func TestPresetTools_Expansion(t *testing.T) {
	defs := testBuiltinDefs(
		"builtin__web_fetch", "builtin__web_search",
		"builtin__browser_navigate", "builtin__browser_click",
		"builtin__todo",
	)

	tests := []struct {
		name    string
		preset  string
		defs    []llm.ToolDef
		wantErr bool
		notWant []string
		wantAll []string
	}{
		{
			name:    "research preset expands to curated list",
			preset:  "research",
			wantAll: []string{"web_search", "web_fetch", "browser_navigate", "browser_snapshot", "browser_extract", "file_write", "send_file"},
		},
		{
			name:    "browser_task includes only read-only browser_* defs plus extras",
			preset:  "browser_task",
			wantAll: []string{"browser_navigate", "web_search", "file_write", "send_file"},
			notWant: []string{"todo", "browser_click"},
		},
		{
			name:    "browser_task with no browser defs is rejected",
			preset:  "browser_task",
			defs:    testBuiltinDefs("builtin__web_fetch"),
			wantErr: true,
		},
		{
			name:    "unknown preset rejected",
			preset:  "nope",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			useDefs := defs
			if tc.defs != nil {
				useDefs = tc.defs
			}
			got, err := presetTools(tc.preset, useDefs)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("presetTools(%q) = %v, want error", tc.preset, got)
				}
				if !strings.Contains(err.Error(), tc.preset) {
					t.Errorf("error %q should name the bad preset", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("presetTools(%q): %v", tc.preset, err)
			}
			set := make(map[string]bool, len(got))
			for _, n := range got {
				set[n] = true
			}
			for _, w := range tc.wantAll {
				if !set[w] {
					t.Errorf("preset %q missing %q in %v", tc.preset, w, got)
				}
			}
			for _, n := range tc.notWant {
				if set[n] {
					t.Errorf("preset %q unexpectedly includes %q in %v", tc.preset, n, got)
				}
			}
		})
	}
}

func TestExecute_PresetResearchOffersCuratedTools(t *testing.T) {
	server, bodies := captureServer(t, []string{"final answer"})

	cfg := Config{Prompt: "research the thing", LLMProfile: "test-local", MaxTurns: 3, Preset: "research"}
	deps := ExecutorDeps{
		Config:      testConfig(server.URL),
		MaxTokens:   100,
		BuiltinDefs: testBuiltinDefs("builtin__web_fetch", "builtin__web_search", "builtin__todo"),
		BuiltinHandler: func(ctx context.Context, name string, args map[string]any) (string, error) {
			return "ok", nil
		},
	}

	if _, err := Execute(context.Background(), cfg, deps); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(*bodies) == 0 {
		t.Fatal("no LLM request captured")
	}
	names := offeredToolNames((*bodies)[0])
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[strings.TrimPrefix(n, "builtin__")] = true
	}
	for _, want := range []string{"web_search", "web_fetch"} {
		if !set[want] {
			t.Errorf("preset research did not offer %q (offered: %v)", want, names)
		}
	}
	if set["todo"] {
		t.Errorf("preset research must not offer non-curated tool 'todo' (offered: %v)", names)
	}
}

func TestExecute_PresetDenyToolsSubtracted(t *testing.T) {
	server, bodies := captureServer(t, []string{"final answer"})

	cfg := Config{
		Prompt:     "research",
		LLMProfile: "test-local",
		MaxTurns:   3,
		Preset:     "research",
		DenyTools:  []string{"web_fetch"},
	}
	deps := ExecutorDeps{
		Config:      testConfig(server.URL),
		MaxTokens:   100,
		BuiltinDefs: testBuiltinDefs("builtin__web_fetch", "builtin__web_search"),
		BuiltinHandler: func(ctx context.Context, name string, args map[string]any) (string, error) {
			return "ok", nil
		},
	}

	if _, err := Execute(context.Background(), cfg, deps); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	names := offeredToolNames((*bodies)[0])
	for _, n := range names {
		if strings.TrimPrefix(n, "builtin__") == "web_fetch" {
			t.Errorf("deny_tools did not subtract web_fetch (offered: %v)", names)
		}
	}
	found := false
	for _, n := range names {
		if strings.TrimPrefix(n, "builtin__") == "web_search" {
			found = true
		}
	}
	if !found {
		t.Errorf("web_search should still be offered after subtracting web_fetch (offered: %v)", names)
	}
}

func TestExecute_ExplicitToolsWinOverPreset(t *testing.T) {
	server, bodies := captureServer(t, []string{"final answer"})

	cfg := Config{
		Prompt:     "fetch one page",
		LLMProfile: "test-local",
		MaxTurns:   3,
		Preset:     "research",
		Tools:      []string{"web_fetch"},
	}
	deps := ExecutorDeps{
		Config:      testConfig(server.URL),
		MaxTokens:   100,
		BuiltinDefs: testBuiltinDefs("builtin__web_fetch", "builtin__web_search"),
		BuiltinHandler: func(ctx context.Context, name string, args map[string]any) (string, error) {
			return "ok", nil
		},
	}

	if _, err := Execute(context.Background(), cfg, deps); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	names := offeredToolNames((*bodies)[0])
	if len(names) != 1 || strings.TrimPrefix(names[0], "builtin__") != "web_fetch" {
		t.Errorf("explicit tools must win over preset; offered: %v", names)
	}
}

func TestExecute_UnknownPresetRejected(t *testing.T) {
	server, _ := captureServer(t, []string{"final answer"})

	cfg := Config{Prompt: "x", LLMProfile: "test-local", Preset: "bogus"}
	deps := ExecutorDeps{
		Config:      testConfig(server.URL),
		MaxTokens:   100,
		BuiltinDefs: testBuiltinDefs("builtin__web_fetch"),
	}

	_, err := Execute(context.Background(), cfg, deps)
	if err == nil {
		t.Fatal("expected error for unknown preset, got nil")
	}
	if !strings.Contains(err.Error(), "bogus") {
		t.Errorf("error should name the bad preset, got: %v", err)
	}
}

func TestExecute_BrowserTaskPresetCarriesSafetyDirective(t *testing.T) {
	server, bodies := captureServer(t, []string{"final answer"})

	cfg := Config{Prompt: "book a flight", LLMProfile: "test-local", MaxTurns: 3, Preset: "browser_task"}
	deps := ExecutorDeps{
		Config:      testConfig(server.URL),
		MaxTokens:   100,
		BuiltinDefs: testBuiltinDefs("builtin__browser_navigate", "builtin__browser_click", "builtin__send_file"),
		BuiltinHandler: func(ctx context.Context, name string, args map[string]any) (string, error) {
			return "ok", nil
		},
	}

	if _, err := Execute(context.Background(), cfg, deps); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	sys := systemPromptOf((*bodies)[0])
	for _, want := range []string{"read-only", "purchase", "STOP"} {
		if !strings.Contains(strings.ToLower(sys), strings.ToLower(want)) {
			t.Errorf("browser_task system prompt missing safety language %q in:\n%s", want, sys)
		}
	}
	names := offeredToolNames((*bodies)[0])
	set := make(map[string]bool)
	for _, n := range names {
		set[strings.TrimPrefix(n, "builtin__")] = true
	}
	if !set["browser_navigate"] || !set["send_file"] {
		t.Errorf("browser_task preset did not offer read-only browser tools (offered: %v)", names)
	}
	if set["browser_click"] {
		t.Errorf("browser_task preset must not offer mutating browser_click (offered: %v)", names)
	}
}

func TestExecute_UnknownPresetRejectedEvenWithExplicitTools(t *testing.T) {
	server, bodies := captureServer(t, []string{"final answer"})

	cfg := Config{
		Prompt:     "x",
		LLMProfile: "test-local",
		Preset:     "bogus",
		Tools:      []string{"web_fetch"},
	}
	deps := ExecutorDeps{
		Config:      testConfig(server.URL),
		MaxTokens:   100,
		BuiltinDefs: testBuiltinDefs("builtin__web_fetch"),
		BuiltinHandler: func(ctx context.Context, name string, args map[string]any) (string, error) {
			return "ok", nil
		},
	}

	if _, err := Execute(context.Background(), cfg, deps); err == nil {
		t.Fatal("unknown preset must be rejected even when explicit tools are passed")
	} else if !strings.Contains(err.Error(), "bogus") {
		t.Errorf("error should name the bad preset, got: %v", err)
	}
	if len(*bodies) != 0 {
		t.Errorf("no LLM request should be made for an invalid preset; captured %d", len(*bodies))
	}
}

func TestExecute_PresetDirectiveOnlyWhenPresetApplied(t *testing.T) {
	server, bodies := captureServer(t, []string{"final answer"})

	// Explicit tools win over the preset, so the read-only directive must
	// NOT be injected — otherwise the subagent would refuse the mutating
	// tools the parent explicitly granted.
	cfg := Config{
		Prompt:     "fill and submit the form",
		LLMProfile: "test-local",
		MaxTurns:   3,
		Preset:     "browser_task",
		Tools:      []string{"browser_navigate", "browser_click", "send_file"},
	}
	deps := ExecutorDeps{
		Config:      testConfig(server.URL),
		MaxTokens:   100,
		BuiltinDefs: testBuiltinDefs("builtin__browser_navigate", "builtin__browser_click", "builtin__send_file"),
		BuiltinHandler: func(ctx context.Context, name string, args map[string]any) (string, error) {
			return "ok", nil
		},
	}

	if _, err := Execute(context.Background(), cfg, deps); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	sys := strings.ToLower(systemPromptOf((*bodies)[0]))
	if strings.Contains(sys, "read-only") {
		t.Errorf("preset directive must not be injected when explicit tools win; system prompt:\n%s", sys)
	}
}

func TestExecute_BrowserTaskPresetWithExplicitToolsSucceedsWithoutBrowserDefs(t *testing.T) {
	server, bodies := captureServer(t, []string{"final answer"})

	// Availability guards must not fire when explicit tools win: a valid
	// preset name + explicit tools on a browser-less deploy still spawns.
	cfg := Config{
		Prompt:     "search for x",
		LLMProfile: "test-local",
		MaxTurns:   3,
		Preset:     "browser_task",
		Tools:      []string{"web_search"},
	}
	deps := ExecutorDeps{
		Config:      testConfig(server.URL),
		MaxTokens:   100,
		BuiltinDefs: testBuiltinDefs("builtin__web_search"),
		BuiltinHandler: func(ctx context.Context, name string, args map[string]any) (string, error) {
			return "ok", nil
		},
	}

	if _, err := Execute(context.Background(), cfg, deps); err != nil {
		t.Fatalf("Execute with explicit tools and no browser defs must succeed: %v", err)
	}
	names := offeredToolNames((*bodies)[0])
	if len(names) != 1 || strings.TrimPrefix(names[0], "builtin__") != "web_search" {
		t.Errorf("explicit tools must win; offered: %v", names)
	}
}

func TestSpawnAgentTool_SchemaHasPreset(t *testing.T) {
	tool := SpawnAgentTool()
	props, ok := tool.InputSchema["properties"].(map[string]any)
	if !ok {
		t.Fatal("InputSchema missing 'properties'")
	}
	preset, ok := props["preset"]
	if !ok {
		t.Fatal("missing 'preset' in schema properties")
	}
	m, ok := preset.(map[string]any)
	if !ok {
		t.Fatalf("preset schema is %T, want map", preset)
	}
	enum, ok := m["enum"].([]string)
	if !ok {
		t.Fatalf("preset schema missing string enum: %v", m["enum"])
	}
	want := map[string]bool{"research": true, "browser_task": true}
	if len(enum) != len(want) {
		t.Errorf("preset enum = %v, want %v", enum, []string{"research", "browser_task"})
	}
	for _, e := range enum {
		if !want[e] {
			t.Errorf("unexpected preset enum value %q", e)
		}
	}
}
