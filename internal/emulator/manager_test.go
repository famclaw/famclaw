package emulator

import (
	"context"
	"errors"
	"strings"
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

func (f *fakeRunner) called(argv ...string) bool {
	key := strings.Join(argv, " ")
	for _, call := range f.calls {
		if strings.Join(call, " ") == key {
			return true
		}
	}
	return false
}

// fakeLauncher records StartDetached invocations instead of spawning.
type fakeLauncher struct {
	started [][]string
	logs    []string
	err     error
}

func (f *fakeLauncher) StartDetached(argv []string, logPath string) (int, error) {
	f.started = append(f.started, argv)
	f.logs = append(f.logs, logPath)
	if f.err != nil {
		return 0, f.err
	}
	return 4242, nil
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
	if p.API != DefaultAPI || p.Arch != DefaultArch || p.ImageSource != DefaultImageSource {
		t.Errorf("image defaults not applied: %+v", p)
	}
	if p.RAMMB != DefaultRAMMB || p.Cores != DefaultCores || p.BootTimeout != DefaultBootTimeout {
		t.Errorf("resource defaults not applied: %+v", p)
	}
	if p.ConsolePort != 5554 {
		t.Errorf("first auto port = %d, want 5554", p.ConsolePort)
	}
	if p.Serial() != "emulator-5554" {
		t.Errorf("Serial() = %q", p.Serial())
	}
	if got, want := p.SystemImagePackage(), "system-images;android-34;google_apis;x86_64"; got != want {
		t.Errorf("SystemImagePackage() = %q, want %q", got, want)
	}
}

func TestNormalizeProfiles_Validation(t *testing.T) {
	tests := []struct {
		name     string
		profiles []Profile
		wantErr  string
	}{
		{"missing name", []Profile{{AVD: "a"}}, "name is required"},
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
	if !states[0].Running || states[0].ConsolePort != 5554 || states[0].MaxRestarts != 0 {
		t.Errorf("state = %+v, want running, port 5554, max_restarts 0 (disabled by default)", states[0])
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
	if len(l.started) != 1 {
		t.Fatalf("launcher called %d times, want 1", len(l.started))
	}
	got := strings.Join(l.started[0], " ")
	for _, want := range []string{
		"emulator", "-avd pixel_api34", "-port 5554",
		"-no-window", "-no-audio", "-no-boot-anim",
		"-memory 2048", "-cores 2",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("start argv %q missing %q", got, want)
		}
	}
	if !strings.HasSuffix(l.logs[0], "dev.log") {
		t.Errorf("log path = %q", l.logs[0])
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
	if len(l.started) != 0 {
		t.Fatalf("launcher called %d times, want 0", len(l.started))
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
}

func TestManagerStop(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"adb devices":                   "List of devices attached\n",
		"adb -s emulator-5554 emu kill": "",
	}}
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a"})
	if err := m.Stop(context.Background(), "dev"); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("Stop while down = %v, want ErrNotRunning", err)
	}
	r.fixtures["adb devices"] = "List of devices attached\nemulator-5554\tdevice\n"
	if err := m.Stop(context.Background(), "dev"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !r.called("adb", "-s", "emulator-5554", "emu", "kill") {
		t.Error("emu kill not issued")
	}
}

func TestManagerCreate_AndDelete(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"avdmanager list avd": "Available Android Virtual Devices:\n",
		"avdmanager create avd -n pixel_api34 -k system-images;android-34;google_apis;x86_64 --device pixel_7": "",
		"avdmanager delete avd -n pixel_api34": "",
	}}
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "pixel_api34", DeviceProfile: "pixel_7"})
	if err := m.Create(context.Background(), "dev"); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !r.called("avdmanager", "create", "avd", "-n", "pixel_api34", "-k", "system-images;android-34;google_apis;x86_64", "--device", "pixel_7") {
		t.Errorf("create argv not matched; calls: %v", r.calls)
	}
	// Existing AVD: existence check re-runs, but no second create.
	r.fixtures["avdmanager list avd"] = "Available Android Virtual Devices:\n    Name: pixel_api34\n"
	if err := m.Create(context.Background(), "dev"); err != nil {
		t.Fatalf("Create idempotent: %v", err)
	}
	creates := 0
	for _, call := range r.calls {
		if call[0] == "avdmanager" && call[1] == "create" {
			creates++
		}
	}
	if creates != 1 {
		t.Errorf("avdmanager create ran %d times, want 1", creates)
	}
	if err := m.Delete(context.Background(), "dev"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}

func TestManagerSnapshots(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"adb devices": "List of devices attached\nemulator-5554\tdevice\n",
		"adb -s emulator-5554 emu avd snapshot save clean": "",
		"adb -s emulator-5554 emu avd snapshot load clean": "",
		"adb -s emulator-5554 emu avd snapshot delete old": "",
		"adb -s emulator-5554 emu avd snapshot list":       "clean\nold_snap\n",
	}}
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a"})
	ctx := context.Background()
	if err := m.SnapshotSave(ctx, "dev", "clean"); err != nil {
		t.Fatalf("SnapshotSave: %v", err)
	}
	if err := m.SnapshotLoad(ctx, "dev", "clean"); err != nil {
		t.Fatalf("SnapshotLoad: %v", err)
	}
	if err := m.SnapshotDelete(ctx, "dev", "old"); err != nil {
		t.Fatalf("SnapshotDelete: %v", err)
	}
	names, err := m.SnapshotList(ctx, "dev")
	if err != nil {
		t.Fatalf("SnapshotList: %v", err)
	}
	if len(names) != 2 || names[0] != "clean" || names[1] != "old_snap" {
		t.Errorf("snapshots = %v", names)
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

func TestManagerEnsureRunning_RestartBudget(t *testing.T) {
	r := &fakeRunner{fixtures: map[string]string{
		"adb devices": "List of devices attached\n",
		"adb -s emulator-5554 shell getprop sys.boot_completed": "1\n",
	}}
	l := &fakeLauncher{}
	m := newTestManager(t, r, l, Profile{Name: "dev", AVD: "a", MaxRestarts: 2})
	ctx := context.Background()
	if err := m.EnsureRunning(ctx, "dev"); err != nil {
		t.Fatalf("first EnsureRunning: %v", err)
	}
	if err := m.EnsureRunning(ctx, "dev"); err != nil {
		t.Fatalf("second EnsureRunning: %v", err)
	}
	if len(l.started) != 2 {
		t.Fatalf("launched %d times, want 2", len(l.started))
	}
	err := m.EnsureRunning(ctx, "dev")
	if !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("third EnsureRunning = %v, want ErrBudgetExhausted", err)
	}
	if len(l.started) != 2 {
		t.Errorf("budget exhausted but launched again: %d", len(l.started))
	}
}

func TestHelpers(t *testing.T) {
	avds := parseAVDNames("Available Android Virtual Devices:\n    Name: pixel_api34\n  Device: Pixel 7\n    Name: tablet\n")
	if len(avds) != 2 || avds[0] != "pixel_api34" || avds[1] != "tablet" {
		t.Errorf("parseAVDNames = %v", avds)
	}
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
