package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	// Embedded IANA tz database: the scratch-based Docker image ships no
	// /usr/share/zoneinfo, so time.LoadLocation must resolve IANA zones from
	// inside the binary or IANA-timezone schedules die with bad_timezone.
	_ "time/tzdata"

	"github.com/elastic/go-seccomp-bpf"
	landlock "github.com/landlock-lsm/go-landlock/landlock"

	"github.com/famclaw/famclaw/internal/agent"
	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/browser"
	"github.com/famclaw/famclaw/internal/classifier"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/convmem"
	"github.com/famclaw/famclaw/internal/credstore"
	"github.com/famclaw/famclaw/internal/diag"
	"github.com/famclaw/famclaw/internal/familystate"
	"github.com/famclaw/famclaw/internal/filesend"
	"github.com/famclaw/famclaw/internal/filetool"
	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/gateway/discord"
	"github.com/famclaw/famclaw/internal/gateway/telegram"
	"github.com/famclaw/famclaw/internal/gateway/whatsapp"
	"github.com/famclaw/famclaw/internal/honeybadger"
	"github.com/famclaw/famclaw/internal/identity"
	"github.com/famclaw/famclaw/internal/inference"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/llm/claudecli"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/notify"
	"github.com/famclaw/famclaw/internal/policy"
	"github.com/famclaw/famclaw/internal/reload"
	"github.com/famclaw/famclaw/internal/reminder"
	"github.com/famclaw/famclaw/internal/sendmsg"
	"github.com/famclaw/famclaw/internal/skillbridge"
	"github.com/famclaw/famclaw/internal/store"
	"github.com/famclaw/famclaw/internal/subagent"
	"github.com/famclaw/famclaw/internal/todo"
	"github.com/famclaw/famclaw/internal/toolcache"
	"github.com/famclaw/famclaw/internal/transcribe"
	"github.com/famclaw/famclaw/internal/usermemory"
	"github.com/famclaw/famclaw/internal/web"
	"github.com/famclaw/famclaw/internal/webfetch"
	"github.com/famclaw/famclaw/internal/websearch"
)

// applySandboxRestrictions applies Landlock filesystem restrictions and seccomp network restrictions
func applySandboxRestrictions(sandboxRoot string) error {
	// Apply Landlock filesystem restrictions
	if err := applyLandlockRules(sandboxRoot); err != nil {
		return fmt.Errorf("failed to apply Landlock rules: %w", err)
	}

	// Apply seccomp network restrictions
	if err := applySeccompNetworkFilter(); err != nil {
		return fmt.Errorf("failed to apply seccomp filter: %w", err)
	}

	return nil
}

// applyLandlockRules creates and applies a Landlock ruleset that restricts filesystem access
// to the specified sandbox root (read/write within, nothing outside)
// Also allows execution from standard system paths.
//
// Defensive validation of sandboxRoot happens here too (not just in
// main()) because this function is also called from the sandbox
// launcher sub-process — the launcher is entered by re-exec before
// config is parsed, so it must guard its own input. The checks mirror
// what config.Validate enforces on the host side.
func applyLandlockRules(sandboxRoot string) error {
	cleaned, err := validateSandboxRoot(sandboxRoot)
	if err != nil {
		return err
	}
	sandboxRoot = cleaned

	// Use Landlock V9 with BestEffort for graceful degradation
	// Allow read/write access to sandbox root only
	// Allow execution from standard system paths
	log.Printf("Applying Landlock rules: RWDirs(%s), RODirs(/bin, /usr/bin)", sandboxRoot)
	err = landlock.V9.BestEffort().
		RestrictPaths(
			landlock.RWDirs(sandboxRoot),
			landlock.RODirs("/bin", "/usr/bin"),
		)
	if err != nil {
		log.Printf("Landlock restriction error: %v", err)
		return fmt.Errorf("failed to apply Landlock restrictions: %w", err)
	}
	log.Printf("Landlock rules applied successfully")
	return nil
}

// validateSandboxRoot enforces the preconditions for applying Landlock
// rules: non-empty, absolute, cleaned, not "/" or ".", and an existing
// directory. Returns the cleaned path on success.
//
// Pure function — extracted from applyLandlockRules so unit tests can
// exercise the validation logic without flipping the running process
// into a Landlock-restricted state (which prevents Go's TempDir
// cleanup from removing the test directory).
func validateSandboxRoot(sandboxRoot string) (string, error) {
	if sandboxRoot == "" {
		return "", fmt.Errorf("applyLandlockRules: sandbox root is empty")
	}
	if !filepath.IsAbs(sandboxRoot) {
		return "", fmt.Errorf("applyLandlockRules: sandbox root must be an absolute path, got %q", sandboxRoot)
	}
	cleaned := filepath.Clean(sandboxRoot)
	if cleaned == "/" || cleaned == "." {
		return "", fmt.Errorf("applyLandlockRules: sandbox root must not be \"/\" or \".\", got %q", sandboxRoot)
	}
	info, err := os.Stat(cleaned)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("applyLandlockRules: sandbox root %q does not exist: %w", sandboxRoot, err)
		}
		return "", fmt.Errorf("applyLandlockRules: failed to stat sandbox root %q: %w", sandboxRoot, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("applyLandlockRules: sandbox root %q is not a directory", sandboxRoot)
	}
	return cleaned, nil
}

// applySeccompNetworkFilter applies a seccomp-BPF filter to deny network-related syscalls.
//
// INTENTIONAL DESIGN — network denylist, not syscall denylist. The
// DefaultAction is ActionAllow with only socket/connect/etc. blocked.
// A blanket default-Deny would also block file I/O syscalls — read,
// write, open, mmap, all the things a normal MCP server needs. The
// Landlock ruleset is what contains the filesystem surface; this
// filter is only here to cut off network egress. Reviewers should not
// re-write this as a default-Deny without also re-checking which syscalls
// an MCP child actually invokes.
func applySeccompNetworkFilter() error {
	// Create a seccomp filter that denies network syscalls
	filter := seccomp.Filter{
		NoNewPrivs: true,
		Flag:       seccomp.FilterFlagTSync,
		Policy: seccomp.Policy{
			DefaultAction: seccomp.ActionAllow,
			Syscalls: []seccomp.SyscallGroup{
				{
					Action: seccomp.ActionErrno,
					Names: []string{
						"socket", "socketpair", "bind", "listen", "accept", "accept4",
						"connect", "getsockname", "getpeername", "setsockopt", "getsockopt",
						"sendto", "recvfrom", "sendmsg", "recvmsg",
						"recvmmsg", "sendmmsg",
					},
				},
			},
		},
	}

	// Load and apply the filter
	if err := seccomp.LoadFilter(filter); err != nil {
		return fmt.Errorf("failed to load seccomp filter: %w", err)
	}

	return nil
}

// prepareSandboxRoot validates the sandbox root path and ensures the directory exists.
// It returns the cleaned absolute path on success, or an error if the path is invalid
// or the directory cannot be created.
func prepareSandboxRoot(sandboxRoot string) (string, error) {
	// Check for empty string
	if sandboxRoot == "" {
		return "", fmt.Errorf("invalid sandbox root: empty")
	}

	// Reject unsafe values and relative paths
	if !filepath.IsAbs(sandboxRoot) {
		return "", fmt.Errorf("invalid sandbox root %q: must be an absolute path", sandboxRoot)
	}
	if sandboxRoot == "." {
		return "", fmt.Errorf("sandbox root must not be the current directory")
	}
	if sandboxRoot == "/" {
		return "", fmt.Errorf("sandbox root must not be the root directory")
	}

	// Convert to absolute path (does not require path to exist)
	absBase, err := filepath.Abs(sandboxRoot)
	if err != nil {
		return "", fmt.Errorf("invalid sandbox root %q: %w", sandboxRoot, err)
	}

	// Check if absolute path is root directory
	if absBase == "/" {
		return "", fmt.Errorf("sandbox root must not be the root directory")
	}

	// Ensure the sandbox root directory exists
	if err := os.MkdirAll(absBase, 0o700); err != nil {
		return "", fmt.Errorf("failed to create sandbox root %q: %w", absBase, err)
	}

	// Ensure the directory has correct permissions (0o700)
	if err := os.Chmod(absBase, 0o700); err != nil {
		return "", fmt.Errorf("failed to set permissions on sandbox root %q: %w", absBase, err)
	}

	// Verify that what we created is indeed a directory
	info, err := os.Stat(absBase)
	if err != nil {
		return "", fmt.Errorf("failed to stat sandbox root %q: %w", absBase, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("sandbox root %q is not a directory", absBase)
	}

	return absBase, nil
}

// sandboxEnv returns a minimal environment allowlist for the sandbox
// launcher's syscall.Exec call. Only safe, non-secret variables the
// child process actually needs are included.
func sandboxEnv() []string {
	safe := []string{"HOME", "LANG", "PATH", "TERM", "TMPDIR"}
	var out []string
	for _, k := range safe {
		if v, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+v)
		}
	}
	return out
}

var Version = "dev"

// initMCPPool initializes the MCP server pool.
// Returns the pool and a list of skipped server names.
// Errors from StartAll are non-fatal and logged; the pool is returned
// even if some servers failed to start (caller logs and continues).
func initMCPPool(ctx context.Context, cfg *config.Config, sandboxRoot, cfgPath string) (*mcp.Pool, []string, error) {
	pool := mcp.NewPool(sandboxRoot, cfg.Tools.Sandbox.IsEnabled(), cfg.Tools.Sandbox.AllowUnconfined)
	var skippedMCPs []string

	if len(cfg.Skills.MCPServers) > 0 {
		pool.RegisterFromConfig(cfg.Skills.MCPServers, cfg.Skills.Credentials)
		if err := pool.StartAll(ctx); err != nil {
			// Sandbox kernel-support probe at pool boot is fail-closed:
			// terminating here keeps an insecure-by-default deployment
			// from silently downgrading to unsandboxed MCP subprocesses.
			// However, make this non-fatal to prevent famclaw from crashing
			// at boot when MCP servers are misconfigured or unreachable.
			if cfg.Tools.Sandbox.IsEnabled() {
				log.Printf("⚠️  MCP pool: %v (non-fatal - continuing boot)", err)
				for serverName := range cfg.Skills.MCPServers {
					skippedMCPs = append(skippedMCPs, fmt.Sprintf("%s (sandbox enabled but failed to start)", serverName))
				}
			} else {
				log.Printf("MCP pool: %v", err)
				for serverName := range cfg.Skills.MCPServers {
					skippedMCPs = append(skippedMCPs, fmt.Sprintf("%s (failed to start)", serverName))
				}
			}
		}
		tools := pool.ListTools()
		log.Printf("MCP: %d servers configured, %d tools available", len(cfg.Skills.MCPServers), len(tools))

		// Startup health check: a started process is not proof of a
		// responding server. Probe each started server with a protocol
		// round trip and log, per server, whether it is actually answering.
		checkMCPResponsiveness(ctx, pool)

		// Tool-count regression alert: compare failed-server set to last boot.
		checkMCPBootRegression(pool, cfg, cfgPath)
	}
	return pool, skippedMCPs, nil
}

// mcpProbeTimeout bounds a single startup responsiveness probe.
const mcpProbeTimeout = 5 * time.Second

// mcpProbeRetryDelay is the pause before one retry pass for servers that did
// not answer the first probe. A slow-starting server (credential exchange,
// cold init) can miss a single probe window and become healthy moments later;
// the retry keeps transient slowness from producing ERROR alerts, so ERROR
// means the server failed two consecutive probe passes.
const mcpProbeRetryDelay = 2 * time.Second

// mcpProber is the pool surface checkMCPResponsivenessDelay consumes.
// *mcp.Pool satisfies it; tests inject a fake.
type mcpProber interface {
	ServerStates() []mcp.ServerState
	HealthCheck(ctx context.Context, timeout time.Duration) map[string]mcp.Liveness
}

// checkMCPResponsiveness probes every started MCP server for actual
// responsiveness at boot. Lifecycle state says a transport is attached; this
// says whether the server answers. Servers that are configured but not
// answering are logged as ERROR so an operator does not read "started" as
// "tools work". Never fatal: a non-responding server degrades that server
// only.
func checkMCPResponsiveness(ctx context.Context, pool *mcp.Pool) {
	checkMCPResponsivenessDelay(ctx, pool, mcpProbeRetryDelay)
}

func checkMCPResponsivenessDelay(ctx context.Context, pool mcpProber, retryDelay time.Duration) {
	if ctx.Err() != nil {
		log.Printf("[mcp-health] skipping startup responsiveness check: boot context already cancelled")
		return
	}
	states := pool.ServerStates()
	started := make(map[string]bool)
	for _, st := range states {
		if st.Status == mcp.StatusStarted {
			started[st.Name] = true
		}
	}
	if len(started) == 0 {
		return
	}
	liveness := pool.HealthCheck(ctx, mcpProbeTimeout)
	if anyNonResponding(liveness) {
		select {
		case <-time.After(retryDelay):
			second := pool.HealthCheck(ctx, mcpProbeTimeout)
			// Merge only first-pass failures: a retry must never downgrade a
			// truthful success into an ERROR, and a server omitted from the
			// second pass keeps its first-pass result.
			for name, first := range liveness {
				if first.Responding {
					continue
				}
				if s, ok := second[name]; ok {
					liveness[name] = s
				}
			}
		case <-ctx.Done():
		}
	}
	for _, name := range sortedServerNames(started) {
		live, ok := liveness[name]
		switch {
		case !ok:
			log.Printf("ERROR [mcp-health] server %q reports started but has no transport", name)
		case live.Responding:
			log.Printf("[mcp-health] server %q responding (%d tools)", name, live.Tools)
		case ctx.Err() != nil:
			log.Printf("[mcp-health] server %q probe interrupted by shutdown: %s", name, live.Err)
		default:
			log.Printf("ERROR [mcp-health] server %q is running but NOT responding: %s. Its tools remain registered and calls to them will fail until the server answers again.", name, live.Err)
		}
	}
}

// anyNonResponding reports whether any probed server failed to answer.
func anyNonResponding(liveness map[string]mcp.Liveness) bool {
	for _, l := range liveness {
		if !l.Responding {
			return true
		}
	}
	return false
}

// sortedServerNames returns the set's members in sorted order.
func sortedServerNames(set map[string]bool) []string {
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// mcpBootState is the persisted "last good" MCP boot state used for
// tool-count regression detection.
type mcpBootState struct {
	FailedServers []string `json:"failed_servers"`
	FailedCount   int      `json:"failed_count"`
	TotalServers  int      `json:"total_servers"`
	UpdatedAt     string   `json:"updated_at"`
}

func mcpBootStatePath(cfgPath string) string {
	return filepath.Join(filepath.Dir(cfgPath), "mcp_boot_state.json")
}

// checkMCPBootRegression compares the current set of failed MCP servers
// against the last persisted boot state. If the failure count increased,
// it logs an ERROR with a clear operator-facing message.
//
// The persisted set tracks transport-lifecycle failures only: servers whose
// process or transport could not start. Servers that start but do not answer
// are reported per boot by checkMCPResponsiveness and are deliberately not
// persisted here. Responsiveness is a point-in-time observation; folding it
// into the cross-boot baseline would conflate two failure modes and make the
// regression alert (which points at commands, PATH, and env declarations)
// misleading for a hung server.
func checkMCPBootRegression(pool *mcp.Pool, cfg *config.Config, cfgPath string) {
	states := pool.ServerStates()
	failed := make([]string, 0, len(states))
	for _, s := range states {
		if s.Status == mcp.StatusFailed {
			failed = append(failed, s.Name)
		}
	}
	sort.Strings(failed)

	statePath := mcpBootStatePath(cfgPath)
	previous, err := loadMCPBootState(statePath)
	if err == nil && previous != nil {
		if len(failed) > len(previous.FailedServers) {
			newlyFailed := make(map[string]bool, len(failed)-len(previous.FailedServers))
			for _, name := range failed {
				if !containsString(previous.FailedServers, name) {
					newlyFailed[name] = true
				}
			}
			names := make([]string, 0, len(newlyFailed))
			for n := range newlyFailed {
				names = append(names, n)
			}
			sort.Strings(names)
			log.Printf("ERROR [mcp-regression] tool-count regression: %d/%d MCP servers now failing (was %d/%d). Newly failed: %v. Check commands, PATH, and env declarations.",
				len(failed), len(cfg.Skills.MCPServers), len(previous.FailedServers), previous.TotalServers, strings.Join(names, ", "))
		}
	}

	// Persist current state as the new baseline.
	state := mcpBootState{
		FailedServers: failed,
		FailedCount:   len(failed),
		TotalServers:  len(cfg.Skills.MCPServers),
		UpdatedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	if data, err := json.MarshalIndent(&state, "", "  "); err == nil {
		if werr := os.WriteFile(statePath, data, 0o644); werr != nil {
			log.Printf("[mcp-regression] failed to persist boot state to %s: %v", statePath, werr)
		}
	}
}

func loadMCPBootState(path string) (*mcpBootState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s mcpBootState
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func containsString(slice []string, s string) bool {
	for _, v := range slice {
		if v == s {
			return true
		}
	}
	return false
}

// skillsRegistryComponent is the reload-registry name of the skill reloader.
const skillsRegistryComponent = "skill-registry"

// componentReloaded reports whether the named component's reload succeeded
// (OutcomeReloaded) among the registry's per-component statuses.
func componentReloaded(statuses []reload.Status, name string) bool {
	for _, s := range statuses {
		if s.Name == name {
			return s.Outcome == reload.OutcomeReloaded
		}
	}
	return false
}

// guardedValue holds a config-derived string that goroutines other than the
// config-reload one read. The skills watcher fires on its own goroutine, so
// reading the mutable cfg variable from it would race the reload goroutine's
// cfg assignment; such values are copied into a guardedValue at startup and
// refreshed on reload instead.
type guardedValue struct {
	mu  sync.Mutex
	val string
}

func newGuardedValue(v string) *guardedValue { return &guardedValue{val: v} }

func (g *guardedValue) Get() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.val
}

func (g *guardedValue) Set(v string) {
	g.mu.Lock()
	g.val = v
	g.mu.Unlock()
}

func main() {
	log.SetFlags(log.Ldate | log.Ltime | log.Lshortfile)
	// Process start anchor: research-task reconciliation only flips rows
	// started before this instant, so tasks spawned by this very process
	// (gateways are live before reconcile runs) are never misreported as
	// interrupted.
	processStart := time.Now()

	// Sandbox launcher mode - detects if we're running as a sandboxed MCP server
	if len(os.Args) >= 3 && os.Args[1] == "-sandbox-launcher" && os.Args[2] == "--sandbox-root" {
		if len(os.Args) < 6 || os.Args[4] != "--" {
			log.Fatalf("Invalid sandbox launcher arguments. Expected: -sandbox-launcher --sandbox-root <root> -- <command> <args...>")
		}
		sandboxRoot := os.Args[3]
		command := os.Args[5]
		if !filepath.IsAbs(command) {
			log.Fatalf("Sandbox launcher: command must be an absolute path: %q", command)
		}
		args := os.Args[6:]

		log.Printf("Sandbox launcher: applying restrictions for root %s, executing %s %v", sandboxRoot, command, args)
		log.Printf("Sandbox launcher: command=%q, args=%q", command, args)
		log.Printf("Sandbox launcher: os.Args=%v", os.Args)

		// Apply Landlock filesystem restrictions
		if err := applySandboxRestrictions(sandboxRoot); err != nil {
			log.Fatalf("Failed to apply sandbox restrictions: %v", err)
		}
		log.Printf("Sandbox launcher: restrictions applied successfully")

		// Execute the real MCP server command
		// Construct full argv for the new process: [command, arg1, arg2, ...]
		var argv []string
		argv = append(argv, command)
		argv = append(argv, args...)
		log.Printf("Sandbox launcher: about to execute %s with argv %v", command, argv)
		// Change working directory to sandbox root
		if err := os.Chdir(sandboxRoot); err != nil {
			log.Fatalf("Failed to change directory to sandbox root %s: %v", sandboxRoot, err)
		}
		// Filter the inherited environment through the sandbox allowlist.
		// Passing os.Environ() would leak FAMCLAW_LLM_API_KEY,
		// FAMCLAW_HMAC_SECRET, *_TOKEN, etc. to every sandbox-launched
		// MCP server. sandboxEnv returns only the safe subset the child
		// actually needs (PATH, HOME, LANG, TERM, TMPDIR).
		execEnv := sandboxEnv()
		if err := syscall.Exec(command, argv, execEnv); err != nil {
			log.Fatalf("Failed to execute %s: %v", command, err)
		}
		// syscall.Exec only returns on error
	}

	// Dispatch subcommands before flag parsing
	if len(os.Args) >= 2 && os.Args[1] == "skill" {
		runSkillCommand(os.Args[2:])
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "policy" {
		runPolicyCommand(os.Args[2:])
		return
	}

	cfgPath := flag.String("config", "config.yaml", "Config file path")
	// seccheck CLI removed — use `honeybadger scan <url>` directly
	_ = flag.String("seccheck", "", "Deprecated: use honeybadger scan instead")
	showVersion := flag.Bool("version", false, "Print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("famclaw %s (%s/%s)\n", Version, runtime.GOOS, runtime.GOARCH)
		return
	}

	// seccheck CLI removed — honeybadger replaces it

	// ── Normal server mode ────────────────────────────────────────────────────
	banner()

	// Config
	cfg, err := config.Load(*cfgPath)
	must(err, "config")

	// Auto-generate a first-boot secret — but only for non-wildcard binds.
	maybeGenerateSecret(cfg)

	// Validate config — fail fast with plain-language errors
	if err := cfg.Validate(); err != nil {
		log.Fatalf("Configuration error:\n%v", err)
	}
	if err := cfg.LLM.ValidateProvider(); err != nil {
		log.Fatalf("LLM provider error:\n%v", err)
	}

	log.Printf("Config: %d users, model=%s, addr=%s", len(cfg.Users), cfg.LLM.Model, cfg.Server.Addr())

	// Database
	db, err := store.Open(cfg.Storage.DBPath)
	must(err, "database")
	defer db.Close()
	log.Printf("Database: %s", cfg.Storage.DBPath)

	// OPA policy evaluator
	evaluator, err := policy.NewEvaluator(cfg.Policies.Dir, cfg.Policies.DataDir, cfg.Policies.ExpectedHash)
	must(err, "policy")
	switch {
	case cfg.Policies.Dir != "" && cfg.Policies.DataDir != "":
		log.Printf("Policies: %s (custom override), data: %s", cfg.Policies.Dir, cfg.Policies.DataDir)
	case cfg.Policies.Dir != "":
		log.Printf("Policies: %s (custom override), data: embedded (built-in)", cfg.Policies.Dir)
	case cfg.Policies.DataDir != "":
		log.Printf("Policies: embedded (built-in), data: %s (custom override)", cfg.Policies.DataDir)
	default:
		log.Printf("Policies: embedded (built-in)")
	}
	if cfg.Policies.Dir != "" && hasOnlyBuiltinPolicyNames(cfg.Policies.Dir) {
		log.Printf("WARN: policies.dir %q contains only files with the same names as the built-in "+
			"policies. If you did not intend a custom override, remove the policies: block from "+
			"config.yaml to use the embedded versions.", cfg.Policies.Dir)
	}

	// Query classifier
	clf := classifier.New()

	// Inference sidecar (optional — llama-server managed by FamClaw)
	var sidecar *inference.Sidecar
	if cfg.Inference.Backend == "llama-server" {
		sidecar = inference.NewSidecar(inference.SidecarConfig{
			BinaryPath: cfg.Inference.Binary,
			ModelPath:  cfg.Inference.ModelPath,
			Port:       cfg.Inference.Port,
			GPULayers:  cfg.Inference.GPULayers,
			ExtraArgs:  cfg.Inference.ExtraArgs,
		})
		if err := sidecar.Start(context.Background()); err != nil {
			log.Fatalf("Failed to start llama-server: %v", err)
		}
		defer sidecar.Stop()
		log.Printf("Inference: llama-server starting on port %d", cfg.Inference.Port)
		if err := sidecar.WaitReady(context.Background(), 60*time.Second); err != nil {
			log.Printf("⚠️  llama-server not ready: %v", err)
		} else {
			log.Printf("Inference: llama-server ready ✅")
		}
		// Override LLM base URL to point at the sidecar
		if cfg.LLM.BaseURL == "" {
			cfg.LLM.BaseURL = sidecar.BaseURL()
		}
	}

	// LLM health check (skip for claude_cli — no HTTP endpoint to ping)
	if cfg.LLM.Provider != "claude_cli" {
		hcEP := cfg.LLMEndpointFor(nil)
		llmClient := llm.NewClient(hcEP.BaseURL, hcEP.Model, hcEP.APIKey).WithTimeout(hcEP.Timeout)
		ctx5s, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := llmClient.Ping(ctx5s); err != nil {
			log.Printf("⚠️  LLM not ready: %v", err)
			log.Printf("   Run: ollama pull %s", cfg.LLM.Model)
		} else {
			log.Printf("LLM: %s @ %s ✅", hcEP.Model, hcEP.BaseURL)
		}
		cancel()
	}

	// Identity store (needed by the notifier to resolve parent gateway accounts)
	identStore := identity.NewStore(db)
	log.Printf("Identity: ready")

	// senderRegistry maps gateway name → outbound Sender. Populated after the
	// gateways are built below and captured by the notifier closure to deliver
	// approval requests through the parent's linked gateway.
	senderRegistry := make(map[string]gateway.Sender)
	// fileSenderRegistry maps gateway name → outbound FileSender, for the
	// send_file tool to deliver files into the requester's own conversation.
	fileSenderRegistry := make(map[string]gateway.FileSender)

	// Notifications — approval requests are delivered through the parent's
	// linked gateway accounts (Telegram, Discord) via the senderRegistry.
	// sendFn honours ctx: it checks ctx.Err() before looking up the sender
	// and passes ctx through to sender.Send so a cancelled context can
	// interrupt in-flight network calls (e.g. a slow HTTP POST to Telegram).
	senderFn := func(ctx context.Context, gw, chatID, text string) error {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("notification aborted: %w", err)
		}
		sender, ok := senderRegistry[gw]
		if !ok {
			return fmt.Errorf("%w: %q", notify.ErrNoSender, gw)
		}
		return sender.Send(ctx, chatID, text)
	}
	notifier := notify.NewMultiNotifier(cfg, identStore, senderFn)

	// Check for potential silent notification failures
	hasParent := false
	for _, u := range cfg.Users {
		if u.Role == "parent" {
			hasParent = true
			break
		}
	}
	if hasParent || cfg.SecCheck.NotifyOnQuarantine {
		log.Printf("[notify] approval requests will be delivered to parents via their linked gateway accounts (Telegram, Discord)")
	}
	// MCP tool server pool (stdio, HTTP, SSE transports)
	var sandboxRoot string
	if cfg.Tools.SandboxRoot != "" {
		sandboxRoot = cfg.Tools.SandboxRoot
	} else {
		// Default to a subdirectory of the directory containing the DB file
		dbDir := filepath.Dir(cfg.Storage.DBPath)
		sandboxRoot = filepath.Join(dbDir, "skill_sandbox")
	}

	// Reject unsafe values
	if sandboxRoot == "." || sandboxRoot == "/" {
		log.Fatalf("Sandbox root must not be the current or root directory")
	}
	sandboxRoot, err = prepareSandboxRoot(sandboxRoot)
	if err != nil {
		log.Fatalf("Invalid sandbox root: %v", err)
	}

	// Validate that the sandbox root is not a parent of itself
	// This ensures we properly validate the path and avoid traversal issues
	if err := cfg.Validate(); err != nil {
		log.Fatalf("Configuration validation failed: %v", err)
	}
	// Migrate legacy sandbox files (per-user/per-group layout from issue
	// #221, or the flat shared root) into conversations/_legacy/ so they
	// remain readable but don't collide with per-conversation subdirectories.
	if err := agent.MigrateSandbox(cfg.Tools.SandboxRoot); err != nil {
		log.Fatalf("Sandbox migration failed: %v", err)
	}
	var mcpPool *mcp.Pool
	mcpPool, skippedMCPs, _ := initMCPPool(context.Background(), cfg, sandboxRoot, *cfgPath)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := shutdownMCP(ctx, mcpPool.StopAll); err != nil {
			log.Printf("MCP shutdown: %v", err)
		}
	}()

	// Self-diagnostics: capture log output into a bounded in-memory ring
	// (stderr unchanged via MultiWriter), trace every MCP tool call, and
	// serve a redacted snapshot via /api/diagnostics and the parent-only
	// builtin__diag_report tool. The chat tool ships only internally
	// generated text (health counts, error classes, plain-language
	// explanations): arbitrary content — captured log lines and raw MCP
	// error details — never takes the chat path, because a chat result is
	// sent to the configured LLM provider and pattern-based redaction
	// cannot guarantee safety for unrecognized shapes. Those stay on the
	// session-gated web surface only.
	diagLogs := diag.NewLogRing(0)
	log.SetOutput(io.MultiWriter(os.Stderr, diagLogs))
	diagTracer := diag.NewTracer(0, nil)
	if mcpPool != nil {
		mcpPool.SetCallTracer(diagTracer)
	}
	diagService := diag.NewService(diagTracer, diagLogs, func() []diag.ServerSnapshot {
		if mcpPool == nil {
			return nil
		}
		states := mcpPool.ServerStates()
		snaps := make([]diag.ServerSnapshot, 0, len(states))
		for _, st := range states {
			snaps = append(snaps, diag.ServerSnapshot{
				Name:      st.Name,
				Transport: st.Transport,
				Status:    st.Status,
				Tools:     st.Tools,
				Error:     st.Error,
			})
		}
		return snaps
	}, nil)

	// HoneyBadger client + quarantine for runtime scanning. famclaw owns its
	// scanner dependency: when seccheck is enabled and the binary is missing,
	// famclaw fetches it (EnsureScanner) so a fresh machine ends up with a
	// working gate. If it cannot be made available, the gate fails CLOSED
	// rather than silently pretending to scan.
	var hbScanner skillbridge.Scanner
	var secCheckErr error // captured so /api/health can surface it unambiguously
	var quarantine *skillbridge.Quarantine
	// Ensure the scanner is available whenever seccheck is enabled — the master
	// switch is `seccheck.enabled: true` alone. Install-time scanning always
	// runs when Enabled is true, so the scanner must be present. If it cannot
	// be made available, installs are refused (fail-closed) and runtime tool
	// scanning is disabled.
	if cfg.SecCheck.Enabled {
		hb := honeybadger.New()
		if !hb.Available() {
			log.Printf("[seccheck] honeybadger not in PATH; fetching %s via go install...", cfg.SecCheck.ScannerVersion)
			fetchCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			if err := hb.EnsureScanner(fetchCtx, cfg.SecCheck.ScannerVersion); err != nil {
				log.Printf("⚠️  [seccheck] ENABLED but honeybadger scanner could not be made available: %v", err)
				secCheckErr = err
				log.Printf("   Install-time scanning will REFUSE unscanned skills; runtime tool scanning is disabled.")
			}
			cancel()
		}
		if hb.Available() {
			hbScanner = hb
			log.Printf("Security: honeybadger scanner available (%s) ✅", cfg.SecCheck.ScannerVersion)
		}
		if cfg.SecCheck.RuntimeScan && hbScanner != nil {
			quarantine = skillbridge.NewQuarantine(db)
			if err := quarantine.Load(context.Background()); err != nil {
				log.Printf("⚠️  Failed to load quarantine: %v", err)
			} else {
				log.Printf("Security: quarantine loaded (%d blocked)", quarantine.Len())
			}
			log.Printf("Security: runtime scanning enabled ✅")
		}
	}

	// Skills loaded for prompt injection (independent of MCP)
	reg := skillbridge.NewRegistry(cfg.Skills.Dir, hbScanner, skillbridge.InstallConfig{
		Enabled:      cfg.SecCheck.Enabled,
		AutoSecCheck: cfg.SecCheck.AutoSecCheck,
		BlockOnFail:  cfg.SecCheck.BlockOnFail,
		Paranoia:     cfg.SecCheck.Paranoia,
	}, cfg.Skills.RoleEnablement).WithReporter(db)
	// Boot-time log of globally enabled skills. The prompt inventory is NOT
	// snapshotted here: chat wiring resolves it fresh per message via
	// reg.ResolverFor so runtime install/enable/disable is reflected without
	// a restart (FAC-42).
	if skills, err := reg.List(); err == nil {
		for _, sk := range skills {
			if reg.IsEnabled(sk.Name) {
				log.Printf("Skill: %s v%s", sk.Name, sk.Version)
			}
		}
	}

	// Scan pre-installed skills at boot so the README claim "scans every skill
	// before installation" holds for skills that shipped already installed (e.g.
	// family-knowledge). A missing/unavailable scanner is logged per-skill and
	// never silently treated as a pass. Skipped when a scanner is configured
	// (staleness gate avoids re-scanning every boot).
	if hbScanner != nil {
		rescanInterval, perr := time.ParseDuration(cfg.SecCheck.RescanInterval)
		if perr != nil {
			log.Printf("[seccheck] invalid rescan_interval %q: %v (defaulting to 168h)", cfg.SecCheck.RescanInterval, perr)
			rescanInterval = 168 * time.Hour
		}
		if serr := reg.ScanAll(context.Background(), rescanInterval); serr != nil {
			log.Printf("⚠️  [seccheck] some skills could not be scanned: %v", serr)
		}
	} else if cfg.SecCheck.Enabled {
		log.Printf("⚠️  [seccheck] scanning enabled but no scanner available; pre-installed skills NOT scanned (installs of new skills will be refused)")
	}

	// Subagent scheduler for spawn_agent dispatching (max 2 concurrent)
	agentScheduler := subagent.NewScheduler(2)

	// Phase 2 — tool result spillover cache. See spec §3.
	// Disabled fall-back: nil cache, agent runs the legacy inline-everything
	// path (vulnerable to overflow on big tool results — the v0.5.9 bug).
	var toolCache *toolcache.Cache
	if cfg.Tools.ToolCache.Enabled || cfg.Tools.WebFetch.Enabled {
		// Auto-enable when web_fetch is on — they are paired features.
		cacheCfg := toolcache.Config{
			DB:         db.SQL(),
			CacheDir:   cfg.Tools.ToolCache.CacheDir,
			TTLDefault: 6 * time.Hour,
			PerUserCap: cfg.Tools.ToolCache.PerUserCapMB * 1024 * 1024,
			TTLByRole:  parseTTLByRole(cfg.Tools.ToolCache.TTLByRole),
		}
		if cacheCfg.PerUserCap == 0 {
			cacheCfg.PerUserCap = 100 * 1024 * 1024 // 100MB default
		}
		tc, err := toolcache.New(cacheCfg)
		if err != nil {
			log.Fatalf("toolcache: %v", err)
		}
		if err := tc.Reconcile(context.Background()); err != nil {
			log.Printf("toolcache reconcile: %v", err)
		}
		interval := 15 * time.Minute
		if cfg.Tools.ToolCache.SweepInterval != "" {
			if d, err := time.ParseDuration(cfg.Tools.ToolCache.SweepInterval); err == nil {
				interval = d
			}
		}
		tc.StartSweeper(interval)
		defer tc.StopSweeper()
		toolCache = tc
		log.Printf("ToolCache: enabled (per-user cap=%dMB, sweep=%s)",
			cacheCfg.PerUserCap/(1024*1024), interval)
	}

	// Builtin tools available to the LLM
	builtinTools := []agentcore.Tool{subagent.SpawnAgentTool(), agent.ResearchStatusTool()}
	registered := []string{"spawn_agent", "research_status"}
	if cfg.Tools.WebFetch.Enabled {
		builtinTools = append(builtinTools, webfetch.Tool(cfg.Tools.WebFetch.AllowedRoles))
		registered = append(registered, "web_fetch")
		if toolCache != nil {
			builtinTools = append(builtinTools, toolcache.Tool(cfg.Tools.WebFetch.AllowedRoles))
			registered = append(registered, "tool_result_more")
		}
	}
	// Phase 3.3 — get_family_state + propose_family_fact are always
	// available; OPA policy already permits them for every role, and the
	// handlers degrade gracefully when the store is nil (tests).
	builtinTools = append(builtinTools, familystate.GetTool(), familystate.ProposeTool())
	registered = append(registered, "get_family_state", "propose_family_fact")

	// Todo tool — always available for all roles; access controlled by policy if needed.
	builtinTools = append(builtinTools, todo.Tool(nil))
	registered = append(registered, "todo")

	// Reminder tool — registered alongside todo; access controlled by tool_policy.rego
	// (parents can set reminders for any family member; children for themselves).
	builtinTools = append(builtinTools, reminder.Tool())
	registered = append(registered, "add_reminder")

	// Recurring reminder tool — same policy surface as add_reminder; the
	// scheduler claims and fires occurrences through the schedule store.
	builtinTools = append(builtinTools, reminder.RecurringTool())
	registered = append(registered, "add_recurring_reminder")

	// Phase 4 — user memory tools (remember/recall/forget) available to all roles.
	builtinTools = append(builtinTools,
		usermemory.RememberDefinition(),
		usermemory.RecallDefinition(),
		usermemory.ForgetDefinition(),
	)
	registered = append(registered, "remember_user_memory", "recall_user_memory", "forget_user_memory")
	// Phase 4.1 — conversation recall (Tier 1): FTS5 keyword search over the
	// user's own message history. Available to all roles; scoping to the
	// caller's own history is enforced server-side in the handler.
	builtinTools = append(builtinTools, convmem.SearchDefinition())
	registered = append(registered, "search_conversations")
	if cfg.Tools.WebSearch.Enabled {
		builtinTools = append(builtinTools, websearch.Tool(cfg.Tools.WebSearch.AllowedRoles))
		registered = append(registered, "web_search")
		// Startup probe: a REAL JSON probe — it issues an actual
		// format=json search request and verifies the response is a usable
		// JSON search payload, so a misconfigured endpoint (e.g. SearXNG
		// answering HTML because format=json is off) is surfaced at startup
		// with an actionable detail instead of at first use as a generic
		// "unavailable." Best-effort: a failed probe does NOT gate startup;
		// the tool fails honestly at call time (classified errors).
		if strings.TrimSpace(cfg.Tools.WebSearch.Endpoint) == "" {
			// Hosted provider (e.g. tavily): no local endpoint to probe.
			log.Printf("web_search: hosted provider %q selected — no local search endpoint to probe at startup", cfg.Tools.WebSearch.Provider)
		} else if wsErr := websearch.ProbeSearchEndpoint(cfg.Tools.WebSearch.Endpoint, probeTimeout); wsErr != nil {
			log.Printf("WARNING: web_search endpoint %s: %v — web_search is enabled and will still attempt searches at runtime, reporting any failure honestly", websearch.SanitizeEndpoint(cfg.Tools.WebSearch.Endpoint), wsErr)
		} else {
			log.Printf("web_search: endpoint %s reachable at startup (JSON search response confirmed)", websearch.SanitizeEndpoint(cfg.Tools.WebSearch.Endpoint))
		}
	}
	// File tools are always available; access is restricted by OPA policy.
	builtinTools = append(builtinTools,
		filetool.FileReadTool(),
		filetool.FileWriteTool(),
		filetool.FileStatTool(),
		filetool.FileListTool(),
	)
	registered = append(registered, "file_read", "file_write", "file_stat", "file_list")
	// File delivery (send_file) — always registered; OPA tool_policy gates
	// the call and the gateway must implement gateway.FileSender (Telegram
	// and Discord today) for the tool to deliver anything.
	builtinTools = append(builtinTools, filesend.Tool())
	registered = append(registered, "send_file")
	var browserPool *browser.Pool
	if cfg.Tools.Browser.Enabled {
		// Pool owns its idle-sweeper goroutine; pass Background and rely on
		// Close (deferred below) to cancel it. A process-wide cancellable
		// ctx exists later in main but Pool boots before the gateway ctx.
		pool, err := browser.NewPool(context.Background(), browser.Config{
			Endpoint:         cfg.Tools.Browser.Endpoint,
			IdleTimeout:      time.Duration(cfg.Tools.Browser.IdleSec) * time.Second,
			SnapshotMaxChars: cfg.Tools.Browser.SnapshotMaxChars,
			StateDir:         cfg.Tools.Browser.StateDir,
		})
		if err != nil {
			log.Fatalf("Browser pool: %v", err)
		}
		defer pool.Close()
		browserPool = pool
		for _, t := range browser.Tools(cfg.Tools.Browser.AllowedRoles) {
			builtinTools = append(builtinTools, t)
			registered = append(registered, strings.TrimPrefix(t.Name, "builtin__"))
		}
		log.Printf("Browser: enabled (endpoint=%s, idle=%ds)", cfg.Tools.Browser.Endpoint, cfg.Tools.Browser.IdleSec)
	}
	log.Printf("Builtin tools: %d registered (%s)", len(builtinTools), strings.Join(registered, ", "))

	// Voice transcription: when enabled, inbound audio attachments (Telegram
	// voice notes, Discord audio clips) are transcribed into text in the
	// router's process() method — BEFORE the router's classifier and policy
	// evaluation — so a spoken request gets exactly the same age/approval
	// gating as a typed one. The router strips the audio attachments after
	// transcribing, so the agent's fallback transcribeAttachments is a no-op
	// in production. When disabled (nil inner), audio attachments produce a
	// visible "voice isn't available" reply — never a silent drop (issue #310).
	//
	// The ReloadableTranscriber is hot-reloadable: the config-watcher calls
	// its ReloadConfig on file change (registered in the reload registry
	// below), so enabling tools.transcription.* takes effect without a restart.
	voiceTranscriber := transcribe.NewReloadable()
	if err := voiceTranscriber.ReloadConfig(cfg); err != nil {
		log.Printf("voice transcription: %v", err)
	}

	// Gateway lifecycle context — shared between the session pool, bots, and
	// agents (for subagent lifetime). Cancelled during graceful shutdown so
	// in-flight research subagents exit cleanly rather than outliving the
	// process. Rooted here, ahead of chatFn, so the closure can capture it.
	gwCtx, gwCancel := context.WithCancel(context.Background())
	defer gwCancel()

	// Chat function for gateway router - combining incoming changes with our multimodal support
	chatFn := func(ctx context.Context, user *config.UserConfig, text string, msgCtx gateway.MsgContext) (string, error) {
		var llmClient llm.Chatter
		switch cfg.LLM.Provider {
		case "claude_cli":
			// claude_cli (Claude 3.5/3.7) is vision-capable by default.
			llmClient = claudecli.New()
		default: // "" or "openai"
			// When a message carries image attachments, route to the
			// vision profile (cfg.LLM.VisionProfile) so a
			// vision-capable model reads the image. If no vision
			// profile is configured, fall back to the per-user endpoint
			// (handy when the main model is itself vision-capable).
			// Text-only messages always use the normal per-user endpoint.
			if len(msgCtx.Attachments) > 0 {
				ep := cfg.VisionEndpointFor(user)
				if textEP := cfg.LLMEndpointFor(user); ep.Model == textEP.Model {
					log.Printf("[chatFn] WARNING: image attachment routed to model %q which may be text-only; set llm.vision_profile to a vision-capable model for image support", ep.Model)
				}
				llmClient = llm.NewClient(ep.BaseURL, ep.Model, ep.APIKey).WithTimeout(ep.Timeout)
			} else {
				ep := cfg.LLMEndpointFor(user)
				llmClient = llm.NewClient(ep.BaseURL, ep.Model, ep.APIKey).WithTimeout(ep.Timeout)
			}
		}
		a, err := agent.NewAgent(user, cfg, llmClient, evaluator, clf, db, agent.AgentDeps{
			Pool: mcpPool,
			// Honor role-specific installed-skill visibility: resolve the
			// inventory fresh per message, limited to the skills permitted
			// for this user's role, so runtime install/enable/disable is
			// reflected without a restart and restricted skills are never
			// surfaced to roles that should not see them.
			Skills:             reg.ResolverFor(user.Role),
			Quarantine:         quarantine,
			Scanner:            hbScanner,
			Scheduler:          agentScheduler,
			BuiltinTools:       builtinTools,
			Gateway:            msgCtx.Gateway,
			Cache:              toolCache,
			BrowserPool:        browserPool,
			MsgContext:         msgCtx,
			SenderRegistry:     senderRegistry,
			FileSenderRegistry: fileSenderRegistry,
			Transcriber:        voiceTranscriber,
			ConfigPath:         *cfgPath,
			LifetimeCtx:        gwCtx,
			Diag:               diagService,
		})
		if err != nil {
			return "", err
		}
		resp, err := a.Chat(ctx, text, nil)
		if err != nil {
			return "", err
		}
		return resp.Content, nil
	}

	// Gateway router
	router := gateway.NewRouter(gwCtx, cfg, identStore, clf, evaluator, db, notifier, chatFn, reg, *cfgPath, voiceTranscriber)

	// Gateway bots
	var gateways []gateway.Gateway
	if cfg.Gateways.Telegram.Enabled && cfg.Gateways.Telegram.Token != "" {
		gateways = append(gateways, telegram.NewWithSandbox(cfg.Gateways.Telegram.Token, sandboxRoot, cfg.Tools.SandboxScope))
		log.Printf("Gateway: Telegram enabled")
	}
	if cfg.Gateways.Discord.Enabled && cfg.Gateways.Discord.Token != "" {
		gateways = append(gateways, discord.NewWithSandbox(cfg.Gateways.Discord.Token, sandboxRoot, cfg.Tools.SandboxScope))
		log.Printf("Gateway: Discord enabled")
	}
	var waBot *whatsapp.Bot
	if cfg.Gateways.WhatsApp.Enabled {
		storePath := cfg.Gateways.WhatsApp.StorePath
		if storePath == "" {
			storePath = filepath.Join(filepath.Dir(cfg.Storage.DBPath), "whatsapp.db")
		}
		bot, err := whatsapp.New(storePath, cfg.Gateways.WhatsApp.TriggerName)
		if err != nil {
			// A broken session store must not take the whole process down;
			// the gateway is skipped and the error is loud in the log.
			log.Printf("Gateway: WhatsApp disabled — %v", err)
		} else {
			waBot = bot
			gateways = append(gateways, waBot)
			log.Printf("Gateway: WhatsApp enabled (session store: %s)", storePath)
		}
	}
	stopGateways := func() {}
	var reminderScheduler *reminder.Scheduler
	// Wire every enabled gateway that can send outbound messages into the
	// agent's sender registry, keyed by gateway name (e.g. "telegram").
	for _, g := range gateways {
		if s, ok := g.(gateway.Sender); ok {
			senderRegistry[g.Name()] = s
		}
		if fs, ok := g.(gateway.FileSender); ok {
			fileSenderRegistry[g.Name()] = fs
		}
	}

	// Reconcile research tasks that were still "running" when the previous
	// process died (issue #557). The in-memory subagent scheduler does not
	// survive restarts, so a running row at or before processStart is
	// orphaned: mark it interrupted with an honest result and best-effort
	// notify the originating conversation, instead of letting the task vanish
	// silently. This runs BEFORE gateway.StartAll so no current-generation
	// "running" row can exist yet, which keeps the inclusive started_at
	// comparison (second granularity) safe even for same-second restarts.
	// Notification runs in a background goroutine rooted at gwCtx so a
	// degraded gateway cannot stall startup (web server, reminder scheduler)
	// for 30s per orphaned task.
	interrupted, reconcileErr := db.ReconcileInterruptedResearch(gwCtx, time.Now(), processStart)
	if reconcileErr != nil {
		log.Printf("Research reconcile: %v", reconcileErr)
	}

	if len(gateways) > 0 {
		stopGateways = gateway.StartAll(gwCtx, gateways, router.Handle)
		log.Printf("Gateways: %d started", len(gateways))
	}

	if len(interrupted) > 0 {
		go func(rows []*store.ResearchStatus) {
			log.Printf("Research reconcile: %d orphaned task(s) marked interrupted", len(rows))
			for _, r := range rows {
				var sendErr error
				if sender, ok := senderRegistry[r.Gateway]; ok && r.ChatID != "" {
					notifyCtx, cancel := context.WithTimeout(gwCtx, 30*time.Second)
					sendErr = sender.Send(notifyCtx, r.ChatID, r.Deliverable)
					cancel()
				} else {
					sendErr = fmt.Errorf("no sender registered for gateway %q", r.Gateway)
				}
				r.Delivered = sendErr == nil
				r.DeliveryErr = ""
				if sendErr != nil {
					r.DeliveryErr = sendErr.Error()
					log.Printf("Research reconcile: notify for %s failed: %v", r.AgentID, sendErr)
				}
				// Targeted delivery-column write-back guarded by
				// status = 'interrupted': a new spawn reusing this id while
				// the send blocks must not be clobbered back to interrupted.
				if err := db.RecordResearchDelivery(gwCtx, r.UserName, r.AgentID, r.Delivered, r.DeliveryErr); err != nil {
					log.Printf("Research reconcile: record delivery for %s: %v", r.AgentID, err)
				}
			}
		}(interrupted)
	}

	// Reminder scheduler — delivers due reminders proactively through the
	// appropriate gateway. Shares the gateway senders registered above into
	// senderRegistry, keyed by gateway name (the same keys the dispatcher
	// uses to look up a Sender at dispatch time).
	reminderDispatcher := reminder.NewDispatcher()
	for name, s := range senderRegistry {
		reminderDispatcher.RegisterSender(name, s)
	}
	reminderScheduler = reminder.NewScheduler(db, reminderDispatcher, 30*time.Second)
	// A reminder that cannot be delivered is never silently lost: its
	// content is recorded in the undelivered-reminder store (queryable via
	// /api/reminders/undelivered) and, when the user is reachable on
	// another gateway, they get a notice there (e.g. a dead Discord
	// channel goes out over Telegram).
	reminderScheduler.SetUndeliveredStore(db)
	// Recurring schedules: the same scheduler tick claims due occurrences and
	// materializes their reminders through the hardened one-shot pipeline
	// (design P1-C/D7). No-op until a schedule exists.
	reminderScheduler.SetRecurrenceStore(db)
	if len(senderRegistry) > 0 {
		reminderScheduler.SetFallback(&reminderFallback{db: db, senders: senderRegistry})
	}
	reminderScheduler.Start(gwCtx)
	reminderScheduler.ReschedulePending(gwCtx)
	log.Printf("Reminder scheduler: started (poll interval 30s)")

	// Memory consolidation ("sleep-time" pass, issue #556). Opt-in via
	// memory.consolidation.enabled. Rooted at gwCtx like the reminder
	// scheduler so it outlives chat turns and stops on shutdown.
	var memConsolidator *usermemory.Consolidator
	if cfg.Memory.Consolidation.Enabled {
		interval := time.Duration(cfg.Memory.Consolidation.IntervalMinutes) * time.Minute
		if interval <= 0 {
			interval = config.DefaultConsolidationInterval
		}
		memConsolidator = usermemory.NewConsolidator(db, interval,
			usermemory.WithChatterFor(func(userName string) (llm.Chatter, error) {
				switch cfg.LLM.Provider {
				case "claude_cli":
					return claudecli.New(), nil
				default:
					u := cfg.GetUser(userName)
					if u == nil {
						return nil, fmt.Errorf("unknown user %q", userName)
					}
					ep := cfg.LLMEndpointFor(u)
					if ep.BaseURL == "" || ep.Model == "" {
						return nil, fmt.Errorf("no LLM endpoint configured")
					}
					return llm.NewClient(ep.BaseURL, ep.Model, ep.APIKey).WithTimeout(ep.Timeout), nil
				}
			}))
		memConsolidator.Start(gwCtx)
		log.Printf("Memory consolidation: started (interval %s)", interval)
	}

	// Session store + credential vault for the web admin auth flow.
	// SessionStore needs the raw *sql.DB underlying store.DB. The vault is
	// keyed off /etc/machine-id (or the platform-specific equivalent); a
	// failure here means the host has no stable identifier — fail fast since
	// nothing in the auth flow can succeed without it.
	sessions := store.NewSessionStore(db.SQL())
	machineID, midErr := credstore.MachineID()
	if midErr != nil {
		log.Fatalf("FATAL [machine-id]: %v", midErr)
	}
	vault, err := credstore.New(machineID)
	if err != nil {
		log.Fatalf("FATAL [secrets]: could not resolve one or more secret references; see the [vault] log lines above for which")
	}

	// Vault-mismatch probe. If a parent_pin row exists but cannot be decrypted
	// with the current machine-bound key, the binary is running on different
	// hardware (or against a copied database). Surface this to the web server
	// so the UI shows the unlock page instead of failing every login with a
	// generic 401. First boot (no PIN row yet) is not a mismatch — the
	// bootstrap wizard handles it.
	startupCtx, startupCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer startupCancel()
	var vaultMismatch bool
	var pinCT []byte
	pinErr := db.SQL().QueryRowContext(startupCtx,
		`SELECT ciphertext FROM vault_secrets WHERE name = 'parent_pin'`).Scan(&pinCT)
	switch {
	case errors.Is(pinErr, sql.ErrNoRows):
		// First boot — no PIN yet; vault is not yet bound.
		vaultMismatch = false
	case pinErr != nil:
		log.Fatalf("reading vault_secrets: %v", pinErr)
	default:
		// PIN exists — try decrypting with the current machine key.
		_, decErr := vault.Decrypt(pinCT)
		switch {
		case decErr == nil:
			vaultMismatch = false
		case errors.Is(decErr, credstore.ErrMachineMismatch):
			vaultMismatch = true
			log.Printf("[WARN] machine fingerprint changed; vault locked; web UI will show unlock page")
		default:
			log.Fatalf("vault decrypt error (possible corruption): %v", decErr)
		}
	}

	// Web server
	srv := web.NewServer(gwCtx, cfg, *cfgPath, db, sessions, vault, identStore, evaluator, clf, notifier, reg, mcpPool)
	srv.SetMCPScanner(hbScanner)
	srv.SetVaultMismatch(vaultMismatch)
	srv.SetMCPSkipped(skippedMCPs)
	srv.SetDiagService(diagService)
	// Surface the scanner state through /api/health so the outcome is
	// unambiguous: when seccheck is enabled but the scanner could not be
	// fetched, the error is no longer only in the log — it is queryable.
	scannerVersion := cfg.SecCheck.ScannerVersion
	if scannerVersion == "" {
		scannerVersion = honeybadger.HoneyBadgerVersion
	}
	var secCheckErrStr string
	if secCheckErr != nil {
		secCheckErrStr = secCheckErr.Error()
	}
	srv.SetSecCheckStatus(web.SecCheckStatus{
		Enabled:   cfg.SecCheck.Enabled,
		Available: hbScanner != nil,
		Version:   scannerVersion,
		Error:     secCheckErrStr,
	})
	httpSrv := &http.Server{
		Addr:         cfg.Server.Addr(),
		Handler:      srv.Handler(),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 10 * time.Minute, // streaming LLM responses
		IdleTimeout:  120 * time.Second,
	}

	// ── Config hot-reload registry ────────────────────────────────────────────
	// The registry replaces the old hand-listed UpdateConfig calls. Each
	// component that can be safely rebuilt at runtime is registered as a
	// Reloader; components that cannot are declared via RequireRestart.
	// When the config file changes, Reload walks every entry and logs the
	// outcome of each — so the operator never sees a blanket "success"
	// for work that was not actually done. See issue #326.
	reloadRegistry := reload.NewRegistry()
	reloadRegistry.Register("router", router)
	reloadRegistry.Register("web-server", srv)
	reloadRegistry.Register("mcp-pool", mcp.ReloadReloader{Pool: mcpPool})
	reloadRegistry.Register("transcriber", voiceTranscriber)
	// Components that are built once at startup and cannot be hot-rebuilt
	// are declared as requiring a restart. This is honest reporting: instead
	// of silently skipping them, the reload log says exactly what needs a
	// restart.
	reloadRegistry.RequireRestart("database", "SQLite connection opened once at startup")
	reloadRegistry.RequireRestart("policy-evaluator", "OPA policies loaded once at startup")
	reloadRegistry.RequireRestart("session-store", "session store opened once at startup")
	reloadRegistry.RequireRestart("credential-vault", "vault bound to machine ID at startup")
	reloadRegistry.RequireRestart("builtin-tools", "tool list snapshot from config; requires restart")
	// skill-registry IS hot-reloadable: the prompt inventory is resolved
	// fresh per message (FAC-42), so a config change to skills.dir,
	// skills.role_enablement, or the seccheck install gate only needs the
	// registry's mutable config swapped.
	reloadRegistry.Register(skillsRegistryComponent, skillbridge.ReloadReloader{Registry: reg})
	reloadRegistry.RequireRestart("reminder-scheduler", "polling interval fixed at startup")
	reloadRegistry.RequireRestart("agent-scheduler", "subagent concurrency cap fixed at startup")
	if cfg.Gateways.Telegram.Enabled && cfg.Gateways.Telegram.Token != "" {
		reloadRegistry.RequireRestart("telegram-gateway", "bots are started once at startup")
	}
	if cfg.Gateways.Discord.Enabled && cfg.Gateways.Discord.Token != "" {
		reloadRegistry.RequireRestart("discord-gateway", "bots are started once at startup")
	}
	if cfg.Gateways.WhatsApp.Enabled {
		reloadRegistry.RequireRestart("whatsapp-gateway", "pairing session and websocket started once at startup")
	}
	if sidecar != nil {
		reloadRegistry.RequireRestart("inference-sidecar", "llama-server started once at startup")
	}
	if browserPool != nil {
		reloadRegistry.RequireRestart("browser-pool", "browser pool sweeper started once at startup")
	}
	if toolCache != nil {
		reloadRegistry.RequireRestart("tool-cache", "cache sweeper started once at startup")
	}

	// Skills directory watcher: hand-placed or edited skill folders take
	// effect at runtime without a restart — the prompt inventory is resolved
	// fresh per message (FAC-42), and this watcher closes the loop on the
	// security side: a debounced rescan scans any new skill folder (ScanAll
	// skips skills with fresh reports), keeping the "scans every skill" claim
	// true for skills dropped in by hand, not just API installs.
	// The watcher is restartable: a config change to skills.dir swaps the
	// registry's root (ReloadReloader above), and Repoint re-points the
	// watcher at the new root — otherwise hand-placed folders in the new
	// root would never be security-scanned.
	// The rescan interval is guarded rather than read straight from cfg:
	// this closure runs on the watcher's goroutine while the config-reload
	// goroutine reassigns cfg, so closing over cfg here would be a data race.
	rescanInterval := newGuardedValue(cfg.SecCheck.RescanInterval)
	rescanSkillsDir := func() {
		if hbScanner != nil {
			interval := 168 * time.Hour
			if d, err := time.ParseDuration(rescanInterval.Get()); err == nil && d > 0 {
				interval = d
			}
			if err := reg.ScanAll(gwCtx, interval); err != nil {
				log.Printf("⚠️  [seccheck] post-change rescan: %v", err)
			}
		}
		skills, err := reg.List()
		if err != nil {
			log.Printf("[skills] directory changed; listing skills: %v", err)
			return
		}
		names := make([]string, 0, len(skills))
		for _, sk := range skills {
			if reg.IsEnabled(sk.Name) {
				names = append(names, sk.Name)
			}
		}
		log.Printf("[skills] directory changed; enabled: %v", names)
	}
	skillsWatcher := reload.NewManagedDirWatcher(gwCtx, cfg.Skills.Dir, reload.DefaultWatchDebounce,
		rescanSkillsDir, func(err error) { log.Printf("[skills] watcher: %v", err) })
	defer skillsWatcher.Close()

	// Set up config file watcher for hot-reload. reloadConfigFromFile is
	// invoked for every coalesced change event — in-place writes AND atomic
	// replacements (temp + rename, which config.Save and most editors use).
	// A raw fsnotify.Write-only loop missed atomic replacements entirely:
	// the save landed on disk, but the running process kept the stale
	// config until restart.
	reloadConfigFromFile := func() error {
		newCfg, err := config.Load(*cfgPath)
		if err != nil {
			log.Printf("Error reloading config: %v", err)
			return err
		}
		// Validate the new config
		if err := newCfg.Validate(); err != nil {
			log.Printf("Invalid config change (could not resolve secret references, keeping current config); see the [vault] log lines above for which")
			return err
		}
		if err := newCfg.LLM.ValidateProvider(); err != nil {
			log.Printf("Invalid LLM provider in config change (keeping current config): %v", err)
			return err
		}
		// Config is valid, run the registry reload loop.
		// The registry walks every registered component and
		// reports the outcome of each. LLM config (endpoints,
		// model, temperature) is read per-message by chatFn
		// from the cfg variable, which we update here so new
		// agents pick up the change.
		log.Printf("Config file changed, reloading configuration...")
		statuses := reloadRegistry.Reload(newCfg)
		cfg = newCfg
		// Refresh the guarded snapshot the skills-watcher goroutine reads.
		rescanInterval.Set(newCfg.SecCheck.RescanInterval)
		// Re-point the skills watcher when skills.dir changed — but only
		// when the registry's reload actually succeeded: Registry.Reload
		// keeps the old root when the new one is unusable, and moving the
		// watcher anyway would desync the two — hand-placed folders in the
		// old root would stop being scanned while the new root's folders
		// were watched but never served.
		if componentReloaded(statuses, skillsRegistryComponent) {
			skillsWatcher.Repoint(newCfg.Skills.Dir)
		}

		// Summarize outcomes
		var reloaded, failed, needsRestart []string
		for _, s := range statuses {
			switch s.Outcome {
			case reload.OutcomeReloaded:
				reloaded = append(reloaded, s.Name)
			case reload.OutcomeFailed:
				failed = append(failed, s.Name)
			case reload.OutcomeRequiresRestart:
				needsRestart = append(needsRestart, s.Name)
			}
		}
		log.Printf("Reload summary: %d reloaded, %d failed, %d requires restart",
			len(reloaded), len(failed), len(needsRestart))
		if len(failed) > 0 {
			log.Printf("  FAILED: %s — config change not applied for these components",
				strings.Join(failed, ", "))
		}
		if len(needsRestart) > 0 {
			log.Printf("  Requires restart: %s", strings.Join(needsRestart, ", "))
		}
		return nil
	}
	configWatcher, err := reload.NewConfigWatcher(*cfgPath, reload.DefaultWatchDebounce)
	if err != nil {
		log.Printf("Failed to create config watcher: %v", err)
	} else {
		defer configWatcher.Close()
		go func() {
			for {
				select {
				case <-gwCtx.Done():
					return
				case <-configWatcher.Events():
					if err := reloadConfigFromFile(); err != nil {
						log.Printf("Error handling config change: %v", err)
					}
				case err, ok := <-configWatcher.Errors():
					if !ok {
						return
					}
					log.Printf("Config watcher error: %v", err)
				}
			}
		}()
	}

	// mDNS removed in v0.5.x — see #110. Use the device IP address.

	// Run a one-shot cleanup of expired web sessions at startup so a long-idle
	// box doesn't carry yesterday's stale rows into today's first request.
	if deleted, err := sessions.DeleteExpired(startupCtx); err != nil {
		log.Printf("[session-cleanup] startup error: %v", err)
	} else if deleted > 0 {
		log.Printf("[session-cleanup] deleted %d expired sessions at startup", deleted)
	}

	// Hourly background sweep. The session middleware filters expired rows on
	// read, so the worst-case effect of a missed tick is a transiently larger
	// table — never an auth bypass. Cancelled on shutdown so the goroutine
	// exits before the process does.
	sessionCleanupCtx, sessionCleanupCancel := context.WithCancel(context.Background())
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-sessionCleanupCtx.Done():
				return
			case <-ticker.C:
				deleted, err := sessions.DeleteExpired(sessionCleanupCtx)
				if err != nil {
					log.Printf("[session-cleanup] error: %v", err)
				} else if deleted > 0 {
					log.Printf("[session-cleanup] deleted %d expired sessions", deleted)
				}
			}
		}
	}()

	// Start
	go func() {
		// DescribeBind renders the "loud default" line: a wildcard bind says
		// explicitly that LAN/remote access is enabled (and where the model
		// lives), loopback says it is loopback-only.
		log.Printf("✅ FamClaw %s up on %s: %s", Version, cfg.Server.Addr(), config.DescribeBind(cfg.Server.Host))
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP server: %v", err)
		}
	}()

	printStartGuide(cfg)

	// Graceful shutdown
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("Shutting down…")
	gwCancel() // stop gateway bots + cancel session pool shutdownCtx
	// Wait for gateway goroutines to exit so they don't outlive the
	// shutdown sequence. Bounded by a timeout so a gateway that ignores
	// context cancellation can't hang the process indefinitely.
	gwStopped := make(chan struct{})
	go func() {
		stopGateways()
		close(gwStopped)
	}()
	select {
	case <-gwStopped:
	case <-time.After(15 * time.Second):
		log.Println("gateway shutdown timed out after 15s")
	}
	if waBot != nil {
		waBot.Close() // release the WhatsApp session-store handle
	}
	router.Shutdown()        // cancel in-flight session processing
	sessionCleanupCancel()   // stop session-cleanup goroutine
	reminderScheduler.Stop() // stop reminder scheduler goroutine
	if memConsolidator != nil {
		memConsolidator.Stop() // stop memory consolidation goroutine
	}

	ctx, cancel2 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel2()
	httpErr, backgroundErr := shutdownWeb(ctx, httpSrv.Shutdown, srv.WaitForBackground)
	if httpErr != nil {
		log.Printf("Shutdown error: %v", httpErr)
	}
	if backgroundErr != nil {
		log.Printf("Waiting for web background work: %v", backgroundErr)
	}
	log.Println("Stopped.")
}

// shutdownMCP bounds the final process shutdown wait. StopAll continues to hold
// its lifecycle fences until transports close, even if the caller stops waiting.
func shutdownMCP(ctx context.Context, stop func()) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		stop()
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func shutdownWeb(ctx context.Context, shutdown, wait func(context.Context) error) (error, error) {
	background := make(chan error, 1)
	go func() { background <- wait(ctx) }()
	httpErr := shutdown(ctx)
	return httpErr, <-background
}

// runSecCheck removed — honeybadger replaces seccheck.
// Use: honeybadger scan <repo-url>

func banner() {
	fmt.Printf(`
  ███████╗ █████╗ ███╗   ███╗ ██████╗██╗      █████╗ ██╗    ██╗
  ██╔════╝██╔══██╗████╗ ████║██╔════╝██║     ██╔══██╗██║    ██║
  █████╗  ███████║██╔████╔██║██║     ██║     ███████║██║ █╗ ██║
  ██╔══╝  ██╔══██║██║╚██╔╝██║██║     ██║     ██╔══██║██║███╗██║
  ██║     ██║  ██║██║ ╚═╝ ██║╚██████╗███████╗██║  ██║╚███╔███╔╝
  ╚═╝     ╚═╝  ╚═╝╚═╝     ╚═╝ ╚═════╝╚══════╝╚═╝  ╚═╝ ╚══╝╚══╝
  Family AI Assistant • Version %s • %s/%s
`, Version, runtime.GOOS, runtime.GOARCH)
}

// printStartGuide renders the boot "open FamClaw on any device" guide.
// LAN URLs come from the machine's detected non-loopback IPv4
// addresses (config.SystemLANIPv4s) so users never have to hunt for
// their IP by hand — the fix for #110, whose .local names don't resolve
// reliably on Windows. The rendering lives in startGuideText so the
// wording is table-tested without touching the network stack.
func printStartGuide(cfg *config.Config) {
	fmt.Print(startGuideText(cfg, config.SystemLANIPv4s()))
}

// startGuideText builds the start-guide banner. A wildcard bind gets one
// 📱 line per detected LAN IP; a specific-interface bind gets that
// interface's URL; a loopback bind (and a wildcard bind with no detected
// IPv4) falls back to the manual "find this device's IP" hint.
func startGuideText(cfg *config.Config, lanIPs []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `
────────────────────────────────────────────────────────
  Open FamClaw on any device on your network:

  🖥️  http://localhost:%d
`, cfg.Server.Port)
	host := cfg.Server.Host
	lanURL := false
	switch {
	case config.IsWildcardHost(host):
		for _, ip := range lanIPs {
			fmt.Fprintf(&b, "  📱 http://%s:%d\n", ip, cfg.Server.Port)
			lanURL = true
		}
	case !config.IsLoopbackHost(host):
		fmt.Fprintf(&b, "  📱 http://%s:%d\n", host, cfg.Server.Port)
		lanURL = true
	}
	if !lanURL {
		fmt.Fprintf(&b, `
  Find this device's IP with:
    Mac:   ipconfig getifaddr en0
    Linux: hostname -I | awk '{print $1}'

  Then open http://<IP>:%d on any device on your LAN.
`, cfg.Server.Port)
	}
	b.WriteString("────────────────────────────────────────────────────────\n")
	return b.String()
}

// maybeGenerateSecret fills an empty server.secret at boot — but only for
// non-wildcard binds. A wildcard bind (0.0.0.0/::, the default) is
// deliberately left without a secret: a randomly generated secret on a
// LAN-reachable server would defeat the P0 control documented in
// docs/SECURITY_MODEL.md, because the operator never chose it and never sees
// it. With the secret left empty, Config.Validate (validateServer) fails the
// boot with an actionable message until the operator sets a real 32+ char
// server.secret or restricts the bind to loopback.
//
// A generated secret lives in memory only; it reaches the config file when
// the server next persists settings (s.writeConfig on a settings save).
func maybeGenerateSecret(cfg *config.Config) {
	if cfg.Server.Secret != "" {
		return
	}
	if config.IsWildcardHost(cfg.Server.Host) {
		return
	}
	cfg.Server.Secret = generateSecret()
	log.Printf("Generated server secret (in memory; persisted to the config file on the next settings save)")
}

func generateSecret() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		log.Fatalf("FATAL: crypto/rand failed: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func must(err error, context string) {
	if err != nil {
		log.Fatalf("FATAL [%s]: %v", context, err)
	}
}

// hasOnlyBuiltinPolicyNames reports whether dir contains exactly the
// filenames of the built-in policies (and nothing else). This is a
// filename-only heuristic — it does not compare file contents — so the
// caller phrases its warning carefully ("same names as", not "mirrors").
func hasOnlyBuiltinPolicyNames(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	regoFiles := make(map[string]bool)
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			return false
		}
		if filepath.Ext(name) == ".rego" {
			regoFiles[name] = true
		}
	}
	builtin := map[string]bool{"decision.rego": true, "tool_policy.rego": true}
	if len(regoFiles) != len(builtin) {
		return false
	}
	for name := range builtin {
		if !regoFiles[name] {
			return false
		}
	}
	return true
}

// parseTTLByRole converts the YAML string-keyed durations to typed
// durations. Unparseable values are skipped silently (the cache falls
// back to Config.TTLDefault for missing roles).
func parseTTLByRole(in map[string]string) map[string]time.Duration {
	if len(in) == 0 {
		// Family-bot defaults when no config block present. See spec §3.
		return map[string]time.Duration{
			"parent":    24 * time.Hour,
			"age_13_17": 6 * time.Hour,
			"age_8_12":  1 * time.Hour,
			"under_8":   30 * time.Minute,
		}
	}
	out := make(map[string]time.Duration, len(in))
	for role, s := range in {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			out[role] = d
		}
	}
	return out
}

// probeTimeout is the deadline for the startup reachability probe. It matches
// the web_search request timeout (config.WebSearchTimeoutDefault, 30s) because
// a self-hosted SearXNG fans out to external engines that can take longer than
// a short health-check window — a too-short probe falsely reports the endpoint
// as "unreachable" when it is merely slow. The probe is best-effort and does
// NOT gate startup.
const probeTimeout = 30 * time.Second

// reminderFallback delivers an undelivered-reminder notice to the user's
// best alternate reachable gateway (e.g. a reminder whose Discord channel is
// dead goes out over Telegram when the user is reachable there). It reuses
// sendmsg's initiable-gateway resolution — a bot cannot start a Telegram
// conversation the user never opened — and skips a candidate that is exactly
// the target the reminder just failed on (same gateway + same chat id),
// taking the next best route when one exists.
type reminderFallback struct {
	db      *store.DB
	senders map[string]gateway.Sender
}

// Deliver implements reminder.Fallback. It returns the gateway used and an
// error when the user cannot be reached on any other channel — in that case
// the undelivered-reminder store carries the content, so nothing is silently
// lost.
func (f *reminderFallback) Deliver(ctx context.Context, r *store.Reminder, text string) (string, error) {
	cands, err := sendmsg.ResolveDestinations(ctx, f.db, r.UserName)
	if err != nil {
		return "", err
	}
	failed := r.ExternalID
	if r.IsGroup && r.GroupID != "" {
		failed = r.GroupID
	}
	var best *sendmsg.Candidate
	var sender gateway.Sender
	for i := range cands {
		c := &cands[i]
		if c.Gateway == r.Gateway && c.ExternalID == failed {
			continue // the target that just failed; take the next route
		}
		s, ok := f.senders[c.Gateway]
		if !ok {
			continue // linked on a gateway this deployment does not run
		}
		best, sender = c, s
		break
	}
	if best == nil {
		return "", fmt.Errorf("no alternate reachable gateway for %s", r.UserName)
	}
	deadline, cancel := context.WithTimeout(ctx, sendmsg.SendTimeout)
	defer cancel()
	if err := sender.Send(deadline, best.ExternalID, text); err != nil {
		return "", fmt.Errorf("sending undelivered-reminder notice to %s via %s: %w", r.UserName, best.Gateway, notify.RedactWebhookURLInError(err))
	}
	return best.Gateway, nil
}
