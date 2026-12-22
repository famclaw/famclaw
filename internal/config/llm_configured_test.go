package config

import (
	"testing"
)

// TestLLMConfigured pins the single source of truth for the setup-wizard
// gate (web.NeedsSetup delegates here). Regression test for issue #109:
// a profiles-only config (llm.default + llm.profiles, legacy fields empty)
// must count as configured. The rule mirrors LLMEndpointFor: the default
// profile wins when it exists (and must then be complete); a missing or
// unset default falls back to the legacy base_url+model pair.
func TestLLMConfigured(t *testing.T) {
	tests := []struct {
		name string
		llm  LLMConfig
		want bool
	}{
		{
			name: "empty config is not configured",
			llm:  LLMConfig{},
			want: false,
		},
		{
			name: "legacy base_url and model configured",
			llm:  LLMConfig{BaseURL: "http://ollama:11434", Model: "qwen3:14b"},
			want: true,
		},
		{
			name: "legacy base_url only is not configured",
			llm:  LLMConfig{BaseURL: "http://ollama:11434"},
			want: false,
		},
		{
			name: "legacy model only is not configured",
			llm:  LLMConfig{Model: "qwen3:14b"},
			want: false,
		},
		{
			name: "profiles-only config with resolvable default is configured",
			llm: LLMConfig{
				Default: "lan",
				Profiles: map[string]LLMProfile{
					"lan":   {BaseURL: "http://ollama:11434", Model: "qwen3:14b"},
					"cloud": {BaseURL: "https://api.example.com", Model: "gpt-4o"},
				},
			},
			want: true,
		},
		{
			name: "default profile missing from profiles map falls back to legacy",
			llm: LLMConfig{
				Default: "lan",
				Profiles: map[string]LLMProfile{
					"other": {BaseURL: "http://ollama:11434", Model: "qwen3:14b"},
				},
			},
			want: false,
		},
		{
			name: "default profile missing falls back to complete legacy",
			llm: LLMConfig{
				BaseURL:  "http://legacy:11434",
				Model:    "llama3",
				Default:  "missing",
				Profiles: map[string]LLMProfile{},
			},
			want: true,
		},
		{
			name: "default set but no profiles is not configured",
			llm: LLMConfig{
				Default: "lan",
			},
			want: false,
		},
		{
			name: "default profile without base_url is not configured",
			llm: LLMConfig{
				Default:  "lan",
				Profiles: map[string]LLMProfile{"lan": {Model: "qwen3:14b"}},
			},
			want: false,
		},
		{
			name: "default profile without model is not configured",
			llm: LLMConfig{
				Default:  "lan",
				Profiles: map[string]LLMProfile{"lan": {BaseURL: "http://ollama:11434"}},
			},
			want: false,
		},
		{
			name: "existing but incomplete default profile does not fall back to complete legacy",
			llm: LLMConfig{
				BaseURL:  "http://legacy:11434",
				Model:    "llama3",
				Default:  "lan",
				Profiles: map[string]LLMProfile{"lan": {BaseURL: "http://ollama:11434"}},
			},
			want: false,
		},
		{
			name: "profiles without default fall back to legacy and are not configured",
			llm: LLMConfig{
				Profiles: map[string]LLMProfile{
					"lan": {BaseURL: "http://ollama:11434", Model: "qwen3:14b"},
				},
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &Config{LLM: tt.llm}
			if got := c.LLMConfigured(); got != tt.want {
				t.Errorf("LLMConfigured() = %v, want %v", got, tt.want)
			}
		})
	}
}
