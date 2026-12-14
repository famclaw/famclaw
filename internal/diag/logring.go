package diag

import (
	"bytes"
	"sync"
	"unicode/utf8"
)

// maxLogLineChars bounds the length of a single captured log line, so one
// oversized record (dumped payload, long stack trace) cannot pin megabytes
// of memory or be returned verbatim by diagnostic consumers.
const maxLogLineChars = 2000

// LogRing is an io.Writer that captures the most recent log lines in
// memory so the diag_report admin tool and /api/diagnostics can show
// recent application logs without touching the filesystem. main.go wires
// it into the standard logger via io.MultiWriter(os.Stderr, ring), so
// stderr output is unchanged. Lines are redacted at READ time: raw text
// stays only in this process's memory, and every diagnostic consumer
// sees Redact applied. Redaction is pattern-based — content matching none
// of the known secret shapes passes through — so captured logs are a
// parent/admin convenience, not a guaranteed-safe channel for arbitrary
// log output.
type LogRing struct {
	mu      sync.Mutex
	lines   []string
	cap     int
	partial []byte
}

// NewLogRing returns a LogRing holding at most capacity lines.
// capacity <= 0 selects 512.
func NewLogRing(capacity int) *LogRing {
	if capacity <= 0 {
		capacity = 512
	}
	return &LogRing{cap: capacity}
}

// Write implements io.Writer. Complete newline-terminated lines are stored;
// a trailing partial line is buffered until its newline arrives (or the
// next Write flushes it as a line, so a final pre-shutdown line is never
// lost silently).
func (l *LogRing) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	data := append(l.partial, p...)
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		l.appendLine(string(data[:i]))
		data = data[i+1:]
	}
	l.partial = append(l.partial[:0], data...)
	// Cap the partial-line buffer: a single write with no newline (a
	// dumped payload via log.Print rather than log.Println) must not pin
	// unbounded memory until its newline arrives. The retained prefix is
	// cut at a rune boundary so the flushed line stays valid UTF-8.
	if len(l.partial) > maxLogLineChars {
		cut := maxLogLineChars
		for cut > 0 && !utf8.RuneStart(l.partial[cut]) {
			cut--
		}
		l.partial = l.partial[:cut]
	}
	return len(p), nil
}

// Lines returns up to limit of the most recent lines, newest first, with
// Redact applied to each. limit <= 0 returns all held lines.
func (l *LogRing) Lines(limit int) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if limit <= 0 || limit > len(l.lines) {
		limit = len(l.lines)
	}
	out := make([]string, 0, limit)
	for i := len(l.lines) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, Redact(l.lines[i]))
	}
	return out
}

func (l *LogRing) appendLine(line string) {
	l.lines = append(l.lines, truncate(line, maxLogLineChars))
	if over := len(l.lines) - l.cap; over > 0 {
		l.lines = append(l.lines[:0], l.lines[over:]...)
	}
}
