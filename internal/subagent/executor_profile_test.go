package subagent

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
)

// profileRoutingServer returns a mock OpenAI-compatible server whose reply
// names the endpoint, so a test can observe which LLM endpoint the
// subagent actually called.
func profileRoutingServer(name string) *httptest.Server {
	return httptest.NewServer(mockOpenAIResponse("hello from the "+name+" endpoint", nil))
}

// TestExecute_ProfileRouting covers the llm.subagent_profile resolution:
// an empty profile argument uses subagent_profile when set, an explicit
// profile argument always overrides it, and an empty subagent_profile
// preserves the existing fallback to the default endpoint.
func TestExecute_ProfileRouting(t *testing.T) {
	defaultSrv := profileRoutingServer("default")
	defer defaultSrv.Close()
	subagentSrv := profileRoutingServer("subagent")
	defer subagentSrv.Close()
	explicitSrv := profileRoutingServer("explicit")
	defer explicitSrv.Close()

	tests := []struct {
		name             string
		subagentProfile  string
		callProfile      string
		wantOutputSuffix string
	}{
		{
			name:             "empty profile uses subagent_profile when set",
			subagentProfile:  "sub-agent",
			callProfile:      "",
			wantOutputSuffix: "hello from the subagent endpoint",
		},
		{
			name:             "explicit profile overrides subagent_profile",
			subagentProfile:  "sub-agent",
			callProfile:      "explicit-profile",
			wantOutputSuffix: "hello from the explicit endpoint",
		},
		{
			name:             "empty subagent_profile falls back to default profile",
			subagentProfile:  "",
			callProfile:      "",
			wantOutputSuffix: "hello from the default endpoint",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{Prompt: "say hello", LLMProfile: tt.callProfile, MaxTurns: 5}
			deps := ExecutorDeps{
				Config: &config.Config{
					LLM: config.LLMConfig{
						SubagentProfile: tt.subagentProfile,
						Default:         "default",
						Profiles: map[string]config.LLMProfile{
							"default":          {BaseURL: defaultSrv.URL, Model: "default-model"},
							"sub-agent":        {BaseURL: subagentSrv.URL, Model: "subagent-model"},
							"explicit-profile": {BaseURL: explicitSrv.URL, Model: "explicit-model"},
						},
					},
				},
				MaxTokens: 100,
			}

			out, err := Execute(context.Background(), cfg, deps)
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if out != tt.wantOutputSuffix {
				t.Errorf("output = %q, want %q (wrong endpoint reached)", out, tt.wantOutputSuffix)
			}
		})
	}
}
