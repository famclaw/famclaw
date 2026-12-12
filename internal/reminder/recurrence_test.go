package reminder

import (
	"strconv"
	"strings"
	"testing"
	"time"

	_ "time/tzdata" // guarantee IANA zones even where /usr/share/zoneinfo is absent
)

var denver = func(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Fatalf("loading America/Denver: %v", err)
	}
	return loc
}

func mustRule(t *testing.T, s string, loc *time.Location) *RRule {
	t.Helper()
	r, err := ParseRRule(s, loc)
	if err != nil {
		t.Fatalf("ParseRRule(%q): %v", s, err)
	}
	return r
}

func TestParseRRule_Valid(t *testing.T) {
	loc := denver(t)
	tests := []struct {
		name   string
		in     string
		check  func(t *testing.T, r *RRule)
		expect string // expected String() round-trip, "" to skip
	}{
		{
			name:   "weekly wednesday basic",
			in:     "DTSTART=20261216T170000;FREQ=WEEKLY;BYDAY=WE",
			check:  func(t *testing.T, r *RRule) {},
			expect: "DTSTART=20261216T170000;FREQ=WEEKLY;BYDAY=WE",
		},
		{
			name:   "full rule round-trips",
			in:     "DTSTART=20261216T170000;FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,WE,FR;COUNT=10;UNTIL=20270601T000000Z",
			check:  func(t *testing.T, r *RRule) {},
			expect: "DTSTART=20261216T170000;FREQ=WEEKLY;INTERVAL=2;BYDAY=MO,WE,FR;COUNT=10;UNTIL=20270601T000000Z",
		},
		{
			name: "weekly without BYDAY normalizes to DTSTART weekday",
			in:   "DTSTART=20261211T170000;FREQ=WEEKLY",
			check: func(t *testing.T, r *RRule) {
				if len(r.ByDay) != 1 || r.ByDay[0] != "FR" {
					t.Fatalf("ByDay = %v, want [FR]", r.ByDay)
				}
			},
			expect: "DTSTART=20261211T170000;FREQ=WEEKLY;BYDAY=FR",
		},
		{
			name:  "RFC3339 DTSTART accepted",
			in:    "DTSTART=2026-12-16T17:00:00-07:00;FREQ=WEEKLY",
			check: func(t *testing.T, r *RRule) {},
		},
		{
			name: "wall-clock UNTIL interpreted in schedule tz",
			in:   "DTSTART=20261216T170000;FREQ=WEEKLY;UNTIL=20261231T235959",
			check: func(t *testing.T, r *RRule) {
				want := time.Date(2026, 12, 31, 23, 59, 59, 0, loc).UTC()
				if !r.Until.Equal(want) {
					t.Fatalf("Until = %v, want %v", r.Until, want)
				}
			},
		},
		{
			name:   "BYDAY order normalized",
			in:     "DTSTART=20261214T080000;FREQ=WEEKLY;BYDAY=FR,MO,WE",
			check:  func(t *testing.T, r *RRule) {},
			expect: "DTSTART=20261214T080000;FREQ=WEEKLY;BYDAY=MO,WE,FR",
		},
		{
			name: "BYMONTHDAY order normalized ascending",
			in:   "DTSTART=20261215T090000;FREQ=MONTHLY;BYMONTHDAY=15,1",
			check: func(t *testing.T, r *RRule) {
				if got := strings.Join(intsToStrings(r.ByMonthDay), ","); got != "1,15" {
					t.Fatalf("ByMonthDay = %v, want [1 15]", r.ByMonthDay)
				}
			},
			expect: "DTSTART=20261215T090000;FREQ=MONTHLY;BYMONTHDAY=1,15",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, err := ParseRRule(tt.in, loc)
			if err != nil {
				t.Fatalf("ParseRRule(%q): %v", tt.in, err)
			}
			tt.check(t, r)
			if tt.expect != "" && r.String() != tt.expect {
				t.Fatalf("String() = %q, want %q", r.String(), tt.expect)
			}
			// Round-trip: reparsing the canonical form must succeed and be
			// semantically identical for the next few occurrences.
			r2 := mustRule(t, r.String(), loc)
			a, aOK := r.Next(time.Time{})
			b, bOK := r2.Next(time.Time{})
			if aOK != bOK || !a.Equal(b) {
				t.Fatalf("round-trip drifted: %v(%v) vs %v(%v)", a, aOK, b, bOK)
			}
		})
	}
}

func TestParseRRule_Invalid(t *testing.T) {
	loc := denver(t)
	tests := []struct {
		name string
		in   string
	}{
		{"missing DTSTART", "FREQ=WEEKLY"},
		{"missing FREQ", "DTSTART=20261216T170000"},
		{"invalid DTSTART", "DTSTART=notadate;FREQ=WEEKLY"},
		{"unsupported FREQ", "DTSTART=20261216T170000;FREQ=SECONDLY"},
		{"BYDAY with DAILY", "DTSTART=20261216T170000;FREQ=DAILY;BYDAY=WE"},
		{"BYMONTHDAY with DAILY", "DTSTART=20261216T170000;FREQ=DAILY;BYMONTHDAY=1"},
		{"BYMONTHDAY with WEEKLY", "DTSTART=20261216T170000;FREQ=WEEKLY;BYMONTHDAY=1"},
		{"invalid BYDAY code", "DTSTART=20261216T170000;FREQ=WEEKLY;BYDAY=XX"},
		{"INTERVAL zero", "DTSTART=20261216T170000;FREQ=WEEKLY;INTERVAL=0"},
		{"COUNT zero", "DTSTART=20261216T170000;FREQ=WEEKLY;COUNT=0"},
		{"part without =", "DTSTART=20261216T170000;FREQ=WEEKLY;GARBAGE"},
		{"duplicate key", "DTSTART=20261216T170000;FREQ=WEEKLY;FREQ=WEEKLY"},
		{"BYMONTHDAY out of range", "DTSTART=20261216T170000;FREQ=MONTHLY;BYMONTHDAY=32"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseRRule(tt.in, loc); err == nil {
				t.Fatalf("ParseRRule(%q) = nil error, want error", tt.in)
			}
		})
	}
}

func TestRRuleNext(t *testing.T) {
	loc := denver(t)
	tests := []struct {
		name    string
		rule    string
		after   time.Time // zero time = from the beginning
		wantUTC string    // RFC3339 of expected instant, "" with wantOK=false
		wantOK  bool
	}{
		{
			name:    "weekly wed 17:00 first occurrence",
			rule:    "DTSTART=20261216T170000;FREQ=WEEKLY;BYDAY=WE",
			after:   time.Time{},
			wantUTC: "2026-12-17T00:00:00Z", // 17:00 MST = 00:00Z next day
			wantOK:  true,
		},
		{
			name:    "weekly wed 17:00 advances 7 days",
			rule:    "DTSTART=20261216T170000;FREQ=WEEKLY;BYDAY=WE",
			after:   time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
			wantUTC: "2026-12-24T00:00:00Z",
			wantOK:  true,
		},
		{
			name:    "daily interval 2",
			rule:    "DTSTART=20261211T090000;FREQ=DAILY;INTERVAL=2",
			after:   time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC),
			wantUTC: "2026-12-13T16:00:00Z",
			wantOK:  true,
		},
		{
			name:    "weekly MO,WE,FR hits Wednesday first",
			rule:    "DTSTART=20261214T080000;FREQ=WEEKLY;BYDAY=MO,WE,FR",
			after:   time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC), // Mon 08:00 MST
			wantUTC: "2026-12-16T15:00:00Z",                         // Wed 08:00 MST
			wantOK:  true,
		},
		{
			name:    "monthly BYMONTHDAY=31 clamps Feb",
			rule:    "DTSTART=20270131T120000;FREQ=MONTHLY;BYMONTHDAY=31",
			after:   time.Date(2027, 1, 31, 19, 0, 0, 0, time.UTC),
			wantUTC: "2027-02-28T19:00:00Z", // 12:00 MST = 19:00Z
			wantOK:  true,
		},
		{
			name:    "monthly INTERVAL=2 skips a month",
			rule:    "DTSTART=20270115T090000;FREQ=MONTHLY;INTERVAL=2",
			after:   time.Date(2027, 1, 15, 16, 0, 0, 0, time.UTC), // Jan 15 09:00 MST
			wantUTC: "2027-03-15T15:00:00Z",                        // Mar 15 09:00 MDT
			wantOK:  true,
		},
		{
			name:    "monthly INTERVAL=3 skips two months",
			rule:    "DTSTART=20270115T090000;FREQ=MONTHLY;INTERVAL=3",
			after:   time.Date(2027, 1, 15, 16, 0, 0, 0, time.UTC),
			wantUTC: "2027-04-15T15:00:00Z", // Apr 15 09:00 MDT
			wantOK:  true,
		},
		{
			name:    "monthly BYMONTHDAY unsorted input lands on the earlier day first",
			rule:    "DTSTART=20261215T090000;FREQ=MONTHLY;BYMONTHDAY=15,1",
			after:   time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
			wantUTC: "2026-12-01T16:00:00Z", // Dec 1 09:00 MST — sorted ascending at parse time
			wantOK:  true,
		},
		{
			name:    "yearly Feb 29 clamps in non-leap year",
			rule:    "DTSTART=20280229T090000;FREQ=YEARLY",
			after:   time.Date(2028, 2, 29, 16, 0, 0, 0, time.UTC),
			wantUTC: "2029-02-28T16:00:00Z", // 09:00 MST = 16:00Z (Feb is always MST)
			wantOK:  true,
		},
		{
			name:    "yearly BYMONTHDAY fires each listed day",
			rule:    "DTSTART=20260615T090000;FREQ=YEARLY;BYMONTHDAY=1,15",
			after:   time.Time{},
			wantUTC: "2026-06-01T15:00:00Z", // Jun 1 09:00 MDT
			wantOK:  true,
		},
		{
			name:    "yearly BYMONTHDAY advances to the next listed day",
			rule:    "DTSTART=20260615T090000;FREQ=YEARLY;BYMONTHDAY=1,15",
			after:   time.Date(2026, 6, 1, 15, 0, 0, 0, time.UTC),
			wantUTC: "2026-06-15T15:00:00Z", // Jun 15 09:00 MDT
			wantOK:  true,
		},
		{
			name:    "yearly BYMONTHDAY rolls to the next year",
			rule:    "DTSTART=20260615T090000;FREQ=YEARLY;BYMONTHDAY=1,15",
			after:   time.Date(2026, 6, 15, 15, 0, 0, 0, time.UTC),
			wantUTC: "2027-06-01T15:00:00Z",
			wantOK:  true,
		},
		{
			name:    "yearly BYMONTHDAY clamped-equal instants fire once each index",
			rule:    "DTSTART=20280215T090000;FREQ=YEARLY;BYMONTHDAY=29,31",
			after:   time.Date(2028, 2, 29, 16, 0, 0, 0, time.UTC), // both days clamp to Feb 29 in leap 2028
			wantUTC: "2029-02-28T16:00:00Z",                        // non-leap 2029 clamps both to Feb 28
			wantOK:  true,
		},
		{
			name:    "COUNT=4 exhausts",
			rule:    "DTSTART=20261216T170000;FREQ=WEEKLY;COUNT=4",
			after:   time.Date(2027, 1, 7, 0, 0, 0, 0, time.UTC), // exactly on 4th (Jan 6 17:00 MST)
			wantUTC: "",
			wantOK:  false,
		},
		{
			name:    "UNTIL excludes later instants",
			rule:    "DTSTART=20261216T170000;FREQ=WEEKLY;UNTIL=20270101T000000Z",
			after:   time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC), // past Dec 30 17:00 MST = Dec 31 00:00Z
			wantUTC: "",
			wantOK:  false,
		},
		{
			name:    "DST gap day fires at transition instant",
			rule:    "DTSTART=20270313T023000;FREQ=DAILY",
			after:   time.Date(2027, 3, 13, 9, 30, 0, 0, time.UTC), // exactly on Mar 13 occurrence
			wantUTC: "2027-03-14T09:00:00Z",                        // 02:30 does not exist; first valid instant = 03:00 MDT
			wantOK:  true,
		},
		{
			name:    "DST fall overlap fires once at first instant",
			rule:    "DTSTART=20271106T013000;FREQ=DAILY",
			after:   time.Date(2027, 11, 6, 7, 30, 0, 0, time.UTC),
			wantUTC: "2027-11-07T07:30:00Z", // 01:30 occurs twice; earlier (MDT) instant wins
			wantOK:  true,
		},
		{
			name:    "day after overlap uses new offset",
			rule:    "DTSTART=20271106T013000;FREQ=DAILY",
			after:   time.Date(2027, 11, 7, 7, 30, 0, 0, time.UTC),
			wantUTC: "2027-11-08T08:30:00Z", // 01:30 MST = 08:30Z
			wantOK:  true,
		},
		{
			name:    "weekly 17:00 keeps wall time across DST",
			rule:    "DTSTART=20270310T170000;FREQ=WEEKLY",
			after:   time.Date(2027, 3, 11, 0, 0, 0, 0, time.UTC), // Mar 10 17:00 MST = Mar 11 00:00Z
			wantUTC: "2027-03-17T23:00:00Z",                       // Mar 17 17:00 MDT = 23:00Z
			wantOK:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := mustRule(t, tt.rule, loc)
			got, ok := r.Next(tt.after)
			if ok != tt.wantOK {
				t.Fatalf("Next(%v) ok = %v, want %v (got %v)", tt.after, ok, tt.wantOK, got)
			}
			if !tt.wantOK {
				return
			}
			if got.UTC().Format(time.RFC3339) != tt.wantUTC {
				t.Fatalf("Next(%v) = %s, want %s", tt.after, got.UTC().Format(time.RFC3339), tt.wantUTC)
			}
		})
	}
}

func TestRRuleNextN(t *testing.T) {
	loc := denver(t)
	r := mustRule(t, "DTSTART=20261216T170000;FREQ=WEEKLY;BYDAY=WE", loc)
	got := r.NextN(time.Date(2026, 12, 11, 12, 0, 0, 0, time.FixedZone("MST", -7*3600)), 3)
	want := []string{"2026-12-17T00:00:00Z", "2026-12-24T00:00:00Z", "2026-12-31T00:00:00Z"}
	if len(got) != len(want) {
		t.Fatalf("NextN returned %d instants, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].UTC().Format(time.RFC3339) != want[i] {
			t.Fatalf("instant %d = %s, want %s", i, got[i].UTC().Format(time.RFC3339), want[i])
		}
	}
}

func TestRRuleLatestAtOrBefore(t *testing.T) {
	loc := denver(t)
	r := mustRule(t, "DTSTART=20261216T170000;FREQ=WEEKLY;BYDAY=WE", loc)
	tests := []struct {
		name    string
		at      time.Time
		wantUTC string
		wantOK  bool
	}{
		{
			name:    "mid-week resolves to last Wednesday",
			at:      time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC),
			wantUTC: "2026-12-17T00:00:00Z",
			wantOK:  true,
		},
		{
			name:    "exactly on an occurrence",
			at:      time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC),
			wantUTC: "2026-12-17T00:00:00Z",
			wantOK:  true,
		},
		{
			name:    "before first occurrence",
			at:      time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC),
			wantUTC: "",
			wantOK:  false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := r.LatestAtOrBefore(tt.at)
			if ok != tt.wantOK {
				t.Fatalf("LatestAtOrBefore(%v) ok = %v, want %v", tt.at, ok, tt.wantOK)
			}
			if ok && got.UTC().Format(time.RFC3339) != tt.wantUTC {
				t.Fatalf("got %s, want %s", got.UTC().Format(time.RFC3339), tt.wantUTC)
			}
		})
	}
}

// linearNext is the pre-binary-search reference implementation: a plain
// forward scan from index 0 applying COUNT/UNTIL bounds. The binary-search
// Next/LatestAtOrBefore must agree with it at every queried instant.
func linearNext(r *RRule, after time.Time) (time.Time, bool) {
	nth := 0
	for i := 0; i < maxRuleIterations; i++ {
		inst, ok := r.instant(i)
		if !ok {
			break
		}
		nth++
		if r.Count > 0 && nth > r.Count {
			return time.Time{}, false
		}
		if !r.Until.IsZero() && inst.After(r.Until) {
			return time.Time{}, false
		}
		if inst.After(after) {
			return inst, true
		}
	}
	return time.Time{}, false
}

// linearLatestAtOrBefore is the reference implementation of LatestAtOrBefore.
func linearLatestAtOrBefore(r *RRule, t time.Time) (time.Time, bool) {
	var last time.Time
	found := false
	nth := 0
	for i := 0; i < maxRuleIterations; i++ {
		inst, ok := r.instant(i)
		if !ok {
			break
		}
		nth++
		if r.Count > 0 && nth > r.Count {
			break
		}
		if !r.Until.IsZero() && inst.After(r.Until) {
			break
		}
		if !inst.After(t) {
			last = inst
			found = true
			continue
		}
		break
	}
	return last, found
}

// TestNextLatestMatchLinearScan pins the binary-search rewrite to the
// original linear-scan semantics: across a rule matrix (interval, COUNT,
// UNTIL, BYMONTHDAY clamping, DST gap and overlap days) and query times
// aimed at occurrence boundaries, Next and LatestAtOrBefore must return
// exactly what a forward scan returns.
func TestNextLatestMatchLinearScan(t *testing.T) {
	loc := denver(t)
	ruleStrs := []string{
		"DTSTART=20261216T170000;FREQ=WEEKLY;BYDAY=WE",
		"DTSTART=20261211T090000;FREQ=DAILY;INTERVAL=2",
		"DTSTART=20270115T090000;FREQ=MONTHLY;INTERVAL=2",
		"DTSTART=20270131T120000;FREQ=MONTHLY;BYMONTHDAY=31",
		"DTSTART=20261215T090000;FREQ=MONTHLY;BYMONTHDAY=15,1",
		"DTSTART=20280229T090000;FREQ=YEARLY",
		"DTSTART=20270313T023000;FREQ=DAILY", // spring-forward gap day
		"DTSTART=20271106T013000;FREQ=DAILY", // fall-back overlap day
		"DTSTART=20261216T170000;FREQ=WEEKLY;COUNT=4",
		"DTSTART=20261216T170000;FREQ=WEEKLY;UNTIL=20270301T000000Z",
		"DTSTART=20270228T090000;FREQ=MONTHLY;BYMONTHDAY=28,29,30", // clamped-equal instants
		"DTSTART=20260615T090000;FREQ=YEARLY;BYMONTHDAY=1,15",
		"DTSTART=20280215T090000;FREQ=YEARLY;BYMONTHDAY=29,31", // clamped-equal instants across a leap year
	}
	for _, rs := range ruleStrs {
		r := mustRule(t, rs, loc)
		// Query times: occurrence boundaries derived from the rule's own
		// first 40 candidates (±1s), plus the DST transition instants.
		var times []time.Time
		cursor := r.Start.Add(-time.Hour)
		for i := 0; i < 40; i++ {
			next, ok := linearNext(r, cursor)
			if !ok {
				break
			}
			times = append(times, next.Add(-time.Second), next, next.Add(time.Second))
			cursor = next
		}
		times = append(times,
			time.Time{},
			time.Date(2027, 3, 14, 8, 59, 59, 0, time.UTC),
			time.Date(2027, 3, 14, 9, 0, 0, 0, time.UTC),
			time.Date(2027, 11, 7, 7, 29, 59, 0, time.UTC),
			time.Date(2027, 11, 7, 7, 30, 0, 0, time.UTC),
			time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
		)
		for _, at := range times {
			gotNext, gotOK := r.Next(at)
			wantNext, wantOK := linearNext(r, at)
			if gotOK != wantOK || (gotOK && !gotNext.Equal(wantNext)) {
				t.Fatalf("Next(%v) = %v/%v, linear reference = %v/%v (rule %q)",
					at, gotNext, gotOK, wantNext, wantOK, rs)
			}
			gotLast, gotLastOK := r.LatestAtOrBefore(at)
			wantLast, wantLastOK := linearLatestAtOrBefore(r, at)
			if gotLastOK != wantLastOK || (gotLastOK && !gotLast.Equal(wantLast)) {
				t.Fatalf("LatestAtOrBefore(%v) = %v/%v, linear reference = %v/%v (rule %q)",
					at, gotLast, gotLastOK, wantLast, wantLastOK, rs)
			}
		}
	}
}

func TestParseRecurrencePhrase(t *testing.T) {
	loc := denver(t)
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, loc) // Tuesday
	tests := []struct {
		name      string
		phrase    string
		wantFreq  string
		wantByDay []string
		interval  int
		monthDay  []int
		hour, min int
		hasTime   bool
		wantErr   bool
	}{
		{name: "every wed at 5", phrase: "every wed at 5", wantFreq: "WEEKLY", wantByDay: []string{"WE"}, interval: 1, hour: 5, min: 0, hasTime: true},
		{name: "every wednesday at 5 pm", phrase: "every wednesday at 5 pm", wantFreq: "WEEKLY", wantByDay: []string{"WE"}, interval: 1, hour: 17, min: 0, hasTime: true},
		// The intake regex captures dotted/singleton meridiem forms
		// ("5 pm.", "1 pm."); each must land on the 12-hour clock, not
		// fall through to the 24-hour default.
		{name: "dotted meridiem pm.", phrase: "every wed at 5 pm.", wantFreq: "WEEKLY", wantByDay: []string{"WE"}, interval: 1, hour: 17, min: 0, hasTime: true},
		{name: "dotted meridiem 1 pm.", phrase: "every mon at 1 pm.", wantFreq: "WEEKLY", wantByDay: []string{"MO"}, interval: 1, hour: 13, min: 0, hasTime: true},
		{name: "multi day list", phrase: "every mon, wed and fri at 8:30", wantFreq: "WEEKLY", wantByDay: []string{"MO", "WE", "FR"}, interval: 1, hour: 8, min: 30, hasTime: true},
		{name: "day list unordered input normalized", phrase: "every fri, mon at 8:30", wantFreq: "WEEKLY", wantByDay: []string{"MO", "FR"}, interval: 1, hour: 8, min: 30, hasTime: true},
		{name: "every day at 9:00", phrase: "every day at 9:00", wantFreq: "DAILY", interval: 1, hour: 9, min: 0, hasTime: true},
		{name: "every 2 days at 7am", phrase: "every 2 days at 7am", wantFreq: "DAILY", interval: 2, hour: 7, min: 0, hasTime: true},
		{name: "every 2 days no time", phrase: "every 2 days", wantFreq: "DAILY", interval: 2, hasTime: false},
		{name: "every day no time", phrase: "every day", wantFreq: "DAILY", interval: 1, hasTime: false},
		{name: "every month on day 1", phrase: "every month on day 1 at 9:00", wantFreq: "MONTHLY", monthDay: []int{1}, interval: 1, hour: 9, min: 0, hasTime: true},
		{name: "every week uses now weekday", phrase: "every week at 9", wantFreq: "WEEKLY", wantByDay: []string{"TU"}, interval: 1, hour: 9, min: 0, hasTime: true},
		{name: "every at 5 uses now weekday", phrase: "every at 5", wantFreq: "WEEKLY", wantByDay: []string{"TU"}, interval: 1, hour: 5, min: 0, hasTime: true},
		{name: "case insensitive", phrase: "EVERY WED AT 5 PM", wantFreq: "WEEKLY", wantByDay: []string{"WE"}, interval: 1, hour: 17, min: 0, hasTime: true},
		{name: "plural days tolerated", phrase: "every tuesdays at 7:15", wantFreq: "WEEKLY", wantByDay: []string{"TU"}, interval: 1, hour: 7, min: 15, hasTime: true},
		{name: "every 2 weeks", phrase: "every 2 weeks at 18:45", wantFreq: "WEEKLY", wantByDay: []string{"TU"}, interval: 2, hour: 18, min: 45, hasTime: true},
		{name: "no every prefix", phrase: "sometimes on tuesdays", wantErr: true},
		{name: "unknown day", phrase: "every batman at 5", wantErr: true},
		{name: "empty after every", phrase: "every", wantErr: true},
		{name: "invalid hour rejected", phrase: "every wed at 25", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := ParseRecurrencePhrase(tt.phrase, now)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseRecurrencePhrase(%q) = %+v, want error", tt.phrase, spec)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseRecurrencePhrase(%q): %v", tt.phrase, err)
			}
			if spec.Freq != tt.wantFreq {
				t.Errorf("Freq = %q, want %q", spec.Freq, tt.wantFreq)
			}
			if spec.Interval != tt.interval {
				t.Errorf("Interval = %d, want %d", spec.Interval, tt.interval)
			}
			if strings.Join(spec.ByDay, ",") != strings.Join(tt.wantByDay, ",") {
				t.Errorf("ByDay = %v, want %v", spec.ByDay, tt.wantByDay)
			}
			if strings.Join(intsToStrings(spec.ByMonthDay), ",") != strings.Join(intsToStrings(tt.monthDay), ",") {
				t.Errorf("ByMonthDay = %v, want %v", spec.ByMonthDay, tt.monthDay)
			}
			if spec.HasTime != tt.hasTime {
				t.Errorf("HasTime = %v, want %v", spec.HasTime, tt.hasTime)
			}
			if tt.hasTime && (spec.Hour != tt.hour || spec.Minute != tt.min) {
				t.Errorf("time = %02d:%02d, want %02d:%02d", spec.Hour, spec.Minute, tt.hour, tt.min)
			}
		})
	}
}

func TestParseDurationPhrase(t *testing.T) {
	anchor := time.Date(2026, 12, 11, 17, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		phrase   string
		wantCnt  int
		wantDays int // until = anchor + wantDays, only for span phrases
		wantErr  bool
	}{
		{name: "months", phrase: "for the next 4 months", wantCnt: 0, wantDays: 0}, // AddDate months; checked separately
		{name: "times", phrase: "for 10 times", wantCnt: 10},
		{name: "weeks", phrase: "for 3 weeks", wantDays: 21},
		{name: "days", phrase: "for 10 days", wantDays: 10},
		{name: "hours", phrase: "for 2 hours", wantDays: 0},
		{name: "zero rejected", phrase: "for 0 days", wantErr: true},
		{name: "unparseable", phrase: "for ages", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			count, until, err := ParseDurationPhrase(tt.phrase, anchor)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ParseDurationPhrase(%q) = (%d, %v), want error", tt.phrase, count, until)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseDurationPhrase(%q): %v", tt.phrase, err)
			}
			if count != tt.wantCnt {
				t.Errorf("count = %d, want %d", count, tt.wantCnt)
			}
			switch tt.phrase {
			case "for the next 4 months":
				want := anchor.AddDate(0, 4, 0)
				if !until.Equal(want) {
					t.Errorf("until = %v, want %v", until, want)
				}
			case "for 2 hours":
				want := anchor.Add(2 * time.Hour)
				if !until.Equal(want) {
					t.Errorf("until = %v, want %v", until, want)
				}
			default:
				if tt.wantDays > 0 {
					want := anchor.AddDate(0, 0, tt.wantDays)
					if !until.Equal(want) {
						t.Errorf("until = %v, want %v", until, want)
					}
				} else if !until.IsZero() && tt.wantCnt > 0 {
					t.Errorf("until = %v, want zero for count phrases", until)
				}
			}
		})
	}
}

func TestBuildRRuleRoundTrip(t *testing.T) {
	loc := denver(t)
	start := time.Date(2026, 12, 16, 17, 0, 0, 0, loc) // Wednesday
	spec := &RecurrenceSpec{Freq: "WEEKLY", Interval: 1, ByDay: []string{"WE"}, Hour: 17, Minute: 0, HasTime: true}
	stored := BuildRRule(spec, start)
	r := mustRule(t, stored, loc)
	if r.Freq != "WEEKLY" || strings.Join(r.ByDay, ",") != "WE" {
		t.Fatalf("round-trip drifted: %+v", r)
	}
	first, ok := r.Next(start.Add(-time.Hour))
	if !ok || first.UTC().Format(time.RFC3339) != "2026-12-17T00:00:00Z" {
		t.Fatalf("first occurrence = %v (%v), want 2026-12-17T00:00:00Z", first, ok)
	}
}

func intsToStrings(in []int) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = strconv.Itoa(v)
	}
	return out
}

func TestParseHourTokenMeridiemForms(t *testing.T) {
	// The intake regexes capture (a\.?m\.?|p\.?m\.?), so every form below
	// reaches parseHourToken. Each must map through the 12-hour clock, not
	// fall through to the 24-hour default — which would silently fire
	// "at 5 pm." twelve hours early (and "at 5 p." five hours late).
	tests := []struct {
		tok      string
		meridiem string
		want     int
		valid    bool
	}{
		{"5", "", 5, true},
		{"23", "", 23, true},
		{"24", "", 0, false},
		{"5", "pm", 17, true},
		{"5", "pm.", 17, true},
		{"5", "p.m.", 17, true},
		{"5", "p_m", 17, true},
		{"5", "p.", 17, true},
		{"5", "p", 17, true},
		{"12", "pm", 12, true},
		{"12", "pm.", 12, true},
		{"13", "pm.", 0, false},
		{"0", "pm.", 0, false},
		{"5", "am", 5, true},
		{"5", "am.", 5, true},
		{"5", "a.m.", 5, true},
		{"5", "a_m", 5, true},
		{"5", "a.", 5, true},
		{"5", "a", 5, true},
		{"12", "am", 0, true},
		{"12", "am.", 0, true},
		{"13", "am.", 0, false},
		{"0", "am.", 0, false},
	}
	for _, tt := range tests {
		h, valid := parseHourToken(tt.tok, tt.meridiem)
		if valid != tt.valid || (valid && h != tt.want) {
			t.Errorf("parseHourToken(%q, %q) = (%d, %v), want (%d, %v)",
				tt.tok, tt.meridiem, h, valid, tt.want, tt.valid)
		}
	}
}

func TestInstantMonotonicAcrossDstGap(t *testing.T) {
	// firstIndexAfter's binary search (and the bounded backward catch-up
	// walk) require the candidate sequence to be non-decreasing in
	// ABSOLUTE time. Across the 2027-03-14 spring-forward gap the
	// corrected gap-day instant (the 09:00Z transition, 02:00 MST) has a
	// SMALLER time-of-day than the next day's 02:30 MDT (08:30Z) but sits
	// a full day later in absolute terms — the sequence stays monotonic.
	// Pin that directly so the ordering assumption cannot regress.
	loc := denver(t)
	r := mustRule(t, "DTSTART=20270313T023000;FREQ=DAILY", loc)
	prev, ok := r.instant(0)
	if !ok {
		t.Fatal("instant(0) not ok")
	}
	if got := prev.UTC().Format(time.RFC3339); got != "2027-03-13T09:30:00Z" {
		t.Fatalf("instant(0) = %s, want 2027-03-13T09:30:00Z", got)
	}
	for i := 1; i <= 5; i++ {
		cur, ok := r.instant(i)
		if !ok {
			t.Fatalf("instant(%d) not ok", i)
		}
		if cur.Before(prev) {
			t.Fatalf("instant(%d)=%s is before instant(%d)=%s — candidate sequence not monotonic; binary search would return wrong instants",
				i, cur.UTC().Format(time.RFC3339), i-1, prev.UTC().Format(time.RFC3339))
		}
		prev = cur
	}
	if got := prev.UTC().Format(time.RFC3339); got != "2027-03-18T08:30:00Z" {
		t.Fatalf("instant(5) = %s, want 2027-03-18T08:30:00Z", got)
	}
}
