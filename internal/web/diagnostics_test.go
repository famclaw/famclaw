package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/diag"
)

func newDiagTestServer(t *testing.T) *Server {
	t.Helper()
	return &Server{cfg: &config.Config{}}
}

func getDiagnostics(t *testing.T, s *Server, target string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	s.handleDiagnostics(rec, req)
	return rec.Code, rec.Body.String()
}

func TestHandleDiagnostics_NilServiceIs503(t *testing.T) {
	s := newDiagTestServer(t)
	code, body := getDiagnostics(t, s, "/api/diagnostics")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503\nbody: %s", code, body)
	}
	if !strings.Contains(body, "diagnostics unavailable") {
		t.Errorf("body = %s, want a diagnostics-unavailable error", body)
	}
}

func TestHandleDiagnostics_WiredReturnsRedactedReport(t *testing.T) {
	s := newDiagTestServer(t)
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tr := diag.NewTracer(0, func() time.Time { return base })
	tr.RecordMCPCall("cal", "list_events", 5*time.Millisecond, errSecrets{})
	ring := diag.NewLogRing(0)
	ring.Write([]byte("startup used api_key=supersecret123\n"))
	s.SetDiagService(diag.NewService(tr, ring, func() []diag.ServerSnapshot {
		return []diag.ServerSnapshot{{Name: "cal", Transport: "stdio", Status: "started", Tools: 2}}
	}, func() time.Time { return base }))

	code, body := getDiagnostics(t, s, "/api/diagnostics")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200\nbody: %s", code, body)
	}
	// Secrets must never appear in the JSON body.
	for _, bad := range []string{"supersecret123"} {
		if strings.Contains(body, bad) {
			t.Errorf("body leaked %q:\n%s", bad, body)
		}
	}
	var rep diag.Report
	if err := json.Unmarshal([]byte(body), &rep); err != nil {
		t.Fatalf("unmarshal report: %v\nbody: %s", err, body)
	}
	if len(rep.Servers) != 1 || rep.Servers[0].Name != "cal" {
		t.Errorf("servers = %+v, want one 'cal' row", rep.Servers)
	}
	if len(rep.RecentCalls) != 1 || rep.RecentCalls[0].OK {
		t.Errorf("recent_calls = %+v, want one failed call", rep.RecentCalls)
	}
	if len(rep.RecentLogs) != 1 || !strings.Contains(rep.RecentLogs[0], diag.Redact("api_key=supersecret123")) {
		t.Errorf("recent_logs = %v, want one redacted line", rep.RecentLogs)
	}
}

// TestHandleDiagnostics_SecretShapedCanariesAreRedacted pins the
// dashboard-side half of the exfiltration boundary: synthetic
// secret-shaped canaries (sk-test-* allowlist shape, so
// check-private-details.sh accepts them) planted in every
// third-party-controlled source the service aggregates — a fake MCP
// call error string, a server boot error, and a captured log line —
// must come back from /api/diagnostics fully redacted. The session-gated
// dashboard may serve redacted text; it may never serve the secret.
func TestHandleDiagnostics_SecretShapedCanariesAreRedacted(t *testing.T) {
	const canary = "sk-test-CANARY-NOT-A-REAL-VALUE"
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		svc  func() *diag.Service
		// text extracts the report field that must carry the redaction
		// marker (JSON escapes "<" as <, so decode before asserting).
		text func(diag.Report) string
	}{
		{
			name: "fake MCP call error string",
			svc: func() *diag.Service {
				tr := diag.NewTracer(0, func() time.Time { return base })
				tr.RecordMCPCall("cal", "list_events", 5*time.Millisecond,
					fmt.Errorf(`upstream 500: provider said %q; retry with api_key=%s`, canary, canary))
				return diag.NewService(tr, nil, nil, func() time.Time { return base })
			},
			text: func(r diag.Report) string { return r.RecentCalls[0].ErrorDetail },
		},
		{
			name: "server boot error",
			svc: func() *diag.Service {
				return diag.NewService(nil, nil, func() []diag.ServerSnapshot {
					return []diag.ServerSnapshot{{
						Name: "cal", Transport: "stdio", Status: "failed",
						Error: "spawn rejected: unauthorized key " + canary,
					}}
				}, func() time.Time { return base })
			},
			text: func(r diag.Report) string { return r.Servers[0].LastError },
		},
		{
			name: "captured log line",
			svc: func() *diag.Service {
				ring := diag.NewLogRing(0)
				ring.Write([]byte(fmt.Sprintf("auth failed for api_key=%s\n", canary)))
				return diag.NewService(nil, ring, nil, func() time.Time { return base })
			},
			text: func(r diag.Report) string { return r.RecentLogs[0] },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newDiagTestServer(t)
			s.SetDiagService(tt.svc())
			code, body := getDiagnostics(t, s, "/api/diagnostics")
			if code != http.StatusOK {
				t.Fatalf("status = %d, want 200\nbody: %s", code, body)
			}
			if strings.Contains(body, canary) {
				t.Errorf("dashboard body leaked a secret-shaped canary:\n%s", body)
			}
			var rep diag.Report
			if err := json.Unmarshal([]byte(body), &rep); err != nil {
				t.Fatalf("unmarshal report: %v\nbody: %s", err, body)
			}
			got := tt.text(rep)
			if strings.Contains(got, canary) {
				t.Errorf("decoded report field leaked a secret-shaped canary: %q", got)
			}
			if !strings.Contains(got, diag.Redact(canary)) {
				t.Errorf("decoded report field should carry the redaction marker %q, got %q", diag.Redact(canary), got)
			}
		})
	}
}

func TestHandleDiagnostics_QueryCaps(t *testing.T) {
	s := newDiagTestServer(t)
	tr := diag.NewTracer(0, nil)
	for i := 0; i < 300; i++ {
		tr.RecordMCPCall("srv", "tool", time.Millisecond, nil)
	}
	ring := diag.NewLogRing(0)
	for i := 0; i < 300; i++ {
		ring.Write([]byte("log line\n"))
	}
	s.SetDiagService(diag.NewService(tr, ring, nil, nil))

	code, body := getDiagnostics(t, s, "/api/diagnostics?logs=10000&calls=10000")
	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	var rep diag.Report
	if err := json.Unmarshal([]byte(body), &rep); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(rep.RecentLogs) != 200 {
		t.Errorf("logs = %d, want cap 200", len(rep.RecentLogs))
	}
	if len(rep.RecentCalls) != 100 {
		t.Errorf("calls = %d, want cap 100", len(rep.RecentCalls))
	}
}

// TestDiagnosticsRoute_FailsClosedWithoutSessions pins the auth posture:
// the route is mounted under protectParent, and a Server without sessions
// (fail-closed fixture) must answer 401 rather than serve diagnostics.
func TestDiagnosticsRoute_FailsClosedWithoutSessions(t *testing.T) {
	s := newDiagTestServer(t)
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s.SetDiagService(diag.NewService(diag.NewTracer(0, nil), nil, nil, func() time.Time { return base }))

	handler := s.protectParent(s.handleDiagnostics)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/diagnostics", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401\nbody: %s", rec.Code, rec.Body.String())
	}
}

// TestDiagService_ConcurrentSetAndReport pins that the diagnostics service
// pointer is safe to swap while request handlers read it: SetDiagService
// replaces the whole pointer under diagMu and handleDiagnostics reads it
// through getDiag, so concurrent -race runs must see no data race and every
// response must be a well-formed report. The seed SetDiagService call
// guarantees a non-nil service before any reader runs, so readers assert a
// 200 instead of racing the nil initial state.
func TestDiagService_ConcurrentSetAndReport(t *testing.T) {
	s := newDiagTestServer(t)
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	newService := func() *diag.Service {
		tr := diag.NewTracer(0, nil)
		tr.RecordMCPCall("cal", "list_events", time.Millisecond, nil)
		return diag.NewService(tr, diag.NewLogRing(0), nil, func() time.Time { return base })
	}
	s.SetDiagService(newService())

	const goroutines = 50
	var wg sync.WaitGroup
	wg.Add(goroutines * 2)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			s.SetDiagService(newService())
		}()
		go func() {
			defer wg.Done()
			code, body := getDiagnostics(t, s, "/api/diagnostics")
			if code != http.StatusOK {
				t.Errorf("status = %d, want 200\nbody: %s", code, body)
				return
			}
			var rep diag.Report
			if err := json.Unmarshal([]byte(body), &rep); err != nil {
				t.Errorf("unmarshal report: %v\nbody: %s", err, body)
			}
		}()
	}
	wg.Wait()
}

type errSecrets struct{}

func (errSecrets) Error() string {
	return `POST https://api.example.com/v1 failed: api_key=supersecret123`
}
