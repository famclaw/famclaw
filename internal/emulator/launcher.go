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
	// logDir is where emulator logs are written. It must live under a
	// per-user location (default: user cache dir) and be private.
	logDir string
}

// NewRealLauncher returns a production Launcher writing logs under logDir.
// An empty logDir defaults to <user cache dir>/famclaw-emulators, falling
// back to <tmpdir>/famclaw-emulators when no per-user cache dir resolves.
// The directory is forced private (0o700) and symlink log paths are
// refused, so a hostile local user cannot pre-plant it in a shared location.
func NewRealLauncher(logDir string) Launcher {
	if logDir == "" {
		if cache, err := os.UserCacheDir(); err == nil {
			logDir = filepath.Join(cache, "famclaw-emulators")
		} else {
			logDir = filepath.Join(os.TempDir(), "famclaw-emulators")
		}
	}
	return execLauncher{logDir: logDir}
}

// ensurePrivateDir creates dir if missing and fails closed when an existing
// dir (possibly pre-planted by another local user) is group/other writable
// or accessible.
func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("creating emulator log dir: %w", err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("stat emulator log dir: %w", err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("emulator log path %q is not a directory", dir)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("emulator log dir %q is group/other accessible (mode %04o); remove it and retry", dir, perm)
	}
	return nil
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
	if err := ensurePrivateDir(filepath.Dir(logPath)); err != nil {
		return 0, nil, err
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND|openNoFollow, 0o600)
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
