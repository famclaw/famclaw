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
	// Kill terminates the detached child with the given PID. Manager uses
	// it to avoid orphaning an emulator when a post-spawn step fails.
	Kill(pid int) error
	// LogDir is the directory this launcher writes emulator logs under.
	// Manager resolves each profile's log path against it, so a custom
	// logDir passed to NewRealLauncher is honored instead of bypassed.
	LogDir() string
}

// execLauncher is the production Launcher.
type execLauncher struct {
	// logDir is where emulator logs are written. It must live under a
	// per-user location (default: user cache dir) and be private.
	logDir string
}

// defaultLogDir is the per-user location emulator logs are written to when
// no explicit dir is configured. It must never be a shared location like
// /tmp: on a multi-user host another local user could pre-create or replace
// entries there. Falls back to tmpdir only when no cache dir resolves.
func defaultLogDir() string {
	if cache, err := os.UserCacheDir(); err == nil {
		return filepath.Join(cache, "famclaw-emulators")
	}
	return filepath.Join(os.TempDir(), "famclaw-emulators")
}

// NewRealLauncher returns a production Launcher writing logs under logDir.
// An empty logDir defaults to defaultLogDir(). The directory is forced
// private (0o700, owned by the current user) and symlink log paths are
// refused, so a hostile local user cannot pre-plant it in a shared location.
func NewRealLauncher(logDir string) Launcher {
	if logDir == "" {
		logDir = defaultLogDir()
	}
	return execLauncher{logDir: logDir}
}

// LogDir returns the directory this launcher writes emulator logs under.
func (l execLauncher) LogDir() string { return l.logDir }

// ensurePrivateDir creates dir if missing and fails closed when an existing
// dir (possibly pre-planted by another local user) is group/other
// accessible or owned by someone else.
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
	if err := checkDirOwner(dir); err != nil {
		return err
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
	// Set up reaping before anything else: once Start succeeded the child
	// is running, so no later step may turn the call into a failure —
	// an unreaped child would leak and the caller would see a process
	// that is actually alive as a start error.
	exited := make(chan struct{})
	pid := cmd.Process.Pid
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	// The child holds its own dup of the fd after Start, so closing the
	// parent's copy cannot affect its output; a close failure is
	// therefore non-fatal and only merits a warning (logs go to stderr,
	// stdout is reserved for MCP JSON-RPC).
	if err := f.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "emulator: closing log %q after start: %v\n", logPath, err)
	}
	return pid, exited, nil
}

// Kill terminates the detached child with the given PID via FindProcess +
// Kill, which works on every supported platform without shell interpolation.
func (l execLauncher) Kill(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("finding emulator process %d: %w", pid, err)
	}
	if err := p.Kill(); err != nil {
		return fmt.Errorf("killing emulator process %d: %w", pid, err)
	}
	return nil
}
