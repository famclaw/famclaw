package reload

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// writeSkillFile drops a SKILL.md into the given path, creating parent
// directories as needed — mirroring a hand-placed skill folder.
func writeSkillFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// expectManagedEvent waits for one onEvent delivery within the deadline.
func expectManagedEvent(t *testing.T, events <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-events:
	case <-time.After(10 * time.Second):
		t.Fatalf("no %s event delivered within 10s", what)
	}
}

// drainEvents removes any already-delivered events without waiting.
func drainEvents(events <-chan struct{}) {
	for {
		select {
		case <-events:
		default:
			return
		}
	}
}

// TestManagedDirWatcher_FollowsRepoint is the regression test for the review
// finding: after a config change swaps the skills root, the watcher must
// follow — events from the new directory are delivered, and the retired
// generation's directory stops delivering.
func TestManagedDirWatcher_FollowsRepoint(t *testing.T) {
	parent := t.TempDir()
	dirA := filepath.Join(parent, "a")
	dirB := filepath.Join(parent, "b") // deliberately absent: Repoint must create it

	events := make(chan struct{}, 64)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := NewManagedDirWatcher(ctx, dirA, 100*time.Millisecond,
		func() { events <- struct{}{} }, nil)
	t.Cleanup(m.Close)

	writeSkillFile(t, filepath.Join(dirA, "alpha", "SKILL.md"), "# alpha\n")
	expectManagedEvent(t, events, "initial dir")

	m.Repoint(dirB)
	writeSkillFile(t, filepath.Join(dirB, "beta", "SKILL.md"), "# beta\n")
	expectManagedEvent(t, events, "repointed dir")

	// The retired generation must be gone: a write into the old directory
	// delivers nothing. Settle first so stragglers from the earlier write
	// are drained, then assert silence.
	time.Sleep(300 * time.Millisecond)
	drainEvents(events)
	writeSkillFile(t, filepath.Join(dirA, "alpha", "SKILL.md"), "# alpha v2\n")
	select {
	case <-events:
		t.Fatal("unexpected event from the retired generation's directory")
	case <-time.After(500 * time.Millisecond):
	}

	// Round trip: repointing back to dirA restores delivery there.
	m.Repoint(dirA)
	writeSkillFile(t, filepath.Join(dirA, "alpha", "SKILL.md"), "# alpha v3\n")
	expectManagedEvent(t, events, "round trip")
}

// TestManagedDirWatcher_RepointSameDirNoop proves repointing to the
// already-watched directory is a cheap no-op that leaves delivery intact.
func TestManagedDirWatcher_RepointSameDirNoop(t *testing.T) {
	root := t.TempDir()
	events := make(chan struct{}, 64)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := NewManagedDirWatcher(ctx, root, 100*time.Millisecond,
		func() { events <- struct{}{} }, nil)
	t.Cleanup(m.Close)

	m.Repoint(root)
	m.Repoint(root)

	writeSkillFile(t, filepath.Join(root, "alpha", "SKILL.md"), "# alpha\n")
	expectManagedEvent(t, events, "after no-op repoints")
}

// TestManagedDirWatcher_RepointFailureKeepsCurrent proves a failed start
// (here: the target path is a regular file, so MkdirAll fails) keeps the
// current generation watching and reports the failure via onError.
func TestManagedDirWatcher_RepointFailureKeepsCurrent(t *testing.T) {
	parent := t.TempDir()
	dirA := filepath.Join(parent, "a")
	blocker := filepath.Join(parent, "blocker")
	if err := os.WriteFile(blocker, []byte("not a dir"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}

	events := make(chan struct{}, 64)
	errs := make(chan error, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := NewManagedDirWatcher(ctx, dirA, 100*time.Millisecond,
		func() { events <- struct{}{} },
		func(err error) { errs <- err })
	t.Cleanup(m.Close)

	m.Repoint(blocker)
	select {
	case err := <-errs:
		if err == nil {
			t.Fatal("onError delivered a nil error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected onError after a failed repoint")
	}

	// The original generation must still deliver.
	writeSkillFile(t, filepath.Join(dirA, "alpha", "SKILL.md"), "# alpha\n")
	expectManagedEvent(t, events, "kept generation after failed repoint")
}

// TestManagedDirWatcher_StartupFailureThenRepoint proves a failed startup
// watch is reported but leaves the watcher usable: a later Repoint to a
// working directory starts delivery.
func TestManagedDirWatcher_StartupFailureThenRepoint(t *testing.T) {
	parent := t.TempDir()
	blocker := filepath.Join(parent, "blocker")
	if err := os.WriteFile(blocker, []byte("not a dir"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	good := filepath.Join(parent, "good")

	events := make(chan struct{}, 64)
	errs := make(chan error, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := NewManagedDirWatcher(ctx, filepath.Join(blocker, "sub"), 100*time.Millisecond,
		func() { events <- struct{}{} },
		func(err error) { errs <- err })
	t.Cleanup(m.Close)

	select {
	case <-errs:
	case <-time.After(5 * time.Second):
		t.Fatal("expected onError for failed startup watch")
	}

	m.Repoint(good)
	writeSkillFile(t, filepath.Join(good, "alpha", "SKILL.md"), "# alpha\n")
	expectManagedEvent(t, events, "after repoint from failed startup")
}

// TestManagedDirWatcher_CloseIdempotentAndRepointAfterClose proves Close is
// safe twice and that Repoint after Close neither panics nor starts a new
// generation (the target directory is never created).
func TestManagedDirWatcher_CloseIdempotentAndRepointAfterClose(t *testing.T) {
	parent := t.TempDir()
	dirA := filepath.Join(parent, "a")
	dirB := filepath.Join(parent, "b")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := NewManagedDirWatcher(ctx, dirA, 100*time.Millisecond, nil, nil)

	m.Close()
	m.Close()
	m.Repoint(dirB)

	if _, err := os.Stat(dirB); !os.IsNotExist(err) {
		t.Fatalf("Repoint after Close created %s (stat err=%v)", dirB, err)
	}
}

// TestManagedDirWatcher_ConcurrentRepointAndClose hammers Repoint from
// multiple goroutines while files land in both directories, then closes.
// Run under -race: no generation may be orphaned or double-closed.
func TestManagedDirWatcher_ConcurrentRepointAndClose(t *testing.T) {
	parent := t.TempDir()
	dirA := filepath.Join(parent, "a")
	dirB := filepath.Join(parent, "b")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatalf("mkdir a: %v", err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatalf("mkdir b: %v", err)
	}

	var events atomic.Int64
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := NewManagedDirWatcher(ctx, dirA, 20*time.Millisecond,
		func() { events.Add(1) }, nil)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; ; j++ {
				select {
				case <-stop:
					return
				default:
				}
				dir := dirA
				if (i+j)%2 == 0 {
					dir = dirB
				}
				m.Repoint(dir)
			}
		}(i)
	}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; ; j++ {
				select {
				case <-stop:
					return
				default:
				}
				dir := dirA
				if j%2 == 0 {
					dir = dirB
				}
				_ = writeSkillFileTolerant(filepath.Join(dir, fmt.Sprintf("skill-%d-%d", i, j), "SKILL.md"))
			}
		}(i)
	}

	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()
	m.Close()
	m.Close()
	m.Repoint(dirA) // no-op after Close, must not panic
}

// TestManagedDirWatcher_ContextCancelRetiresGeneration is the regression
// test for the review finding: canceling the lifecycle context must retire
// the generation, closing the underlying fsnotify watcher — otherwise the
// loop goroutine and inotify descriptors leak on graceful shutdown. A
// post-cancel Repoint must then be a no-op.
func TestManagedDirWatcher_ContextCancelRetiresGeneration(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	m := NewManagedDirWatcher(ctx, root, 100*time.Millisecond, nil, nil)
	t.Cleanup(m.Close)

	m.mu.Lock()
	gen := m.gen
	m.mu.Unlock()
	if gen == nil {
		t.Fatal("expected a generation to be installed for an existing dir")
	}

	cancel()

	// DirWatcher.Close closes w.closed; wait for it with a deadline.
	select {
	case <-gen.watcher.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher not closed after context cancel: fsnotify resources leak")
	}

	// Close already ran via the cancel path, so a later Repoint is a no-op
	// and must not create the new directory.
	dirB := filepath.Join(t.TempDir(), "b")
	m.Repoint(dirB)
	if _, err := os.Stat(dirB); !os.IsNotExist(err) {
		t.Fatalf("Repoint after context cancel created %s (stat err=%v)", dirB, err)
	}
}

// writeSkillFileTolerant is writeSkillFile for race-test goroutines where a
// missing parent directory mid-repoint is an expected transient.
func writeSkillFileTolerant(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte("# skill\n"), 0o600)
}
