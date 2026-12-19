package emulator

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestStartDetached_RejectsSharedLogDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shared")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	l := NewRealLauncher(dir)
	if _, _, err := l.StartDetached([]string{"/bin/true"}, ""); err == nil ||
		!strings.Contains(err.Error(), "group/other accessible") {
		t.Fatalf("StartDetached err = %v, want group/other-accessible rejection", err)
	}
}

func TestStartDetached_WritesPrivateLog(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission assertions")
	}
	dir := filepath.Join(t.TempDir(), "logs")
	l := NewRealLauncher(dir)
	pid, exited, err := l.StartDetached([]string{"/bin/true"}, "")
	if err != nil {
		t.Fatalf("StartDetached: %v", err)
	}
	if pid <= 0 {
		t.Errorf("pid = %d, want positive", pid)
	}
	<-exited
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o700 {
		t.Errorf("log dir mode = %04o, want 0700", perm)
	}
	logFile := filepath.Join(dir, "true.log")
	fi, err = os.Stat(logFile)
	if err != nil {
		t.Fatalf("stat log: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("log file mode = %04o, want 0600", perm)
	}
}

func TestStartDetached_RefusesSymlinkedLog(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("O_NOFOLLOW is unix-only")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "victim")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	link := filepath.Join(dir, "dev.log")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	l := NewRealLauncher(dir)
	if _, _, err := l.StartDetached([]string{"/bin/true"}, link); err == nil {
		t.Fatal("StartDetached succeeded through a symlinked log path; want refusal")
	}
}
