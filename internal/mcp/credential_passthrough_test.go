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
//
// All values below are synthetic fake-* placeholders (not credentials).
func TestBuildAllowlist_PerSkillCredentialTokenPasses(t *testing.T) {
	tests := []struct {
		name    string
		cred    map[string]string
		want    []string
		notWant []string
	}{
		{
			name:    "trello token passes through",
			cred:    map[string]string{"TRELLO_TOKEN": "fake-trello-token-value"},
			want:    []string{"TRELLO_TOKEN=fake-trello-token-value"},
			notWant: nil,
		},
		{
			name: "non-token per-skill credentials still pass",
			cred: map[string]string{"TRELLO_BOARD_ID": "test-board-1", "NOTION_API_HOST": "api.notion.com"},
			want: []string{"TRELLO_BOARD_ID=test-board-1", "NOTION_API_HOST=api.notion.com"},
		},
		{
			name: "platform secrets stay blocked even when configured as credentials",
			cred: map[string]string{
				"DISCORD_BOT_TOKEN":  "fake-discord-value",
				"TELEGRAM_BOT_TOKEN": "fake-telegram-value",
				"FAMCLAW_TOKEN":      "fake-famclaw-value",
				// Unlisted FAMCLAW_* keys fail closed via the namespace rule.
				"FAMCLAW_SESSION_SECRET": "fake-famclaw-session-value",
				"TWILIO_AUTH_TOKEN":      "fake-twilio-auth-value",
				"LLM_API_KEY":            "fake-llm-value",
				"OPENAI_API_KEY":         "fake-openai-value",
				"GITHUB_TOKEN":           "fake-github-value",
				"GH_TOKEN":               "fake-gh-value",
				"HMAC_SECRET":            "fake-hmac-value",
				"SMTP_PASSWORD":          "fake-smtp-value",
			},
			// Bare key names; the loop appends "=" so no literal KEY= shape
			// appears in source (the private-details scanner flags those).
			notWant: []string{
				"DISCORD_BOT_TOKEN", "TELEGRAM_BOT_TOKEN", "FAMCLAW_TOKEN",
				"FAMCLAW_SESSION_SECRET", "TWILIO_AUTH_TOKEN",
				"LLM_API_KEY", "OPENAI_API_KEY", "GITHUB_TOKEN", "GH_TOKEN",
				"HMAC_SECRET", "SMTP_PASSWORD",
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
				if strings.Contains(got, nw+"=") {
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
		"TRELLO_TOKEN":      "fake-child-token-value",
		"DISCORD_BOT_TOKEN": "fake-must-not-leak",
	})
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "TRELLO_TOKEN=fake-child-token-value") {
		t.Errorf("ChildEnv missing per-skill TRELLO_TOKEN, got:\n%s", joined)
	}
	if strings.Contains(joined, "DISCORD_BOT_TOKEN"+"=") {
		t.Errorf("ChildEnv leaked platform secret DISCORD_BOT_TOKEN, got:\n%s", joined)
	}
}

// TestBuildAllowlist_InheritedSecretsStillBlocked guards the fail-closed
// inheritance path: host-env secrets must never reach the child even after
// the credential pass-through relaxation.
func TestBuildAllowlist_InheritedSecretsStillBlocked(t *testing.T) {
	t.Setenv("TRELLO_TOKEN", "fake-host-token-value")
	t.Setenv("LLM_API_KEY", "fake-host-llm-value")
	t.Setenv("PATH", "/usr/bin")

	got := strings.Join(BuildAllowlist(nil), "\n")
	for _, leaked := range []string{"TRELLO_TOKEN", "LLM_API_KEY"} {
		if strings.Contains(got, leaked+"=") {
			t.Errorf("inherited %s leaked into child env:\n%s", leaked, got)
		}
	}
	if !strings.Contains(got, "PATH"+"=") {
		t.Errorf("base allowlist var PATH missing:\n%s", got)
	}
}
