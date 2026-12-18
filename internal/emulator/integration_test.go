//go:build integration

package emulator_test

// Integration test for the real emulator lifecycle. It never runs as part of
// `go test ./...`; opt in with:
//
//	FAMCLAW_EMULATOR_IT=1 go test -tags integration ./internal/emulator/ -run TestEmulatorIntegration -v -timeout 15m
//
// Requirements: ANDROID_HOME with emulator + adb on PATH, a system image
// installed, and the AVD referenced by the profile already created
// (e.g. `avdmanager create avd -n famclaw_it_avd -k <system-image-pkg>`).
// The test starts the AVD headless, checks health, and stops it again.
// AVD create/delete is operator-owned and intentionally not part of the
// shipped MCP surface.

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/emulator"
)

func TestEmulatorIntegration(t *testing.T) {
	if os.Getenv("FAMCLAW_EMULATOR_IT") != "1" {
		t.Skip("set FAMCLAW_EMULATOR_IT=1 to run emulator integration tests")
	}
	for _, bin := range []string{"emulator", "adb"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not on PATH: %v", bin, err)
		}
	}
	profile := emulator.Profile{
		Name:        "it",
		AVD:         "famclaw_it_avd",
		Headless:    true,
		BootTimeout: 300,
	}
	m, err := emulator.NewManager([]emulator.Profile{profile},
		emulator.NewRealRunner(), emulator.NewRealLauncher(""))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()

	t.Cleanup(func() {
		_ = m.Stop(context.WithoutCancel(ctx), "it")
	})

	if err := m.Start(ctx, "it"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	h, err := m.Health(ctx, "it")
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if !h.Running || !h.Booted {
		t.Fatalf("health = %+v, want running+booted", h)
	}
	if err := m.Stop(ctx, "it"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if h, err := m.Health(ctx, "it"); err != nil || h.Running {
		t.Fatalf("after stop health = %+v err = %v", h, err)
	}
}
