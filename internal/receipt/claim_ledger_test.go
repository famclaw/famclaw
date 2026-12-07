package receipt

import "testing"

// TestClaimLedger_Note pins the outbound provenance gate rule: a disclosure is
// produced only when the model stopped with a result-bearing answer AND the
// turn requested at least one tool interaction AND none completed successfully.
func TestClaimLedger_Note(t *testing.T) {
	cases := []struct {
		name     string
		records  []bool // one entry per recorded interaction (succeeded flag)
		stopped  bool
		asserted bool
		want     string
	}{
		{name: "all failed, stopped, asserted", records: []bool{false, false}, stopped: true, asserted: true, want: UnverifiedResultNote},
		{name: "single denied invented tool, stopped, asserted", records: []bool{false}, stopped: true, asserted: true, want: UnverifiedResultNote},
		{name: "one real success grounds the claim", records: []bool{false, true}, stopped: true, asserted: true, want: ""},
		{name: "no tools attempted (pure conversation)", records: nil, stopped: true, asserted: true, want: ""},
		{name: "failed but model not stopped yet (still requesting)", records: []bool{false}, stopped: false, asserted: true, want: ""},
		{name: "failed, stopped, but empty answer (no claim)", records: []bool{false}, stopped: true, asserted: false, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			led := NewClaimLedger()
			for _, s := range tc.records {
				led.Record(s)
			}
			if got := led.Note(tc.stopped, tc.asserted); got != tc.want {
				t.Errorf("Note(%v,%v) = %q, want %q", tc.stopped, tc.asserted, got, tc.want)
			}
		})
	}
}

func TestClaimLedger_NilReceiversAreNoOps(t *testing.T) {
	var l *ClaimLedger
	l.Record(true) // must not panic
	if l.AnyAttempt() || l.AnySuccess() {
		t.Errorf("nil ledger must report no attempt and no success")
	}
	if got := l.Note(true, true); got != "" {
		t.Errorf("nil ledger must produce no note, got %q", got)
	}
}

func TestClaimLedger_AnyAttempt(t *testing.T) {
	led := NewClaimLedger()
	if led.AnyAttempt() {
		t.Fatal("fresh ledger must have no attempt")
	}
	led.Record(false)
	if !led.AnyAttempt() {
		t.Fatal("a recorded interaction must count as an attempt even when it failed")
	}
	if led.AnySuccess() {
		t.Fatal("a failed interaction must not count as success")
	}
}
