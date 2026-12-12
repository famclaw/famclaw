package admin

import (
	"context"
	"errors"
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
		ring.Write([]byte("line one\n"))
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
	out, err := HandleDiagReport(context.Background(), Deps{Diag: svc}, map[string]any{"log_lines": float64(2)})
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
	if !strings.Contains(out, "line one") {
		t.Errorf("report missing captured log lines:\n%s", out)
	}
	// log_lines=2 caps the log excerpt.
	if n := strings.Count(out, "line one"); n != 2 {
		t.Errorf("log_lines cap not honored: got %d lines, want 2:\n%s", n, out)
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
}

func TestHandleDiagReport_ArgsClamped(t *testing.T) {
	svc := newWiredDiag(t, 200, nil)
	out, err := HandleDiagReport(context.Background(), Deps{Diag: svc}, map[string]any{
		"log_lines": float64(1000), // above maxDiagLogLines
	})
	if err != nil {
		t.Fatalf("HandleDiagReport: %v", err)
	}
	if n := strings.Count(out, "line one"); n != maxDiagLogLines {
		t.Errorf("log_lines above max not clamped: got %d lines, want %d", n, maxDiagLogLines)
	}
}

func TestHandleDiagReport_LogBytesBudget(t *testing.T) {
	const lineLen = 1900 // under diag's per-line cap, so every line survives the ring
	ring := diag.NewLogRing(0)
	for i := 0; i < 40; i++ {
		ring.Write([]byte(strings.Repeat("z", lineLen) + "\n"))
	}
	svc := diag.NewService(nil, ring, nil, nil)
	out, err := HandleDiagReport(context.Background(), Deps{Diag: svc}, map[string]any{
		"log_lines": float64(100),
	})
	if err != nil {
		t.Fatalf("HandleDiagReport: %v", err)
	}
	// 40 × 1900 = 76000 bytes exceed the budget: only the lines that
	// fit may render, and the excerpt must say it was truncated.
	want := maxDiagLogBytes / lineLen
	if got := strings.Count(out, strings.Repeat("z", lineLen)); got != want {
		t.Errorf("rendered %d log lines, want %d within the %d-byte budget", got, want, maxDiagLogBytes)
	}
	if !strings.Contains(out, "truncated") {
		t.Errorf("budget-exceeded excerpt should say so:\n%s", out)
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
}
