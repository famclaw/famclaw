package config

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestResolveLLMAPIKey(t *testing.T) {
	tests := []struct {
		name        string
		yamlKey     string
		envKey      string
		wantKey     string
		wantWarning bool
	}{
		{
			name:        "env set yaml unset → env wins",
			yamlKey:     "",
			envKey:      "sk-env-only",
			wantKey:     "sk-env-only",
			wantWarning: false,
		},
		{
			name:        "env set yaml set → env wins, no warning",
			yamlKey:     "sk-yaml-value",
			envKey:      "sk-env-wins",
			wantKey:     "sk-env-wins",
			wantWarning: false,
		},
		{
			name:        "env unset yaml set → yaml used, warning logged",
			yamlKey:     "sk-yaml-value",
			envKey:      "",
			wantKey:     "sk-yaml-value",
			wantWarning: true,
		},
		{
			name:        "env unset yaml unset → empty, no warning",
			yamlKey:     "",
			envKey:      "",
			wantKey:     "",
			wantWarning: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Capture log output
			var buf bytes.Buffer
			log.SetOutput(&buf)
			defer log.SetOutput(os.Stderr)

			// Save and restore original env var
			origEnv, envSet := os.LookupEnv("FAMCLAW_LLM_API_KEY")
			if envSet {
				defer os.Setenv("FAMCLAW_LLM_API_KEY", origEnv)
			} else {
				defer os.Unsetenv("FAMCLAW_LLM_API_KEY")
			}

			if tt.envKey != "" {
				os.Setenv("FAMCLAW_LLM_API_KEY", tt.envKey)
			} else {
				os.Unsetenv("FAMCLAW_LLM_API_KEY")
			}

			c := &Config{LLM: LLMConfig{APIKey: tt.yamlKey}}
			resolveLLMAPIKey(c)

			if c.LLM.APIKey != tt.wantKey {
				t.Errorf("APIKey = %q, want %q", c.LLM.APIKey, tt.wantKey)
			}

			logOutput := buf.String()
			hasWarning := strings.Contains(logOutput, "plaintext YAML")
			if hasWarning != tt.wantWarning {
				t.Errorf("warning present = %v, want %v (log output: %q)", hasWarning, tt.wantWarning, logOutput)
			}

			// Ensure no key value appears in log output (skip empty)
			if tt.yamlKey != "" && strings.Contains(logOutput, tt.yamlKey) {
				t.Errorf("log output contains the YAML key value: %q", logOutput)
			}
			if tt.envKey != "" && strings.Contains(logOutput, tt.envKey) {
				t.Errorf("log output contains the env key value: %q", logOutput)
			}
		})
	}
}

func TestLoadEnvOverYAML(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")

	yamlContent := `llm:
  base_url: "http://localhost:11434"
  model: "llama3"
  api_key: "sk-from-yaml"`

	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0644); err != nil {
		t.Fatal(err)
	}

	// Save and restore original env var
	origEnv, envSet := os.LookupEnv("FAMCLAW_LLM_API_KEY")
	if envSet {
		defer os.Setenv("FAMCLAW_LLM_API_KEY", origEnv)
	} else {
		defer os.Unsetenv("FAMCLAW_LLM_API_KEY")
	}

	os.Setenv("FAMCLAW_LLM_API_KEY", "sk-from-env")

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	if cfg.LLM.APIKey != "sk-from-env" {
		t.Errorf("APIKey = %q, want %q (env should override YAML)", cfg.LLM.APIKey, "sk-from-env")
	}
}

func TestLoadYAMLKeyWhenNoEnv(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")

	yamlContent := `llm:
  base_url: "http://localhost:11434"
  model: "llama3"
  api_key: "sk-from-yaml"`

	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0644); err != nil {
		t.Fatal(err)
	}

	// Save and restore original env var
	origEnv, envSet := os.LookupEnv("FAMCLAW_LLM_API_KEY")
	if envSet {
		defer os.Setenv("FAMCLAW_LLM_API_KEY", origEnv)
	} else {
		defer os.Unsetenv("FAMCLAW_LLM_API_KEY")
	}

	os.Unsetenv("FAMCLAW_LLM_API_KEY")

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error: %v", err)
	}

	if cfg.LLM.APIKey != "sk-from-yaml" {
		t.Errorf("APIKey = %q, want %q (YAML should be used when no env)", cfg.LLM.APIKey, "sk-from-yaml")
	}
}

func TestApplyDefaults_SandboxRootDefault(t *testing.T) {
	tests := []struct {
		name            string
		sandboxRoot     string
		expectedDefault string
	}{
		{
			name:            "empty sandbox_root gets default",
			sandboxRoot:     "",
			expectedDefault: "./data/sandbox",
		},
		{
			name:            "non-empty sandbox_root preserved",
			sandboxRoot:     "/custom/sandbox",
			expectedDefault: "/custom/sandbox",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Config{
				Tools: ToolsConfig{
					SandboxRoot: tt.sandboxRoot,
					Sandbox:     SandboxConfig{},
				},
				Server: ServerConfig{
					Host: "0.0.0.0",
					Port: 8080,
				},
				LLM: LLMConfig{
					MaxContextTokens:  4096,
					MaxResponseTokens: 512,
					Temperature:       0.7,
				},
				Approval: ApprovalConfig{
					ExpiryHours: 24,
				},
				Skills: SkillsConfig{
					Dir: "./skills",
				},
				Storage: StorageConfig{
					DBPath: "./data/famclaw.db",
				},
			}
			applyDefaults(c)
			if c.Tools.SandboxRoot != tt.expectedDefault {
				t.Errorf("SandboxRoot = %q, want %q", c.Tools.SandboxRoot, tt.expectedDefault)
			}
		})
	}
}

func TestValidate_SandboxRootDefaultCreatesDir(t *testing.T) {
	// Create a temporary directory for the test
	tmpDir := t.TempDir()
	originalDir, _ := os.Getwd()
	defer os.Chdir(originalDir)
	os.Chdir(tmpDir)

	// Create config with empty sandbox root
	c := &Config{
		Tools: ToolsConfig{
			SandboxRoot: "",
		},
		// Loopback bind: this test exercises the sandbox default, not the
		// bind rules (see TestValidate_ServerHost).
		Server: ServerConfig{
			Host: "127.0.0.1",
			Port: 8080,
		},
		LLM: LLMConfig{
			MaxContextTokens:  4096,
			MaxResponseTokens: 512,
			Temperature:       0.7,
		},
		Approval: ApprovalConfig{
			ExpiryHours: 24,
		},
		Skills: SkillsConfig{
			Dir: "./skills",
		},
		Storage: StorageConfig{
			DBPath: "./data/famclaw.db",
		},
	}

	// Apply defaults and validate
	applyDefaults(c)
	err := c.Validate()

	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}

	// Check if the default sandbox directory was created
	expectedDir := "./data/sandbox"
	if _, err := os.Stat(expectedDir); os.IsNotExist(err) {
		t.Errorf("expected sandbox directory %q was not created", expectedDir)
	}
}

func TestSandboxEnabled_IsEnabled(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		wantEnabled bool
	}{
		{
			name:        "unset sandbox block",
			yaml:        ``,
			wantEnabled: true,
		},
		{
			name: "enabled: false",
			yaml: `tools:
  sandbox:
    enabled: false`,
			wantEnabled: false,
		},
		{
			name: "enabled: true",
			yaml: `tools:
  sandbox:
    enabled: true`,
			wantEnabled: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, "config.yaml")
			if err := os.WriteFile(configPath, []byte(tt.yaml), 0o600); err != nil {
				t.Fatalf("failed to write config file: %v", err)
			}
			cfg, err := Load(configPath)
			if err != nil {
				t.Fatalf("failed to load config: %v", err)
			}
			applyDefaults(cfg)
			if got := cfg.Tools.Sandbox.IsEnabled(); got != tt.wantEnabled {
				t.Errorf("IsEnabled() = %v, want %v", got, tt.wantEnabled)
			}
		})
	}
}

// TestSummaryEnabled_IsEnabled pins the conversation-summary config gate
// (issue #549): unset defaults to true (feature-on); an explicit
// summary.enabled: false is honored.
func TestSummaryEnabled_IsEnabled(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		wantEnabled bool
	}{
		{
			name:        "unset summary block",
			yaml:        ``,
			wantEnabled: true,
		},
		{
			name: "enabled: false",
			yaml: `summary:
  enabled: false`,
			wantEnabled: false,
		},
		{
			name: "enabled: true",
			yaml: `summary:
  enabled: true`,
			wantEnabled: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, "config.yaml")
			if err := os.WriteFile(configPath, []byte(tt.yaml), 0o600); err != nil {
				t.Fatalf("failed to write config file: %v", err)
			}
			cfg, err := Load(configPath)
			if err != nil {
				t.Fatalf("failed to load config: %v", err)
			}
			applyDefaults(cfg)
			if got := cfg.Summary.IsEnabled(); got != tt.wantEnabled {
				t.Errorf("IsEnabled() = %v, want %v", got, tt.wantEnabled)
			}
		})
	}
}

func TestValidate_SandboxRootErrors(t *testing.T) {
	// Loopback bind keeps this test focused on the sandbox root rules;
	// the bind/secret matrix is covered by TestValidate_ServerHost.
	serverCfg := ServerConfig{
		Host: "127.0.0.1",
		Port: 8080,
	}
	llmCfg := LLMConfig{
		MaxContextTokens:  4096,
		MaxResponseTokens: 512,
		Temperature:       0.7,
		TimeoutSeconds:    300,
	}
	approvalCfg := ApprovalConfig{
		ExpiryHours: 24,
	}
	skillsCfg := SkillsConfig{
		Dir: "./skills",
	}
	storageCfg := StorageConfig{
		DBPath: "./data/famclaw.db",
	}
	tests := []struct {
		name            string
		sandboxRootFunc func() string
		setupFunc       func(string) error
		wantErr         bool
		errContains     string
		checkPathInErr  bool
	}{
		{
			name: "sandbox_root is a file",
			sandboxRootFunc: func() string {
				tmp := t.TempDir()
				return filepath.Join(tmp, "file")
			},
			setupFunc: func(path string) error {
				return os.WriteFile(path, []byte(""), 0644)
			},
			wantErr:        true,
			errContains:    "not a directory", // note: wrapped error says "not a directory"
			checkPathInErr: true,
		},
		{
			name: "sandbox_root parent not writable",
			sandboxRootFunc: func() string {
				tmp := t.TempDir()
				parent := filepath.Join(tmp, "parent")
				child := filepath.Join(parent, "child")
				// Create parent directory but make it unwritable
				os.MkdirAll(parent, 0o700)
				os.Chmod(parent, 0o000) // prevent writing
				return child
			},
			setupFunc: func(path string) error {
				// No additional setup needed; parent permissions already set
				return nil
			},
			wantErr:        true,
			errContains:    "permission denied", // from mkdir
			checkPathInErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandboxRoot := tt.sandboxRootFunc()
			// Setup
			if tt.setupFunc != nil {
				if err := tt.setupFunc(sandboxRoot); err != nil {
					t.Fatalf("setup failed: %v", err)
				}
			}

			c := &Config{
				Tools: ToolsConfig{
					SandboxRoot: sandboxRoot,
				},
				Server:   serverCfg,
				LLM:      llmCfg,
				Approval: approvalCfg,
				Skills:   skillsCfg,
				Storage:  storageCfg,
			}

			err := c.Validate()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("error %q does not contain %q", err.Error(), tt.errContains)
				}
				if tt.checkPathInErr {
					if !strings.Contains(err.Error(), sandboxRoot) {
						t.Errorf("error %q does not contain sandboxRoot %q", err.Error(), sandboxRoot)
					}
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

// TestValidate_FileSendExtraReadDirs pins the fail-fast rules for
// filesend.extra_read_dirs: every configured entry must be a non-empty
// absolute path; unset preserves the sandbox-only behavior.
func TestValidate_FileSendExtraReadDirs(t *testing.T) {
	// Config carries sync state — always construct a fresh instance, never
	// value-copy one (go vet copylocks).
	newBase := func() *Config {
		return &Config{
			Server:   ServerConfig{Host: "127.0.0.1", Port: 8080},
			LLM:      LLMConfig{MaxContextTokens: 4096, MaxResponseTokens: 512, Temperature: 0.7, TimeoutSeconds: 300},
			Approval: ApprovalConfig{ExpiryHours: 24},
			Skills:   SkillsConfig{Dir: "./skills"},
			Storage:  StorageConfig{DBPath: "./data/famclaw.db"},
		}
	}
	tests := []struct {
		name        string
		extraDirs   []string
		wantErr     bool
		errContains string
	}{
		{name: "unset preserves sandbox-only behavior", extraDirs: nil},
		{name: "absolute path accepted", extraDirs: []string{t.TempDir()}},
		{name: "empty entry rejected", extraDirs: []string{""}, wantErr: true, errContains: "non-empty absolute path"},
		{name: "whitespace-only entry rejected", extraDirs: []string{"   "}, wantErr: true, errContains: "non-empty absolute path"},
		{name: "relative entry rejected", extraDirs: []string{"outbox"}, wantErr: true, errContains: "must be an absolute path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newBase()
			c.FileSend = FileSendConfig{ExtraReadDirs: tt.extraDirs}
			err := c.Validate()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Validate() = nil, want error containing %q", tt.errContains)
				}
				if !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("error %q does not contain %q", err.Error(), tt.errContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestLLMTimeoutDefaultAndEndpoint(t *testing.T) {
	tests := []struct {
		name           string
		timeoutSeconds int
		wantTimeout    time.Duration
	}{
		{
			name:           "zero defaults to 300s",
			timeoutSeconds: 0,
			wantTimeout:    300 * time.Second,
		},
		{
			name:           "explicit 60s",
			timeoutSeconds: 60,
			wantTimeout:    60 * time.Second,
		},
		{
			name:           "explicit 120s",
			timeoutSeconds: 120,
			wantTimeout:    120 * time.Second,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Config{
				LLM: LLMConfig{
					BaseURL:        "http://localhost:11434",
					Model:          "llama3",
					TimeoutSeconds: tt.timeoutSeconds,
				},
			}
			applyDefaults(c)
			if c.LLM.TimeoutSeconds != int(tt.wantTimeout.Seconds()) {
				t.Errorf("TimeoutSeconds = %d, want %d", c.LLM.TimeoutSeconds, int(tt.wantTimeout.Seconds()))
			}
			ep := c.LLMEndpointFor(nil)
			if ep.Timeout != tt.wantTimeout {
				t.Errorf("endpoint Timeout = %v, want %v", ep.Timeout, tt.wantTimeout)
			}
		})
	}
}

func TestLLMTimeoutValidation(t *testing.T) {
	tests := []struct {
		name           string
		timeoutSeconds int
		wantErr        bool
		errContains    string
	}{
		{
			name:           "zero is valid after defaults",
			timeoutSeconds: 0,
			wantErr:        false,
		},
		{
			name:           "positive is valid",
			timeoutSeconds: 300,
			wantErr:        false,
		},
		{
			name:           "negative is invalid",
			timeoutSeconds: -5,
			wantErr:        true,
			errContains:    "must be > 0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Config{
				// Loopback bind keeps this test focused on the LLM timeout
				// rule; the bind/secret matrix is TestValidate_ServerHost.
				Server: ServerConfig{Host: "127.0.0.1", Port: 8080},
				LLM: LLMConfig{
					BaseURL:        "http://localhost:11434",
					Model:          "llama3",
					TimeoutSeconds: tt.timeoutSeconds,
				},
			}
			applyDefaults(c)
			err := c.Validate()
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("error %q does not contain %q", err.Error(), tt.errContains)
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestVisionEndpointFor(t *testing.T) {
	// Neutral synthetic endpoint config — no real credentials or URLs.
	user := &UserConfig{Name: "testuser"}
	tests := []struct {
		name      string
		cfg       LLMConfig
		wantModel string
		wantBase  string
	}{
		{
			name: "vision_profile configured",
			cfg: LLMConfig{
				VisionProfile: "vision",
				Default:       "text",
				Profiles: map[string]LLMProfile{
					"text":   {BaseURL: "http://text:8080", Model: "qwen3:1.7b"},
					"vision": {BaseURL: "http://vision:8080", Model: "qwen2.5-vl:7b"},
				},
			},
			wantModel: "qwen2.5-vl:7b",
			wantBase:  "http://vision:8080",
		},
		{
			name: "no vision_profile falls back to user endpoint",
			cfg: LLMConfig{
				Default: "text",
				Profiles: map[string]LLMProfile{
					"text": {BaseURL: "http://text:8080", Model: "qwen3:1.7b"},
				},
			},
			wantModel: "qwen3:1.7b",
			wantBase:  "http://text:8080",
		},
		{
			name: "empty vision_profile falls back to user endpoint",
			cfg: LLMConfig{
				VisionProfile: "",
				Default:       "text",
				Profiles: map[string]LLMProfile{
					"text": {BaseURL: "http://text:8080", Model: "qwen3:1.7b"},
				},
			},
			wantModel: "qwen3:1.7b",
			wantBase:  "http://text:8080",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Config{LLM: tt.cfg}
			ep := c.VisionEndpointFor(user)
			if ep.Model != tt.wantModel {
				t.Errorf("Model = %q, want %q", ep.Model, tt.wantModel)
			}
			if ep.BaseURL != tt.wantBase {
				t.Errorf("BaseURL = %q, want %q", ep.BaseURL, tt.wantBase)
			}
		})
	}
}

func TestSubagentEndpointFor(t *testing.T) {
	// Neutral synthetic endpoint config — no real credentials or URLs.
	tests := []struct {
		name        string
		cfg         LLMConfig
		profileName string // explicit profile from a spawn_agent call
		wantModel   string
		wantBase    string
	}{
		{
			name: "empty profile uses subagent_profile when set",
			cfg: LLMConfig{
				SubagentProfile: "large",
				Default:         "text",
				Profiles: map[string]LLMProfile{
					"text":  {BaseURL: "http://text:8080", Model: "qwen3:1.7b"},
					"large": {BaseURL: "http://large:8080", Model: "deepseek-r1:32b"},
				},
			},
			profileName: "",
			wantModel:   "deepseek-r1:32b",
			wantBase:    "http://large:8080",
		},
		{
			name: "explicit profile overrides subagent_profile",
			cfg: LLMConfig{
				SubagentProfile: "large",
				Default:         "text",
				Profiles: map[string]LLMProfile{
					"text":  {BaseURL: "http://text:8080", Model: "qwen3:1.7b"},
					"large": {BaseURL: "http://large:8080", Model: "deepseek-r1:32b"},
				},
			},
			profileName: "text",
			wantModel:   "qwen3:1.7b",
			wantBase:    "http://text:8080",
		},
		{
			name: "empty subagent_profile falls back to default profile",
			cfg: LLMConfig{
				SubagentProfile: "",
				Default:         "text",
				Profiles: map[string]LLMProfile{
					"text": {BaseURL: "http://text:8080", Model: "qwen3:1.7b"},
				},
			},
			profileName: "",
			wantModel:   "qwen3:1.7b",
			wantBase:    "http://text:8080",
		},
		{
			name: "empty subagent_profile and empty default falls back to legacy endpoint",
			cfg: LLMConfig{
				SubagentProfile: "",
				BaseURL:         "http://legacy:8080",
				Model:           "llama3",
			},
			profileName: "",
			wantModel:   "llama3",
			wantBase:    "http://legacy:8080",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Config{LLM: tt.cfg}
			ep := c.SubagentEndpointFor(tt.profileName)
			if ep.Model != tt.wantModel {
				t.Errorf("Model = %q, want %q", ep.Model, tt.wantModel)
			}
			if ep.BaseURL != tt.wantBase {
				t.Errorf("BaseURL = %q, want %q", ep.BaseURL, tt.wantBase)
			}
		})
	}
}

func TestWebSearchTimeoutDefault(t *testing.T) {
	tests := []struct {
		name           string
		timeoutSeconds int
		wantTimeout    int
	}{
		{
			name:           "zero defaults to 30s",
			timeoutSeconds: 0,
			wantTimeout:    WebSearchTimeoutDefault,
		},
		{
			name:           "explicit 15s preserved",
			timeoutSeconds: 15,
			wantTimeout:    15,
		},
		{
			name:           "explicit 60s preserved",
			timeoutSeconds: 60,
			wantTimeout:    60,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Config{
				Tools: ToolsConfig{
					WebSearch: WebSearchConfig{
						Enabled:    true,
						Endpoint:   "http://localhost:8888",
						TimeoutSec: tt.timeoutSeconds,
					},
					WebFetch: WebFetchConfig{
						Enabled:      true,
						URLAllowlist: []string{"localhost"},
					},
				},
			}
			applyDefaults(c)
			if c.Tools.WebSearch.TimeoutSec != tt.wantTimeout {
				t.Errorf("WebSearch.TimeoutSec = %d, want %d", c.Tools.WebSearch.TimeoutSec, tt.wantTimeout)
			}
		})
	}
}

func TestWebSearchTimeoutConstantIs30(t *testing.T) {
	if WebSearchTimeoutDefault != 30 {
		t.Errorf("WebSearchTimeoutDefault = %d, want 30", WebSearchTimeoutDefault)
	}
}

func TestCanonicalName(t *testing.T) {
	cfg := &Config{
		Users: []UserConfig{
			{Name: "dep", DisplayName: "Dep", Role: "parent"},
			{Name: "julia", DisplayName: "Julia", Role: "parent"},
			{Name: "teo", DisplayName: "Teo", Role: "child"},
			// Display name differs from canonical name (not just case), so
			// only the DisplayName match path can resolve "John Smith".
			{Name: "j_smith", DisplayName: "John Smith", Role: "parent"},
		},
	}
	cases := []struct {
		name     string
		input    string
		wantName string
		wantOK   bool
	}{
		{
			name:     "exact canonical name",
			input:    "julia",
			wantName: "julia",
			wantOK:   true,
		},
		{
			name:     "case variant of canonical name",
			input:    "JULIA",
			wantName: "julia",
			wantOK:   true,
		},
		{
			name:     "display name resolves to canonical",
			input:    "Dep",
			wantName: "dep",
			wantOK:   true,
		},
		{
			name:     "display name differing from canonical name",
			input:    "John Smith",
			wantName: "j_smith",
			wantOK:   true,
		},
		{
			name:     "case variant of differing display name",
			input:    "john smith",
			wantName: "j_smith",
			wantOK:   true,
		},
		{
			name:   "unknown name",
			input:  "stranger",
			wantOK: false,
		},
		{
			name:   "empty string",
			input:  "",
			wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotOK := cfg.CanonicalName(tc.input)
			if gotOK != tc.wantOK {
				t.Fatalf("CanonicalName(%q) ok = %v, want %v", tc.input, gotOK, tc.wantOK)
			}
			if gotName != tc.wantName {
				t.Errorf("CanonicalName(%q) = %q, want %q", tc.input, gotName, tc.wantName)
			}
		})
	}
}

func TestReasoningDefaultsAndParsing(t *testing.T) {
	yes, no := true, false

	tests := []struct {
		name        string
		reasoning   ReasoningConfig
		wantEnabled bool
		wantNil     bool
	}{
		{"unset defaults to enabled", ReasoningConfig{}, true, false},
		{"explicit false", ReasoningConfig{EnableAutoDetect: &no}, false, false},
		{"explicit true", ReasoningConfig{EnableAutoDetect: &yes}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Config{LLM: LLMConfig{Reasoning: tt.reasoning}}
			applyDefaults(c)
			if got := c.LLM.Reasoning.AutoDetectEnabled(); got != tt.wantEnabled {
				t.Fatalf("AutoDetectEnabled = %v, want %v", got, tt.wantEnabled)
			}
			if c.LLM.Reasoning.EnableAutoDetect == nil {
				t.Fatal("applyDefaults must normalise EnableAutoDetect to a non-nil pointer")
			}
		})
	}

	// Full section parsing through Load.
	dir := t.TempDir()
	path := dir + "/config.yaml"
	content := `server:
  port: 8080
llm:
  base_url: "http://198.51.100.10:4001"
  model: "smart"
  reasoning:
    enable_auto_detect: true
    litellm_url: "http://10.0.0.5:4001"
    litellm_api_key: "sk-detect"
    per_model_override:
      council: true
      smart: false
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	r := cfg.LLM.Reasoning
	if !r.AutoDetectEnabled() {
		t.Error("enable_auto_detect: want enabled")
	}
	if r.LiteLLMURL != "http://10.0.0.5:4001" {
		t.Errorf("LiteLLMURL = %q", r.LiteLLMURL)
	}
	if r.LiteLLMAPIKey != "sk-detect" {
		t.Errorf("LiteLLMAPIKey = %q", r.LiteLLMAPIKey)
	}
	if len(r.PerModelOverride) != 2 {
		t.Fatalf("PerModelOverride = %v, want 2 entries", r.PerModelOverride)
	}
	if !r.PerModelOverride["council"] || r.PerModelOverride["smart"] {
		t.Errorf("PerModelOverride = %v", r.PerModelOverride)
	}
}

// TestLLMProfileLabelRoundTrip pins `label` as a first-class YAML field on
// named LLM profiles: the display name must survive marshal/unmarshal so
// settings round-tripped through the web UI keep their labels.
func TestLLMProfileLabelRoundTrip(t *testing.T) {
	tests := []struct {
		name    string
		profile LLMProfile
	}{
		{
			name: "label preserved through round trip",
			profile: LLMProfile{
				Label:   "gateway smart tier (Mac, qwen3.6-35b-a3b)",
				BaseURL: "http://198.51.100.10:4001",
				Model:   "smart",
			},
		},
		{
			name:    "absent label stays empty",
			profile: LLMProfile{BaseURL: "http://localhost:11434", Model: "qwen3:4b"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := yaml.Marshal(map[string]LLMProfile{"primary": tt.profile})
			if err != nil {
				t.Fatalf("marshaling profiles: %v", err)
			}
			// Pin the wire key too: a marshal round trip alone would still pass
			// if the yaml tag were renamed, because both sides use the same type.
			if tt.profile.Label != "" && !strings.Contains(string(data), "label:") {
				t.Errorf("marshaled YAML missing the literal \"label:\" wire key:\n%s", data)
			}
			var got map[string]LLMProfile
			if err := yaml.Unmarshal(data, &got); err != nil {
				t.Fatalf("unmarshaling profiles: %v", err)
			}
			if want := got["primary"]; want != tt.profile {
				t.Errorf("round trip = %+v, want %+v", want, tt.profile)
			}
		})
	}

	t.Run("literal label key unmarshals onto Label", func(t *testing.T) {
		literal := "primary:\n  label: \"gateway smart tier (Mac, qwen3.6-35b-a3b)\"\n  base_url: \"http://198.51.100.10:4001\"\n  model: \"smart\"\n"
		var got map[string]LLMProfile
		if err := yaml.Unmarshal([]byte(literal), &got); err != nil {
			t.Fatalf("unmarshaling literal YAML: %v", err)
		}
		if want := got["primary"]; want.Label == "" {
			t.Errorf("literal \"label:\" key did not land on LLMProfile.Label: %+v", want)
		}
	})
}

// TestValidateServer_WildcardSecretGate pins the P0 wildcard gate
// (SECURITY_MODEL.md): a wildcard bind (0.0.0.0 / :: / *) requires a 32+
// char server secret — without one, validation fails with the actionable
// "binds to all interfaces" message instead of auto-booting. Loopback binds
// have no extra requirement (the secret is still checked for length when
// set, in Validate). The same IsWildcardHost rule drives the boot-time
// secret decision in cmd/famclaw (PR #399 F2): one definition, one rule.
func TestValidateServer_WildcardSecretGate(t *testing.T) {
	strong := strings.Repeat("a", 43)
	cases := []struct {
		name    string
		host    string
		secret  string
		policy  string
		wantErr string // "" = ok; otherwise the error must contain this
	}{
		{"wildcard 0.0.0.0 no secret", "0.0.0.0", "", "", "binds to all interfaces"},
		{"wildcard :: no secret", "::", "", "", "binds to all interfaces"},
		{"wildcard * no secret", "*", "", "", "binds to all interfaces"},
		{"wildcard short secret", "0.0.0.0", "too-short", "", "binds to all interfaces"},
		{"wildcard strong secret ok", "0.0.0.0", strong, "", ""},
		{"wildcard :: strong secret ok", "::", strong, "", ""},
		{"loopback no secret ok", "127.0.0.1", "", "", ""},
		{"loopback ::1 no secret ok", "::1", "", "", ""},
		{"specific interface ok", "10.0.0.5", strong, "", ""},
		{"invalid host", "not-an-ip", "", "", "not a valid IP"},
		{"bad origin policy", "127.0.0.1", "", "permissive", "ws_origin_policy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := ServerConfig{Host: tc.host, Port: 8080, Secret: tc.secret, WSOriginPolicy: tc.policy}
			err := validateServer(srv)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validateServer() error = %v, want none", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateServer() error = nil, want message containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateServer() error = %v, want it to mention %q", err, tc.wantErr)
			}
		})
	}
}

// TestExpandHomePrefix pins the FAC-42 skill-inventory path fix: a config
// that writes `skills.dir: ~/.famclaw/skills` (as the deployed home does)
// must resolve to the user's real home directory so the installed-skill
// inventory actually loads. Only a *leading* `~` reference is expanded; an
// absolute path, a relative path, a bare token, or a `~user` alias is left
// untouched. When the home dir cannot be determined the input is returned
// unchanged (fail-safe — we never silently re-root the inventory).
func TestExpandHomePrefix(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty stays empty", "", ""},
		{"bare tilde is home", "~", home},
		{"leading tilde-slash expands", "~/skills", filepath.Join(home, "skills")},
		{"leading tilde with deeper path expands", "~/.famclaw/skills", filepath.Join(home, ".famclaw", "skills")},
		{"absolute path untouched", "/var/skills", "/var/skills"},
		{"relative path untouched", "./skills", "./skills"},
		{"tilde mid-string untouched", "skills/~/legacy", "skills/~/legacy"},
		{"user-alias tilde untouched", "~other/skills", "~other/skills"},
		{"tilde followed by non-slash untouched", "~skills", "~skills"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := expandHomePrefix(tt.in); got != tt.want {
				t.Errorf("expandHomePrefix(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// TestExpandHomePrefix_NoHome is the fail-safe branch: if the home
// directory cannot be determined, the path is returned unchanged rather
// than re-rooted to an empty or wrong prefix.
func TestExpandHomePrefix_NoHome(t *testing.T) {
	t.Setenv("HOME", "")
	// On a platform where os.UserHomeDir errors, expandHomePrefix must be
	// a no-op. Force the error path by clearing HOME; on Linux an empty
	// HOME makes UserHomeDir fall back to the passwd lookup, so this test
	// asserts the invariant that the result is either the unchanged input
	// or a sensible absolute home — never a mangled relative path.
	got := expandHomePrefix("~/skills")
	if got == "~/skills" || filepath.IsAbs(got) {
		return
	}
	t.Errorf("expandHomePrefix(%q) = %q: expected unchanged input or an absolute home path", "~/skills", got)
}

// TestLoad_SkillsDirHomeExpansion is the end-to-end FAC-42 regression:
// loading a real config file that declares `skills.dir: ~/skills` must
// yield the home-resolved directory, because that is the exact condition
// under which the installed-skill inventory silently comes back empty and
// the assistant cannot answer skill/capability questions from it.
func TestLoad_SkillsDirHomeExpansion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	tests := []struct {
		name string
		dir  string
		want string
	}{
		{"home-relative dir expands", "~/skills", filepath.Join(home, "skills")},
		{"home-relative nested dir expands", "~/.famclaw/skills", filepath.Join(home, ".famclaw", "skills")},
		{"relative dir unchanged", "./skills", "./skills"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfgPath := filepath.Join(home, "config.yaml")
			if err := os.WriteFile(cfgPath, []byte("skills:\n  dir: "+tt.dir+"\n"), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			cfg, err := Load(cfgPath)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Skills.Dir != tt.want {
				t.Errorf("Skills.Dir = %q, want %q", cfg.Skills.Dir, tt.want)
			}
		})
	}
}

// TestIsWildcardHost pins the shared wildcard rule (PR #399 F2): the same
// helper feeds both validateServer and the cmd/famclaw boot-time secret
// decision, so the two cannot drift apart.
func TestIsWildcardHost(t *testing.T) {
	for _, host := range []string{"0.0.0.0", "::", "*"} {
		if !IsWildcardHost(host) {
			t.Errorf("IsWildcardHost(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"", "127.0.0.1", "::1", "10.0.0.5"} {
		if IsWildcardHost(host) {
			t.Errorf("IsWildcardHost(%q) = true, want false", host)
		}
	}
}

// TestIsPlatformSecretEnvKey pins the two-tier secret policy introduced for
// per-skill MCP credentials: platform/host secrets (FamClaw's own tokens, bot
// tokens, LLM/search/GitHub keys) are blocked everywhere — inherited env,
// server env, and explicitly configured per-skill credentials alike — while
// service tokens a skill legitimately owns (e.g. TRELLO_TOKEN) are not
// platform secrets and may pass through to that skill's subprocess.
func TestIsPlatformSecretEnvKey(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		// Platform secrets: blocked even in skills.credentials.
		{"FAMCLAW_TOKEN", true},
		{"FAMCLAW_LLM_API_KEY", true},
		{"FAMCLAW_HMAC_SECRET", true},
		{"DISCORD_BOT_TOKEN", true},
		{"TELEGRAM_BOT_TOKEN", true},
		{"LLM_API_KEY", true},
		{"OPENAI_API_KEY", true},
		{"ANTHROPIC_API_KEY", true},
		{"GEMINI_API_KEY", true},
		{"WEB_SEARCH_API_KEY", true},
		{"BRAVE_API_KEY", true},
		{"GITHUB_TOKEN", true},
		{"GH_TOKEN", true},
		{"HMAC_SECRET", true},
		{"SMTP_PASSWORD", true},
		{"TWILIO_TOKEN", true},
		{"TWILIO_AUTH_TOKEN", true},
		{"VAULT_SALT", true},
		// The FAMCLAW_ namespace is reserved: unlisted keys fail closed.
		{"FAMCLAW_SESSION_SECRET", true},
		{"FAMCLAW_DB_PASSWORD", true},
		{"FAMCLAW_NOTARY_KEY", true},
		// Per-skill service tokens: NOT platform secrets. Generic
		// third-party names are intentionally allowed as per-skill
		// credentials — blanket suffix rules would strip them (see
		// docs/SECURITY_MODEL.md, Environment variable handling).
		{"TRELLO_TOKEN", false},
		{"NOTION_TOKEN", false},
		{"TRELLO_API_KEY", false},
		{"AZURE_OPENAI_API_KEY", false},
		{"OPENROUTER_API_KEY", false},
		{"SESSION_SECRET", false},
		{"DB_PASSWORD", false},
		{"VAULT_KEY", false},
		{"PATH", false},
		{"HOME", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsPlatformSecretEnvKey(tt.name); got != tt.want {
				t.Errorf("IsPlatformSecretEnvKey(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestIsPlatformSecretEnvKeyCaseInsensitive(t *testing.T) {
	for _, name := range []string{"discord_bot_token", "FamClaw_Token", "llm_api_key", "github_token", "famclaw_session_secret", "twilio_auth_token"} {
		if !IsPlatformSecretEnvKey(name) {
			t.Errorf("IsPlatformSecretEnvKey(%q) = false, want true (case-insensitive)", name)
		}
	}
}

// TestIsBlockedMCPEnvKey_StillStrict guards that the strict inherited-env
// predicate keeps blocking every *_TOKEN key (including per-skill service
// tokens) so host environments can never leak via inheritance.
func TestIsBlockedMCPEnvKey_StillStrict(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"TRELLO_TOKEN", true},
		{"NOTION_TOKEN", true},
		{"DISCORD_BOT_TOKEN", true},
		{"TELEGRAM_BOT_TOKEN", true},
		{"FAMCLAW_TOKEN", true},
		{"FAMCLAW_SESSION_SECRET", true},
		{"TWILIO_AUTH_TOKEN", true},
		{"LLM_API_KEY", true},
		{"GITHUB_TOKEN", true},
		{"GH_TOKEN", true},
		{"GEMINI_API_KEY", true},
		{"WEB_SEARCH_API_KEY", true},
		{"BRAVE_API_KEY", true},
		{"PATH", false},
		{"HOME", false},
		{"TRELLO_BOARD_ID", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsBlockedMCPEnvKey(tt.name); got != tt.want {
				t.Errorf("IsBlockedMCPEnvKey(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

// TestMemoryConfig_Load pins the tiered-memory config surface (issue #556):
// memory.core_budget_chars and memory.consolidation.* parse from YAML and
// survive a Save round trip.
func TestMemoryConfig_Load(t *testing.T) {
	tests := []struct {
		name         string
		yaml         string
		wantBudget   int
		wantConsEnt  bool
		wantInterval int
	}{
		{name: "unset memory block", yaml: ``, wantBudget: 0, wantConsEnt: false, wantInterval: 0},
		{
			name: "full memory block",
			yaml: `memory:
  core_budget_chars: 3000
  consolidation:
    enabled: true
    interval_minutes: 120`,
			wantBudget: 3000, wantConsEnt: true, wantInterval: 120,
		},
		{
			name: "negative budget means unlimited",
			yaml: `memory:
  core_budget_chars: -1`,
			wantBudget: -1, wantConsEnt: false, wantInterval: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			configPath := filepath.Join(tmpDir, "config.yaml")
			if err := os.WriteFile(configPath, []byte(tt.yaml), 0o600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			cfg, err := Load(configPath)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.Memory.CoreBudgetChars != tt.wantBudget {
				t.Errorf("CoreBudgetChars = %d, want %d", cfg.Memory.CoreBudgetChars, tt.wantBudget)
			}
			if cfg.Memory.Consolidation.Enabled != tt.wantConsEnt {
				t.Errorf("Consolidation.Enabled = %v, want %v", cfg.Memory.Consolidation.Enabled, tt.wantConsEnt)
			}
			if cfg.Memory.Consolidation.IntervalMinutes != tt.wantInterval {
				t.Errorf("IntervalMinutes = %d, want %d", cfg.Memory.Consolidation.IntervalMinutes, tt.wantInterval)
			}
			// Round trip through Save/Load keeps the memory block.
			outPath := filepath.Join(tmpDir, "out.yaml")
			if err := cfg.Save(outPath); err != nil {
				t.Fatalf("save: %v", err)
			}
			reloaded, err := Load(outPath)
			if err != nil {
				t.Fatalf("reload: %v", err)
			}
			if reloaded.Memory.CoreBudgetChars != tt.wantBudget ||
				reloaded.Memory.Consolidation.Enabled != tt.wantConsEnt ||
				reloaded.Memory.Consolidation.IntervalMinutes != tt.wantInterval {
				t.Errorf("round trip changed memory config: %+v", reloaded.Memory)
			}
		})
	}
}
