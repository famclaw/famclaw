package diag

import (
	"time"
)

// ServerSnapshot is the diag-local view of one MCP server's lifecycle
// state. main.go adapts mcp.Pool.ServerStates into these; keeping the
// type here avoids a diag→mcp import (mcp declares the CallTracer
// interface that diag.Tracer satisfies, so the dependency only flows
// from mcp outward via interfaces).
type ServerSnapshot struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`
	Status    string `json:"status"`
	Tools     int    `json:"tools"`
	Error     string `json:"error,omitempty"`
}

// ServerHealth is one row of the tool health dashboard: lifecycle status
// merged with traced call statistics and a plain-language explanation of
// the last failure.
type ServerHealth struct {
	Name                string     `json:"name"`
	Transport           string     `json:"transport"`
	Status              string     `json:"status"`
	Tools               int        `json:"tools"`
	Calls               int        `json:"calls"`
	Failures            int        `json:"failures"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastCall            *time.Time `json:"last_call,omitempty"`
	LastErrorClass      string     `json:"last_error_class,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	Explanation         string     `json:"explanation,omitempty"`
}

// Report is the full self-diagnostics snapshot served by
// /api/diagnostics and rendered by the diag_report admin tool.
type Report struct {
	GeneratedAt time.Time      `json:"generated_at"`
	Servers     []ServerHealth `json:"servers"`
	RecentCalls []CallRecord   `json:"recent_calls"`
	RecentLogs  []string       `json:"recent_logs"`
}

// Service combines the call tracer, the captured log ring, and an
// optional MCP server-state provider into one Report. All sources are
// optional: a nil Service or nil parts degrade to an empty report rather
// than panicking, so test fixtures and partial wirings stay safe.
type Service struct {
	tracer   *Tracer
	logs     *LogRing
	statesFn func() []ServerSnapshot
	nowFn    func() time.Time
}

// NewService wires the diagnostic sources. Any argument may be nil
// except statesFn's return contract (nil states = no servers reported).
func NewService(tracer *Tracer, logs *LogRing, statesFn func() []ServerSnapshot, nowFn func() time.Time) *Service {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{tracer: tracer, logs: logs, statesFn: statesFn, nowFn: nowFn}
}

// ToolFailuresSince delegates to the call tracer, nil-safe: 0 when no
// service or tracer is wired. Used at answer-feedback capture time.
func (s *Service) ToolFailuresSince(t0 time.Time) int {
	if s == nil || s.tracer == nil {
		return 0
	}
	return s.tracer.FailuresSince(t0)
}

// Report builds the snapshot. logLines and callLimit bound the log excerpt
// and trace excerpt (<=0 selects the defaults: 20 log lines, 10 calls).
func (s *Service) Report(logLines, callLimit int) Report {
	if s == nil {
		return Report{
			GeneratedAt: time.Now(),
			Servers:     []ServerHealth{},
			RecentCalls: []CallRecord{},
			RecentLogs:  []string{},
		}
	}
	rep := Report{
		GeneratedAt: s.nowFn(),
		Servers:     []ServerHealth{},
		RecentCalls: []CallRecord{},
		RecentLogs:  []string{},
	}
	if logLines <= 0 {
		logLines = 20
	}
	if callLimit <= 0 {
		callLimit = 10
	}

	statsByServer := map[string]ServerCallStats{}
	if s.tracer != nil {
		for _, st := range s.tracer.ServerStats() {
			statsByServer[st.Server] = st
		}
		rep.RecentCalls = s.tracer.Recent(callLimit)
	}
	if s.logs != nil {
		rep.RecentLogs = s.logs.Lines(logLines)
	}
	if s.statesFn != nil {
		for _, snap := range s.statesFn() {
			h := ServerHealth{
				Name:      snap.Name,
				Transport: snap.Transport,
				Status:    snap.Status,
				Tools:     snap.Tools,
				// The pool's boot error is a static string, but redact
				// anyway: diagnostics must never be the path through
				// which a secret escapes.
				LastError: Redact(snap.Error),
			}
			if st, ok := statsByServer[snap.Name]; ok {
				h.Calls = st.Calls
				h.Failures = st.Failures
				h.ConsecutiveFailures = st.ConsecutiveFailures
				h.LastCall = st.LastCall
				// Only a server with a recorded failure carries a
				// failure explanation: PlainExplanation("") would
				// label healthy servers with the generic "something
				// went wrong" sentence.
				if st.LastErrorClass != "" {
					h.LastErrorClass = st.LastErrorClass
					h.Explanation = PlainExplanation(st.LastErrorClass)
				}
			}
			rep.Servers = append(rep.Servers, h)
		}
	}
	return rep
}
