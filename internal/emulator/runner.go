package emulator

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Runner executes a single host command invocation. argv is the full command
// line, e.g. ["adb", "-s", "emulator-5554", "emu", "kill"] or
// ["avdmanager", "list", "avd"]. Production shells out to the host binary;
// tests substitute a fixture-backed fake (the same fake-adb seam pattern as
// internal/mcpserver). Implementations must not leak sensitive identifiers
// in returned errors.
type Runner interface {
	Run(ctx context.Context, argv ...string) ([]byte, error)
}

// execRunner is the production Runner.
type execRunner struct{}

// NewRealRunner returns the production Runner that execs host binaries.
func NewRealRunner() Runner { return execRunner{} }

// Run executes argv[0] with argv[1:] under ctx and returns stdout.
func (execRunner) Run(ctx context.Context, argv ...string) ([]byte, error) {
	if len(argv) == 0 {
		return nil, errors.New("emulator: empty argv")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if stderr := strings.TrimSpace(string(ee.Stderr)); stderr != "" {
				// Wrap so the original *exec.ExitError stays matchable
				// via errors.As/errors.Is while surfacing the command's
				// own first stderr line to the user.
				return out, fmt.Errorf("%s: %w", firstLine(stderr), err)
			}
		}
		return out, err
	}
	return out, nil
}

// firstLine keeps only the first line of a message, capped at 200 bytes.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

// wrapErr wraps a non-nil error with a label; nil passes through.
func wrapErr(label string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", label, err)
}
