package reload

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// DirWatcher watches a directory and its first-level subdirectories, reporting
// coalesced change events with the same debounce convention as ConfigWatcher.
// fsnotify watches are non-recursive, so a root-only watch would miss writes
// inside skill subdirectories (e.g. skills/<name>/SKILL.md); every first-level
// subdirectory gets its own watch, and the set is re-enumerated after each
// delivered event so newly created subdirectories are picked up too.
//
// The Events channel has capacity 1: a delivery coalesces with whatever change
// follows it until the consumer's reload finishes, so bursts of file events
// never flood the reload loop.
type DirWatcher struct {
	path     string
	debounce time.Duration

	notify    chan struct{}
	errors    chan error
	closed    chan struct{}
	done      chan struct{} // closed when the internal loop has exited
	closeOnce sync.Once

	mu sync.Mutex
	fw *fsnotify.Watcher
}

// NewDirWatcher starts watching path and its first-level subdirectories. The
// path must exist at creation time.
func NewDirWatcher(path string, debounce time.Duration) (*DirWatcher, error) {
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("creating fsnotify watcher: %w", err)
	}
	if err := fw.Add(path); err != nil {
		_ = fw.Close()
		return nil, fmt.Errorf("watching directory %s: %w", path, err)
	}
	if debounce <= 0 {
		debounce = DefaultWatchDebounce
	}
	w := &DirWatcher{
		path:     path,
		debounce: debounce,
		notify:   make(chan struct{}, 1),
		errors:   make(chan error, 1),
		closed:   make(chan struct{}),
		done:     make(chan struct{}),
		fw:       fw,
	}
	w.resync()
	go w.loop()
	return w, nil
}

// Events yields a value after each coalesced directory change. It is not
// closed by Close; consumers that must observe shutdown select on their own
// lifecycle context alongside Events.
func (w *DirWatcher) Events() <-chan struct{} { return w.notify }

// Errors yields fsnotify errors (e.g. permission-denied, inode exhaustion).
// It is not closed by Close; consumers that must observe shutdown select on
// their own lifecycle context alongside Errors.
func (w *DirWatcher) Errors() <-chan error { return w.errors }

// Close stops the watcher and waits for its internal loop to exit. Safe to
// call more than once.
func (w *DirWatcher) Close() error {
	w.closeOnce.Do(func() { close(w.closed) })
	w.mu.Lock()
	fw := w.fw
	w.fw = nil
	w.mu.Unlock()
	if fw != nil {
		_ = fw.Close()
	}
	<-w.done
	return nil
}

func (w *DirWatcher) loop() {
	w.loopChannels(w.eventCh, w.errorCh)
}

func (w *DirWatcher) loopChannels(eventCh func() <-chan fsnotify.Event, errorCh func() <-chan error) {
	debounceLoop(w.closed, w.done, eventCh, errorCh, w.errors, w.debounce, w.fire)
}

// eventCh returns the current underlying fsnotify channel, or a nil channel
// (never ready) once the watcher is closed — leaving the loop's select on
// the closed case alone.
func (w *DirWatcher) eventCh() <-chan fsnotify.Event {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fw == nil {
		return nil
	}
	return w.fw.Events
}

// errorCh returns the fsnotify error channel, or nil once closed.
func (w *DirWatcher) errorCh() <-chan error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.fw == nil {
		return nil
	}
	return w.fw.Errors
}

// fire is the debounced delivery. It re-syncs watches first: the event that
// triggered it may have replaced the root directory or created a new
// subdirectory that the old watch set does not cover.
func (w *DirWatcher) fire() {
	w.resync()
	select {
	case w.notify <- struct{}{}:
	case <-w.closed:
	}
}

// resync re-adds the root and watches every first-level subdirectory. Adding
// an already-watched path reports an error from fsnotify, which is ignored
// here; errors reading the root (e.g. transient removal mid-rename) are
// ignored too — the next event gets another chance.
func (w *DirWatcher) resync() {
	w.mu.Lock()
	fw := w.fw
	w.mu.Unlock()
	if fw == nil {
		return
	}
	_ = fw.Add(w.path)
	entries, err := os.ReadDir(w.path)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		_ = fw.Add(filepath.Join(w.path, e.Name()))
	}
}
