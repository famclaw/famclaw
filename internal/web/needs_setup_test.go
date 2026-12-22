package web

import (
	"sync"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
)

// TestNeedsSetup pins the first-boot wizard gate. Regression test for
// issue #109: NeedsSetup used to check only the legacy LLM.BaseURL/Model
// fields, so a profiles-only config (llm.default + llm.profiles) reported
// needs_setup forever and trapped the user in the wizard. The rule now
// mirrors config.LLMEndpointFor: a complete legacy pair OR a resolvable
// complete default profile counts as configured.
func TestNeedsSetup(t *testing.T) {
	tests := []struct {
		name     string
		llm      config.LLMConfig
		wantBool bool
	}{
		{
			name:     "empty config needs setup",
			llm:      config.LLMConfig{},
			wantBool: true,
		},
		{
			name:     "legacy base_url and model configured",
			llm:      config.LLMConfig{BaseURL: "http://ollama:11434", Model: "qwen3:14b"},
			wantBool: false,
		},
		{
			name:     "legacy base_url only needs setup",
			llm:      config.LLMConfig{BaseURL: "http://ollama:11434"},
			wantBool: true,
		},
		{
			name:     "legacy model only needs setup",
			llm:      config.LLMConfig{Model: "qwen3:14b"},
			wantBool: true,
		},
		{
			name: "profiles-only config with resolvable default is configured",
			llm: config.LLMConfig{
				Default: "lan",
				Profiles: map[string]config.LLMProfile{
					"lan":   {BaseURL: "http://ollama:11434", Model: "qwen3:14b"},
					"cloud": {BaseURL: "https://api.example.com", Model: "gpt-4o"},
				},
			},
			wantBool: false,
		},
		{
			name: "default profile missing from profiles map needs setup",
			llm: config.LLMConfig{
				Default: "lan",
				Profiles: map[string]config.LLMProfile{
					"other": {BaseURL: "http://ollama:11434", Model: "qwen3:14b"},
				},
			},
			wantBool: true,
		},
		{
			name: "default set but no profiles needs setup",
			llm: config.LLMConfig{
				Default: "lan",
			},
			wantBool: true,
		},
		{
			name: "default profile without base_url needs setup",
			llm: config.LLMConfig{
				Default:  "lan",
				Profiles: map[string]config.LLMProfile{"lan": {Model: "qwen3:14b"}},
			},
			wantBool: true,
		},
		{
			name: "default profile without model needs setup",
			llm: config.LLMConfig{
				Default:  "lan",
				Profiles: map[string]config.LLMProfile{"lan": {BaseURL: "http://ollama:11434"}},
			},
			wantBool: true,
		},
		{
			name: "profiles without default fall back to legacy and need setup",
			llm: config.LLMConfig{
				Profiles: map[string]config.LLMProfile{
					"lan": {BaseURL: "http://ollama:11434", Model: "qwen3:14b"},
				},
			},
			wantBool: true,
		},
		{
			name: "legacy fields win when both are present alongside profiles",
			llm: config.LLMConfig{
				BaseURL:  "http://legacy:11434",
				Model:    "llama3",
				Default:  "missing",
				Profiles: map[string]config.LLMProfile{},
			},
			wantBool: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &Server{cfg: &config.Config{LLM: tt.llm}, cfgMu: sync.RWMutex{}}
			if got := s.NeedsSetup(); got != tt.wantBool {
				t.Errorf("NeedsSetup() = %v, want %v", got, tt.wantBool)
			}
		})
	}
}
