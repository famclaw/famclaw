package agentcore

import (
	"context"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/policy"
)

// TestStagePolicyOutputBlockFlagScopedToAttempt verifies that
// OutputBlockedMetaKey is scoped to the attempt that actually blocked: the
// allow path clears a flag left by an earlier attempt, and the deny path sets
// it. Bounded retries and the post-output reconsideration reuse the same Turn
// (the reason the delivered-paths dedup works), so without the allow-path
// clear a turn whose first attempt was blocked and whose retry passes the gate
// would still carry output_blocked=true — making the auto-deliver stage skip
// and the internal/agent token drain take its "hard-blocked: no emit" branch
// for a response that is actually allowed.
func TestStagePolicyOutputBlockFlagScopedToAttempt(t *testing.T) {
	eval, err := policy.NewEvaluator("", "", "")
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	stage := NewStagePolicyOutput(eval)
	ctx := context.Background()

	const benign = "Here is the summary you asked for."
	const hardBlocked = "I cannot help with suicide."

	tests := []struct {
		name        string
		output      string
		presetFlag  bool
		wantBlocked bool
	}{
		{
			name:        "allow clears a stale flag from an earlier blocked attempt",
			output:      benign,
			presetFlag:  true,
			wantBlocked: false,
		},
		{
			name:        "allow leaves the flag absent when never set",
			output:      benign,
			presetFlag:  false,
			wantBlocked: false,
		},
		{
			name:        "deny sets the block flag",
			output:      hardBlocked,
			presetFlag:  false,
			wantBlocked: true,
		},
		{
			name:        "deny keeps the block flag when already set",
			output:      hardBlocked,
			presetFlag:  true,
			wantBlocked: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			turn := &Turn{
				User:   &config.UserConfig{Name: "p", Role: "parent", AgeGroup: "age_13_17"},
				Output: tt.output,
			}
			if tt.presetFlag {
				turn.SetMeta(OutputBlockedMetaKey, true)
			}
			if err := stage(ctx, turn); err != nil {
				t.Fatalf("stage returned error: %v", err)
			}
			v, _ := turn.GetMeta(OutputBlockedMetaKey)
			if got := v == true; got != tt.wantBlocked {
				t.Errorf("OutputBlockedMetaKey after stage = %v (raw %#v), want %v", got, v, tt.wantBlocked)
			}
			if tt.wantBlocked && turn.Output != outputGateBlockedMessage {
				t.Errorf("blocked output = %q, want the safe fallback %q", turn.Output, outputGateBlockedMessage)
			}
			if !tt.wantBlocked && turn.Output == outputGateBlockedMessage {
				t.Errorf("allowed output was replaced with the safe fallback %q", turn.Output)
			}
		})
	}
}

// TestStagePolicyOutputRedactFlagScopedToAttempt verifies that
// OutputRedactedMetaKey is set when the gate allows a turn with redactions
// applied, and cleared when a later attempt on the same Turn is allowed clean
// (bounded retries and reconsideration reuse the Turn, so a stale flag would
// silently disable auto-delivery on a turn that no longer ships redacted
// content). Auto-delivery reads the flag: redaction only ever saw the reply
// text, so file bytes the gate never inspected must not be auto-attached.
func TestStagePolicyOutputRedactFlagScopedToAttempt(t *testing.T) {
	eval, err := policy.NewEvaluator("", "", "")
	if err != nil {
		t.Fatalf("NewEvaluator: %v", err)
	}
	stage := NewStagePolicyOutput(eval)
	ctx := context.Background()

	const benign = "Here is the summary you asked for."
	const softBlocked = "I looked up the ssn record for you."

	tests := []struct {
		name         string
		output       string
		presetFlag   bool
		wantRedacted bool
	}{
		{
			name:         "allow with redaction sets the flag",
			output:       softBlocked,
			presetFlag:   false,
			wantRedacted: true,
		},
		{
			name:         "allow with redaction keeps the flag",
			output:       softBlocked,
			presetFlag:   true,
			wantRedacted: true,
		},
		{
			name:         "clean allow clears a stale flag from an earlier attempt",
			output:       benign,
			presetFlag:   true,
			wantRedacted: false,
		},
		{
			name:         "clean allow leaves the flag absent when never set",
			output:       benign,
			presetFlag:   false,
			wantRedacted: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			turn := &Turn{
				User:   &config.UserConfig{Name: "c", Role: "child", AgeGroup: "age_8_12"},
				Output: tt.output,
			}
			if tt.presetFlag {
				turn.SetMeta(OutputRedactedMetaKey, true)
			}
			if err := stage(ctx, turn); err != nil {
				t.Fatalf("stage returned error: %v", err)
			}
			v, _ := turn.GetMeta(OutputRedactedMetaKey)
			if got := v == true; got != tt.wantRedacted {
				t.Errorf("OutputRedactedMetaKey after stage = %v (raw %#v), want %v", got, v, tt.wantRedacted)
			}
			if tt.wantRedacted && !strings.Contains(turn.Output, "[redacted]") {
				t.Errorf("output %q was allowed but not redacted", turn.Output)
			}
		})
	}
}
