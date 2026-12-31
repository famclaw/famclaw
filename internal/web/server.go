// Package web provides the FamClaw HTTP server.
// Serves the embedded web UI and a REST+WebSocket API.
// All local — no CDN dependencies, works offline on RPi/old phones.
// Rebased onto main 2026-11-05: composed server.go conflict with #427 bgWG fix
package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/famclaw/famclaw/internal/agent"
	"github.com/famclaw/famclaw/internal/classifier"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/credstore"
	"github.com/famclaw/famclaw/internal/diag"
	"github.com/famclaw/famclaw/internal/familystate"
	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/honeybadger"
	"github.com/famclaw/famclaw/internal/identity"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/llm/claudecli"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/notify"
	"github.com/famclaw/famclaw/internal/policy"
	"github.com/famclaw/famclaw/internal/skillbridge"
	"github.com/famclaw/famclaw/internal/store"
	"github.com/famclaw/famclaw/internal/usermemory"
	"github.com/famclaw/famclaw/internal/web/middleware"
	"github.com/gorilla/websocket"
)

//go:embed static
var staticFiles embed.FS

// Server is the FamClaw web server.
type Server struct {
	cfg           *config.Config
	lifetimeCtx   context.Context // cancelled during server shutdown
	cfgPath       string          // path to config.yaml for settings API
	db            *store.DB
	identStore    *identity.Store
	evaluator     *policy.Evaluator
	clf           *classifier.Classifier
	notifier      *notify.MultiNotifier
	skillRegistry *skillbridge.Registry // backs POST /api/skills/install + /remove; ResolverFor feeds the agent prompt
	pool          *mcp.Pool             // MCP tool pool for agent tool calls
	mcpScanner    skillbridge.Scanner
	familyState   *familystate.Store // Phase 3.3 — nil disables /api/family-state/*
	userMemory    *usermemory.Store  // per-user memories — nil disables /api/user-memories/*
	staticHandler http.Handler       // embedded static file server
	upgrader      websocket.Upgrader
	cfgMu         sync.RWMutex                  // guards cfg during settings reads/writes
	clients       map[*websocket.Conn]*wsClient // conn → client (writeMu serializes writes to that conn)
	clientsMu     sync.RWMutex

	// bgWG tracks fire-and-forget goroutines spawned by handlers
	// (approval notifications, dashboard broadcasts). Shutdown callers wait on
	// it so that no background work touches the DB / WebSocket connections after
	// the server is torn down — preventing TempDir cleanup races.
	//
	// bgMu is taken around every bgWG.Add (see spawnBackground) and at the top
	// of WaitForBackground, so the teardown Wait is happens-after every
	// handler-side Add. That edge is a plain Go memory-model requirement
	// ("Add before Wait") and keeps Go 1.26+'s race-detector annotations on
	// sync.WaitGroup (first Add vs first blocking Wait on unrelated goroutines
	// that only meet through network I/O, which the detector cannot see) from
	// firing.
	bgWG sync.WaitGroup
	bgMu sync.Mutex

	// Session-based auth wiring (Phase 6).
	sessions       *store.SessionStore
	vault          *credstore.Vault
	auth           *AuthHandler
	join           *JoinHandler // child join-code flow; shares auth's limiter
	vaultMismatch  bool         // protected by vaultMu — true once a probe finds the on-disk vault was sealed by a different machine
	vaultMu        sync.RWMutex
	mcpSkipped     []string // MCP servers skipped at boot, protected by mcpSkippedMu, surfaced by /api/mcp
	mcpSkippedMu   sync.RWMutex
	seccheckStatus SecCheckStatus // scanner availability, surfaced by /api/health

	// diag is the self-diagnostics service (MCP call traces, tool health,
	// captured log lines) behind /api/diagnostics. Nil disables the
	// endpoint (503), mirroring the other optional boot-time wiring. The
	// pointer is replaced by SetDiagService and read by request handlers,
	// so it is guarded by diagMu (mirrors vaultMismatch/vaultMu).
	diag   *diag.Service
	diagMu sync.RWMutex

	// reasoningCache is the shared gateway reasoning auto-detect cache,
	// attached to the web chat's LLM client (nil = heuristic only).
	reasoningCache *llm.ReasoningCache
}

// SecCheckStatus captures the at-boot state of the honeybadger security
// scanner so the health endpoint can report it unambiguously rather than
// only via a log line. A non-empty Error means the scanner could not be
// made available even though seccheck.enabled is true — installs will be
// refused (fail-closed) and runtime tool scanning is disabled.

type SecCheckStatus struct {
	Enabled   bool   `json:"enabled"`           // seccheck.enabled from config
	Available bool   `json:"available"`         // honeybadger binary runnable after EnsureScanner
	Version   string `json:"version,omitempty"` // resolved scanner version pin
	Error     string `json:"error,omitempty"`   // non-empty on failure
}

// wsClient is a connected web chat client. Its writeMu serializes all writes
// to the underlying *websocket.Conn: the handleChat handler goroutine and the
// broadcast goroutines both write to the same connection, and a gorilla
// websocket Conn only supports a single concurrent writer.
type wsClient struct {
	conn     *websocket.Conn
	userName string
	// parent records whether the *session* user (before any ?user= preview
	// override) is a parent. Drives the dashboard_update PII scoping: a
	// child session's socket never receives the unknown-accounts list.
	parent  bool
	writeMu sync.Mutex
}

// wsMessage is a WebSocket protocol message.
type WsMessage struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// UpdateConfig replaces the server's configuration with the provided config.
// It locks the config mutex internally, so callers must NOT already hold it.
func (s *Server) SetMCPScanner(scanner skillbridge.Scanner) { s.mcpScanner = scanner }

func (s *Server) UpdateConfig(newCfg *config.Config) {
	s.cfgMu.Lock()
	defer s.cfgMu.Unlock()
	s.cfg = newCfg
}

// ReloadConfig implements reload.Reloader. It delegates to UpdateConfig
// so the registry can drive a uniform reload loop.
func (s *Server) ReloadConfig(newCfg *config.Config) error {
	s.UpdateConfig(newCfg)
	return nil
}

// NewServer creates a web server whose approval work is cancelled with lifetimeCtx.
func NewServer(lifetimeCtx context.Context, cfg *config.Config, cfgPath string, db *store.DB, sessions *store.SessionStore, vault *credstore.Vault,
	identStore *identity.Store, evaluator *policy.Evaluator, clf *classifier.Classifier, notifier *notify.MultiNotifier,
	skillRegistry *skillbridge.Registry, pool *mcp.Pool) *Server {
	var fs *familystate.Store
	var um *usermemory.Store
	if db != nil {
		fs = familystate.NewStore(db)
		um = usermemory.NewStore(db)
	}
	s := &Server{
		cfg:           cfg,
		lifetimeCtx:   lifetimeCtx,
		cfgPath:       cfgPath,
		db:            db,
		sessions:      sessions,
		vault:         vault,
		identStore:    identStore,
		evaluator:     evaluator,
		clf:           clf,
		notifier:      notifier,
		pool:          pool,
		skillRegistry: skillRegistry,
		familyState:   fs,
		userMemory:    um,
		clients:       make(map[*websocket.Conn]*wsClient),
	}
	s.upgrader = websocket.Upgrader{
		CheckOrigin: s.allowedOrigin,
	}
	// Auth handler is wired with closures so the dependency graph stays
	// one-directional: AuthHandler does not import *Server, only the bits of
	// state it needs.
	if sessions != nil && vault != nil {
		s.auth = NewAuthHandler(sessions, vault, s.getParentPINCiphertext, s.resolveParentPrincipal)
		// The join handler shares the AuthHandler's limiter instance: from an
		// attacker's perspective /join and /login gate the same household,
		// so one per-IP budget covers both.
		s.join = NewJoinHandler(
			sessions,
			vault,
			s.getChildPINCiphertext,
			s.saveChildPINCiphertext,
			s.deleteChildPINCiphertext,
			s.resolveChildPrincipal,
			s.auth.Limiter(),
		)
	}
	return s
}

// Handler returns the root HTTP handler.
//
// Routing layers:
//   - Always-public: /login, /logout, /session, /api/health, /decide
//     (HMAC-signed approval token), the static asset tree, the setup-wizard
//     endpoints used before any PIN exists.
//   - Protected: every admin surface plus /api/chat (settings, approvals,
//     skills, unknown accounts, conversations, SSE stream, gateway tester
//     probes, web-UI chat WebSocket). Wrapped in s.protect(...), which
//     delegates to middleware.WithSession — no handler re-checks auth.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// ── Static files (embedded web UI) ────────────────────────────────────────
	staticFS, err := fs.Sub(staticFiles, "static")
	if err != nil {
		log.Fatalf("static files: %v", err)
	}
	s.staticHandler = http.FileServer(http.FS(staticFS))
	// Root: redirect to /setup if unconfigured, otherwise serve static files.
	// /login and /unlock are also served from the static tree (Phase 8 adds
	// the actual HTML files; until then they 404, which is acceptable for the
	// transition window).
	mux.HandleFunc("/", s.handleRoot)

	// ── Auth (always public) ──────────────────────────────────────────────────
	if s.auth != nil {
		mux.HandleFunc("/login", s.auth.HandleLogin)
		mux.HandleFunc("/logout", s.auth.HandleLogout)
		mux.HandleFunc("/session", s.auth.HandleSession)
	}

	// ── Child join (public — the child's entry point) ────────────────────────
	// /join serves the embedded join page (via the static tree); /api/join
	// exchanges (child name + parent-issued code) for a scoped child session.
	// Both are rate-limited by the same per-IP budget as /login.
	mux.HandleFunc("/join", s.handleJoinPage)
	if s.join != nil {
		mux.HandleFunc("/api/join", s.join.HandleJoin)
		// Issue/revoke a per-child join code — parent session required.
		mux.Handle("/api/users/{name}/join-code", s.protectParent(http.HandlerFunc(s.join.HandleJoinCode)))
	}
	// Household directory for the join page: non-parent users only, no roles
	// or age groups — a child must be able to pick an identity without
	// credentials, and nothing sensitive leaks through this listing.
	mux.HandleFunc("/api/users/public", s.handleUsersPublic)

	// ── First-boot setup endpoints (always public) ────────────────────────────
	// /api/setup/detect runs before any PIN is configured (see handleSetupDetect
	// for its own first-boot guard). The PIN-bootstrap and vault-unlock endpoints
	// are stubs in Phase 6 and get fleshed out in Phase 7.
	mux.HandleFunc("/api/setup/detect", s.handleSetupDetect)
	mux.HandleFunc("/api/setup/pin", s.handleSetupPIN)
	mux.HandleFunc("/api/setup/unlock", s.handleSetupUnlock)
	mux.HandleFunc("/api/health", s.handleHealth)

	// ── Gateway / external entry points (their own auth) ──────────────────────
	mux.HandleFunc("/decide", s.handleDecideLink) // HMAC-signed approval token

	// ── Protected admin surface ──────────────────────────────────────────────
	// Two tiers:
	//   - s.protect (any valid session): the chat surface, family-state
	//     reads, and the SSE stream — a child session may use these as
	//     itself.
	//   - s.protectParent (parent session only): the management surface
	//     (settings, approvals, skills, MCP, unknown accounts,
	//     conversation history, undelivered reminders, join-code
	//     issue/revoke). "Bind authorization to server-side identity" — a
	//     child session must not be able to POST /api/settings any more
	//     than it could reach the parent's admin tools over chat.
	//     /api/conversations lists full household conversation history and
	//     /api/reminders/undelivered the household's missed deliveries: both
	//     are parent management surface (a child sees their own conversation
	//     through the chat view, not a listing endpoint).
	mux.Handle("/api/chat", s.protect(s.handleChat)) // WebSocket — identity bound to the server-side session
	mux.Handle("/api/users", s.protectParent(s.handleUsers))
	mux.Handle("/api/approvals", s.protectParent(s.handleApprovals))
	mux.Handle("/api/approvals/decide", s.protectParent(s.handleDecide))
	mux.Handle("/api/skills", s.protectParent(s.handleSkills))
	mux.Handle("/api/skills/install", s.protectParent(s.handleSkillInstall))
	mux.Handle("/api/skills/remove", s.protectParent(s.handleSkillRemove))
	mux.Handle("/api/mcp", s.protectParent(s.handleMCP))
	mux.Handle("/api/mcp/add", s.protectParent(s.handleMCPAdd))
	mux.Handle("/api/mcp/remove", s.protectParent(s.handleMCPRemove))
	mux.Handle("/api/unknown-accounts", s.protectParent(s.handleUnknownAccounts))
	mux.Handle("/api/unknown-accounts/link", s.protectParent(s.handleUnknownAccountLink))
	mux.Handle("/api/unknown-accounts/dismiss", s.protectParent(s.handleUnknownAccountDismiss))
	mux.Handle("/api/conversations", s.protectParent(s.handleConversations))
	mux.Handle("/api/reminders/undelivered", s.protectParent(s.handleUndeliveredReminders))
	// Recurring reminder schedules (design §4). The collection endpoint
	// dispatches GET (parent-gated household listing, role check inside) and
	// POST (owner create, identity check inside). Mutations verify
	// owner-or-parent inside the handler; the occurrence ledger is a
	// household-wide surface, so it sits behind protectParent like
	// /api/reminders/undelivered.
	mux.Handle("/api/schedules", s.protect(s.handleSchedulesCollection))
	mux.Handle("/api/schedules/{id}", s.protect(s.handleUpdateSchedule))
	mux.Handle("/api/schedules/{id}/occurrences", s.protectParent(s.handleScheduleOccurrences))
	// F8: reads stay open to every household member (s.protect); the
	// manager gate for POST/DELETE mutations lives inside the handlers
	// (requireManager in familystate_handler.go) so a child's GET is not
	// blocked by a role check that only applies to writes.
	mux.Handle("/api/family-state/facts", s.protect(s.handleFamilyStateFacts))
	mux.Handle("/api/family-state/facts/", s.protect(s.handleFamilyStateFact))
	mux.Handle("/api/family-state/categories", s.protect(s.handleFamilyStateCategories))
	mux.Handle("/api/family-state/categories/", s.protect(s.handleFamilyStateCategory))
	mux.Handle("/api/user-memories", s.protect(s.handleUserMemories))
	mux.Handle("/api/user-memories/", s.protect(s.handleUserMemoryItem))
	mux.Handle("/api/settings", s.protectParent(s.handleSettings))
	mux.Handle("/api/diagnostics", s.protectParent(s.handleDiagnostics))
	// Capability status (configured vs unavailable features). Session-gated
	// but not management-gated: the payload is booleans + MCP counts only —
	// never endpoints, tokens, keys or error text — so any household member
	// may read it, mirroring the family-state read surface.
	mux.Handle("/api/capabilities", s.protect(s.handleCapabilities))
	mux.Handle("/api/setup/test-telegram", s.conditionalProtect(s.handleTestTelegram))
	mux.Handle("/api/setup/test-discord", s.conditionalProtect(s.handleTestDiscord))
	mux.Handle("/api/stream", s.protect(s.handleStream))

	return mux
}

// protect wraps a handler with the session-validation middleware. Every admin
// route in Handler() goes through this — handlers themselves never re-check
// auth, so removing the middleware would silently expose them.
func (s *Server) protect(h http.HandlerFunc) http.Handler {
	if s.sessions == nil {
		// Defensive: a Server constructed without sessions (test fixtures, or
		// a misconfigured boot path) should fail closed rather than serve the
		// admin surface unauthenticated.
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthenticated"}` + "\n"))
		})
	}
	return middleware.WithSession(s.sessions)(h)
}

// protectParent is protect plus a role gate: the session's user must hold the
// EFFECTIVE parent role (Terra F13) — base config role "parent" AND not demoted
// by a DB override. An override can never PROMOTE a base child up into parent
// (the same "no override grants admin" rule ?user= impersonation uses).
// Anonymous requests still get 401 (the session middleware ran first); a valid
// child session gets 403.
func (s *Server) protectParent(h http.HandlerFunc) http.Handler {
	gated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		identity, ok := middleware.IdentityFrom(r.Context())
		if !ok {
			// Unreachable — WithSession attaches an identity before the inner
			// handler runs — but fail closed rather than assume.
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthenticated"})
			return
		}
		userCfg := s.userForSession(r.Context(), identity.UserName)
		if !s.isManager(r.Context(), userCfg) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return
		}
		h(w, r)
	})
	return s.protect(gated)
}

// conditionalProtect bypasses protection while the parent PIN has not been
// configured yet, and falls back to s.protectParent once setup is complete —
// post-PIN, the gateway "Test connection" probes are a management action and
// a child session must not reach them. Used by setup-wizard endpoints that
// the wizard hits before /api/setup/pin seats the initial session cookie.
func (s *Server) conditionalProtect(h http.HandlerFunc) http.Handler {
	protected := s.protectParent(h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.hasPINConfigured(r.Context()) {
			h(w, r)
			return
		}
		protected.ServeHTTP(w, r)
	})
}

// getParentPINCiphertext fetches the encrypted parent PIN hash from the
// vault_secrets table. Returns sql.ErrNoRows when no PIN has been configured;
// AuthHandler maps that to the same generic 401 as a wrong-PIN attempt so
// callers cannot distinguish the two.
func (s *Server) getParentPINCiphertext(ctx context.Context) ([]byte, error) {
	var ct []byte
	err := s.db.SQL().QueryRowContext(ctx,
		`SELECT ciphertext FROM vault_secrets WHERE name = 'parent_pin'`).Scan(&ct)
	return ct, err
}

// hasPINConfigured reports whether a parent_pin row exists in the vault. Used
// by the first-boot wizard to choose between the PIN-bootstrap flow and the
// unlock flow. Errors are logged and treated as "not configured" so the UI
// gracefully falls through to the bootstrap path on a transient DB hiccup.
func (s *Server) hasPINConfigured(ctx context.Context) bool {
	var n int
	err := s.db.SQL().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM vault_secrets WHERE name = 'parent_pin'`).Scan(&n)
	if err != nil {
		log.Printf("hasPINConfigured: %v", err)
		return false
	}
	return n > 0
}

// resolveParentPrincipal returns the stable config NAME of the first parent
// user. Sessions are bound to this name (not to a config-array position), so
// the principal survives user reorder/replacement/reload/restart. Returns an
// error when no parent user is configured.
func (s *Server) resolveParentPrincipal(ctx context.Context) (string, error) {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	for _, u := range s.cfg.Users {
		if u.Role == "parent" {
			return u.Name, nil
		}
	}
	return "", fmt.Errorf("resolving parent principal: no parent user configured")
}

// childPINRowName returns the vault_secrets row name holding a child's join
// code hash. The "user_pin:" prefix means the row can never collide with the
// parent's "parent_pin" row (the only other fixed name); TestChildPINRowName
// pins this.
func childPINRowName(name string) string {
	return "user_pin:" + name
}

// getChildPINCiphertext fetches the encrypted join-code hash for a child.
// Returns sql.ErrNoRows when the parent has not issued a code yet;
// JoinHandler maps that to the same generic 401 as a wrong-code attempt.
func (s *Server) getChildPINCiphertext(ctx context.Context, name string) ([]byte, error) {
	var ct []byte
	err := s.db.SQL().QueryRowContext(ctx,
		`SELECT ciphertext FROM vault_secrets WHERE name = ?`, childPINRowName(name)).Scan(&ct)
	return ct, err
}

// saveChildPINCiphertext upserts the encrypted join-code hash. Re-issuing
// replaces the row — the previous code is dead from the moment the new one
// is stored.
func (s *Server) saveChildPINCiphertext(ctx context.Context, name string, ct []byte) error {
	_, err := s.db.SQL().ExecContext(ctx,
		`INSERT INTO vault_secrets(name, ciphertext, updated_at) VALUES(?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET ciphertext = excluded.ciphertext, updated_at = excluded.updated_at`,
		childPINRowName(name), ct, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("saving child join code for %q: %w", name, err)
	}
	return nil
}

// deleteChildPINCiphertext revokes the child's join code. Deleting a
// missing row is a no-op (see JoinHandler.HandleJoinCode).
func (s *Server) deleteChildPINCiphertext(ctx context.Context, name string) error {
	if _, err := s.db.SQL().ExecContext(ctx,
		`DELETE FROM vault_secrets WHERE name = ?`, childPINRowName(name)); err != nil {
		return fmt.Errorf("revoking child join code for %q: %w", name, err)
	}
	return nil
}

// resolveChildPrincipal returns the stable config NAME for the named user as
// the session principal — but only when the user exists AND is not a parent.
// Both "unknown name" and "parent name" return an error on purpose: /api/join
// maps either to the same generic 401, so the endpoint cannot distinguish
// "no such child" from "parents have no join codes".
func (s *Server) resolveChildPrincipal(ctx context.Context, name string) (string, error) {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	for _, u := range s.cfg.Users {
		if u.Name != name {
			continue
		}
		if u.Role == "parent" {
			return "", fmt.Errorf("resolving child principal %q: parents have no join codes", name)
		}
		return u.Name, nil
	}
	return "", fmt.Errorf("resolving child principal %q: no such user", name)
}

// getVaultMismatch returns the current vault-mismatch flag. Used by handleRoot
// to decide whether to redirect into the /unlock page, and by handleSetupUnlock
// to short-circuit the rebind endpoint when no mismatch is in flight.
func (s *Server) getVaultMismatch() bool {
	s.vaultMu.RLock()
	defer s.vaultMu.RUnlock()
	return s.vaultMismatch
}

// SetVaultMismatch sets the vault-mismatch flag. main.go calls this once at
// startup after probing the on-disk PIN ciphertext against the current
// machine-bound key; the unlock handler clears it back to false after a
// successful re-bind.
func (s *Server) SetVaultMismatch(v bool) {
	s.vaultMu.Lock()
	s.vaultMismatch = v
	s.vaultMu.Unlock()
}

// SetMCPSkipped records the MCP servers that were skipped at boot so /api/mcp
// can surface them. Operators otherwise have no way to see a misconfigured
// server: the skip is only written to the log at startup and then lost. The
// slice is replaced whole under mcpSkippedMu so concurrent readers always
// observe a complete, immutable snapshot (mirrors vaultMismatch/vaultMu).
func (s *Server) SetMCPSkipped(skipped []string) {
	s.mcpSkippedMu.Lock()
	s.mcpSkipped = skipped
	s.mcpSkippedMu.Unlock()
}

// getMCPSkipped returns the current skip list. The stored slice is never
// mutated in place, so sharing it after the lock is released is safe.
func (s *Server) getMCPSkipped() []string {
	s.mcpSkippedMu.RLock()
	defer s.mcpSkippedMu.RUnlock()
	return s.mcpSkipped
}

// SetDiagService installs the self-diagnostics service backing
// /api/diagnostics. main.go calls this after constructing the service;
// nil is valid and makes the endpoint return 503. The pointer is swapped
// under diagMu so concurrent readers always observe a complete value
// (mirrors mcpSkipped/mcpSkippedMu).
func (s *Server) SetDiagService(d *diag.Service) {
	s.diagMu.Lock()
	s.diag = d
	s.diagMu.Unlock()
}

// getDiag returns the current diagnostics service (nil when not wired).
// All reads of s.diag go through this accessor so the field is never read
// without diagMu held.
func (s *Server) getDiag() *diag.Service {
	s.diagMu.RLock()
	defer s.diagMu.RUnlock()
	return s.diag
}

// SetSecCheckStatus records the scanner availability determined at boot so
// /api/health can report it unambiguously. main.go calls this after probing
// the honeybadger binary, so operators can see via the health endpoint
// whether the security gate is armed, available, or failed — instead of
// discovering it only in the server log.
func (s *Server) SetSecCheckStatus(status SecCheckStatus) {
	s.seccheckStatus = status
}

// SetReasoningCache records the shared gateway reasoning auto-detect cache
// so the web chat's LLM client applies each model's
// merge_reasoning_content_in_choices the same way the gateway routers do.
// Nil is a valid value (auto-detection off, heuristic only).
func (s *Server) SetReasoningCache(rc *llm.ReasoningCache) {
	s.reasoningCache = rc
}

// ── WebSocket chat ─────────────────────────────────────────────────────────────

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	// Get authenticated user from session
	identity, ok := middleware.IdentityFrom(r.Context())
	if !ok {
		http.Error(w, `{"error":"unauthenticated"}`, http.StatusUnauthorized)
		return
	}

	// Resolve user from the session's stable principal (config name). Sessions
	// are bound to a name, not a config-array position, so this survives a
	// parent reorder/replacing the user list. A principal that no longer
	// resolves (user removed from config) is denied rather than guessed.
	userCfg := s.userForSession(r.Context(), identity.UserName)
	if userCfg == nil {
		http.Error(w, "unknown user", http.StatusForbidden)
		return
	}
	// Whether the *session* user (before the ?user= preview override below)
	// holds the effective parent role (Terra F13: base parent, not demoted by
	// an override). Drives the dashboard_update PII scoping below: a child
	// session's socket never receives the unknown-accounts list, even
	// though the household badge count still reaches every session.
	sessionIsParent := s.isManager(r.Context(), userCfg)

	// A parent session may preview another household member's chat via
	// ?user=<name> (the web UI's user chooser). The privilege check uses the
	// effective parent role so an override cannot grant impersonation rights
	// (and a demoted parent loses them). Non-parent sessions ignore the
	// parameter: their chat identity is always the session user.
	if claimed := r.URL.Query().Get("user"); claimed != "" && claimed != userCfg.Name && sessionIsParent {
		if other := s.getUserByName(claimed); other != nil {
			userCfg = other
		}
	}

	// Resolve the role/age override (if any) that supersedes the config row.
	adjustedUser := s.resolveUserRole(r.Context(), userCfg.Name)
	if adjustedUser == nil {
		// The user stopped resolving between the principal lookup above and
		// the override resolution (config hot-reload removed them mid-request).
		// Deny the upgrade fail-closed rather than dereferencing a nil user
		// further down the handler.
		log.Printf("[ws] %s: principal stopped resolving after override lookup; denying chat upgrade", userCfg.Name)
		http.Error(w, "unknown user", http.StatusForbidden)
		return
	}

	// Initialize last known role and ageGroup from the adjustedUser for change detection.
	lastRole := adjustedUser.Role
	lastAgeGroup := adjustedUser.AgeGroup

	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[ws] upgrade error: %v", err)
		return
	}
	defer conn.Close()

	client := &wsClient{conn: conn, userName: userCfg.Name, parent: sessionIsParent}
	s.clientsMu.Lock()
	s.clients[conn] = client
	s.clientsMu.Unlock()
	defer func() {
		s.clientsMu.Lock()
		delete(s.clients, conn)
		s.clientsMu.Unlock()
	}()

	log.Printf("[ws] %s connected", userCfg.DisplayName)

	// Compute the conversation ID with the same idle-gap rule the gateway
	// router applies per inbound message (reuse the stored ID while the
	// gap since the user's last message is under ConversationIdleTimeout;
	// otherwise mint a fresh one). Without this, every reconnect (page
	// refresh, new tab, dropped socket) would fork a new conversation:
	// the model would lose its history and any cross-turn mutation
	// receipts keyed on the conversation would stop matching, allowing a
	// replayed mutation. A DB error must not block the user: log it and
	// use the caller's fallback, exactly like the router's cold start at
	// connect time — but on an OPEN socket the fallback is the current ID,
	// so a transient failure (e.g. "database is locked" under load) cannot
	// silently fork a live conversation and defeat receipt-based replay
	// suppression. Recomputed per inbound chat frame so a long-lived socket
	// that crosses the idle boundary starts a new conversation instead of
	// appending to a stale one.
	conversationIDFor := func(name, fallback string) string {
		lastConvID, lastMsg, hasLast, err := s.db.LastMessage(r.Context(), name, "web")
		if err != nil {
			log.Printf("[ws] %s: LastMessage error: %v — keeping fallback conversation ID", name, err)
			return fallback
		}
		return store.ConversationID(name, lastMsg, hasLast, lastConvID, time.Now().UTC())
	}
	// At connect time there is no live conversation to keep, so the
	// fallback is a freshly minted cold-start ID.
	convID := conversationIDFor(adjustedUser.Name,
		store.ConversationID(adjustedUser.Name, time.Time{}, false, "", time.Now().UTC()))

	var llmClient llm.Chatter
	switch s.cfg.LLM.Provider {
	case "claude_cli":
		llmClient = claudecli.New()
	default:
		ep := s.cfg.LLMEndpointFor(userCfg)
		llmClient = llm.NewClient(ep.BaseURL, ep.Model, ep.APIKey).WithTimeout(ep.Timeout).WithReasoningCache(s.reasoningCache)
	}
	a, err := agent.NewAgent(adjustedUser, s.cfg, llmClient, s.evaluator, s.clf, s.db, agent.AgentDeps{
		Skills:                  s.skillRegistry.ResolverFor(adjustedUser.Role),
		Pool:                    s.pool,
		MsgContext:              gateway.MsgContext{Gateway: "web", ExternalID: adjustedUser.Name, ConvID: convID},
		ReasoningCache:          s.reasoningCache,
		OnNewSuspiciousApproval: s.notifySuspiciousApproval,
		LifetimeCtx:             s.lifetimeCtx,
		Diag:                    s.getDiag(),
	})
	if err != nil {
		log.Printf("[ws] failed to create agent for %s: %v", userCfg.DisplayName, err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}
	for {
		var msg WsMessage
		if err := conn.ReadJSON(&msg); err != nil {
			if websocket.IsUnexpectedCloseError(err) {
				log.Printf("[ws] %s disconnected", userCfg.DisplayName)
			}
			return
		}

		// Check for role/age override changes and recreate the agent if needed.
		// resolveUserRole is the single source of truth for the effective
		// role/age (Terra F12 shared schema, F13 no-promotion cap), so the
		// recreation path and the initial agent both agree.
		current := s.resolveUserRole(r.Context(), userCfg.Name)
		if current == nil {
			// The user was removed from the config while this session was
			// live: terminate fail-closed instead of panicking on a nil
			// dereference. Mirrors the other fatal paths in this handler —
			// log, then return; the deferred conn.Close() and client-map
			// cleanup run on the way out.
			log.Printf("[ws] %s was removed from config; terminating live session", userCfg.DisplayName)
			s.sendWS(client, "error", map[string]string{
				"error": "Your account no longer exists in this household. Please log in again.",
			})
			return
		}
		currentRole, currentAgeGroup := current.Role, current.AgeGroup
		// Recompute the conversation ID per inbound CHAT frame, matching
		// the gateway router's per-message semantics: a socket left open
		// across the idle boundary must start a new conversation, not
		// append to the one minted at connect time. Non-chat frames
		// (keepalive pings) skip the DB read entirely — the idle-gap
		// transition is tied to actual user activity, so a keepalive can
		// neither fork the conversation nor cost a round-trip per frame.
		nextConvID := convID
		if msg.Type == "chat" {
			nextConvID = conversationIDFor(current.Name, convID)
		}
		if currentRole != lastRole || currentAgeGroup != lastAgeGroup || nextConvID != convID {
			// Recreate agent with the new effective role/ageGroup and
			// conversation. `current` is the fully resolved config
			// (resolveUserRole is the single source of truth), so all
			// fields are preserved.
			a, err = agent.NewAgent(current, s.cfg, llmClient, s.evaluator, s.clf, s.db, agent.AgentDeps{
				Skills:                  s.skillRegistry.ResolverFor(current.Role),
				Pool:                    s.pool,
				MsgContext:              gateway.MsgContext{Gateway: "web", ExternalID: current.Name, ConvID: nextConvID},
				ReasoningCache:          s.reasoningCache,
				OnNewSuspiciousApproval: s.notifySuspiciousApproval,
				LifetimeCtx:             s.lifetimeCtx,
				Diag:                    s.getDiag(),
			})
			lastRole = currentRole
			if err != nil {
				log.Printf("[ws] failed to recreate agent for %s: %v", userCfg.DisplayName, err)
				http.Error(w, "Internal server error", http.StatusInternalServerError)
				return
			}
			lastAgeGroup = currentAgeGroup
			convID = nextConvID
		}

		switch msg.Type {
		case "chat":
			var payload struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(msg.Payload, &payload); err != nil || payload.Text == "" {
				continue
			}

			// Send "typing" indicator
			s.sendWS(client, "typing", map[string]bool{"typing": true})

			// Stream tokens back to client
			var full strings.Builder
			onToken := func(token string) {
				s.sendWS(client, "token", map[string]string{"token": token})
				full.WriteString(token)
			}

			chatCtx, chatCancel := context.WithTimeout(r.Context(), 30*time.Second)
			defer chatCancel()
			resp, err := a.Chat(chatCtx, payload.Text, onToken)
			if err != nil {
				errMsg := err.Error()
				if chatCtx.Err() != nil {
					errMsg = "The AI took too long to respond. Check that your AI service is running, or try a different one in Settings."
				}
				s.sendWS(client, "error", map[string]string{"error": errMsg})
				continue
			}

			// If it was a policy block, we didn't stream — send the assistant
			// message now. For request_approval the parent notification runs in
			// the background (below); its saved-vs-delivered-vs-failed outcome
			// arrives later as a separate 'approval_delivery' event, so the
			// child's chat loop is never blocked on the gateway.
			approvalID := ""
			if resp.PolicyAction == "request_approval" {
				approvalID = newApprovalID()
			}
			if resp.PolicyAction != "allow" {
				s.sendWS(client, "message", map[string]any{
					"role":          "assistant",
					"content":       resp.Content,
					"policy_action": resp.PolicyAction,
					"category":      resp.Category,
					"approval_id":   approvalID,
				})
			} else {
				// Signal end of stream
				s.sendWS(client, "done", map[string]any{
					"policy_action": resp.PolicyAction,
					"category":      resp.Category,
				})
			}

			// Kick off the parent notification in the background so the chat
			// loop is never blocked on the gateway. It runs on the server
			// lifetime (not the request context) so the notification survives a
			// child disconnect, and emits a follow-up 'approval_delivery' event
			// with the true delivery outcome.
			if resp.PolicyAction == "request_approval" {
				s.runApprovalInBackground(userCfg, string(resp.Category), payload.Text,
					func(status ApprovalDeliveryStatus, _ error) {
						s.sendWS(client, "approval_delivery", map[string]any{
							"delivery_status": status,
							"category":        string(resp.Category),
							"approval_id":     approvalID,
						})
					})
			}

			// Broadcast dashboard update
			s.spawnBackground(func() { s.broadcastDashboardUpdate(context.Background()) })

		case "ping":
			s.sendWS(client, "pong", nil)
		case "feedback":
			s.handleFeedbackFrame(r.Context(), client, userCfg.Name, convID, msg.Payload)
		}
	}
}

// handleFeedbackFrame records a thumbs up/down for the most recent
// assistant answer in the socket's current conversation. Scope is enforced
// in the store: the message must be an assistant answer in a conversation
// owned by the effective chat user, so a session can never rate another
// member's answer. The correlated-signal snapshot the store cannot derive
// itself (repeat-guard stuck message, MCP failures traced since the start
// of the rated answer's turn) is computed here, where the constants and the
// tracer live. The ledger is
// a passive Observe signal: nothing about this frame gates or mutates a
// turn, and no conversation content is stored beyond what messages already
// holds.
func (s *Server) handleFeedbackFrame(ctx context.Context, client *wsClient, userName, convID string, raw json.RawMessage) {
	ack := func(ok bool, errMsg string) {
		p := map[string]any{"ok": ok}
		if errMsg != "" {
			p["error"] = errMsg
		}
		s.sendWS(client, "feedback_ack", p)
	}
	var payload struct {
		Rating string `json:"rating"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		ack(false, "invalid feedback payload")
		return
	}
	if payload.Rating != store.RatingUp && payload.Rating != store.RatingDown {
		ack(false, "rating must be up or down")
		return
	}
	if s.db == nil {
		ack(false, "feedback store unavailable")
		return
	}
	msg, err := s.db.LatestAssistantMessage(ctx, userName, convID)
	if err != nil {
		log.Printf("[ws] %s: feedback resolve error: %v", userName, err)
		ack(false, "could not record feedback")
		return
	}
	if msg == nil {
		ack(false, "no answer to rate in this conversation yet")
		return
	}
	// Tool-failure cutoff: the turn's START, not the answer's timestamp.
	// Same-turn failures happen while the pipeline runs — before the answer
	// row exists — so counting from the answer's own created_at would
	// structurally exclude them. The turn began with the newest user
	// question preceding the rated answer; fall back to the answer's own
	// timestamp when there is none.
	cutoff := msg.CreatedAt
	if turnMsg, err := s.db.LatestUserMessageBefore(ctx, userName, convID, msg.ID); err != nil {
		log.Printf("[ws] %s: feedback turn-start lookup: %v", userName, err)
	} else if turnMsg != nil {
		cutoff = turnMsg.CreatedAt
	}
	signals := store.FeedbackSignals{
		RepeatGuardHit:    agent.IsRepeatGuardStuckMessage(msg.Content),
		ToolFailuresSince: s.getDiag().ToolFailuresSince(cutoff),
	}
	if err := s.db.RecordAnswerFeedback(ctx, userName, msg.ID, payload.Rating, signals); err != nil {
		log.Printf("[ws] %s: record feedback: %v", userName, err)
		ack(false, "could not record feedback")
		return
	}
	ack(true, "")
}

// allowedOrigin enforces the configured WebSocket origin policy on upgrades.
// Browsers always send an Origin header on WS handshakes, so a present
// Origin must match this server's own origin (scheme://host) — this blocks a
// page on another host from opening a chat socket. A missing Origin means a
// non-browser client (scripts, native apps): "same-origin" (default) allows
// it — the SameSite=Strict session cookie remains the cross-site gate;
// "strict" rejects it so only a same-origin browser handshake can open the
// socket. Rejected upgrades get the upgrader's default 403.
func (s *Server) allowedOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return s.wsOriginPolicy() != "strict"
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return origin == fmt.Sprintf("%s://%s", scheme, r.Host)
}

// wsOriginPolicy returns the configured WebSocket origin policy. The value is
// validated at boot (Config.Validate) and defaulted by applyDefaults, so only
// "same-origin" or "strict" reaches here; reading it per request (under the
// config lock) keeps hot-reloaded configs honoured without a restart.
func (s *Server) wsOriginPolicy() string {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg.Server.WSOriginPolicy
}

func (s *Server) sendWS(client *wsClient, msgType string, payload any) {
	if client == nil {
		return
	}
	var raw json.RawMessage
	if payload != nil {
		b, _ := json.Marshal(payload)
		raw = b
	}
	client.writeMu.Lock()
	defer client.writeMu.Unlock()
	_ = client.conn.WriteJSON(WsMessage{Type: msgType, Payload: raw})
}

// ── REST API ──────────────────────────────────────────────────────────────────

// handleJoinPage redirects GET /join to the embedded child-join page,
// mirroring how GET /login redirects to /login.html (the static file is
// served by the root handler). POST is meaningless here — the join exchange
// lives on /api/join.
func (s *Server) handleJoinPage(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		http.Redirect(w, r, "/join.html", http.StatusSeeOther)
		return
	}
	w.Header().Set("Allow", "GET")
	w.WriteHeader(http.StatusMethodNotAllowed)
}

// handleUsersPublic serves the household directory the child-join page uses
// to pick an identity. Public on purpose — a child must reach it without
// credentials — but it exposes non-parent users only and nothing beyond
// name/display-name/color: no roles, no age groups, no admin data.
func (s *Server) handleUsersPublic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	type publicUserView struct {
		Name        string `json:"name"`
		DisplayName string `json:"display_name"`
		Color       string `json:"color"`
	}
	s.cfgMu.RLock()
	users := make([]publicUserView, 0, len(s.cfg.Users))
	for _, u := range s.cfg.Users {
		if u.Role == "parent" {
			continue
		}
		users = append(users, publicUserView{Name: u.Name, DisplayName: u.DisplayName, Color: u.Color})
	}
	s.cfgMu.RUnlock()
	jsonOK(w, users)
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	type userView struct {
		Name        string `json:"name"`
		DisplayName string `json:"display_name"`
		Role        string `json:"role"`
		AgeGroup    string `json:"age_group,omitempty"`
		Color       string `json:"color"`
	}
	var users []userView
	for _, u := range s.cfg.Users {
		users = append(users, userView{
			Name:        u.Name,
			DisplayName: u.DisplayName,
			Role:        u.Role,
			AgeGroup:    u.AgeGroup,
			Color:       u.Color,
		})
	}
	jsonOK(w, users)
}

func (s *Server) handleApprovals(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		scope := r.URL.Query().Get("scope")
		var approvals []*store.Approval
		var err error
		if scope == "all" {
			approvals, err = s.db.RecentApprovals(100)
		} else {
			approvals, err = s.db.PendingApprovals(r.Context())
		}
		if err != nil {
			jsonErr(w, err, http.StatusInternalServerError)
			return
		}
		jsonOK(w, approvals)
	}
}

func (s *Server) handleDecide(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}

	// Auth gate: this route is mounted via s.protect(...) — the session
	// middleware has already validated the cookie before we get here.

	var body struct {
		ID     string `json:"id"`
		Action string `json:"action"` // approve | deny
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}

	status := "approved"
	if body.Action == "deny" {
		status = "denied"
	}

	if err := s.db.DecideApproval(body.ID, status, "parent"); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}

	s.spawnBackground(func() { s.broadcastDashboardUpdate(context.Background()) })
	jsonOK(w, map[string]string{"status": status})
}

// handleDecideLink handles one-click approve/deny links from emails/SMS.
func (s *Server) handleDecideLink(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	action := r.URL.Query().Get("action")
	token := r.URL.Query().Get("token")

	if token == "" {
		http.Error(w, "missing parameters", http.StatusBadRequest)
		return
	}

	// Verify token — checks HMAC signature AND expiry from embedded timestamp
	tokenID, tokenAction, err := notify.VerifyToken(token, s.cfg.Server.Secret, s.cfg.Approval.ExpiryHours)
	if err != nil {
		http.Error(w, fmt.Sprintf("Invalid or expired link: %v", err), http.StatusForbidden)
		return
	}

	// Use values from token, not URL params (prevents tampering)
	id = tokenID
	action = tokenAction

	// Replay protection — each token can only be used once
	tokenHash := sha256Hex(token)
	isNew, markErr := s.db.MarkTokenUsed(tokenHash)
	if markErr != nil {
		http.Error(w, "Internal error processing approval", http.StatusInternalServerError)
		log.Printf("[web] token replay check error: %v", markErr)
		return
	}
	if !isNew {
		http.Error(w, "This approval link has already been used.", http.StatusConflict)
		return
	}

	status := "approved"
	if action == "deny" {
		status = "denied"
	}
	if err := s.db.DecideApproval(id, status, "parent-link"); err != nil {
		log.Printf("[web] decide approval error: %v", err)
		http.Error(w, "Internal server error", http.StatusBadRequest)
		return
	}

	s.spawnBackground(func() { s.broadcastDashboardUpdate(context.Background()) })

	icon := "✅"
	if status == "denied" {
		icon = "❌"
	}
	fmt.Fprintf(w, `<!DOCTYPE html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>FamClaw</title>
<meta http-equiv="refresh" content="3;url=http://%s.local:%d">
<style>body{font-family:system-ui;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;background:#f8fafc}
.card{background:#fff;border-radius:16px;padding:40px;text-align:center;box-shadow:0 4px 24px rgba(0,0,0,.08);max-width:360px}
span{font-size:56px;display:block;margin-bottom:16px}
h2{margin:0 0 8px;font-size:22px}p{color:#6b7280;margin:0}</style></head>
<body><div class="card"><span>%s</span>
<h2>Request %s</h2>
<p>Redirecting to dashboard…</p>
</div></body></html>`,
		s.cfg.Server.MDNSName, s.cfg.Server.Port, icon, status)
}

func (s *Server) handleSkills(w http.ResponseWriter, r *http.Request) {
	if s.skillRegistry == nil {
		jsonOK(w, []*skillbridge.Skill{})
		return
	}
	skills, err := s.skillRegistry.List()
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}
	jsonOK(w, skills)
}
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	s.cfgMu.RLock()
	servers := make(map[string]config.MCPServerConfig, len(s.cfg.Skills.MCPServers))
	for name, cfg := range s.cfg.Skills.MCPServers {
		servers[name] = cfg
	}
	s.cfgMu.RUnlock()
	states := make(map[string]mcp.ServerState)
	if s.pool != nil {
		for _, state := range s.pool.ServerStates() {
			states[state.Name] = state
		}
	}
	result := make([]mcp.ServerState, 0, len(servers))
	for name, cfg := range servers {
		if cfg.Disabled {
			continue
		}
		state, ok := states[name]
		if !ok {
			transport := cfg.Transport
			if transport == "" {
				if cfg.Command != "" {
					transport = "stdio"
				} else {
					transport = "http"
				}
			}
			state = mcp.ServerState{Name: name, Transport: transport, Status: "pending"}
		}
		result = append(result, state)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	// The boot skip list moved here from the public /api/health endpoint:
	// it is operator-facing detail and belongs on this session-protected
	// surface. Serialize as [] rather than null when empty.
	skipped := s.getMCPSkipped()
	if skipped == nil {
		skipped = []string{}
	}
	jsonOK(w, map[string]any{"servers": result, "skipped": skipped})
}

func (s *Server) handleMCPAdd(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Name   string                 `json:"name"`
		Config config.MCPServerConfig `json:"config"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("decoding body: %w", err), http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		jsonErr(w, fmt.Errorf("name is required"), http.StatusBadRequest)
		return
	}
	if err := config.ValidateMCPServer(name, body.Config); err != nil {
		jsonErr(w, err, http.StatusBadRequest)
		return
	}
	s.cfgMu.RLock()
	secCheck := s.cfg.SecCheck
	s.cfgMu.RUnlock()
	if secCheck.Enabled {
		if s.mcpScanner == nil || !s.mcpScanner.Available() {
			jsonErr(w, fmt.Errorf("install refused: honeybadger scanner is unavailable"), http.StatusServiceUnavailable)
			return
		}
		target, offline := body.Config.URL, false
		if target == "" {
			target, offline = body.Config.Command, true
		}
		result, err := s.mcpScanner.Scan(r.Context(), target, honeybadger.ScanOptions{Paranoia: secCheck.Paranoia, Offline: offline})
		if err != nil {
			jsonErr(w, fmt.Errorf("security scan failed: %w", err), http.StatusBadGateway)
			return
		}
		if result == nil || result.Verdict == "SKIP" {
			jsonErr(w, fmt.Errorf("security scan did not produce a verdict"), http.StatusBadGateway)
			return
		}
		if result.Verdict == "FAIL" && secCheck.BlockOnFail {
			jsonErr(w, fmt.Errorf("server rejected by security scan: %s", result.Reasoning), http.StatusForbidden)
			return
		}
	}
	s.cfgMu.Lock()
	if _, exists := s.cfg.Skills.MCPServers[name]; exists {
		s.cfgMu.Unlock()
		jsonErr(w, fmt.Errorf("an MCP server named %q already exists", name), http.StatusBadRequest)
		return
	}
	if s.cfg.Skills.MCPServers == nil {
		s.cfg.Skills.MCPServers = make(map[string]config.MCPServerConfig)
	}
	s.cfg.Skills.MCPServers[name] = body.Config
	if err := s.cfg.Save(s.cfgPath); err != nil {
		delete(s.cfg.Skills.MCPServers, name)
		s.cfgMu.Unlock()
		jsonErr(w, fmt.Errorf("saving config: %w", err), http.StatusInternalServerError)
		return
	}
	cfg := s.cfg
	s.cfgMu.Unlock()
	response := map[string]any{"status": "saved", "server": name, "pool_status": "pending", "tools": 0}
	if s.pool != nil {
		results := s.pool.ReloadConfig(cfg)
		if err, ok := results[name]; ok {
			if err != nil {
				response["pool_status"] = "failed"
				response["error"] = err.Error()
			} else {
				response["pool_status"] = "started"
			}
		}
		for _, state := range s.pool.ServerStates() {
			if state.Name == name {
				response["tools"] = state.Tools
				break
			}
		}
	}
	jsonOK(w, response)
}

func (s *Server) handleMCPRemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		jsonErr(w, fmt.Errorf("decoding body: %w", err), http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		jsonErr(w, fmt.Errorf("name is required"), http.StatusBadRequest)
		return
	}
	s.cfgMu.Lock()
	previous, existed := s.cfg.Skills.MCPServers[name]
	delete(s.cfg.Skills.MCPServers, name)
	if err := s.cfg.Save(s.cfgPath); err != nil {
		if existed {
			s.cfg.Skills.MCPServers[name] = previous
		}
		s.cfgMu.Unlock()
		jsonErr(w, fmt.Errorf("saving config: %w", err), http.StatusInternalServerError)
		return
	}
	cfg := s.cfg
	s.cfgMu.Unlock()
	response := map[string]any{"status": "removed", "name": name, "pool_status": "pending"}
	if s.pool != nil {
		results := s.pool.ReloadConfig(cfg)
		if err, ok := results[name]; ok && err != nil {
			response["pool_status"] = "failed"
			response["error"] = err.Error()
		} else {
			response["pool_status"] = "removed"
		}
	}
	jsonOK(w, response)
}

// mcpHealthSummary is the non-sensitive MCP health projection exposed on the
// public /api/health endpoint. Field order defines the JSON key order.
type mcpHealthSummary struct {
	Total   int  `json:"total"`
	Started int  `json:"started"`
	Failed  int  `json:"failed"`
	Pending int  `json:"pending"`
	Healthy bool `json:"healthy"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	// Aggregate-only MCP view: /api/health is an always-public route, so it
	// must never expose server names, transports, command paths, error
	// strings, child stderr tails, or the boot skip list. Those live on the
	// session-protected /api/mcp endpoint (see handleMCP). Provider-neutral:
	// no calendar or MCP-specific semantics are encoded here.
	summary := mcpHealthSummary{Healthy: true}
	if s.pool != nil {
		states := s.pool.Health()
		summary.Total = len(states)
		for _, state := range states {
			switch state.Status {
			case "started":
				summary.Started++
			case "failed":
				summary.Failed++
			default:
				summary.Pending++
			}
		}
		summary.Healthy = summary.Failed == 0 && summary.Pending == 0
	}
	jsonOK(w, map[string]any{
		"status":      "ok",
		"version":     "1.0.0",
		"time":        time.Now().UTC(),
		"needs_setup": s.NeedsSetup(),
		"mcp":         summary,
		"seccheck":    s.seccheckStatus,
	})
}

// diagnosticsPayload extends the diag report with the answer-quality
// feedback ledger. Feedback is additive: when the ledger cannot be read
// the plain diag.Report is served unchanged.
type diagnosticsPayload struct {
	diag.Report
	Feedback       *store.FeedbackSummary `json:"feedback,omitempty"`
	RecentFeedback []*store.FeedbackEntry `json:"recent_feedback,omitempty"`
}

// handleDiagnostics serves the self-diagnostics snapshot (tool health,
// recent MCP call traces, recent redacted log lines) to parent sessions.
// Route is mounted under s.protectParent; the handler never re-checks
// auth. All content passes through diag's redaction before serialization.
// The answer-quality feedback summary is merged in when the ledger is
// readable; a ledger failure degrades to the plain report, never a 5xx.
func (s *Server) handleDiagnostics(w http.ResponseWriter, r *http.Request) {
	d := s.getDiag()
	if d == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "diagnostics unavailable"})
		return
	}
	q := r.URL.Query()
	logLines := queryInt(q.Get("logs"), 50, 200)
	callLimit := queryInt(q.Get("calls"), 25, 100)
	rep := d.Report(logLines, callLimit)
	var out any = rep
	if s.db != nil {
		summary, err := s.db.AnswerFeedbackSummary(r.Context())
		if err != nil {
			log.Printf("[diag] answer-feedback summary unavailable: %v", err)
		} else {
			recent, rerr := s.db.RecentAnswerFeedback(r.Context(), 20)
			if rerr != nil {
				log.Printf("[diag] recent answer feedback unavailable: %v", rerr)
				recent = nil
			}
			out = diagnosticsPayload{Report: rep, Feedback: summary, RecentFeedback: recent}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// queryInt parses an optional positive integer query parameter, applying
// def when absent/invalid and capping at max so a crafted URL cannot
// request an unbounded excerpt.
func queryInt(raw string, def, max int) int {
	if raw == "" {
		return def
	}
	var v int
	if _, err := fmt.Sscanf(raw, "%d", &v); err != nil || v <= 0 {
		return def
	}
	if v > max {
		return max
	}
	return v
}

// ── Server-Sent Events for dashboard live updates ────────────────────────────

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// No Access-Control-Allow-Origin header: the endpoint is session-gated
	// (s.protect) and the SameSite=Strict cookie will not attach to a
	// cross-origin request, so a wildcard would only claim a cross-origin
	// allowance the gate already denies. The SPA consumes this same-origin.

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			pending, _ := s.db.PendingApprovals(r.Context())
			data, _ := json.Marshal(map[string]any{"pending_count": len(pending)})
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		}
	}
}

// ── Helpers ───────────────────────────────────────────────────────────────────

// decideURLs builds the one-click approve/deny /decide links for an
// approval row, shared by requestApproval and notifySuspiciousApproval so
// both web-server flows deliver byte-identical URLs for the same approval.
// The base is cfg.Server.BaseURL() (internal/config), derived from the
// configured mdns_name (".local") and server port — the same
// local-network host requestApproval previously hardcoded inline;
// BaseURL() additionally drops the redundant ":80" suffix on the default
// port. It mirrors the gateway router's createApproval
// (internal/gateway/router.go), which builds /decide links the same way.
func (s *Server) decideURLs(a *store.Approval) (approve, deny string) {
	baseURL := s.cfg.Server.BaseURL()
	approve = fmt.Sprintf("%s/decide?id=%s&action=approve&token=%s",
		baseURL, a.ID, notify.GenerateToken(a.ID, "approve", s.cfg.Server.Secret))
	deny = fmt.Sprintf("%s/decide?id=%s&action=deny&token=%s",
		baseURL, a.ID, notify.GenerateToken(a.ID, "deny", s.cfg.Server.Secret))
	return approve, deny
}

// newApprovalID returns a short identifier unique to a single in-flight
// approval so the web client can match a request_approval message to its later
// approval_delivery outcome. Category alone is not unique when two approvals of
// the same category (e.g. two social-media requests) are in flight at once, so
// the client keys its pending-bubble Map by this ID instead. It uses 8 random
// bytes (64 bits of entropy) and falls back to a Unix-nanosecond stamp only if
// crypto/rand is unavailable.
func newApprovalID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("ap-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// runApprovalInBackground persists and notifies an approval in a tracked
// background goroutine so the child's chat loop is never blocked on the
// gateway. The work is bounded by both the server lifetime (cancelled on
// shutdown and observed by WaitForBackground) and an operation deadline. onDone
// is invoked with the delivery outcome once requestApproval settles; it may be
// nil for callers that only care about the tracked side effects.
func (s *Server) runApprovalInBackground(user *config.UserConfig, category, queryText string, onDone func(ApprovalDeliveryStatus, error)) {
	s.bgMu.Lock()
	if s.lifetimeCtx == nil {
		s.bgMu.Unlock()
		log.Print("[web] approval skipped: server lifetime context is not configured")
		return
	}
	if s.lifetimeCtx.Err() != nil {
		s.bgMu.Unlock()
		log.Print("[web] approval skipped: server shutdown has begun")
		return
	}
	s.bgWG.Add(1)
	s.bgMu.Unlock()
	go func() {
		defer s.bgWG.Done()
		ctx, cancel := context.WithTimeout(s.lifetimeCtx, 30*time.Second)
		defer cancel()
		status, err := s.requestApproval(ctx, user, category, queryText)
		if err != nil {
			log.Printf("[web] approval %s: delivery=%s err=%v", user.Name, status, err)
		}
		if onDone != nil {
			onDone(status, err)
		}
	}()
}

// ApprovalDeliveryStatus reports the outcome of an approval save+notify
// operation so the child's UI can distinguish saved vs delivered vs failed.
type ApprovalDeliveryStatus string

const (
	// ApprovalDeliveryStoreError means the approval could not be persisted.
	ApprovalDeliveryStoreError ApprovalDeliveryStatus = "store_error"
	// ApprovalDeliveryFailed means the approval was persisted but the parent
	// notification could not be delivered.
	ApprovalDeliveryFailed ApprovalDeliveryStatus = "notification_failed"
	// ApprovalDeliveryDelivered means the approval was persisted and the
	// parent notification was sent successfully (or was already sent).
	ApprovalDeliveryDelivered ApprovalDeliveryStatus = "delivered"
)

// requestApproval persists an approval and notifies the parent using the
// bounded server-lifetime context supplied by the caller. It returns a
// delivery status so the child's UI can distinguish saved vs delivered vs failed.
// Uses NotifyApprovalOnce for idempotent delivery: a repeat request recovers a
// missed notification without duplicating a delivered one.
func (s *Server) requestApproval(ctx context.Context, user *config.UserConfig, category, queryText string) (ApprovalDeliveryStatus, error) {
	import_approval_id := agent.ApprovalID(user.Name, category)
	a := &store.Approval{
		ID:          import_approval_id,
		UserName:    user.Name,
		UserDisplay: user.DisplayName,
		AgeGroup:    user.AgeGroup,
		Category:    category,
		QueryText:   queryText,
	}
	_, err := s.db.UpsertApproval(ctx, a)
	if err != nil {
		log.Printf("[web] approval upsert: %v", err)
		return ApprovalDeliveryStoreError, err
	}
	if s.notifier != nil {
		approveURL, denyURL := s.decideURLs(a)
		err := s.db.NotifyApprovalOnce(ctx, s.lifetimeCtx, import_approval_id, func() error {
			return s.notifier.Notify(ctx, a, approveURL, denyURL)
		})
		if err != nil {
			log.Print("[web] approval notification failed; see notifier logs for details")
			return ApprovalDeliveryFailed, err
		}
	}
	return ApprovalDeliveryDelivered, nil
}

// spawnBackground runs fn in a fire-and-forget goroutine tracked on bgWG.
// The Add is taken under bgMu so that WaitForBackground — which acquires bgMu
// before waiting — is happens-after every handler-side Add (see the struct
// comment on bgMu for why the edge matters).
func (s *Server) spawnBackground(fn func()) {
	s.bgMu.Lock()
	if s.lifetimeCtx != nil && s.lifetimeCtx.Err() != nil {
		s.bgMu.Unlock()
		return
	}
	s.bgWG.Add(1)
	s.bgMu.Unlock()
	go func() {
		defer s.bgWG.Done()
		fn()
	}()
}

// notifySuspiciousApproval delivers the parent push notification when the
// agent's hostDecision creates a NEW suspicious-site approval row (a child's
// web_fetch of a detector-flagged host, internal/agent agent.go). It reuses
// the shared decideURLs helper — the same /decide HMAC-token URLs
// requestApproval delivers (local-network-reachable BaseURL, see
// decideURLs) — and mirrors the gateway router's createApproval
// (internal/gateway/router.go) with the same kid-only parent-skip policy,
// so a parent fetching a flagged host does not get a self-notification.
// Notification failures are logged by the caller; the approval row is
// already durable and visible on the dashboard.
func (s *Server) notifySuspiciousApproval(ctx context.Context, a *store.Approval) error {
	if s.notifier == nil {
		return nil
	}
	if u := s.resolveUserRole(ctx, a.UserName); u != nil && u.Role == "parent" {
		log.Printf("[web] suspicious-site approval %s from parent %s — skipping notify (kid-only policy)", a.ID, a.UserName)
		return nil
	}
	approveURL, denyURL := s.decideURLs(a)
	return s.notifier.Notify(ctx, a, approveURL, denyURL)
}

// WaitForBackground blocks until all fire-and-forget goroutines spawned by
// the server (approval notifications, dashboard broadcasts) have exited, or
// until ctx is cancelled. Call this during teardown so no background work
// touches the DB / WebSocket connections (and thus the temp directory) after
// the server and DB have been shut down.
func (s *Server) WaitForBackground(ctx context.Context) error {
	// Acquire bgMu before waiting to order this Wait after every handler-side
	// spawnBackground (see the struct comment on bgMu).
	s.bgMu.Lock()
	s.bgMu.Unlock()

	done := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for background goroutines: %w", ctx.Err())
	}
}

func (s *Server) broadcastDashboardUpdate(ctx context.Context) {
	if s.db == nil {
		return
	}
	pending, err := s.db.PendingApprovals(ctx)
	if err != nil {
		log.Printf("[web] dashboard broadcast pending approvals: %v", err)
		return
	}
	var unknown any
	if s.identStore != nil {
		u, err := s.identStore.ListUnknown(ctx)
		if err != nil {
			log.Printf("[web] dashboard broadcast list unknown: %v", err)
			return
		} else {
			unknown = u
		}
	}
	var installedSkills []*skillbridge.Skill
	if s.skillRegistry != nil {
		installedSkills, _ = s.skillRegistry.List()
	}
	s.clientsMu.RLock()
	defer s.clientsMu.RUnlock()
	for _, client := range s.clients {
		unknownForClient := unknown
		if !client.parent {
			// Child sessions keep the household pending-approval badge (the
			// same count the SSE stream already sends to every session) but
			// never the unknown-accounts PII (names, gateway, external ID) —
			// that list is parent management surface. Household-level
			// installed_skills remain visible to all household members.
			// Residual item: if installed_skills is later judged
			// sensitive, redact it for non-parent clients here too.
			unknownForClient = nil
		}
		payload, _ := json.Marshal(map[string]any{
			"pending_count":    len(pending),
			"unknown_accounts": unknownForClient,
			"installed_skills": installedSkills,
		})
		client.writeMu.Lock()
		_ = client.conn.WriteJSON(WsMessage{Type: "dashboard_update", Payload: payload})
		client.writeMu.Unlock()
	}
}

// handleConversations returns recent messages for a user (parent dashboard).
// Mounted behind s.protectParent: conversation history is parent management
// surface — child sessions get 403. The session middleware enforces auth.
func (s *Server) handleConversations(w http.ResponseWriter, r *http.Request) {
	userName := r.URL.Query().Get("user")
	if userName == "" {
		jsonErr(w, fmt.Errorf("missing ?user= parameter"), http.StatusBadRequest)
		return
	}

	limitStr := r.URL.Query().Get("limit")
	limit := 50
	if limitStr != "" {
		if n, err := strconv.Atoi(limitStr); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}

	msgs, err := s.db.RecentMessagesByUser(r.Context(), userName, limit)
	if err != nil {
		jsonErr(w, err, http.StatusInternalServerError)
		return
	}

	jsonOK(w, msgs)
}

func jsonOK(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func jsonErr(w http.ResponseWriter, err error, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()}) //nolint:errcheck
}

// resolveUserRole returns the effective UserConfig for userName, applying any
// DB-persisted role/age override (set via set_user_role) that supersedes the
// config row. Returns userCfg unchanged when no override exists.
//
// The effective values come from store.GetEffectiveRoleAge — the single source
// of truth for the shared role/age schema (Terra F12) and the no-promotion cap
// (Terra F13): an override may demote a base parent to "child" but may never
// elevate a base non-parent into "parent".
func (s *Server) resolveUserRole(ctx context.Context, userName string) *config.UserConfig {
	userCfg := s.cfg.GetUser(userName)
	if userCfg == nil {
		return nil
	}
	role, ageGroup, err := s.db.GetEffectiveRoleAge(ctx, userCfg.Name, userCfg.Role, userCfg.AgeGroup)
	if err != nil {
		log.Printf("[ws] %s: GetEffectiveRoleAge error: %v — falling back to config", userCfg.Name, err)
		return userCfg
	}
	if role == userCfg.Role && ageGroup == userCfg.AgeGroup {
		return userCfg
	}
	copied := *userCfg
	copied.Role = role
	copied.AgeGroup = ageGroup
	return &copied
}

// isManager reports whether a configured user currently holds web-management
// privileges under the effective-role rule (Terra F13): the base config role
// must be "parent" AND no override may demote them. A nil userCfg (the user
// was removed from config, or a session principal no longer resolves) is not a
// manager.
func (s *Server) isManager(ctx context.Context, userCfg *config.UserConfig) bool {
	if userCfg == nil {
		return false
	}
	eff := s.resolveUserRole(ctx, userCfg.Name)
	return eff != nil && eff.Role == "parent"
}

// getUserByName returns the user config with the given name, or nil if no
// configured user matches.
func (s *Server) getUserByName(name string) *config.UserConfig {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	for i := range s.cfg.Users {
		if s.cfg.Users[i].Name == name {
			return &s.cfg.Users[i]
		}
	}
	return nil
}

// userForSession resolves a session's stable principal (config name) back to a
// user config. Because sessions are bound to a name rather than a config-array
// position, this lookup is stable under reorder/replacement/reload/restart.
// It returns nil when the user no longer exists (e.g. removed from config), in
// which case callers must treat the session as unresolvable and deny it.
func (s *Server) userForSession(ctx context.Context, principal string) *config.UserConfig {
	return s.getUserByName(principal)
}
