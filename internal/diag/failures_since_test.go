package diag

import (
	"errors"
	"testing"
	"time"
)

func TestTracerFailuresSince(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	clock := base
	tr := NewTracer(0, func() time.Time { return clock })

	// Timeline: failure at base, failure at base+10m, success at base+20m.
	tr.RecordMCPCall("cal", "list_events", time.Millisecond, errors.New("boom"))
	clock = base.Add(10 * time.Minute)
	tr.RecordMCPCall("cal", "list_events", time.Millisecond, errors.New("boom"))
	clock = base.Add(20 * time.Minute)
	tr.RecordMCPCall("cal", "list_events", time.Millisecond, nil)

	cases := []struct {
		name  string
		since time.Time
		want  int
	}{
		{name: "cutoff before all records counts every failure", since: base.Add(-time.Hour), want: 2},
		{name: "failure exactly at the cutoff counts", since: base.Add(10 * time.Minute), want: 1},
		{name: "failures before the cutoff are excluded", since: base.Add(time.Hour), want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tr.FailuresSince(tc.since); got != tc.want {
				t.Errorf("FailuresSince(%v) = %d, want %d", tc.since, got, tc.want)
			}
		})
	}
}

func TestTracerFailuresSince_NoRecords(t *testing.T) {
	tr := NewTracer(0, nil)
	if got := tr.FailuresSince(time.Time{}); got != 0 {
		t.Errorf("FailuresSince on empty tracer = %d, want 0", got)
	}
}

func TestServiceToolFailuresSinceNilSafe(t *testing.T) {
	cases := []struct {
		name string
		svc  *Service
		want int
	}{
		{name: "nil service", svc: nil, want: 0},
		{name: "service without tracer", svc: NewService(nil, nil, nil, nil), want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.svc.ToolFailuresSince(time.Time{}); got != tc.want {
				t.Errorf("ToolFailuresSince = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestServiceToolFailuresSinceDelegates(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tr := NewTracer(0, func() time.Time { return base })
	tr.RecordMCPCall("cal", "list_events", time.Millisecond, errors.New("boom"))
	svc := NewService(tr, nil, nil, nil)
	if got := svc.ToolFailuresSince(base.Add(-time.Hour)); got != 1 {
		t.Errorf("ToolFailuresSince = %d, want 1", got)
	}
}
