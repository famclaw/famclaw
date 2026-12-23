package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/classifier"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/policy"
	"github.com/famclaw/famclaw/internal/store"
)

// bleedMode selects the fake model behavior for one turn in the
// cross-turn bleed fixtures.
type bleedMode int

const (
	// bleedModeSearchFallback: first call requests builtin__web_search, then
	// returns an empty final answer so the turn falls back to its own search
	// snippets (this response is persisted to conversation history).
	bleedModeSearchFallback bleedMode = iota
	// bleedModeFailLimit: every call requests builtin__web_fetch with a
	// non-allowlisted URL, so every call fails; the loop terminates either at
	// its iteration budget or early via the tool-loop breaker (identical
	// repeat of a failed call), never producing final text.
	bleedModeFailLimit
	// bleedModeCapSearch: every call requests builtin__web_search (which
	// succeeds), so the loop exhausts its budget with current-turn snippets
	// recorded and no final model text.
	bleedModeCapSearch
	// bleedModePlain: every call answers with plain text and no tool calls.
	bleedModePlain
)

// bleedChatter is a mode-switchable fake model for multi-turn fixtures.
type bleedChatter struct {
	mode  bleedMode
	calls int
}

func (m *bleedChatter) Chat(context.Context, []llm.Message, float64, int, func(string)) (string, error) {
	return "", errors.New("unexpected Chat")
}
func (m *bleedChatter) ChatSync(context.Context, []llm.Message, float64, int) (string, error) {
	return "", errors.New("unexpected ChatSync")
}
func (m *bleedChatter) ChatMessage(context.Context, []llm.Message, float64, int) (*llm.Message, error) {
	return nil, errors.New("unexpected ChatMessage")
}
func (m *bleedChatter) ChatWithTools(_ context.Context, _ []llm.Message, _ float64, _ int, _ []llm.ToolDef) (*llm.Message, error) {
	m.calls++
	switch m.mode {
	case bleedModeSearchFallback:
		if m.calls == 1 {
			return &llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
				{ID: "search", Function: llm.ToolCallFunction{Name: "builtin__web_search", Arguments: map[string]any{"query": "fixture query"}}},
			}}, nil
		}
		return &llm.Message{Role: "assistant"}, nil
	case bleedModeFailLimit:
		return &llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: fmt.Sprintf("fetch-%d", m.calls), Function: llm.ToolCallFunction{Name: "builtin__web_fetch", Arguments: map[string]any{"url": "https://blocked.example/article"}}},
		}}, nil
	case bleedModeCapSearch:
		return &llm.Message{Role: "assistant", ToolCalls: []llm.ToolCall{
			{ID: fmt.Sprintf("search-%d", m.calls), Function: llm.ToolCallFunction{Name: "builtin__web_search", Arguments: map[string]any{"query": "fixture query"}}},
		}}, nil
	default:
		return &llm.Message{Role: "assistant", Content: "Sure thing!"}, nil
	}
}

func newBleedAgent(t *testing.T, m llm.Chatter, cfg *config.Config, db *store.DB, tools []agentcore.Tool) *Agent {
	t.Helper()
	ev, err := policy.NewEvaluator("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewAgent(&cfg.Users[0], cfg, m, ev, classifier.New(), db, AgentDeps{BuiltinTools: tools})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func newBleedConfig(t *testing.T, srvURL string) *config.Config {
	t.Helper()
	cfg := &config.Config{LLM: config.LLMConfig{MaxResponseTokens: 100}, Users: []config.UserConfig{{Name: "parent", Role: "parent"}}}
	cfg.Tools.WebFetch.Enabled = true
	cfg.Tools.WebFetch.URLAllowlist = []string{"127.0.0.1"}
	cfg.Tools.WebSearch.Enabled = true
	cfg.Tools.WebSearch.Endpoint = srvURL
	return cfg
}

func newSearchFixtureServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"results":[{"title":"fixture title","url":"https://blocked.example/article","content":"fixture snippet"}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestCrossTurnFallbackNoStaleState exercises the cross-turn bleed contract
// end to end through the real pipeline and conversation history:
//
//  1. Turn N-1 runs web_search and its fallback reply (search snippets) is
//     persisted to history.
//  2. Turn N asks an unrelated question and calls a failing non-search tool
//     until the turn terminates — either the iteration budget is exhausted
//     or the tool-loop breaker breaks early on the repeated identical
//     failure: its reply MUST NOT contain turn N-1's snippets, even though
//     they sit in the conversation history.
//  3. Turn N+1 is a plain conversational follow-up with zero tool calls: its
//     reply MUST NOT replay turn N's tool-failure banner.
func TestCrossTurnFallbackNoStaleState(t *testing.T) {
	srv := newSearchFixtureServer(t)
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := newBleedConfig(t, srv.URL)
	m := &bleedChatter{}
	tools := []agentcore.Tool{
		{Name: "builtin__web_search", Source: "builtin", ReadOnly: true, InputSchema: map[string]any{"type": "object"}},
		{Name: "builtin__web_fetch", Source: "builtin", ReadOnly: true, InputSchema: map[string]any{"type": "object"}},
	}
	a := newBleedAgent(t, m, cfg, db, tools)

	// Turn N-1: web_search succeeds, empty final text -> own-snippets fallback,
	// persisted to history.
	m.mode = bleedModeSearchFallback
	resp1, err := a.Chat(t.Context(), "Find fixture information", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp1.PolicyAction != "allow" || !strings.Contains(resp1.Content, "fixture snippet") {
		t.Fatalf("turn N-1 did not produce persisted snippets: %q (%q)", resp1.Content, resp1.PolicyAction)
	}

	// Turn N: unrelated question, failing non-search tool, loop termination.
	// The prior turn's snippets are in history and MUST NOT leak into this
	// turn's fallback reply.
	m.mode = bleedModeFailLimit
	m.calls = 0
	resp2, err := a.Chat(t.Context(), "What is the weather like?", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp2.PolicyAction != "allow" {
		t.Fatalf("turn N policy action: %q", resp2.PolicyAction)
	}
	if strings.Contains(resp2.Content, "fixture snippet") || strings.Contains(resp2.Content, "Search snippets") {
		t.Fatalf("prior-turn search snippets bled into turn N reply: %q", resp2.Content)
	}
	// The terminal disclosure is honest either way: the plain-English cap
	// note when the budget ran out, or the breaker's break note when it
	// terminated the loop early (remaining iterations were never spent, so
	// a cap note would be inaccurate). State-machine jargon stays in logs.
	if !strings.Contains(resp2.Content, "wasn't able to finish") &&
		!strings.Contains(resp2.Content, "ran into repeated errors") {
		t.Fatalf("turn N missing terminal failure disclosure: %q", resp2.Content)
	}
	if strings.Contains(resp2.Content, "Stopped calling") || strings.Contains(resp2.Content, "Tool iteration limit reached") {
		t.Fatalf("turn N leaked state-machine jargon: %q", resp2.Content)
	}

	// Turn N+1: plain follow-up, zero tool calls. Turn N's failure banner
	// sits in history and MUST NOT be replayed.
	m.mode = bleedModePlain
	m.calls = 0
	resp3, err := a.Chat(t.Context(), "ok thanks", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp3.PolicyAction != "allow" {
		t.Fatalf("turn N+1 policy action: %q", resp3.PolicyAction)
	}
	if strings.Contains(resp3.Content, "reported a failure") || strings.Contains(resp3.Content, "fixture snippet") {
		t.Fatalf("turn N state replayed into plain turn N+1: %q", resp3.Content)
	}
	if resp3.Content != "Sure thing!" {
		t.Fatalf("plain turn altered: %q", resp3.Content)
	}
}

// TestCrossTurnCurrentTurnSnippetsStillWork pins the positive contract: when
// the CURRENT turn runs web_search and hits the tool iteration limit with no
// final model text, its own search snippets must still be delivered.
func TestCrossTurnCurrentTurnSnippetsStillWork(t *testing.T) {
	srv := newSearchFixtureServer(t)
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := newBleedConfig(t, srv.URL)
	m := &bleedChatter{mode: bleedModeCapSearch}
	tools := []agentcore.Tool{
		{Name: "builtin__web_search", Source: "builtin", ReadOnly: true, InputSchema: map[string]any{"type": "object"}},
	}
	a := newBleedAgent(t, m, cfg, db, tools)
	resp, err := a.Chat(t.Context(), "Find fixture information", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.PolicyAction != "allow" {
		t.Fatalf("policy action: %q", resp.PolicyAction)
	}
	if !strings.Contains(resp.Content, "Search snippets (full pages not checked)") || !strings.Contains(resp.Content, "fixture snippet") {
		t.Fatalf("current-turn snippets missing from capped reply: %q", resp.Content)
	}
	if !strings.Contains(resp.Content, "wasn't able to finish") {
		t.Fatalf("iteration-limit disclosure missing: %q", resp.Content)
	}
}
