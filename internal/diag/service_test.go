package diag

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestService_NilSafe(t *testing.T) {
	var s *Service
	rep := s.Report(0, 0)
	if rep.Servers == nil || rep.RecentCalls == nil || rep.RecentLogs == nil {
		t.Fatalf("nil service must report empty non-nil slices, got %+v", rep)
	}
	if rep.GeneratedAt.IsZero() {
		t.Error("GeneratedAt must be set even for the nil service")
	}
}

func TestService_Report_Table(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name              string
		recordErr         error
		recordSuccesses   int
		successesAfterErr int
		statesFn          func() []ServerSnapshot
		logLines          int
		callLimit         int
		nLogs             int
		wantServers       int
		wantCalls         int
		wantLogs          int
		// assertions on the first server row when wantServers > 0
		checkServer func(t *testing.T, h ServerHealth)
	}{
		{
			name:        "empty wiring",
			recordErr:   nil,
			statesFn:    func() []ServerSnapshot { return nil },
			logLines:    0,
			callLimit:   0,
			wantServers: 0,
			wantCalls:   0,
			wantLogs:    0,
		},
		{
			name:      "stats merged with snapshot",
			recordErr: errors.New("connection refused"),
			statesFn: func() []ServerSnapshot {
				return []ServerSnapshot{{Name: "cal", Transport: "stdio", Status: "started", Tools: 3}}
			},
			logLines:    0,
			callLimit:   0,
			wantServers: 1,
			wantCalls:   1,
			checkServer: func(t *testing.T, h ServerHealth) {
				t.Helper()
				if h.Calls != 1 || h.Failures != 1 || h.ConsecutiveFailures != 1 {
					t.Errorf("merged stats wrong: %+v", h)
				}
				if h.LastErrorClass != ClassConnectionRefused {
					t.Errorf("LastErrorClass = %q", h.LastErrorClass)
				}
				if h.Explanation != PlainExplanation(ClassConnectionRefused) {
					t.Errorf("Explanation = %q, want plain-language sentence", h.Explanation)
				}
			},
		},
		{
			name:      "snapshot boot error is redacted",
			recordErr: nil,
			statesFn: func() []ServerSnapshot {
				return []ServerSnapshot{{Name: "bad", Status: "failed", Error: `start failed: api_key=sk-abcdefgh12345 at https://x.example.com`}}
			},
			wantServers: 1,
			checkServer: func(t *testing.T, h ServerHealth) {
				t.Helper()
				for _, bad := range []string{"sk-abcdefgh12345", "x.example.com"} {
					if strings.Contains(h.LastError, bad) {
						t.Errorf("boot error leaked %q: %s", bad, h.LastError)
					}
				}
			},
		},
		{
			name:      "default log excerpt capped at 20",
			recordErr: nil,
			statesFn:  func() []ServerSnapshot { return nil },
			logLines:  0,
			callLimit: 0,
			nLogs:     25,
			wantLogs:  20,
		},
		{
			name:            "default call excerpt capped at 10",
			recordErr:       nil,
			recordSuccesses: 12,
			statesFn:        func() []ServerSnapshot { return nil },
			logLines:        0,
			callLimit:       0,
			nLogs:           0,
			wantCalls:       10,
		},
		{
			name:      "healthy server carries no failure explanation",
			recordErr: nil,
			statesFn: func() []ServerSnapshot {
				return []ServerSnapshot{{Name: "cal", Transport: "stdio", Status: "started", Tools: 3}}
			},
			recordSuccesses: 1,
			wantServers:     1,
			wantCalls:       1,
			checkServer: func(t *testing.T, h ServerHealth) {
				t.Helper()
				if h.Calls != 1 || h.Failures != 0 || h.ConsecutiveFailures != 0 {
					t.Errorf("healthy server stats wrong: %+v", h)
				}
				if h.LastErrorClass != "" || h.Explanation != "" {
					t.Errorf("healthy server must not carry a failure explanation: class=%q explanation=%q",
						h.LastErrorClass, h.Explanation)
				}
			},
		},
		{
			name:              "recovered server carries no failure explanation",
			recordErr:         errors.New("connection refused"),
			successesAfterErr: 1,
			statesFn: func() []ServerSnapshot {
				return []ServerSnapshot{{Name: "cal", Transport: "stdio", Status: "started", Tools: 3}}
			},
			wantServers: 1,
			wantCalls:   2,
			checkServer: func(t *testing.T, h ServerHealth) {
				t.Helper()
				if h.ConsecutiveFailures != 0 {
					t.Errorf("recovered server stats wrong: %+v", h)
				}
				if h.LastErrorClass != "" || h.Explanation != "" {
					t.Errorf("recovered server must not carry a failure explanation: class=%q explanation=%q",
						h.LastErrorClass, h.Explanation)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := NewTracer(0, func() time.Time { return base })
			for i := 0; i < tt.recordSuccesses; i++ {
				tr.RecordMCPCall("cal", "list", time.Millisecond, nil)
			}
			if tt.recordErr != nil {
				tr.RecordMCPCall("cal", "list", time.Millisecond, tt.recordErr)
			}
			for i := 0; i < tt.successesAfterErr; i++ {
				tr.RecordMCPCall("cal", "list", time.Millisecond, nil)
			}
			var ring *LogRing
			if tt.nLogs > 0 || tt.wantLogs > 0 {
				ring = NewLogRing(0)
				n := max(tt.nLogs, tt.wantLogs) // builtin max (Go 1.21+)
				for i := 0; i < n; i++ {
					fmt.Fprintf(ring, "line %d\n", i)
				}
			}
			svc := NewService(tr, ring, tt.statesFn, func() time.Time { return base })
			rep := svc.Report(tt.logLines, tt.callLimit)

			if len(rep.RecentCalls) != tt.wantCalls {
				t.Errorf("RecentCalls = %d, want %d", len(rep.RecentCalls), tt.wantCalls)
			}
			if len(rep.RecentLogs) != tt.wantLogs {
				t.Errorf("RecentLogs = %d, want %d", len(rep.RecentLogs), tt.wantLogs)
			}
			if len(rep.Servers) != tt.wantServers {
				t.Fatalf("Servers = %d, want %d (%+v)", len(rep.Servers), tt.wantServers, rep.Servers)
			}
			if tt.checkServer != nil && len(rep.Servers) > 0 {
				tt.checkServer(t, rep.Servers[0])
			}
			if !rep.GeneratedAt.Equal(base) {
				t.Errorf("GeneratedAt = %v, want injected now %v", rep.GeneratedAt, base)
			}
		})
	}
}
