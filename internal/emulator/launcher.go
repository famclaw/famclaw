package emulator

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// Launcher starts a long-lived host process detached from this process.
// The production implementation spawns the emulator CLI with output redirected
// to a log file; tests substitute a fake that records argv without spawning.
type Launcher interface {
	// StartDetached runs argv with stdout/stderr appended to logPath and
	// returns the child PID without waiting for it. The returned channel
	// is closed when the child exits, so callers can fail fast instead of
	// polling a process that is already dead.
	StartDetached(argv []string, logPath string) (pid int, exited <-chan struct{}, err error)
}

// execLauncher is the production Launcher.
type execLauncher struct {
	// logDir is where emulator logs are written (default: temp dir/famclaw-emulators).
	logDir string
}

// NewRealLauncher returns a production Launcher writing logs under logDir.
// An empty logDir defaults to <tmpdir>/famclaw-emulators.
func NewRealLauncher(logDir string) Launcher {
	if logDir == "" {
		logDir = filepath.Join(os.TempDir(), "famclaw-emulators")
	}
	return execLauncher{logDir: logDir}
}

// StartDetached spawns argv detached with output appended to a per-command
// log file under the launcher's logDir.
func (l execLauncher) StartDetached(argv []string, logPath string) (int, <-chan struct{}, error) {
	if len(argv) == 0 {
		return 0, nil, errors.New("emulator: empty argv")
	}
	if logPath == "" {
		base := filepath.Base(argv[0])
		logPath = filepath.Join(l.logDir, base+".log")
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return 0, nil, fmt.Errorf("creating emulator log dir: %w", err)
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return 0, nil, fmt.Errorf("opening emulator log %q: %w", logPath, err)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		return 0, nil, fmt.Errorf("starting %s: %w", argv[0], err)
	}
	// The child holds its own dup of the fd after Start, so the parent's
	// copy can be closed here; a close failure means the log file may
	// stop receiving writes, so surface it instead of swallowing it.
	if err := f.Close(); err != nil {
		return 0, nil, fmt.Errorf("closing emulator log %q after start: %w", logPath, err)
	}
	exited := make(chan struct{})
	pid := cmd.Process.Pid
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	return pid, exited, nil
}
