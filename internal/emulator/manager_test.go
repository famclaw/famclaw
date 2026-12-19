package emulator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeRunner serves canned stdout keyed by the joined argv. Missing keys
// fail like a nonzero exit.
type fakeRunner struct {
	fixtures map[string]string
	calls    [][]string
	errFor   map[string]error
}

func (f *fakeRunner) Run(_ context.Context, argv ...string) ([]byte, error) {
	f.calls = append(f.calls, argv)
	key := strings.Join(argv, " ")
	if err, ok := f.errFor[key]; ok {
		return nil, err
	}
	if out, ok := f.fixtures[key]; ok {
		return []byte(out), nil
	}
	return nil, errors.New("fake runner: unexpected command: " + key)
}

// serialRunner mimics adb with mutable state: "adb devices" lists the
// attached serials and "adb -s <serial> emu kill" detaches one, like a real
// teardown (static fixtures cannot model the post-kill window).
type serialRunner struct {
	mu      sync.Mutex
	serials map[string]string // serial -> adb state ("device" or "offline")
	// persist keeps the serial listed even after emu kill, to exercise the
	// bounded post-kill wait.
	persist bool
}

func newSerialRunner(serials ...string) *serialRunner {
	r := &serialRunner{serials: make(map[string]string, len(serials))}
	for _, s := range serials {
		r.serials[s] = "device"
	}
	return r
}

func (f *serialRunner) add(serial, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.serials[serial] = state
}

func (f *serialRunner) has(serial string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.serials[serial]
	return ok
}

func (f *serialRunner) Run(_ context.Context, argv ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(argv) == 2 && argv[0] == "adb" && argv[1] == "devices" {
		var b strings.Builder
		b.WriteString("List of devices attached\n")
		for s, state := range f.serials {
			fmt.Fprintf(&b, "%s\t%s\n", s, state)
		}
		return []byte(b.String()), nil
	}
	if len(argv) == 5 && argv[0] == "adb" && argv[1] == "-s" && argv[3] == "emu" && argv[4] == "kill" {
		if !f.persist {
			delete(f.serials, argv[2])
		}
		return nil, nil
	}
	return nil, fmt.Errorf("serialRunner: unexpected command: %s", strings.Join(argv, " "))
}

// fakeLauncher records StartDetached invocations instead of spawning.
// Recorded fields are guarded by mu: the Start-under-test goroutine
// appends while test goroutines poll (e.g. the cancellation test waits
// for the first spawn before cancelling).
type fakeLauncher struct {
	mu              sync.Mutex
	started         [][]string
	logs            []string
	killed          []int
	err             error
	exitImmediately bool
	logDir          string
}

func (f *fakeLauncher) StartDetached(argv []string, logPath string) (int, <-chan struct{}, error) {
	f.mu.Lock()
	f.started = append(f.started, argv)
	f.logs = append(f.logs, logPath)
	f.mu.Unlock()
	if f.err != nil {
		return 0, nil, f.err
	}
	exited := make(chan struct{})
	if f.exitImmediately {
		close(exited)
	}
	return 4242, exited, nil
}

func (f *fakeLauncher) Kill(pid int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killed = append(f.killed, pid)
	return nil
}

func (f *fakeLauncher) LogDir() string { return f.logDir }

// startedArgv returns a copy of the recorded spawn argv, safe for
// concurrent readers.
func (f *fakeLauncher) startedArgv() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.started...)
}

// logPaths returns a copy of the recorded log paths, safe for concurrent
// readers.
func (f *fakeLauncher) logPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.logs...)
}

// killedPIDs returns a copy of the recorded killed PIDs, safe for
// concurrent readers.
func (f *fakeLauncher) killedPIDs() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.killed...)
}

func newTestManager(t *testing.T, r Runner, l Launcher, profiles ...Profile) *Manager {
	t.Helper()
	m, err := NewManager(profiles, r, l)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	m.pollInterval = 10 * time.Millisecond
	return m
}

func TestNormalizeProfiles_Defaults(t *testing.T) {
	profiles := []Profile{{Name: "dev", AVD: "pixel_api34"}}
	if err := NormalizeProfiles(profiles); err != nil {
		t.Fatalf("NormalizeProfiles: %v", err)
	}
	p := profiles[0]
	if p.RAMMB != DefaultRAMMB || p.Cores != DefaultCores || p.BootTimeout != DefaultBootTimeout {
		t.Errorf("resource defaults not applied: %+v", p)
	}
	if p.ConsolePort != 5554 {
		t.Errorf("first auto port = %d, want 5554", p.ConsolePort)
	}
	if p.Serial() != "emulator-5554" {
		t.Errorf("Serial() = %q", p.Serial())
	}
}

func TestNormalizeProfiles_Validation(t *testing.T) {
	tests := []struct {
		name     string
		profiles []Profile
		wantErr  string
	}{
		{"missing name", []Profile{{AVD: "a"}}, "name is required"},
		{"name with path traversal", []Profile{{Name: "../../tmp/x", AVD: "a"}}, "must not contain path separators"},
		{"name with slash", []Profile{{Name: "a/b", AVD: "a"}}, "must not contain path separators"},
		{"name with backslash", []Profile{{Name: `a\b`, AVD: "a"}}, "must not contain path separators"},
		{"name with dotdot", []Profile{{Name: "dev..1", AVD: "a"}}, "must not contain path separators"},
		{"safe name with dots", []Profile{{Name: "emul.dev-1", AVD: "a"}}, ""},
		{"missing avd", []Profile{{Name: "dev"}}, "avd is required"},
		{"duplicate name", []Profile{{Name: "dev", AVD: "a"}, {Name: "dev", AVD: "b"}}, "duplicate emulator name"},
		{"duplicate avd", []Profile{{Name: "a", AVD: "shared"}, {Name: "b", AVD: "shared"}}, "duplicate avd"},
		{"odd port", []Profile{{Name: "dev", AVD: "a", ConsolePort: 5555}}, "even port"},
		{"port out of range", []Profile{{Name: "dev", AVD: "a", ConsolePort: 6000}}, "even port in 5554..5584"},
		{"explicit port collision", []Profile{{Name: "a", AVD: "avd-a", ConsolePort: 5554}, {Name: "b", AVD: "avd-b", ConsolePort: 5554}}, "already assigned"},
		{"auto ports unique", []Profile{{Name: "a", AVD: "avd-a"}, {Name: "b", AVD: "avd-b"}}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := NormalizeProfiles(tt.profiles)
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tt.wantErr != "" && err == nil:
				t.Fatalf("expected error containing %q, got nil", tt.wantErr)
			case tt.wantErr != "" && !strings.Contains(err.Error(), tt.wantErr):
				t.Fatalf("error %q does not contain %q", err, tt.wantErr)
			}
			if tt.wantErr == "" {
				seen := map[int]bool{}
				for _, p := range tt.profiles {
					if seen[p.ConsolePort] {
						t.Fatalf("duplicate assigned port %d", p.ConsolePort)
					}
					seen[p.ConsolePort] = true
				}
			}
		})
	}
}

func TestNormalizeProfiles_AutoPortSearchesFromBottom(t *testing.T) {
	// A later auto-assign profile must not inherit a cursor past the
	// range end after an explicit high port; it wraps to the lowest free.
	profiles := []Profile{
		{Name: "a", AVD: "avd-a", ConsolePort: 5584},
		{Name: "b", AVD: "avd-b"},
	}
	if err := NormalizeProfiles(profiles); err != nil {
		t.Fatalf("NormalizeProfiles: %v", err)
	}
	if profiles[1].ConsolePort != 5554 {
		t.Errorf("auto port after explicit 5584 = %d, want 5554", profiles[1].ConsolePort)
	}
}

func TestNormalizeProfiles_PortExhaustion(t *testing.T) {
	var profiles []Profile
	for i := 0; i < (DefaultConsolePortMax-DefaultConsolePortMin)/2+1; i++ {
		port := DefaultConsolePortMin + 2*i
		profiles = append(profiles, Profile{
			Name: fmt.Sprintf("em%d", i), AVD: fmt.Sprintf("avd-%d", i), ConsolePort: port,
		})
	}
	profiles = append(profiles, Profile{Name: "overflow", AVD: "avd-overflow"})
	err := NormalizeProfiles(profiles)
	if err == nil || !strings.Contains(err.Error(), "no free even console port") {
		t.Fatalf("NormalizeProfiles err = %v, want exhaustion error", err)
	}
}

func TestLoadProfiles_MissingFileAndEmptyPath(t *testing.T) {
	got, err := LoadProfiles("")
	if err != nil || got != nil {
		t.Fatalf(`LoadProfiles("") = %v, %v; want nil, nil`, got, err)
	}
	if _, err := LoadProfiles("/nonexistent/emulators.yaml"); err == nil {
		t.Fatal("expected error for missing file")
	}
}

func TestLoadProfiles_ParsesFile(t *testing.T) {
	path := writeTempFile(t, `
emulators:
  - name: dev
    avd: pixel_api34
    ram_mb: 4096
  - name: tablet
    avd: tablet_api34
    console_port: 5560
`)
	profiles, err := LoadProfiles(path)
	if err != nil {
		t.Fatalf("LoadProfiles: %v", err)
	}
	if len(profiles) != 2 {
		t.Fatalf("got %d profiles, want 2", len(profiles))
	}
	if profiles[0].RAMMB != 4096 || profiles[0].ConsolePort != 5554 {
		t.Errorf("profile 0 = %+v", profiles[0])
	}
	if profiles[1].ConsolePort != 5560 || profiles[1].RAMMB != DefaultRAMMB {
		t.Errorf("profile 1 = %+v", profiles[1])
	}
}

func TestManagerList(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"adb devices": "List of devices attached\nemulator-5554\tdevice\n",
	}}
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{
		Name: "dev", AVD: "pixel_api34",
	})
	states, err := m.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(states) != 1 {
		t.Fatalf("got %d states, want 1", len(states))
	}
	if !states[0].Running || states[0].ConsolePort != 5554 {
		t.Errorf("state = %+v, want running, port 5554", states[0])
	}
}

func TestManagerStart_BuildsArgvAndWaitsForBoot(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"adb devices": "List of devices attached\n",
		"adb -s emulator-5554 shell getprop sys.boot_completed": "1\n",
	}}
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "pixel_api34", Headless: true})
	if err := m.Start(context.Background(), "dev"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	started := l.startedArgv()
	if len(started) != 1 {
		t.Fatalf("launcher called %d times, want 1", len(started))
	}
	got := strings.Join(started[0], " ")
	for _, want := range []string{
		"emulator", "-avd pixel_api34", "-port 5554",
		"-no-window", "-no-audio", "-no-boot-anim",
		"-memory 2048", "-cores 2",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("start argv %q missing %q", got, want)
		}
	}
	logs := l.logPaths()
	if !strings.HasSuffix(logs[0], "dev.log") {
		t.Errorf("log path = %q", logs[0])
	}
}

func TestManagerStart_AlreadyRunningIsNoop(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"adb devices": "List of devices attached\nemulator-5554\tdevice\n",
	}}
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "pixel_api34"})
	if err := m.Start(context.Background(), "dev"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if n := len(l.startedArgv()); n != 0 {
		t.Fatalf("launcher called %d times, want 0", n)
	}
}

func TestManagerStart_BootTimeout(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"adb devices": "List of devices attached\n",
		"adb -s emulator-5554 shell getprop sys.boot_completed": "",
	}}
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a", BootTimeout: 1})
	err := m.Start(context.Background(), "dev")
	if err == nil || !strings.Contains(err.Error(), "did not finish booting") {
		t.Fatalf("Start err = %v, want boot timeout", err)
	}
	if !strings.Contains(err.Error(), "dev.log") {
		t.Errorf("Start err %q should surface the emulator log path", err)
	}
	if killed := l.killedPIDs(); len(killed) != 1 || killed[0] != 4242 {
		t.Errorf("killed = %v, want [4242] (post-spawn failure must not orphan the child)", killed)
	}
}

func TestManagerStart_ChildExitsImmediately(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"adb devices": "List of devices attached\n",
	}}
	l := &fakeLauncher{exitImmediately: true}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a", BootTimeout: 120})
	done := make(chan error, 1)
	go func() { done <- m.Start(context.Background(), "dev") }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "exited before finishing boot") {
			t.Fatalf("Start err = %v, want immediate exit detection", err)
		}
		if !strings.Contains(err.Error(), "dev.log") {
			t.Errorf("Start err %q should surface the emulator log path", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start blocked despite child exit; want immediate failure")
	}
	if killed := l.killedPIDs(); len(killed) != 0 {
		t.Errorf("killed = %v, want none (child already exited on its own)", killed)
	}
}

func TestManagerStop_OfflineEmulatorIsKilled(t *testing.T) {
	r := newSerialRunner()
	r.add("emulator-5554", "offline")
	m := newTestManager(t, r, &fakeLauncher{}, Profile{Name: "dev", AVD: "a"})
	if err := m.Stop(context.Background(), "dev"); err != nil {
		t.Fatalf("Stop on offline emulator: %v", err)
	}
	if r.has("emulator-5554") {
		t.Error("offline serial still listed; emu kill must detach it")
	}
}

func TestManagerStart_OfflineEmulatorNotDoubleSpawned(t *testing.T) {
	r := newSerialRunner()
	r.add("emulator-5554", "offline")
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a"})
	if err := m.Start(context.Background(), "dev"); err != nil {
		t.Fatalf("Start with offline emulator present: %v", err)
	}
	if n := len(l.startedArgv()); n != 0 {
		t.Fatalf("launcher called %d times, want 0 (offline serial already present)", n)
	}
}

// countingLauncher records the maximum number of concurrently in-flight
// StartDetached calls, to assert per-profile serialization.
type countingLauncher struct {
	inner    *fakeLauncher
	inFlight *int32
	maxSeen  *int32
}

func (c countingLauncher) StartDetached(argv []string, logPath string) (int, <-chan struct{}, error) {
	n := atomic.AddInt32(c.inFlight, 1)
	for {
		old := atomic.LoadInt32(c.maxSeen)
		if n <= old || atomic.CompareAndSwapInt32(c.maxSeen, old, n) {
			break
		}
	}
	defer atomic.AddInt32(c.inFlight, -1)
	time.Sleep(30 * time.Millisecond)
	return c.inner.StartDetached(argv, logPath)
}

func (c countingLauncher) Kill(pid int) error { return c.inner.Kill(pid) }

func (c countingLauncher) LogDir() string { return c.inner.LogDir() }

func TestManagerStart_SerializesConcurrentCalls(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"adb devices": "List of devices attached\n",
	}}
	inner := &fakeLauncher{}
	var inFlight, maxSeen int32
	m := newTestManager(t, r, countingLauncher{inner: inner, inFlight: &inFlight, maxSeen: &maxSeen},
		Profile{Name: "dev", AVD: "a", BootTimeout: 1})
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = m.Start(context.Background(), "dev")
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err == nil || !strings.Contains(err.Error(), "did not finish booting") {
			t.Errorf("Start[%d] err = %v, want boot timeout", i, err)
		}
	}
	if got := atomic.LoadInt32(&maxSeen); got != 1 {
		t.Fatalf("max concurrent StartDetached = %d, want 1 (serialized per profile)", got)
	}
}

// blockingLauncher stalls inside StartDetached until released, so a test can
// hold the Start profile lock open deterministically.
type blockingLauncher struct {
	entered   chan struct{}
	release   chan struct{}
	enterOnce sync.Once
}

func (b *blockingLauncher) StartDetached(_ []string, _ string) (int, <-chan struct{}, error) {
	b.enterOnce.Do(func() { close(b.entered) })
	<-b.release
	return 4242, make(chan struct{}), nil
}

func (b *blockingLauncher) Kill(int) error { return nil }

func (b *blockingLauncher) LogDir() string { return "" }

func TestManagerStop_SerializesWithStart(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"adb devices": "List of devices attached\n",
	}}
	l := &blockingLauncher{entered: make(chan struct{}), release: make(chan struct{})}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a", BootTimeout: 1})
	startDone := make(chan error, 1)
	go func() { startDone <- m.Start(context.Background(), "dev") }()
	<-l.entered // Start holds the profile lock and is stuck in StartDetached.
	stopDone := make(chan error, 1)
	go func() { stopDone <- m.Stop(context.Background(), "dev") }()
	select {
	case err := <-stopDone:
		t.Fatalf("Stop completed (%v) while Start held the profile lock", err)
	case <-time.After(150 * time.Millisecond):
	}
	close(l.release)
	select {
	case err := <-startDone:
		if err == nil || !strings.Contains(err.Error(), "did not finish booting") {
			t.Errorf("Start err = %v, want boot timeout", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not finish after release")
	}
	select {
	case err := <-stopDone:
		if !errors.Is(err, ErrNotRunning) {
			t.Errorf("Stop err = %v, want ErrNotRunning", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not proceed after Start released the lock")
	}
}

func TestManagerLogPath_PerUserDir(t *testing.T) {
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Skipf("no user cache dir: %v", err)
	}
	r := &fakeRunner{}
	l := NewRealLauncher("")
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a"})
	got := m.logPath("dev")
	wantPrefix := filepath.Join(cache, "famclaw-emulators") + string(os.PathSeparator)
	if !strings.HasPrefix(got, wantPrefix) {
		t.Errorf("logPath = %q, want prefix %q", got, wantPrefix)
	}
	if !strings.HasSuffix(got, "dev.log") {
		t.Errorf("logPath = %q, want suffix dev.log", got)
	}
}

func TestManagerLogPath_ConfiguredDirHonored(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "custom-logs")
	l := NewRealLauncher(dir)
	r := &fakeRunner{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a"})
	got := m.logPath("dev")
	if want := filepath.Join(dir, "dev.log"); got != want {
		t.Errorf("logPath = %q, want %q (caller-supplied logDir must not be bypassed)", got, want)
	}
}

func TestManagerStop(t *testing.T) {
	r := newSerialRunner()
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a"})
	if err := m.Stop(context.Background(), "dev"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Stop while down = %v, want ErrNotRunning", err)
	}
	r.add("emulator-5554", "device")
	if err := m.Stop(context.Background(), "dev"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if r.has("emulator-5554") {
		t.Error("serial still listed after Stop; emu kill must detach it")
	}
}

func TestManagerStop_WaitForGoneIsBounded(t *testing.T) {
	r := newSerialRunner("emulator-5554")
	r.persist = true // adb keeps listing the serial even after the kill.
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a"})
	m.stopWait = 50 * time.Millisecond
	done := make(chan error, 1)
	go func() { done <- m.Stop(context.Background(), "dev") }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "still listed by adb") {
			t.Fatalf("Stop err = %v, want bounded wait failure", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Stop blocked past the bounded post-kill wait")
	}
}

func TestManagerStart_CancellationKeepsChildRunning(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"adb devices": "List of devices attached\n",
		"adb -s emulator-5554 shell getprop sys.boot_completed": "",
	}}
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a", BootTimeout: 120})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Start(ctx, "dev") }()
	// Wait until Start is inside waitBoot, then cancel the caller's ctx.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(l.startedArgv()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Start err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after cancellation")
	}
	if killed := l.killedPIDs(); len(killed) != 0 {
		t.Errorf("killed = %v, want none (cancellation is not a launch failure; child must keep booting)", killed)
	}
}

func TestManagerHealth(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"adb devices": "List of devices attached\nemulator-5554\tdevice\n",
		"adb -s emulator-5554 shell getprop sys.boot_completed": "1\n",
		"adb -s emulator-5554 shell dumpsys power":              "Display Power: state=ON\nmScreenOn=true\n",
		"adb -s emulator-5554 logcat -d -b events -t 50":        "--------- beginning of events\n01-01 00:00:00.000  500  500 I am_anr : [0,com.example,347,Application Not Responding]\n",
	}}
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a"})
	h, err := m.Health(context.Background(), "dev")
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if !h.Running || !h.Booted || h.Screen != "on" || !strings.Contains(h.ANR, "com.example") {
		t.Errorf("health = %+v, want running/booted/screen on with ANR", h)
	}
}

func TestManagerHealth_Down(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"adb devices": "List of devices attached\n",
	}}
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a"})
	h, err := m.Health(context.Background(), "dev")
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if h.Running || h.Booted || h.Screen != "unknown" {
		t.Errorf("health = %+v, want all down", h)
	}
}

func TestHelpers(t *testing.T) {
	if got := screenState("mScreenOn=false"); got != "off" {
		t.Errorf("screenState off = %q", got)
	}
	if got := screenState("random output"); got != "unknown" {
		t.Errorf("screenState unknown = %q", got)
	}
	anr := lastANR("01-01 I am_anr : [0,com.a,1,x]\n01-02 I am_anr : [0,com.b,2,y]\n")
	if !strings.Contains(anr, "com.b") {
		t.Errorf("lastANR = %q, want last line", anr)
	}
}
