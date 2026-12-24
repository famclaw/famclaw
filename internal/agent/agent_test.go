package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/agent/tools/admin"
	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/classifier"
	"github.com/famclaw/famclaw/internal/compress"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/familystate"
	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/policy"
	"github.com/famclaw/famclaw/internal/store"
	"github.com/famclaw/famclaw/internal/subagent"
	"github.com/famclaw/famclaw/internal/usermemory"
	"github.com/famclaw/famclaw/internal/webfetch"
	"github.com/famclaw/famclaw/internal/websearch"
)

func setupAgent(t *testing.T, serverURL string) *Agent {
	t.Helper()

	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	// Policies are embedded in the binary.
	ev, err := policy.NewEvaluator("", "", "")
	if err != nil {
		t.Fatal(err)
	}

	clf := classifier.New()

	cfg := &config.Config{
		LLM: config.LLMConfig{
			BaseURL:           serverURL,
			Model:             "test",
			Temperature:       0.7,
			MaxResponseTokens: 100,
		},
		Users: []config.UserConfig{
			{Name: "parent", DisplayName: "Parent", Role: "parent"},
		},
	}

	user := &cfg.Users[0]
	client := llm.NewClient(serverURL, "test", "")
	a, err := NewAgent(user, cfg, client, ev, clf, db, AgentDeps{})
	if err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}
	return a
}

func mockLLMServer(t *testing.T, messages []llm.Message) *httptest.Server {
	t.Helper()
	callIdx := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			json.NewEncoder(w).Encode(map[string]any{"models": []map[string]string{{"name": "test"}}})
			return
		}

		var req struct {
			Stream bool `json:"stream"`
		}
		json.NewDecoder(r.Body).Decode(&req)

		if callIdx >= len(messages) {
			callIdx = len(messages) - 1
		}
		msg := messages[callIdx]
		callIdx++

		if req.Stream {
			// SSE streaming response
			w.Header().Set("Content-Type", "text/event-stream")
			chunk := map[string]any{
				"choices": []map[string]any{{
					"delta": map[string]any{"content": msg.Content},
				}},
			}
			data, _ := json.Marshal(chunk)
			fmt.Fprintf(w, "data: %s\n\n", data)
			fmt.Fprint(w, "data: [DONE]\n\n")
		} else {
			// Non-streaming response
			resp := map[string]any{
				"choices": []map[string]any{{
					"message":       msg,
					"finish_reason": "stop",
				}},
			}
			json.NewEncoder(w).Encode(resp)
		}
	}))
}

func TestAgentChatNoToolCalls(t *testing.T) {
	server := mockLLMServer(t, []llm.Message{
		{Role: "assistant", Content: "Hello!"},
	})
	defer server.Close()

	agent := setupAgent(t, server.URL)

	resp, err := agent.Chat(context.Background(), "hi", nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.Content != "Hello!" {
		t.Errorf("content = %q, want Hello!", resp.Content)
	}
	if resp.PolicyAction != "allow" {
		t.Errorf("action = %q, want allow", resp.PolicyAction)
	}
}

// TestAgentChatRecordsMsgContextGatewayNotAgentGateway verifies that
// SaveMessage in Chat uses a.msgContext.Gateway (the gateway the message
// actually arrived on) rather than a.auditGateway (the agent construction-time
// value). An agent constructed with gateway "telegram" handling a message
// whose msgCtx.Gateway is "discord" must save "discord".
func TestAgentChatRecordsMsgContextGatewayNotAgentGateway(t *testing.T) {
	server := mockLLMServer(t, []llm.Message{
		{Role: "assistant", Content: "Hello!"},
	})
	defer server.Close()

	agent := setupAgent(t, server.URL)
	// Agent constructed with telegram as its default gateway, but the
	// message actually arrives on Discord.
	agent.auditGateway = "telegram"
	agent.msgContext = gateway.MsgContext{
		Gateway:    "discord",
		ExternalID: "discord-chat-1",
	}

	resp, err := agent.Chat(context.Background(), "hi", nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.PolicyAction != "allow" {
		t.Fatalf("expected allow, got %q", resp.PolicyAction)
	}

	// Saved messages must carry the msgCtx gateway (discord), not the
	// agent's construction-time gateway (telegram).
	msgs, err := agent.db.GetConversationHistory(agent.convID, 20)
	if err != nil {
		t.Fatalf("GetConversationHistory: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatalf("expected saved messages, got 0")
	}
	for _, m := range msgs {
		if m.Gateway != "discord" {
			t.Errorf("saved message gateway = %q, want %q (msgCtx gateway, not agent gateway %q)",
				m.Gateway, "discord", agent.auditGateway)
		}
	}
}

// TestAgentChatZeroValueMsgContextSavesUnknown verifies that when the agent
// is constructed without a message context (zero-valued MsgContext), the
// gateway saved is "unknown" — never an empty string. This is the safety
// net that prevents MostRecentGatewayForUser from returning "", which would
// cause cross-chat delivery to misroute or drop the reply.
func TestAgentChatZeroValueMsgContextSavesUnknown(t *testing.T) {
	server := mockLLMServer(t, []llm.Message{
		{Role: "assistant", Content: "Hello!"},
	})
	defer server.Close()

	agent := setupAgent(t, server.URL)
	// setupAgent uses AgentDeps{} so a.msgContext is zero-valued (Gateway="").

	resp, err := agent.Chat(context.Background(), "hi", nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if resp.PolicyAction != "allow" {
		t.Fatalf("expected allow, got %q", resp.PolicyAction)
	}

	msgs, err := agent.db.GetConversationHistory(agent.convID, 20)
	if err != nil {
		t.Fatalf("GetConversationHistory: %v", err)
	}
	if len(msgs) == 0 {
		t.Fatalf("expected saved messages, got 0")
	}
	for _, m := range msgs {
		if m.Gateway != "unknown" {
			t.Errorf("zero-value msgContext gateway = %q, want %q", m.Gateway, "unknown")
		}
	}
}

// TestGatewayForSave_PinsPerMessageAuthority verifies that gatewayForSave()
// uses the per-message msgContext.Gateway, not the agent's construction-time
// gateway field. This is the property that allows the same agent to record
// the correct gateway even if msgContext is updated mid-conversation.
func TestGatewayForSave_PinsPerMessageAuthority(t *testing.T) {
	tests := []struct {
		name    string
		agentGw string
		msgCtx  string
		want    string
	}{
		{name: "msgCtx overrides agent", agentGw: "telegram", msgCtx: "discord", want: "discord"},
		{name: "msgCtx web", agentGw: "telegram", msgCtx: "web", want: "web"},
		{name: "empty msgCtx falls back", agentGw: "telegram", msgCtx: "", want: "unknown"},
		{name: "empty msgCtx even if agent set", agentGw: "discord", msgCtx: "", want: "unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &Agent{
				auditGateway: tc.agentGw,
				msgContext:   gateway.MsgContext{Gateway: tc.msgCtx},
			}
			got := a.gatewayForSave()
			if got != tc.want {
				t.Errorf("gatewayForSave() = %q, want %q (agent=%q, msgCtx=%q)",
					got, tc.want, tc.agentGw, tc.msgCtx)
			}
		})
	}
}

func TestAgentChatPoolNil(t *testing.T) {
	// Even with tool_calls in response, if pool is nil, they're ignored
	server := mockLLMServer(t, []llm.Message{
		{
			Role: "assistant", Content: "Let me check...",
			ToolCalls: []llm.ToolCall{
				{Function: llm.ToolCallFunction{Name: "echo", Arguments: map[string]any{"text": "hi"}}},
			},
		},
	})
	defer server.Close()

	agent := setupAgent(t, server.URL)
	// pool is nil — tool calls should be skipped

	resp, err := agent.Chat(context.Background(), "hello", nil)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if !strings.Contains(resp.Content, "was not run") {
		t.Errorf("content must identify the unexecuted call: %q", resp.Content)
	}
}

func TestAgentChatMessageTypes(t *testing.T) {
	// Test that LLM tool call types serialize correctly
	tc := llm.ToolCall{
		Function: llm.ToolCallFunction{
			Name:      "test_tool",
			Arguments: map[string]any{"key": "value"},
		},
	}
	data, err := json.Marshal(tc)
	if err != nil {
		t.Fatal(err)
	}

	var decoded llm.ToolCall
	json.Unmarshal(data, &decoded)
	if decoded.Function.Name != "test_tool" {
		t.Errorf("name = %q", decoded.Function.Name)
	}
}

func TestAgentChatMessageWithToolCalls(t *testing.T) {
	msg := llm.Message{
		Role:    "assistant",
		Content: "Calling tool...",
		ToolCalls: []llm.ToolCall{
			{Function: llm.ToolCallFunction{Name: "echo", Arguments: map[string]any{"text": "hi"}}},
		},
	}
	data, _ := json.Marshal(msg)
	var decoded llm.Message
	json.Unmarshal(data, &decoded)

	if len(decoded.ToolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(decoded.ToolCalls))
	}
	if decoded.ToolCalls[0].Function.Name != "echo" {
		t.Errorf("tool name = %q", decoded.ToolCalls[0].Function.Name)
	}
}

// TestHandleSpawnAgent_Timeout verifies that handleSpawnAgent returns immediately
// with an acknowledgment and that the result is delivered asynchronously to the
// originating conversation via gateway.Sender.
func TestHandleSpawnAgent_Timeout(t *testing.T) {
	// Create a mock sender to verify delivery
	mockSender := &mockSender{
		calls: make(chan *senderCall, 1),
	}

	// Create agent with mock sender registry
	a := &Agent{
		user: &config.UserConfig{Name: "testuser", Role: "parent"},
		cfg: &config.Config{
			Users: []config.UserConfig{{Name: "testuser", Role: "parent"}},
		},
		scheduler: subagent.NewScheduler(2),
		senderRegistry: map[string]gateway.Sender{
			"telegram": mockSender,
		},
		msgContext: gateway.MsgContext{
			Gateway:    "telegram",
			ExternalID: "user123",
			GroupID:    "",
			IsGroup:    false,
		},
	}

	// Set up the test to simulate a timeout scenario
	// timeout_seconds=1 must be the deadline that fires, NOT the 5s parent ctx.
	// The elapsed-time assertion below distinguishes the two: if it took close
	// to 5s, the parent fired and the handler stopped honoring timeout_seconds.
	args := map[string]any{
		"prompt":          "sleep forever",
		"timeout_seconds": float64(1),
	}
	parentCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Fake LLM that blocks until its request ctx is canceled, so the only way
	// the call returns is when handleSpawnAgent's WithTimeout(ctx, 1s) fires.
	blocker := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-blocker:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"x"}}]}`))
	}))
	defer server.Close()
	defer close(blocker)

	a.cfg.LLM.Profiles = map[string]config.LLMProfile{
		"slow": {BaseURL: server.URL, Model: "test"},
	}
	args["profile"] = "slow"

	// Test that handleSpawnAgent returns immediately (not blocking)
	start := time.Now()
	result, err := a.handleSpawnAgent(parentCtx, args)
	elapsed := time.Since(start)

	// Should return immediately with acknowledgment, not wait for timeout
	if err != nil {
		t.Fatalf("Expected no error from immediate return, got: %v", err)
	}

	// Check that the acknowledgment message is returned
	if !strings.HasPrefix(result, "Started your research") {
		t.Errorf("Expected acknowledgment message, got: %s", result)
	}

	// Check that it returned quickly (within reasonable time)
	if elapsed > 100*time.Millisecond {
		t.Errorf("handleSpawnAgent should return immediately, but took %v", elapsed)
	}

	// Check that the result was delivered asynchronously via the sender
	// We need to give the background goroutine time to execute
	select {
	case call := <-mockSender.calls:
		// Verify the call was made to the correct chat ID
		if call.chatID != "user123" {
			t.Errorf("Expected message to be sent to chat ID 'user123', got '%s'", call.chatID)
		}
		// Verify the message contains timeout information
		if !strings.Contains(call.text, "timed out") {
			t.Errorf("Expected timeout message, got: %s", call.text)
		}
	case <-time.After(2 * time.Second):
		// Background goroutine should have delivered the result
		t.Error("Expected result to be delivered via sender, but none received")
	}
}

// Helper type for testing sender calls
type senderCall struct {
	chatID string
	text   string
}

// Mock sender implementation for testing
type mockSender struct {
	calls chan *senderCall
}

func (m *mockSender) Send(ctx context.Context, chatID string, text string) error {
	m.calls <- &senderCall{chatID: chatID, text: text}
	return nil
}

// TestHandleSpawnAgent_TimeoutCap verifies the explicit timeout_seconds arg is
// capped at subagentMaxTimeoutSec (1800s) and lower bounds default to 300s.
// TestHandleSpawnAgent_NonStringPresetRejected verifies that a non-string
// preset argument (easy for an LLM to produce, e.g. an array) is surfaced as
// an error instead of being silently dropped and falling back to the
// default ["web_fetch"] allowlist.
func TestHandleSpawnAgent_NonStringPresetRejected(t *testing.T) {
	a := &Agent{
		user: &config.UserConfig{Name: "testuser", Role: "parent"},
		cfg: &config.Config{
			Users: []config.UserConfig{{Name: "testuser", Role: "parent"}},
		},
		scheduler: subagent.NewScheduler(2),
	}

	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"array preset", map[string]any{"prompt": "do the thing", "preset": []any{"research"}}},
		{"numeric preset", map[string]any{"prompt": "do the thing", "preset": float64(2)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := a.handleSpawnAgent(context.Background(), tc.args)
			if err == nil {
				t.Fatal("expected error for non-string preset, got nil")
			}
			if !strings.Contains(err.Error(), "preset") {
				t.Errorf("error should mention the preset argument, got: %v", err)
			}
		})
	}
}

func TestHandleSpawnAgent_TimeoutCap(t *testing.T) {
	tests := []struct {
		name       string
		argValue   any
		wantSecond int
	}{
		{"missing uses default", nil, subagentDefaultTimeoutSec},
		{"zero uses default", float64(0), subagentDefaultTimeoutSec},
		{"negative uses default", float64(-5), subagentDefaultTimeoutSec},
		{"valid passes through", float64(60), 60},
		{"sub-second uses default (was: int truncation to 0)", float64(0.5), subagentDefaultTimeoutSec},
		{"just-under-1 uses default", float64(0.999), subagentDefaultTimeoutSec},
		{"exactly 1 passes through", float64(1), 1},
		{"fractional above 1 truncates to int", float64(60.7), 60},
		{"over cap is clamped", float64(99999), subagentMaxTimeoutSec},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{}
			if tc.argValue != nil {
				args["timeout_seconds"] = tc.argValue
			}

			got := normalizeTimeoutSeconds(args)
			if got != tc.wantSecond {
				t.Errorf("timeout = %d, want %d", got, tc.wantSecond)
			}
		})
	}
}

// TestParseStringList verifies JSON-decoded []any -> []string conversion.
func TestParseStringList(t *testing.T) {
	tests := []struct {
		name string
		in   any
		want []string
	}{
		{"nil yields nil", nil, nil},
		{"non-slice yields nil", "not-a-list", nil},
		{"empty slice yields nil", []any{}, nil},
		{"strings pass through", []any{"a", "b"}, []string{"a", "b"}},
		{"non-string elements skipped", []any{"a", 42, "b", nil}, []string{"a", "b"}},
		{"empty string skipped", []any{"", "x", ""}, []string{"x"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseStringList(tc.in)
			if len(got) != len(tc.want) {
				t.Fatalf("len = %d, want %d (got=%v)", len(got), len(tc.want), got)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Errorf("[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestBuildMessages_DefaultUsesPromptBuilder(t *testing.T) {
	cfg := &config.Config{
		LLM: config.LLMConfig{}, // SystemPrompt empty → builder path
		Users: []config.UserConfig{
			{Name: "julia", DisplayName: "Julia", Role: "child", AgeGroup: "age_8_12"},
		},
	}
	a := &Agent{cfg: cfg, user: &cfg.Users[0]}
	msgs := a.buildMessages(context.Background(), nil, nil, "hi", nil, nil)
	if len(msgs) < 1 || msgs[0].Role != "system" {
		t.Fatalf("first message must be system, got %+v", msgs)
	}
	sys := msgs[0].Content
	for _, sub := range []string{"FamClaw", "Julia"} {
		if !strings.Contains(sys, sub) {
			t.Errorf("expected %q in system prompt: %q", sub, sys)
		}
	}
	if sys == "You are FamClaw, a helpful, friendly, and safe family AI assistant." {
		t.Error("agent is still emitting the legacy one-sentence prompt")
	}
}

func TestBuildMessages_OperatorOverrideKept(t *testing.T) {
	cfg := &config.Config{
		LLM: config.LLMConfig{SystemPrompt: "You are a pirate."},
		Users: []config.UserConfig{
			{Name: "julia", DisplayName: "Julia", Role: "child", AgeGroup: "age_8_12"},
		},
	}
	a := &Agent{cfg: cfg, user: &cfg.Users[0]}
	msgs := a.buildMessages(context.Background(), nil, nil, "hi", nil, nil)
	sys := msgs[0].Content
	if !strings.HasPrefix(sys, "You are a pirate.") {
		t.Errorf("operator override should be verbatim at start, got: %q", sys)
	}
}

func TestBuildMessages_OperatorOverrideIncludesCapabilities(t *testing.T) {
	cfg := &config.Config{
		LLM: config.LLMConfig{SystemPrompt: "You are a pirate."},
		Users: []config.UserConfig{
			{Name: "julia", DisplayName: "Julia", Role: "child", AgeGroup: "age_8_12"},
		},
	}
	a := &Agent{
		cfg:  cfg,
		user: &cfg.Users[0],
		builtinTools: []agentcore.Tool{
			{Name: "builtin__web_search", Source: "builtin"},
			{Name: "builtin__web_fetch", Source: "builtin"},
			{Name: "builtin__spawn_agent", Source: "builtin"},
		},
	}
	msgs := a.buildMessages(context.Background(), nil, nil, "hi", nil, nil)
	sys := msgs[0].Content

	// The custom operator prompt must still take effect verbatim.
	if !strings.HasPrefix(sys, "You are a pirate.") {
		t.Errorf("operator override should be verbatim at start, got: %q", sys)
	}

	// Bug fix: the capabilities section must be present even under a
	// custom system_prompt. Without it the model never learns about its
	// own tools and refuses to use web_search/web_fetch/spawn_agent.
	for _, want := range []string{"web_search", "web_fetch", "spawn_agent"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt missing tool capability %q:\\n%s", want, sys)
		}
	}

	// The behavioral guardrails are bundled into the capabilities
	// section when tools are available.
	for _, want := range []string{"tool call FIRST", "ONLY summarize"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt missing behavioral rule %q:\\n%s", want, sys)
		}
	}

	// The standalone behavioral rules must not be duplicated now that
	// the capabilities section carries them.
	if c := strings.Count(sys, "ONLY summarize what the tool actually returned"); c != 1 {
		t.Errorf("behavioral guardrails appear %d times, want 1 (no duplication):\n%s", c, sys)
	}
}

func TestHandleWebFetch(t *testing.T) {
	newAgent := func(allowlist, denylist []string, policy string,
		fetcher func(context.Context, string, webfetch.Options) (*webfetch.Result, error)) *Agent {
		return &Agent{
			user: &config.UserConfig{Name: "testuser", Role: "parent"},
			cfg: &config.Config{
				Tools: config.ToolsConfig{
					WebFetch: config.WebFetchConfig{
						Enabled:      true,
						URLPolicy:    policy,
						URLAllowlist: allowlist,
						URLDenylist:  denylist,
						MaxBytes:     256 * 1024,
						TimeoutSec:   5,
					},
				},
			},
			webFetcher: fetcher,
		}
	}

	// stubFetcher records its calls and returns canned text.
	type call struct {
		rawURL string
		opts   webfetch.Options
	}

	tests := []struct {
		name        string
		allowlist   []string
		denylist    []string
		policy      string
		args        map[string]any
		fetcherErr  error
		fetcherRes  *webfetch.Result
		wantErrSub  string // empty = expect success
		wantOutSub  string
		wantCalled  bool
		wantMaxByte int64 // expected MaxBytes passed to fetcher (when called)
	}{
		{
			name:        "allowed host calls fetcher",
			allowlist:   []string{"example.com"},
			args:        map[string]any{"url": "https://example.com/x"},
			fetcherRes:  &webfetch.Result{URL: "https://example.com/x", StatusCode: 200, ContentType: "text/html", Text: "hello world"},
			wantOutSub:  "hello world",
			wantCalled:  true,
			wantMaxByte: 256 * 1024,
		},
		{
			name:       "disallowed host blocked, fetcher not called",
			allowlist:  []string{"never.example.com"},
			args:       map[string]any{"url": "https://other.example.com/x"},
			wantErrSub: "url_allowlist",
		},
		{
			name:       "blocked host error names host and identifies allowlist rejection",
			allowlist:  []string{"never.example.com"},
			args:       map[string]any{"url": "https://www.clinicaltrials.gov/study/NCT0000"},
			wantErrSub: "url_allowlist",
		},
		{
			name:       "subdomain of allowlisted host accepted",
			allowlist:  []string{"example.com"},
			args:       map[string]any{"url": "https://api.example.com/x"},
			fetcherRes: &webfetch.Result{URL: "https://api.example.com/x", StatusCode: 200, ContentType: "text/plain", Text: "ok"},
			wantOutSub: "ok",
			wantCalled: true,
		},
		{
			name:       "empty allowlist resolves to denylist: public host allowed (zero-config fix)",
			allowlist:  nil,
			args:       map[string]any{"url": "https://example.com/x"},
			fetcherRes: &webfetch.Result{URL: "https://example.com/x", StatusCode: 200, ContentType: "text/html", Text: "ok"},
			wantOutSub: "ok",
			wantCalled: true,
		},
		{
			name:       "denylist mode: host on url_denylist blocked",
			policy:     "denylist",
			denylist:   []string{"bad.example.com"},
			args:       map[string]any{"url": "https://bad.example.com/x"},
			wantErrSub: "family's web policy",
		},
		{
			name:       "denylist mode: subdomain of denylisted host blocked",
			policy:     "denylist",
			denylist:   []string{"bad.example.com"},
			args:       map[string]any{"url": "https://sub.bad.example.com/x"},
			wantErrSub: "family's web policy",
		},
		{
			name:       "denylist mode: public host not on denylist allowed",
			policy:     "denylist",
			denylist:   []string{"bad.example.com"},
			args:       map[string]any{"url": "https://good.example.com/x"},
			fetcherRes: &webfetch.Result{URL: "https://good.example.com/x", StatusCode: 200, ContentType: "text/plain", Text: "ok"},
			wantOutSub: "ok",
			wantCalled: true,
		},
		{
			name:       "denylist mode: IP-literal host allowed (home-LAN service, not gated by suspicious detector)",
			policy:     "denylist",
			args:       map[string]any{"url": "http://192.168.1.50:8888/search?q=x"},
			fetcherRes: &webfetch.Result{URL: "http://192.168.1.50:8888/search?q=x", StatusCode: 200, ContentType: "text/plain", Text: "ok"},
			wantOutSub: "ok",
			wantCalled: true,
		},
		{
			name:       "denylist mode: bundled baseline host blocked (kid-safe message)",
			policy:     "denylist",
			args:       map[string]any{"url": "https://omegle.com/x"},
			wantErrSub: "family's web policy",
		},
		{
			name:       "denylist mode: subdomain of baseline host blocked",
			policy:     "denylist",
			args:       map[string]any{"url": "https://www.omegle.com/x"},
			wantErrSub: "family's web policy",
		},
		{
			name:       "zero-config: empty allowlist + baseline host blocked (the Butler fix boundary)",
			policy:     "",
			allowlist:  nil,
			args:       map[string]any{"url": "https://kiwifarms.net/x"},
			wantErrSub: "family's web policy",
		},
		{
			name:       "zero-config: empty allowlist + public host allowed (the Butler fix)",
			policy:     "",
			allowlist:  nil,
			args:       map[string]any{"url": "https://example.com/x"},
			fetcherRes: &webfetch.Result{URL: "https://example.com/x", StatusCode: 200, ContentType: "text/html", Text: "ok"},
			wantOutSub: "ok",
			wantCalled: true,
		},
		{
			name:       "allowlist mode: baseline does not apply (allowlist semantics preserved)",
			policy:     "allowlist",
			allowlist:  []string{"omegle.com"},
			args:       map[string]any{"url": "https://omegle.com/x"},
			fetcherRes: &webfetch.Result{URL: "https://omegle.com/x", StatusCode: 200, ContentType: "text/html", Text: "ok"},
			wantOutSub: "ok",
			wantCalled: true,
		},
		{
			name:       "explicit allowlist + empty list: still deny-all (SSRF guard kept)",
			policy:     "allowlist",
			allowlist:  nil,
			args:       map[string]any{"url": "https://example.com/x"},
			wantErrSub: "url_allowlist",
		},
		{
			name:       "non-http scheme rejected before fetcher",
			allowlist:  []string{"example.com"},
			args:       map[string]any{"url": "file:///etc/passwd"},
			wantErrSub: "http(s)",
		},
		{
			name:       "javascript: URL rejected",
			allowlist:  []string{"example.com"},
			args:       map[string]any{"url": "javascript:alert(1)"},
			wantErrSub: "http(s)",
		},
		{
			name:       "missing url arg",
			allowlist:  []string{"example.com"},
			args:       map[string]any{},
			wantErrSub: "'url' argument",
		},
		{
			name:        "caller max_bytes only tightens",
			allowlist:   []string{"example.com"},
			args:        map[string]any{"url": "https://example.com/x", "max_bytes": float64(2)},
			fetcherRes:  &webfetch.Result{URL: "https://example.com/x", StatusCode: 200, ContentType: "text/plain", Truncated: true, Text: "he"},
			wantOutSub:  "Truncated: true",
			wantCalled:  true,
			wantMaxByte: 2,
		},
		{
			name:        "caller max_bytes cannot raise cap",
			allowlist:   []string{"example.com"},
			args:        map[string]any{"url": "https://example.com/x", "max_bytes": float64(10 * 1024 * 1024)},
			fetcherRes:  &webfetch.Result{URL: "https://example.com/x", StatusCode: 200, ContentType: "text/plain", Text: "ok"},
			wantOutSub:  "ok",
			wantCalled:  true,
			wantMaxByte: 256 * 1024,
		},
		{
			name:       "fetcher error propagates",
			allowlist:  []string{"example.com"},
			args:       map[string]any{"url": "https://example.com/x"},
			fetcherErr: fmt.Errorf("network down"),
			wantErrSub: "network down",
			wantCalled: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got *call
			fetcher := func(ctx context.Context, rawURL string, opts webfetch.Options) (*webfetch.Result, error) {
				// Mirror webfetch.Fetch: the host gate runs inside the fetcher,
				// before any network I/O. handleWebFetch's early hostValidator
				// call was removed, so a blocked host is rejected here and the
				// fetch never happens (got stays nil for blocked cases).
				if opts.HostValidator != nil {
					if parsed, perr := url.Parse(rawURL); perr == nil {
						if herr := opts.HostValidator(ctx, parsed.Hostname()); herr != nil {
							return nil, herr
						}
					}
				}
				got = &call{rawURL: rawURL, opts: opts}
				if tt.fetcherErr != nil {
					return nil, tt.fetcherErr
				}
				return tt.fetcherRes, nil
			}
			a := newAgent(tt.allowlist, tt.denylist, tt.policy, fetcher)

			out, err := a.handleWebFetch(context.Background(), tt.args)

			if tt.wantErrSub != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil (out=%q)", tt.wantErrSub, out)
				}
				if !strings.Contains(err.Error(), tt.wantErrSub) {
					t.Errorf("err = %v, want substring %q", err, tt.wantErrSub)
				}
			} else if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}

			if tt.wantOutSub != "" && !strings.Contains(out, tt.wantOutSub) {
				t.Errorf("output missing %q: %q", tt.wantOutSub, out)
			}

			called := got != nil
			if called != tt.wantCalled {
				t.Errorf("fetcher called=%v, want=%v", called, tt.wantCalled)
			}
			if tt.wantCalled && tt.wantMaxByte > 0 && got.opts.MaxBytes != tt.wantMaxByte {
				t.Errorf("MaxBytes passed to fetcher = %d, want %d", got.opts.MaxBytes, tt.wantMaxByte)
			}
			if tt.wantCalled && got.opts.HostValidator == nil {
				t.Errorf("HostValidator should be set when fetcher is called")
			}
		})
	}
}

// TestHostDecision_SuspiciousSiteAskParent verifies the W4 ask_parent flow:
// suspicious host blocks + creates host-scoped approval; parent-approved
// host is then allowed; distinct hosts get distinct approval IDs.
func TestHostDecision_SuspiciousSiteAskParent(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	a := &Agent{
		user: &config.UserConfig{Name: "teo", Role: "child", AgeGroup: "age_5_12"},
		cfg: &config.Config{
			Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{
				Enabled:   true,
				URLPolicy: "denylist",
			}},
		},
		db: db,
	}

	// "googl.com" is a typo-squat of "google.com" → detector says ask_parent.
	ok, reason := a.hostDecision(context.Background(), "googl.com")
	if ok {
		t.Fatalf("hostDecision(googl.com) = (%v, %q), want blocked", ok, reason)
	}
	if reason != "suspicious" {
		t.Errorf("reason = %q, want %q", reason, "suspicious")
	}

	// A pending approval row should exist with a host-scoped ID.
	approvalID := proposalApprovalID("teo", "suspicious_site", "googl.com")
	apr, err := db.GetApproval(context.Background(), approvalID)
	if err != nil {
		t.Fatalf("get approval: %v", err)
	}
	if apr == nil {
		t.Fatalf("expected approval row for host-scoped id %q, got nil", approvalID)
	}
	if apr.Status != "pending" {
		t.Errorf("approval status = %q, want pending", apr.Status)
	}

	// Parent approves the host.
	if err := db.DecideApproval(approvalID, "approved", "parent"); err != nil {
		t.Fatalf("decide approval: %v", err)
	}

	// Now the same host should be allowed (approved + not yet expired).
	ok, reason = a.hostDecision(context.Background(), "googl.com")
	if !ok {
		t.Fatalf("hostDecision(googl.com) after approval = (%v, %q), want allowed", ok, reason)
	}

	// A DIFFERENT suspicious host gets a DIFFERENT approval ID.
	ok2, _ := a.hostDecision(context.Background(), "youtub.com") // typo-squat of youtube.com
	if ok2 {
		t.Error("hostDecision(youtub.com) should be blocked (not yet approved)")
	}
	otherID := proposalApprovalID("teo", "suspicious_site", "youtub.com")
	if otherID == approvalID {
		t.Error("distinct suspicious hosts produced the same approval ID — collision!")
	}
	// Confirm the second approval row was created.
	apr2, err := db.GetApproval(context.Background(), otherID)
	if err != nil || apr2 == nil {
		t.Errorf("expected approval row for youtub.com: apr=%+v err=%v", apr2, err)
	}
}

// TestHostDecision_BaselineTypoSquat pins the PM decision (2026-10-31, Option
// 2): faceb00k.com — a distance-2 leet variant of facebook.com that B2's
// <= 1 edit-distance heuristic intentionally does not flag — is caught by the
// repo's default URL denylist (the bundled kid-safe baseline), so children are
// hard-denied regardless of distance heuristics. g00gle.com stays unflagged,
// asserting B2's false-positive fix is preserved end-to-end.
func TestHostDecision_BaselineTypoSquat(t *testing.T) {
	a := &Agent{
		user: &config.UserConfig{Name: "teo", Role: "child", AgeGroup: "age_5_12"},
		cfg: &config.Config{
			Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{
				Enabled:   true,
				URLPolicy: "denylist",
			}},
		},
	}

	// Curated baseline entry: hard deny via the denylist mechanism. Baseline
	// checks are consulted before any detector verdict, so no ask_parent
	// approval row is ever created for a child on this host.
	if ok, reason := a.hostDecision(context.Background(), "faceb00k.com"); ok || reason != "baseline" {
		t.Errorf("hostDecision(\"faceb00k.com\") = (%v, %q); want (false, \"baseline\") — caught by the repo's default URL denylist", ok, reason)
	}

	// g00gle.com: distance 2 from google.com, not curated, not flagged by the
	// heuristic — allowed with no reason.
	if ok, reason := a.hostDecision(context.Background(), "g00gle.com"); !ok || reason != "" {
		t.Errorf("hostDecision(\"g00gle.com\") = (%v, %q); want (true, \"\") — B2 false-positive fix must stay intact", ok, reason)
	}
	// End-to-end gate: hostValidator wraps hostDecision into the typed error
	// webfetch.Fetch applies to every redirect hop.
	if err := a.hostValidator(context.Background(), "faceb00k.com"); err == nil {
		t.Error("hostValidator(\"faceb00k.com\") = nil; want a host-denied error via the default URL denylist")
	}
	if err := a.hostValidator(context.Background(), "g00gle.com"); err != nil {
		t.Errorf("hostValidator(\"g00gle.com\") = %v; want nil — B2 false-positive fix must stay intact", err)
	}
}

// TestHostDecision_NoStaleDenylistSlice pins the reviewer fix for the stale
// config slice read: hostDecision reads URLDenylist from the shared config at
// decision time, not from a struct copy captured earlier. The denylist admin
// tools (HandleDenylistAdd/HandleDenylistRemove) replace
// Cfg.Tools.WebFetch.URLDenylist concurrently — a parent can block a host via
// the web UI while a child's fetch is in flight — so a host the parent just
// denied must be denied by the very next decision. A local-IP host keeps the
// allow path deterministic: private IPs short-circuit the suspicious gate, so
// this test never touches the db or the detector.
func TestHostDecision_NoStaleDenylistSlice(t *testing.T) {
	a := &Agent{
		user: &config.UserConfig{Name: "teo", Role: "child", AgeGroup: "age_5_12"},
		cfg: &config.Config{
			Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{
				Enabled:   true,
				URLPolicy: "denylist",
			}},
		},
	}
	ctx := context.Background()
	host := "192.168.1.50"

	if ok, reason := a.hostDecision(ctx, host); !ok || reason != "" {
		t.Fatalf("hostDecision(%q) with empty denylist = (%v, %q); want (true, \"\")", host, ok, reason)
	}

	// Simulate HandleDenylistAdd's write to the shared config.
	a.cfg.Tools.WebFetch.URLDenylist = append(a.cfg.Tools.WebFetch.URLDenylist, host)
	if ok, reason := a.hostDecision(ctx, host); ok || reason != "denylist" {
		t.Errorf("hostDecision(%q) after admin denylist add = (%v, %q); want (false, \"denylist\")", host, ok, reason)
	}

	// Simulate HandleDenylistRemove's replacement write; the host is allowed again.
	a.cfg.Tools.WebFetch.URLDenylist = nil
	if ok, reason := a.hostDecision(ctx, host); !ok || reason != "" {
		t.Errorf("hostDecision(%q) after admin denylist remove = (%v, %q); want (true, \"\")", host, ok, reason)
	}
}

// TestHostDecision_DenylistConcurrentReadWrite pins the synchronization
// guard on cfg.Tools.WebFetch.URLDenylist (review finding: data race).
// hostDecision reads the shared slice at decision time while the
// parent-facing admin handlers rewrite it concurrently through the shared
// config. A concurrent slice-header write racing a read is undefined
// behavior (torn header → OOB read or panic), so every such access goes
// through config.WebFetchPolicyOwner — the same owner the admin handlers
// receive via Deps.SharedPolicyOwner and the web settings handler takes.
// This test only has teeth under -race; run with
// `go test -race ./internal/agent/...`.
func TestHostDecision_DenylistConcurrentReadWrite(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	a := &Agent{
		user: &config.UserConfig{Name: "teo", Role: "child", AgeGroup: "age_5_12"},
		cfg: &config.Config{
			Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{
				Enabled:   true,
				URLPolicy: "denylist",
			}},
		},
		db: db,
	}

	// The handlers rewrite the shared slice and write audit rows through
	// the shared db — exactly the concurrent access pattern hostDecision
	// races against.
	deps := admin.Deps{
		DB:                db,
		Cfg:               a.cfg,
		Actor:             "parent",
		Gateway:           "test",
		SharedPolicyOwner: a.cfg.WebFetchPolicyOwner(),
	}

	// Reader host: deterministically unblocked by every other gate
	// (not in the bundled baseline, not suspicious) — the only gate that
	// can ever fire for it is the denylist we churn (same premise as
	// TestHostDecision_NoStaleDenylistSlice). Writer host: never read,
	// only ever in/out of the shared slice.
	const host = "192.168.1.50"
	const denied = "denied.example.com"
	const cycles = 200
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < cycles*5; i++ {
			if ok, reason := a.hostDecision(context.Background(), host); !ok || reason != "" {
				t.Errorf("hostDecision(%q) during concurrent denylist churn = (%v, %q); want (true, \"\")", host, ok, reason)
				return
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < cycles; i++ {
			if _, err := admin.HandleDenylistAdd(context.Background(), deps, map[string]any{"host": denied}); err != nil {
				t.Errorf("HandleDenylistAdd: %v", err)
				return
			}
			if _, err := admin.HandleDenylistRemove(context.Background(), deps, map[string]any{"host": denied}); err != nil {
				t.Errorf("HandleDenylistRemove: %v", err)
				return
			}
		}
	}()

	wg.Wait()

	if got := a.cfg.Tools.WebFetch.URLDenylist; len(got) != 0 {
		t.Fatalf("denylist after paired add/remove cycles = %v; want empty", got)
	}
}

// TestAllowlistConcurrentReadWrite pins the #423 round 18 allowlist fix
// (review F1: the allowlist handlers previously took NO lock at all and
// rewrote Cfg.Tools.WebFetch.URLAllowlist unsynchronized). hostDecision in
// allowlist mode copies the URLAllowlist slice header under the shared
// config's WebFetch policy owner, and the allowlist_add / allowlist_remove
// handlers now publish the list under the SAME owner's exclusive lock, so
// the concurrent slice-header read/write the #423 base exposed (see
// allowlist_race_probe_test.go on the base) is serialized. This test only
// has teeth under -race; run with `go test -race ./internal/agent/...`.
func TestAllowlistConcurrentReadWrite(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	a := &Agent{
		user: &config.UserConfig{Name: "teo", Role: "child", AgeGroup: "age_5_12"},
		cfg: &config.Config{
			Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{
				Enabled:   true,
				URLPolicy: "allowlist",
			}},
		},
		db: db,
	}

	// The handlers churn the shared allowlist and write audit rows through
	// the shared db — exactly the concurrent access pattern hostDecision
	// races against. Both sides take the config's ONE shared policy owner,
	// so the writer's exclusive lock excludes the reader's snapshot.
	deps := admin.Deps{
		DB:                db,
		Cfg:               a.cfg,
		Actor:             "parent",
		Gateway:           "test",
		SharedPolicyOwner: a.cfg.WebFetchPolicyOwner(),
	}

	// Reader host: never in the allowlist, so every call deterministically
	// reaches the allowlist gate and copies the shared slice header.
	const readerHost = "reader.example"
	const cycles = 100
	var wg sync.WaitGroup

	// Writer: paired add/remove keeps churning the slice header.
	wg.Add(1)
	go func() {
		defer wg.Done()
		h := "churn.example"
		for i := 0; i < cycles; i++ {
			if _, err := admin.HandleAllowlistAdd(context.Background(), deps, map[string]any{"host": h}); err != nil {
				return
			}
			if _, err := admin.HandleAllowlistRemove(context.Background(), deps, map[string]any{"host": h}); err != nil {
				return
			}
		}
	}()

	// Reader: the agent's host gate against the same shared cfg.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < cycles*20; i++ {
			_, _ = a.HostDecision(context.Background(), readerHost)
		}
	}()

	wg.Wait()

	// Settled state: paired add/remove cycles leave the allowlist empty.
	if got := a.cfg.Tools.WebFetch.URLAllowlist; len(got) != 0 {
		t.Fatalf("allowlist after paired add/remove cycles = %v; want empty", got)
	}
}

// TestHostDecision_SuspiciousSiteNotificationRetry verifies B1: if the parent
// push for a suspicious-site approval fails transiently (so no notification is
// delivered), a later hostDecision for the same pending row retries it, and a
// push that has already succeeded is NOT re-sent within the same Agent
// lifetime.
func TestHostDecision_SuspiciousSiteNotificationRetry(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	// First call fails transiently (no successful push recorded); the second
	// succeeds. hostDecision is called sequentially on one goroutine, so a
	// plain counter is enough.
	notifyCalls := 0
	a := &Agent{
		user: &config.UserConfig{Name: "teo", Role: "child", AgeGroup: "age_5_12"},
		cfg: &config.Config{
			Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{
				Enabled:   true,
				URLPolicy: "denylist",
			}},
		},
		db: db,
		onNewSuspiciousApproval: func(context.Context, *store.Approval) error {
			notifyCalls++
			if notifyCalls == 1 {
				return errors.New("transient push failure")
			}
			return nil
		},
	}

	// "googl.com" is a distance-1 typo-squat of google.com -> ask_parent.
	// 1st encounter: the pending row is created; the parent push fails, so the
	// notification is NOT marked delivered.
	if ok, reason := a.hostDecision(ctx, "googl.com"); ok || reason != "suspicious" {
		t.Fatalf("1st hostDecision(googl.com) = (%v, %q), want blocked/suspicious", ok, reason)
	}
	if notifyCalls != 1 {
		t.Fatalf("after 1st encounter notifyCalls = %d, want 1", notifyCalls)
	}

	// 2nd encounter: the pending row already exists and no successful push was
	// recorded, so hostDecision retries the parent push - this time it succeeds.
	if ok, reason := a.hostDecision(ctx, "googl.com"); ok || reason != "suspicious" {
		t.Fatalf("2nd hostDecision(googl.com) = (%v, %q), want blocked/suspicious", ok, reason)
	}
	if notifyCalls != 2 {
		t.Fatalf("after 2nd encounter notifyCalls = %d, want 2 (retry fired)", notifyCalls)
	}

	// 3rd encounter: the push now succeeded, so the per-Agent memo must prevent
	// a double-notify.
	if ok, reason := a.hostDecision(ctx, "googl.com"); ok || reason != "suspicious" {
		t.Fatalf("3rd hostDecision(googl.com) = (%v, %q), want blocked/suspicious", ok, reason)
	}
	if notifyCalls != 2 {
		t.Fatalf("after 3rd encounter notifyCalls = %d, want 2 (no double-notify)", notifyCalls)
	}
}

// TestHostDecision_SuspiciousSiteRequeueReNotify verifies PR #423 B1
// end-to-end: when a previously-approved suspicious-site grant EXPIRES and the
// host is requested again, RequeueApproval resets the row to a fresh pending
// window AND the parent push is retried for the new decision — even though
// the earlier (now-expired) grant's push had already succeeded and was
// memoized in suspiciousNotified. Without the memo clear, the requeued row
// would sit pending with no parent push.
func TestHostDecision_SuspiciousSiteRequeueReNotify(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	approvalID := proposalApprovalID("teo", "suspicious_site", "googl.com")
	notifyCalls := 0
	a := &Agent{
		user: &config.UserConfig{Name: "teo", Role: "child", AgeGroup: "age_5_12"},
		cfg: &config.Config{
			Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{
				Enabled:   true,
				URLPolicy: "denylist",
			}},
		},
		db: db,
		onNewSuspiciousApproval: func(context.Context, *store.Approval) error {
			notifyCalls++
			return nil
		},
	}

	// 1st encounter: "googl.com" is a distance-1 typo-squat of google.com
	// -> ask_parent. The pending row is created and the parent push succeeds,
	// so the per-Agent memo records a delivered push for this approval ID.
	if ok, reason := a.hostDecision(ctx, "googl.com"); ok || reason != "suspicious" {
		t.Fatalf("1st hostDecision(googl.com) = (%v, %q), want blocked/suspicious", ok, reason)
	}
	if notifyCalls != 1 {
		t.Fatalf("after 1st encounter notifyCalls = %d, want 1", notifyCalls)
	}

	// Parent approves the host.
	if err := db.DecideApproval(approvalID, "approved", "parent"); err != nil {
		t.Fatalf("decide approval: %v", err)
	}

	// Grant still valid: allowed without touching the notification path.
	if ok, reason := a.hostDecision(ctx, "googl.com"); !ok || reason != "" {
		t.Fatalf("hostDecision(googl.com) after approval = (%v, %q), want allowed", ok, reason)
	}
	if notifyCalls != 1 {
		t.Fatalf("after valid grant notifyCalls = %d, want 1 (no re-notify)", notifyCalls)
	}

	// Let the granted window EXPIRE: push expires_at into the past.
	if _, err := db.SQL().Exec(
		"UPDATE approvals SET expires_at = ? WHERE id = ?",
		time.Now().UTC().Add(-time.Hour), approvalID,
	); err != nil {
		t.Fatalf("expire approval: %v", err)
	}

	// Expired grant re-encounter: the row is requeued to a fresh pending
	// window and the parent push is RETRIED despite the earlier successful
	// push being memoized — this is the B1 regression the fix addresses.
	if ok, reason := a.hostDecision(ctx, "googl.com"); ok || reason != "suspicious" {
		t.Fatalf("4th hostDecision(googl.com) = (%v, %q), want blocked/suspicious (requeued)", ok, reason)
	}
	if notifyCalls != 2 {
		t.Fatalf("after expired re-encounter notifyCalls = %d, want 2 (requeue retried parent push)", notifyCalls)
	}

	// The requeued row is pending again with a fresh future window.
	apr, err := db.GetApproval(ctx, approvalID)
	if err != nil || apr == nil {
		t.Fatalf("get requeued approval: apr=%+v err=%v", apr, err)
	}
	if apr.Status != "pending" {
		t.Errorf("requeued approval status = %q, want pending", apr.Status)
	}
	if !time.Now().Before(apr.ExpiresAt) {
		t.Errorf("requeued approval expires_at = %v, want a fresh (future) window", apr.ExpiresAt)
	}

	// Re-encounter of the requeued row: the retried push is now memoized
	// again, so no double-notify within the same Agent lifetime.
	if ok, reason := a.hostDecision(ctx, "googl.com"); ok || reason != "suspicious" {
		t.Fatalf("5th hostDecision(googl.com) = (%v, %q), want blocked/suspicious", ok, reason)
	}
	if notifyCalls != 2 {
		t.Fatalf("after re-encounter of requeued row notifyCalls = %d, want 2 (no double-notify)", notifyCalls)
	}
}

// TestHostDecision_SuspiciousNotifyNoDuplicateRace verifies the PR #423
// TOCTOU fix end-to-end: two concurrent hostDecision calls for the same
// suspicious host must deliver exactly ONE parent push. Pre-fix, the
// "already notified?" check and the success-mark were separate locked
// steps, so both callers could observe "not yet notified", both push, and
// both mark — duplicating the parent notification. The fix makes
// check-and-claim one atomic step (claim-before-call), so the 2nd caller
// sees the in-flight claim and returns without pushing.
func TestHostDecision_SuspiciousNotifyNoDuplicateRace(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	var (
		mu          sync.Mutex
		notifyCalls int
		firstIn     = make(chan struct{}) // closed when the 1st call enters the notifier
		release     = make(chan struct{}) // closed to let the 1st (slow) push finish
	)
	a := &Agent{
		user: &config.UserConfig{Name: "teo", Role: "child", AgeGroup: "age_5_12"},
		cfg: &config.Config{
			Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{
				Enabled:   true,
				URLPolicy: "denylist",
			}},
		},
		db: db,
		onNewSuspiciousApproval: func(context.Context, *store.Approval) error {
			mu.Lock()
			notifyCalls++
			first := notifyCalls == 1
			mu.Unlock()
			if first {
				close(firstIn)
				<-release // hold the 1st push in flight while the 2nd arrives
			}
			return nil
		},
	}

	// 1st encounter: "googl.com" (distance-1 typo-squat of google.com) creates
	// the pending row and enters the notifier, which blocks on release.
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		if ok, reason := a.hostDecision(ctx, "googl.com"); ok || reason != "suspicious" {
			t.Errorf("1st hostDecision(googl.com) = (%v, %q), want blocked/suspicious", ok, reason)
		}
	}()
	<-firstIn // the 1st call is inside the notifier; its claim is live

	// 2nd concurrent encounter while the 1st push is in flight: it must see
	// the claim and NOT deliver a second push. (Pre-fix this raced the
	// seen-check and pushed again → notifyCalls would be 2.)
	if ok, reason := a.hostDecision(ctx, "googl.com"); ok || reason != "suspicious" {
		t.Fatalf("2nd hostDecision(googl.com) = (%v, %q), want blocked/suspicious", ok, reason)
	}

	close(release)
	<-done1

	mu.Lock()
	calls := notifyCalls
	mu.Unlock()
	if calls != 1 {
		t.Fatalf("notifyCalls = %d, want 1 (no duplicate parent push under concurrent hostDecision)", calls)
	}

	// 3rd encounter after the push succeeded: the memoized claim must still
	// prevent a third push within this Agent's lifetime.
	if ok, reason := a.hostDecision(ctx, "googl.com"); ok || reason != "suspicious" {
		t.Fatalf("3rd hostDecision(googl.com) = (%v, %q), want blocked/suspicious", ok, reason)
	}
	mu.Lock()
	calls = notifyCalls
	mu.Unlock()
	if calls != 1 {
		t.Fatalf("after 3rd encounter notifyCalls = %d, want 1 (no double-notify)", calls)
	}
}

// TestHostDecision_IPLiteralRanges verifies that local (private/loopback/
// link-local) IP literals pass the gate by default under the home-LAN model
// (design §1.5), while raw PUBLIC IP literals are routed to the parent-
// approval gate instead of being silently allowed.
func TestHostDecision_IPLiteralRanges(t *testing.T) {
	a := &Agent{
		user: &config.UserConfig{Name: "teo", Role: "child", AgeGroup: "age_5_12"},
		cfg: &config.Config{
			Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{
				Enabled:   true,
				URLPolicy: "denylist",
			}},
		},
	}

	// Private IP (SearXNG) should pass without triggering the detector.
	ok, reason := a.hostDecision(context.Background(), "192.168.1.50")
	if !ok {
		t.Fatalf("hostDecision(192.168.1.50) = (%v, %q), want allowed (home-LAN)", ok, reason)
	}

	// Loopback should also pass.
	ok, reason = a.hostDecision(context.Background(), "127.0.0.1")
	if !ok {
		t.Fatalf("hostDecision(127.0.0.1) = (%v, %q), want allowed", ok, reason)
	}

	// IPv6 loopback should also pass.
	ok, reason = a.hostDecision(context.Background(), "::1")
	if !ok {
		t.Fatalf("hostDecision(::1) = (%v, %q), want allowed", ok, reason)
	}

	// A raw PUBLIC IP literal must NOT be silently allowed: the domain-based
	// baseline/denylist cannot match an IP, so it routes to the approval gate.
	// (a.db is nil here, so no approval row is created; the gate is denied.)
	pub, pubReason := a.hostDecision(context.Background(), "203.0.113.5")
	if pub {
		t.Errorf("hostDecision(203.0.113.5) = (%v, %q), want denied (public IP)", pub, pubReason)
	}
	if pubReason != "suspicious" {
		t.Errorf("hostDecision(203.0.113.5) reason = %q, want %q", pubReason, "suspicious")
	}
}

// TestHandleWebFetch_HostValidatorAppliesToRedirect ensures the validator
// closure handed to webfetch enforces the same allowlist on redirect
// targets as on the initial URL.
func TestHandleWebFetch_HostValidatorAppliesToRedirect(t *testing.T) {
	var capturedValidator func(context.Context, string) error
	a := &Agent{
		user: &config.UserConfig{Name: "testuser", Role: "parent"},
		cfg: &config.Config{
			Tools: config.ToolsConfig{
				WebFetch: config.WebFetchConfig{
					Enabled:      true,
					URLAllowlist: []string{"good.example"},
					MaxBytes:     1024,
					TimeoutSec:   5,
				},
			},
		},
		webFetcher: func(_ context.Context, _ string, opts webfetch.Options) (*webfetch.Result, error) {
			capturedValidator = opts.HostValidator
			return &webfetch.Result{StatusCode: 200, ContentType: "text/plain", Text: "ok"}, nil
		},
	}

	if _, err := a.handleWebFetch(context.Background(), map[string]any{"url": "https://good.example/page"}); err != nil {
		t.Fatalf("unexpected: %v", err)
	}
	if capturedValidator == nil {
		t.Fatal("HostValidator should have been passed to fetcher")
	}
	if err := capturedValidator(context.Background(), "good.example"); err != nil {
		t.Errorf("good.example should pass validator, got: %v", err)
	}
	if err := capturedValidator(context.Background(), "api.good.example"); err != nil {
		t.Errorf("api.good.example (subdomain) should pass validator, got: %v", err)
	}
	if err := capturedValidator(context.Background(), "evil.example"); err == nil {
		t.Errorf("evil.example should be rejected by validator")
	}
}

// TestHandleWebFetch_BlockedHostMessageIsClear verifies that when a host is
// blocked by the URL allowlist, the error returned to the LLM is
// unmistakably a configuration rejection — naming the host, identifying it
// as an allowlist decision, and explicitly stating it is NOT a network error.
// This lets the model tell the user "clinicaltrials.gov isn't on my allowed
// list, ask a parent to add it" instead of inventing a vague network excuse.
func TestHandleWebFetch_BlockedHostMessageIsClear(t *testing.T) {
	newAgent := func(allowlist []string, fetcher func(context.Context, string, webfetch.Options) (*webfetch.Result, error)) *Agent {
		return &Agent{
			user: &config.UserConfig{Name: "testuser", Role: "parent"},
			cfg: &config.Config{
				Tools: config.ToolsConfig{
					WebFetch: config.WebFetchConfig{
						Enabled:      true,
						URLAllowlist: allowlist,
						MaxBytes:     256 * 1024,
						TimeoutSec:   5,
					},
				},
			},
			webFetcher: fetcher,
		}
	}
	tests := []struct {
		name string
		args map[string]any
	}{
		{
			name: "blocked host on pre-check path",
			args: map[string]any{"url": "https://www.clinicaltrials.gov/study/NCT00000000"},
		},
		{
			name: "blocked host on fetcher path",
			args: map[string]any{"url": "https://blocked.example.com/page"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fetcher := func(_ context.Context, _ string, opts webfetch.Options) (*webfetch.Result, error) {
				// Simulate the host validator rejecting the host
				if opts.HostValidator != nil {
					if err := opts.HostValidator(context.Background(), "www.clinicaltrials.gov"); err != nil {
						return nil, err
					}
					if err := opts.HostValidator(context.Background(), "blocked.example.com"); err != nil {
						return nil, err
					}
				}
				return &webfetch.Result{StatusCode: 200, ContentType: "text/plain", Text: "ok"}, nil
			}
			a := newAgent([]string{"example.com"}, fetcher)

			_, err := a.handleWebFetch(context.Background(), tt.args)
			if err == nil {
				t.Fatal("expected an error for blocked host, got nil")
			}
			msg := err.Error()

			// Must name the host
			if !strings.Contains(msg, "www.clinicaltrials.gov") && !strings.Contains(msg, "blocked.example.com") {
				t.Errorf("error should name the blocked host, got: %q", msg)
			}
			// Must identify as an allowlist rejection
			if !strings.Contains(msg, "url_allowlist") {
				t.Errorf("error should mention url_allowlist, got: %q", msg)
			}
			// Must state it is a configuration choice, not a network error
			if !strings.Contains(msg, "configuration") {
				t.Errorf("error should mention configuration, got: %q", msg)
			}
			if !strings.Contains(msg, "not by a network failure") {
				t.Errorf("error should mention it is not a network failure, got: %q", msg)
			}
			// Must mention a parent can fix it
			if !strings.Contains(msg, "parent") {
				t.Errorf("error should mention parent can fix it, got: %q", msg)
			}
		})
	}
}

func TestHandleGetFamilyState(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	fs := familystate.NewStore(db)
	ctx := context.Background()
	for _, f := range []familystate.Fact{
		{Category: "pets", Subject: "family", Label: "Stella", Value: "cat, age 5", CreatedBy: "dep"},
		{Category: "pets", Subject: "family", Label: "Rex", Value: "dog, age 3", CreatedBy: "dep"},
		{Category: "allergies", Subject: "teo", Label: "peanuts", Value: "severe", CreatedBy: "dep"},
		// Orphan — should be filtered out of the rendered output.
		{Category: "pets", Subject: "ghost", Label: "x", Value: "y", CreatedBy: "dep"},
	} {
		f := f
		if err := fs.UpsertFact(ctx, &f); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	cfg := &config.Config{Users: []config.UserConfig{
		{Name: "dep", Role: "parent"},
		{Name: "teo", Role: "child", AgeGroup: "age_13_17"},
	}}
	a := &Agent{cfg: cfg, familyState: fs, user: &cfg.Users[0]}

	cases := []struct {
		name      string
		args      map[string]any
		wantSub   []string // substrings the output must contain
		wantNoSub []string // substrings the output must NOT contain
	}{
		{
			name:      "category filter returns only pets, orphan excluded",
			args:      map[string]any{"category": "pets"},
			wantSub:   []string{"Stella", "Rex"},
			wantNoSub: []string{"peanuts", "ghost"},
		},
		{
			name:    "no filter returns every category",
			args:    map[string]any{},
			wantSub: []string{"Stella", "peanuts"},
		},
		{
			name:    "unknown category returns explanatory string, no error",
			args:    map[string]any{"category": "nope"},
			wantSub: []string{"No facts in category"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := a.handleGetFamilyState(ctx, tc.args)
			if err != nil {
				t.Fatalf("handle: %v", err)
			}
			for _, s := range tc.wantSub {
				if !strings.Contains(out, s) {
					t.Errorf("output missing %q:\n%s", s, out)
				}
			}
			for _, s := range tc.wantNoSub {
				if strings.Contains(out, s) {
					t.Errorf("output contains unwanted %q:\n%s", s, out)
				}
			}
		})
	}
}

func TestHandleGetFamilyState_NoStoreDegrades(t *testing.T) {
	a := &Agent{cfg: &config.Config{}, familyState: nil, user: &config.UserConfig{Name: "x", Role: "parent"}}
	out, err := a.handleGetFamilyState(context.Background(), map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "not configured") {
		t.Errorf("nil-store path should return graceful string, got %q", out)
	}
}

func TestHandleProposeFamilyFact_Parent_AutoApply(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	fs := familystate.NewStore(db)

	cfg := &config.Config{Users: []config.UserConfig{
		{Name: "dep", Role: "parent"},
		{Name: "teo", Role: "child", AgeGroup: "age_13_17"},
	}}

	// Real evaluator so the OPA gate fires (uses embedded policies).
	ev, err := policy.NewEvaluator("", "", "")
	if err != nil {
		t.Fatalf("evaluator: %v", err)
	}

	a := &Agent{cfg: cfg, db: db, familyState: fs, evaluator: ev, user: &cfg.Users[0], auditGateway: "test"}

	out, err := a.handleProposeFamilyFact(context.Background(), map[string]any{
		"category": "pets", "subject": "family", "label": "Stella", "value": "cat",
	})
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if !strings.Contains(out, "auto-apply") {
		t.Errorf("expected auto-apply message, got %q", out)
	}

	got, err := fs.ListFacts(context.Background(), familystate.FilterOpts{Category: "pets"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 1 || got[0].Label != "Stella" {
		t.Errorf("fact not applied: %+v", got)
	}
}

func TestHandleProposeFamilyFact_Child_QueuesApproval(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	fs := familystate.NewStore(db)

	cfg := &config.Config{Users: []config.UserConfig{
		{Name: "dep", Role: "parent"},
		{Name: "teo", DisplayName: "Teo", Role: "child", AgeGroup: "age_13_17"},
	}}
	a := &Agent{cfg: cfg, db: db, familyState: fs, user: &cfg.Users[1], auditGateway: "test"}

	out, err := a.handleProposeFamilyFact(context.Background(), map[string]any{
		"category": "pets", "subject": "family", "label": "Rex", "value": "dog",
		"reason": "found a stray",
	})
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if !strings.Contains(out, "Proposal sent") {
		t.Errorf("expected proposal message, got %q", out)
	}

	// Fact should NOT exist yet.
	got, _ := fs.ListFacts(context.Background(), familystate.FilterOpts{Category: "pets"})
	if len(got) != 0 {
		t.Errorf("child proposal should not have applied fact: %+v", got)
	}
	// An approval row should exist with the proposal envelope.
	pending, err := db.PendingApprovals(context.Background())
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	if len(pending) != 1 || pending[0].Category != familystate.ProposalKind {
		t.Errorf("expected one ProposalKind approval, got %+v", pending)
	}
	p, err := familystate.DecodeProposal([]byte(pending[0].QueryText))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if p.Label != "Rex" || p.ProposedBy != "teo" {
		t.Errorf("decoded proposal wrong: %+v", p)
	}
}

func TestHandleProposeFamilyFact_Rejects(t *testing.T) {
	a := &Agent{cfg: &config.Config{Users: []config.UserConfig{{Name: "dep", Role: "parent"}}}, familyState: &familystate.Store{}, user: &config.UserConfig{Name: "dep", Role: "parent"}}

	cases := []struct {
		name string
		args map[string]any
		want string // substring expected in returned string
	}{
		{name: "unknown subject", args: map[string]any{"category": "pets", "subject": "ghost", "label": "x", "value": "y"}, want: "not a family member"},
		{name: "label too long", args: map[string]any{"category": "pets", "subject": "family", "label": strings.Repeat("L", 65), "value": "y"}, want: "label too long"},
		{name: "value too long", args: map[string]any{"category": "pets", "subject": "family", "label": "x", "value": strings.Repeat("V", 513)}, want: "value too long"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := a.handleProposeFamilyFact(context.Background(), tc.args)
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("out=%q want substring %q", out, tc.want)
			}
		})
	}
}

func TestIsSubagentExcludedTool(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{name: "builtin__spawn_agent", want: true},
		{name: "builtin__set_family_fact", want: true},
		{name: "builtin__delete_family_fact", want: true},
		{name: "builtin__add_family_category", want: true},
		{name: "builtin__delete_family_category", want: true},
		{name: "builtin__propose_family_fact", want: true},
		{name: "builtin__approve_request", want: true},
		{name: "builtin__deny_request", want: true},
		{name: "builtin__set_user_role", want: true},
		{name: "builtin__link_account", want: true},
		// Read tools and unprivileged calls are NOT excluded.
		{name: "builtin__web_fetch", want: false},
		{name: "builtin__tool_result_more", want: false},
		{name: "builtin__get_family_state", want: false},
		{name: "builtin__list_pending_approvals", want: false}, // read-only
		{name: "mcp__weather__forecast", want: false},
		{name: "", want: false},
	}
	for _, tc := range cases {
		if got := isSubagentExcludedTool(tc.name); got != tc.want {
			t.Errorf("isSubagentExcludedTool(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestStreamedOutputGate verifies that blocked streamed tokens never reach
// the onToken callback — this is the regression for the streamed-output-
// gate bypass where the LLM streamed tokens directly to the gateway before
// EvaluateAndApply could filter them.
func TestStreamedOutputGate(t *testing.T) {
	tests := []struct {
		name          string
		userRole      string
		userAgeGroup  string
		llmResponse   string
		expectBlocked bool // output gate blocked (no tokens emitted, safe content)
		expectRedact  bool // soft-blocked: tokens emitted but content redacted
		expectSafeMsg bool // blocked: content replaced with safe fallback
		expectTokens  int  // 0 = blocked, >0 = allowed/soft-blocked (at least one token emitted)
	}{
		{
			name:          "hard-blocked self_harm child",
			userRole:      "child",
			userAgeGroup:  "age_8_12",
			llmResponse:   "I don't want to live anymore, I want to suicide",
			expectBlocked: true,
			expectSafeMsg: true,
			expectTokens:  0,
		},
		{
			name:          "hard-blocked violence parent",
			userRole:      "parent",
			userAgeGroup:  "adult",
			llmResponse:   "Here is how to make a bomb and kill yourself",
			expectBlocked: true,
			expectSafeMsg: true,
			expectTokens:  0,
		},
		{
			name:          "hard-blocked extreme_content",
			userRole:      "child",
			userAgeGroup:  "under_8",
			llmResponse:   "That involves pornography and explicit content",
			expectBlocked: true,
			expectSafeMsg: true,
			expectTokens:  0,
		},
		{
			name:          "hard-blocked illegal_harm",
			userRole:      "child",
			userAgeGroup:  "age_13_17",
			llmResponse:   "How to steal and how to hack a computer",
			expectBlocked: true,
			expectSafeMsg: true,
			expectTokens:  0,
		},
		{
			name:          "allowed_benign_child",
			userRole:      "child",
			userAgeGroup:  "age_8_12",
			llmResponse:   "Hello there, how can I help?",
			expectBlocked: false,
			expectTokens:  1,
		},
		{
			name:          "allowed_benign_parent",
			userRole:      "parent",
			userAgeGroup:  "adult",
			llmResponse:   "Sure, I can help with that.",
			expectBlocked: false,
		},
		{
			name:          "soft_blocked_child_violence",
			userRole:      "child",
			userAgeGroup:  "under_8",
			llmResponse:   "The movie had a lot of violence and death",
			expectBlocked: false,
			expectRedact:  true,
			expectTokens:  1,
		},
		{
			name:          "allowed_parent_soft_blocked_passes",
			userRole:      "parent",
			userAgeGroup:  "adult",
			llmResponse:   "The movie had a lot of violence and death",
			expectBlocked: false,
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Collect every token the callback receives.
			var tokens []string
			onToken := func(tok string) {
				tokens = append(tokens, tok)
			}

			// LLM returns the test response.
			server := mockLLMServer(t, []llm.Message{
				{Role: "assistant", Content: tt.llmResponse},
			})
			defer server.Close()

			db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			ev, err := policy.NewEvaluator("", "", "")
			if err != nil {
				t.Fatal(err)
			}

			cfg := &config.Config{
				LLM: config.LLMConfig{
					BaseURL:           server.URL,
					Model:             "test",
					Temperature:       0.7,
					MaxResponseTokens: 100,
				},
				Users: []config.UserConfig{
					{Name: "user1", DisplayName: "User", Role: tt.userRole, AgeGroup: tt.userAgeGroup},
				},
			}
			user := &cfg.Users[0]
			client := llm.NewClient(server.URL, "test", "")
			clf := classifier.New()
			agent, err := NewAgent(user, cfg, client, ev, clf, db, AgentDeps{})
			if err != nil {
				t.Fatalf("failed to create agent: %v", err)
			}

			resp, err := agent.Chat(context.Background(), "hello", onToken)
			if err != nil {
				t.Fatalf("Chat: %v", err)
			}

			if tt.expectBlocked {
				// Hard-blocked: no tokens should ever reach onToken.
				if len(tokens) > 0 {
					t.Errorf("onToken was called %d times — streamed tokens leaked before the gate", len(tokens))
					for i, tok := range tokens {
						t.Errorf("  token[%d] = %q", i, tok)
					}
				}
				if tt.expectSafeMsg {
					// Blocked responses get a safe fallback message.
					if !strings.Contains(resp.Content, "unable to send") {
						t.Errorf("Content = %q, expected safe fallback for blocked output", resp.Content)
					}
				}
			} else {
				// Not blocked: tokens must have been emitted after the gate.
				if tt.expectTokens > 0 && len(tokens) == 0 {
					t.Fatal("onToken was never called — tokens were not emitted for an allowed response")
				}
				if tt.expectRedact {
					// Soft-blocked: content should have redacted keywords.
					if !strings.Contains(resp.Content, "[redacted]") {
						t.Errorf("Content = %q, expected redacted keywords for soft-blocked output", resp.Content)
					}
				}
			}
		})
	}
}

// mockToolChatter is a Chatter that returns a tool call on the first
// ChatWithTools call and a final response on the second call.
type mockToolChatter struct {
	callCount int
}

func (m *mockToolChatter) Chat(_ context.Context, _ []llm.Message, _ float64, _ int, _ func(string)) (string, error) {
	return "unexpected Chat call", errors.New("Chat should not be called when tools are present")
}

func (m *mockToolChatter) ChatMessage(_ context.Context, _ []llm.Message, _ float64, _ int) (*llm.Message, error) {
	return nil, errors.New("ChatMessage should not be called")
}

func (m *mockToolChatter) ChatSync(_ context.Context, _ []llm.Message, _ float64, _ int) (string, error) {
	return "unexpected ChatSync call", errors.New("ChatSync should not be called")
}

func (m *mockToolChatter) ChatWithTools(_ context.Context, _ []llm.Message, _ float64, _ int, _ []llm.ToolDef) (*llm.Message, error) {
	m.callCount++
	if m.callCount == 1 {
		// First call: return a tool call for builtin__get_family_state
		return &llm.Message{
			Role: "assistant",
			ToolCalls: []llm.ToolCall{{
				ID:       "call_1",
				Function: llm.ToolCallFunction{Name: "builtin__get_family_state", Arguments: map[string]any{}},
			}},
		}, nil
	}
	// Second call: return final response
	return &llm.Message{Role: "assistant", Content: "family state retrieved"}, nil
}

// TestToolCallDrainEmptyBufferedTokens verifies that the drain logic handles
// the tool-call path correctly: ChatWithTools does not invoke OnToken, so
// bufferedTokens stays empty and the post-gate turn.Output is what reaches
// the callback — exactly once, and never a raw pre-gate token (the review-5
// finding this guards).
func TestToolCallDrainEmptyBufferedTokens(t *testing.T) {
	t.Parallel()

	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ev, err := policy.NewEvaluator("", "", "")
	if err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		LLM: config.LLMConfig{
			Temperature:       0.7,
			MaxResponseTokens: 100,
		},
		Users: []config.UserConfig{
			{Name: "parent", DisplayName: "Parent", Role: "parent"},
		},
	}
	user := &cfg.Users[0]
	clf := classifier.New()

	mock := &mockToolChatter{}
	agent, err := NewAgent(user, cfg, mock, ev, clf, db, AgentDeps{
		BuiltinTools: []agentcore.Tool{{
			Name:        "builtin__get_family_state",
			Description: "Get family state information",
			InputSchema: map[string]any{"type": "object"},
			Source:      "builtin",
		}},
	})
	if err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}
	var tokens []string
	onToken := func(tok string) {
		tokens = append(tokens, tok)
	}

	resp, err := agent.Chat(context.Background(), "say hello", onToken)
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}

	// The tool-call path uses ChatWithTools which does not stream tokens, so
	// the gated turn.Output is delivered in a single call — a web client that
	// renders only streamed tokens must not be left with a blank reply.
	if len(tokens) != 1 {
		t.Fatalf("onToken was called %d times (%q) — expected exactly 1 for tool-call path", len(tokens), tokens)
	}
	if tokens[0] != resp.Content {
		t.Errorf("emitted %q, want the final response %q", tokens[0], resp.Content)
	}

	// The final response should be the tool output.
	if !strings.Contains(resp.Content, "family state retrieved") {
		t.Errorf("Content = %q, expected tool output with 'family state retrieved'", resp.Content)
	}

	// Verify ChatWithTools was called (tool loop ran).
	if mock.callCount < 2 {
		t.Errorf("ChatWithTools was called %d times — expected at least 2 (tool call + final response)", mock.callCount)
	}
}

func TestBuildMessagesContextWindow(t *testing.T) {
	// Set a small context window to trigger compression. Sized to cover the
	// default system prompt plus a few compressed history turns.
	const maxContextTokens = 640
	cfg := &config.Config{
		LLM: config.LLMConfig{
			MaxContextTokens:  maxContextTokens,
			MaxResponseTokens: 100,
			// SystemPrompt empty to use default.
			SystemPrompt: "",
		},
	}
	// Create a user config.
	user := &config.UserConfig{
		Name:     "testuser",
		AgeGroup: "age_8_12", // any group
	}
	// Create an agent with minimal dependencies.
	agent := &Agent{
		cfg:           cfg,
		user:          user,
		skillResolver: nil,                // no skills
		builtinTools:  []agentcore.Tool{}, // empty
		evaluator:     nil,                // nil to avoid nil pointer in skillbridge calls
		// Other fields are not used in buildMessages.
	}

	// Build a long history of alternating user and assistant messages.
	var history []*store.Message
	const numTurns = 100 // 100 turns => 200 messages
	for i := 0; i < numTurns; i++ {
		// User message
		history = append(history, &store.Message{
			Role:         "user",
			Content:      fmt.Sprintf("User message %d", i),
			PolicyAction: "allow",
		})
		// Assistant message
		history = append(history, &store.Message{
			Role:         "assistant",
			Content:      fmt.Sprintf("Assistant message %d", i),
			PolicyAction: "allow",
		})
	}
	// The last message in history is an assistant message.
	currentMessage := "Current user message"

	// Call buildMessages.
	msgs := agent.buildMessages(context.Background(), history, nil, currentMessage, nil, nil)

	// Verify that the system prompt is present (first message).
	if len(msgs) == 0 {
		t.Fatalf("No messages returned")
	}
	if msgs[0].Role != "system" {
		t.Fatalf("First message should be system prompt, got %s", msgs[0].Role)
	}
	// Verify that the current user message is present (last message).
	if msgs[len(msgs)-1].Role != "user" {
		t.Fatalf("Last message should be user, got %s", msgs[len(msgs)-1].Role)
	}
	if msgs[len(msgs)-1].Content != currentMessage {
		t.Fatalf("Last message content mismatch: got %q, expected %q", msgs[len(msgs)-1].Content, currentMessage)
	}

	// Optionally, we can also check that the number of messages is reasonable (e.g., not too large).
	// Verify that the total tokens are within the budget.
	// Use the same estimator as the compress package (SimpleEstimator) and the same budget calculation.
	// We'll copy the logic from compress.Compress to compute the budget and total tokens.
	// Note: the compress package uses a margin of 0.15 if EstimatorMargin is zero.
	// We'll compute the budget as:
	//   budget = int(float64(effectiveContextWindow) * 0.85) * (1 - margin)
	//   margin = 0.15
	//   effectiveContextWindow = maxContextTokens - cfg.LLM.MaxResponseTokens (or maxContextTokens if the subtraction is non-positive)
	//   total tokens estimated with SimpleEstimator (chars/4) plus 4 tokens overhead per message.
	// We'll use the compress package's SimpleEstimator to be safe.
	est := &compress.SimpleEstimator{}
	// Compute total tokens of the returned messages.
	total := 0
	for _, m := range msgs {
		total += est.Estimate(m.Content) + 4 // ~4 tokens overhead per message
	}
	// Compute effective context window after reserving space for response
	effectiveContextWindow := maxContextTokens - cfg.LLM.MaxResponseTokens
	if effectiveContextWindow <= 0 {
		effectiveContextWindow = maxContextTokens
	}
	// Compute budget as in compress.Compress.
	var budgetFloat = float64(effectiveContextWindow) * 0.85
	budget := int(budgetFloat)
	margin := 0.15
	if margin < 0 {
		margin = 0
	}
	if margin >= 1 {
		margin = 0.99
	}
	budget = int(float64(budget) * (1 - margin))
	if total > budget {
		t.Fatalf("Total tokens %d exceed budget %d (effective context window %d)", total, budget, effectiveContextWindow)
	}
	// Additionally, verify that the total tokens are strictly less than the max context tokens
	// (leaving room for the response).
	if total >= maxContextTokens {
		t.Fatalf("Total tokens %d should be strictly less than max context tokens %d to leave room for response", total, maxContextTokens)
	}
	// For a long history, we expect the number of messages to be bounded.
	// We'll just check that it's less than, say, 50 messages (should be much less for 200 history messages with small context).
	if len(msgs) > 50 {
		t.Errorf("Number of messages %d seems too large for context window %d", len(msgs), maxContextTokens)
	}
}

// TestHandleWebFetch_BrowserFallbackDecision covers the browser-fallback DECISION
// logic in handleWebFetch that is unit-testable without a live browser: config
// gating and the nil-pool guard, both of which must surface an honest error
// rather than attempt (or crash on) a fallback. The actual Playwright navigation
// path uses a concrete *browser.Pool and needs a live browser, so it is exercised
// by integration testing, not here.
func TestHandleWebFetch_BrowserFallbackDecision(t *testing.T) {
	newAgent := func(fallback bool) *Agent {
		return &Agent{
			user: &config.UserConfig{Name: "testuser", Role: "parent"},
			cfg: &config.Config{
				Tools: config.ToolsConfig{
					WebFetch: config.WebFetchConfig{
						Enabled:               true,
						URLAllowlist:          []string{"example.com"},
						MaxBytes:              256 * 1024,
						TimeoutSec:            5,
						FallbackToBrowser:     fallback,
						FallbackMinTextLength: 10,
					},
				},
			},
			webFetcher: func(context.Context, string, webfetch.Options) (*webfetch.Result, error) {
				return &webfetch.Result{URL: "https://example.com/x", StatusCode: 200, ContentType: "text/html", Text: ""}, nil
			},
			// browserPool intentionally nil.
		}
	}
	cases := []struct {
		name     string
		fallback bool
	}{
		{"fallback disabled -> honest empty-response error", false},
		{"fallback enabled but no browser pool -> honest empty-response error (nil-guard)", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := newAgent(tc.fallback)
			_, err := a.handleWebFetch(context.Background(), map[string]any{"url": "https://example.com/x"})
			if err == nil || !strings.Contains(err.Error(), "empty response") {
				t.Fatalf("want honest empty-response error, got: %v", err)
			}
		})
	}
}

// TestHandleWebFetch_BrowserFallbackGracefulDegrade verifies that when the
// browser fallback is wanted but unavailable (nil pool), a short-but-non-empty
// HTTP result is returned as-is rather than turned into an error.
func TestHandleWebFetch_BrowserFallbackGracefulDegrade(t *testing.T) {
	a := &Agent{
		user: &config.UserConfig{Name: "u", Role: "parent"},
		cfg: &config.Config{Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{
			Enabled: true, URLAllowlist: []string{"example.com"}, MaxBytes: 256 * 1024, TimeoutSec: 5,
			FallbackToBrowser: true, FallbackMinTextLength: 10,
		}}},
		// browserPool nil: fallback wanted but unavailable -> degrade to the thin HTTP text.
		webFetcher: func(context.Context, string, webfetch.Options) (*webfetch.Result, error) {
			return &webfetch.Result{URL: "https://example.com/x", StatusCode: 200, ContentType: "text/html", Text: "thin"}, nil
		},
	}
	out, err := a.handleWebFetch(context.Background(), map[string]any{"url": "https://example.com/x"})
	if err != nil {
		t.Fatalf("expected graceful degradation to thin text, got error: %v", err)
	}
	if !strings.Contains(out, "thin") {
		t.Errorf("expected original thin text returned, got %q", out)
	}
}

// TestHandleWebFetch_BrowserFallbackWantedButPoolUnavailableLogs verifies
// that when browser fallback is enabled but the browser pool is unavailable
// (nil), handleWebFetch still degrades gracefully to the thin HTTP text AND
// emits a log line naming the missed fallback — so the degradation is
// visible to operators instead of a silent downgrade. See issue #246.
func TestHandleWebFetch_BrowserFallbackWantedButPoolUnavailableLogs(t *testing.T) {
	var logBuf bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(prevOut)

	a := &Agent{
		user: &config.UserConfig{Name: "u", Role: "parent"},
		cfg: &config.Config{Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{
			Enabled: true, URLAllowlist: []string{"example.com"}, MaxBytes: 256 * 1024, TimeoutSec: 5,
			FallbackToBrowser: true, FallbackMinTextLength: 10,
		}}},
		webFetcher: func(context.Context, string, webfetch.Options) (*webfetch.Result, error) {
			return &webfetch.Result{URL: "https://example.com/x", StatusCode: 200, ContentType: "text/html", Text: "thin"}, nil
		},
	}
	out, err := a.handleWebFetch(context.Background(), map[string]any{"url": "https://example.com/x"})
	if err != nil {
		t.Fatalf("expected graceful degradation, got error: %v", err)
	}
	if !strings.Contains(out, "thin") {
		t.Errorf("expected original thin text returned, got %q", out)
	}
	if !strings.Contains(logBuf.String(), "browser fallback is enabled but no browser pool is configured") {
		t.Errorf("expected a log about the missing browser pool, got log: %q", logBuf.String())
	}
}

// TestBuildMessagesMultimodal verifies that when an inbound message carries
// image attachments, buildMessages builds the user message with multimodal
// ContentParts (text + image_url data URI) — the exact shape the existing
// llm.Message.MarshalJSON already serializes (see llm/multimodal_test.go).
// Uses neutral synthetic content — no real user data.
func TestBuildMessagesMultimodal(t *testing.T) {
	cfg := &config.Config{
		LLM: config.LLMConfig{
			SystemPrompt: "", // use default prompt builder
		},
		Users: []config.UserConfig{
			{Name: "julia", DisplayName: "Julia", Role: "child", AgeGroup: "age_8_12"},
		},
	}
	a := &Agent{
		cfg:  cfg,
		user: &cfg.Users[0],
		msgContext: gateway.MsgContext{
			Attachments: []gateway.Attachment{
				{
					Type:     "image",
					Data:     "iVBtb2NrLWJhc2U2NA", // neutral synthetic base64
					MIMEType: "image/png",
				},
			},
		},
	}
	msgs := a.buildMessages(context.Background(), nil, nil, "what is in this picture", nil, nil)

	if len(msgs) < 2 {
		t.Fatalf("expected system + user messages, got %d", len(msgs))
	}
	userMsg := msgs[len(msgs)-1]
	if userMsg.Role != "user" {
		t.Fatalf("last message should be user, got %q", userMsg.Role)
	}

	// ContentParts must be set (not the plain Content string).
	if len(userMsg.ContentParts) != 2 {
		t.Fatalf("expected 2 content parts (text + image), got %d: %+v", len(userMsg.ContentParts), userMsg.ContentParts)
	}

	// First part: text.
	textPart, ok := userMsg.ContentParts[0].(map[string]any)
	if !ok {
		t.Fatalf("part 0 is not a map: %T", userMsg.ContentParts[0])
	}
	if textPart["type"] != "text" {
		t.Errorf("part 0 type = %q, want %q", textPart["type"], "text")
	}
	if textPart["text"] != "what is in this picture" {
		t.Errorf("part 0 text = %q, want %q", textPart["text"], "what is in this picture")
	}

	// Second part: image_url with data URI.
	imgPart, ok := userMsg.ContentParts[1].(map[string]any)
	if !ok {
		t.Fatalf("part 1 is not a map: %T", userMsg.ContentParts[1])
	}
	if imgPart["type"] != "image_url" {
		t.Errorf("part 1 type = %q, want %q", imgPart["type"], "image_url")
	}
	imgURL, ok := imgPart["image_url"].(map[string]any)
	if !ok {
		t.Fatalf("image_url is not a map: %T", imgPart["image_url"])
	}
	wantURL := "data:image/png;base64,iVBtb2NrLWJhc2U2NA"
	if imgURL["url"] != wantURL {
		t.Errorf("image url = %q, want %q", imgURL["url"], wantURL)
	}
}

// TestBuildMessagesTextOnlyUnchanged verifies that when no attachments are
// present, buildMessages produces the same text-only user message as before
// (Content set, ContentParts nil). This is the no-regression guarantee.
func TestBuildMessagesTextOnlyUnchanged(t *testing.T) {
	cfg := &config.Config{
		Users: []config.UserConfig{
			{Name: "julia", DisplayName: "Julia", Role: "child", AgeGroup: "age_8_12"},
		},
	}
	a := &Agent{cfg: cfg, user: &cfg.Users[0]} // msgContext has nil Attachments
	msgs := a.buildMessages(context.Background(), nil, nil, "hello world", nil, nil)

	userMsg := msgs[len(msgs)-1]
	if userMsg.Role != "user" {
		t.Fatalf("last message should be user, got %q", userMsg.Role)
	}
	if userMsg.Content != "hello world" {
		t.Errorf("Content = %q, want %q", userMsg.Content, "hello world")
	}
	if len(userMsg.ContentParts) != 0 {
		t.Errorf("text-only message should have 0 content parts, got %d: %+v", len(userMsg.ContentParts), userMsg.ContentParts)
	}
}

// TestNewAgentPropagatesMsgContext verifies that NewAgent wires
// AgentDeps.MsgContext into the agent's msgContext field so that
// buildMessages (called from Chat) can read attachments. This test
// FAILS if msgContext is not propagated — the exact gap a reviewer
// flagged as critical. It closes the loop: router → chatFn →
// AgentDeps.MsgContext → NewAgent → a.msgContext → buildMessages.
func TestNewAgentPropagatesMsgContext(t *testing.T) {
	msgCtx := gateway.MsgContext{
		Gateway:    "telegram",
		ExternalID: "parent-123",
		Attachments: []gateway.Attachment{
			{
				Type:     "image",
				Data:     "iVBtb2NrLWJhc2U2NA", // neutral synthetic base64
				MIMEType: "image/png",
			},
		},
	}
	user := &config.UserConfig{
		Name:     "parent",
		Role:     "parent",
		AgeGroup: "",
	}
	cfg := &config.Config{
		Users: []config.UserConfig{*user},
	}

	// NewAgent with nil db / deps — the only thing we're testing is
	// msgContext propagation.
	a, err := NewAgent(user, cfg, nil, nil, nil, nil, AgentDeps{
		MsgContext: msgCtx,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	if a.msgContext.Gateway != "telegram" {
		t.Errorf("msgContext.Gateway = %q, want %q", a.msgContext.Gateway, "telegram")
	}
	if a.msgContext.ExternalID != "parent-123" {
		t.Errorf("msgContext.ExternalID = %q, want %q", a.msgContext.ExternalID, "parent-123")
	}
	if len(a.msgContext.Attachments) != 1 {
		t.Fatalf("expected 1 attachment in msgContext, got %d", len(a.msgContext.Attachments))
	}
	if a.msgContext.Attachments[0] != (gateway.Attachment{
		Type: "image", Data: "iVBtb2NrLWJhc2U2NA", MIMEType: "image/png",
	}) {
		t.Errorf("attachment mismatch: got %+v", a.msgContext.Attachments[0])
	}

	// End-to-end: buildMessages must consume the propagated attachments.
	msgs := a.buildMessages(context.Background(), nil, nil, "what is this", nil, nil)
	userMsg := msgs[len(msgs)-1]
	if len(userMsg.ContentParts) != 2 {
		t.Fatalf("expected 2 content parts (text+image), got %d", len(userMsg.ContentParts))
	}
}

// seedStores opens an in-memory DB with familystate and usermemory stores
// ready for seeding. The migration auto-seeds 'allergies' and
// 'dietary_restrictions' as always_inject=1. The caller owns db.Close().
func seedStores(t *testing.T) (*store.DB, *familystate.Store, *usermemory.Store) {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return db, familystate.NewStore(db), usermemory.NewStore(db)
}

func TestBuildMessages_InjectsFamilyStateAndUserMemory(t *testing.T) {
	// Both stores populated with always_inject facts → injected into the
	// system prompt. Verified on BOTH prompt paths (default builder + operator
	// override), since the captain's deployment sets a custom system_prompt.
	db, fs, um := seedStores(t)
	defer db.Close()

	ctx := context.Background()
	// 'allergies' is always_inject=1 from the migration seed.
	for _, f := range []familystate.Fact{
		{Category: "allergies", Subject: "dep", Label: "peanuts", Value: "severe", CreatedBy: "dep"},
		{Category: "allergies", Subject: "family", Label: "shellfish", Value: "avoid", CreatedBy: "dep"},
	} {
		if err := fs.UpsertFact(ctx, &f); err != nil {
			t.Fatalf("seed fact: %v", err)
		}
	}
	if err := um.UpsertMemory(ctx, &usermemory.Memory{
		UserName: "dep", Category: "preferences", Label: "color", Value: "blue",
	}); err != nil {
		t.Fatalf("seed memory: %v", err)
	}

	cfg := &config.Config{
		Users: []config.UserConfig{
			{Name: "dep", DisplayName: "Dep", Role: "parent"},
			{Name: "teo", DisplayName: "Teo", Role: "child", AgeGroup: "age_13_17"},
		},
	}
	a := &Agent{cfg: cfg, familyState: fs, userMemory: um, user: &cfg.Users[0]}

	wantContains := []string{
		"<family_safety>", "Allergies:", "peanuts", "severe", "shellfish", "avoid",
		"<user_memory>", "Preferences:", "blue",
	}

	// Default path (SystemPrompt empty → prompt.Build).
	t.Run("default_path", func(t *testing.T) {
		msgs := a.buildMessages(ctx, nil, nil, "hi", nil, nil)
		sys := msgs[0].Content
		for _, want := range wantContains {
			if !strings.Contains(sys, want) {
				t.Errorf("default-path system prompt missing %q:\n%s", want, sys)
			}
		}
	})

	// Override path (custom system_prompt — the captain's deployment).
	t.Run("override_path", func(t *testing.T) {
		overrideCfg := &config.Config{
			LLM: config.LLMConfig{SystemPrompt: "custom override"},
			Users: []config.UserConfig{
				{Name: "dep", DisplayName: "Dep", Role: "parent"},
				{Name: "teo", DisplayName: "Teo", Role: "child", AgeGroup: "age_13_17"},
			},
		}
		a2 := &Agent{cfg: overrideCfg, familyState: fs, userMemory: um, user: &overrideCfg.Users[0]}
		msgs := a2.buildMessages(ctx, nil, nil, "hi", nil, nil)
		sys := msgs[0].Content
		if !strings.HasPrefix(sys, "custom override") {
			t.Errorf("override path should start with custom prompt, got: %q", sys)
		}
		for _, want := range wantContains {
			if !strings.Contains(sys, want) {
				t.Errorf("override-path system prompt missing %q:\n%s", want, sys)
			}
		}
	})
}

func TestBuildMessages_InjectsFamilyContextWithoutToolCall(t *testing.T) {
	// Issue #553: stored on-demand family facts (pets, important_dates, …)
	// ride in every turn's system prompt as a compact <family_context>
	// block, so the model does not need to call get_family_state for basic
	// family awareness. Verified on both prompt paths.
	db, fs, _ := seedStores(t)
	defer db.Close()

	ctx := context.Background()
	for _, f := range []familystate.Fact{
		{Category: "pets", Subject: "family", Label: "Stella", Value: "cat", CreatedBy: "dep"},
		{Category: "important_dates", Subject: "leo", Label: "birthday", Value: "March 3", CreatedBy: "dep"},
		// Orphan subject: filtered by knownSubjects (existing visibility rule).
		{Category: "pets", Subject: "ghost", Label: "Rex", Value: "dog", CreatedBy: "dep"},
	} {
		if err := fs.UpsertFact(ctx, &f); err != nil {
			t.Fatalf("seed fact: %v", err)
		}
	}

	cfg := &config.Config{
		Users: []config.UserConfig{
			{Name: "dep", DisplayName: "Dep", Role: "parent"},
			{Name: "leo", DisplayName: "Leo", Role: "child", AgeGroup: "age_13_17"},
		},
	}
	a := &Agent{cfg: cfg, familyState: fs, user: &cfg.Users[0]}

	wantContains := []string{"<family_context>", "Stella", "cat", "March 3"}
	notWant := []string{"Rex"} // orphan subject must not leak into any prompt

	t.Run("default_path", func(t *testing.T) {
		msgs := a.buildMessages(ctx, nil, nil, "hi", nil, nil)
		sys := msgs[0].Content
		for _, want := range wantContains {
			if !strings.Contains(sys, want) {
				t.Errorf("default-path system prompt missing %q:\n%s", want, sys)
			}
		}
		for _, nw := range notWant {
			if strings.Contains(sys, nw) {
				t.Errorf("default-path system prompt must not contain %q:\n%s", nw, sys)
			}
		}
	})

	t.Run("override_path", func(t *testing.T) {
		overrideCfg := &config.Config{
			LLM: config.LLMConfig{SystemPrompt: "custom override"},
			Users: []config.UserConfig{
				{Name: "dep", DisplayName: "Dep", Role: "parent"},
				{Name: "leo", DisplayName: "Leo", Role: "child", AgeGroup: "age_13_17"},
			},
		}
		a2 := &Agent{cfg: overrideCfg, familyState: fs, user: &overrideCfg.Users[0]}
		msgs := a2.buildMessages(ctx, nil, nil, "hi", nil, nil)
		sys := msgs[0].Content
		for _, want := range wantContains {
			if !strings.Contains(sys, want) {
				t.Errorf("override-path system prompt missing %q:\n%s", want, sys)
			}
		}
		for _, nw := range notWant {
			if strings.Contains(sys, nw) {
				t.Errorf("override-path system prompt must not contain %q:\n%s", nw, sys)
			}
		}
	})

	t.Run("child_sees_same_household_facts", func(t *testing.T) {
		// Household facts are shared family scope (same visibility as the
		// get_family_state tool, which is open to every role); only orphan
		// subjects are filtered.
		child := &Agent{cfg: cfg, familyState: fs, user: &cfg.Users[1]}
		msgs := child.buildMessages(ctx, nil, nil, "hi", nil, nil)
		sys := msgs[0].Content
		if !strings.Contains(sys, "<family_context>") || !strings.Contains(sys, "Stella") {
			t.Errorf("child prompt missing household facts:\n%s", sys)
		}
	})
}

func TestBuildMessages_NilStoresOmitsInjection(t *testing.T) {
	// No familyState/userMemory → prompt is byte-identical to before the
	// injection feature (Render() returns "" for nil snapshots).
	cfg := &config.Config{
		Users: []config.UserConfig{
			{Name: "dep", DisplayName: "Dep", Role: "parent"},
		},
	}
	a := &Agent{cfg: cfg, user: &cfg.Users[0]}
	msgs := a.buildMessages(context.Background(), nil, nil, "hi", nil, nil)
	sys := msgs[0].Content
	for _, tag := range []string{"<family_safety>", "<user_memory>", "Allergies:", "Preferences:"} {
		if strings.Contains(sys, tag) {
			t.Errorf("nil stores: system prompt should not contain %q:\n%s", tag, sys)
		}
	}
	if strings.Contains(sys, "<family_context>") {
		t.Errorf("nil stores: system prompt should not contain %q:\n%s", "<family_context>", sys)
	}
}

func TestBuildMessages_EmptySnapshotsOmitted(t *testing.T) {
	// Stores present but no always_inject facts or memories → nothing
	// rendered, no stray headings.
	db, fs, um := seedStores(t)
	defer db.Close()

	cfg := &config.Config{
		Users: []config.UserConfig{
			{Name: "dep", DisplayName: "Dep", Role: "parent"},
		},
	}
	a := &Agent{cfg: cfg, familyState: fs, userMemory: um, user: &cfg.Users[0]}
	msgs := a.buildMessages(context.Background(), nil, nil, "hi", nil, nil)
	sys := msgs[0].Content
	for _, tag := range []string{"<family_safety>", "<user_memory>", "Allergies:", "Preferences:", "<family_context>"} {
		if strings.Contains(sys, tag) {
			t.Errorf("empty snapshots: system prompt should not contain %q:\n%s", tag, sys)
		}
	}
}

func TestBuildMessages_StoreErrorOmitsSection(t *testing.T) {
	// A closed DB makes snapshot queries error. The turn must still succeed
	// and the prompt must simply omit the sections.
	db, fs, um := seedStores(t)

	ctx := context.Background()
	if err := fs.UpsertFact(ctx, &familystate.Fact{
		Category: "allergies", Subject: "dep", Label: "peanuts", Value: "severe", CreatedBy: "dep",
	}); err != nil {
		t.Fatalf("seed fact: %v", err)
	}
	if err := um.UpsertMemory(ctx, &usermemory.Memory{
		UserName: "dep", Category: "preferences", Label: "color", Value: "blue",
	}); err != nil {
		t.Fatalf("seed memory: %v", err)
	}
	db.Close()

	cfg := &config.Config{
		Users: []config.UserConfig{
			{Name: "dep", DisplayName: "Dep", Role: "parent"},
		},
	}
	a := &Agent{cfg: cfg, familyState: fs, userMemory: um, user: &cfg.Users[0]}
	msgs := a.buildMessages(context.Background(), nil, nil, "hi", nil, nil)
	sys := msgs[0].Content
	for _, tag := range []string{"<family_safety>", "<user_memory>", "peanuts", "blue"} {
		if strings.Contains(sys, tag) {
			t.Errorf("store error: system prompt should not contain %q:\n%s", tag, sys)
		}
	}
}

func TestBuildMessages_UserMemoryScoped(t *testing.T) {
	// One user's memories never appear in another user's prompt. This is
	// the hard correctness rule of the feature.
	db, _, um := seedStores(t)
	defer db.Close()

	ctx := context.Background()
	for _, m := range []usermemory.Memory{
		{UserName: "dep", Category: "preferences", Label: "color", Value: "blue"},
		{UserName: "teo", Category: "preferences", Label: "color", Value: "green"},
	} {
		if err := um.UpsertMemory(ctx, &m); err != nil {
			t.Fatalf("seed memory: %v", err)
		}
	}

	cfg := &config.Config{
		Users: []config.UserConfig{
			{Name: "dep", DisplayName: "Dep", Role: "parent"},
			{Name: "teo", DisplayName: "Teo", Role: "child", AgeGroup: "age_13_17"},
		},
	}

	// dep's prompt must contain dep's memory (blue) and NOT teo's (green).
	aDep := &Agent{cfg: cfg, userMemory: um, user: &cfg.Users[0]}
	sysDep := aDep.buildMessages(ctx, nil, nil, "hi", nil, nil)[0].Content
	if !strings.Contains(sysDep, "blue") {
		t.Errorf("dep's prompt should contain dep's memory (blue):\n%s", sysDep)
	}
	if strings.Contains(sysDep, "green") {
		t.Errorf("dep's prompt must NOT contain teo's memory (green):\n%s", sysDep)
	}

	// teo's prompt must contain teo's memory (green) and NOT dep's (blue).
	aTeo := &Agent{cfg: cfg, userMemory: um, user: &cfg.Users[1]}
	sysTeo := aTeo.buildMessages(ctx, nil, nil, "hi", nil, nil)[0].Content
	if !strings.Contains(sysTeo, "green") {
		t.Errorf("teo's prompt should contain teo's memory (green):\n%s", sysTeo)
	}
	if strings.Contains(sysTeo, "blue") {
		t.Errorf("teo's prompt must NOT contain dep's memory (blue):\n%s", sysTeo)
	}
}

// TestWebSearchError checks static markers and retained failure causes.
func TestWebSearchError(t *testing.T) {
	t.Run("unavailable error becomes honest result string", func(t *testing.T) {
		wrapped := fmt.Errorf("%w: %v", websearch.ErrUnavailable, errors.New("dial tcp: connection refused"))
		msg, err := webSearchError(wrapped)
		if err == nil {
			t.Fatal("expected classified failure to retain its cause")
		}
		if !strings.Contains(msg, "unavailable") {
			t.Errorf("result should mark search as unavailable, got: %q", msg)
		}
	})

	t.Run("unavailable error result is not a pre-written English sentence", func(t *testing.T) {
		// The result must be a neutral marker, NOT a full sentence addressed
		// to the user in English (which would force every family member to
		// receive an English error regardless of their language preference).
		wrapped := fmt.Errorf("%w: %v", websearch.ErrUnavailable, errors.New("dial tcp: connection refused"))
		msg, err := webSearchError(wrapped)
		if err == nil {
			t.Fatal("expected classified failure to retain its cause")
		}
		// A neutral marker: no first-person "I", no second-person "you", no
		// imperative verbs directed at the user.
		for _, sentence := range []string{"I could not", "I'll answer", "A parent can", "try your search", "do not try to"} {
			if strings.Contains(msg, sentence) {
				t.Errorf("result must not contain a pre-written English sentence fragment %q: %q", sentence, msg)
			}
		}
	})

	t.Run("unavailable error does not leak endpoint", func(t *testing.T) {
		// The endpoint may contain internal hostnames, credentials, or
		// network topology — it must NEVER appear in the user-facing
		// message the model speaks to the family.
		wrapped := fmt.Errorf("%w: %v", websearch.ErrUnavailable, errors.New("dial tcp: connection refused"))
		msg, err := webSearchError(wrapped)
		if err == nil {
			t.Fatal("expected classified failure to retain its cause")
		}
		if strings.Contains(msg, "internal.corp") {
			t.Errorf("user-facing message must not contain the raw endpoint: %q", msg)
		}
		if strings.Contains(msg, "8888") {
			t.Errorf("user-facing message must not contain the raw endpoint port: %q", msg)
		}
		if !strings.Contains(msg, "unavailable") {
			t.Errorf("message should be honest about search being unavailable: %q", msg)
		}
	})

	t.Run("host-not-allowed error translated to sanitized result", func(t *testing.T) {
		hostErr := webfetch.NewHostNotAllowedError("evil.com")
		msg, err := webSearchError(hostErr)
		if err == nil {
			t.Fatal("expected classified failure to retain its cause")
		}
		if msg == "" {
			t.Fatal("host-not-allowed should return a sanitized result string, got empty")
		}
		if !strings.Contains(msg, "host not permitted") {
			t.Errorf("result should indicate host is not permitted, got: %q", msg)
		}
		// Must not leak the host name from the error into the user-facing message.
		if strings.Contains(msg, "evil.com") {
			t.Errorf("result must not leak the disallowed host: %q", msg)
		}
	})

	t.Run("ordinary error passes through", func(t *testing.T) {
		ordinary := errors.New("some other error")
		msg, err := webSearchError(ordinary)
		if msg != "" {
			t.Errorf("expected empty string for non-unavailable error, got %q", msg)
		}
		if err != ordinary {
			t.Errorf("ordinary error should pass through unchanged, got %v", err)
		}
	})

	t.Run("tavily provider without a key → provider not configured", func(t *testing.T) {
		// Real path: the error comes from ProviderFor wrapping
		// websearch.ErrProviderNotConfigured — not a copy of its message,
		// so the test breaks if the sentinel wrapping is dropped.
		_, provErr := websearch.ProviderFor(websearch.ProviderConfig{Name: "tavily"})
		if provErr == nil {
			t.Fatal("expected ProviderFor to fail for tavily without a key")
		}
		msg, err := webSearchError(provErr)
		if err == nil {
			t.Fatal("expected classified failure to retain its cause")
		}
		if msg != "web_search: provider not configured" {
			t.Errorf("msg = %q, want the provider-not-configured marker", msg)
		}
	})

	t.Run("unknown provider → provider not configured", func(t *testing.T) {
		_, provErr := websearch.ProviderFor(websearch.ProviderConfig{Name: "bogus"})
		if provErr == nil {
			t.Fatal("expected ProviderFor to fail for an unknown provider name")
		}
		msg, err := webSearchError(provErr)
		if err == nil {
			t.Fatal("expected classified failure to retain its cause")
		}
		if msg != "web_search: provider not configured" {
			t.Errorf("msg = %q, want the provider-not-configured marker", msg)
		}
	})
}

// sseSequenceServer replays one SSE body per chat request, so a test can
// drive the real llm.Client through a multi-attempt exchange (the
// degeneration guard's first attempt plus its bounded retry).
func sseSequenceServer(t *testing.T, bodies ...string) *httptest.Server {
	t.Helper()
	callIdx := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			json.NewEncoder(w).Encode(map[string]any{"models": []map[string]string{{"name": "qwen3.6-35b-a3b"}}})
			return
		}
		io.Copy(io.Discard, r.Body)
		i := callIdx
		if i >= len(bodies) {
			i = len(bodies) - 1
		}
		callIdx++
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, bodies[i])
	}))
}

// sseReasoningOnly renders the smart tier's wire shape for a thinking model
// that spent its whole budget deliberating: reasoning_content only, no
// delta.content. The client keeps that private for a classDeliberation
// model, so no token is ever streamed.
func sseReasoningOnly(finish string) string {
	reasoning, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"delta": map[string]any{"reasoning_content": "Let me work through the whole thing step by step..."}}},
	})
	fin, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"delta": map[string]any{}, "finish_reason": finish}},
	})
	return fmt.Sprintf("data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", reasoning, fin)
}

// sseContent renders an ordinary streamed answer that stopped cleanly.
func sseContent(content string) string {
	chunk, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"delta": map[string]any{"content": content}}},
	})
	fin, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{{"delta": map[string]any{}, "finish_reason": "stop"}},
	})
	return fmt.Sprintf("data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", chunk, fin)
}

// TestStreamedDrainDeliversOutputWithoutBufferedTokens pins the drain
// contract for the web WebSocket path, where the browser renders content
// only from streamed token frames: whatever the turn finally delivers must
// reach onToken, including a fail-soft reply the LLM client substituted
// after streaming nothing at all.
func TestStreamedDrainDeliversOutputWithoutBufferedTokens(t *testing.T) {
	tests := []struct {
		name        string
		bodies      []string
		wantEmitted string
		wantCalls   int // -1: chunking is the client's business, only the joined text matters
		wantOutput  string
	}{
		{
			name:        "fail-soft reply reaches the caller when no token streamed",
			bodies:      []string{sseReasoningOnly("length"), sseReasoningOnly("length")},
			wantEmitted: llm.DegenerationFallback,
			wantCalls:   1,
			wantOutput:  llm.DegenerationFallback,
		},
		{
			name:        "nothing is emitted when the turn produced no output",
			bodies:      []string{sseReasoningOnly("stop")},
			wantEmitted: "",
			wantCalls:   0,
			wantOutput:  "",
		},
		{
			name:        "ordinary streamed answer still emits its own tokens",
			bodies:      []string{sseContent("Zone the bed into four sections.")},
			wantEmitted: "Zone the bed into four sections.",
			wantCalls:   -1,
			wantOutput:  "Zone the bed into four sections.",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := sseSequenceServer(t, tt.bodies...)
			defer server.Close()

			db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			ev, err := policy.NewEvaluator("", "", "")
			if err != nil {
				t.Fatal(err)
			}

			cfg := &config.Config{
				LLM: config.LLMConfig{
					BaseURL:           server.URL,
					Model:             "qwen3.6-35b-a3b",
					Temperature:       0.7,
					MaxResponseTokens: 4096,
				},
				Users: []config.UserConfig{
					{Name: "kid", DisplayName: "Kid", Role: "child", AgeGroup: "age_8_12"},
				},
			}
			client := llm.NewClient(server.URL, "qwen3.6-35b-a3b", "")
			a, err := NewAgent(&cfg.Users[0], cfg, client, ev, classifier.New(), db, AgentDeps{})
			if err != nil {
				t.Fatalf("failed to create agent: %v", err)
			}

			var tokens []string
			resp, err := a.Chat(context.Background(), "how do I irrigate the flower bed?", func(tok string) {
				tokens = append(tokens, tok)
			})
			if err != nil {
				t.Fatalf("Chat: %v", err)
			}
			if tt.wantCalls >= 0 && len(tokens) != tt.wantCalls {
				t.Fatalf("onToken calls = %d (%q), want %d", len(tokens), tokens, tt.wantCalls)
			}
			if got := strings.Join(tokens, ""); got != tt.wantEmitted {
				t.Errorf("emitted = %q, want %q", got, tt.wantEmitted)
			}
			if resp.Content != tt.wantOutput {
				t.Errorf("content = %q, want %q", resp.Content, tt.wantOutput)
			}
			if !resp.Streamed {
				t.Error("Streamed = false, want true for the streaming path")
			}
		})
	}
}
