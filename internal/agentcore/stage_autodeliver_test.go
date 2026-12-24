package agentcore

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// fakeAutoDeliver wires AutoDeliverDeps against real temp files with
// call-counting delivery, so tests exercise the stage logic without the
// gateway stack.
type fakeAutoDeliver struct {
	deps      AutoDeliverDeps
	delivered []string
	resolveOK map[string]bool
}

func newFakeAutoDeliver() *fakeAutoDeliver {
	f := &fakeAutoDeliver{resolveOK: map[string]bool{}}
	f.deps.Resolve = func(path string) (string, bool) {
		if f.resolveOK[path] {
			return path, true
		}
		return "", false
	}
	f.deps.Deliver = func(_ context.Context, absPath string) error {
		f.delivered = append(f.delivered, absPath)
		return nil
	}
	f.deps.LocalPath = func(path string) bool {
		return filepath.IsAbs(path) && filepath.Clean(path) != "/etc/passwd"
	}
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

	tests := []struct {
		name          string
		toolCalls     []ToolResult
		preDelivered  []string // paths recorded as delivered before the stage runs
		output        string
		wantDelivered []string
		wantOutput    string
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
			name:          "path embedded in prose output is extracted",
			toolCalls:     []ToolResult{successToolResult("Generated the image. Result: {\"path\": \"" + imgPath + "\"} — enjoy!")},
			wantDelivered: []string{imgPath},
		},
		{
			name:       "local markdown image link inside allowed root is stripped",
			output:     "Here is your image: ![a cute cat](" + imgPath + ") let me know!",
			wantOutput: "Here is your image: a cute cat let me know!",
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
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAutoDeliver()
			f.resolveOK[imgPath] = true
			f.deps.LocalPath = func(path string) bool {
				return filepath.IsAbs(path) && filepath.Clean(path) != "/etc/passwd"
			}
			stage := NewStageAutoDeliverFiles(f.deps)
			turn := &Turn{User: nil, ToolCalls: tc.toolCalls, Output: tc.output}
			for _, p := range tc.preDelivered {
				MarkFileDelivered(turn, p)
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
	turn := &Turn{ToolCalls: []ToolResult{successToolResult(`{"path":"` + imgPath + `"}`)}}
	for i := 0; i < 3; i++ {
		if err := stage(context.Background(), turn); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	if len(f.delivered) != 1 {
		t.Fatalf("delivered %d times across 3 stage runs, want 1: %v", len(f.delivered), f.delivered)
	}
}

func errAutoDeliverTest(msg string) error { return &autoDeliverTestError{msg: msg} }

type autoDeliverTestError struct{ msg string }

func (e *autoDeliverTestError) Error() string { return e.msg }
