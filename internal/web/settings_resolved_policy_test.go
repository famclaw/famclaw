package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"gopkg.in/yaml.v3"
)

// TestSettingsGET_ResolvedURLPolicy pins the additive url_policy_resolved
// field on GET /api/settings: the effective mode after the
// legacy derivation must be visible, because "unset url_policy + non-empty
// url_allowlist" silently means allowlist mode — the invisible derivation
// behind the alibaba.com false-block report.
func TestSettingsGET_ResolvedURLPolicy(t *testing.T) {
	for _, tc := range []struct {
		name      string
		policy    string
		allowlist []string
		want      string
	}{
		{name: "explicit allowlist", policy: "allowlist", allowlist: []string{"a.example"}, want: "allowlist"},
		{name: "explicit denylist", policy: "denylist", want: "denylist"},
		{name: "unset policy with non-empty allowlist derives allowlist (incident shape)", policy: "", allowlist: []string{"localhost", "wikipedia.org"}, want: "allowlist"},
		{name: "unset policy with empty allowlist defaults denylist", policy: "", want: "denylist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{
				Users: []config.UserConfig{{Name: "parent", Role: "parent", PIN: "1234"}},
				Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{
					Enabled:      true,
					URLPolicy:    tc.policy,
					URLAllowlist: tc.allowlist,
				}},
			}
			s := &Server{cfg: cfg, cfgMu: sync.RWMutex{}}
			rec := httptest.NewRecorder()
			s.handleSettingsGet(rec, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			var resp struct {
				WebFetch struct {
					URLPolicy         string   `json:"url_policy"`
					URLPolicyResolved string   `json:"url_policy_resolved"`
					URLAllowlist      []string `json:"url_allowlist"`
				} `json:"web_fetch"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.WebFetch.URLPolicyResolved != tc.want {
				t.Errorf("url_policy_resolved=%q want=%q", resp.WebFetch.URLPolicyResolved, tc.want)
			}
		})
	}
}

// TestSettingsPOST_RejectsUnknownPolicy pins the API contract for an unknown
// url_policy value: 400 with actionable wording, and no memory or disk
// mutation. This is the value an external client would have to send to make
// a nonexistent "allow_all" mode stick — it must never silently apply.
func TestSettingsPOST_RejectsUnknownPolicy(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	cfg := &config.Config{
		Users: []config.UserConfig{{Name: "parent", Role: "parent", PIN: "1234"}},
		Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{Enabled: true, URLPolicy: "denylist"}},
	}
	before, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, before, 0600); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: cfg, cfgPath: cfgPath, cfgMu: sync.RWMutex{}}
	body := `{"web_fetch":{"enabled":true,"url_policy":"allow_all"}}`
	rec := httptest.NewRecorder()
	s.handleSettingsPost(rec, httptest.NewRequest(http.MethodPost, "/api/settings", bytes.NewBufferString(body)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want=400 body=%s", rec.Code, rec.Body.String())
	}
	// Pin the intended contract, not just any 400: the rejection must name
	// the offending field (PR-Agent finding fc9a96354a2f).
	if !bytes.Contains(rec.Body.Bytes(), []byte("url_policy")) {
		t.Errorf("rejection must name the offending url_policy field: %s", rec.Body.String())
	}
	if cfg.Tools.WebFetch.URLPolicy != "denylist" {
		t.Errorf("memory policy changed to %q", cfg.Tools.WebFetch.URLPolicy)
	}
	onDisk, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(onDisk, before) {
		t.Error("rejected update changed the config file")
	}
}
