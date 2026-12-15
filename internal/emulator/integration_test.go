//go:build integration

package emulator_test

// Integration test for the real emulator lifecycle. It never runs as part of
// `go test ./...`; opt in with:
//
//	FAMCLAW_EMULATOR_IT=1 go test -tags integration ./internal/emulator/ -run TestEmulatorIntegration -v -timeout 15m
//
// Requirements: ANDROID_HOME with emulator + avdmanager on PATH, a system
// image installed (see Profile.SystemImagePackage), and KVM or equivalent
// hardware acceleration. The test creates a throwaway AVD, starts it
// headless, checks health, saves/loads a snapshot, restarts it, and deletes
// the AVD again.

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
	for _, bin := range []string{"emulator", "avdmanager", "adb"} {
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
		_ = m.Delete(context.WithoutCancel(ctx), "it")
	})

	if err := m.Create(ctx, "it"); err != nil {
		t.Fatalf("Create: %v", err)
	}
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
	if err := m.SnapshotSave(ctx, "it", "it_snap"); err != nil {
		t.Fatalf("SnapshotSave: %v", err)
	}
	if err := m.Stop(ctx, "it"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := m.Start(ctx, "it"); err != nil {
		t.Fatalf("restart Start: %v", err)
	}
	if h, err := m.Health(ctx, "it"); err != nil || !h.Running {
		t.Fatalf("after restart health = %+v err = %v", h, err)
	}
}
