package emulator

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestExecRunner_PreservesErrorIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell required for this fixture")
	}
	r := NewRealRunner()

	_, err := r.Run(context.Background(), "sh", "-c", "echo boom >&2; exit 3")
	if err == nil {
		t.Fatal("Run err = nil, want failure")
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Errorf("error %v (%T) does not match *exec.ExitError via errors.As", err, err)
	} else if ee.ExitCode() != 3 {
		t.Errorf("ExitCode() = %d, want 3", ee.ExitCode())
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("error %q should surface the command's first stderr line", err.Error())
	}

	if _, err := r.Run(context.Background(), "definitely-not-a-real-binary-xyz"); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("missing-binary error %v does not match exec.ErrNotFound via errors.Is", err)
	}
}
