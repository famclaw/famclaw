package web

import (
	"net/http"
	"strings"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/mcp"
)

// capabilityItem is one boolean capability row in the /api/capabilities
// response. Label and Detail are fixed, neutral, non-empty strings chosen
// here — never config-derived values — so the endpoint can only ever expose
// WHETHER a feature is configured, never any part of HOW (no endpoints,
// tokens, keys, paths, or error text).
type capabilityItem struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Available bool   `json:"available"`
	Detail    string `json:"detail"`
}

// mcpCapabilityCounts aggregates MCP server lifecycle states from the
// pool's redacted health snapshot. Counts only — ServerState.Error and
// Stderr may contain secrets echoed by a crashing child and are never
// copied into this response.
type mcpCapabilityCounts struct {
	Total   int `json:"total"`
	Started int `json:"started"`
	Failed  int `json:"failed"`
}

// handleCapabilities reports, for any authenticated household session, which
// features are configured vs unavailable. It answers the "what can this
// assistant do right now?" question without exposing a single secret: every
// field is a boolean derived from a config fact or a fixed count.
//
// Gate: s.protect (any valid session) — the data is non-sensitive, matching
// the family-state read surface. It is deliberately NOT on the public
// /api/health endpoint.
func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}

	// Capture both snapshots under one lock hold so a single response
	// reflects one consistent view, and the pool pointer read is race-free
	// under -race (the pool field may be swapped under cfgMu.Lock).
	s.cfgMu.RLock()
	items := capabilityItems(s.cfg)
	pool := s.pool
	s.cfgMu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"capabilities": items,
		"mcp_servers":  mcpCounts(pool),
	})
}

// capabilityItems derives the boolean capability rows from a config snapshot.
// The caller must hold at least the read lock; every value read here is a
// plain field or a fixed literal.
func capabilityItems(cfg *config.Config) []capabilityItem {
	textLLM := textLLMConfigured(cfg)
	vision := visionProfileConfigured(cfg)
	// Transcription mirrors its config validation (config.go requires both
	// fields when enabled): an endpoint-less, model-less flag would report a
	// green pill for a tool that fails at runtime.
	transcription := cfg.Tools.Transcription.Enabled &&
		strings.TrimSpace(cfg.Tools.Transcription.Endpoint) != "" &&
		strings.TrimSpace(cfg.Tools.Transcription.Model) != ""
	webSearch := webSearchConfigured(cfg)
	// browser_navigate reuses the web_fetch host gate, so the browser is
	// only as configured as that gate.
	browser := cfg.Tools.Browser.Enabled && hostGateOpen(cfg)
	telegram := cfg.Gateways.Telegram.Enabled
	discord := cfg.Gateways.Discord.Enabled

	const configured = "Configured"
	const notConfigured = "Not configured"
	detail := func(on bool) string {
		if on {
			return configured
		}
		return notConfigured
	}
	return []capabilityItem{
		{ID: "text_llm", Label: "Text chat", Available: textLLM, Detail: detail(textLLM)},
		{ID: "vision", Label: "Vision (images)", Available: vision, Detail: detail(vision)},
		{ID: "transcription", Label: "Voice transcription", Available: transcription, Detail: detail(transcription)},
		{ID: "web_search", Label: "Web search", Available: webSearch, Detail: detail(webSearch)},
		{ID: "browser", Label: "Browser", Available: browser, Detail: detail(browser)},
		// Reminders are a builtin: the scheduler starts unconditionally at
		// boot, so this row is always available. Delivery still depends on
		// a configured gateway and policy approval.
		{ID: "reminders", Label: "Reminders", Available: true, Detail: "Always available"},
		{ID: "telegram", Label: "Telegram", Available: telegram, Detail: detail(telegram)},
		{ID: "discord", Label: "Discord", Available: discord, Detail: detail(discord)},
	}
}

// textLLMConfigured reports whether a text chat backend is reachable in
// principle from config alone: the claude CLI provider, a legacy base_url, a
// resolvable default profile, or the local inference sidecar. It reads
// fields directly instead of calling LLMEndpointFor so an unconfigured
// server does not emit the endpoint warning log on every poll.
func textLLMConfigured(cfg *config.Config) bool {
	if cfg.LLM.Provider == "claude_cli" {
		return true
	}
	if cfg.Inference.Backend == "llama-server" {
		return true
	}
	if strings.TrimSpace(cfg.LLM.BaseURL) != "" {
		return true
	}
	if p, ok := cfg.LLM.Profiles[cfg.LLM.Default]; ok && strings.TrimSpace(p.BaseURL) != "" {
		return true
	}
	return false
}

// visionProfileConfigured reports whether image routing has a real backend:
// the named vision profile must EXIST and resolve to a non-empty endpoint.
// A dangling vision_profile name silently degrades at runtime
// (LLMEndpointForProfile falls back to the legacy default endpoint with a
// may-be-text-only warning), so reporting it as configured would be a lie —
// the same profile-lookup pattern textLLMConfigured uses for the default.
func visionProfileConfigured(cfg *config.Config) bool {
	name := strings.TrimSpace(cfg.LLM.VisionProfile)
	if name == "" {
		return false
	}
	p, ok := cfg.LLM.Profiles[name]
	return ok && strings.TrimSpace(p.BaseURL) != ""
}

// webSearchConfigured reports whether the search tool has a reachable
// backend. The hosted tavily provider queries the vendor API directly and
// does not touch the web_fetch host gate — but it is dead without its API
// key; the default SearXNG provider fetches through webfetch and is dead
// unless that gate is open.
func webSearchConfigured(cfg *config.Config) bool {
	if !cfg.Tools.WebSearch.Enabled {
		return false
	}
	if cfg.Tools.WebSearch.Provider == "tavily" {
		return strings.TrimSpace(cfg.Tools.WebSearch.TavilyAPIKey) != ""
	}
	return hostGateOpen(cfg)
}

// hostGateOpen reports whether the shared web_fetch host gate — reused by
// web_search (SearXNG) and browser_navigate — would admit a fetch at all.
// In allowlist mode an empty allowlist denies every host (the legacy SSRF
// guard), so the gate is closed; in the recommended denylist default an
// empty allowlist is normal and the gate is open. Config validation already
// rejects web_search/browser enabled without web_fetch; this mirrors the
// runtime dependency so the card can never promise a tool that cannot fetch.
func hostGateOpen(cfg *config.Config) bool {
	if !cfg.Tools.WebFetch.Enabled {
		return false
	}
	if cfg.Tools.WebFetch.ResolvedURLPolicy() == "allowlist" {
		return len(cfg.Tools.WebFetch.URLAllowlist) > 0
	}
	return true
}

// mcpCounts aggregates the pool's redacted lifecycle statuses. A nil pool
// (not wired) reports zeros rather than failing. Health() deliberately
// withholds stderr tails and error strings — both may echo child secrets —
// so this endpoint can only ever expose counts. Takes the pool pointer as an
// argument so the caller controls when it is read (under cfgMu).
func mcpCounts(pool *mcp.Pool) mcpCapabilityCounts {
	if pool == nil {
		return mcpCapabilityCounts{}
	}
	var c mcpCapabilityCounts
	for _, st := range pool.Health() {
		c.Total++
		switch st.Status {
		case mcp.StatusStarted:
			c.Started++
		case mcp.StatusFailed:
			c.Failed++
		}
	}
	return c
}
