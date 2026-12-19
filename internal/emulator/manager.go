package emulator

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultADBTimeout bounds every single adb/avdmanager invocation.
const DefaultADBTimeout = 30 * time.Second

// ErrNotRunning reports that no emulator is listening on the profile's
// console port.
var ErrNotRunning = errors.New("emulator is not running")

// Health is a point-in-time view of one emulator.
type Health struct {
	Name    string `json:"name"`
	Running bool   `json:"running"`
	Booted  bool   `json:"booted"`
	Screen  string `json:"screen"` // on | off | unknown
	ANR     string `json:"anr,omitempty"`
}

// Manager owns emulator lifecycle for a fixed set of profiles. All host
// commands go through the injected Runner/Launcher seams so tests never
// spawn a real emulator.
type Manager struct {
	mu       sync.Mutex
	runner   Runner
	launcher Launcher
	profiles map[string]*Profile
	// profileLocks serializes lifecycle operations (Start/Stop) per profile
	// so concurrent calls cannot interleave check-and-mutate steps.
	// Immutable after NewManager, so reads need no lock.
	profileLocks map[string]*sync.Mutex

	commandTimeout time.Duration
	pollInterval   time.Duration
	stopWait       time.Duration
	now            func() time.Time
}

// NewManager builds a Manager over the given profiles.
func NewManager(profiles []Profile, r Runner, l Launcher) (*Manager, error) {
	cp := make([]Profile, len(profiles))
	copy(cp, profiles)
	if err := NormalizeProfiles(cp); err != nil {
		return nil, err
	}
	m := &Manager{
		runner:         r,
		launcher:       l,
		profiles:       make(map[string]*Profile, len(cp)),
		profileLocks:   make(map[string]*sync.Mutex, len(cp)),
		commandTimeout: DefaultADBTimeout,
		pollInterval:   2 * time.Second,
		stopWait:       5 * time.Second,
		now:            time.Now,
	}
	for i := range cp {
		p := cp[i]
		m.profiles[p.Name] = &p
		m.profileLocks[p.Name] = &sync.Mutex{}
	}
	return m, nil
}

// Find returns the profile registered under name.
func (m *Manager) Find(name string) (Profile, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.profiles[name]
	if !ok {
		return Profile{}, false
	}
	return *p, true
}

// ProfileState is what one emulator's list entry looks like in tool output.
type ProfileState struct {
	Name        string `json:"name"`
	AVD         string `json:"avd"`
	Running     bool   `json:"running"`
	ConsolePort int    `json:"console_port"`
	BootTimeout int    `json:"boot_timeout"`
}

// List returns one entry per configured profile with running state probed
// from `adb devices`.
func (m *Manager) List(ctx context.Context) ([]ProfileState, error) {
	running, err := m.ListRunning(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	names := make([]string, 0, len(m.profiles))
	for name := range m.profiles {
		names = append(names, name)
	}
	m.mu.Unlock()
	sort.Strings(names)

	out := make([]ProfileState, 0, len(names))
	for _, name := range names {
		p, _ := m.Find(name)
		st := ProfileState{
			Name:        p.Name,
			AVD:         p.AVD,
			Running:     containsString(running, p.Serial()),
			ConsolePort: p.ConsolePort,
			BootTimeout: p.BootTimeout,
		}
		out = append(out, st)
	}
	return out, nil
}

// ListRunning returns the serials of emulators currently attached to adb.
// A serial in "offline" state counts as present too: the emulator process
// exists (booting or unreachable console), so Start must not double-spawn
// and Stop must be able to kill it.
func (m *Manager) ListRunning(ctx context.Context) ([]string, error) {
	out, err := m.run(ctx, "adb", "devices")
	if err != nil {
		return nil, wrapErr("adb devices", err)
	}
	var serials []string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.HasPrefix(fields[0], "emulator-") &&
			(fields[1] == "device" || fields[1] == "offline") {
			serials = append(serials, fields[0])
		}
	}
	return serials, nil
}

// Start launches the emulator for name if not already running and waits for
// boot. Safe to call repeatedly (idempotent while running). Concurrent calls
// for the same profile are serialized per profile so they cannot observe a
// stale "not running" state and double-spawn.
func (m *Manager) Start(ctx context.Context, name string) error {
	mu := m.profileLocks[name]
	if mu == nil {
		return fmt.Errorf("unknown emulator profile %q", name)
	}
	mu.Lock()
	defer mu.Unlock()
	p, ok := m.Find(name)
	if !ok {
		return fmt.Errorf("unknown emulator profile %q", name)
	}
	running, err := m.ListRunning(ctx)
	if err != nil {
		return err
	}
	if containsString(running, p.Serial()) {
		return nil
	}
	argv := []string{
		"emulator",
		"-avd", p.AVD,
		"-port", fmt.Sprintf("%d", p.ConsolePort),
		"-no-boot-anim", "-no-metrics",
		"-memory", fmt.Sprintf("%d", p.RAMMB),
		"-cores", fmt.Sprintf("%d", p.Cores),
	}
	if p.Headless {
		argv = append(argv, "-no-window", "-no-audio", "-gpu", "swiftshader_indirect")
	}
	if p.WipeData {
		argv = append(argv, "-wipe-data")
	}
	logPath := m.logPath(name)
	pid, exited, err := m.launcher.StartDetached(argv, logPath)
	if err != nil {
		return wrapErr("start emulator", err)
	}
	if err := m.waitBoot(ctx, p, exited, logPath); err != nil {
		// Caller cancellation is not a launch failure: the detached
		// emulator keeps booting in the background and a later Start or
		// Health observes it. Only a genuine boot failure may kill the
		// child, so retries cannot leak an emulator holding the console
		// port and RAM.
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			select {
			case <-exited:
			default:
				if killErr := m.launcher.Kill(pid); killErr != nil {
					return fmt.Errorf("%w (emulator cleanup: %v)", err, killErr)
				}
			}
		}
		return err
	}
	return nil
}

// Stop kills the emulator attached to the profile's console port. Serialized
// per profile with Start so a concurrent start cannot observe a half-torn-down
// emulator or issue a duplicate destructive launch.
func (m *Manager) Stop(ctx context.Context, name string) error {
	mu := m.profileLocks[name]
	if mu == nil {
		return fmt.Errorf("unknown emulator profile %q", name)
	}
	mu.Lock()
	defer mu.Unlock()
	p, ok := m.Find(name)
	if !ok {
		return fmt.Errorf("unknown emulator profile %q", name)
	}
	running, err := m.ListRunning(ctx)
	if err != nil {
		return err
	}
	if !containsString(running, p.Serial()) {
		return ErrNotRunning
	}
	if _, err := m.run(ctx, "adb", "-s", p.Serial(), "emu", "kill"); err != nil {
		return wrapErr("emu kill", err)
	}
	// adb can keep listing the serial for device/offline for a short
	// window after the kill; wait it out so a follow-up Start cannot
	// observe stale state and falsely report "already running".
	return m.waitForGone(ctx, p.Serial())
}

// waitForGone polls ListRunning until serial is no longer attached, bounded
// by the manager's stopWait deadline and the caller's context.
func (m *Manager) waitForGone(ctx context.Context, serial string) error {
	deadline := m.now().Add(m.stopWait)
	t := time.NewTicker(m.pollInterval)
	defer t.Stop()
	for {
		running, err := m.ListRunning(ctx)
		if err != nil {
			return err
		}
		if !containsString(running, serial) {
			return nil
		}
		if m.now().After(deadline) {
			return fmt.Errorf("emulator %s still listed by adb %v after kill", serial, m.stopWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// Health probes boot completion, screen state, and recent ANRs for profile.
func (m *Manager) Health(ctx context.Context, name string) (Health, error) {
	p, ok := m.Find(name)
	if !ok {
		return Health{}, fmt.Errorf("unknown emulator profile %q", name)
	}
	h := Health{Name: p.Name, Screen: "unknown"}
	running, err := m.ListRunning(ctx)
	if err != nil {
		return h, err
	}
	h.Running = containsString(running, p.Serial())
	if !h.Running {
		return h, nil
	}
	if out, err := m.run(ctx, "adb", "-s", p.Serial(), "shell", "getprop", "sys.boot_completed"); err == nil {
		h.Booted = strings.TrimSpace(string(out)) == "1"
	}
	if out, err := m.run(ctx, "adb", "-s", p.Serial(), "shell", "dumpsys", "power"); err == nil {
		h.Screen = screenState(string(out))
	}
	if out, err := m.run(ctx, "adb", "-s", p.Serial(), "logcat", "-d", "-b", "events", "-t", "50"); err == nil {
		h.ANR = lastANR(string(out))
	}
	return h, nil
}

// waitBoot blocks until sys.boot_completed reads 1, the child process
// exits, or the profile's boot timeout elapses.
func (m *Manager) waitBoot(ctx context.Context, p Profile, exited <-chan struct{}, logPath string) error {
	deadline := m.now().Add(time.Duration(p.BootTimeout) * time.Second)
	t := time.NewTicker(m.pollInterval)
	defer t.Stop()
	for {
		if out, err := m.run(ctx, "adb", "-s", p.Serial(), "shell", "getprop", "sys.boot_completed"); err == nil {
			if strings.TrimSpace(string(out)) == "1" {
				return nil
			}
		}
		select {
		case <-exited:
			return fmt.Errorf("emulator %q exited before finishing boot (see emulator log %s)", p.Name, logPath)
		default:
		}
		if m.now().After(deadline) {
			return fmt.Errorf("emulator %q did not finish booting within %ds (see emulator log %s)", p.Name, p.BootTimeout, logPath)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		case <-exited:
			return fmt.Errorf("emulator %q exited before finishing boot (see emulator log %s)", p.Name, logPath)
		}
	}
}

// run executes argv under the per-command timeout.
func (m *Manager) run(ctx context.Context, argv ...string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, m.commandTimeout)
	defer cancel()
	return m.runner.Run(cctx, argv...)
}

// logPath is where the launcher writes this profile's emulator output. It
// resolves against the launcher's configured log dir (default: the per-user
// cache location the launcher hardens), never a hardcoded path that would
// bypass a caller-supplied logDir.
func (m *Manager) logPath(name string) string {
	return filepath.Join(m.launcher.LogDir(), name+".log")
}

// screenState maps dumpsys power output to on/off/unknown.
func screenState(out string) string {
	switch {
	case strings.Contains(out, "mScreenOn=true"), strings.Contains(out, "state=ON"):
		return "on"
	case strings.Contains(out, "mScreenOn=false"), strings.Contains(out, "state=OFF"):
		return "off"
	default:
		return "unknown"
	}
}

// lastANR returns the most recent ANR event line, if any.
func lastANR(events string) string {
	last := ""
	for _, line := range strings.Split(events, "\n") {
		if strings.Contains(line, "am_anr") {
			last = strings.TrimSpace(line)
		}
	}
	return last
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
