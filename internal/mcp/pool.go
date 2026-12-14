package mcp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/diag"
)

// MaxToolCallIterations is the hard limit for tool-call loops in the agent
// pipeline. Bounds the number of times the LLM can request a tool followed
// by another tool in a single turn — prevents runaway behavior when an MCP
// server keeps returning calls indefinitely.
const MaxToolCallIterations = 10

// Pool manages multiple MCP clients (one per server), with lazy start and auto-restart.
type Pool struct {
	clients     map[string]*managedClient // server name + tool name → client
	mu          sync.RWMutex
	reloadMu    sync.Mutex
	configMu    sync.Mutex
	lifecycles  map[string]*serverLifecycle
	SandboxRoot string
	// Sandbox == true means every stdio MCP server is **required** to be
	// launched inside the sandbox-restricted child process (landlock +
	// seccomp). When true, the pool also performs a one-shot probe of
	// kernel support at StartAll time; if the running kernel lacks
	// landlock or seccomp the pool refuses to start any MCP server
	// (fail-closed). Operators who explicitly want to run unconfined
	// MCP subprocesses must set Tools.Sandbox.Enabled=false in config
	// — the default is true (secure-by-default).
	Sandbox bool
	// AllowUnconfined == true means the pool will allow running MCP
	// servers without OS sandboxing when kernel support is missing.
	// This is an explicit opt-in for platforms like macOS that lack
	// landlock/seccomp, with a loud warning at startup.
	AllowUnconfined bool
	// callTracer, when set, receives every MCP tool-call outcome for
	// self-diagnostics (internal/diag.Tracer). Guarded by mu.
	callTracer CallTracer
}

// CallTracer records MCP tool-call outcomes for the self-diagnostics
// surface. The pool depends only on this interface; the concrete tracer
// lives in internal/diag (which the pool must not import).
type CallTracer interface {
	RecordMCPCall(server, tool string, duration time.Duration, err error)
}

// SetCallTracer installs the optional diagnostics tracer. Safe to call
// before or after servers start; nil disables tracing.
func (p *Pool) SetCallTracer(t CallTracer) {
	p.mu.Lock()
	p.callTracer = t
	p.mu.Unlock()
}

// traceCall forwards one call outcome to the tracer, if installed.
// Tracing must never affect the call path: any panic-free nil check is
// all this does. Outcomes caused by the CALLER's own context (turn abort,
// client disconnect, per-turn deadline) are not MCP-server failures: they
// are not traced, so a healthy server never accumulates a false
// consecutive-failure run. Genuine server errors under a live caller
// context are traced as usual.
func (p *Pool) traceCall(ctx context.Context, server, tool string, d time.Duration, err error) {
	if err != nil && ctx != nil && ctx.Err() != nil &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return
	}
	p.mu.RLock()
	t := p.callTracer
	p.mu.RUnlock()
	if t != nil {
		t.RecordMCPCall(server, tool, d, err)
	}
}

// serverLifecycle prevents a replacement start while a prior transport closes.
// It is keyed by server name so removal and re-addition retain the fence.
type serverLifecycle struct {
	mu      sync.Mutex
	closing chan struct{}
	starts  int
	closes  int
}

// begin reserves a start without retaining the lifecycle mutex on return.
func (l *serverLifecycle) begin(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for {
		l.mu.Lock()
		if l.closing == nil {
			l.starts++
			l.mu.Unlock()
			return nil
		}
		done := l.closing
		l.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
func (l *serverLifecycle) finishStart() { l.mu.Lock(); l.starts--; l.finishLocked(); l.mu.Unlock() }
func (l *serverLifecycle) finishLocked() {
	if l.closing != nil && l.starts == 0 && l.closes == 0 {
		close(l.closing)
		l.closing = nil
	}
}

// lifecycle accesses the lifecycle map; the caller must hold p.mu for writing
// or otherwise have exclusive access to the pool.
func (p *Pool) lifecycle(name string) *serverLifecycle {
	if p.lifecycles == nil {
		p.lifecycles = make(map[string]*serverLifecycle)
	}
	if p.lifecycles[name] == nil {
		p.lifecycles[name] = &serverLifecycle{}
	}
	return p.lifecycles[name]
}

type closingTransport struct {
	inner interface{ Close() error }
	life  *serverLifecycle
}

func closeRetiredTransport(t closingTransport) {
	if t.inner.Close() != nil {
		log.Print("[mcp-pool] transport close failed")
	}
	t.life.mu.Lock()
	t.life.closes--
	t.life.finishLocked()
	t.life.mu.Unlock()
}

// UpdateFromConfig synchronizes the pool's MCP servers with the provided configuration.
// It adds new servers, updates existing ones that have changed, and removes servers
// that are no longer present in the configuration. It returns names that need a start.
func (p *Pool) UpdateFromConfig(servers map[string]config.MCPServerConfig, credentials map[string]map[string]string) []string {
	changed, _ := p.updateFromConfig(servers, credentials, false)
	return changed
}

// ErrReloadBusy indicates that the reload did not acquire a required lifecycle
// or client lock. The caller may retry after the in-flight operation finishes.
var ErrReloadBusy = errors.New("mcp reload busy; retry later")

func (p *Pool) updateFromConfig(servers map[string]config.MCPServerConfig, credentials map[string]map[string]string, failFast bool) ([]string, error) {
	if failFast {
		if !p.configMu.TryLock() {
			return nil, ErrReloadBusy
		}
	} else {
		p.configMu.Lock()
	}
	defer p.configMu.Unlock()
	var reserved []*serverLifecycle
	owned := make(map[*serverLifecycle]bool)
	var locked map[*managedClient]bool
	for {
		if failFast {
			if !p.mu.TryLock() {
				return nil, ErrReloadBusy
			}
		} else {
			p.mu.Lock()
		}
		var wait <-chan struct{}
		busyLifecycle := false
		for name, lifecycle := range p.lifecycles {
			old := p.clients[name]
			if old != nil && old.name != name {
				old = nil
			}
			cfg, exists := servers[name]
			affected := old == nil && exists && !cfg.Disabled
			if old != nil && old.name == name {
				affected = !exists || cfg.Disabled || old.cfg.Transport != cfg.Transport || old.cfg.Command != cfg.Command || !sliceEqual(old.cfg.Args, cfg.Args) || old.cfg.URL != cfg.URL || !mapEqual(old.cfg.Headers, cfg.Headers) || !mapEqual(old.env, credentials[name])
			}
			if !affected {
				continue
			}
			if owned[lifecycle] {
				continue
			}
			lifecycle.mu.Lock()
			if lifecycle.closing != nil {
				wait = lifecycle.closing
			} else if lifecycle.starts > 0 {
				if failFast {
					busyLifecycle = true
					lifecycle.mu.Unlock()
					break
				}
				// No close is reserved here. Start and close completion signal
				// when both counts reach zero; this update then retries.
				lifecycle.closing = make(chan struct{})
				wait = lifecycle.closing
			} else {
				lifecycle.closing = make(chan struct{})
				lifecycle.closes++
				reserved = append(reserved, lifecycle)
				owned[lifecycle] = true
			}
			lifecycle.mu.Unlock()
			if wait != nil {
				break
			}
		}
		var busy *managedClient
		locked = make(map[*managedClient]bool)
		if wait == nil && !busyLifecycle {
			var affected []*managedClient
			for name, mc := range p.clients {
				if mc == nil || mc.name != name {
					continue
				}
				cfg, exists := servers[name]
				if exists && !cfg.Disabled && mc.cfg.Transport == cfg.Transport && mc.cfg.Command == cfg.Command && sliceEqual(mc.cfg.Args, cfg.Args) && mc.cfg.URL == cfg.URL && mapEqual(mc.cfg.Headers, cfg.Headers) && mapEqual(mc.env, credentials[name]) {
					continue
				}
				affected = append(affected, mc)
			}
			locked, busy = tryLockManagedClients(affected)
			if busy == nil {
				// Keep p.mu write-locked for the map updates below.
				break
			}
		}
		for mc := range locked {
			mc.mu.Unlock()
		}
		if failFast {
			for _, lifecycle := range reserved {
				lifecycle.mu.Lock()
				lifecycle.closes--
				lifecycle.finishLocked()
				lifecycle.mu.Unlock()
			}
			p.mu.Unlock()
			return nil, ErrReloadBusy
		}
		p.mu.Unlock()
		if wait != nil {
			<-wait
		} else {
			// Wait without the pool lock, then recompute against current state.
			busy.mu.Lock()
			busy.mu.Unlock()
		}
	}
	changed := make([]string, 0)
	var transports []closingTransport
	// Release the managed-client mutex before acquiring the lifecycle mutex.
	retire := func(mc *managedClient) {
		inner := mc.retire()
		mc.mu.Unlock()
		delete(locked, mc)
		if inner == nil {
			return
		}
		life := p.lifecycle(mc.name)
		life.mu.Lock()
		if life.closing == nil {
			life.closing = make(chan struct{})
		}
		life.closes++
		life.mu.Unlock()
		transports = append(transports, closingTransport{inner, life})
	}
	// Remove old tool aliases before mutating server clients; otherwise aliases
	// can continue pointing at stopped clients after a configuration change.
	for key, mc := range p.clients {
		if mc != nil && mc.name != key {
			delete(p.clients, key)
		}
	}

	// First, update or add servers that are in the new config
	for name, newCfg := range servers {
		if newCfg.Disabled {
			if mc, exists := p.clients[name]; exists && mc.name == name {
				retire(mc)
				delete(p.clients, name)
			}
			continue
		}
		if err := config.ValidateMCPServer(name, newCfg); err != nil {
			log.Printf("[mcp-pool] skip %s: %v", name, err)
			continue
		}

		if mc, exists := p.clients[name]; exists {
			// Check if the config has changed
			if mc.cfg.Transport != newCfg.Transport ||
				mc.cfg.Command != newCfg.Command ||
				!sliceEqual(mc.cfg.Args, newCfg.Args) ||
				mc.cfg.URL != newCfg.URL ||
				!mapEqual(mc.cfg.Headers, newCfg.Headers) ||
				!mapEqual(mc.env, credentials[name]) {

				// Credential-only (identity-preserving) replacements carry over
				// the previously discovered tool routes so a failed respawn
				// surfaces an honest start error on the next call instead of
				// silently dropping them. Identity changes (new Transport,
				// Command, Args, URL, or Headers) deliberately drop the old
				// surface: it described the previous backend. A successful
				// handshake always re-lists and replaces the tool set.
				identityPreserving := mc.cfg.Transport == newCfg.Transport &&
					mc.cfg.Command == newCfg.Command &&
					sliceEqual(mc.cfg.Args, newCfg.Args) &&
					mc.cfg.URL == newCfg.URL &&
					mapEqual(mc.cfg.Headers, newCfg.Headers)
				carriedTools := mc.snapshotClient().Tools()
				// Stop the existing client without racing a tool call or start.
				retire(mc)

				// Create a new client with the updated config
				c := NewTransportClient(name, newCfg, p.SandboxRoot, p.Sandbox, p.AllowUnconfined)
				if creds, ok := credentials[name]; ok {
					c.env = creds
				}
				if identityPreserving {
					c.tools = carriedTools
				}
				p.clients[name] = &managedClient{
					client: c,
					name:   name,
					cfg:    newCfg,
					env:    c.env,
				}
				changed = append(changed, name)
			} else if failFast {
				// A previous reload may have registered this configuration but
				// been unable to acquire its startup lock. Retry that start.
				mc.stateMu.Lock()
				retry := mc.reloadStartPending
				mc.stateMu.Unlock()
				if retry {
					changed = append(changed, name)
				}
			}
			// If config hasn't changed, we keep the existing client
		} else {
			// New server - add it
			c := NewTransportClient(name, newCfg, p.SandboxRoot, p.Sandbox, p.AllowUnconfined)
			if creds, ok := credentials[name]; ok {
				c.env = creds
			}
			p.clients[name] = &managedClient{
				client: c,
				name:   name,
				cfg:    newCfg,
				env:    c.env,
			}
			changed = append(changed, name)
		}
	}

	// Remove servers that are no longer in the config
	for name, mc := range p.clients {
		// Skip tool-name aliases (we identify them by mc.name != name)
		if mc.name != name {
			continue
		}
		cfg, exists := servers[name]
		if !exists || cfg.Disabled {
			// Stop and remove the server
			if mc != nil {
				retire(mc)
				delete(p.clients, name)
			}
		}
	}

	// Rebuild tool-name aliases
	toolAliases := make(map[string]*managedClient)
	for name, mc := range p.clients {
		// Skip tool-name aliases (we identify them by mc.name != name)
		if mc.name != name {
			continue
		}
		for _, tool := range mc.snapshotClient().Tools() {
			toolAliases[tool.Name] = mc
		}
	}
	// Add tool-name aliases, but never overwrite a server entry
	for toolName, mc := range toolAliases {
		// Check if toolName exists as a server entry
		if existingMc, exists := p.clients[toolName]; exists && existingMc.name == toolName {
			log.Printf("[mcp-pool] tool %q shadows server name — skipping alias", toolName)
			continue
		}
		p.clients[toolName] = mc
	}
	for mc := range locked {
		mc.mu.Unlock()
	}
	for _, lifecycle := range reserved {
		lifecycle.mu.Lock()
		lifecycle.closes--
		lifecycle.finishLocked()
		lifecycle.mu.Unlock()
	}
	p.mu.Unlock()
	for _, transport := range transports {
		go closeRetiredTransport(transport)
	}
	return changed, nil
}

// tryLockManagedClients releases partial acquisitions on contention.
func tryLockManagedClients(clients []*managedClient) (map[*managedClient]bool, *managedClient) {
	locked := make(map[*managedClient]bool, len(clients))
	for _, mc := range clients {
		if !mc.mu.TryLock() {
			for acquired := range locked {
				acquired.mu.Unlock()
			}
			return nil, mc
		}
		locked[mc] = true
	}
	return locked, nil
}

// ReloadConfig synchronizes server registrations and starts changed servers outside the pool lock.
// A non-nil error under the empty key means the reload could not begin; errors
// under server names describe individual starts.
func (p *Pool) ReloadConfig(cfg *config.Config) map[string]error {
	if !p.reloadMu.TryLock() {
		return map[string]error{"": ErrReloadBusy}
	}
	defer p.reloadMu.Unlock()
	changed, updateErr := p.updateFromConfig(cfg.Skills.MCPServers, cfg.Skills.Credentials, true)
	if updateErr != nil {
		return map[string]error{"": updateErr}
	}
	results := make(map[string]error, len(changed))
	var wg sync.WaitGroup
	var resultMu sync.Mutex
	for _, name := range changed {
		p.mu.Lock()
		mc := p.clients[name]
		if mc == nil {
			p.mu.Unlock()
			continue
		}
		mc.stateMu.Lock()
		generation := mc.generation
		mc.stateMu.Unlock()
		lifecycle := p.lifecycle(name)
		p.mu.Unlock()
		wg.Add(1)
		go func(name string, mc *managedClient, generation uint64, lifecycle *serverLifecycle) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			err := startReloadClient(ctx, mc, generation, lifecycle)
			resultMu.Lock()
			results[name] = err
			resultMu.Unlock()
		}(name, mc, generation, lifecycle)
	}
	wg.Wait()
	p.refreshToolAliases()
	return results
}

func startReloadClient(ctx context.Context, mc *managedClient, generation uint64, lifecycle *serverLifecycle) error {
	recordPending := func(err error) error {
		mc.stateMu.Lock()
		if mc.generation == generation {
			mc.lastError = err
			mc.reloadStartPending = true
		}
		mc.stateMu.Unlock()
		return err
	}
	if err := lifecycle.begin(ctx); err != nil {
		return recordPending(err)
	}
	defer lifecycle.finishStart()
	if !mc.mu.TryLock() {
		return recordPending(ErrReloadBusy)
	}
	defer mc.mu.Unlock()
	mc.stateMu.Lock()
	c := mc.client
	valid := mc.generation == generation
	if valid {
		mc.reloadStartPending = false
	}
	mc.stateMu.Unlock()
	err := errClientStopped
	if valid {
		err = c.start(ctx, false)
	}
	mc.stateMu.Lock()
	if mc.generation == generation {
		mc.lastError = err
		if err != nil && ctx.Err() != nil {
			mc.reloadStartPending = true
		}
	}
	mc.stateMu.Unlock()
	return err
}

// refreshToolAliases rebuilds tool-name lookups after clients have started.
func (p *Pool) refreshToolAliases() {
	p.mu.Lock()
	defer p.mu.Unlock()
	aliases := make(map[string]*managedClient)
	for name, mc := range p.clients {
		if mc == nil || mc.name != name {
			continue
		}
		tools := mc.snapshotClient().Tools()
		for _, tool := range tools {
			aliases[tool.Name] = mc
		}
	}
	for name, mc := range aliases {
		if existing, ok := p.clients[name]; ok && existing.name == name {
			continue
		}
		p.clients[name] = mc
	}
}

// Server lifecycle status values reported by ServerStates. Consumers compare
// against these constants so status strings cannot drift between packages.
const (
	StatusPending = "pending"
	StatusStarted = "started"
	StatusFailed  = "failed"
)

// ServerState describes the connection state for a configured server.
type ServerState struct {
	Name      string   `json:"name"`
	Transport string   `json:"transport"`
	Status    string   `json:"status"`
	Tools     int      `json:"tools"`
	Error     string   `json:"error,omitempty"`
	Stderr    []string `json:"stderr,omitempty"` // child stderr tail (stdio only), for diagnosing init failures
}

// Health reports per-server liveness for the pool, with child stderr tails
// and per-server error strings redacted. It is the provider-neutral
// equivalent of an operator poking the pool: callers (e.g. the unauthenticated
// /api/health endpoint) can surface which MCP servers are up and which failed
// at boot, but not why. Both the raw stderr tail and the error string may
// contain secrets echoed by a crashing child, so they are deliberately
// withheld here; they remain available via ServerStates on the session-protected
// /api/mcp endpoint. Withholding them up front (rather than copying the ring
// and discarding it) also keeps the copy out of the read-lock path: a full
// ring is up to maxStderrLines*maxStderrLineLen bytes per server, and a hot
// poll must not pay for text the caller throws away or block write-lock
// writers such as StartAll/StopAll.
//
// The method takes only the pool's read lock briefly; it never starts a server
// or performs a live tool call, so it is safe to call from an HTTP handler at
// any cadence.
func (p *Pool) Health() []ServerState {
	return p.serverStates(false)
}

// ServerStates returns sorted lifecycle snapshots without exposing credentials.
func (p *Pool) ServerStates() []ServerState {
	return p.serverStates(true)
}

// serverStates builds the sorted snapshot under the pool's read lock. When
// withStderr is true it also copies each child's stderr ring and error string
// (the expensive part); false skips them entirely so aggregate health polls
// do not pay for diagnostics they discard.
func (p *Pool) serverStates(withStderr bool) []ServerState {
	p.mu.RLock()
	defer p.mu.RUnlock()
	states := make([]ServerState, 0, len(p.clients))
	for name, mc := range p.clients {
		if mc == nil || mc.name != name {
			continue
		}
		c := mc.snapshotClient()
		state := ServerState{Name: name, Transport: c.transportType, Status: StatusPending, Tools: len(c.Tools())}
		if withStderr {
			if cap := c.stderrTail(); cap != nil {
				state.Stderr = cap.snapshot()
			}
		}
		if c.started() {
			state.Status = StatusStarted
			// A ready transport whose tools/list failed is not a silent
			// zero-tool success: surface the (redacted) discovery failure
			// so dashboard and boot-check callers can see it.
			if withStderr {
				if derr := c.DiscoveryError(); derr != nil {
					state.Error = diag.RedactError(derr)
				}
			}
		} else {
			mc.stateMu.Lock()
			if mc.lastError != nil {
				state.Status = StatusFailed
				if withStderr {
					state.Error = mc.lastError.Error()
				}
			}
			mc.stateMu.Unlock()
		}
		states = append(states, state)
	}
	sort.Slice(states, func(i, j int) bool { return states[i].Name < states[j].Name })
	return states
}

// HealthCheck probes every started MCP server for ACTUAL responsiveness and
// returns the results keyed by server name. "Started" only means a transport
// is attached; a server can be running and still not answer a protocol
// round trip (misconfigured credentials, dead upstream, hung child). This
// probe answers the question that matters for truthful tool-access claims:
// is the server answering right now?
//
// timeout bounds each probe; a non-positive timeout uses the default of 5s.
// Probes run concurrently, so a hung server costs one timeout, not one per
// server. HealthCheck additionally caps its own wall-clock time at timeout
// plus a small grace margin, so a transport whose Ping ignores context
// cancellation cannot hang boot indefinitely; servers unfinished when the cap
// fires get a clear timeout status. Probe results never mutate cached tools
// or retire a transport.
//
// A transport that ignores cancellation leaves its probe goroutine blocked in
// Probe until that call returns or the process exits; this is an accepted
// tradeoff of keeping HealthCheck non-destructive, and callers must treat
// HealthCheck as a single boot-time check, not a repeatedly invoked probe.
func (p *Pool) HealthCheck(ctx context.Context, timeout time.Duration) map[string]Liveness {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	p.mu.RLock()
	clients := make([]*Client, 0, len(p.clients))
	for name, mc := range p.clients {
		if mc == nil || mc.name != name {
			continue
		}
		c := mc.snapshotClient()
		if !c.started() {
			continue
		}
		clients = append(clients, c)
	}
	p.mu.RUnlock()

	out := make(map[string]Liveness, len(clients))
	if len(clients) == 0 {
		return out
	}

	type probeResult struct {
		idx int
		l   Liveness
	}
	// Buffered so a probe that ignores ctx cancellation can never block the
	// fan-out goroutine or race a later read of the results.
	results := make(chan probeResult, len(clients))
	done := make(chan struct{})
	go func() {
		var wg sync.WaitGroup
		for i, c := range clients {
			wg.Add(1)
			go func(i int, c *Client) {
				defer wg.Done()
				results <- probeResult{idx: i, l: c.Probe(ctx, timeout)}
			}(i, c)
		}
		wg.Wait()
		close(done)
	}()

	grace := timeout / 10
	if grace < 50*time.Millisecond {
		grace = 50 * time.Millisecond
	}
	reason := "done"
	select {
	case <-done:
	case <-ctx.Done():
		reason = "cancelled"
	case <-time.After(timeout + grace):
		reason = "deadline"
	}

collect:
	for {
		select {
		case r := <-results:
			out[clients[r.idx].name] = r.l
		default:
			break collect
		}
	}
	if reason == "done" {
		return out
	}
	for _, c := range clients {
		if _, ok := out[c.name]; ok {
			continue
		}
		switch reason {
		case "cancelled":
			out[c.name] = Liveness{Tools: len(c.Tools()), Err: fmt.Sprintf("probe cancelled: %v", ctx.Err())}
		case "deadline":
			out[c.name] = Liveness{Tools: len(c.Tools()), Err: fmt.Sprintf("probe timed out after %s: transport ignored context cancellation", timeout)}
		}
	}
	return out
}

// sliceEqual compares two slices for equality.
func sliceEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// mapEqual compares two maps for equality.
func mapEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// Locking: callers may hold mu while briefly taking lifecycle.mu or stateMu.
// Never hold lifecycle.mu while waiting for mu: begin returns unlocked, StopAll
// never takes mu, and configuration retirement releases mu before lifecycle.mu.
type managedClient struct {
	mu                 sync.Mutex
	stateMu            sync.Mutex
	generation         uint64
	cancel             context.CancelFunc
	lastError          error
	reloadStartPending bool
	client             *Client
	name               string
	cfg                config.MCPServerConfig
	env                map[string]string
}

// snapshotClient synchronizes the client pointer with replacement and shutdown.
func (mc *managedClient) snapshotClient() *Client {
	mc.stateMu.Lock()
	defer mc.stateMu.Unlock()
	return mc.client
}

// retire fences lookups captured before a config removal or replacement.
// The caller holds mc.mu, so no active call remains.
func (mc *managedClient) retire() interface{ Close() error } {
	mc.stateMu.Lock()
	mc.generation++
	c := mc.client
	mc.stateMu.Unlock()
	return c.detach()
}

// NewPool creates an empty MCP pool. sandboxRoot is the on-disk directory
// for file-tool sandboxing; sandboxEnabled mirrors Tools.Sandbox.Enabled
// in config and gates the per-server launcher (when true, every stdio
// MCP server runs through the landlock+seccomp re-exec).
func NewPool(sandboxRoot string, sandboxEnabled bool, allowUnconfined bool) *Pool {
	return &Pool{
		clients:         make(map[string]*managedClient),
		SandboxRoot:     sandboxRoot,
		Sandbox:         sandboxEnabled,
		AllowUnconfined: allowUnconfined,
	}
}

// RegisterFromConfig registers MCP servers from config.
// Credentials are per-skill env vars injected at process spawn time.
func (p *Pool) RegisterFromConfig(servers map[string]config.MCPServerConfig, credentials map[string]map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for name, cfg := range servers {
		if cfg.Disabled {
			continue
		}
		if err := config.ValidateMCPServer(name, cfg); err != nil {
			log.Printf("[mcp-pool] skip %s: %v", name, err)
			continue
		}
		c := NewTransportClient(name, cfg, p.SandboxRoot, p.Sandbox, p.AllowUnconfined)
		if creds, ok := credentials[name]; ok {
			c.env = creds
		}
		p.clients[name] = &managedClient{
			client: c,
			name:   name,
			cfg:    cfg,
			env:    c.env,
		}
	}
}

// sandboxDecision encapsulates the logic for determining whether to proceed with sandboxing
// based on kernel support and allow_unconfined configuration.
// Returns: (proceed bool, warn bool, err error)
//   - proceed: whether to proceed with sandboxing
//   - warn: whether to log a warning about the decision
//   - err: error if sandboxing should be denied (fail-closed)
func sandboxDecision(allowUnconfined, landlockOK, seccompOK bool) (proceed bool, warn bool, err error) {
	// Both support present -> (true,false,nil)
	if landlockOK && seccompOK {
		return true, false, nil
	}

	// Support missing AND allowUnconfined=false -> (false,false,<fail-closed error>)
	if !allowUnconfined {
		if !landlockOK {
			return false, false, fmt.Errorf("sandbox: kernel lacks landlock support, refusing to start MCP servers with sandbox enabled (set tools.sandbox.allow_unconfined=true to allow unconfined execution as explicit opt-in)")
		}
		if !seccompOK {
			return false, false, fmt.Errorf("sandbox: kernel lacks seccomp support, refusing to start MCP servers with sandbox enabled (set tools.sandbox.allow_unconfined=true to allow unconfined execution as explicit opt-in)")
		}
	}

	// Support missing AND allowUnconfined=true -> (true,true,nil)
	return true, true, nil
}

// StartAll starts all registered MCP servers and maps their tools by name.
// Failed servers are kept in the map for later retry — not removed.
//
// When p.Sandbox is true (the secure-by-default mode), callers are
// required to be running on a kernel that supports BOTH landlock and
// seccomp-BPF, otherwise every stdio MCP server would launch without
// the syscall-level isolation the rest of the system relies on. The
// probe below fails fast at boot rather than discovering the gap at the
// first tool call.
// Startup does not hold the pool lock during the handshake, so StopAll can
// interrupt a server that is still starting.
func (p *Pool) StartAll(ctx context.Context) error {
	if p.Sandbox {
		proceed, warn, err := sandboxDecision(p.AllowUnconfined, checkLandlockSupport(), checkSeccompSupport())
		if err != nil {
			return err
		}
		if warn {
			log.Printf("⚠️  sandbox: kernel lacks support but tools.sandbox.allow_unconfined=true — running MCP servers without OS sandboxing (EXPLICIT OPT-IN, NOT RECOMMENDED FOR PRODUCTION)")
		}
		if proceed {
			log.Printf("sandbox: kernel support verified (landlock + seccomp-BPF) ✅")
		}
	}

	type startEntry struct {
		name       string
		mc         *managedClient
		client     *Client
		generation uint64
		lifecycle  *serverLifecycle
	}
	p.mu.Lock()
	var entries []startEntry
	for name, mc := range p.clients {
		if mc == nil || name != mc.name {
			continue
		}
		mc.stateMu.Lock()
		entries = append(entries, startEntry{name, mc, mc.client, mc.generation, p.lifecycle(name)})
		mc.stateMu.Unlock()
	}
	p.mu.Unlock()

	// Do not hold the pool lock across startup: StopAll must be able to
	// detach a transport whose initialize handshake is still in progress.
	type aliasEntry struct {
		entry startEntry
		name  string
	}
	var aliases []aliasEntry
	var aliasesMu sync.Mutex
	var starts sync.WaitGroup
	for _, entry := range entries {
		starts.Add(1)
		go func(entry startEntry) {
			defer starts.Done()
			err := entry.lifecycle.begin(ctx)
			if err == nil {
				func() {
					defer entry.lifecycle.finishStart()
					entry.mc.stateMu.Lock()
					current := entry.mc.client == entry.client && entry.mc.generation == entry.generation
					entry.mc.stateMu.Unlock()
					if current {
						err = entry.client.start(ctx, false)
					} else {
						err = errClientStopped
					}
				}()
			}
			entry.mc.stateMu.Lock()
			current := entry.mc.client == entry.client && entry.mc.generation == entry.generation
			if current {
				entry.mc.lastError = err
			}
			entry.mc.stateMu.Unlock()
			if err == nil && current {
				aliasesMu.Lock()
				for _, tool := range entry.client.Tools() {
					aliases = append(aliases, aliasEntry{entry, tool.Name})
				}
				aliasesMu.Unlock()
			}
			if err != nil {
				log.Printf("[mcp-pool] failed to start %s: %v", entry.name, err)
			}
		}(entry)
	}
	starts.Wait()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, alias := range aliases {
		entry := alias.entry
		if p.clients[entry.name] != entry.mc {
			continue
		}
		entry.mc.stateMu.Lock()
		current := entry.mc.client == entry.client && entry.mc.generation == entry.generation
		entry.mc.stateMu.Unlock()
		if !current {
			continue
		}
		if _, exists := p.clients[alias.name]; exists {
			log.Printf("[mcp-pool] tool %q shadows server name — skipping alias", alias.name)
			continue
		}
		p.clients[alias.name] = entry.mc
	}
	return nil
}

// toolCallError retains the private cause for errors.Is/As without formatting it
// into messages or logs. A transport error does not prove whether effects occurred.
// Tool and server identity are preserved for attribution; the cause text is never
// exposed in the formatted string.
type toolCallError struct {
	cause  error
	tool   string
	server string
}

func (e *toolCallError) Error() string {
	if e.server != "" {
		return fmt.Sprintf("MCP tool %q on server %q outcome uncertain", e.tool, e.server)
	}
	return fmt.Sprintf("MCP tool %q outcome uncertain", e.tool)
}
func (e *toolCallError) Unwrap() error { return e.cause }

// CallTool calls a tool by name, lazily starting the server if needed.
// A failed call is never reissued: its effect may already have occurred.
func (p *Pool) CallTool(ctx context.Context, name string, args map[string]any) (*mcp.CallToolResult, error) {
	p.mu.Lock()
	mc, ok := p.clients[name]
	if !ok {
		p.mu.Unlock()
		return nil, fmt.Errorf("unknown tool %q", name)
	}
	mc.stateMu.Lock()
	generation := mc.generation
	mc.stateMu.Unlock()
	lifecycle := p.lifecycle(mc.name)
	p.mu.Unlock()
	return p.callManagedWithLifecycle(ctx, name, args, mc, generation, lifecycle)
}

// callManaged retains the testable generation-fenced entry point.
func (p *Pool) callManaged(ctx context.Context, name string, args map[string]any, mc *managedClient, generation uint64) (*mcp.CallToolResult, error) {
	p.mu.Lock()
	lifecycle := p.lifecycle(mc.name)
	p.mu.Unlock()
	return p.callManagedWithLifecycle(ctx, name, args, mc, generation, lifecycle)
}

// callManaged rejects work that resolved a client before a stop or replacement.
func (p *Pool) callManagedWithLifecycle(ctx context.Context, name string, args map[string]any, mc *managedClient, generation uint64, lifecycle *serverLifecycle) (*mcp.CallToolResult, error) {
	if err := lifecycle.begin(ctx); err != nil {
		return nil, err
	}
	startPending := true
	defer func() {
		if startPending {
			lifecycle.finishStart()
		}
	}()
	mc.mu.Lock()
	defer mc.mu.Unlock()
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	mc.stateMu.Lock()
	if mc.generation != generation {
		mc.stateMu.Unlock()
		return nil, errClientStopped
	}
	c := mc.client
	mc.cancel = cancel
	mc.stateMu.Unlock()
	defer func() {
		mc.stateMu.Lock()
		mc.cancel = nil
		mc.stateMu.Unlock()
	}()

	if !c.started() {
		startT := time.Now()
		if err := c.start(callCtx, false); err != nil {
			p.traceCall(ctx, mc.name, name, time.Since(startT), err)
			return nil, fmt.Errorf("starting MCP server %q for tool %q: %w", mc.name, name, err)
		}
		mc.stateMu.Lock()
		if mc.generation == generation && mc.client == c {
			mc.lastError = nil
		}
		mc.stateMu.Unlock()
	}
	lifecycle.finishStart()
	startPending = false
	callStart := time.Now()
	result, err := c.CallTool(callCtx, name, args)
	p.traceCall(ctx, mc.name, name, time.Since(callStart), err)
	if err == nil {
		return result, nil
	}

	// Never reissue a call whose effects are unknown. Preserve the discovery
	// snapshot for a later, distinct call and retain the original error cause.
	tools := c.Tools()
	lifecycle.mu.Lock()
	inner := c.detach()
	if inner != nil {
		if lifecycle.closing == nil {
			lifecycle.closing = make(chan struct{})
		}
		lifecycle.closes++
	}
	lifecycle.mu.Unlock()
	if inner != nil {
		go closeRetiredTransport(closingTransport{inner, lifecycle})
	}
	mc.stateMu.Lock()
	if mc.generation == generation {
		next := NewTransportClient(mc.name, mc.cfg, p.SandboxRoot, p.Sandbox, p.AllowUnconfined)
		next.env = mc.env
		next.tools = tools
		mc.client = next
		mc.lastError = errors.New("MCP connection failed after tool call")
	}
	mc.stateMu.Unlock()
	return nil, &toolCallError{cause: err, tool: name, server: mc.name}
}

// HasTool returns true if the pool has a handler for the given tool.
func (p *Pool) HasTool(name string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.clients[name]
	return ok
}

// ListTools returns tool names with registered routes, not a reachability check.
func (p *Pool) ListTools() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()

	seen := make(map[string]bool)
	seenClients := make(map[*managedClient]bool)
	var names []string
	for _, mc := range p.clients {
		if seenClients[mc] {
			continue
		}
		seenClients[mc] = true
		tools := mc.snapshotClient().Tools()
		for _, tool := range tools {
			// StartAll uses the raw tool.Name from Tools() as the alias key, subject to collisions.
			if p.clients[tool.Name] != mc {
				continue
			}
			if !seen[tool.Name] {
				seen[tool.Name] = true
				names = append(names, tool.Name)
			}
		}
	}
	return names
}

// ToolInfo describes an MCP tool with its schema for registration in the tool registry.
type ToolInfo struct {
	Name        string
	Description string
	InputSchema map[string]any
	ServerName  string
	ScanTarget  string // URL or binary path for security scanning
	// ReadOnly is true when the MCP server declares the tool with a
	// readOnlyHint annotation. A server-provided hint is not proof of the
	// tool's effects. An absent hint stays false.
	ReadOnly bool
}

// ListToolInfos returns metadata for routed tools; a route does not imply reachability.
func (p *Pool) ListToolInfos() []ToolInfo {
	p.mu.RLock()
	defer p.mu.RUnlock()

	seen := make(map[string]bool)
	seenClients := make(map[*managedClient]bool)
	var infos []ToolInfo
	for _, mc := range p.clients {
		if seenClients[mc] {
			continue
		}
		seenClients[mc] = true
		tools := mc.snapshotClient().Tools()
		cfg := mc.cfg
		name := mc.name
		for _, tool := range tools {
			// StartAll uses the raw tool.Name from Tools() as the alias key, subject to collisions.
			if p.clients[tool.Name] != mc {
				continue
			}
			if seen[tool.Name] {
				continue
			}
			seen[tool.Name] = true
			schema := make(map[string]any)
			if tool.InputSchema.Properties != nil {
				schema["type"] = "object"
				schema["properties"] = tool.InputSchema.Properties
				if len(tool.InputSchema.Required) > 0 {
					schema["required"] = tool.InputSchema.Required
				}
			}
			// ScanTarget: use HTTP/SSE URL if available, else command path
			scanTarget := cfg.URL
			if scanTarget == "" {
				scanTarget = cfg.Command
			}
			infos = append(infos, ToolInfo{
				Name:        tool.Name,
				Description: tool.Description,
				InputSchema: schema,
				ServerName:  name,
				ScanTarget:  scanTarget,
				ReadOnly:    tool.Annotations.ReadOnlyHint != nil && *tool.Annotations.ReadOnlyHint,
			})
		}
	}
	return infos
}

// StopAll detaches transports under the pool lock, then closes them without
// blocking pool readers. A same-server replacement waits for prior closure.
func (p *Pool) StopAll() {
	p.mu.Lock()
	seen := make(map[*managedClient]bool)
	var transports []closingTransport
	var waits []<-chan struct{}
	for _, mc := range p.clients {
		if mc == nil || seen[mc] {
			continue
		}
		seen[mc] = true
		life := p.lifecycle(mc.name)
		life.mu.Lock()
		if life.closing == nil {
			life.closing = make(chan struct{})
		}
		done := life.closing
		mc.stateMu.Lock()
		mc.generation++
		if mc.cancel != nil {
			mc.cancel()
		}
		old := mc.client
		tools := old.Tools()
		inner := old.detach()
		next := NewTransportClient(mc.name, mc.cfg, p.SandboxRoot, p.Sandbox, p.AllowUnconfined)
		next.env = mc.env
		next.tools = tools
		mc.client = next
		mc.stateMu.Unlock()
		if inner != nil {
			life.closes++
			transports = append(transports, closingTransport{inner, life})
		}
		life.finishLocked()
		life.mu.Unlock()
		waits = append(waits, done)
	}
	// Removed and disabled servers may still have a transport closing.
	for _, life := range p.lifecycles {
		life.mu.Lock()
		if life.closing != nil {
			waits = append(waits, life.closing)
		}
		life.mu.Unlock()
	}
	p.mu.Unlock()
	for _, t := range transports {
		go closeRetiredTransport(t)
	}
	// Same-server fences remain until starts and closes finish. Wait for them.
	// Final process shutdown bounds its wait externally; this does not cancel Close.
	for _, done := range waits {
		<-done
	}
}

// ReloadReloader adapts per-server reload results to the generic registry.
type ReloadReloader struct{ Pool *Pool }

func (r ReloadReloader) ReloadConfig(cfg *config.Config) error {
	results := r.Pool.ReloadConfig(cfg)
	var errs []error
	for name, err := range results {
		if err != nil {
			if name == "" {
				errs = append(errs, fmt.Errorf("updating MCP servers: %w", err))
			} else {
				errs = append(errs, fmt.Errorf("starting MCP server %q: %w", name, err))
			}
		}
	}
	return errors.Join(errs...)
}
