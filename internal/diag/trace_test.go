package diag

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestTracer_RecordAndRecent_Table(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		capacity  int
		recordErr error
		limit     int
		wantLen   int
		wantOK    bool
		// checked on the newest record when recordErr != nil
		checkNewest func(t *testing.T, rec CallRecord)
	}{
		{
			name:      "success recorded",
			capacity:  0,
			recordErr: nil,
			limit:     10,
			wantLen:   1,
			wantOK:    true,
		},
		{
			name:      "failure carries class and explanation",
			capacity:  0,
			recordErr: errors.New("connection refused"),
			limit:     10,
			wantLen:   1,
			wantOK:    false,
			checkNewest: func(t *testing.T, rec CallRecord) {
				t.Helper()
				if rec.ErrorClass != ClassConnectionRefused {
					t.Errorf("ErrorClass = %q, want %q", rec.ErrorClass, ClassConnectionRefused)
				}
				if rec.Explanation != PlainExplanation(ClassConnectionRefused) {
					t.Errorf("Explanation = %q, want plain-language sentence", rec.Explanation)
				}
			},
		},
		{
			name:      "error detail is redacted",
			capacity:  0,
			recordErr: fmt.Errorf(`POST https://api.example.com/v1 with api_key=sk-abcdefgh12345 failed`),
			limit:     10,
			wantLen:   1,
			wantOK:    false,
			checkNewest: func(t *testing.T, rec CallRecord) {
				t.Helper()
				for _, bad := range []string{"api.example.com", "sk-abcdefgh12345"} {
					if strings.Contains(rec.ErrorDetail, bad) {
						t.Errorf("ErrorDetail leaked %q: %s", bad, rec.ErrorDetail)
					}
				}
			},
		},
		{
			name:      "long error detail truncated",
			capacity:  0,
			recordErr: errors.New(strings.Repeat("x", maxErrorDetailChars+50)),
			limit:     10,
			wantLen:   1,
			wantOK:    false,
			checkNewest: func(t *testing.T, rec CallRecord) {
				t.Helper()
				if !strings.HasSuffix(rec.ErrorDetail, "…") {
					t.Errorf("detail missing ellipsis suffix: %q", rec.ErrorDetail)
				}
				if len(rec.ErrorDetail) != maxErrorDetailChars+len("…") {
					t.Errorf("detail length = %d, want %d bytes", len(rec.ErrorDetail), maxErrorDetailChars+len("…"))
				}
			},
		},
		{
			name: "truncation backs off to rune boundary",
			// 199 ASCII bytes + é puts a UTF-8 continuation byte exactly
			// at the 200-byte cut; a byte-cut would split the rune.
			capacity:  0,
			recordErr: errors.New(strings.Repeat("a", maxErrorDetailChars-1) + "é" + strings.Repeat("é", 50)),
			limit:     10,
			wantLen:   1,
			wantOK:    false,
			checkNewest: func(t *testing.T, rec CallRecord) {
				t.Helper()
				if !utf8.ValidString(rec.ErrorDetail) {
					t.Errorf("detail is not valid UTF-8: %q", rec.ErrorDetail)
				}
				if !strings.HasSuffix(rec.ErrorDetail, "…") {
					t.Errorf("detail missing ellipsis suffix: %q", rec.ErrorDetail)
				}
				if len(rec.ErrorDetail) != maxErrorDetailChars-1+len("…") {
					t.Errorf("detail length = %d, want %d bytes", len(rec.ErrorDetail), maxErrorDetailChars-1+len("…"))
				}
			},
		},
		{
			name:      "capacity trims oldest",
			capacity:  3,
			recordErr: nil,
			limit:     10,
			wantLen:   3,
			wantOK:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := NewTracer(tt.capacity, func() time.Time { return base })
			n := tt.wantLen
			if tt.name == "capacity trims oldest" {
				n = 5 // write more than capacity, then expect capacity kept
			}
			for i := 0; i < n; i++ {
				tr.RecordMCPCall("srv", "tool", 5*time.Millisecond, tt.recordErr)
			}
			got := tr.Recent(tt.limit)
			if len(got) != tt.wantLen {
				t.Fatalf("Recent() returned %d records, want %d", len(got), tt.wantLen)
			}
			if got[0].OK != tt.wantOK {
				t.Errorf("newest record OK = %v, want %v", got[0].OK, tt.wantOK)
			}
			if tt.checkNewest != nil {
				tt.checkNewest(t, got[0])
			}
		})
	}
}

func TestTracer_RecentNewestFirst(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tr := NewTracer(0, nil)
	now := base
	tr.nowFn = func() time.Time { return now }
	tr.RecordMCPCall("srv", "first", time.Millisecond, nil)
	now = base.Add(time.Second)
	tr.RecordMCPCall("srv", "second", time.Millisecond, nil)

	got := tr.Recent(0)
	if len(got) != 2 || got[0].Tool != "second" || got[1].Tool != "first" {
		t.Errorf("Recent() = %+v, want newest first", got)
	}
}

func TestTracer_ServerStats_Table(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name         string
		calls        []error
		wantStatsLen int
		wantCalls    int
		wantFailures int
		wantConsec   int
		wantClass    string
		wantLastCall bool
		noLastClass  bool
	}{
		{name: "no calls", calls: nil, wantStatsLen: 0},
		{
			name:         "single success",
			calls:        []error{nil},
			wantStatsLen: 1,
			wantCalls:    1,
			wantLastCall: true,
		},
		{
			name:         "success resets consecutive failures",
			calls:        []error{errors.New("boom"), nil},
			wantStatsLen: 1,
			wantCalls:    2,
			wantFailures: 1,
			wantConsec:   0,
			wantLastCall: true,
		},
		{
			name:         "trailing failure run counted",
			calls:        []error{nil, errors.New("boom"), errors.New("boom")},
			wantStatsLen: 1,
			wantCalls:    3,
			wantFailures: 2,
			wantConsec:   2,
			wantClass:    ClassUnknown,
			wantLastCall: true,
		},
		{
			name:         "success after failure clears last error class",
			calls:        []error{errors.New("boom"), errors.New("boom"), nil},
			wantStatsLen: 1,
			wantCalls:    3,
			wantFailures: 2,
			wantConsec:   0,
			noLastClass:  true,
			wantLastCall: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := NewTracer(0, func() time.Time { return base })
			for i, err := range tt.calls {
				tr.RecordMCPCall("srv-"+strings.Repeat("a", i), "tool", time.Millisecond, err)
			}
			// All recorded calls above used the SAME server for stats
			// purposes except varying name suffix; rebuild with one server:
			tr2 := NewTracer(0, func() time.Time { return base })
			for _, err := range tt.calls {
				tr2.RecordMCPCall("srv", "tool", time.Millisecond, err)
			}
			stats := tr2.ServerStats()
			if len(stats) != tt.wantStatsLen {
				t.Fatalf("ServerStats() = %+v, want %d entries", stats, tt.wantStatsLen)
			}
			if len(stats) == 0 {
				return
			}
			st := stats[0]
			if st.Calls != tt.wantCalls || st.Failures != tt.wantFailures || st.ConsecutiveFailures != tt.wantConsec {
				t.Errorf("stats = %+v, want calls=%d failures=%d consec=%d", st, tt.wantCalls, tt.wantFailures, tt.wantConsec)
			}
			if tt.wantClass != "" && st.LastErrorClass != tt.wantClass {
				t.Errorf("LastErrorClass = %q, want %q", st.LastErrorClass, tt.wantClass)
			}
			if tt.noLastClass && st.LastErrorClass != "" {
				t.Errorf("LastErrorClass = %q, want empty after recovery", st.LastErrorClass)
			}
			if tt.wantLastCall && st.LastCall == nil {
				t.Error("LastCall = nil, want timestamp")
			}
			_ = tr
		})
	}
}

func TestTracer_ServerStatsSurviveEviction(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tr := NewTracer(4, func() time.Time { return base })
	for i := 0; i < 10; i++ {
		var err error
		if i%2 == 0 {
			err = errors.New("boom")
		}
		tr.RecordMCPCall("srv", "tool", time.Millisecond, err)
	}
	stats := tr.ServerStats()
	if len(stats) != 1 {
		t.Fatalf("ServerStats() = %+v, want one entry", stats)
	}
	st := stats[0]
	if st.Calls != 10 || st.Failures != 5 {
		t.Errorf("stats = %+v, want lifetime calls=10 failures=5 despite a 4-record ring", st)
	}
	if got := len(tr.Recent(0)); got != 4 {
		t.Errorf("ring held %d records, want 4", got)
	}
}

func TestTracer_ConcurrentRecords(t *testing.T) {
	tr := NewTracer(0, nil)
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tr.RecordMCPCall("srv", fmt.Sprintf("tool%d", i), time.Millisecond, errors.New("boom"))
			tr.Recent(4)
			tr.ServerStats()
		}(i)
	}
	wg.Wait()
	if got := len(tr.Recent(0)); got != 32 {
		t.Errorf("held %d records, want 32", got)
	}
}
