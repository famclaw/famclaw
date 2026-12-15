package emulator

import (
	"context"
	"errors"
	"fmt"
	"os"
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

// ErrBudgetExhausted reports that auto-restart attempts for a profile hit
// its max_restarts limit.
var ErrBudgetExhausted = errors.New("restart budget exhausted for profile")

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
	restarts map[string]int

	commandTimeout time.Duration
	pollInterval   time.Duration
	bootTimeout    time.Duration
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
		restarts:       make(map[string]int),
		commandTimeout: DefaultADBTimeout,
		pollInterval:   2 * time.Second,
		now:            time.Now,
	}
	for i := range cp {
		p := cp[i]
		m.profiles[p.Name] = &p
	}
	return m, nil
}

// Names returns the configured profile names.
func (m *Manager) Names() []string {
	names := make([]string, 0, len(m.profiles))
	for name := range m.profiles {
		names = append(names, name)
	}
	return names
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
	MaxRestarts int    `json:"max_restarts"`
	Restarts    int    `json:"restarts"`
	Snapshot    string `json:"snapshot,omitempty"`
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
			MaxRestarts: p.MaxRestarts,
			Snapshot:    p.Snapshot,
		}
		m.mu.Lock()
		st.Restarts = m.restarts[p.Name]
		m.mu.Unlock()
		out = append(out, st)
	}
	return out, nil
}

// ListAVDs asks avdmanager which AVDs exist on the host.
func (m *Manager) ListAVDs(ctx context.Context) ([]string, error) {
	out, err := m.run(ctx, "avdmanager", "list", "avd")
	if err != nil {
		return nil, wrapErr("avdmanager list avd", err)
	}
	return parseAVDNames(string(out)), nil
}

// ListRunning returns the serials of emulators currently attached to adb.
func (m *Manager) ListRunning(ctx context.Context) ([]string, error) {
	out, err := m.run(ctx, "adb", "devices")
	if err != nil {
		return nil, wrapErr("adb devices", err)
	}
	var serials []string
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && strings.HasPrefix(fields[0], "emulator-") && fields[1] == "device" {
			serials = append(serials, fields[0])
		}
	}
	return serials, nil
}

// Start launches the emulator for name if not already running and waits for
// boot. Safe to call repeatedly (idempotent while running).
func (m *Manager) Start(ctx context.Context, name string) error {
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
	if _, err := m.launcher.StartDetached(argv, logPath); err != nil {
		return wrapErr("start emulator", err)
	}
	if err := m.waitBoot(ctx, p); err != nil {
		return err
	}
	if p.Snapshot != "" {
		if err := m.SnapshotLoad(ctx, name, p.Snapshot); err != nil {
			return err
		}
		if err := m.waitBoot(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

// Stop kills the emulator attached to the profile's console port.
func (m *Manager) Stop(ctx context.Context, name string) error {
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
	return nil
}

// Create provisions the AVD for name via avdmanager (idempotent: existing
// AVDs are left untouched).
func (m *Manager) Create(ctx context.Context, name string) error {
	p, ok := m.Find(name)
	if !ok {
		return fmt.Errorf("unknown emulator profile %q", name)
	}
	existing, err := m.ListAVDs(ctx)
	if err != nil {
		return err
	}
	if containsString(existing, p.AVD) {
		return nil
	}
	argv := []string{
		"avdmanager", "create", "avd",
		"-n", p.AVD,
		"-k", p.SystemImagePackage(),
	}
	if p.DeviceProfile != "" {
		argv = append(argv, "--device", p.DeviceProfile)
	}
	if _, err := m.run(ctx, argv...); err != nil {
		return wrapErr("avdmanager create avd", err)
	}
	return nil
}

// Delete removes the AVD for name via avdmanager. The emulator must be
// stopped first.
func (m *Manager) Delete(ctx context.Context, name string) error {
	p, ok := m.Find(name)
	if !ok {
		return fmt.Errorf("unknown emulator profile %q", name)
	}
	if _, err := m.run(ctx, "avdmanager", "delete", "avd", "-n", p.AVD); err != nil {
		return wrapErr("avdmanager delete avd", err)
	}
	return nil
}

// SnapshotSave persists the running emulator's state under name.
func (m *Manager) SnapshotSave(ctx context.Context, profile, snapshot string) error {
	return m.snapshotCmd(ctx, profile, "save", snapshot)
}

// SnapshotLoad restores a snapshot; the emulator restarts itself and re-boots.
func (m *Manager) SnapshotLoad(ctx context.Context, profile, snapshot string) error {
	return m.snapshotCmd(ctx, profile, "load", snapshot)
}

// SnapshotList returns the snapshot names for the running emulator.
func (m *Manager) SnapshotList(ctx context.Context, profile string) ([]string, error) {
	p, err := m.profileOrErr(profile)
	if err != nil {
		return nil, err
	}
	out, err := m.run(ctx, "adb", "-s", p.Serial(), "emu", "avd", "snapshot", "list")
	if err != nil {
		return nil, wrapErr("snapshot list", err)
	}
	var names []string
	for _, line := range strings.Split(string(out), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			names = append(names, s)
		}
	}
	return names, nil
}

// SnapshotDelete removes a named snapshot.
func (m *Manager) SnapshotDelete(ctx context.Context, profile, snapshot string) error {
	return m.snapshotCmd(ctx, profile, "delete", snapshot)
}

func (m *Manager) snapshotCmd(ctx context.Context, profile, op, snapshot string) error {
	p, err := m.profileOrErr(profile)
	if err != nil {
		return err
	}
	if _, err := m.run(ctx, "adb", "-s", p.Serial(), "emu", "avd", "snapshot", op, snapshot); err != nil {
		return wrapErr("snapshot "+op, err)
	}
	return nil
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

// EnsureRunning starts the emulator when it is down, counting each start
// against the profile's max_restarts budget. Monitor/Watch use this to
// recover from crashes or OOM kills.
func (m *Manager) EnsureRunning(ctx context.Context, name string) error {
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
	m.mu.Lock()
	if m.restarts[p.Name] >= p.MaxRestarts {
		n := m.restarts[p.Name]
		m.mu.Unlock()
		return fmt.Errorf("%w (%d/%d)", ErrBudgetExhausted, n, p.MaxRestarts)
	}
	m.restarts[p.Name]++
	m.mu.Unlock()
	return m.Start(ctx, name)
}

// Watch polls EnsureRunning every interval until ctx is cancelled. It is the
// long-running crash-recovery loop; each tick is best-effort.
func (m *Manager) Watch(ctx context.Context, name string, interval time.Duration) error {
	if _, ok := m.Find(name); !ok {
		return fmt.Errorf("unknown emulator profile %q", name)
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		_ = m.EnsureRunning(ctx, name)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// waitBoot blocks until sys.boot_completed reads 1 or the profile's boot
// timeout elapses.
func (m *Manager) waitBoot(ctx context.Context, p Profile) error {
	deadline := m.now().Add(time.Duration(p.BootTimeout) * time.Second)
	t := time.NewTicker(m.pollInterval)
	defer t.Stop()
	for {
		if out, err := m.run(ctx, "adb", "-s", p.Serial(), "shell", "getprop", "sys.boot_completed"); err == nil {
			if strings.TrimSpace(string(out)) == "1" {
				return nil
			}
		}
		if m.now().After(deadline) {
			return fmt.Errorf("emulator %q did not finish booting within %ds", p.Name, p.BootTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

func (m *Manager) profileOrErr(name string) (Profile, error) {
	p, ok := m.Find(name)
	if !ok {
		return Profile{}, fmt.Errorf("unknown emulator profile %q", name)
	}
	return p, nil
}

// run executes argv under the per-command timeout.
func (m *Manager) run(ctx context.Context, argv ...string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, m.commandTimeout)
	defer cancel()
	return m.runner.Run(cctx, argv...)
}

// logPath is where the launcher writes this profile's emulator output.
func (m *Manager) logPath(name string) string {
	return filepath.Join(os.TempDir(), "famclaw-emulators", name+".log")
}

// parseAVDNames extracts "Name:" entries from `avdmanager list avd` output.
func parseAVDNames(out string) []string {
	var names []string
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, "Name: "); ok {
			if s := strings.TrimSpace(rest); s != "" {
				names = append(names, s)
			}
		}
	}
	return names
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
