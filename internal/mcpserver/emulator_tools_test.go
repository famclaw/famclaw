package mcpserver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/emulator"
	"github.com/mark3labs/mcp-go/mcp"
)

// fakeEmu is the EmulatorAPI test double: it records calls and serves
// canned results, so dispatch tests never spawn an emulator.
type fakeEmu struct {
	listStates []emulator.ProfileState
	listErr    error
	startErr   error
	stopErr    error
	health     emulator.Health
	started    []string
	stopped    []string
}

func (f *fakeEmu) List(context.Context) ([]emulator.ProfileState, error) {
	return f.listStates, f.listErr
}

func (f *fakeEmu) Start(_ context.Context, name string) error {
	f.started = append(f.started, name)
	return f.startErr
}

func (f *fakeEmu) Stop(_ context.Context, name string) error {
	f.stopped = append(f.stopped, name)
	return f.stopErr
}

func (f *fakeEmu) Health(context.Context, string) (emulator.Health, error) {
	return f.health, nil
}

func emulatorPolicy() *PolicyConfig {
	p := initPolicy(false)
	p.Tools["emulator"] = true
	return p
}

func TestDispatch_EmulatorList(t *testing.T) {
	fake := newFakeADB()
	pe := NewPolicyEngine(emulatorPolicy(), newTestExecutor(t, fake))
	emu := &fakeEmu{listStates: []emulator.ProfileState{
		{Name: "dev", AVD: "pixel_api34", Running: true, ConsolePort: 5554},
	}}
	pe.SetEmulatorManager(emu)
	res, err := dispatch(context.Background(), pe, "emulator.list", nil)
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	got := resultText(res)
	if !strings.Contains(got, `"name":"dev"`) || !strings.Contains(got, `"running":true`) {
		t.Errorf("emulator.list result = %q", got)
	}
	if n := len(fake.calls()); n != 0 {
		t.Errorf("emulator.list must not touch adb, got %d calls", n)
	}
}

func TestDispatch_EmulatorStartStop(t *testing.T) {
	fake := newFakeADB()
	pe := NewPolicyEngine(emulatorPolicy(), newTestExecutor(t, fake))
	emu := &fakeEmu{health: emulator.Health{Name: "dev", Running: true, Booted: true, Screen: "on"}}
	pe.SetEmulatorManager(emu)
	ctx := context.Background()

	res, err := dispatch(ctx, pe, "emulator.start", map[string]any{"name": "dev"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if !strings.Contains(resultText(res), `"running":true`) {
		t.Errorf("start result = %q", resultText(res))
	}
	if len(emu.started) != 1 || emu.started[0] != "dev" {
		t.Errorf("started = %v", emu.started)
	}

	res, err = dispatch(ctx, pe, "emulator.stop", map[string]any{"name": "dev"})
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if !strings.Contains(resultText(res), `stopped "dev"`) {
		t.Errorf("stop result = %q", resultText(res))
	}
	if len(emu.stopped) != 1 {
		t.Errorf("stopped = %v", emu.stopped)
	}
}

func TestDispatch_EmulatorMissingName(t *testing.T) {
	fake := newFakeADB()
	pe := NewPolicyEngine(emulatorPolicy(), newTestExecutor(t, fake))
	pe.SetEmulatorManager(&fakeEmu{})
	res, err := dispatch(context.Background(), pe, "emulator.start", map[string]any{})
	if err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if !strings.Contains(resultText(res), "non-empty name") {
		t.Errorf("result = %q", resultText(res))
	}
}

func TestDispatch_EmulatorNotConfigured(t *testing.T) {
	fake := newFakeADB()
	pe := NewPolicyEngine(emulatorPolicy(), newTestExecutor(t, fake))
	for _, tool := range []string{"emulator.list", "emulator.start", "emulator.stop"} {
		res, err := dispatch(context.Background(), pe, tool, map[string]any{"name": "dev"})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		if !strings.Contains(resultText(res), "not configured") {
			t.Errorf("%s result = %q", tool, resultText(res))
		}
	}
}

func TestToolList_EmulatorOffByDefault(t *testing.T) {
	c := inProcessClient(t, initPolicy(false))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := c.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	for _, tl := range res.Tools {
		if strings.HasPrefix(tl.Name, "emulator.") {
			t.Errorf("emulator tools must not be registered when policy.Tools[emulator] is off, got %q", tl.Name)
		}
	}
}
