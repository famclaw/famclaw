package receipt

import "testing"

// ledgerRecord is one interaction recorded in a test ledger.
type ledgerRecord struct {
	succeeded bool
	evidence  string
}

// TestClaimLedger_Note pins the outbound provenance gate rule: a disclosure is
// produced only when the model stopped with a result-bearing answer AND the
// turn requested at least one tool interaction AND no interaction both
// succeeded and returned evidence. Grounding is bound to the evidence each
// call actually returned: a success flag with empty evidence puts no
// verifiable result in front of the model and must not clear the gate.
func TestClaimLedger_Note(t *testing.T) {
	cases := []struct {
		name     string
		records  []ledgerRecord
		stopped  bool
		asserted bool
		want     string
	}{
		{name: "all failed, stopped, asserted", records: []ledgerRecord{{false, ""}, {false, ""}}, stopped: true, asserted: true, want: UnverifiedResultNote},
		{name: "single denied invented tool, stopped, asserted", records: []ledgerRecord{{false, ""}}, stopped: true, asserted: true, want: UnverifiedResultNote},
		{name: "one real success with evidence grounds the claim", records: []ledgerRecord{{false, ""}, {true, "3 records found"}}, stopped: true, asserted: true, want: ""},
		{name: "success with empty evidence does not ground", records: []ledgerRecord{{true, ""}}, stopped: true, asserted: true, want: UnverifiedResultNote},
		{name: "success with whitespace-only evidence does not ground", records: []ledgerRecord{{true, "   "}}, stopped: true, asserted: true, want: UnverifiedResultNote},
		{name: "evidence without success does not ground", records: []ledgerRecord{{false, "stale result text"}}, stopped: true, asserted: true, want: UnverifiedResultNote},
		{name: "no tools attempted (pure conversation)", records: nil, stopped: true, asserted: true, want: ""},
		{name: "failed but model not stopped yet (still requesting)", records: []ledgerRecord{{false, ""}}, stopped: false, asserted: true, want: ""},
		{name: "failed, stopped, but empty answer (no claim)", records: []ledgerRecord{{false, ""}}, stopped: true, asserted: false, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			led := NewClaimLedger()
			for _, r := range tc.records {
				led.Record(r.succeeded, r.evidence)
			}
			if got := led.Note(tc.stopped, tc.asserted); got != tc.want {
				t.Errorf("Note(%v,%v) = %q, want %q", tc.stopped, tc.asserted, got, tc.want)
			}
		})
	}
}

func TestClaimLedger_NilReceiversAreNoOps(t *testing.T) {
	var l *ClaimLedger
	l.Record(true, "evidence") // must not panic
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
	led.Record(false, "evidence")
	if !led.AnyAttempt() {
		t.Fatal("a recorded interaction must count as an attempt even when it failed")
	}
	if led.AnySuccess() {
		t.Fatal("a failed interaction must not count as success, even with evidence text")
	}
	led.Record(true, "")
	if led.AnySuccess() {
		t.Fatal("a success with empty evidence must not count as success")
	}
}
