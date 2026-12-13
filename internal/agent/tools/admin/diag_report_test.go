package admin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/diag"
)

// newWiredDiag builds a diag.Service with one traced server ("cal"),
// logLines captured lines, and the given per-call errors.
func newWiredDiag(t *testing.T, logLines int, calls []error) *diag.Service {
	t.Helper()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tr := diag.NewTracer(0, func() time.Time { return base })
	for _, err := range calls {
		tr.RecordMCPCall("cal", "list_events", 5*time.Millisecond, err)
	}
	ring := diag.NewLogRing(0)
	for i := 0; i < logLines; i++ {
		if _, err := ring.Write([]byte("line one\n")); err != nil {
			t.Fatalf("writing test log line: %v", err)
		}
	}
	return diag.NewService(tr, ring, func() []diag.ServerSnapshot {
		return []diag.ServerSnapshot{{Name: "cal", Transport: "stdio", Status: "started", Tools: 4}}
	}, func() time.Time { return base })
}

func TestHandleDiagReport_NilServiceSaysUnavailable(t *testing.T) {
	out, err := HandleDiagReport(context.Background(), Deps{}, nil)
	if err != nil {
		t.Fatalf("HandleDiagReport: %v", err)
	}
	if !strings.Contains(out, "not wired") {
		t.Errorf("output = %q, want an 'unavailable/not wired' message", out)
	}
}

func TestHandleDiagReport_WiredRendersReport(t *testing.T) {
	svc := newWiredDiag(t, 3, []error{nil})
	out, err := HandleDiagReport(context.Background(), Deps{Diag: svc}, nil)
	if err != nil {
		t.Fatalf("HandleDiagReport: %v", err)
	}
	for _, want := range []string{
		"Self-diagnostics report",
		"cal",
		"calls=1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}
}

// TestHandleDiagReport_NeverRendersLogLines is the regression test for the
// log-exfiltration finding: captured application log lines must NOT be
// rendered into the chat-tool result, because that result is sent to the
// configured external LLM provider. Pattern-based redaction cannot
// guarantee safety for unrecognized shapes (PEM bodies, high-entropy ids,
// logged transcripts), so the chat path ships no log text at all; logs
// remain available on the session-gated /api/diagnostics JSON and the
// dashboard. A canary line with secret-like content must never appear.
func TestHandleDiagReport_NeverRendersLogLines(t *testing.T) {
	const canary = "CANARY-LOG-LINE api_key=sk-test-CANARY-NOT-A-REAL-VALUE"
	ring := diag.NewLogRing(0)
	if _, err := ring.Write([]byte(canary + "\n")); err != nil {
		t.Fatalf("writing canary log line: %v", err)
	}
	if _, err := ring.Write([]byte("line one\n")); err != nil {
		t.Fatalf("writing test log line: %v", err)
	}
	svc := diag.NewService(nil, ring, func() []diag.ServerSnapshot {
		return []diag.ServerSnapshot{{Name: "cal", Transport: "stdio", Status: "started", Tools: 4}}
	}, nil)

	out, err := HandleDiagReport(context.Background(), Deps{Diag: svc}, map[string]any{
		"log_lines": float64(100), // legacy arg must be ignored, not honored
	})
	if err != nil {
		t.Fatalf("HandleDiagReport: %v", err)
	}
	if strings.Contains(out, "CANARY-LOG-LINE") {
		t.Errorf("chat report leaked captured log lines to the LLM-bound result:\n%s", out)
	}
	if strings.Contains(out, "line one") {
		t.Errorf("chat report leaked captured log lines to the LLM-bound result:\n%s", out)
	}
	if strings.Contains(out, "CANARY-NOT-A-REAL-VALUE") {
		t.Errorf("chat report leaked log content:\n%s", out)
	}
}

func TestHandleDiagReport_FailureCarriesExplanation(t *testing.T) {
	svc := newWiredDiag(t, 1, []error{errors.New("boom")})
	out, err := HandleDiagReport(context.Background(), Deps{Diag: svc}, nil)
	if err != nil {
		t.Fatalf("HandleDiagReport: %v", err)
	}
	if !strings.Contains(out, "FAILED") {
		t.Errorf("report should surface failed calls:\n%s", out)
	}
	if !strings.Contains(out, diag.PlainExplanation(diag.ClassUnknown)) {
		t.Errorf("report should carry the plain-language explanation:\n%s", out)
	}
	// Regression for the exfiltration-posture finding: the raw error text
	// (here "boom") is arbitrary MCP server output that has only seen
	// pattern-based redaction, so it must not ship in the LLM-bound chat
	// result. Only the internal error class and its plain-language
	// explanation may render; raw detail stays on the session-gated web
	// surface.
	if strings.Contains(out, "boom") {
		t.Errorf("chat report leaked raw MCP error text to the LLM-bound result:\n%s", out)
	}
}

// TestHandleDiagReport_SecretShapedCanariesNeverReachChat is the
// table-driven regression test for the exfiltration-boundary finding:
// the chat-tool result is sent to the configured external LLM provider
// and diag.Redact is pattern-based, so arbitrary text that merely
// passed redaction must never take the chat path. Synthetic
// secret-shaped canaries (sk-test-* allowlist shape, so
// check-private-details.sh accepts them) are planted in every
// third-party-controlled source the service aggregates — a fake MCP
// call error string, a server boot error, and a captured log line —
// and none may appear in the LLM-bound result. Only internally
// generated classes and plain-language explanations may render.
func TestHandleDiagReport_SecretShapedCanariesNeverReachChat(t *testing.T) {
	const canary = "sk-test-CANARY-NOT-A-REAL-VALUE"
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		svc  func() *diag.Service
		want []string
	}{
		{
			name: "fake MCP call error string",
			svc: func() *diag.Service {
				tr := diag.NewTracer(0, func() time.Time { return base })
				tr.RecordMCPCall("cal", "list_events", 5*time.Millisecond,
					fmt.Errorf(`upstream 500: provider said %q; retry with api_key=%s`, canary, canary))
				return diag.NewService(tr, nil, nil, func() time.Time { return base })
			},
			want: []string{"FAILED", diag.PlainExplanation(diag.ClassUnknown)},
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
			want: []string{"cal", "status=failed"},
		},
		{
			name: "captured log line",
			svc: func() *diag.Service {
				ring := diag.NewLogRing(0)
				// Setup-only write; LogRing never fails, but satisfy errcheck.
				if _, err := ring.Write([]byte(fmt.Sprintf("auth failed for api_key=%s\n", canary))); err != nil {
					panic(fmt.Sprintf("writing canary log line: %v", err))
				}
				return diag.NewService(nil, ring, nil, func() time.Time { return base })
			},
			want: []string{"Self-diagnostics report"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := HandleDiagReport(context.Background(), Deps{Diag: tt.svc()}, nil)
			if err != nil {
				t.Fatalf("HandleDiagReport: %v", err)
			}
			if strings.Contains(out, canary) {
				t.Errorf("chat report leaked a secret-shaped canary to the LLM-bound result:\n%s", out)
			}
			for _, w := range tt.want {
				if !strings.Contains(out, w) {
					t.Errorf("report missing %q:\n%s", w, out)
				}
			}
			if !strings.Contains(out, "not included in this chat report") {
				t.Errorf("report should point at the session-gated dashboard:\n%s", out)
			}
		})
	}
}

func TestHandleDiagReport_CallLimitClamped(t *testing.T) {
	calls := make([]error, 0, 80)
	for i := 0; i < 80; i++ {
		calls = append(calls, nil)
	}
	svc := newWiredDiag(t, 0, calls)
	out, err := HandleDiagReport(context.Background(), Deps{Diag: svc}, map[string]any{
		"call_limit": float64(1000), // above maxDiagCalls
	})
	if err != nil {
		t.Fatalf("HandleDiagReport: %v", err)
	}
	if n := strings.Count(out, "— ok in"); n != maxDiagCalls {
		t.Errorf("call_limit above max not clamped: got %d calls, want %d:\n%s", n, maxDiagCalls, out)
	}
}

func TestDiagReportDefinition_Shape(t *testing.T) {
	def := DiagReportDefinition()
	if def.Name != toolNameDiagReport {
		t.Errorf("Name = %q, want %q", def.Name, toolNameDiagReport)
	}
	if def.Source != "builtin" {
		t.Errorf("Source = %q, want builtin", def.Source)
	}
	if len(def.Roles) != 1 || def.Roles[0] != "parent" {
		t.Errorf("Roles = %v, want [parent]", def.Roles)
	}
	props, _ := def.InputSchema["properties"].(map[string]any)
	if _, ok := props["log_lines"]; ok {
		t.Errorf("chat tool must not advertise log_lines: log text is never sent to the LLM provider")
	}
	if strings.Contains(def.Description, "inspect logs") {
		t.Errorf("tool description must not promise log inspection via chat:\n%s", def.Description)
	}
}
