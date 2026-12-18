package diag

import (
	"sort"
	"sync"
	"time"
	"unicode/utf8"
)

// MaxTraceRecords bounds the in-memory MCP call trace so a long-running
// instance cannot grow the ring without limit.
const MaxTraceRecords = 512

// maxErrorDetailChars bounds the redacted error detail kept per record.
const maxErrorDetailChars = 200

// CallRecord is one traced MCP tool-call outcome. Error text is stored
// only after Redact, and the class drives the plain-language explanation.
type CallRecord struct {
	Time        time.Time `json:"time"`
	Server      string    `json:"server"`
	Tool        string    `json:"tool"`
	DurationMS  int64     `json:"duration_ms"`
	OK          bool      `json:"ok"`
	ErrorClass  string    `json:"error_class,omitempty"`
	ErrorDetail string    `json:"error_detail,omitempty"`
	Explanation string    `json:"explanation,omitempty"`
}

// ServerCallStats aggregates traced calls for one MCP server.
type ServerCallStats struct {
	Server              string     `json:"server"`
	Calls               int        `json:"calls"`
	Failures            int        `json:"failures"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastCall            *time.Time `json:"last_call,omitempty"`
	LastErrorClass      string     `json:"last_error_class,omitempty"`
}

// serverTotals are monotonic per-server call counters kept alongside the
// bounded ring. Unlike the ring they are never evicted, so Calls and
// Failures reported by ServerStats are lifetime totals (since process
// start) rather than a trailing-window sample that silently undercounts.
type serverTotals struct{ calls, failures int }

// Tracer is a thread-safe bounded ring of MCP call outcomes feeding the
// tool health dashboard and the diag_report admin tool. It implements the
// mcp.CallTracer interface (structurally — the mcp package declares the
// interface, so diag does not import mcp).
type Tracer struct {
	mu      sync.Mutex
	records []CallRecord
	totals  map[string]*serverTotals
	cap     int
	nowFn   func() time.Time
}

// NewTracer returns a Tracer holding at most capacity records.
// capacity <= 0 selects MaxTraceRecords. nowFn is injectable for tests.
func NewTracer(capacity int, nowFn func() time.Time) *Tracer {
	if capacity <= 0 {
		capacity = MaxTraceRecords
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Tracer{cap: capacity, totals: make(map[string]*serverTotals), nowFn: nowFn}
}

// RecordMCPCall stores one call outcome. err may be nil (success); its
// text is redacted before storage and classified for the explanation.
func (t *Tracer) RecordMCPCall(server, tool string, duration time.Duration, err error) {
	rec := CallRecord{
		Time:       t.nowFn(),
		Server:     server,
		Tool:       tool,
		DurationMS: duration.Milliseconds(),
		OK:         err == nil,
	}
	if err != nil {
		rec.ErrorClass = Classify(err)
		rec.Explanation = PlainExplanation(rec.ErrorClass)
		rec.ErrorDetail = truncate(RedactError(err), maxErrorDetailChars)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	tt := t.totals[server]
	if tt == nil {
		tt = &serverTotals{}
		t.totals[server] = tt
	}
	tt.calls++
	if err != nil {
		tt.failures++
	}
	t.records = append(t.records, rec)
	if over := len(t.records) - t.cap; over > 0 {
		t.records = append(t.records[:0], t.records[over:]...)
	}
}

// Recent returns up to limit of the newest records, newest first.
// limit <= 0 returns all held records.
func (t *Tracer) Recent(limit int) []CallRecord {
	t.mu.Lock()
	defer t.mu.Unlock()
	if limit <= 0 || limit > len(t.records) {
		limit = len(t.records)
	}
	out := make([]CallRecord, 0, limit)
	for i := len(t.records) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, t.records[i])
	}
	return out
}

// ServerStats aggregates calls per server, sorted by name. Calls and
// Failures are lifetime totals since process start: they come from the
// monotonic per-server counters and survive ring eviction, so a busy
// server is never reported as quieter than it is. ConsecutiveFailures
// counts the trailing run of failed calls in the held window (0 after a
// success), and LastErrorClass is trailing-scoped as well: a success after
// a failure clears it, so a recovered server carries no failure
// explanation. This is what the dashboard uses to flag a degrading server.
func (t *Tracer) ServerStats() []ServerCallStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	type agg struct {
		calls, failures, consec int
		last                    time.Time
		lastClass               string
	}
	byServer := make(map[string]*agg, len(t.totals))
	for name, tt := range t.totals {
		byServer[name] = &agg{calls: tt.calls, failures: tt.failures}
	}
	for _, r := range t.records {
		a := byServer[r.Server]
		if a == nil {
			a = &agg{}
			byServer[r.Server] = a
		}
		if r.OK {
			a.consec = 0
			a.last = r.Time
			// A success ends the trailing failure run: clear the class
			// so a recovered server carries no failure explanation.
			a.lastClass = ""
			continue
		}
		a.consec++
		a.last = r.Time
		a.lastClass = r.ErrorClass
	}
	out := make([]ServerCallStats, 0, len(byServer))
	for name, a := range byServer {
		st := ServerCallStats{
			Server:              name,
			Calls:               a.calls,
			Failures:            a.failures,
			ConsecutiveFailures: a.consec,
			LastErrorClass:      a.lastClass,
		}
		if !a.last.IsZero() {
			ts := a.last
			st.LastCall = &ts
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Server < out[j].Server })
	return out
}

// FailuresSince counts failed calls recorded at or after t0 within the
// held window. Evicted records are not counted, so the result is a lower
// bound — used by the feedback ledger to snapshot failures since the
// START of the rated answer's turn at rating time.
func (t *Tracer) FailuresSince(t0 time.Time) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, r := range t.records {
		if !r.OK && !r.Time.Before(t0) {
			n++
		}
	}
	return n
}

// truncate caps s at n bytes, backing off to the nearest rune boundary so
// multi-byte UTF-8 is never split mid-rune (a byte-cut continuation would
// serialize as invalid UTF-8 into the diagnostics JSON and chat report).
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
