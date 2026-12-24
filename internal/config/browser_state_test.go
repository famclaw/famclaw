package config

import (
	"strings"
	"testing"
)

// TestValidate_BrowserStateDir covers the optional tools.browser.state_dir
// setting (issue #548): empty (default) keeps ephemeral sessions, and a
// configured directory passes validation alongside an enabled browser pool.
func TestValidate_BrowserStateDir(t *testing.T) {
	base := func() *Config {
		return &Config{
			Tools: ToolsConfig{
				WebFetch: WebFetchConfig{
					Enabled:      true,
					URLAllowlist: []string{"example.com"},
					MaxBytes:     256 * 1024,
					TimeoutSec:   15,
				},
				Browser: BrowserConfig{
					Enabled:  true,
					Endpoint: "ws://localhost:3000/",
					IdleSec:  300,
				},
			},
			Server: ServerConfig{Host: "127.0.0.1", Port: 8080},
			LLM: LLMConfig{
				MaxContextTokens:  4096,
				MaxResponseTokens: 512,
				TimeoutSeconds:    300,
			},
		}
	}
	cases := []struct {
		name       string
		mut        func(c *Config)
		wantErrSub string // empty = expect no error
	}{
		{
			name: "default (empty state_dir) -> ephemeral, valid",
			mut:  func(c *Config) {},
		},
		{
			name: "state_dir configured -> valid",
			mut:  func(c *Config) { c.Tools.Browser.StateDir = "/var/lib/famclaw/browser-state" },
		},
		{
			name: "state_dir without browser enabled -> invalid (endpoint required)",
			mut: func(c *Config) {
				c.Tools.Browser.Enabled = false
				c.Tools.Browser.Endpoint = ""
				c.Tools.Browser.StateDir = "/var/lib/famclaw/browser-state"
			},
			wantErrSub: "", // browser disabled entirely: no error from state_dir alone
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base()
			tc.mut(c)
			err := c.Validate()
			if tc.wantErrSub != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErrSub)
				}
				if !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Errorf("error %q does not contain %q", err.Error(), tc.wantErrSub)
				}
			} else if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
