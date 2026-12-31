package config

import (
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/famclaw/famclaw/internal/honeybadger"
	"github.com/famclaw/famclaw/internal/webfilter"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

type Config struct {
	Server    ServerConfig    `yaml:"server"`
	LLM       LLMConfig       `yaml:"llm"`
	Inference InferenceConfig `yaml:"inference"`
	Users     []UserConfig    `yaml:"users"`
	Gateways  GatewaysConfig  `yaml:"gateways"`
	Policies  PoliciesConfig  `yaml:"policies"`
	Approval  ApprovalConfig  `yaml:"approval"`
	Skills    SkillsConfig    `yaml:"skills"`
	Storage   StorageConfig   `yaml:"storage"`
	SecCheck  SecCheckConfig  `yaml:"seccheck"` // deprecated — use honeybadger instead
	Tools     ToolsConfig     `yaml:"tools,omitempty"`
	FileSend  FileSendConfig  `yaml:"filesend,omitempty"`
	Summary   SummaryConfig   `yaml:"summary,omitempty"`
	Memory    MemoryConfig    `yaml:"memory,omitempty"`

	// webFetchPolicyOwner is the one shared WebFetchPolicyOwner for this
	// Config instance (#423 plan §B ownership model: one owner per config,
	// shared by every Agent/handler built from this *Config). Lazily
	// allocated on first WebFetchPolicyOwner() call; unexported so
	// allocation stays internal to config, YAML-invisible, and never part
	// of the config file. See policy_owner.go.
	//
	// This replaces the old value-embedded WebFetchDenylistMu
	// sync.RWMutex: a value mutex plus a value sync.Once made any
	// Config value-copy a go vet -copylocks violation and would have
	// split the lock across copies. An atomic.Pointer to one
	// heap-allocated owner supplies the shared lock. Config itself must not
	// be copied after use because it also contains synchronization state.
	webFetchPolicyOwner atomic.Pointer[WebFetchPolicyOwner]

	// webFetchBaseline is the shared read-only kid-safe baseline
	// blocklist (the bundled baseline.txt), allocated at most once per
	// Config by WebFetchBaseline. It lives on the shared *Config — not
	// on any per-turn Agent — because agents are constructed on every
	// chat turn, and a per-Agent store would re-parse the embedded
	// baseline into a fresh map on every turn. The store is immutable
	// after construction, so a single instance is safe to share across
	// every agent (and goroutine) handed this same Config. Excluded
	// from YAML persistence (yaml:"-"); each Config loaded at startup
	// or on a file reload carries its own instance.
	webFetchBaseline *webfilter.BaselineStore `yaml:"-"`

	// webFetchBaselineOnce guards the one-time allocation of
	// webFetchBaseline. A sync.Once must not be value-copied after first
	// use, so a Config holding it must never be value-copied either:
	// production always uses *Config (the same discipline the
	// webFetchPolicyOwner note above records). A value-copied Config would
	// split the Once — and is a go vet -copylocks violation.
	webFetchBaselineOnce sync.Once `yaml:"-"`
}

// configYAML contains only the configuration fields persisted to YAML.
// Keep its fields and tags in sync with the exported fields of Config.
type configYAML struct {
	Server    ServerConfig    `yaml:"server"`
	LLM       LLMConfig       `yaml:"llm"`
	Inference InferenceConfig `yaml:"inference"`
	Users     []UserConfig    `yaml:"users"`
	Gateways  GatewaysConfig  `yaml:"gateways"`
	Policies  PoliciesConfig  `yaml:"policies"`
	Approval  ApprovalConfig  `yaml:"approval"`
	Skills    SkillsConfig    `yaml:"skills"`
	Storage   StorageConfig   `yaml:"storage"`
	SecCheck  SecCheckConfig  `yaml:"seccheck"`
	Tools     ToolsConfig     `yaml:"tools,omitempty"`
	FileSend  FileSendConfig  `yaml:"filesend,omitempty"`
	Summary   SummaryConfig   `yaml:"summary,omitempty"`
	Memory    MemoryConfig    `yaml:"memory,omitempty"`
}

// MarshalYAML avoids reflecting over Config's synchronization state. Callers
// must still synchronize concurrent writes to the exported configuration fields.
func (c *Config) MarshalYAML() (any, error) {
	return configYAML{
		Server: c.Server, LLM: c.LLM, Inference: c.Inference, Users: c.Users,
		Gateways: c.Gateways, Policies: c.Policies, Approval: c.Approval,
		Skills: c.Skills, Storage: c.Storage, SecCheck: c.SecCheck, Tools: c.Tools,
		FileSend: c.FileSend, Summary: c.Summary, Memory: c.Memory,
	}, nil
}

// MemoryConfig controls the tiered memory layer (issue #556): a bounded
// core block is always injected into the system prompt, while the rest
// stays reachable through the recall tool.
type MemoryConfig struct {
	// CoreBudgetChars caps the character budget of the always-injected
	// user-memory core block. Pinned memories are selected first, then
	// the most recently updated ones, until the budget is used. <=0
	// selects usermemory.DefaultCoreBudgetChars; a negative value opts
	// out of capping entirely (legacy always-inject-everything).
	// Memories that do not fit stay available via the recall tool.
	CoreBudgetChars int `yaml:"core_budget_chars,omitempty"`

	// Consolidation is the opt-in "sleep-time" background pass that
	// deduplicates and prunes user memories (and, when an LLM backend
	// is configured, extracts durable facts from recent conversations).
	Consolidation MemoryConsolidationConfig `yaml:"consolidation,omitempty"`
}

// MemoryConsolidationConfig gates the background consolidation job.
// It is opt-in: Enabled defaults to false, so deployments keep the
// pre-#556 behavior until they turn it on.
type MemoryConsolidationConfig struct {
	Enabled bool `yaml:"enabled,omitempty"`
	// IntervalMinutes is the gap between consolidation passes. <=0
	// selects the default (6 hours).
	IntervalMinutes int `yaml:"interval_minutes,omitempty"`
}

// DefaultConsolidationInterval is the consolidation cadence used when
// memory.consolidation.interval_minutes is not set.
const DefaultConsolidationInterval = 6 * time.Hour

// SummaryConfig controls the incremental conversation summary (issue #549):
// a compact running digest of the messages that fall out of the recent
// verbatim window, folded in with one bounded LLM call per refresh.
type SummaryConfig struct {
	// Enabled is nil = unset (defaults to true); explicit false disables
	// BOTH the refresh and the prompt injection, restoring the pre-#549
	// behavior (verbatim window only, older messages dropped). Useful for
	// latency- or token-sensitive deployments (e.g. a local inference
	// sidecar) that do not want an extra summarizer round trip per turn.
	Enabled *bool `yaml:"enabled,omitempty"`
}

// IsEnabled reports whether the conversation summary is on. Unset (nil)
// defaults to true (feature-on, matching the shipped behavior of #549);
// an explicit false is honored.
func (s SummaryConfig) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// WebFetchPolicyOwner returns the one shared WebFetchPolicyOwner for this
// Config instance. Every caller that holds this *Config — Agents, admin
// tool Deps, the web settings endpoint — reaches the SAME owner through
// this method, which is what makes the cross-Agent exclusion work (the
// rounds 16/17 failure mode was a per-Agent VALUE mutex that could never
// be shared).
func (c *Config) WebFetchPolicyOwner() *WebFetchPolicyOwner {
	if p := c.webFetchPolicyOwner.Load(); p != nil {
		return p
	}
	p := &WebFetchPolicyOwner{}
	if c.webFetchPolicyOwner.CompareAndSwap(nil, p) {
		return p
	}
	// Lost the race against a concurrent first call: use the winner.
	return c.webFetchPolicyOwner.Load()
}

// WebFetchBaseline returns the shared read-only kid-safe baseline
// blocklist, allocating it at most once per Config. The store is
// immutable after construction, so all agents (and goroutines) that
// hold this Config share one instance, which eliminates the per-turn
// allocation that a per-Agent sync.Once would cause.
//
// The initial publication takes the shared policy-owner lock. Call this
// accessor outside that lock, and unconditionally rather than reading the
// pointer first; sync.Once coordinates initialization and later reads.
func (c *Config) WebFetchBaseline() *webfilter.BaselineStore {
	c.webFetchBaselineOnce.Do(func() {
		c.WebFetchPolicyOwner().Lock()
		defer c.WebFetchPolicyOwner().Unlock()
		c.webFetchBaseline = webfilter.NewBaselineStore()
	})
	return c.webFetchBaseline
}

// ToolsConfig groups configuration for built-in tools registered with the LLM.
type ToolsConfig struct {
	WebFetch      WebFetchConfig      `yaml:"web_fetch,omitempty"`
	WebSearch     WebSearchConfig     `yaml:"web_search,omitempty"`
	Browser       BrowserConfig       `yaml:"browser,omitempty"`
	ToolCache     ToolCacheConfig     `yaml:"tool_cache,omitempty"`
	FileRead      FileReadConfig      `yaml:"file_read,omitempty"`
	FileList      FileListConfig      `yaml:"file_list,omitempty"`
	Transcription TranscriptionConfig `yaml:"transcription,omitempty"`
	SandboxRoot   string              `yaml:"sandbox_root,omitempty"`
	SandboxScope  string              `yaml:"sandbox_scope,omitempty"`
	Sandbox       SandboxConfig       `yaml:"sandbox,omitempty"`
}

// TranscriptionConfig controls inbound voice-message transcription. When
// enabled, audio attachments (Telegram voice notes, Discord audio clips) are
// sent to an OpenAI-compatible /v1/audio/transcriptions endpoint and the
// resulting transcript is fed into the agent as the user message - before the
// policy gates run, so a spoken request gets exactly the same age/approval
// gating as a typed one.
//
// The endpoint is typically a whisper.cpp server (started with --convert) or
// a LiteLLM gateway that fronts one. Operators point endpoint at their local
// service - it is never hardcoded.
type TranscriptionConfig struct {
	Enabled    bool   `yaml:"enabled"`
	Endpoint   string `yaml:"endpoint,omitempty"`        // e.g. "http://198.51.100.10:8092"; required when Enabled
	Model      string `yaml:"model,omitempty"`           // e.g. "whisper-1"; required when Enabled
	MaxBytes   int64  `yaml:"max_bytes,omitempty"`       // cap on downloaded audio file size; default 25 MB
	TimeoutSec int    `yaml:"timeout_seconds,omitempty"` // per-request timeout; default 30
}

// TranscriptionTimeoutDefault is the default transcription request timeout.
const TranscriptionTimeoutDefault = 30

// SandboxConfig controls the sandboxing of MCP servers.
type SandboxConfig struct {
	Enabled         *bool `yaml:"enabled"`          // nil = unset (defaults to true); explicit false honored
	AllowUnconfined bool  `yaml:"allow_unconfined"` // default false (fail-closed)
}

// IsEnabled reports whether the MCP sandbox is on. Unset (nil) defaults to true (secure-by-default).
func (s SandboxConfig) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// BrowserConfig controls the built-in browser_* tools (real browser nav via
// a remote Playwright server). Disabled by default; when enabled the LLM
// can navigate, click, fill, extract on real pages. Host gate reuses
// tools.web_fetch.url_allowlist.
type BrowserConfig struct {
	Enabled          bool     `yaml:"enabled"`
	Endpoint         string   `yaml:"endpoint,omitempty"`           // e.g. "ws://localhost:3000/"; required when Enabled
	AllowedRoles     []string `yaml:"allowed_roles,omitempty"`      // default ["parent"]
	IdleSec          int      `yaml:"idle_seconds,omitempty"`       // per-user session idle close; default 300
	SnapshotMaxChars int      `yaml:"snapshot_max_chars,omitempty"` // cap on browser_navigate/snapshot output; 0 = package default (5000)
	// StateDir optionally persists each user's browser storage state (cookies,
	// localStorage) to <state_dir>/<sanitized-user>.json so logins to
	// booking/shopping/reservation sites survive idle session close. Empty
	// (default) keeps the ephemeral per-session behavior. The directory is
	// created 0700 and state files are written 0600 — they contain session
	// cookies and must not be world-readable.
	StateDir string `yaml:"state_dir,omitempty"`
}

// WebSearchConfig controls the built-in web_search tool. Disabled by default;
// when enabled the LLM may query a search backend and receive structured
// title/url/snippet results.
//
// Provider selection (config, not code — the accepted web-retrieval plan
// makes Exa/Brave/Firecrawl later additions a config change):
//
//	Provider ""/ "searxng" (DEFAULT) — a SearXNG (or compatible) JSON
//	endpoint. The endpoint host is still gated by
//	tools.web_fetch.url_allowlist — add the search host (e.g.
//	"localhost") to that list to use this tool. Zero vendor, all on-LAN.
//
//	Provider "tavily" — the hosted Tavily API (one signup, free monthly
//	credits). The key comes from the FAMCLAW_WEB_SEARCH_API_KEY env var or
//	TavilyAPIKey in YAML (env wins — see resolveWebSearchAPIKey). Enabling
//	it sends the query text to Tavily; the endpoint host is a fixed vendor
//	constant and is NOT an entry for tools.web_fetch.url_allowlist (that
//	gate covers user-supplied web_fetch targets, a different surface).
type WebSearchConfig struct {
	Enabled bool `yaml:"enabled"`
	// Provider selects the search backend. Empty or "searxng" (default)
	// keeps the existing SearXNG behavior byte-for-byte; "tavily" switches
	// to the hosted Tavily API. Any other value is a configuration error.
	Provider string `yaml:"provider,omitempty"`
	// Endpoint is the SearXNG (or compatible) JSON endpoint; required when
	// Enabled and Provider is searxng. e.g. "http://localhost:8888".
	Endpoint string `yaml:"endpoint,omitempty"`
	// TavilyAPIKey is the Tavily API key for Provider "tavily" (option B).
	// Prefer the FAMCLAW_WEB_SEARCH_API_KEY env var; a YAML-set value logs
	// a warning (the key itself never is). Never put this in an example
	// config.
	TavilyAPIKey string   `yaml:"tavily_api_key,omitempty"`
	AllowedRoles []string `yaml:"allowed_roles,omitempty"`   // default ["parent"]
	MaxResults   int      `yaml:"max_results,omitempty"`     // default 8, hard-capped at 16
	TimeoutSec   int      `yaml:"timeout_seconds,omitempty"` // default 30
}

// WebSearchTimeoutDefault is the default web_search timeout in seconds.
// Raised from 10s to 30s because a self-hosted SearXNG fanning out to
// multiple upstreams routinely exceeds 10s, whereas 10s is tuned for a
// commercial search API.
const WebSearchTimeoutDefault = 30

// ToolCacheConfig controls the Phase 2 tool-result spillover cache. When
// disabled, the agent falls back to inline-everything (legacy v0.5.x
// behavior — vulnerable to context overflow on big tool results).
//
// Spillover threshold: a tool result is spilled to the cache (file +
// tool_result_cache row) rather than returned inline when its payload
// exceeds the head budget computed by agent.HeadBudgetForContext(nCtx).
// The budget is derived dynamically from MaxContextTokens — it is NOT a
// static size. With the default 131072-token context the threshold is
// ~8.5 KB (was ~213 KB under the old headShare=0.50, which never engaged
// because no real tool result was that large); results at or below it stay
// inline. This is why the cache can read as "enabled" in the log while
// tool_result_cache has 0 rows — the spillover path only engages for
// oversized results. The threshold is clamped to [512 B, 64 KB] so tiny
// and enormous contexts stay sane.
// See TestWebFetchSpilloverIntegration for a test that forces the threshold.
type ToolCacheConfig struct {
	Enabled       bool              `yaml:"enabled"`         // default true when config block present; auto-enabled in main.go
	PerUserCapMB  int64             `yaml:"per_user_cap_mb"` // default 100
	TotalCapMB    int64             `yaml:"total_cap_mb"`    // default 1024 (advisory; not enforced yet)
	CacheDir      string            `yaml:"cache_dir"`       // empty = toolcache.DefaultCacheDir()
	SweepInterval string            `yaml:"sweep_interval"`  // Go duration; default "15m"
	TTLByRole     map[string]string `yaml:"ttl"`             // role → duration ("24h", "6h", "1h", "30m")
}

// WebFetchConfig controls the built-in web_fetch tool. Disabled by default;
// when enabled the LLM may fetch URLs subject to the per-host allowlist,
// role gate, and OPA policy decision.
type WebFetchConfig struct {
	Enabled bool `yaml:"enabled"`
	// URLPolicy selects the host-gating mode for web_fetch (and, by reuse,
	// web_search and browser_navigate). "allowlist" (hard-security): only
	// hosts in url_allowlist may be fetched. "denylist" (kid-safe, the
	// recommended default): public http/https hosts are allowed by default and
	// only the hosts in url_denylist are blocked. When unset it resolves by
	// allowlist presence — see ResolvedURLPolicy (design §1.3): a non-empty
	// allowlist keeps the legacy allowlist gate verbatim (back-compat); an
	// empty/absent allowlist resolves to denylist, which is the fix for the
	// "everything is blocked from start" footgun.
	URLPolicy string `yaml:"url_policy,omitempty"`
	// URLAllowlist is the host gate for allowlist mode only. Empty list
	// denies all (the legacy SSRF guard, unchanged in allowlist mode).
	// Ignored when url_policy = "denylist".
	URLAllowlist []string `yaml:"url_allowlist,omitempty"`
	// URLDenylist holds the parent-maintained hosts blocked when
	// url_policy = "denylist". Same canonical host form as URLAllowlist
	// (case-insensitive exact-or-subdomain match, trailing dot trimmed).
	// Ignored in allowlist mode. Parent-managed via the denylist admin tools
	// (W3); also editable directly in config.yaml.
	URLDenylist  []string `yaml:"url_denylist,omitempty"`
	MaxBytes     int64    `yaml:"max_bytes,omitempty"` // 0 = 256KB default
	TimeoutSec   int      `yaml:"timeout_seconds,omitempty"`
	AllowedRoles []string `yaml:"allowed_roles,omitempty"` // default ["parent"]
	// BlockPrivateNetworks opts INTO rejecting private/loopback/RFC1918/
	// link-local addresses at the dialer. famclaw's product model is a
	// home-LAN self-hosted server that legitimately needs to reach other
	// home-LAN services (SearXNG, Playwright, llama-server, etc.), so
	// the default is FALSE (allow private). Set to true for multi-tenant
	// or hostile-LAN deployments where the bot must not reach internal
	// addresses even when they appear in url_allowlist.
	BlockPrivateNetworks bool `yaml:"block_private_networks,omitempty"`
	// FallbackToBrowser enables using the browser pool as a fallback for JS-heavy
	// sites when the plain fetch returns insufficient text.
	//
	// This flag REQUIRES BOTH — enabling it alone does NOTHING:
	//  1. tools.browser.enabled=true (the config validator enforces this)
	//  2. A reachable Playwright browser endpoint at tools.browser.endpoint at
	//     runtime. If the browser pool is nil or the endpoint is unreachable, the
	//     fallback SILENTLY NEVER FIRES: web_fetch returns the plain fetch text
	//     with no visible error, only a log line. Configure the browser pool
	//     before enabling this flag, or the fallback is dead weight.
	FallbackToBrowser bool `yaml:"fallback_to_browser,omitempty"`
	// FallbackMinTextLength is the minimum plain-fetch text length (chars) to treat
	// as sufficient; below it, and with FallbackToBrowser, the browser fallback runs.
	// Zero means use the default of 10.
	FallbackMinTextLength int `yaml:"fallback_min_text_length,omitempty"`
}

// ResolvedURLPolicy returns the effective host-gating mode: "allowlist" or
// "denylist". An explicitly set url_policy wins (the value is validated
// against {allowlist, denylist} by Validate before this is called). When
// url_policy is unset the mode is derived from the allowlist (design §1.3):
// a non-empty url_allowlist keeps the legacy allowlist gate verbatim
// (back-compat — existing deployments behave byte-for-byte as today), while
// an empty/absent allowlist resolves to denylist so a zero-config
// web_fetch enables the kid-safe default instead of denying everything.
func (c WebFetchConfig) ResolvedURLPolicy() string {
	switch strings.ToLower(strings.TrimSpace(c.URLPolicy)) {
	case "allowlist":
		return "allowlist"
	case "denylist":
		return "denylist"
	}
	for _, h := range c.URLAllowlist {
		if strings.TrimSpace(h) != "" {
			return "allowlist"
		}
	}
	return "denylist"
}

// InferenceConfig controls local LLM inference via llama-server sidecar.
type InferenceConfig struct {
	Backend   string   `yaml:"backend"`    // "llama-server" | "ollama" | "external" (default: "external")
	Binary    string   `yaml:"binary"`     // path to llama-server binary
	ModelPath string   `yaml:"model_path"` // path to GGUF model file
	Port      int      `yaml:"port"`       // sidecar port (default: 8081)
	GPULayers int      `yaml:"gpu_layers"` // layers to offload to GPU
	ExtraArgs []string `yaml:"extra_args"` // e.g. ["--cache-type-k", "q4_0"] for TurboQuant
}

type GatewaysConfig struct {
	Telegram TelegramConfig   `yaml:"telegram"`
	Discord  DiscordGWConfig  `yaml:"discord"`
	WhatsApp WhatsAppGWConfig `yaml:"whatsapp"`
	// MessageDebounceMS is the inbound coalescing window: rapid
	// consecutive plain-text messages from the same user in the same
	// channel are joined with a newline into a single agent turn
	// (issue #535). Unset (nil) defaults to DefaultMessageDebounceMS;
	// explicit 0 disables coalescing. Messages with attachments or
	// leading "/" commands are never coalesced.
	MessageDebounceMS *int `yaml:"message_debounce_ms,omitempty"`
	// GroupRequireMention gates group-chat replies: when true (default),
	// the bot only answers a group message that @mentions it or replies
	// to one of its messages. Non-triggering group messages are still
	// captured into the group's shared conversation history (with speaker
	// attribution) so a mention-triggered turn can see what was discussed,
	// but they never produce an LLM reply. Set false to answer every group
	// message (legacy behavior).
	GroupRequireMention *bool `yaml:"group_require_mention,omitempty"`
}

// DefaultGroupRequireMention is the group gating applied when
// gateways.group_require_mention is unset: mention/reply-to-bot only.
const DefaultGroupRequireMention = true

// RequireMentionInGroups reports whether group replies require an
// @mention or a reply to the bot. Unset uses DefaultGroupRequireMention.
func (g GatewaysConfig) RequireMentionInGroups() bool {
	if g.GroupRequireMention == nil {
		return DefaultGroupRequireMention
	}
	return *g.GroupRequireMention
}

// DefaultMessageDebounceMS is the coalescing window applied when
// gateways.message_debounce_ms is unset.
const DefaultMessageDebounceMS = 2000

// MessageDebounce returns the configured inbound coalescing window.
// Unset uses DefaultMessageDebounceMS; <= 0 disables coalescing.
func (g GatewaysConfig) MessageDebounce() time.Duration {
	if g.MessageDebounceMS == nil {
		return DefaultMessageDebounceMS * time.Millisecond
	}
	if *g.MessageDebounceMS <= 0 {
		return 0
	}
	return time.Duration(*g.MessageDebounceMS) * time.Millisecond
}

type TelegramConfig struct {
	Enabled bool   `yaml:"enabled"`
	Token   string `yaml:"token"`
}

type DiscordGWConfig struct {
	Enabled bool   `yaml:"enabled"`
	Token   string `yaml:"token"`
}

type WhatsAppGWConfig struct {
	Enabled bool `yaml:"enabled"`
	// StorePath is the SQLite file holding the paired-device session
	// credentials. Empty defaults to whatsapp.db next to the main database.
	StorePath string `yaml:"store_path"`
	// TriggerName is an optional plain-text trigger (e.g. "famclaw"): a
	// group message that contains it (case-insensitive) counts as a
	// mention even without an @mention, and the name is stripped from the
	// prompt text. Empty (default) disables name triggering — only
	// @mentions and replies to the bot activate the bot in groups.
	TriggerName string `yaml:"trigger_name"`
}

type ServerConfig struct {
	Host   string `yaml:"host"`
	Port   int    `yaml:"port"`
	Secret string `yaml:"secret"`
	// WSOriginPolicy controls the WebSocket origin gate for /api/chat:
	//   - "same-origin" (default): a present Origin header must equal the
	//     server's own scheme://Host; a missing Origin is allowed (non-browser
	//     clients — curl, scripts, native apps — cannot send one, and the
	//     SameSite=Strict session cookie remains the cross-site gate).
	//   - "strict": everything above PLUS missing-Origin is rejected, so
	//     only a same-origin browser handshake can open the chat socket.
	WSOriginPolicy string `yaml:"ws_origin_policy,omitempty"`
	// Deprecated: mDNS was removed in v0.5.x (issue #110) because it
	// didn't resolve reliably on Windows or many home routers. The field
	// is retained so existing config.yaml files continue to load, and
	// is still used by BaseURL() to construct notification links —
	// users should change this to their device's IP or DNS hostname so
	// approval-notification URLs work for recipients off the LAN.
	MDNSName string `yaml:"mdns_name,omitempty"`
}

func (s ServerConfig) Addr() string {
	return fmt.Sprintf("%s:%d", s.Host, s.Port)
}

func (s ServerConfig) BaseURL() string {
	host := s.MDNSName + ".local"
	if s.Port != 80 {
		return fmt.Sprintf("http://%s:%d", host, s.Port)
	}
	return "http://" + host
}

// LLMProfile is a named LLM endpoint configuration.
type LLMProfile struct {
	// Label is a display-only name shown in the web UI; it is never used
	// for routing, so it must stay accurate to the profile's endpoint.
	Label   string `yaml:"label"`
	BaseURL string `yaml:"base_url"`
	Model   string `yaml:"model"`
	APIKey  string `yaml:"api_key,omitempty"`
}

type LLMConfig struct {
	// Legacy single-endpoint fields (backward compatible)
	Provider string `yaml:"provider"`
	BaseURL  string `yaml:"base_url"`
	Model    string `yaml:"model"`
	APIKey   string `yaml:"api_key,omitempty"`
	// Named profiles (takes precedence when set)
	Default  string                `yaml:"default,omitempty"`
	Profiles map[string]LLMProfile `yaml:"profiles,omitempty"`
	// VisionProfile names an LLM profile to use when an inbound message
	// carries image attachments. A text-only message always uses the
	// normal per-user endpoint (via LLMEndpointFor). When set, messages
	// with attachments are routed to this profile so a vision-capable
	// model reads the image. When empty, the per-user endpoint is used
	// for both (handy when the main model is itself vision-capable).
	VisionProfile string `yaml:"vision_profile,omitempty"`
	// SubagentProfile names an LLM profile to use when a spawn_agent call
	// omits its explicit profile argument (via SubagentEndpointFor). When
	// set, subagents route to this profile (e.g. a large or cloud model
	// for deep research) instead of the per-user/default endpoint. When
	// empty, subagents use the normal default endpoint unless the caller
	// passes an explicit profile. An explicit profile argument on the
	// spawn_agent call always wins over this setting.
	SubagentProfile string `yaml:"subagent_profile,omitempty"`
	// Common settings
	SystemPrompt      string  `yaml:"system_prompt"`
	MaxContextTokens  int     `yaml:"max_context_tokens"`
	MaxResponseTokens int     `yaml:"max_response_tokens"`
	Temperature       float64 `yaml:"temperature"`
	// TimeoutSeconds is the per-call LLM timeout in seconds. Each Chat,
	// ChatMessage, and ChatWithTools call gets its own context deadline.
	// Defaults to 300 (5 minutes). Operators on slow hardware or with
	// large models may raise this; fast hardware may lower it.
	TimeoutSeconds int `yaml:"timeout_seconds,omitempty"`
	// Reasoning controls reasoning-field handling when the LLM endpoint
	// is a LiteLLM (or OpenAI-compatible) gateway.
	Reasoning ReasoningConfig `yaml:"reasoning,omitempty"`
}

// ReasoningConfig controls how famclaw treats the non-standard
// reasoning / reasoning_content response fields.
//
// When the endpoint is a LiteLLM gateway, famclaw auto-detects each
// model's litellm_params.merge_reasoning_content_in_choices setting by
// querying the gateway's model metadata at startup. A model flagged true
// ships its FINAL ANSWER in the reasoning field (gemma-4-26b, deepseek-r1
// style) and is hoisted unconditionally; everything else goes through the
// built-in chain-of-thought heuristic.
type ReasoningConfig struct {
	// EnableAutoDetect turns gateway auto-detection on. Defaults to true;
	// set to false to always rely on the built-in heuristic and to keep
	// famclaw from issuing the startup /v1/model/info probe.
	EnableAutoDetect *bool `yaml:"enable_auto_detect,omitempty"`

	// LiteLLMURL overrides which gateway is queried for model metadata.
	// Defaults to the LLM endpoint base URL (llm.base_url or the default
	// profile) — that endpoint IS the gateway. Set when the models famclaw
	// chats with are listed on a different gateway.
	LiteLLMURL string `yaml:"litellm_url,omitempty"`

	// LiteLLMAPIKey is an optional bearer key for the detection endpoint.
	// Defaults to the LLM endpoint's API key.
	LiteLLMAPIKey string `yaml:"litellm_api_key,omitempty"`

	// PerModelOverride holds explicit per-model
	// merge_reasoning_content_in_choices settings (model name → merge).
	// These win over whatever the gateway reports — use them to pin a
	// model's behaviour without touching the gateway config.
	PerModelOverride map[string]bool `yaml:"per_model_override,omitempty"`
}

// AutoDetectEnabled reports whether reasoning auto-detection is on after
// defaults are applied (nil → enabled).
func (c ReasoningConfig) AutoDetectEnabled() bool {
	return c.EnableAutoDetect == nil || *c.EnableAutoDetect
}

type UserConfig struct {
	Name        string `yaml:"name"`
	DisplayName string `yaml:"display_name"`
	Role        string `yaml:"role"`      // parent | child
	AgeGroup    string `yaml:"age_group"` // under_8 | age_8_12 | age_13_17
	PIN         string `yaml:"pin"`
	Color       string `yaml:"color"`
	Model       string `yaml:"model"`                 // optional per-user model override (legacy)
	LLMProfile  string `yaml:"llm_profile,omitempty"` // named LLM profile override
}

// SpeakerName returns the attribution stored alongside a user-role message
// in a shared group conversation: the display name (falling back to Name).
// History rendering prefixes it ("Alice: ...") so the model can attribute
// speakers. Returns "" for DMs (isGroup=false) and nil receivers.
func (u *UserConfig) SpeakerName(isGroup bool) string {
	if !isGroup || u == nil {
		return ""
	}
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Name
}

// PoliciesConfig overrides the embedded OPA policies. Leave both
// fields empty (the default) to use the built-in policies compiled
// into the binary. Set Dir/DataDir to a filesystem path to load
// custom policies from disk.
type PoliciesConfig struct {
	Dir          string `yaml:"dir"`
	DataDir      string `yaml:"data_dir"`
	ExpectedHash string `yaml:"expected_hash,omitempty"` // SHA-256 hex digest for integrity verification
}

type ApprovalConfig struct {
	ExpiryHours int `yaml:"expiry_hours"`
}

type SkillsConfig struct {
	Dir            string                       `yaml:"dir"`
	AutoSecCheck   bool                         `yaml:"auto_seccheck"`
	BlockOnFail    bool                         `yaml:"block_on_fail"`
	OpenClawCompat bool                         `yaml:"openclaw_compat"`
	MCPServers     map[string]MCPServerConfig   `yaml:"mcp_servers,omitempty"`
	Credentials    map[string]map[string]string `yaml:"credentials,omitempty"` // per-skill env vars
	RoleEnablement map[string][]string          `yaml:"role_enablement,omitempty"`
}

type StorageConfig struct {
	DBPath string `yaml:"db_path"`
}

type SecCheckConfig struct {
	// Master switch — when false, no scanning anywhere.
	Enabled bool `yaml:"enabled"`

	// Install-time scanning
	AutoSecCheck bool   `yaml:"auto_seccheck"` // scan on `famclaw skill install`
	BlockOnFail  bool   `yaml:"block_on_fail"` // refuse install on FAIL verdict
	Paranoia     string `yaml:"paranoia"`      // minimal | family | strict | paranoid

	// Runtime scanning (async quarantine pattern)
	RuntimeScan        bool   `yaml:"runtime_scan"`         // enable async background scans
	RescanInterval     string `yaml:"rescan_interval"`      // e.g. "168h" for weekly
	AsyncScanTimeout   string `yaml:"async_scan_timeout"`   // per-scan timeout, e.g. "60s"
	QuarantineOnFail   bool   `yaml:"quarantine_on_fail"`   // block tools after FAIL
	NotifyOnQuarantine bool   `yaml:"notify_on_quarantine"` // send parent notification
	// ScannerVersion pins the honeybadger binary that EnsureScanner fetches when
	// the binary is missing. Empty defaults to honeybadger.HoneyBadgerVersion.
	ScannerVersion string `yaml:"scanner_version"`
}

// MCPServerConfig defines a single MCP tool server's transport and connection details.
type MCPServerConfig struct {
	Transport string            `yaml:"transport"`          // stdio | http | sse
	Command   string            `yaml:"command,omitempty"`  // stdio only
	Args      []string          `yaml:"args,omitempty"`     // stdio only
	Env       map[string]string `yaml:"env,omitempty"`      // additional stdio child environment; names are security-filtered
	URL       string            `yaml:"url,omitempty"`      // http/sse only
	Headers   map[string]string `yaml:"headers,omitempty"`  // http/sse only
	Disabled  bool              `yaml:"disabled,omitempty"` // false = enabled (default)
}

// ValidateMCPServer checks that an MCP server config has the required fields for its transport.
func ValidateMCPServer(name string, cfg MCPServerConfig) error {
	envKeys := make([]string, 0, len(cfg.Env))
	for key := range cfg.Env {
		envKeys = append(envKeys, key)
	}
	sort.Strings(envKeys)
	for _, key := range envKeys {
		if strings.TrimSpace(key) == "" || strings.Contains(key, "=") || strings.HasPrefix(key, "-") {
			return fmt.Errorf("MCP server %q: invalid env key %q", name, key)
		}
		if IsBlockedMCPEnvKey(key) {
			return fmt.Errorf("MCP server %q: env key %q is blocked for security reasons", name, key)
		}
	}
	transport := cfg.Transport
	if transport == "" {
		if cfg.Command != "" {
			transport = "stdio"
		} else if cfg.URL != "" {
			transport = "http"
		} else {
			return fmt.Errorf("MCP server %q: transport, command, or url required", name)
		}
	}
	switch transport {
	case "stdio":
		if cfg.Command == "" {
			return fmt.Errorf("MCP server %q: stdio transport requires command", name)
		}
		if err := validateStdioCommand(name, cfg); err != nil {
			return err
		}
	case "http", "sse":
		if cfg.URL == "" {
			return fmt.Errorf("MCP server %q: %s transport requires url", name, transport)
		}
	default:
		return fmt.Errorf("MCP server %q: unknown transport %q (use stdio, http, or sse)", name, transport)
	}
	return nil
}

// validateStdioCommand enforces stdio-specific constraints that prevent
// runtime PATH drift (the Dec-2026 calendar incident).
func validateStdioCommand(name string, cfg MCPServerConfig) error {
	base := filepath.Base(cfg.Command)
	if (base == "npx" || base == "node") && len(cfg.Args) == 0 {
		return fmt.Errorf("MCP server %q: bare %q without args is not a valid MCP server invocation; specify a package or entry point in args", name, base)
	}
	if !filepath.IsAbs(cfg.Command) {
		if _, ok := cfg.Env["PATH"]; !ok {
			return fmt.Errorf("MCP server %q: command %q is not an absolute path and PATH is not in the declared env; the command may not resolve in restricted environments (e.g. launchd). Use an absolute path or declare PATH in env", name, cfg.Command)
		}
	}
	return nil
}

// platformSecretEnvKeys are the exact names of FamClaw/platform host secrets.
// They must NEVER be forwarded to any MCP subprocess — not via inherited
// environment, not via a server's declared env, and not even when they are
// explicitly (mis)configured under skills.credentials.<server>.
var platformSecretEnvKeys = map[string]struct{}{
	"FAMCLAW_LLM_API_KEY": {}, "FAMCLAW_HMAC_SECRET": {},
	"FAMCLAW_PARENT_PIN": {}, "FAMCLAW_SMTP_PASSWORD": {},
	"FAMCLAW_TWILIO_TOKEN": {}, "FAMCLAW_VAULT_SALT": {},
	"FAMCLAW_TOKEN": {},
	"DISCORD_TOKEN": {}, "DISCORD_BOT_TOKEN": {},
	"TELEGRAM_TOKEN": {}, "TELEGRAM_BOT_TOKEN": {},
	"WHATSAPP_TOKEN": {}, "WHATSAPP_BOT_TOKEN": {},
	"HMAC_SECRET": {}, "LLM_API_KEY": {}, "OPENAI_API_KEY": {},
	"ANTHROPIC_API_KEY": {}, "GEMINI_API_KEY": {},
	"SENDGRID_API_KEY": {}, "SMTP_PASSWORD": {},
	"TWILIO_TOKEN": {}, "TWILIO_AUTH_TOKEN": {}, "VAULT_SALT": {},
	"WEB_SEARCH_API_KEY": {}, "BRAVE_API_KEY": {},
	"GITHUB_TOKEN": {}, "GH_TOKEN": {},
}

// IsPlatformSecretEnvKey reports whether name is a FamClaw/platform secret
// that must never be forwarded to an MCP subprocess, even when it is
// explicitly configured as a per-skill credential. Matching is
// case-insensitive. Per-skill service tokens owned by an external service
// (e.g. TRELLO_TOKEN, NOTION_TOKEN) are NOT platform secrets: when an
// operator configures them under skills.credentials.<server>, they are that
// skill's own credential and pass through to its subprocess.
//
// Blocked-by-construction rules (fail closed):
//   - the exact names in platformSecretEnvKeys above;
//   - any FAMCLAW_* name (the namespace is reserved for platform secrets, so
//     a newly added platform secret is blocked before anyone edits the map);
//   - any *_BOT_TOKEN name.
//
// Intentionally allowed: every other name. Names not matching the rules above
// are treated as the skill's OWN third-party credentials when an operator
// lists them under skills.credentials.<server> (e.g. TRELLO_API_KEY,
// AZURE_OPENAI_API_KEY, OPENROUTER_API_KEY, SESSION_SECRET) and pass through
// to that skill's subprocess. This is deliberate: blanket suffix rules
// (_API_KEY/_SECRET/_PASSWORD/_SALT) would strip legitimate per-skill keys —
// the same failure class as the 2026-12-10 TRELLO_TOKEN incident this
// two-tier policy fixes. Governance: when FamClaw adopts a new host secret,
// add its exact name to platformSecretEnvKeys or name it under FAMCLAW_*
// (blocked automatically); never rely on suffix matching at this gate. The
// strict inherited-env predicate IsBlockedMCPEnvKey remains broader.
func IsPlatformSecretEnvKey(name string) bool {
	upper := strings.ToUpper(name)
	if _, ok := platformSecretEnvKeys[upper]; ok {
		return true
	}
	// The FAMCLAW_ namespace is reserved for platform secrets: any key with
	// this prefix fails closed, so a newly added platform secret never
	// silently reaches an MCP child before it is listed in the map above.
	if strings.HasPrefix(upper, "FAMCLAW_") {
		return true
	}
	// Any *_BOT_TOKEN name is a platform secret by construction, even if it
	// is not in the exact-match map above.
	return strings.HasSuffix(upper, "_BOT_TOKEN")
}

// IsBlockedMCPEnvKey reports whether name is sensitive and must not be
// forwarded to an MCP server via inheritance or server-declared env. It is
// strictly broader than IsPlatformSecretEnvKey: every *_TOKEN key is blocked
// here so host environment secrets can never leak into an MCP child.
// Explicit per-skill credentials use IsPlatformSecretEnvKey instead.
// Matching is case-insensitive.
func IsBlockedMCPEnvKey(name string) bool {
	upper := strings.ToUpper(name)
	if _, ok := platformSecretEnvKeys[upper]; ok {
		return true
	}
	// Reserved platform namespace, same fail-closed rule as
	// IsPlatformSecretEnvKey; keeps this predicate strictly broader.
	if strings.HasPrefix(upper, "FAMCLAW_") {
		return true
	}
	return strings.HasSuffix(upper, "_BOT_TOKEN") || strings.HasSuffix(upper, "_TOKEN")
}

// Load reads and parses the config file, expanding environment variables.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config %q: %w", path, err)
	}
	expanded := os.ExpandEnv(string(raw))

	var cfg Config
	if err := yaml.Unmarshal([]byte(expanded), &cfg); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	resolveLLMAPIKey(&cfg)
	resolveWebSearchAPIKey(&cfg)
	applyDefaults(&cfg)
	// os.ExpandEnv above handles $VAR/${VAR} but not a leading shell-style
	// home reference. A deployed home typically writes skills.dir as
	// `~/.famclaw/skills`; without expansion the registry would read a
	// relative `~/...` path that does not exist and the installed-skill
	// inventory would silently come back empty. Resolve it here so the
	// inventory actually loads (FAC-42).
	cfg.Skills.Dir = expandHomePrefix(cfg.Skills.Dir)
	return &cfg, nil
}

// expandHomePrefix resolves a leading shell-style home reference in p to the
// user's home directory: a bare "~" becomes the home dir, and a string of the
// form "~/..." becomes home joined with the rest. Only a *leading* reference
// is touched — a tilde appearing later in the path, or a "~user" alias, is
// left as-is. When the home directory cannot be determined, p is returned
// unchanged so the call never re-roots the inventory to an empty or wrong
// prefix.
func expandHomePrefix(p string) string {
	if p == "" {
		return p
	}
	switch {
	case p == "~":
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return p
		}
		return home
	case strings.HasPrefix(p, "~/"):
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return p
		}
		return filepath.Join(home, p[2:])
	default:
		return p
	}
}

// resolveLLMAPIKey applies the env-var-over-YAML precedence for the LLM API key.
// Precedence (highest wins):
//
//  1. FAMCLAW_LLM_API_KEY environment variable
//  2. YAML llm.api_key field
//
// If the env var is set it overrides the YAML value silently.
// If only YAML is set (and non-empty) a warning is logged — the key is
// never logged itself.  When both are empty the config field is left
// untouched (existing behaviour — caller validates at startup).
func resolveLLMAPIKey(c *Config) {
	if envKey := os.Getenv("FAMCLAW_LLM_API_KEY"); envKey != "" {
		c.LLM.APIKey = envKey
		return
	}
	if c.LLM.APIKey != "" {
		log.Printf("[config] llm.api_key: loaded from plaintext YAML config — prefer FAMCLAW_LLM_API_KEY environment variable")
	}
}

// resolveWebSearchAPIKey applies the env-var-over-YAML precedence for the
// web_search provider API key, mirroring resolveLLMAPIKey. Precedence
// (highest wins):
//
//  1. FAMCLAW_WEB_SEARCH_API_KEY environment variable
//  2. YAML tools.web_search.tavily_api_key field
//
// If the env var is set it overrides the YAML value silently. If only YAML
// is set (and non-empty) a warning is logged — the key is never logged
// itself. When both are empty the field is left untouched; validation
// (Validate) rejects a hosted provider without a key at startup.
func resolveWebSearchAPIKey(c *Config) {
	if envKey := os.Getenv("FAMCLAW_WEB_SEARCH_API_KEY"); envKey != "" {
		c.Tools.WebSearch.TavilyAPIKey = envKey
		return
	}
	if c.Tools.WebSearch.TavilyAPIKey != "" {
		log.Printf("[config] tools.web_search.tavily_api_key: loaded from plaintext YAML config — prefer FAMCLAW_WEB_SEARCH_API_KEY environment variable")
	}
}

func applyDefaults(c *Config) {
	if c.Server.Host == "" {
		c.Server.Host = "0.0.0.0"
	}
	if c.Server.Port == 0 {
		c.Server.Port = 8080
	}
	// WebSocket origin gate defaults to same-origin: a present Origin header
	// must equal the server's own origin, while a missing Origin (non-browser
	// clients) is allowed. "strict" is the opt-in for browser-only handshakes.
	if c.Server.WSOriginPolicy == "" {
		c.Server.WSOriginPolicy = "same-origin"
	}
	if c.Server.MDNSName == "" {
		c.Server.MDNSName = "famclaw"
	}
	// No defaults for LLM BaseURL/Model — empty triggers the first-boot wizard.
	// User configures via web UI or config.yaml.
	if c.LLM.MaxContextTokens == 0 {
		c.LLM.MaxContextTokens = 4096
	}
	if c.LLM.MaxResponseTokens == 0 {
		c.LLM.MaxResponseTokens = 512
	}
	if c.LLM.Temperature == 0 {
		c.LLM.Temperature = 0.7
	}
	if c.LLM.TimeoutSeconds == 0 {
		c.LLM.TimeoutSeconds = 300
	}
	if c.LLM.Reasoning.EnableAutoDetect == nil {
		enabled := true
		c.LLM.Reasoning.EnableAutoDetect = &enabled
	}
	if c.Approval.ExpiryHours == 0 {
		c.Approval.ExpiryHours = 24
	}
	if c.Skills.Dir == "" {
		c.Skills.Dir = "./skills"
	}
	if c.Storage.DBPath == "" {
		c.Storage.DBPath = "./data/famclaw.db"
	}
	// SecCheck master switch is EXPLICIT only. We deliberately do NOT auto-enable
	// it from auto_seccheck/runtime_scan: a config that reads as "armed" while
	// the honeybadger binary is absent is the exact false promise that ships a
	// family assistant with an unenforced gate. An operator must set
	// seccheck.enabled: true, which then makes famclaw ensure the scanner is
	// actually present (and refuse to install unscanned skills if it cannot).
	if c.SecCheck.ScannerVersion == "" {
		c.SecCheck.ScannerVersion = honeybadger.HoneyBadgerVersion
	}
	if c.SecCheck.Paranoia == "" {
		c.SecCheck.Paranoia = "family"
	}
	if c.SecCheck.RescanInterval == "" {
		c.SecCheck.RescanInterval = "168h"
	}
	if c.SecCheck.AsyncScanTimeout == "" {
		c.SecCheck.AsyncScanTimeout = "60s"
	}
	// web_fetch defaults — only meaningful when Enabled, but applied
	// unconditionally so the values are usable if a runtime toggle ever exists.
	if c.Tools.WebFetch.MaxBytes == 0 {
		c.Tools.WebFetch.MaxBytes = 256 * 1024
	}
	// Transcription defaults — applied unconditionally so a runtime toggle
	// can flip Enabled without a restart; the endpoint/model are required when on.
	if c.Tools.Transcription.MaxBytes == 0 {
		c.Tools.Transcription.MaxBytes = 25 * 1024 * 1024
	}
	if c.Tools.Transcription.TimeoutSec == 0 {
		c.Tools.Transcription.TimeoutSec = TranscriptionTimeoutDefault
	}
	if c.Tools.WebFetch.FallbackMinTextLength == 0 {
		c.Tools.WebFetch.FallbackMinTextLength = 10
	}
	if c.Tools.WebFetch.TimeoutSec == 0 {
		c.Tools.WebFetch.TimeoutSec = 15
	}
	if len(c.Tools.WebFetch.AllowedRoles) == 0 {
		c.Tools.WebFetch.AllowedRoles = []string{"parent"}
	}
	// web_search defaults
	if c.Tools.WebSearch.MaxResults == 0 {
		c.Tools.WebSearch.MaxResults = 8
	}
	if c.Tools.WebSearch.TimeoutSec == 0 {
		c.Tools.WebSearch.TimeoutSec = WebSearchTimeoutDefault
	}
	if len(c.Tools.WebSearch.AllowedRoles) == 0 {
		c.Tools.WebSearch.AllowedRoles = []string{"parent"}
	}
	// sandbox defaults
	// INTENTIONAL DESIGN — secure-by-default. A fresh deployment
	// enables the landlock+seccomp sandbox launcher for every stdio
	// MCP server; operators who genuinely want unconfined subprocesses
	// must set tools.sandbox.enabled=false explicitly. The startup
	// checks elsewhere in the codebase assume this default is on
	// and produce a fail-closed error if it is enabled but the
	// kernel cannot support it.
	if c.Tools.Sandbox.Enabled == nil { // unset -> secure-by-default on
		d := true
		c.Tools.Sandbox.Enabled = &d
	}
	// default sandbox root when not configured
	if c.Tools.SandboxRoot == "" {
		c.Tools.SandboxRoot = "./data/sandbox"
	}
	// browser defaults
	if c.Tools.Browser.IdleSec == 0 {
		c.Tools.Browser.IdleSec = 300
	}
	if len(c.Tools.Browser.AllowedRoles) == 0 {
		c.Tools.Browser.AllowedRoles = []string{"parent"}
	}
	// Enable browser by default to align with the expectation that a family
	// assistant should be able to browse websites
	if !c.Tools.Browser.Enabled && strings.TrimSpace(c.Tools.Browser.Endpoint) != "" {
		c.Tools.Browser.Enabled = true
	}
}

// IsWildcardHost reports whether the effective server host binds all
// interfaces (i.e. the web UI is reachable beyond the local machine). Shared
// by validateServer (the P0 wildcard gate) and the boot-time secret decision
// in cmd/famclaw — one definition, one rule.
func IsWildcardHost(host string) bool {
	return host == "0.0.0.0" || host == "::" || host == "*"
}

// validateServer checks the server bind and the WebSocket origin policy.
// It operates on the *effective* config (post applyDefaults), so the host is
// already "0.0.0.0" when the operator left it empty.
//
// Bind rules:
//   - A wildcard bind (0.0.0.0, ::, *) exposes the web UI to every
//     interface — acceptable only when a real HMAC secret is configured
//     (the secret signs /decide approval tokens and is required for a
//     LAN-facing install to be safe). Boot fails with an actionable message
//     rather than letting the operator discover the exposure at runtime.
//   - Any other host must be a valid IP address; a value ListenAndServe
//     would reject fails boot with a message naming the key.
//   - Loopback (127.0.0.1, ::1) has no extra requirement.
func validateServer(srv ServerConfig) error {
	switch srv.WSOriginPolicy {
	case "", "same-origin", "strict":
	default:
		return fmt.Errorf(
			"server.ws_origin_policy must be \"same-origin\" or \"strict\" (got %q)",
			srv.WSOriginPolicy,
		)
	}
	host := srv.Host
	wildcard := IsWildcardHost(host)
	if !wildcard {
		if ip := net.ParseIP(host); ip == nil {
			return fmt.Errorf("server.host %q is not a valid IP address (e.g. \"127.0.0.1\" for loopback-only)", host)
		}
	}
	if wildcard && len(srv.Secret) < 32 {
		return fmt.Errorf(
			"server.host %q binds to all interfaces (LAN/remote access) but server.secret is not set (need 32+ chars).\n"+
				"Generate one: openssl rand -hex 32\n"+
				"Then set: FAMCLAW_SECRET=<value>\n"+
				"Or restrict the bind: server.host: 127.0.0.1",
			host,
		)
	}
	return nil
}

// DescribeBind renders the single boot log line describing the effective
// bind. Kept as a pure function (no *Server, no logging) so the "loud
// default" wording is table-tested without spinning up main.
func DescribeBind(host string) string {
	switch host {
	case "0.0.0.0", "::", "*":
		return "listening on all interfaces — LAN/remote access enabled; auth is session-gated (see docs/SECURITY_MODEL.md)"
	case "127.0.0.1", "::1":
		return "listening on loopback only"
	default:
		return "listening on " + host + " (bound to a specific interface)"
	}
}

// Validate checks that critical config values are set and safe.
// Called at startup — fails fast with plain-language errors.
func (c *Config) Validate() error {
	if len(c.Server.Secret) > 0 && len(c.Server.Secret) < 32 {
		return fmt.Errorf(
			"server secret is too short (%d chars, need 32+).\n"+
				"Generate one: openssl rand -hex 32\n"+
				"Then set: FAMCLAW_SECRET=<value>",
			len(c.Server.Secret),
		)
	}
	if err := validateServer(c.Server); err != nil {
		return err
	}
	for _, u := range c.Users {
		if u.Role == "parent" && u.PIN != "" && len(u.PIN) < 4 {
			return fmt.Errorf(
				"parent PIN for %q is too short (%d chars, need 4+).\n"+
					"Set a longer PIN in config or via PARENT_PIN env var.",
				u.Name, len(u.PIN),
			)
		}
	}
	if c.LLM.TimeoutSeconds <= 0 {
		return fmt.Errorf("llm.timeout_seconds must be > 0 (got %d)", c.LLM.TimeoutSeconds)
	}
	for name, mcpCfg := range c.Skills.MCPServers {
		if mcpCfg.Disabled {
			continue
		}
		if err := ValidateMCPServer(name, mcpCfg); err != nil {
			return err
		}
	}
	if c.Tools.WebFetch.Enabled {
		if c.Tools.WebFetch.MaxBytes <= 0 {
			return fmt.Errorf("tools.web_fetch.max_bytes must be > 0 (got %d)", c.Tools.WebFetch.MaxBytes)
		}
		if c.Tools.WebFetch.TimeoutSec <= 0 {
			return fmt.Errorf("tools.web_fetch.timeout_seconds must be > 0 (got %d)", c.Tools.WebFetch.TimeoutSec)
		}
		hasHost := false
		for _, host := range c.Tools.WebFetch.URLAllowlist {
			if strings.TrimSpace(host) != "" {
				hasHost = true
				break
			}
		}
		// url_policy, when explicitly set, must be a known mode.
		if p := strings.ToLower(strings.TrimSpace(c.Tools.WebFetch.URLPolicy)); p != "" && p != "allowlist" && p != "denylist" {
			return fmt.Errorf("tools.web_fetch.url_policy must be \"allowlist\" or \"denylist\" (got %q)", c.Tools.WebFetch.URLPolicy)
		}
		// The non-empty-allowlist requirement applies to the EFFECTIVE mode:
		// in allowlist mode an empty list denies all fetches (SSRF guard,
		// unchanged legacy behavior); in denylist mode an empty allowlist is
		// the normal zero-config default (public hosts allowed, only
		// url_denylist hosts blocked).
		if c.Tools.WebFetch.ResolvedURLPolicy() == "allowlist" && !hasHost {
			return fmt.Errorf("tools.web_fetch.url_allowlist must list at least one non-empty host when url_policy resolves to allowlist (empty list denies all fetches as an SSRF guard); set url_policy: denylist to use the kid-safe default instead")
		}
	}
	if c.Tools.WebSearch.Enabled {
		provider := strings.ToLower(strings.TrimSpace(c.Tools.WebSearch.Provider))
		switch provider {
		case "", "searxng":
			// Default path: behavior is byte-identical to before the
			// provider boundary existed — endpoint required, host gated
			// by the web_fetch url_allowlist.
			if strings.TrimSpace(c.Tools.WebSearch.Endpoint) == "" {
				return fmt.Errorf("tools.web_search.endpoint must be set when enabled (e.g. http://localhost:8888)")
			}
			if !c.Tools.WebFetch.Enabled {
				return fmt.Errorf("tools.web_search requires tools.web_fetch.enabled=true (it reuses the web_fetch host gate as its host check)")
			}
		case "tavily":
			// Hosted provider (option B in the operator options guide):
			// the endpoint is a fixed vendor constant, so no
			// tools.web_search.endpoint or url_allowlist entry is needed.
			// Enabling this sends the query text to Tavily — an explicit
			// operator choice (web-retrieval plan §4, item 7).
			if strings.TrimSpace(c.Tools.WebSearch.TavilyAPIKey) == "" {
				return fmt.Errorf("tools.web_search.tavily_api_key must be set (or FAMCLAW_WEB_SEARCH_API_KEY env var) when provider is tavily")
			}
		default:
			return fmt.Errorf("tools.web_search.provider %q is not supported (supported: searxng [default], tavily)", c.Tools.WebSearch.Provider)
		}
		if c.Tools.WebSearch.MaxResults < 0 {
			return fmt.Errorf("tools.web_search.max_results must be >= 0 (got %d)", c.Tools.WebSearch.MaxResults)
		}
		if c.Tools.WebSearch.TimeoutSec <= 0 {
			return fmt.Errorf("tools.web_search.timeout_seconds must be > 0 (got %d)", c.Tools.WebSearch.TimeoutSec)
		}
	}
	if c.Tools.FileRead.MaxBytes < 0 {
		return fmt.Errorf("tools.file_read.max_bytes must be >= 0 (got %d)", c.Tools.FileRead.MaxBytes)
	}
	if c.Tools.FileList.MaxEntries < 0 {
		return fmt.Errorf("tools.file_list.max_entries must be >= 0 (got %d)", c.Tools.FileList.MaxEntries)
	}
	if c.Tools.Browser.Enabled {
		if strings.TrimSpace(c.Tools.Browser.Endpoint) == "" {
			return fmt.Errorf("tools.browser.endpoint must be set when enabled (e.g. ws://localhost:3000/)")
		}
		if !c.Tools.WebFetch.Enabled {
			return fmt.Errorf("tools.browser requires tools.web_fetch.enabled=true (browser_navigate reuses the web_fetch URL allowlist as its host gate)")
		}
		if c.Tools.Browser.IdleSec <= 0 {
			return fmt.Errorf("tools.browser.idle_seconds must be > 0 (got %d)", c.Tools.Browser.IdleSec)
		}
	}
	if c.Tools.Browser.SnapshotMaxChars < 0 {
		return fmt.Errorf("tools.browser.snapshot_max_chars must be >= 0 (got %d)", c.Tools.Browser.SnapshotMaxChars)
	}
	// fallback_to_browser is opt-in (defaults off) and requires a browser pool
	// to render JS-heavy pages. Fail fast at startup rather than silently
	// degrading every fetch to the thin HTTP text.
	if c.Tools.WebFetch.FallbackToBrowser && !c.Tools.Browser.Enabled {
		return fmt.Errorf("tools.web_fetch.fallback_to_browser requires tools.browser.enabled=true (a Playwright browser endpoint is needed to render JS-heavy sites)")
	}
	if c.Tools.Transcription.Enabled {
		if strings.TrimSpace(c.Tools.Transcription.Endpoint) == "" {
			return fmt.Errorf("tools.transcription.endpoint must be set when enabled (e.g. http://localhost:8092)")
		}
		if strings.TrimSpace(c.Tools.Transcription.Model) == "" {
			return fmt.Errorf("tools.transcription.model must be set when enabled (e.g. whisper-1)")
		}
		if c.Tools.Transcription.MaxBytes <= 0 {
			return fmt.Errorf("tools.transcription.max_bytes must be > 0 (got %d)", c.Tools.Transcription.MaxBytes)
		}
		if c.Tools.Transcription.TimeoutSec <= 0 {
			return fmt.Errorf("tools.transcription.timeout_seconds must be > 0 (got %d)", c.Tools.Transcription.TimeoutSec)
		}
	}
	// Validate sandbox root if set.
	if c.Tools.SandboxRoot != "" {
		// Make absolute if not already.
		if !filepath.IsAbs(c.Tools.SandboxRoot) {
			abs, err := filepath.Abs(c.Tools.SandboxRoot)
			if err != nil {
				return fmt.Errorf("tools.sandbox_root: failed to get absolute path: %w", err)
			}
			c.Tools.SandboxRoot = abs
		}
		// Clean the path (removes trailing slashes, resolves . and .. components).
		cleaned := filepath.Clean(c.Tools.SandboxRoot)
		// Reject unsafe values: root directory or current directory.
		if cleaned == "/" || cleaned == "." {
			return fmt.Errorf("tools.sandbox_root must not be the root directory (\"/\") or current directory (\".\")")
		}
		// Create the sandbox directory if it does not exist. The default
		// (./data/sandbox) never pre-exists on a fresh install, so creating it
		// here is what lets a fresh install boot.
		if err := os.MkdirAll(cleaned, 0o700); err != nil {
			return fmt.Errorf("tools.sandbox_root: %q: %w", cleaned, err)
		}
		info, err := os.Stat(cleaned)
		if err != nil {
			return fmt.Errorf("tools.sandbox_root: %q: failed to stat directory: %w", cleaned, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("tools.sandbox_root: %q is not a directory", cleaned)
		}
		// Optionally, ensure the parent directory exists? Not required; we can create later.
		c.Tools.SandboxRoot = cleaned
	}
	// Validate sandbox scope if set.
	if c.Tools.SandboxScope == "" {
		c.Tools.SandboxScope = "conversation" // default to per-conversation isolation
	}
	switch c.Tools.SandboxScope {
	case "global", "conversation":
		// valid
	default:
		return fmt.Errorf("tools.sandbox_scope must be one of \"global\" or \"conversation\" (got %q)", c.Tools.SandboxScope)
	}
	// Validate filesend.extra_read_dirs: every configured entry must be a
	// non-empty absolute path. Fail fast at startup rather than silently
	// ignoring a misconfigured outbox directory at send_file time.
	for i, dir := range c.FileSend.ExtraReadDirs {
		if strings.TrimSpace(dir) == "" {
			return fmt.Errorf("filesend.extra_read_dirs[%d]: must be a non-empty absolute path (got %q)", i, dir)
		}
		if !filepath.IsAbs(dir) {
			return fmt.Errorf("filesend.extra_read_dirs[%d]: %q must be an absolute path", i, dir)
		}
	}
	return nil
}

// Save atomically writes the config to the given path.
// It marshals the config to YAML and writes it to a temporary file in the same directory,
// then renames the temporary file to the target path (atomic on POSIX systems).
// Note: This rewrites the file and does not preserve comments or custom formatting.
func (c *Config) Save(path string) error {
	// Ensure the parent directory exists
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating config directory: %w", err)
	}

	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}
	tmpFile := path + ".tmp"
	if err := os.WriteFile(tmpFile, data, 0o600); err != nil {
		return fmt.Errorf("writing temporary config: %w", err)
	}
	if err := os.Rename(tmpFile, path); err != nil {
		return fmt.Errorf("renaming temporary config: %w", err)
	}
	return nil
}

func (c *Config) GetUser(name string) *UserConfig {
	for i := range c.Users {
		if strings.EqualFold(c.Users[i].Name, name) {
			return &c.Users[i]
		}
	}
	return nil
}

// CanonicalName resolves a human-supplied user reference to the configured
// user's canonical Name, the identifier every persistence layer stores
// (gateway_accounts, conversations, todos, user_memories, ...). The LLM
// addresses family members by whatever it has seen in context — usually the
// display name ("Julia") or an arbitrary case variant ("DEP") — while the
// database holds the lowercase config Name ("julia"). A case-sensitive
// lookup with the raw string silently misses, so tool boundaries must
// normalize through this helper first.
//
// Matching is case-insensitive: exact Name first (fast path, also fixes
// display-name collisions), then Name EqualFold, then DisplayName EqualFold.
// First match wins, mirroring GetUser. Returns ok=false when no configured
// user matches, so callers keep their "not a configured family member"
// errors instead of degrading to opaque "no linked gateway account" ones.
func (c *Config) CanonicalName(name string) (string, bool) {
	if name == "" {
		return "", false
	}
	for i := range c.Users {
		if c.Users[i].Name == name {
			return c.Users[i].Name, true
		}
	}
	for i := range c.Users {
		if strings.EqualFold(c.Users[i].Name, name) {
			return c.Users[i].Name, true
		}
	}
	for i := range c.Users {
		if c.Users[i].DisplayName != "" && strings.EqualFold(c.Users[i].DisplayName, name) {
			return c.Users[i].Name, true
		}
	}
	return "", false
}

func (c *Config) ModelFor(user *UserConfig) string {
	if user != nil && user.Model != "" {
		return user.Model
	}
	return c.LLM.Model
}

// LLMEndpoint holds resolved LLM connection details for a user.
type LLMEndpoint struct {
	BaseURL string
	Model   string
	APIKey  string
	Timeout time.Duration
}

// LLMConfigured reports whether a usable LLM endpoint is configured, using
// the same resolution as LLMEndpointFor: when llm.default names an existing
// profile, that profile must be complete (base_url + model); when it is
// empty or names a missing profile, the legacy base_url + model pair must be
// complete. It is the single source of truth for the setup-wizard gate
// (web.NeedsSetup delegates here) so the configured-ness rule lives next to
// the endpoint resolution it mirrors instead of being re-implemented in the
// web layer, where the two could silently drift.
func (c *Config) LLMConfigured() bool {
	if c.LLM.Default != "" {
		if p, ok := c.LLM.Profiles[c.LLM.Default]; ok {
			return p.BaseURL != "" && p.Model != ""
		}
	}
	return c.LLM.BaseURL != "" && c.LLM.Model != ""
}

// LLMEndpointFor resolves the full LLM endpoint for a user.
// Priority: user.LLMProfile → cfg.LLM.Default → legacy cfg.LLM.BaseURL/Model.
func (c *Config) LLMEndpointFor(user *UserConfig) LLMEndpoint {
	timeout := time.Duration(c.LLM.TimeoutSeconds) * time.Second
	// Try user's profile override
	if user != nil && user.LLMProfile != "" {
		if p, ok := c.LLM.Profiles[user.LLMProfile]; ok {
			return LLMEndpoint{BaseURL: p.BaseURL, Model: p.Model, APIKey: p.APIKey, Timeout: timeout}
		}
		log.Printf("[config] warning: user %q references unknown LLM profile %q, falling back", user.Name, user.LLMProfile)
	}
	// Try default profile
	if c.LLM.Default != "" {
		if p, ok := c.LLM.Profiles[c.LLM.Default]; ok {
			return LLMEndpoint{BaseURL: p.BaseURL, Model: p.Model, APIKey: p.APIKey, Timeout: timeout}
		}
		log.Printf("[config] warning: default LLM profile %q not found, using legacy config", c.LLM.Default)
	}
	// Fall back to legacy single-endpoint config
	ep := LLMEndpoint{BaseURL: c.LLM.BaseURL, Model: c.ModelFor(user), APIKey: c.LLM.APIKey, Timeout: timeout}
	if ep.BaseURL == "" {
		userName := "<nil>"
		if user != nil {
			userName = user.Name
		}
		log.Printf("[config] warning: LLM endpoint is empty for user %q — check llm.base_url in config", userName)
	}
	return ep
}

// VisionEndpointFor resolves the LLM endpoint to use for a message that
// carries image attachments. If a vision_profile is configured, it is used;
// otherwise the user's normal endpoint is returned (so a vision-capable
// main model still works without extra config).
func (c *Config) VisionEndpointFor(user *UserConfig) LLMEndpoint {
	if c.LLM.VisionProfile != "" {
		return c.LLMEndpointForProfile(c.LLM.VisionProfile)
	}
	return c.LLMEndpointFor(user)
}

// SubagentEndpointFor resolves the LLM endpoint for a subagent. An explicit
// profileName (from a spawn_agent call) always wins. When profileName is
// empty and a subagent_profile is configured, that profile is used; otherwise
// the normal default endpoint is returned (via LLMEndpointFor(nil)).
func (c *Config) SubagentEndpointFor(profileName string) LLMEndpoint {
	if profileName == "" && c.LLM.SubagentProfile != "" {
		return c.LLMEndpointForProfile(c.LLM.SubagentProfile)
	}
	return c.LLMEndpointForProfile(profileName)
}

// LLMEndpointForProfile resolves an LLM endpoint by profile name directly.
// Used by subagents that specify a target LLM profile rather than a user.
func (c *Config) LLMEndpointForProfile(profileName string) LLMEndpoint {
	timeout := time.Duration(c.LLM.TimeoutSeconds) * time.Second
	if profileName == "" {
		return c.LLMEndpointFor(nil) // use default
	}
	if p, ok := c.LLM.Profiles[profileName]; ok {
		return LLMEndpoint{BaseURL: p.BaseURL, Model: p.Model, APIKey: p.APIKey, Timeout: timeout}
	}
	log.Printf("[config] warning: LLM profile %q not found", profileName)
	ep := LLMEndpoint{BaseURL: c.LLM.BaseURL, Model: c.LLM.Model, APIKey: c.LLM.APIKey, Timeout: timeout}
	if ep.BaseURL == "" {
		log.Printf("[config] warning: LLM endpoint is empty for profile %q — check llm.base_url in config", profileName)
	}
	return ep
}

// FileSendConfig controls the built-in send_file tool (builtin__send_file).
//
// ExtraReadDirs are read-only directories (e.g. an outbox where local MCP
// tools drop generated images) that send_file may deliver regular files
// from, in addition to the per-conversation sandbox. They are consulted
// ONLY by send_file — file_read/file_write/file_stat/file_list stay
// confined to the sandbox. Empty (the default) preserves the sandbox-only
// behavior. Each entry must be a non-empty absolute path; each configured
// root is treated as a confinement boundary (symlink-resolved, escapes
// rejected, files capped at filesend.MaxFileBytes).
type FileSendConfig struct {
	ExtraReadDirs []string `yaml:"extra_read_dirs,omitempty"`
	// AutoDeliver enables auto-delivery of files a tool produced (a tool
	// result reporting a "path" inside the sandbox or extra_read_dirs) that
	// the model forgot to send via builtin__send_file (issue #552). Enabled
	// by default; set to false to require an explicit send_file call.
	// Auto-delivery obeys the same OPA tool_policy role gate as
	// send_file and never delivers on output-policy-blocked turns.
	AutoDeliver *bool `yaml:"auto_deliver,omitempty"`
}

// AutoDeliveryEnabled reports whether auto-delivery of tool-produced files
// is on (default true when filesend.auto_deliver is unset).
func (c FileSendConfig) AutoDeliveryEnabled() bool {
	return c.AutoDeliver == nil || *c.AutoDeliver
}

// FileReadConfig controls the built-in file_read tool.
type FileReadConfig struct {
	// MaxBytes is the maximum number of bytes to read from a file.
	// If 0, there is no limit.
	MaxBytes int `yaml:"max_bytes,omitempty"`
}

// FileListConfig controls the built-in file_list tool.
type FileListConfig struct {
	// MaxEntries is the maximum number of directory entries to return.
	// If 0, there is no limit.
	MaxEntries int `yaml:"max_entries,omitempty"`
}

// ValidateProvider checks that the configured LLM provider is valid.
// If Provider is "claude_cli", it verifies the claude binary exists in $PATH.
// Empty string and "openai" are always valid (openai is the default).
func (c *LLMConfig) ValidateProvider() error {
	switch c.Provider {
	case "", "openai":
		return nil
	case "claude_cli":
		if _, err := exec.LookPath("claude"); err != nil {
			return fmt.Errorf("provider %q requires the claude binary in $PATH: %w", c.Provider, err)
		}
		return nil
	default:
		return fmt.Errorf("unknown llm provider %q: valid values are \"openai\", \"claude_cli\"", c.Provider)
	}
}
