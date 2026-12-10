package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/store"
)

// TestWebFetchIncidentScenario_RejectionMessages pins the exact false-block
// scenario from the alibaba.com report (task b60e89dd) end-to-end through the
// real gate: the incident-time config shape (web_fetch enabled + non-empty
// url_allowlist, NO url_policy) derives allowlist mode and blocks unlisted
// hosts, while the post-incident live shape (explicit denylist + stale
// allowlist) allows them. Each rejection's user-visible message must name
// its reason class so a family member can tell WHICH mechanism blocked.
func TestWebFetchIncidentScenario_RejectionMessages(t *testing.T) {
	for _, tc := range []struct {
		name          string
		policy        string
		allowlist     []string
		denylist      []string
		host          string
		wantAllowed   bool
		wantReason    string
		wantMsgHas    []string
		wantMsgHasNot []string
	}{
		{
			name:        "incident shape: unset policy + non-empty allowlist derives allowlist mode",
			policy:      "",
			allowlist:   []string{"localhost", "wikipedia.org", "bbc.com"},
			host:        "alibaba.com",
			wantAllowed: false,
			wantReason:  "allowlist",
			wantMsgHas:  []string{"alibaba.com", "url_allowlist", "configuration", "not by a network failure", "parent"},
		},
		{
			name:        "explicit allowlist mode blocks unlisted host",
			policy:      "allowlist",
			allowlist:   []string{"localhost", "wikipedia.org", "bbc.com"},
			host:        "alibaba.com",
			wantAllowed: false,
			wantReason:  "allowlist",
			wantMsgHas:  []string{"url_allowlist", "parent"},
		},
		{
			name:        "listed host passes in derived allowlist mode",
			policy:      "",
			allowlist:   []string{"localhost", "wikipedia.org", "bbc.com"},
			host:        "wikipedia.org",
			wantAllowed: true,
		},
		{
			name:        "live shape (Dec 10): denylist + stale allowlist allows alibaba.com",
			policy:      "denylist",
			allowlist:   []string{"localhost", "wikipedia.org"},
			host:        "alibaba.com",
			wantAllowed: true,
		},
		{
			name:        "stale allowlist ignored in denylist mode",
			policy:      "denylist",
			allowlist:   []string{"localhost", "wikipedia.org"},
			host:        "example.org",
			wantAllowed: true,
		},
		{
			name:          "parent denylist entry blocks host with policy wording",
			policy:        "denylist",
			denylist:      []string{"alibaba.com"},
			host:          "alibaba.com",
			wantAllowed:   false,
			wantReason:    "denylist",
			wantMsgHas:    []string{"alibaba.com", "web policy", "not by a network failure", "parent"},
			wantMsgHasNot: []string{"kid-safe baseline", "url_denylist", "block list"},
		},
		{
			name:          "bundled baseline blocks kid-unsafe host with baseline wording",
			policy:        "denylist",
			host:          "omegle.com",
			wantAllowed:   false,
			wantReason:    "baseline",
			wantMsgHas:    []string{"omegle.com", "kid-safe baseline", "web policy", "not by a network failure", "parent"},
			wantMsgHasNot: []string{"url_denylist", "block list", "url_allowlist"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.Open(":memory:")
			if err != nil {
				t.Fatalf("open db: %v", err)
			}
			t.Cleanup(func() { db.Close() })
			cfg := &config.Config{
				Users: []config.UserConfig{{Name: "teo", Role: "child", AgeGroup: "age_5_12"}},
				Tools: config.ToolsConfig{WebFetch: config.WebFetchConfig{
					Enabled:      true,
					URLPolicy:    tc.policy,
					URLAllowlist: tc.allowlist,
					URLDenylist:  tc.denylist,
				}},
			}
			a := &Agent{user: &cfg.Users[0], cfg: cfg, db: db}

			allowed, reason := a.hostDecision(context.Background(), tc.host)
			if allowed != tc.wantAllowed {
				t.Fatalf("hostDecision(%q) allowed=%v want=%v (reason=%q)", tc.host, allowed, tc.wantAllowed, reason)
			}
			if reason != tc.wantReason {
				t.Fatalf("hostDecision(%q) reason=%q want=%q", tc.host, reason, tc.wantReason)
			}
			if allowed {
				return
			}
			msg := a.hostGateError(tc.host, reason).Error()
			for _, w := range tc.wantMsgHas {
				if !strings.Contains(msg, w) {
					t.Errorf("message missing %q: %q", w, msg)
				}
			}
			for _, w := range tc.wantMsgHasNot {
				if strings.Contains(msg, w) {
					t.Errorf("message must not contain %q: %q", w, msg)
				}
			}
		})
	}
}
