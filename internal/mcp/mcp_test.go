package mcp

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/famclaw/famclaw/internal/config"
)

func newMockServer() *server.MCPServer {
	s := server.NewMCPServer("mock-server", "1.0.0",
		server.WithToolCapabilities(true),
	)

	s.AddTool(mcp.NewTool("echo",
		mcp.WithDescription("Echo input text"),
		mcp.WithString("text", mcp.Description("Text to echo")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		text := req.GetString("text", "")
		return mcp.NewToolResultText(text), nil
	})

	s.AddTool(mcp.NewTool("add",
		mcp.WithDescription("Add two numbers"),
		mcp.WithNumber("a", mcp.Description("First number")),
		mcp.WithNumber("b", mcp.Description("Second number")),
	), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		a := req.GetFloat("a", 0)
		b := req.GetFloat("b", 0)
		return mcp.NewToolResultText(fmt.Sprintf("%d", int(a+b))), nil
	})

	return s
}

// newTestClient creates a Client backed by an in-process mock MCP server.
func newTestClient(t *testing.T) *Client {
	t.Helper()

	s := newMockServer()
	inner, err := mcpclient.NewInProcessClient(s)
	if err != nil {
		t.Fatalf("NewInProcessClient: %v", err)
	}
	t.Cleanup(func() { inner.Close() })

	ctx := context.Background()

	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "1.0"}
	_, err = inner.Initialize(ctx, initReq)
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	toolsResult, err := inner.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}

	return &Client{
		name:          "mock",
		transportType: "inprocess",
		inner:         inner,
		ready:         true,
		tools:         toolsResult.Tools,
	}
}

// ── Transport constructor tests ──────────────────────────────────────────────

func TestNewTransportClient_Stdio(t *testing.T) {
	cfg := config.MCPServerConfig{Transport: "stdio", Command: "echo"}
	c := NewTransportClient("test", cfg, "", false, false)
	if c.transportType != "stdio" {
		t.Errorf("transport = %q, want stdio", c.transportType)
	}
}

func TestNewTransportClient_HTTP(t *testing.T) {
	cfg := config.MCPServerConfig{Transport: "http", URL: "http://localhost:9999/mcp"}
	c := NewTransportClient("test", cfg, "", false, false)
	if c.transportType != "http" {
		t.Errorf("transport = %q, want http", c.transportType)
	}
}

func TestNewTransportClient_SSE(t *testing.T) {
	cfg := config.MCPServerConfig{Transport: "sse", URL: "http://localhost:9999/sse"}
	c := NewTransportClient("test", cfg, "", false, false)
	if c.transportType != "sse" {
		t.Errorf("transport = %q, want sse", c.transportType)
	}
}

func TestNewTransportClient_DefaultStdio(t *testing.T) {
	cfg := config.MCPServerConfig{Command: "some-cmd"}
	c := NewTransportClient("test", cfg, "", false, false)
	if c.transportType != "stdio" {
		t.Errorf("empty transport with command should default to stdio, got %q", c.transportType)
	}
}

func TestNewTransportClient_DefaultHTTP(t *testing.T) {
	cfg := config.MCPServerConfig{URL: "http://example.com/mcp"}
	c := NewTransportClient("test", cfg, "", false, false)
	if c.transportType != "http" {
		t.Errorf("empty transport with url should default to http, got %q", c.transportType)
	}
}

func TestNewTransportClient_UnknownTransportFails(t *testing.T) {
	cfg := config.MCPServerConfig{Transport: "grpc", URL: "localhost:50051"}
	c := NewTransportClient("test", cfg, "", false, false)
	err := c.Start(context.Background())
	if err == nil {
		t.Error("expected error for unknown transport")
	}
}

func TestNewTransportClient_StdioFailsBadBinary(t *testing.T) {
	cfg := config.MCPServerConfig{Transport: "stdio", Command: "nonexistent-binary-xyz"}
	c := NewTransportClient("test", cfg, "", false, false)
	err := c.Start(context.Background())
	if err == nil {
		t.Error("expected error for bad binary")
	}
	if c.inner != nil {
		t.Error("inner should be nil after failed start")
	}
}

// ── InProcess client tests (transport-agnostic behavior) ─────────────────────

func TestClientToolsList(t *testing.T) {
	c := newTestClient(t)
	tools := c.Tools()
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}
	names := map[string]bool{}
	for _, tool := range tools {
		names[tool.Name] = true
	}
	if !names["echo"] {
		t.Error("missing echo tool")
	}
	if !names["add"] {
		t.Error("missing add tool")
	}
}

func TestClientCallToolEcho(t *testing.T) {
	c := newTestClient(t)
	result, err := c.CallTool(context.Background(), "echo", map[string]any{"text": "hello"})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if text, ok := mcp.AsTextContent(result.Content[0]); ok {
		if text.Text != "hello" {
			t.Errorf("echo = %q, want hello", text.Text)
		}
	} else {
		t.Error("expected TextContent")
	}
}

func TestClientCallToolAdd(t *testing.T) {
	c := newTestClient(t)
	result, err := c.CallTool(context.Background(), "add", map[string]any{"a": float64(3), "b": float64(4)})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if text, ok := mcp.AsTextContent(result.Content[0]); ok {
		if text.Text != "7" {
			t.Errorf("add = %q, want 7", text.Text)
		}
	} else {
		t.Error("expected TextContent")
	}
}

func TestClientStopNilsInner(t *testing.T) {
	c := newTestClient(t)
	if len(c.Tools()) == 0 {
		t.Fatal("expected tools")
	}
	c.Stop()
	if c.inner != nil {
		t.Error("inner should be nil after Stop")
	}
	if !c.closed {
		t.Error("closed should be true after Stop")
	}
}

// ── Pool tests ───────────────────────────────────────────────────────────────

func TestPoolHasTool(t *testing.T) {
	pool := NewPool("", false, false)
	if pool.HasTool("nonexistent") {
		t.Error("empty pool should not have any tools")
	}
}

func TestPoolCallToolUnknown(t *testing.T) {
	pool := NewPool("", false, false)
	_, err := pool.CallTool(context.Background(), "ghost", nil)
	if err == nil {
		t.Error("expected error for unknown tool")
	}
}

func TestMaxToolCallIterations(t *testing.T) {
	if MaxToolCallIterations != 10 {
		t.Errorf("MaxToolCallIterations = %d, want 10", MaxToolCallIterations)
	}
}

func TestPoolStopAllEmpty(t *testing.T) {
	pool := NewPool("", false, false)
	pool.StopAll()
}

func TestPoolListToolsEmpty(t *testing.T) {
	pool := NewPool("", false, false)
	tools := pool.ListTools()
	if len(tools) != 0 {
		t.Errorf("expected 0 tools, got %d", len(tools))
	}
}

// ── Config validation tests ──────────────────────────────────────────────────

func TestValidateMCPServer(t *testing.T) {
	tests := []struct {
		name    string
		cfg     config.MCPServerConfig
		wantErr bool
	}{
		{"valid stdio abs path", config.MCPServerConfig{Transport: "stdio", Command: "/bin/echo"}, false},
		{"valid stdio with PATH env", config.MCPServerConfig{Transport: "stdio", Command: "echo", Env: map[string]string{"PATH": "/usr/bin"}}, false},
		{"valid http", config.MCPServerConfig{Transport: "http", URL: "http://localhost/mcp"}, false},
		{"valid sse", config.MCPServerConfig{Transport: "sse", URL: "http://localhost/sse"}, false},
		{"infer stdio abs", config.MCPServerConfig{Command: "/usr/bin/node", Args: []string{"server.js"}}, false},
		{"infer http", config.MCPServerConfig{URL: "http://localhost/mcp"}, false},
		{"stdio missing command", config.MCPServerConfig{Transport: "stdio"}, true},
		{"http missing url", config.MCPServerConfig{Transport: "http"}, true},
		{"unknown transport", config.MCPServerConfig{Transport: "grpc"}, true},
		{"empty config", config.MCPServerConfig{}, true},
		{"stdio relative command no PATH env", config.MCPServerConfig{Transport: "stdio", Command: "echo"}, true},
		{"bare npx without args", config.MCPServerConfig{Transport: "stdio", Command: "/usr/local/bin/npx"}, true},
		{"bare node without args", config.MCPServerConfig{Transport: "stdio", Command: "/usr/local/bin/node"}, true},
		{"npx with args and PATH", config.MCPServerConfig{Transport: "stdio", Command: "npx", Args: []string{"-y", "@modelcontextprotocol/server-playwright"}, Env: map[string]string{"PATH": "/usr/local/bin"}}, false},
		{"invalid empty env key", config.MCPServerConfig{Transport: "stdio", Command: "/bin/echo", Env: map[string]string{" ": "x"}}, true},
		{"invalid equals env key", config.MCPServerConfig{Transport: "stdio", Command: "/bin/echo", Env: map[string]string{"BAD=KEY": "x"}}, true},
		{"invalid dash env key", config.MCPServerConfig{Transport: "stdio", Command: "/bin/echo", Env: map[string]string{"-BAD": "x"}}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := config.ValidateMCPServer("test", tt.cfg)
			if tt.wantErr && err == nil {
				t.Error("expected error")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateMCPServerRejectsBlockedEnvKey(t *testing.T) {
	const blockedKey = "SOME_TOKEN"
	err := config.ValidateMCPServer("test", config.MCPServerConfig{
		Transport: "stdio",
		Command:   "/bin/echo",
		Env:       map[string]string{blockedKey: "secret"},
	})
	if err == nil {
		t.Fatal("expected blocked env key to fail validation")
	}
	if !strings.Contains(err.Error(), blockedKey) {
		t.Fatalf("validation error %q does not name blocked key %q", err, blockedKey)
	}
}

// TestStdioMCPEnvWarningsGatedOnAbsolutePath ensures the "no env declared"
// warning only fires for PATH-dependent (non-absolute) commands. An absolute
// command with no env is not at risk of PATH drift, so it should not warn.
func TestStdioMCPEnvWarningsGatedOnAbsolutePath(t *testing.T) {
	tests := []struct {
		name        string
		cfg         config.MCPServerConfig
		wantWarning bool
	}{
		{"absolute command no env: no warning", config.MCPServerConfig{Transport: "stdio", Command: "/usr/local/bin/npx", Args: []string{"-y", "pkg"}}, false},
		{"relative command no env: warning", config.MCPServerConfig{Transport: "stdio", Command: "npx", Args: []string{"-y", "pkg"}}, true},
		{"relative command, env present: no warning", config.MCPServerConfig{Transport: "stdio", Command: "node", Args: []string{"server.js"}, Env: map[string]string{"PATH": "/usr/local/bin"}}, false},
		{"non-stdio transport: no warning", config.MCPServerConfig{Transport: "http", URL: "http://localhost/mcp"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := config.StdioMCPEnvWarnings("test", tt.cfg)
			if tt.wantWarning && len(got) == 0 {
				t.Error("expected an env warning, got none")
			}
			if !tt.wantWarning && len(got) != 0 {
				t.Errorf("expected no env warning, got %v", got)
			}
		})
	}
}

func TestPoolRegisterFromConfig(t *testing.T) {
	pool := NewPool("", false, false)
	servers := map[string]config.MCPServerConfig{
		"enabled":  {Transport: "stdio", Command: "/bin/echo"},
		"disabled": {Transport: "stdio", Command: "nope", Disabled: true},
	}
	pool.RegisterFromConfig(servers, nil)
	if len(pool.clients) != 1 {
		t.Errorf("expected 1 client (disabled skipped), got %d", len(pool.clients))
	}
}

// TestPoolRegisterFromConfig_PropagatesSandboxFlag ensures the
// pool-level Sandbox flag lands on every registered Client.Sandbox so
// the per-call fail-closed path activates when the operator enabled
// the sandbox in config.
func TestPoolRegisterFromConfig_PropagatesSandboxFlag(t *testing.T) {
	pool := NewPool("/var/sandbox", true, false)
	pool.RegisterFromConfig(map[string]config.MCPServerConfig{
		"a": {Transport: "stdio", Command: "/bin/true"},
	}, nil)
	pool.mu.RLock()
	defer pool.mu.RUnlock()
	mc, ok := pool.clients["a"]
	if !ok {
		t.Fatalf("server %q not registered", "a")
	}
	if !mc.client.Sandbox {
		t.Errorf("client.Sandbox = false, want true (pool propagated Sandbox=true)")
	}
	if mc.client.SandboxRoot != "/var/sandbox" {
		t.Errorf("client.SandboxRoot = %q, want /var/sandbox", mc.client.SandboxRoot)
	}
}

// TestPool_StartAll_FailClosedOnSandboxKernelGap covers the new boot-time
// fail-closed probe. When Sandbox=true and the kernel is missing one of
// the required features (landlock or seccomp), StartAll must return an
// error rather than spawning unsandboxed subprocesses. On a host that
// actually has both landlock and seccomp the probe succeeds and the
// test is skipped — guarding against environment-dependent flips.
func TestPool_StartAll_FailClosedOnSandboxKernelGap(t *testing.T) {
	pool := NewPool(t.TempDir(), true, false)
	// Register one synthetic stdio server so StartAll has something to
	// iterate over if the kernel probe passes; the test skips in that
	// case so we never actually try to spawn the fake binary.
	pool.RegisterFromConfig(map[string]config.MCPServerConfig{
		"never": {Transport: "stdio", Command: "/bin/true"},
	}, nil)
	if checkLandlockSupport() && checkSeccompSupport() {
		t.Skip("kernel has both landlock and seccomp — cannot exercise fail-closed path here")
	}
	err := pool.StartAll(context.Background())
	if err == nil {
		t.Fatalf("expected fail-closed error, got nil")
	}
	if !strings.Contains(err.Error(), "sandbox") {
		t.Fatalf("expected sandbox-related error, got %v", err)
	}
}

// ── Environment isolation tests ───────────────────────────────────────────────

func TestEnvKeyBlocked(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"FAMCLAW_LLM_API_KEY", true},
		{"TELEGRAM_TOKEN", true},
		{"TELEGRAM_BOT_TOKEN", true},
		{"DISCORD_TOKEN", true},
		{"DISCORD_BOT_TOKEN", true},
		{"HMAC_SECRET", true},
		{"OPENAI_API_KEY", true},
		{"ANTHROPIC_API_KEY", true},
		{"SMTP_PASSWORD", true},
		{"TWILIO_TOKEN", true},
		{"PATH", false},
		{"HOME", false},
		{"LANG", false},
		{"TZ", false},
		{"GOPATH", false},
		{"SHELL", false},
		{"TERM", false},
		{"FAKETOKEN123", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := envKeyBlocked(tt.name)
			if got != tt.want {
				t.Errorf("envKeyBlocked(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestEnvKeyBlockedCaseInsensitive(t *testing.T) {
	// Case-insensitive check should also block.
	got := envKeyBlocked("fAmClAw_llM_aPi_KeY")
	if !got {
		t.Error("envKeyBlocked should be case-insensitive")
	}
	got = envKeyBlocked("telegram_token")
	if !got {
		t.Error("envKeyBlocked should be case-insensitive for TELEGRAM_TOKEN")
	}
}

func TestBuildAllowlist_NoSecrets(t *testing.T) {
	// Set sensitive vars in the process environment.
	t.Setenv("FAMCLAW_LLM_API_KEY", "sk-fake-llm-key")
	t.Setenv("TELEGRAM_BOT_TOKEN", "111111:AAAbbbbCCC")
	t.Setenv("DISCORD_TOKEN", "dGVzdF9kaXNjb3JkX3Rva2Vu")
	t.Setenv("HMAC_SECRET", "super-secret-hmac-key")
	t.Setenv("OPENAI_API_KEY", "sk-openai-key")
	t.Setenv("SMTP_PASSWORD", "smtp-pass")
	// Also set good vars that should pass through.
	t.Setenv("PATH", "/usr/local/bin:/usr/bin:/bin")
	t.Setenv("HOME", "/home/testuser")
	t.Setenv("LANG", "en_US.UTF-8")
	t.Setenv("TZ", "UTC")
	t.Setenv("CUSTOM_VAR", "should-not-appear")

	allowlist := buildAllowlist(nil)

	// Check that blocked vars are NOT present.
	allowlistStr := fmt.Sprintf("%v", allowlist)
	for _, bad := range []string{"FAMCLAW_LLM_API_KEY", "TELEGRAM_BOT_TOKEN", "DISCORD_TOKEN", "HMAC_SECRET", "OPENAI_API_KEY", "SMTP_PASSWORD"} {
		if strings.Contains(allowlistStr, bad) {
			t.Errorf("allowlist should not contain %q, got: %v", bad, allowlist)
		}
	}

	// Check that base allowlist vars ARE present.
	for _, good := range []string{"PATH=", "HOME=", "LANG="} {
		found := false
		for _, entry := range allowlist {
			if strings.HasPrefix(entry, good) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("allowlist should contain %q, got: %v", good, allowlist)
		}
	}

	// CUSTOM_VAR should NOT be in the allowlist (not base + no credKeys).
	if strings.Contains(allowlistStr, "CUSTOM_VAR") {
		t.Errorf("allowlist should not contain CUSTOM_VAR, got: %v", allowlist)
	}
}

func TestBuildAllowlist_IncludesCredentialKeys(t *testing.T) {
	t.Setenv("TELEGRAM_BOT_TOKEN", "111111:AAAbbbbCCC")
	t.Setenv("PATH", "/usr/bin")

	// Cred keys that are NOT blocked (e.g. custom skill vars).
	credKeys := map[string]string{
		"MY_CUSTOM_VAR": "secret-value",
	}
	allowlist := buildAllowlist(credKeys)

	allowlistStr := fmt.Sprintf("%v", allowlist)
	if !strings.Contains(allowlistStr, "MY_CUSTOM_VAR=secret-value") {
		t.Errorf("allowlist should include cred key MY_CUSTOM_VAR, got: %v", allowlist)
	}
	if !strings.Contains(allowlistStr, "PATH=/usr/bin") {
		t.Errorf("allowlist should include PATH, got: %v", allowlist)
	}
}

func TestBuildAllowlist_CredentialKeysPassThrough(t *testing.T) {
	// Credential keys from config are trusted and pass through
	// (they are explicitly set by famclaw, not leaked from the
	// process environment).  envKeyBlocked only applies to base
	// allowlist vars pulled from os.LookupEnv.
	t.Setenv("HMAC_SECRET", "process-env-value")

	credKeys := map[string]string{
		"MY_CRED": "trusted-value",
	}
	allowlist := buildAllowlist(credKeys)

	allowlistStr := fmt.Sprintf("%v", allowlist)
	if !strings.Contains(allowlistStr, "MY_CRED=trusted-value") {
		t.Errorf("allowlist should include trusted cred key, got: %v", allowlist)
	}

	// HMAC_SECRET from process env should NOT appear
	// (it's in baseAllowlist? No — it's blocked and not in base).
	if strings.Contains(allowlistStr, "HMAC_SECRET=") {
		t.Errorf("allowlist should not leak HMAC_SECRET from process env, got: %v", allowlist)
	}
}

// TestStdioEnvIsolation spawns a real subprocess and verifies it cannot read
// sensitive environment variables.
func TestStdioEnvIsolation(t *testing.T) {
	// Set secrets in the process environment so they would leak if
	// os.Environ() were still being passed.
	t.Setenv("FAMCLAW_LLM_API_KEY", "sk-test-llm-key-12345")
	t.Setenv("TELEGRAM_BOT_TOKEN", "111:AAAbbCCDdEE")
	t.Setenv("DISCORD_BOT_TOKEN", "dGVzdF90b2tlbl8xMjM0NQ")
	t.Setenv("HMAC_SECRET", "test-hmac-secret-key")
	t.Setenv("SMTP_PASSWORD", "smtp-test-pass")

	script := "#!/bin/sh\n" +
		"LEAK=0\n" +
		"for v in FAMCLAW_LLM_API_KEY TELEGRAM_BOT_TOKEN DISCORD_BOT_TOKEN HMAC_SECRET SMTP_PASSWORD; do\n" +
		`  eval "val=\${$v:-}"` + "\n" +
		`  if [ -n "$val" ]; then echo "LEAKED:$v"; LEAK=1; fi` + "\n" +
		"done\n" +
		`if [ "$MCP_CONFIG_PATH" != "operator-path" ]; then echo "MISSING:MCP_CONFIG_PATH"; LEAK=1; fi` + "\n" +
		`if [ -n "${FOO_TOKEN:-}" ]; then echo "LEAKED:FOO_TOKEN"; LEAK=1; fi` + "\n" +
		"exit $LEAK\n"

	scriptPath := "envcheck_test.sh"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write envcheck script: %v", err)
	}
	defer os.Remove(scriptPath)

	c := &Client{
		name:          "envisolation-test",
		transportType: "stdio",
		cfg:           config.MCPServerConfig{Command: "./" + scriptPath, Env: map[string]string{"MCP_CONFIG_PATH": "operator-path", "FOO_TOKEN": "must-not-pass"}},
		env:           map[string]string{"MY_CUSTOM_CRED": "trusted-value"},
	}

	// Verify configured server variables are merged and blocked names are filtered.
	credentials := make(map[string]string, len(c.env)+len(c.cfg.Env))
	for key, value := range c.env {
		credentials[key] = value
	}
	for key, value := range c.cfg.Env {
		credentials[key] = value
	}
	allowlist := buildAllowlist(credentials)
	allowlistStr := fmt.Sprintf("%v", allowlist)
	for _, bad := range []string{"FAMCLAW_LLM_API_KEY", "TELEGRAM_BOT_TOKEN", "DISCORD_BOT_TOKEN", "HMAC_SECRET", "SMTP_PASSWORD", "FOO_TOKEN"} {
		if strings.Contains(allowlistStr, bad) {
			t.Errorf("buildAllowlist leaked %q into allowlist: %v", bad, allowlist)
		}
	}

	// The Client.Start call will fail because the script is not a real MCP
	// server, but that is fine — the env leak test is done above.
	c.Start(context.Background()) // ignore error: script is not an MCP server

	// Also do a direct subprocess invocation to confirm no leaked env vars.
	cmd := exec.Command(scriptPath)
	cmd.Env = buildAllowlist(c.env)
	out, _ := cmd.CombinedOutput()
	if len(out) > 0 {
		t.Errorf("subprocess leaked env vars:\n%s", string(out))
	}
}

// TestBuildAllowlist_Exported verifies the exported BuildAllowlist is
// the same function as the internal buildAllowlist. The sandbox launcher
// in cmd/famclaw/main.go calls the exported form to filter os.Environ()
// before syscall.Exec — make sure both routes produce identical output.
func TestBuildAllowlist_Exported(t *testing.T) {
	t.Setenv("FAMCLAW_LLM_API_KEY", "sk-test-llm-key-12345")
	t.Setenv("TELEGRAM_BOT_TOKEN", "111:AAAbbCCDdEE")
	t.Setenv("PATH", "/usr/local/bin:/usr/bin:/bin")
	t.Setenv("HOME", "/tmp")

	want := buildAllowlist(map[string]string{"MY_CUSTOM_CRED": "ok"})
	got := BuildAllowlist(map[string]string{"MY_CUSTOM_CRED": "ok"})
	if fmt.Sprintf("%v", want) != fmt.Sprintf("%v", got) {
		t.Fatalf("BuildAllowlist != buildAllowlist\nwant=%v\n got=%v", want, got)
	}
}

// TestClient_Start_FailClosedWhenSandboxRequiredButKernelLacksSupport
// guards the per-call fail-closed path inside Client.Start. When the
// pool already started (kernel support verified) the launcher will be
// installed — this test inverts those conditions: it intentionally
// requests Sandbox=true without going through the pool, and on a host
// without both landlock and seccomp the call must return the
// fail-closed error rather than silently launching unsandboxed.
func TestClient_Start_FailClosedWhenSandboxRequired(t *testing.T) {
	cfg := config.MCPServerConfig{Transport: "stdio", Command: "/bin/true"}
	c := NewTransportClient("fail-closed-test", cfg, "/tmp", true, false)
	// Force the gate to trip by patching support to false on this call.
	if checkLandlockSupport() && checkSeccompSupport() {
		t.Skip("kernel has both landlock and seccomp — cannot exercise fail-closed path here")
	}
	err := c.Start(context.Background())
	if err == nil {
		t.Fatalf("expected fail-closed error, got nil")
	}
	if !strings.Contains(err.Error(), "lacks required sandboxing support") {
		t.Fatalf("expected sandboxing-support error, got %v", err)
	}
}

// TestPool_StartAll_AllowUnconfined tests the new AllowUnconfined functionality
func TestPool_StartAll_AllowUnconfined(t *testing.T) {
	// Test that the new parameter is accepted and handled
	_ = NewPool(t.TempDir(), true, true)   // Should compile and work
	_ = NewPool(t.TempDir(), false, true)  // Should compile and work
	_ = NewPool(t.TempDir(), true, false)  // Should compile and work
	_ = NewPool(t.TempDir(), false, false) // Should compile and work

	// Test that AllowUnconfined field is properly set
	pool := NewPool(t.TempDir(), true, true)
	if !pool.AllowUnconfined {
		t.Error("AllowUnconfined should be true when passed as true")
	}

	pool = NewPool(t.TempDir(), true, false)
	if pool.AllowUnconfined {
		t.Error("AllowUnconfined should be false when passed as false")
	}
}

// TestSandboxDecision tests the sandboxDecision function with various combinations
func TestSandboxDecision(t *testing.T) {
	tests := []struct {
		name            string
		landlockOK      bool
		seccompOK       bool
		allowUnconfined bool
		wantProceed     bool
		wantWarn        bool
		wantErrNil      bool
	}{
		{"both support, no unconfined", true, true, false, true, false, true},
		{"both support, allow unconfined", true, true, true, true, false, true},
		{"landlock missing, no unconfined", false, true, false, false, false, false},
		{"landlock missing, allow unconfined", false, true, true, true, true, true},
		{"seccomp missing, no unconfined", true, false, false, false, false, false},
		{"seccomp missing, allow unconfined", true, false, true, true, true, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proceed, warn, err := sandboxDecision(tt.allowUnconfined, tt.landlockOK, tt.seccompOK)

			if proceed != tt.wantProceed {
				t.Errorf("sandboxDecision() proceed = %v, want %v", proceed, tt.wantProceed)
			}
			if warn != tt.wantWarn {
				t.Errorf("sandboxDecision() warn = %v, want %v", warn, tt.wantWarn)
			}
			if (err == nil) != tt.wantErrNil {
				t.Errorf("sandboxDecision() err == nil = %v, want %v", err == nil, tt.wantErrNil)
			}
		})
	}
}

// TestPool_UpdateFromConfig tests the UpdateFromConfig method for hot-reloading MCP server configurations
func TestPool_UpdateFromConfig(t *testing.T) {
	// Create a pool with sandbox root in a temp dir
	sandboxRoot := t.TempDir()
	pool := NewPool(sandboxRoot, false, false) // No sandbox for simplicity in test

	// Initial server configuration
	initialServers := map[string]config.MCPServerConfig{
		"server1": {Transport: "stdio", Command: "/bin/echo", Args: []string{"hello"}},
		"server2": {Transport: "http", URL: "http://localhost:8080"},
	}
	initialCredentials := map[string]map[string]string{
		"server1": {"KEY1": "VALUE1"},
		"server2": {"KEY2": "VALUE2"},
	}

	// Register initial configuration
	pool.UpdateFromConfig(initialServers, initialCredentials)

	// Verify initial servers are present (check by server name matching)
	if _, exists := pool.clients["server1"]; !exists {
		t.Error("server1 not found in pool clients")
	} else if mc := pool.clients["server1"]; mc.name != "server1" {
		t.Error("server1 entry is not a server entry (tool alias?)")
	}
	if _, exists := pool.clients["server2"]; !exists {
		t.Error("server2 not found in pool clients")
	} else if mc := pool.clients["server2"]; mc.name != "server2" {
		t.Error("server2 entry is not a server entry (tool alias?)")
	}

	// New server configuration - add server3, change server2, remove server1
	newServers := map[string]config.MCPServerConfig{
		"server2": {Transport: "stdio", Command: "/bin/echo", Args: []string{"world"}}, // Changed
		"server3": {Transport: "http", URL: "http://localhost:9090"},                   // Added
	}
	newCredentials := map[string]map[string]string{
		"server2": {"KEY2": "NEW_VALUE2"}, // Changed
		"server3": {"KEY3": "VALUE3"},     // Added
	}

	// Update with new configuration
	pool.UpdateFromConfig(newServers, newCredentials)

	// Verify updated state
	// server1 should be removed
	if _, exists := pool.clients["server1"]; exists {
		t.Error("server1 should have been removed but still exists")
	}

	// server2 should be present and updated
	if mc, exists := pool.clients["server2"]; !exists || mc.name != "server2" {
		t.Error("server2 not found or not a server entry after update")
	} else {
		if mc.cfg.Command != "/bin/echo" {
			t.Errorf("server2 command not updated: got %q, want /bin/echo", mc.cfg.Command)
		}
		if len(mc.cfg.Args) != 1 || mc.cfg.Args[0] != "world" {
			t.Errorf("server2 args not updated: got %v, want [world]", mc.cfg.Args)
		}
		if mc.env["KEY2"] != "NEW_VALUE2" {
			t.Errorf("server2 credential not updated: got %q, want NEW_VALUE2", mc.env["KEY2"])
		}
	}

	// server3 should be present and added
	if mc, exists := pool.clients["server3"]; !exists || mc.name != "server3" {
		t.Error("server3 not found or not a server entry after update")
	} else {
		if mc.cfg.URL != "http://localhost:9090" {
			t.Errorf("server3 URL not correct: got %q, want http://localhost:9090", mc.cfg.URL)
		}
		if mc.env["KEY3"] != "VALUE3" {
			t.Errorf("server3 credential not correct: got %q, want VALUE3", mc.env["KEY3"])
		}
	}

	// Test edge case: empty configuration
	pool.UpdateFromConfig(map[string]config.MCPServerConfig{}, map[string]map[string]string{})
	// After empty config, there should be no server entries
	foundServer := false
	for name, mc := range pool.clients {
		if mc.name == name { // This is a server entry
			foundServer = true
			t.Errorf("unexpected server %s found after empty config", name)
			break
		}
	}
	if foundServer {
		t.Error("expected no server entries after empty config")
	}

	// Test edge case: nil credentials
	serversWithNilCred := map[string]config.MCPServerConfig{
		"server4": {Transport: "stdio", Command: "/bin/true"},
	}
	pool.UpdateFromConfig(serversWithNilCred, nil)
	if _, exists := pool.clients["server4"]; !exists {
		t.Error("server4 not found with nil credentials")
	} else if mc := pool.clients["server4"]; mc.name != "server4" {
		t.Error("server4 entry is not a server entry (tool alias?)")
	} else {
		// env should be empty or nil when credentials input is nil
		if mc.env != nil && len(mc.env) > 0 {
			t.Error("server4 should have nil or empty env with nil credentials input")
		}
	}
}

func TestReloadConfig_StartFailureAndState(t *testing.T) {
	pool := NewPool(t.TempDir(), false, false)
	cfg := &config.Config{}
	cfg.Skills.MCPServers = map[string]config.MCPServerConfig{"broken": {Transport: "stdio", Command: "/definitely/not/a/real/mcp-server"}}
	results := pool.ReloadConfig(cfg)
	if results["broken"] == nil {
		t.Fatal("expected per-server start error")
	}
	states := pool.ServerStates()
	if len(states) != 1 || states[0].Name != "broken" || states[0].Status != "failed" || states[0].Error == "" {
		t.Fatalf("unexpected server state: %#v", states)
	}
	cfg.Skills.MCPServers = map[string]config.MCPServerConfig{}
	pool.ReloadConfig(cfg)
	if states := pool.ServerStates(); len(states) != 0 {
		t.Fatalf("removed server remains: %#v", states)
	}
}

func TestReloadConfigStartsNewServerAndExposesTools(t *testing.T) {
	httpServer := httptest.NewServer(server.NewStreamableHTTPServer(newMockServer()))
	defer httpServer.Close()
	pool := NewPool(t.TempDir(), false, false)
	defer pool.StopAll()
	cfg := &config.Config{}
	cfg.Skills.MCPServers = map[string]config.MCPServerConfig{"fixture": {Transport: "http", URL: httpServer.URL}}
	results := pool.ReloadConfig(cfg)
	if err, ok := results["fixture"]; !ok || err != nil {
		t.Fatalf("reload result = %#v", results)
	}
	if tools := pool.ListToolInfos(); len(tools) != 2 {
		t.Fatalf("hot-added tools = %d, want 2: %#v", len(tools), tools)
	}
	states := pool.ServerStates()
	if len(states) != 1 || states[0].Status != "started" || states[0].Tools != 2 {
		t.Fatalf("unexpected state: %#v", states)
	}
	result, err := pool.CallTool(context.Background(), "echo", map[string]any{"text": "hello"})
	if err != nil {
		t.Fatalf("CallTool after hot-add: %v", err)
	}
	if got := result.Content[0].(mcp.TextContent).Text; got != "hello" {
		t.Fatalf("tool result = %q, want hello", got)
	}
}
