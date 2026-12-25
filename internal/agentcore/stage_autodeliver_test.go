package agentcore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/policy"
)

// fakeToolPolicy is a ToolPolicyEvaluator whose decision each test sets. It
// records the last input so tests can assert auto-delivery consults OPA with
// the same tool name and arguments an explicit send_file call would.
type fakeToolPolicy struct {
	allow   bool
	err     error
	calls   int
	lastIn  policy.ToolCallInput
	sawArgs bool
}

func (f *fakeToolPolicy) EvaluateToolCall(_ context.Context, in policy.ToolCallInput) (policy.ToolDecision, error) {
	f.calls++
	f.lastIn = in
	if in.Args != nil {
		f.sawArgs = true
	}
	if f.err != nil {
		return policy.ToolDecision{}, f.err
	}
	return policy.ToolDecision{Allow: f.allow}, nil
}

// fakeAutoDeliver wires AutoDeliverDeps against real temp files with
// call-counting delivery, so tests exercise the stage logic without the
// gateway stack.
type fakeAutoDeliver struct {
	deps         AutoDeliverDeps
	delivered    []string
	resolveOK    map[string]bool
	resolveCalls int
	policyEval   *fakeToolPolicy
}

func newFakeAutoDeliver() *fakeAutoDeliver {
	f := &fakeAutoDeliver{resolveOK: map[string]bool{}, policyEval: &fakeToolPolicy{allow: true}}
	f.deps.Resolve = func(path string) (string, bool) {
		f.resolveCalls++
		if f.resolveOK[path] {
			return path, true
		}
		return "", false
	}
	f.deps.Deliver = func(_ context.Context, absPath string) error {
		f.delivered = append(f.delivered, absPath)
		return nil
	}
	f.deps.PolicyEval = f.policyEval
	return f
}

func successToolResult(output string) ToolResult {
	return ToolResult{
		ToolName:    "mcp__image__generate",
		Args:        map[string]any{"prompt": "a cat"},
		Output:      output,
		Outcome:     OutcomeSuccess,
		Disposition: DispositionAttempted,
	}
}

// TestStageAutoDeliverFiles pins the issue #552 contract: a successful tool
// result whose JSON output carries a "path" inside the allowed roots is
// delivered exactly once per turn, explicit send_file deliveries are not
// duplicated, confined-out paths are never delivered, and unrenderable local
// markdown image links are stripped from the final text.
func TestStageAutoDeliverFiles(t *testing.T) {
	outbox := t.TempDir()
	imgPath := filepath.Join(outbox, "image.png")
	if err := os.WriteFile(imgPath, []byte("png-bytes"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	spacePath := filepath.Join(outbox, "my image.png")
	if err := os.WriteFile(spacePath, []byte("png-bytes"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	parenPath := filepath.Join(outbox, "img(1).png")
	if err := os.WriteFile(parenPath, []byte("png-bytes"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	tests := []struct {
		name          string
		toolCalls     []ToolResult
		preDelivered  []string // paths recorded as delivered before the stage runs
		output        string
		denyPolicy    bool // tool_policy denies send_file for this role
		noEvaluator   bool // PolicyEval not wired at all
		blockedOutput bool // output policy already blocked this turn
		// redactedOutput reports the output gate allowed this turn with
		// redactions applied (OutputRedactedMetaKey set).
		redactedOutput bool
		wantDelivered  []string
		wantOutput     string
	}{
		{
			name:          "tool-produced path is auto-delivered once",
			toolCalls:     []ToolResult{successToolResult(`{"path":"` + imgPath + `","status":"ok"}`)},
			wantDelivered: []string{imgPath},
		},
		{
			name:          "stage re-run does not deliver twice",
			toolCalls:     []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)},
			preDelivered:  []string{imgPath},
			wantDelivered: nil,
		},
		{
			name:          "path outside allowed roots is never delivered",
			toolCalls:     []ToolResult{successToolResult(`{"path":"/etc/passwd"}`)},
			wantDelivered: nil,
		},
		{
			name: "failed tool result is not a delivery candidate",
			toolCalls: []ToolResult{{
				ToolName:    "mcp__image__generate",
				Args:        map[string]any{},
				Output:      `{"path":"` + imgPath + `"}`,
				Error:       errAutoDeliverTest("generation failed"),
				Outcome:     OutcomeFailure,
				Disposition: DispositionAttempted,
			}},
			wantDelivered: nil,
		},
		{
			name:          "path embedded in prose output is not a candidate",
			toolCalls:     []ToolResult{successToolResult("Generated the image. Result: {\"path\": \"" + imgPath + "\"} — enjoy!")},
			wantDelivered: nil,
		},
		{
			name:          "JSON object with trailing prose is not a candidate",
			toolCalls:     []ToolResult{successToolResult(`{"path":"` + imgPath + `"}` + " Done.")},
			wantDelivered: nil,
		},
		{
			name:          "fetched page content containing a path object is not a candidate",
			toolCalls:     []ToolResult{successToolResult("<html><body>page text {\"path\": \"" + imgPath + "\"} more text</body></html>")},
			wantDelivered: nil,
		},
		{
			name:          "local markdown image link to a delivered file is stripped",
			toolCalls:     []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)},
			output:        "Here is your image: ![a cute cat](" + imgPath + ") let me know!",
			wantDelivered: []string{imgPath},
			wantOutput:    "Here is your image: a cute cat let me know!",
		},
		{
			name:          "titled markdown image link to a delivered file is stripped",
			toolCalls:     []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)},
			output:        "Here is your image: ![a cute cat](" + imgPath + ` "a title")!`,
			wantDelivered: []string{imgPath},
			wantOutput:    "Here is your image: a cute cat!",
		},
		{
			name:          "image link with a space in the path is stripped",
			toolCalls:     []ToolResult{successToolResult(`{"path":"` + spacePath + `"}`)},
			output:        "Here is your image: ![cat](" + spacePath + ")!",
			wantDelivered: []string{spacePath},
			wantOutput:    "Here is your image: cat!",
		},
		{
			name:          "image link with balanced parentheses in the path is stripped",
			toolCalls:     []ToolResult{successToolResult(`{"path":"` + parenPath + `"}`)},
			output:        "Here is your image: ![cat](" + parenPath + ")!",
			wantDelivered: []string{parenPath},
			wantOutput:    "Here is your image: cat!",
		},
		{
			name:          "image link with balanced brackets in the alt text is stripped",
			toolCalls:     []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)},
			output:        "Here is your image: ![a [cute] cat](" + imgPath + ")!",
			wantDelivered: []string{imgPath},
			wantOutput:    "Here is your image: a [cute] cat!",
		},
		{
			name:       "markdown image link outside allowed roots is preserved",
			output:     "See ![logo](/etc/passwd) for details.",
			wantOutput: "See ![logo](/etc/passwd) for details.",
		},
		{
			name:       "http image links are untouched",
			output:     "See ![logo](https://example.com/logo.png) online.",
			wantOutput: "See ![logo](https://example.com/logo.png) online.",
		},
		{
			name:       "local image link is preserved when tool_policy denies delivery",
			toolCalls:  []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)},
			output:     "Here is your image: ![a cute cat](" + imgPath + ")!",
			denyPolicy: true,
			// Delivery is denied, so the link must stay: stripping it would
			// promise an attachment that never arrives.
			wantOutput: "Here is your image: ![a cute cat](" + imgPath + ")!",
		},
		{
			name:   "local image link is preserved when no tool produced the file",
			output: "See ![cat](" + imgPath + ") online.",
			// imgPath resolves, but no tool result reports it, so it is not in
			// the delivery plan and the link is left intact.
			wantOutput: "See ![cat](" + imgPath + ") online.",
		},
		{
			name:          "tool_policy denial skips auto-delivery",
			toolCalls:     []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)},
			denyPolicy:    true,
			wantDelivered: nil,
		},
		{
			name:           "redacted turn delivers nothing",
			toolCalls:      []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)},
			redactedOutput: true,
			wantDelivered:  nil,
		},
		{
			name:          "missing tool_policy evaluator fails closed",
			toolCalls:     []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)},
			noEvaluator:   true,
			wantDelivered: nil,
		},
		{
			name:          "output-policy-blocked turn delivers nothing",
			toolCalls:     []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)},
			blockedOutput: true,
			wantDelivered: nil,
		},
		{
			name:          "error payload echoing a path is not delivered",
			toolCalls:     []ToolResult{successToolResult(`{"error":"generation failed","path":"` + imgPath + `"}`)},
			wantDelivered: nil,
		},
		{
			name:          "list payload (JSON array) is not a candidate",
			toolCalls:     []ToolResult{successToolResult(`[{"path":"` + imgPath + `"},{"name":"other.png"}]`)},
			wantDelivered: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAutoDeliver()
			f.resolveOK[imgPath] = true
			f.resolveOK[spacePath] = true
			f.resolveOK[parenPath] = true
			if tc.denyPolicy {
				f.policyEval.allow = false
			}
			if tc.noEvaluator {
				f.deps.PolicyEval = nil
			}
			stripStage := NewStageStripLocalImageLinks(f.deps)
			stage := NewStageAutoDeliverFiles(f.deps)
			turn := &Turn{User: &config.UserConfig{Name: "tester", Role: "parent"}, ToolCalls: tc.toolCalls, Output: tc.output}
			if tc.blockedOutput {
				turn.SetMeta(OutputBlockedMetaKey, true)
			}
			if tc.redactedOutput {
				turn.SetMeta(OutputRedactedMetaKey, true)
			}
			for _, p := range tc.preDelivered {
				MarkFileDelivered(turn, p)
			}
			// Mirror the pipeline order: strip runs before the output gate,
			// delivery runs after it.
			if err := stripStage(context.Background(), turn); err != nil {
				t.Fatalf("strip stage error: %v", err)
			}
			if err := stage(context.Background(), turn); err != nil {
				t.Fatalf("stage error: %v", err)
			}
			if len(f.delivered) != len(tc.wantDelivered) {
				t.Fatalf("delivered = %v, want %v", f.delivered, tc.wantDelivered)
			}
			for i, p := range tc.wantDelivered {
				if f.delivered[i] != p {
					t.Errorf("delivered[%d] = %q, want %q", i, f.delivered[i], p)
				}
			}
			if tc.wantOutput != "" && turn.Output != tc.wantOutput {
				t.Errorf("turn.Output = %q, want %q", turn.Output, tc.wantOutput)
			}
		})
	}
}

// TestStageAutoDeliverIdempotentAcrossReRuns pins that a pipeline re-run on
// the same Turn (bounded retry guards reuse it) never delivers a file twice.
func TestStageAutoDeliverIdempotentAcrossReRuns(t *testing.T) {
	outbox := t.TempDir()
	imgPath := filepath.Join(outbox, "image.png")
	if err := os.WriteFile(imgPath, []byte("png-bytes"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	f := newFakeAutoDeliver()
	f.resolveOK[imgPath] = true
	stage := NewStageAutoDeliverFiles(f.deps)
	turn := &Turn{User: &config.UserConfig{Name: "tester", Role: "parent"}, ToolCalls: []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)}}
	for i := 0; i < 3; i++ {
		if err := stage(context.Background(), turn); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if len(f.delivered) != 1 {
		t.Fatalf("delivered %d times across 3 stage runs, want 1: %v", len(f.delivered), f.delivered)
	}
}

// TestAutoDeliverPlanEvaluatedOnce pins that the two auto-delivery stages
// share one cached plan: each candidate path is Resolve-d and OPA
// tool_policy-gated exactly once per turn, not once per stage (issue #554
// review: the same tool_policy decision must not run twice per path per
// turn, and the OPA round-trips must not double on the hot chat path).
func TestAutoDeliverPlanEvaluatedOnce(t *testing.T) {
	outbox := t.TempDir()
	imgPath := filepath.Join(outbox, "image.png")
	if err := os.WriteFile(imgPath, []byte("png-bytes"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	f := newFakeAutoDeliver()
	f.resolveOK[imgPath] = true
	stripStage := NewStageStripLocalImageLinks(f.deps)
	deliverStage := NewStageAutoDeliverFiles(f.deps)
	turn := &Turn{
		User:      &config.UserConfig{Name: "tester", Role: "parent"},
		ToolCalls: []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)},
	}
	ctx := context.Background()
	if err := stripStage(ctx, turn); err != nil {
		t.Fatalf("strip stage error: %v", err)
	}
	if err := deliverStage(ctx, turn); err != nil {
		t.Fatalf("deliver stage error: %v", err)
	}
	if f.resolveCalls != 1 {
		t.Errorf("Resolve called %d times across both stages, want 1", f.resolveCalls)
	}
	if f.policyEval.calls != 1 {
		t.Errorf("tool_policy evaluated %d times across both stages, want 1", f.policyEval.calls)
	}
	if len(f.delivered) != 1 || f.delivered[0] != imgPath {
		t.Errorf("delivered = %v, want [%s]", f.delivered, imgPath)
	}
}

// TestAutoDeliverPlanCacheInvalidatedOnNewToolResults pins the cache guard:
// a pipeline re-run appends tool results to the same Turn, so the plan must
// be recomputed from the new tool-result count rather than served stale.
func TestAutoDeliverPlanCacheInvalidatedOnNewToolResults(t *testing.T) {
	outbox := t.TempDir()
	first := filepath.Join(outbox, "first.png")
	second := filepath.Join(outbox, "second.png")
	for _, p := range []string{first, second} {
		if err := os.WriteFile(p, []byte("png-bytes"), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
	}
	f := newFakeAutoDeliver()
	f.resolveOK[first] = true
	f.resolveOK[second] = true
	stripStage := NewStageStripLocalImageLinks(f.deps)
	deliverStage := NewStageAutoDeliverFiles(f.deps)
	ctx := context.Background()
	turn := &Turn{
		User:      &config.UserConfig{Name: "tester", Role: "parent"},
		ToolCalls: []ToolResult{successToolResult(`{"path":"` + first + `"}`)},
	}
	if err := stripStage(ctx, turn); err != nil {
		t.Fatalf("strip stage error: %v", err)
	}
	turn.ToolCalls = append(turn.ToolCalls, successToolResult(`{"path":"`+second+`"}`))
	if err := deliverStage(ctx, turn); err != nil {
		t.Fatalf("deliver stage error: %v", err)
	}
	if len(f.delivered) != 2 {
		t.Fatalf("delivered = %v, want both files", f.delivered)
	}
}

// TestAutoDeliverRedactedTurnKeepsStrippedCaption pins the accepted residual
// behind the redaction skip (issue #554 review: "Strip/Deliver Mismatch"):
// stripping runs BEFORE the output gate, so the plan is computed while the
// redaction flag is still unset. On a turn the gate then redacts, delivery
// skips by design (the gate never saw the file bytes) and the user sees the
// alt text without the attachment — no ungated file arrives, and no raw
// local path leaks. Neither suggested fix is available without breaking a
// harder rule: stripping after the gate would mutate text the gate already
// evaluated (Post-Gate rule), and re-running the gate on the stripped
// output would double-evaluate a policy stage.
func TestAutoDeliverRedactedTurnKeepsStrippedCaption(t *testing.T) {
	outbox := t.TempDir()
	imgPath := filepath.Join(outbox, "image.png")
	if err := os.WriteFile(imgPath, []byte("png-bytes"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	f := newFakeAutoDeliver()
	f.resolveOK[imgPath] = true
	stripStage := NewStageStripLocalImageLinks(f.deps)
	deliverStage := NewStageAutoDeliverFiles(f.deps)
	ctx := context.Background()
	turn := &Turn{
		User:      &config.UserConfig{Name: "tester", Role: "parent"},
		ToolCalls: []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)},
		Output:    "Here is your image: ![a cute cat](" + imgPath + ")!",
	}
	// Pre-gate: the plan is computed and the link is stripped.
	if err := stripStage(ctx, turn); err != nil {
		t.Fatalf("strip stage error: %v", err)
	}
	// The gate then allows the turn WITH redactions.
	turn.SetMeta(OutputRedactedMetaKey, true)
	if err := deliverStage(ctx, turn); err != nil {
		t.Fatalf("deliver stage error: %v", err)
	}
	if len(f.delivered) != 0 {
		t.Errorf("delivered = %v, want none on a redacted turn", f.delivered)
	}
	if want := "Here is your image: a cute cat!"; turn.Output != want {
		t.Errorf("turn.Output = %q, want %q", turn.Output, want)
	}
}

// TestMarkFileDeliveredIsCopyOnWrite pins the concurrency invariant behind
// the delivered-paths set (issue #552 review): every recording stores a NEW
// map on the turn and never mutates a previously handed-out map in place, so
// concurrent recorders cannot trigger Go's fatal "concurrent map writes"
// regardless of how the tool loop evolves.
func TestMarkFileDeliveredIsCopyOnWrite(t *testing.T) {
	turn := &Turn{}
	MarkFileDelivered(turn, "/sandbox/a.png")
	snapshot := deliveredSet(turn)
	if _, ok := snapshot["/sandbox/a.png"]; !ok {
		t.Fatalf("snapshot missing first delivery: %v", snapshot)
	}
	MarkFileDelivered(turn, "/sandbox/b.png")
	if _, ok := snapshot["/sandbox/b.png"]; ok {
		t.Errorf("previously handed-out map was mutated in place: %v", snapshot)
	}
	current := deliveredSet(turn)
	if len(current) != 2 {
		t.Fatalf("current set = %v, want 2 entries", current)
	}
	if _, ok := current["/sandbox/a.png"]; !ok {
		t.Errorf("current set lost earlier entry: %v", current)
	}

	// Concurrent recorders must not race on the stored map.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			MarkFileDelivered(turn, "/sandbox/parallel-"+string(rune('a'+i))+".png")
		}(i)
	}
	wg.Wait()
	if got := len(deliveredSet(turn)); got != 10 {
		t.Fatalf("set after concurrent recordings = %d entries, want 10", got)
	}
}

// TestAutoDeliverPolicyGateReceivesPathArg pins the policy-parity contract
// (issue #552 review): auto-delivery must consult OPA tool_policy with the
// same bare tool name and the delivery path as the "path" argument that an
// explicit builtin__send_file call passes through stage_tool_loop, so a rule
// that keys on the tool name or on the arguments applies identically to both
// paths.
func TestAutoDeliverPolicyGateReceivesPathArg(t *testing.T) {
	outbox := t.TempDir()
	imgPath := filepath.Join(outbox, "image.png")
	if err := os.WriteFile(imgPath, []byte("png-bytes"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	f := newFakeAutoDeliver()
	f.resolveOK[imgPath] = true
	stage := NewStageAutoDeliverFiles(f.deps)
	turn := &Turn{
		User:      &config.UserConfig{Name: "tester", Role: "parent"},
		ToolCalls: []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)},
	}
	if err := stage(context.Background(), turn); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if len(f.delivered) != 1 {
		t.Fatalf("delivered = %v, want exactly [image.png]", f.delivered)
	}
	if !f.policyEval.sawArgs {
		t.Errorf("auto-delivery consulted tool_policy without args; an explicit send_file passes the path argument")
	}
	if f.policyEval.lastIn.ToolName != "send_file" {
		t.Errorf("tool_name = %q, want %q (bare name, matching stage_tool_loop)", f.policyEval.lastIn.ToolName, "send_file")
	}
	if got := f.policyEval.lastIn.Args["path"]; got != imgPath {
		t.Errorf("args[path] = %v, want %q", got, imgPath)
	}
}

// TestAutoDeliverPerTurnCap pins the per-turn runaway safety valve (issue
// #552 review) and the Raw Path Leak fix (issue #554 review): when more
// distinct gate-passing files qualify than the cap allows, only the first
// maxAutoDeliveriesPerTurn are auto-delivered, but EVERY candidate joins the
// uncapped strippable set — the links beyond the cap become alt text instead
// of shipping raw local paths the gateway cannot render.
func TestAutoDeliverPerTurnCap(t *testing.T) {
	outbox := t.TempDir()
	f := newFakeAutoDeliver()

	const total = maxAutoDeliveriesPerTurn + 2
	var toolCalls []ToolResult
	var paths []string
	var segments []string
	for i := 0; i < total; i++ {
		p := filepath.Join(outbox, fmt.Sprintf("img%02d.png", i))
		if err := os.WriteFile(p, []byte("png-bytes"), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		f.resolveOK[p] = true
		toolCalls = append(toolCalls, successToolResult(`{"path":"`+p+`"}`))
		paths = append(paths, p)
		segments = append(segments, fmt.Sprintf("![c%d](%s) ", i, p))
	}

	turn := &Turn{
		User:      &config.UserConfig{Name: "tester", Role: "parent"},
		ToolCalls: toolCalls,
		Output:    "Images: " + strings.Join(segments, ""),
	}
	// Mirror the pipeline order: strip runs before the output gate, delivery
	// runs after it.
	if err := NewStageStripLocalImageLinks(f.deps)(context.Background(), turn); err != nil {
		t.Fatalf("strip stage: %v", err)
	}
	if err := NewStageAutoDeliverFiles(f.deps)(context.Background(), turn); err != nil {
		t.Fatalf("deliver stage: %v", err)
	}
	if len(f.delivered) != maxAutoDeliveriesPerTurn {
		t.Fatalf("delivered %d files, want the cap %d: %v", len(f.delivered), maxAutoDeliveriesPerTurn, f.delivered)
	}
	for i, p := range paths[:maxAutoDeliveriesPerTurn] {
		if f.delivered[i] != p {
			t.Errorf("delivered[%d] = %q, want %q", i, f.delivered[i], p)
		}
	}
	want := "Images: "
	for i := 0; i < total; i++ {
		want += fmt.Sprintf("c%d ", i)
	}
	if turn.Output != want {
		t.Errorf("turn.Output = %q, want %q", turn.Output, want)
	}
}

func errAutoDeliverTest(msg string) error { return &autoDeliverTestError{msg: msg} }

type autoDeliverTestError struct{ msg string }

func (e *autoDeliverTestError) Error() string { return e.msg }
