// Package mcp provides MCP client management for FamClaw skill tool servers.
// Supports stdio, HTTP (StreamableHTTP), and SSE transports via mcp-go.
package mcp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"sort"
	"sync"
	"unicode/utf8"

	"time"

	"github.com/elastic/go-seccomp-bpf"
	syscall "github.com/landlock-lsm/go-landlock/landlock/syscall"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/diag"
)

// Client wraps an mcp-go client for any transport (stdio, HTTP, SSE).
type Client struct {
	name          string
	transportType string // stdio | http | sse | inprocess (test only)
	cfg           config.MCPServerConfig
	SandboxRoot   string // sandbox root for file operations
	// Sandbox == true means this stdio client MUST launch through the
	// landlock+seccomp sandbox launcher (and Pool.StartAll has already
	// verified kernel support). When false, the launcher is skipped —
	// either because the operator set Tools.Sandbox.Enabled=false
	// (explicit opt-out) or because the per-server config did not pick
	// the stdio sandbox path.
	Sandbox bool
	// AllowUnconfined == true means this client will allow running without
	// OS sandboxing when kernel support is missing. This is an explicit opt-in
	// for platforms like macOS that lack landlock/seccomp, with a loud warning.
	AllowUnconfined bool
	stderrCapture   *stderrCapture    // child stderr tail for diagnosis (nil for non-stdio)
	env             map[string]string // per-skill credential env vars
	mu              sync.Mutex
	// startGate is retained across stop/restart generations: replacing it could
	// let a new start overlap a previous start that still owns its token.
	startGate      chan struct{}
	inner          client.MCPClient
	lifetime       context.Context
	cancelLifetime context.CancelFunc
	tools          []mcp.Tool
	closed         bool
	ready          bool
	generation     uint64
	// discoveryErr records the most recent tools/list failure. Transport
	// readiness and tool discovery are separate signals: a ready client
	// whose discovery failed serves zero tools, and callers must be able
	// to tell that apart from a healthy server that simply has no tools.
	// Nil after a successful discovery or a detach.
	discoveryErr error
}

// checkLandlockSupport returns true if Landlock is supported on the current system
func checkLandlockSupport() bool {
	// Try to get the Landlock ABI version - returns error if not supported
	_, err := syscall.LandlockGetABIVersion()
	return err == nil
}

// checkSeccompSupport returns true if seccomp is supported on the current system
func checkSeccompSupport() bool {
	return seccomp.Supported()
}

// NewTransportClient creates an MCP client from config.
// Transport is auto-detected from fields if not set explicitly:
//   - command present → stdio
//   - url present → http
//
// sandboxEnabled mirrors the pool-level Sandbox flag (Tools.Sandbox.Enabled
// in config). It is recorded on the client so Start() can refuse to launch
// when kernel support is missing, instead of silently downgrading to an
// unsandboxed process.
func NewTransportClient(name string, cfg config.MCPServerConfig, sandboxRoot string, sandboxEnabled bool, allowUnconfined bool) *Client {
	t := cfg.Transport
	if t == "" {
		if cfg.Command != "" {
			t = "stdio"
		} else if cfg.URL != "" {
			t = "http"
		}
	}
	c := &Client{
		name:            name,
		transportType:   t,
		cfg:             cfg,
		SandboxRoot:     sandboxRoot,
		Sandbox:         sandboxEnabled,
		AllowUnconfined: allowUnconfined,
	}
	if t == "stdio" {
		c.stderrCapture = stderrWriterForServer()
	}
	return c
}

// Start connects to the MCP server and performs the initialize handshake.
// For stdio: spawns the process. For HTTP/SSE: connects to the remote server.
func (c *Client) Start(ctx context.Context) error {
	return c.start(ctx, true)
}

// start serializes handshakes while allowing Stop to detach concurrently.
func (c *Client) start(ctx context.Context, reopen bool) error {
	c.mu.Lock()
	if c.inner != nil && c.ready {
		err := ctx.Err()
		c.mu.Unlock()
		return err
	}
	c.mu.Unlock()

	startCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	c.mu.Lock()
	generation := c.generation
	if c.startGate == nil {
		c.startGate = make(chan struct{}, 1)
		c.startGate <- struct{}{}
	}
	gate := c.startGate
	c.mu.Unlock()
	select {
	case <-startCtx.Done():
		return startCtx.Err()
	case <-gate:
	}
	defer func() { gate <- struct{}{} }()
	c.mu.Lock()
	if err := startCtx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	if c.generation != generation {
		c.mu.Unlock()
		return errClientStopped
	}
	if c.inner != nil && c.ready {
		c.mu.Unlock()
		return nil
	}
	if c.closed && !reopen {
		c.mu.Unlock()
		return errClientStopped
	}
	c.closed = false
	c.mu.Unlock()

	var inner client.MCPClient
	var err error

	switch c.transportType {
	case "stdio":
		// A restarted generation gets a fresh stderr ring: mcp-go's stderr
		// mirror goroutine is not synchronously joined when the transport
		// closes, so clearing a shared ring in place would let the dying
		// generation's late writes mix into the new tail. Swapping in a new
		// capture orphans the previous generation's writer instead.
		tail := c.rotateStderrCapture()
		// Build a minimal environment: base allowlist + skill-declared vars +
		// per-skill credentials.  Never passes os.Environ() — a skill inherits
		// only the variables explicitly named in its allowlist (or the base set
		// if the skill declares none), plus its own injected credentials.
		credentials := make(map[string]string, len(c.env)+len(c.cfg.Env))
		for key, value := range c.env {
			credentials[key] = value
		}
		for key, value := range c.cfg.Env {
			// Defence in depth: ValidateMCPServer already rejects blocked
			// keys in cfg.Env at registration; filter again here so a
			// directly-constructed client can never forward them. Per-skill
			// credentials (c.env) are filtered inside BuildAllowlist against
			// the platform-secret list only.
			if envKeyBlocked(key) {
				continue
			}
			credentials[key] = value
		}
		allowlist := BuildAllowlist(credentials)
		var opts []transport.StdioOption
		// Sandbox decision: when the deployment enabled Tools.Sandbox the
		// stdio server must launch through the landlock+seccomp launcher.
		// Pool.StartAll already verified kernel support at boot and
		// refused to start if either was missing; this per-call check is
		// defence-in-depth so a misconfigured pool cannot silently fall
		// back to an unsandboxed subprocess.
		if c.Sandbox {
			if c.SandboxRoot == "" {
				return fmt.Errorf("sandbox root not set for sandboxed MCP server %q", c.name)
			}
			landlockOK := checkLandlockSupport()
			seccompOK := checkSeccompSupport()
			if !landlockOK || !seccompOK {
				if !c.AllowUnconfined {
					return fmt.Errorf("kernel lacks required sandboxing support (landlock=%v, seccomp=%v); refusing to launch MCP server %q unsandboxed (set tools.sandbox.allow_unconfined=true to allow as explicit opt-in)",
						landlockOK, seccompOK, c.name)
				}
				log.Printf("⚠️  kernel lacks required sandboxing support (landlock=%v, seccomp=%v) but tools.sandbox.allow_unconfined=true — launching MCP server %q without OS sandboxing (EXPLICIT OPT-IN, NOT RECOMMENDED FOR PRODUCTION)",
					landlockOK, seccompOK, c.name)
				// Skip adding sandbox launcher - fall through to default mcp-go exec
			} else {
				opts = append(opts, transport.WithCommandFunc(func(ctx context.Context, command string, env []string, args []string) (*exec.Cmd, error) {
					launcherArgs := []string{
						"-sandbox-launcher",
						"--sandbox-root", c.SandboxRoot,
						"--",
						command,
					}
					launcherArgs = append(launcherArgs, args...)

					cmd := exec.CommandContext(ctx, os.Args[0], launcherArgs...)
					// Build environment: base allowlist + skill-declared vars + per-skill credentials
					cmd.Env = env
					return cmd, nil
				}))
			}
		}
		// Tools.Sandbox.Enabled=false branch: the sandbox launcher is
		// skipped and the subprocess is started without landlock/seccomp
		// (operator explicitly opted out). We do NOT add WithCommandFunc,
		// so mcp-go falls back to its default exec path.
		// Forward the child stderr so transport-closed-during-initialize
		// failures are diagnosable (a silently exited child previously left only
		// "MCP initialize" in the log). Does not alter framing: stdout remains
		// the only protocol stream.
		opts = append(opts, transport.WithCommandStderrWriter(tail))
		inner, err = client.NewStdioMCPClientWithOptions(c.cfg.Command, allowlist, c.cfg.Args, opts...)
	case "http":
		var opts []transport.StreamableHTTPCOption
		if len(c.cfg.Headers) > 0 {
			opts = append(opts, transport.WithHTTPHeaders(c.cfg.Headers))
		}
		inner, err = client.NewStreamableHttpClient(c.cfg.URL, opts...)
	case "sse":
		var opts []transport.ClientOption
		if len(c.cfg.Headers) > 0 {
			opts = append(opts, transport.WithHeaders(c.cfg.Headers))
		}
		inner, err = client.NewSSEMCPClient(c.cfg.URL, opts...)
	default:
		return fmt.Errorf("unknown MCP transport %q for server %q", c.transportType, c.name)
	}
	if err != nil {
		return fmt.Errorf("creating MCP client %q (%s): %w", c.name, c.transportType, err)
	}
	// inner remains locally owned until publication under c.mu. On a failed
	// generation check, Stop cannot have detached or closed this transport.
	c.mu.Lock()
	if c.closed || c.generation != generation {
		c.mu.Unlock()
		inner.Close()
		return errClientStopped
	}
	lifetime, cancelLifetime := context.WithCancel(context.Background())
	c.inner = inner
	c.lifetime = lifetime
	c.cancelLifetime = cancelLifetime
	c.mu.Unlock()

	// Keep ownership until startup is ready. On an unexpected unwind, close
	// only this still-attached transport before releasing the startup gate.
	ready := false
	defer func() {
		if !ready {
			c.closeUnready(inner)
		}
	}()

	// SSE keeps its stream on the Start context after initialization. Bind it
	// to this transport's lifetime while allowing startup cancellation.
	stopStartupCancel := context.AfterFunc(startCtx, cancelLifetime)
	defer stopStartupCancel()
	if c.transportType == "sse" {
		starter, ok := inner.(interface{ Start(context.Context) error })
		if !ok {
			return fmt.Errorf("MCP transport %q does not support startup", c.name)
		}
		if err := starter.Start(lifetime); err != nil {
			if ctxErr := startCtx.Err(); ctxErr != nil {
				return fmt.Errorf("starting MCP transport %q: %w", c.name, ctxErr)
			}
			return fmt.Errorf("starting MCP transport %q: %w", c.name, err)
		}
	}

	// Initialize handshake
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "famclaw", Version: "1.0.0"}

	_, err = inner.Initialize(startCtx, initReq)
	if err != nil {
		return fmt.Errorf("MCP initialize %q: %w", c.name, err)
	}

	// List available tools
	toolsResult, err := inner.ListTools(startCtx, mcp.ListToolsRequest{})
	stopStartupCancel()
	if err := startCtx.Err(); err != nil {
		return err
	}
	if err := c.completeStartup(inner, generation, toolsResult, err); err != nil {
		return err
	}
	ready = true
	return nil
}

// completeStartup releases c.mu before the caller's startup cleanup can run.
func (c *Client) completeStartup(inner client.MCPClient, generation uint64, toolsResult *mcp.ListToolsResult, listErr error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inner != inner || c.closed || c.generation != generation {
		return errClientStopped
	}
	if listErr != nil {
		// Discovery failure is recorded, not swallowed: the transport is
		// ready, but callers must be able to see that tool discovery
		// failed (DiscoveryError) instead of mistaking the empty tool
		// list for a healthy server with no tools.
		c.discoveryErr = listErr
		log.Printf("[mcp] tools/list failed for %q: %s", c.name, diag.RedactError(listErr))
	} else {
		c.tools = toolsResult.Tools
		c.discoveryErr = nil
	}
	c.ready = true
	return nil
}

// DiscoveryError returns the tools/list failure recorded during the most
// recent startup, or nil when discovery succeeded. A non-nil result means
// the transport is attached but this server's tools could not be listed;
// cached tools (if any) are retained and no new tools were discovered.
func (c *Client) DiscoveryError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.discoveryErr
}

var errClientStopped = fmt.Errorf("MCP client stopped")

// stderrTail returns the child stderr capture for a stdio transport, or nil
// for non-stdio transports / unstarted clients. Used by Pool.ServerStates to
// surface child-side errors when an initialize handshake fails.
func (c *Client) stderrTail() *stderrCapture {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stderrCapture
}

// rotateStderrCapture installs a fresh stderr ring for a restarting stdio
// generation and returns it for the new transport's stderr writer. The
// previous generation's writer pointer stays valid for its in-flight drain
// goroutine, but its ring is no longer read: clearing a shared ring in place
// would let the dying generation's late writes mix into the new tail.
func (c *Client) rotateStderrCapture() *stderrCapture {
	next := &stderrCapture{}
	c.mu.Lock()
	c.stderrCapture = next
	c.mu.Unlock()
	return next
}

// started reports whether a transport is currently attached.
func (c *Client) started() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.inner != nil && c.ready
}

// CallTool invokes a tool on the MCP server using a stable transport snapshot.
func (c *Client) CallTool(ctx context.Context, name string, args map[string]any) (*mcp.CallToolResult, error) {
	if err := c.start(ctx, true); err != nil {
		return nil, err
	}
	c.mu.Lock()
	inner := c.inner
	lifetime := c.lifetime
	c.mu.Unlock()
	if inner == nil {
		return nil, errClientStopped
	}
	callCtx := ctx
	if lifetime != nil {
		if err := lifetime.Err(); err != nil {
			return nil, errClientStopped
		}
		var cancel context.CancelFunc
		callCtx, cancel = context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(lifetime, cancel)
		defer stop()
		if lifetime.Err() != nil {
			return nil, errClientStopped
		}
	}
	req := mcp.CallToolRequest{}
	req.Params.Name = name
	req.Params.Arguments = args
	result, err := inner.CallTool(callCtx, req)
	if err != nil {
		return nil, fmt.Errorf("calling tool %q on %q: %w", name, c.name, err)
	}
	return result, nil
}

// Tools returns a snapshot of the available tools.
func (c *Client) Tools() []mcp.Tool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]mcp.Tool(nil), c.tools...)
}

// Liveness is the result of an active reachability probe against a running
// MCP server. A server whose process is up but whose protocol endpoint does
// not answer is NOT serving tools, so lifecycle state alone ("started") must
// never be reported as proof of tool access.
type Liveness struct {
	// Responding is true only when the protocol endpoint answered within the
	// probe timeout.
	Responding bool
	// Tools is the cached tool count from the last successful list, not a
	// count enumerated by this probe (ping does not return a tool list).
	Tools int
	// Err is the probe failure, empty when Responding is true.
	Err string
}

// Probe asks the attached server whether it is actually answering, by
// performing a protocol round trip (initialize is already established, so
// this exercises the live transport rather than process liveness). It
// returns Responding=false when no transport is attached, when the call
// errors, or when it does not answer within timeout.
//
// Probe never mutates cached tool state or the transport generation, so a
// failed probe cannot retire a healthy transport.
func (c *Client) Probe(ctx context.Context, timeout time.Duration) Liveness {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	c.mu.Lock()
	inner, ready := c.inner, c.ready
	c.mu.Unlock()
	if inner == nil || !ready {
		return Liveness{Err: "no transport attached (server is not running)"}
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tools := len(c.Tools())
	if err := inner.Ping(probeCtx); err != nil {
		switch {
		case ctx.Err() != nil:
			return Liveness{Tools: tools, Err: fmt.Sprintf("probe cancelled: %v", err)}
		case errors.Is(probeCtx.Err(), context.DeadlineExceeded):
			return Liveness{Tools: tools, Err: fmt.Sprintf("probe timed out after %s: %v", timeout, err)}
		default:
			return Liveness{Tools: tools, Err: err.Error()}
		}
	}
	return Liveness{Responding: true, Tools: tools}
}

// closeUnready closes an interrupted startup only while it still owns it.
func (c *Client) closeUnready(inner client.MCPClient) {
	c.mu.Lock()
	owned := c.inner == inner
	if owned {
		c.inner = nil
		c.ready = false
		if c.cancelLifetime != nil {
			c.cancelLifetime()
		}
		c.lifetime = nil
		c.cancelLifetime = nil
	}
	c.mu.Unlock()
	if owned {
		_ = inner.Close()
	}
}

// stderrWriterForServer returns an io.Writer that captures a stdio MCP server's
// stderr for diagnosis. mcp-go's stdio transport drains stderr continuously
// (default io.Discard) so a full OS pipe can never deadlock the child; the
// transport-closed-during-initialize failure observed in Dec 2026 can leave
// operators with only "MCP initialize" and no child-side trace. Capturing
// here does not change transport framing. stdout remains the only protocol
// stream; it only makes a crashed/exited child's stderr available to Pool
// health diagnostics. The writer is concurrency-safe.
func stderrWriterForServer() *stderrCapture {
	return &stderrCapture{}
}

// stderrCapture keeps the tail of a child process's stderr in a bounded ring so
// a chatty/hung child cannot grow memory without bound. The ring is a true
// circular buffer (head index + wrap over fixed slots), so a steady-state write
// is O(1) and never shifts entries; the evicted oldest line is overwritten in
// place, releasing its string.
type stderrCapture struct {
	mu sync.Mutex
	// ring holds maxStderrLines fixed slots, allocated lazily on first write.
	// nil until the first line arrives so silent children pay nothing.
	ring []string
	// head is the index of the oldest line (next write slot once full).
	head int
	// count is the number of lines stored so far, capped at maxStderrLines.
	count int
}

const (
	// maxStderrLines bounds the ring so a chatty child cannot grow memory
	// without bound.
	maxStderrLines = 256
	// maxStderrLineLen caps a single captured line so one huge line cannot
	// dominate the tail; longer lines are truncated at a rune boundary.
	maxStderrLineLen = 4096
	// truncatedMarker flags a line that exceeded maxStderrLineLen, so an
	// operator reading the tail knows it is partial rather than verbatim.
	truncatedMarker = "…(truncated)"
)

func (w *stderrCapture) Write(p []byte) (int, error) {
	n := len(p)
	w.mu.Lock()
	defer w.mu.Unlock()
	for len(p) > 0 {
		// Scan line by line instead of Split, so a write carrying megabytes of
		// stderr costs one pass over the caller's buffer rather than a second
		// full copy of every line.
		line := p
		if i := bytes.IndexByte(line, '\n'); i >= 0 {
			line, p = line[:i], line[i+1:]
		} else {
			p = nil
		}
		if len(line) == 0 {
			continue
		}
		if len(line) > maxStderrLineLen {
			cut := maxStderrLineLen
			for cut > 0 && !utf8.RuneStart(line[cut]) {
				cut--
			}
			// Copy into a fresh slice: line still aliases the caller's write
			// buffer, which must not be mutated in place.
			line = []byte(string(line[:cut]) + truncatedMarker)
		}
		if w.ring == nil {
			w.ring = make([]string, maxStderrLines)
		}
		// Filling: store into the next free slot. Full: overwrite ring[head]
		// in place and advance, evicting the oldest line. Either way a write
		// is one string assignment — O(1), never a memmove of the ring.
		if w.count < maxStderrLines {
			w.ring[w.count] = string(line)
			w.count++
		} else {
			w.ring[w.head] = string(line)
			w.head = (w.head + 1) % maxStderrLines
		}
	}
	return n, nil
}

// snapshot returns a copy of the captured stderr tail, oldest line first.
// Concurrency-safe.
func (w *stderrCapture) snapshot() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.count == 0 {
		return nil
	}
	out := make([]string, 0, w.count)
	if w.count < maxStderrLines {
		return append(out, w.ring[:w.count]...)
	}
	// Full ring: the oldest line sits at head; copy in rotation order so the
	// snapshot reads chronologically.
	out = append(out, w.ring[w.head:]...)
	return append(out, w.ring[:w.head]...)
}

// detach atomically prevents further use of this transport; Close may block.
func (c *Client) detach() client.MCPClient {
	c.mu.Lock()
	defer c.mu.Unlock()
	inner := c.inner
	if c.cancelLifetime != nil {
		c.cancelLifetime()
	}
	c.inner = nil
	c.lifetime = nil
	c.cancelLifetime = nil
	c.ready = false
	c.closed = true
	c.discoveryErr = nil
	c.generation++
	return inner
}

// Stop terminates the currently attached transport.
func (c *Client) Stop() {
	if inner := c.detach(); inner != nil {
		inner.Close()
	}
}

// baseAllowlist is the minimal set of environment variables every subprocess
// receives.  No secrets live in this list.
var baseAllowlist = []string{"HOME", "LANG", "PATH", "TZ"}

// envKeyBlocked reports whether name is a blocked environment variable.
// It delegates to config so config-time validation and runtime filtering share
// exactly the same security policy.
func envKeyBlocked(name string) bool {
	return config.IsBlockedMCPEnvKey(name)
}

// credKeyBlocked reports whether name is a FamClaw/platform secret that must
// never reach an MCP child, even when explicitly configured under
// skills.credentials.<server>. Unlike envKeyBlocked (which also blocks any
// *_TOKEN key from the inherited host environment), per-skill service tokens
// configured by the operator — e.g. TRELLO_TOKEN — are that skill's own
// credential and are allowed through.
func credKeyBlocked(name string) bool {
	return config.IsPlatformSecretEnvKey(name)
}

// BuildAllowlist returns an env []string for os/exec that contains only the
// permitted variables from the current process environment, plus any
// per-skill credential values from credKeys.  The result is sorted for
// deterministic ordering (helps tests).
//
// Exported so the sandbox launcher (cmd/famclaw/main.go) can produce the
// same minimal environment it forwards to syscall.Exec — without the
// launcher having to import os/env-parsing logic of its own.
//
// Two-tier secret policy (see config.IsBlockedMCPEnvKey /
// config.IsPlatformSecretEnvKey):
//   - Inherited host vars: only baseAllowlist non-secret names are read, and
//     each is re-checked with the strict blocklist, so host secrets (FAMCLAW_*,
//     *_BOT_TOKEN, *_TOKEN, LLM_API_KEY, ...) can never leak.
//   - credKeys: operator-configured per-skill credentials pass through unless
//     they name a platform secret (FAMCLAW_*, *_BOT_TOKEN, GITHUB_TOKEN, ...),
//     which stays blocked everywhere.
func BuildAllowlist(credKeys map[string]string) []string {
	var result []string
	for _, n := range baseAllowlist {
		if v, ok := os.LookupEnv(n); ok && !envKeyBlocked(n) {
			result = append(result, n+"="+v)
		}
	}
	// Credential keys come after base vars so they can override.
	var credNames []string
	for k := range credKeys {
		credNames = append(credNames, k)
	}
	sort.Strings(credNames)
	for _, n := range credNames {
		v := credKeys[n]
		if v != "" && !credKeyBlocked(n) {
			result = append(result, n+"="+v)
		}
	}
	return result
}

// ChildEnv returns the environment slice that a stdio MCP subprocess is
// launched with for the given credential map. It is the single source of
// truth shared by Client.start and its tests, so a test asserting that
// configured credentials reach the child exercises the same code path
// production uses.
func ChildEnv(creds map[string]string) []string {
	return BuildAllowlist(creds)
}

// buildAllowlist is the unexported form kept for backward-compatible
// callers within the package.
func buildAllowlist(credKeys map[string]string) []string {
	return BuildAllowlist(credKeys)
}
