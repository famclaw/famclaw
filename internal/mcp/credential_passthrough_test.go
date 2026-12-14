package mcp

import (
	"strings"
	"testing"
)

// TestBuildAllowlist_PerSkillCredentialTokenPasses pins the fix for the
// production incident where a legitimate per-skill service token configured
// under skills.credentials.<server> (e.g. TRELLO_TOKEN) was silently stripped
// from the stdio child environment because the strict *_TOKEN blocklist also
// applied to explicitly configured credential keys. Per-skill service tokens
// must reach the child; only platform secrets stay blocked everywhere.
func TestBuildAllowlist_PerSkillCredentialTokenPasses(t *testing.T) {
	tests := []struct {
		name    string
		cred    map[string]string
		want    []string
		notWant []string
	}{
		{
			name:    "trello token passes through",
			cred:    map[string]string{"TRELLO_TOKEN": "atlas-secret-token"},
			want:    []string{"TRELLO_TOKEN=atlas-secret-token"},
			notWant: nil,
		},
		{
			name: "non-token per-skill credentials still pass",
			cred: map[string]string{"TRELLO_BOARD_ID": "board123", "NOTION_API_HOST": "api.notion.com"},
			want: []string{"TRELLO_BOARD_ID=board123", "NOTION_API_HOST=api.notion.com"},
		},
		{
			name: "platform secrets stay blocked even when configured as credentials",
			cred: map[string]string{
				"DISCORD_BOT_TOKEN":  "discord-secret",
				"TELEGRAM_BOT_TOKEN": "telegram-secret",
				"FAMCLAW_TOKEN":      "famclaw-secret",
				"LLM_API_KEY":        "llm-secret",
				"OPENAI_API_KEY":     "openai-secret",
				"GITHUB_TOKEN":       "gh-secret",
				"GH_TOKEN":           "gh-secret",
				"HMAC_SECRET":        "hmac-secret",
				"SMTP_PASSWORD":      "smtp-secret",
			},
			notWant: []string{
				"DISCORD_BOT_TOKEN=", "TELEGRAM_BOT_TOKEN=", "FAMCLAW_TOKEN=",
				"LLM_API_KEY=", "OPENAI_API_KEY=", "GITHUB_TOKEN=", "GH_TOKEN=",
				"HMAC_SECRET=", "SMTP_PASSWORD=",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := strings.Join(BuildAllowlist(tt.cred), "\n")
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("BuildAllowlist missing %q, got:\n%s", w, got)
				}
			}
			for _, nw := range tt.notWant {
				if strings.Contains(got, nw) {
					t.Errorf("BuildAllowlist leaked %q, got:\n%s", nw, got)
				}
			}
		})
	}
}

// TestChildEnv_PerSkillCredentialTokenPasses exercises the production entry
// point Client.start uses, so the pass-through guarantee is asserted on the
// same code path the stdio launcher runs.
func TestChildEnv_PerSkillCredentialTokenPasses(t *testing.T) {
	env := ChildEnv(map[string]string{
		"TRELLO_TOKEN":      "child-token-value",
		"DISCORD_BOT_TOKEN": "must-not-leak",
	})
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "TRELLO_TOKEN=child-token-value") {
		t.Errorf("ChildEnv missing per-skill TRELLO_TOKEN, got:\n%s", joined)
	}
	if strings.Contains(joined, "DISCORD_BOT_TOKEN=") {
		t.Errorf("ChildEnv leaked platform secret DISCORD_BOT_TOKEN, got:\n%s", joined)
	}
}

// TestBuildAllowlist_InheritedSecretsStillBlocked guards the fail-closed
// inheritance path: host-env secrets must never reach the child even after
// the credential pass-through relaxation.
func TestBuildAllowlist_InheritedSecretsStillBlocked(t *testing.T) {
	t.Setenv("TRELLO_TOKEN", "host-env-token-must-not-leak")
	t.Setenv("LLM_API_KEY", "host-llm-key-must-not-leak")
	t.Setenv("PATH", "/usr/bin")

	got := strings.Join(BuildAllowlist(nil), "\n")
	if strings.Contains(got, "TRELLO_TOKEN=") {
		t.Errorf("inherited TRELLO_TOKEN leaked into child env:\n%s", got)
	}
	if strings.Contains(got, "LLM_API_KEY=") {
		t.Errorf("inherited LLM_API_KEY leaked into child env:\n%s", got)
	}
	if !strings.Contains(got, "PATH=") {
		t.Errorf("base allowlist var PATH missing:\n%s", got)
	}
}
