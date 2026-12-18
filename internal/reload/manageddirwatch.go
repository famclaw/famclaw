package reload

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"
)

// dirWatcherGen is one generation of a ManagedDirWatcher: a DirWatcher bound
// to one directory, plus a channel that ends its event loop when the
// generation is retired. stopOnce makes retiring idempotent, so a race
// between Repoint and Close can never double-close.
type dirWatcherGen struct {
	dir      string
	watcher  *DirWatcher
	stopped  chan struct{}
	stopOnce sync.Once
}

// stop ends this generation's event loop. Safe to call more than once.
func (g *dirWatcherGen) stop() {
	g.stopOnce.Do(func() { close(g.stopped) })
}

// retire ends the event loop and releases the underlying fsnotify resources.
func (g *dirWatcherGen) retire() {
	g.stop()
	_ = g.watcher.Close()
}

// ManagedDirWatcher owns a DirWatcher whose root directory can change at
// runtime: config hot-reload may swap the watched directory (e.g.
// skills.dir), and a watcher left on the old path would leave hand-placed
// folders in the new root unscanned. Repoint retires the current generation
// and starts a replacement for the new directory.
//
// The replacement starts BEFORE the current generation is retired, and a
// failed start keeps the current generation — mirroring the registry's
// fail-safe of keeping the old root when the new one is unusable, so the
// watcher never loses its watch entirely on a bad config change.
//
// Each generation's event loop exits when the lifecycle context is canceled
// (retiring the generation so its fsnotify resources are released), when the
// generation is retired, or when the watcher's error channel is closed. State
// transitions are mutex-guarded, no filesystem I/O happens while the mutex is
// held, and Repoint calls are serialized so concurrent callers can never
// orphan a generation.
type ManagedDirWatcher struct {
	// repointMu serializes Repoint calls so the gen swap is a single
	// sequential step and no generation can be orphaned by a race.
	repointMu sync.Mutex
	mu        sync.Mutex
	gen       *dirWatcherGen
	closed    bool
	ctx       context.Context
	debounce  time.Duration
	onEvent   func()
	onError   func(error)
}

// NewManagedDirWatcher starts watching dir. The directory is created if
// missing. A startup failure is reported via onError and leaves the watcher
// usable: a later Repoint to a working directory starts the watch, so a
// broken skills dir never blocks process start. onEvent and onError may be
// nil.
func NewManagedDirWatcher(ctx context.Context, dir string, debounce time.Duration, onEvent func(), onError func(error)) *ManagedDirWatcher {
	m := &ManagedDirWatcher{ctx: ctx, debounce: debounce, onEvent: onEvent, onError: onError}
	if gen := m.buildGeneration(dir); gen != nil {
		m.installGeneration(gen, nil)
	}
	return m
}

// Repoint moves the watch to newDir. It is a no-op when newDir is already
// watched or after Close. A failed start keeps the current generation and is
// reported via onError.
func (m *ManagedDirWatcher) Repoint(newDir string) {
	m.repointMu.Lock()
	defer m.repointMu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	cur := m.gen
	m.mu.Unlock()
	if cur != nil && cur.dir == newDir {
		return
	}

	gen := m.buildGeneration(newDir)
	if gen == nil {
		return // failure already reported; keep the current generation
	}
	m.installGeneration(gen, cur)
}

// Close retires the current generation. Safe to call more than once.
func (m *ManagedDirWatcher) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	gen := m.gen
	m.gen = nil
	m.mu.Unlock()
	m.retireGen(gen)
}

// buildGeneration prepares (but does not install) a generation for dir. It
// reports the failure and returns nil when the directory cannot be created
// or watched.
func (m *ManagedDirWatcher) buildGeneration(dir string) *dirWatcherGen {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		m.reportError(fmt.Errorf("ensuring watched dir %q: %w", dir, err))
		return nil
	}
	w, err := NewDirWatcher(dir, m.debounce)
	if err != nil {
		m.reportError(fmt.Errorf("watching %q: %w", dir, err))
		return nil
	}
	return &dirWatcherGen{dir: dir, watcher: w, stopped: make(chan struct{})}
}

// installGeneration makes gen the current generation, ending the one it
// replaces (replaced may be nil). If Close raced in first, gen is retired
// instead of installed.
func (m *ManagedDirWatcher) installGeneration(gen, replaced *dirWatcherGen) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		gen.retire()
		return
	}
	m.gen = gen
	m.mu.Unlock()
	go m.runGeneration(gen)
	m.retireGen(replaced)
}

// retireGen retires a generation, tolerating nil.
func (m *ManagedDirWatcher) retireGen(gen *dirWatcherGen) {
	if gen == nil {
		return
	}
	gen.retire()
}

func (m *ManagedDirWatcher) reportError(err error) {
	if m.onError != nil {
		m.onError(err)
	}
}

func (m *ManagedDirWatcher) runGeneration(gen *dirWatcherGen) {
	w := gen.watcher
	for {
		select {
		case <-m.ctx.Done():
			// Retire on cancel: without this the underlying fsnotify
			// watcher and its loop goroutine leak on shutdown. Close is
			// idempotent and also makes later Repoint calls no-ops.
			m.Close()
			return
		case <-gen.stopped:
			return
		case <-w.Events():
			if m.onEvent != nil {
				m.onEvent()
			}
		case err, ok := <-w.Errors():
			if !ok {
				// The watcher's error channel closed: it is dead, so
				// retire this generation to release its resources.
				gen.retire()
				return
			}
			m.reportError(err)
		}
	}
}
