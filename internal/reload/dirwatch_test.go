package reload

import (
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
)

// expectDirEvent waits for one coalesced event from w.Events within the
// deadline; fails the test if none arrives.
func expectDirEvent(t *testing.T, w *DirWatcher, what string) {
	t.Helper()
	select {
	case <-w.Events():
	case <-time.After(10 * time.Second):
		t.Fatalf("no %s event delivered within 10s", what)
	}
}

// seedSkillDir creates a skills root containing one skill directory with a
// SKILL.md, mirroring the on-disk layout the registry serves.
func seedSkillDir(t *testing.T, root, name string) string {
	t.Helper()
	skillDir := filepath.Join(root, name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", skillDir, err)
	}
	path := filepath.Join(skillDir, "SKILL.md")
	if err := os.WriteFile(path, []byte("# "+name+"\n"), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func TestDirWatcher_MissingPath(t *testing.T) {
	if _, err := NewDirWatcher(filepath.Join(t.TempDir(), "nope"), 100*time.Millisecond); err == nil {
		t.Fatal("expected error watching a missing directory")
	}
}

func TestDirWatcher_NewSkillFile(t *testing.T) {
	root := t.TempDir()
	w, err := NewDirWatcher(root, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("NewDirWatcher: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	skillDir := filepath.Join(root, "gamma")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# gamma\n"), 0o600); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	expectDirEvent(t, w, "new skill file")
}

// TestDirWatcher_EditExistingSkill proves first-level subdirectories are
// watched at creation time: a root-only watch would miss the write inside
// the already-existing skill directory.
func TestDirWatcher_EditExistingSkill(t *testing.T) {
	root := t.TempDir()
	path := seedSkillDir(t, root, "alpha")
	w, err := NewDirWatcher(root, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("NewDirWatcher: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	if err := os.WriteFile(path, []byte("# alpha v2\n"), 0o600); err != nil {
		t.Fatalf("edit SKILL.md: %v", err)
	}
	expectDirEvent(t, w, "skill edit")
}

func TestDirWatcher_RemoveSkillDir(t *testing.T) {
	root := t.TempDir()
	seedSkillDir(t, root, "alpha")
	seedSkillDir(t, root, "beta")
	w, err := NewDirWatcher(root, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("NewDirWatcher: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	if err := os.RemoveAll(filepath.Join(root, "alpha")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	expectDirEvent(t, w, "skill dir removal")
}

// TestDirWatcher_NewSubdirWatchedAfterCreate proves the post-event
// re-enumeration: a subdirectory created after the watcher started is picked
// up by the first delivered event, and a later write inside it is delivered
// as a second event.
func TestDirWatcher_NewSubdirWatchedAfterCreate(t *testing.T) {
	root := t.TempDir()
	seedSkillDir(t, root, "alpha")
	w, err := NewDirWatcher(root, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("NewDirWatcher: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })

	newDir := filepath.Join(root, "gamma")
	if err := os.MkdirAll(newDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	expectDirEvent(t, w, "new skill dir")

	if err := os.WriteFile(filepath.Join(newDir, "SKILL.md"), []byte("# gamma\n"), 0o600); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	expectDirEvent(t, w, "write inside new skill dir")
}

func TestDirWatcher_ControlledBursts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := &DirWatcher{
			debounce: 150 * time.Millisecond,
			notify:   make(chan struct{}, 1), errors: make(chan error, 1),
			closed: make(chan struct{}), done: make(chan struct{}),
		}
		events := make(chan fsnotify.Event)
		errors := make(chan error)
		go w.loopChannels(func() <-chan fsnotify.Event { return events }, func() <-chan error { return errors })
		defer w.Close()
		send := func() {
			events <- fsnotify.Event{Op: fsnotify.Write}
			synctest.Wait()
		}
		noEvent := func() {
			t.Helper()
			select {
			case <-w.Events():
				t.Fatal("unexpected event")
			default:
			}
		}
		expect := func() {
			t.Helper()
			select {
			case <-w.Events():
			default:
				t.Fatal("expected event")
			}
		}
		send()
		time.Sleep(50 * time.Millisecond)
		send()
		time.Sleep(50 * time.Millisecond)
		send()
		time.Sleep(149 * time.Millisecond)
		synctest.Wait()
		noEvent()
		time.Sleep(time.Millisecond)
		synctest.Wait()
		expect()
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		noEvent()

		// A later burst must produce its own notification.
		send()
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		expect()
		synctest.Wait()
		noEvent()
	})
}

func TestDirWatcher_CloseIdempotent(t *testing.T) {
	root := t.TempDir()
	w, err := NewDirWatcher(root, 100*time.Millisecond)
	if err != nil {
		t.Fatalf("NewDirWatcher: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
