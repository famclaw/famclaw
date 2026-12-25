// Glue tests for auto-delivery of tool-produced files (issue #552): the
// agent must wire the agentcore auto-deliver stage to the real filesend
// confinement/delivery path, record explicit send_file deliveries on the
// turn so they are never duplicated, and never deliver paths outside the
// sandbox or filesend.extra_read_dirs.
package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/policy"
)

type countingFileSender struct {
	calls int
	last  gateway.OutboundFile
}

func (c *countingFileSender) SendFile(_ context.Context, _ gateway.OutboundDestination, file gateway.OutboundFile, _ string) error {
	c.calls++
	c.last = file
	return nil
}

// allowAllToolPolicy is a ToolPolicyEvaluator that always allows, standing
// in for the OPA evaluator the real agent injects.
type allowAllToolPolicy struct{}

func (allowAllToolPolicy) EvaluateToolCall(_ context.Context, _ policy.ToolCallInput) (policy.ToolDecision, error) {
	return policy.ToolDecision{Allow: true}, nil
}

func newAutoDeliverAgent(t *testing.T, sender gateway.FileSender) (*Agent, string, string) {
	t.Helper()
	outbox := t.TempDir()
	img := filepath.Join(outbox, "image.png")
	if err := os.WriteFile(img, []byte("image-bytes"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	other := filepath.Join(outbox, "other.png")
	if err := os.WriteFile(other, []byte("other-bytes"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	a, _ := newSendFileAgent(t, sender, gateway.MsgContext{Gateway: "discord", ExternalID: "user-9"})
	a.cfg.FileSend = config.FileSendConfig{ExtraReadDirs: []string{outbox}}
	return a, img, other
}

// TestAutoDeliverStageGlue pins the end-to-end turn behavior: an explicit
// send_file delivery is recorded on the turn and not duplicated by the
// auto-deliver stage, an unsent tool-produced file in extra_read_dirs is
// delivered exactly once, and a path outside the allowed roots is never
// delivered.
func TestAutoDeliverStageGlue(t *testing.T) {
	sender := &countingFileSender{}
	a, img, other := newAutoDeliverAgent(t, sender)
	turn := &agentcore.Turn{User: &config.UserConfig{Name: "tester", Role: "parent"}}

	// The model sends image.png itself via builtin__send_file.
	handler := a.makeBuiltinHandlerFor(turn, nil)
	if _, err := handler(context.Background(), "builtin__send_file", map[string]any{"path": img}); err != nil {
		t.Fatalf("send_file: %v", err)
	}
	if sender.calls != 1 {
		t.Fatalf("send_file delivered %d times, want 1", sender.calls)
	}

	// A tool produced other.png (returned as JSON) and the model forgot to
	// send it; image.png also appears in a tool result but was already sent.
	turn.ToolCalls = []agentcore.ToolResult{{
		ToolName:    "mcp__image__generate",
		Args:        map[string]any{},
		Output:      `{"path":"` + other + `"}`,
		Outcome:     agentcore.OutcomeSuccess,
		Disposition: agentcore.DispositionAttempted,
	}, {
		ToolName:    "mcp__image__generate",
		Args:        map[string]any{},
		Output:      `{"path":"` + img + `"}`,
		Outcome:     agentcore.OutcomeSuccess,
		Disposition: agentcore.DispositionAttempted,
	}}

	deps := *a.autoDeliverDeps(turn)
	deps.PolicyEval = allowAllToolPolicy{}
	stage := agentcore.NewStageAutoDeliverFiles(deps)
	if err := stage(context.Background(), turn); err != nil {
		t.Fatalf("auto-deliver stage: %v", err)
	}
	if sender.calls != 2 {
		t.Fatalf("delivered %d times total, want 2 (image.png once via send_file, other.png once auto)", sender.calls)
	}
	if sender.last.Name != "other.png" || string(sender.last.Data) != "other-bytes" {
		t.Errorf("auto-delivered = %q/%q, want other.png/other-bytes", sender.last.Name, sender.last.Data)
	}

	// A pipeline re-run on the same turn must not deliver anything again.
	if err := stage(context.Background(), turn); err != nil {
		t.Fatalf("auto-deliver stage re-run: %v", err)
	}
	if sender.calls != 2 {
		t.Fatalf("re-run delivered again: calls = %d, want 2", sender.calls)
	}
}

// denyAllToolPolicy is a ToolPolicyEvaluator that always denies.
type denyAllToolPolicy struct{}

func (denyAllToolPolicy) EvaluateToolCall(_ context.Context, _ policy.ToolCallInput) (policy.ToolDecision, error) {
	return policy.ToolDecision{Allow: false}, nil
}

// TestAutoDeliverPolicyGate pins that auto-delivery honors the same OPA
// tool_policy role gate as an explicit send_file call: a denied decision
// (or a missing evaluator) delivers nothing.
func TestAutoDeliverPolicyGate(t *testing.T) {
	tests := []struct {
		name    string
		policyE agentcore.ToolPolicyEvaluator
	}{
		{name: "tool_policy denial skips delivery", policyE: denyAllToolPolicy{}},
		{name: "missing evaluator fails closed", policyE: nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sender := &countingFileSender{}
			a, img, _ := newAutoDeliverAgent(t, sender)
			turn := &agentcore.Turn{User: &config.UserConfig{Name: "tester", Role: "child"}, ToolCalls: []agentcore.ToolResult{{
				ToolName:    "mcp__image__generate",
				Args:        map[string]any{},
				Output:      `{"path":"` + img + `"}`,
				Outcome:     agentcore.OutcomeSuccess,
				Disposition: agentcore.DispositionAttempted,
			}}}
			deps := *a.autoDeliverDeps(turn)
			deps.PolicyEval = tc.policyE
			stage := agentcore.NewStageAutoDeliverFiles(deps)
			if err := stage(context.Background(), turn); err != nil {
				t.Fatalf("auto-deliver stage: %v", err)
			}
			if sender.calls != 0 {
				t.Fatalf("delivered %d files despite policy denial, want 0", sender.calls)
			}
		})
	}
}

// TestAutoDeliverDepsNilEvaluatorStaysNilInterface pins the typed-nil fix:
// an agent whose evaluator is nil must produce deps whose PolicyEval is a
// true nil interface (not a typed-nil *policy.Evaluator), so the stage's
// `PolicyEval == nil` fail-closed guard fires instead of panicking on a nil
// receiver method call.
func TestAutoDeliverDepsNilEvaluatorStaysNilInterface(t *testing.T) {
	sender := &countingFileSender{}
	a, img, _ := newAutoDeliverAgent(t, sender)
	turn := &agentcore.Turn{User: &config.UserConfig{Name: "tester", Role: "child"}, ToolCalls: []agentcore.ToolResult{{
		ToolName:    "mcp__image__generate",
		Args:        map[string]any{},
		Output:      `{"path":"` + img + `"}`,
		Outcome:     agentcore.OutcomeSuccess,
		Disposition: agentcore.DispositionAttempted,
	}}}
	deps := a.autoDeliverDeps(turn)
	if deps.PolicyEval != nil {
		t.Fatalf("PolicyEval = %#v, want a nil interface (typed nil would defeat the fail-closed guard)", deps.PolicyEval)
	}
	stage := agentcore.NewStageAutoDeliverFiles(*deps)
	if err := stage(context.Background(), turn); err != nil {
		t.Fatalf("auto-deliver stage: %v", err)
	}
	if sender.calls != 0 {
		t.Fatalf("delivered %d files with a nil evaluator, want 0", sender.calls)
	}
}

// TestAutoDeliverConfinement pins that auto-delivery never escapes the
// sandbox / filesend.extra_read_dirs boundary: a path outside both is not a
// delivery candidate, and neither is a relative-path traversal.
func TestAutoDeliverConfinement(t *testing.T) {
	sender := &countingFileSender{}
	a, _, _ := newAutoDeliverAgent(t, sender)
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	turn := &agentcore.Turn{User: &config.UserConfig{Name: "tester", Role: "parent"}, ToolCalls: []agentcore.ToolResult{
		{
			ToolName:    "mcp__image__generate",
			Args:        map[string]any{},
			Output:      `{"path":"` + secret + `"}`,
			Outcome:     agentcore.OutcomeSuccess,
			Disposition: agentcore.DispositionAttempted,
		},
		{
			ToolName:    "mcp__image__generate",
			Args:        map[string]any{},
			Output:      `{"path":"../../etc/passwd"}`,
			Outcome:     agentcore.OutcomeSuccess,
			Disposition: agentcore.DispositionAttempted,
		},
	}}
	deps := *a.autoDeliverDeps(turn)
	deps.PolicyEval = allowAllToolPolicy{}
	stage := agentcore.NewStageAutoDeliverFiles(deps)
	if err := stage(context.Background(), turn); err != nil {
		t.Fatalf("auto-deliver stage: %v", err)
	}
	if sender.calls != 0 {
		t.Fatalf("delivered %d files outside allowed roots, want 0", sender.calls)
	}
}
