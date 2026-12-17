package web

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/mcp"
	mcpkit "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// capabilitiesResponse mirrors the JSON contract of GET /api/capabilities.
type capabilitiesResponse struct {
	Capabilities []capabilityItem    `json:"capabilities"`
	MCPServers   mcpCapabilityCounts `json:"mcp_servers"`
}

// capabilityByID returns the capability item with the given id, or nil.
func capabilityByID(t *testing.T, resp capabilitiesResponse, id string) *capabilityItem {
	t.Helper()
	for i := range resp.Capabilities {
		if resp.Capabilities[i].ID == id {
			return &resp.Capabilities[i]
		}
	}
	return nil
}

// TestCapabilitiesUnauthenticatedRejected pins the session gate: without a
// valid session cookie the endpoint must fail closed with 401, both for a
// missing and for a garbage cookie. It must never behave like the public
// /api/health surface.
func TestCapabilitiesUnauthenticatedRejected(t *testing.T) {
	t.Parallel()
	ts, _, _, _ := newPrincipalTestServer(t, filepath.Join(t.TempDir(), "test.db"), principalTestUsers())

	cases := []struct {
		name   string
		cookie string
	}{
		{name: "no cookie", cookie: ""},
		{name: "garbage cookie", cookie: "not-a-real-session-id"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, body := doAuthReq(t, ts, http.MethodGet, "/api/capabilities", tc.cookie, nil)
			if code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401 (body: %s)", code, body)
			}
			if !strings.Contains(body, "unauthenticated") {
				t.Errorf("body = %q, want the canonical unauthenticated JSON", body)
			}
		})
	}
}

// TestCapabilitiesMethodGuard pins GET-only: any other method is rejected
// before any configuration is read.
func TestCapabilitiesMethodGuard(t *testing.T) {
	t.Parallel()
	ts, _, sessions, _ := newPrincipalTestServer(t, filepath.Join(t.TempDir(), "test.db"), principalTestUsers())
	sess, err := sessions.Create(context.Background(), "parent", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("sessions.Create: %v", err)
	}
	code, _ := doAuthReq(t, ts, http.MethodPost, "/api/capabilities", sess, nil)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", code)
	}
}

// secretSentinels are values planted in the server configuration that must
// NEVER appear in the capabilities response. Each one is shaped like a real
// secret (API key, bot token, credential-bearing URL, MCP env/header value)
// so a regression that starts echoing config details fails this test.
var secretSentinels = []string{
	"SENTINEL-llm-key-9f3a2b",
	"SENTINEL-profile-key-4d7c1e",
	"SENTINEL-tg-token-7c1e55",
	"SENTINEL-dc-token-2b8d90",
	"SENTINEL-tavily-key-5e4f31",
	"SENTINEL-mcp-env-1a2b6c",
	"SENTINEL-mcp-header-3c4d8e",
	"SENTINEL-endpoint-host-6e7f20",
}

// plantSentinelSecrets writes every sentinel into the server config under the
// production lock, so the authenticated response can be asserted secret-free.
func plantSentinelSecrets(t *testing.T, s *Server) {
	t.Helper()
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	s.cfg.LLM.BaseURL = "http://" + secretSentinels[7] + ".invalid:11434"
	s.cfg.LLM.APIKey = secretSentinels[0]
	s.cfg.LLM.Default = "visionish"
	s.cfg.LLM.Profiles = map[string]config.LLMProfile{
		"visionish": {BaseURL: "http://localhost:11434", Model: "llava", APIKey: secretSentinels[1]},
	}
	s.cfg.LLM.VisionProfile = "visionish"
	s.cfg.Gateways.Telegram = config.TelegramConfig{Enabled: true, Token: secretSentinels[2]}
	s.cfg.Gateways.Discord = config.DiscordGWConfig{Enabled: true, Token: secretSentinels[3]}
	s.cfg.Tools.WebSearch.Enabled = true
	s.cfg.Tools.WebSearch.Provider = "tavily"
	s.cfg.Tools.WebSearch.TavilyAPIKey = secretSentinels[4]
	s.cfg.Tools.WebFetch.Enabled = true
	s.cfg.Tools.Transcription.Enabled = true
	s.cfg.Tools.Transcription.Endpoint = "http://" + secretSentinels[7] + ".invalid:8092"
	s.cfg.Tools.Transcription.Model = "whisper-1"
	s.cfg.Tools.Browser.Enabled = true
	s.cfg.Tools.Browser.Endpoint = "ws://localhost:3000/"
	s.cfg.Skills.MCPServers = map[string]config.MCPServerConfig{
		"secretful": {
			Transport: "http",
			URL:       "http://localhost:9911",
			Headers:   map[string]string{"Authorization": secretSentinels[6]},
		},
	}
}

// decodeCapabilities decodes and sanity-checks the response envelope.
func decodeCapabilities(t *testing.T, body string) capabilitiesResponse {
	t.Helper()
	var resp capabilitiesResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode capabilities JSON: %v (body: %s)", err, body)
	}
	return resp
}

// TestCapabilitiesAuthenticatedSecretFree is the core security test: an
// authenticated household member gets 200, every expected capability is
// present, and the body contains ZERO secret values even though the server
// config is loaded with sentinel secrets of every shape (API keys, bot
// tokens, credential-bearing endpoints, MCP headers).
func TestCapabilitiesAuthenticatedSecretFree(t *testing.T) {
	t.Parallel()
	ts, s, sessions, _ := newPrincipalTestServer(t, filepath.Join(t.TempDir(), "test.db"), principalTestUsers())
	plantSentinelSecrets(t, s)

	parentSess, err := sessions.Create(context.Background(), "parent", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("sessions.Create (parent): %v", err)
	}
	code, body := doAuthReq(t, ts, http.MethodGet, "/api/capabilities", parentSess, nil)
	if code != http.StatusOK {
		t.Fatalf("parent GET status = %d, want 200 (body: %s)", code, body)
	}
	for _, sentinel := range secretSentinels {
		if strings.Contains(body, sentinel) {
			t.Errorf("response leaks secret sentinel %q", sentinel)
		}
	}
	resp := decodeCapabilities(t, body)
	for _, id := range []string{"text_llm", "vision", "transcription", "web_search", "browser", "reminders", "telegram", "discord"} {
		if capabilityByID(t, resp, id) == nil {
			t.Errorf("capability %q missing from response", id)
		}
	}
	// The planted config is fully "configured": every boolean must be true.
	for _, item := range resp.Capabilities {
		if item.ID == "reminders" {
			continue // always-available; not config-driven
		}
		if !item.Available {
			t.Errorf("capability %q: available = false, want true for a fully configured server", item.ID)
		}
		if strings.TrimSpace(item.Label) == "" || strings.TrimSpace(item.Detail) == "" {
			t.Errorf("capability %q: label/detail must be non-empty", item.ID)
		}
	}
}

// TestCapabilitiesReadOpenToChildren pins the gate choice: the endpoint is
// session-gated (any valid household session), not management-gated — the
// status data carries no secrets, so a child session may read it too.
func TestCapabilitiesReadOpenToChildren(t *testing.T) {
	t.Parallel()
	ts, _, sessions, _ := newPrincipalTestServer(t, filepath.Join(t.TempDir(), "test.db"), principalTestUsers())
	childSess, err := sessions.Create(context.Background(), "emma", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("sessions.Create (emma): %v", err)
	}
	code, body := doAuthReq(t, ts, http.MethodGet, "/api/capabilities", childSess, nil)
	if code != http.StatusOK {
		t.Fatalf("child GET status = %d, want 200 (body: %s)", code, body)
	}
	_ = decodeCapabilities(t, body)
}

// TestCapabilitiesStatusMapping is the table-driven config→status contract:
// each capability flips with exactly the config fact that governs it.
func TestCapabilitiesStatusMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(s *Server)
		want   map[string]bool // capability id → available
	}{
		{
			name:   "empty config: everything off except built-in reminders",
			mutate: func(*Server) {},
			want: map[string]bool{
				"text_llm": false, "vision": false, "transcription": false,
				"web_search": false, "browser": false, "reminders": true,
				"telegram": false, "discord": false,
			},
		},
		{
			name: "legacy base_url configures text llm",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.LLM.BaseURL = "http://localhost:11434"
				s.cfg.LLM.Model = "llama3.2:3b"
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"text_llm": true, "vision": false},
		},
		{
			name: "claude_cli provider configures text llm",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.LLM.Provider = "claude_cli"
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"text_llm": true},
		},
		{
			name: "local inference sidecar configures text llm",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.Inference.Backend = "llama-server"
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"text_llm": true},
		},
		{
			name: "default profile configures text llm",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.LLM.Default = "home"
				s.cfg.LLM.Profiles = map[string]config.LLMProfile{
					"home": {BaseURL: "http://localhost:11434", Model: "qwen3"},
				}
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"text_llm": true},
		},
		{
			name: "vision profile enables vision",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.LLM.VisionProfile = "visionish"
				s.cfg.LLM.Profiles = map[string]config.LLMProfile{
					"visionish": {BaseURL: "http://localhost:11434", Model: "llava"},
				}
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"vision": true},
		},
		{
			name: "dangling vision profile does not enable vision",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.LLM.VisionProfile = "ghost-profile"
				s.cfg.LLM.Profiles = map[string]config.LLMProfile{
					"visionish": {BaseURL: "http://localhost:11434", Model: "llava"},
				}
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"vision": false},
		},
		{
			name: "vision profile without endpoint does not enable vision",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.LLM.VisionProfile = "keyless"
				s.cfg.LLM.Profiles = map[string]config.LLMProfile{
					"keyless": {BaseURL: "  ", Model: "llava"},
				}
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"vision": false},
		},
		{
			name: "transcription flag enables voice",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.Tools.Transcription.Enabled = true
				s.cfg.Tools.Transcription.Endpoint = "http://localhost:8092"
				s.cfg.Tools.Transcription.Model = "whisper-1"
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"transcription": true},
		},
		{
			name: "transcription without endpoint or model is unavailable",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.Tools.Transcription.Enabled = true
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"transcription": false},
		},
		{
			name: "web search flag enables search",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.Tools.WebFetch.Enabled = true
				s.cfg.Tools.WebSearch.Enabled = true
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"web_search": true},
		},
		{
			name: "searxng search without the web_fetch host gate is unavailable",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.Tools.WebSearch.Enabled = true
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"web_search": false},
		},
		{
			name: "tavily search bypasses the web_fetch host gate",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.Tools.WebSearch.Enabled = true
				s.cfg.Tools.WebSearch.Provider = "tavily"
				s.cfg.Tools.WebSearch.TavilyAPIKey = "tvly-test-key"
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"web_search": true},
		},
		{
			name: "tavily search without an api key is unavailable",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.Tools.WebSearch.Enabled = true
				s.cfg.Tools.WebSearch.Provider = "tavily"
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"web_search": false},
		},
		{
			name: "empty allowlist in allowlist mode closes the host gate",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.Tools.WebFetch.Enabled = true
				s.cfg.Tools.WebFetch.URLPolicy = "allowlist"
				s.cfg.Tools.WebSearch.Enabled = true
				s.cfg.Tools.Browser.Enabled = true
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"web_search": false, "browser": false},
		},
		{
			name: "non-empty allowlist in allowlist mode opens the host gate",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.Tools.WebFetch.Enabled = true
				s.cfg.Tools.WebFetch.URLPolicy = "allowlist"
				s.cfg.Tools.WebFetch.URLAllowlist = []string{"localhost"}
				s.cfg.Tools.WebSearch.Enabled = true
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"web_search": true},
		},
		{
			name: "browser flag enables browser",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.Tools.WebFetch.Enabled = true
				s.cfg.Tools.Browser.Enabled = true
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"browser": true},
		},
		{
			name: "browser without the web_fetch host gate is unavailable",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.Tools.Browser.Enabled = true
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"browser": false},
		},
		{
			name: "gateways enabled flip telegram and discord",
			mutate: func(s *Server) {
				s.cfgMu.Lock()
				s.cfg.Gateways.Telegram.Enabled = true
				s.cfg.Gateways.Discord.Enabled = true
				s.cfgMu.Unlock()
			},
			want: map[string]bool{"telegram": true, "discord": true},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ts, s, sessions, _ := newPrincipalTestServer(t, filepath.Join(t.TempDir(), "test.db"), principalTestUsers())
			tc.mutate(s)
			sess, err := sessions.Create(context.Background(), "parent", "127.0.0.1", "test")
			if err != nil {
				t.Fatalf("sessions.Create: %v", err)
			}
			code, body := doAuthReq(t, ts, http.MethodGet, "/api/capabilities", sess, nil)
			if code != http.StatusOK {
				t.Fatalf("GET status = %d, want 200 (body: %s)", code, body)
			}
			resp := decodeCapabilities(t, body)
			for id, want := range tc.want {
				item := capabilityByID(t, resp, id)
				if item == nil {
					t.Fatalf("capability %q missing from response", id)
				}
				if item.Available != want {
					t.Errorf("capability %q available = %v, want %v (detail: %q)", id, item.Available, want, item.Detail)
				}
			}
		})
	}
}

// TestCapabilitiesMCPCounts pins the MCP aggregate contract: total/started/
// failed counts come from the pool's redacted health snapshot — never the
// stderr tails or error strings that ServerStates carries.
func TestCapabilitiesMCPCounts(t *testing.T) {
	t.Parallel()
	ts, s, sessions, _ := newPrincipalTestServer(t, filepath.Join(t.TempDir(), "test.db"), principalTestUsers())

	pool := mcp.NewPool("", false, false)
	t.Cleanup(pool.StopAll)

	// A started in-process server (immediate handshake, one tool).
	srv := mcpserver.NewMCPServer("mock-server", "1.0.0", mcpserver.WithToolCapabilities(true))
	srv.AddTool(mcpkit.NewTool("echo",
		mcpkit.WithDescription("Echo input text"),
		mcpkit.WithString("text", mcpkit.Description("Text to echo")),
	), func(ctx context.Context, req mcpkit.CallToolRequest) (*mcpkit.CallToolResult, error) {
		return mcpkit.NewToolResultText(req.GetString("text", "")), nil
	})
	if err := pool.RegisterInProcessServer("healthy", srv); err != nil {
		t.Fatalf("RegisterInProcessServer: %v", err)
	}

	// A server that cannot start at all (command does not exist) → failed.
	pool.RegisterFromConfig(map[string]config.MCPServerConfig{
		"broken": {Transport: "stdio", Command: "/nonexistent-failing-mcp-server"},
	}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool.StartAll(ctx)

	s.cfgMu.Lock()
	s.pool = pool
	s.cfgMu.Unlock()

	parentSess, err := sessions.Create(context.Background(), "parent", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("sessions.Create: %v", err)
	}
	code, body := doAuthReq(t, ts, http.MethodGet, "/api/capabilities", parentSess, nil)
	if code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200 (body: %s)", code, body)
	}
	resp := decodeCapabilities(t, body)
	if resp.MCPServers.Total != 2 || resp.MCPServers.Started != 1 || resp.MCPServers.Failed != 1 {
		t.Errorf("mcp_servers = %+v, want {total:2 started:1 failed:1}", resp.MCPServers)
	}
}

// TestCapabilitiesNilPoolIsZero pins the no-pool case (pool not wired): the
// MCP aggregate reports zeros instead of failing or 500-ing.
func TestCapabilitiesNilPoolIsZero(t *testing.T) {
	t.Parallel()
	ts, _, sessions, _ := newPrincipalTestServer(t, filepath.Join(t.TempDir(), "test.db"), principalTestUsers())
	parentSess, err := sessions.Create(context.Background(), "parent", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("sessions.Create: %v", err)
	}
	code, body := doAuthReq(t, ts, http.MethodGet, "/api/capabilities", parentSess, nil)
	if code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200 (body: %s)", code, body)
	}
	resp := decodeCapabilities(t, body)
	if resp.MCPServers != (mcpCapabilityCounts{Total: 0, Started: 0, Failed: 0}) {
		t.Errorf("mcp_servers = %+v, want zeros", resp.MCPServers)
	}
}
