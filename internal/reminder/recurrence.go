package reminder

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// This file implements the recurrence engine for recurring reminders
// (approved design §2):
//
//   - a small RFC 5545 (iCalendar RRULE) subset — FREQ (DAILY/WEEKLY/
//     MONTHLY/YEARLY) + INTERVAL + BYDAY/BYMONTHDAY + COUNT/UNTIL — not a
//     general cron parser (decision D3),
//   - next-occurrence computation against an injectable clock, with the
//     wall-clock rule expressed in an IANA timezone and all stored instants
//     in UTC (decision D4: next_fire_at is precomputed),
//   - explicit DST semantics (design §7 Q4 — proposed defaults, captain to
//     confirm in the PR):
//
//     spring-forward gap (a wall time that does not exist, e.g. 02:30 on
//     the day clocks jump 02:00→03:00): fire at the first valid instant
//     after the gap (the transition instant, 03:00 local in the Denver
//     example). Go's time.Date instead normalizes a non-existent wall
//     time to an instant BEFORE the transition (02:30 would render as
//     01:30 local), so instant() detects the gap via the rendered
//     wall time and shifts to the transition via transitionInstant.
//
//     fall-back overlap (a wall time that maps to two UTC instants, e.g.
//     01:30 occurring twice on the day clocks fall back): fire exactly
//     once, at the FIRST (earlier) UTC instant. Go's time.Date picks the
//     offset in effect before the transition for ambiguous wall times, and
//     the occurrences UNIQUE(schedule_id, occurrence_at) key makes a
//     duplicate local fire impossible regardless.
//
//     backward clock jump: next_fire_at is a UTC instant and every firing
//     is claimed atomically through the UNIQUE occurrence key, so a clock
//     that jumps backward cannot re-fire an instant that was already
//     claimed; the bounded catch-up pass (D5) keeps downtime behaviour
//     deterministic.

// maxRuleIterations bounds candidate generation so a malformed or
// far-fetched rule can never spin a tick forever. At DAILY frequency this
// is ~274 years of candidates — far beyond any household schedule.
const maxRuleIterations = 100000

// RRule is a parsed RFC 5545 RRULE subset. DTSTART is carried as a
// wall-clock anchor in the schedule's IANA timezone (Start has the location
// attached); UNTIL is a UTC instant.
type RRule struct {
	// Freq is one of DAILY, WEEKLY, MONTHLY, YEARLY.
	Freq string
	// Interval is the repeat step (>=1). DAILY: every Interval days.
	// WEEKLY: every Interval weeks. MONTHLY: every Interval months.
	// YEARLY: every Interval years.
	Interval int
	// ByDay holds two-letter day codes (MO,TU,WE,TH,FR,SA,SU), normalized
	// in MO..SU order, for WEEKLY frequency.
	ByDay []string
	// ByMonthDay holds day-of-month values (1-31) for MONTHLY/YEARLY
	// frequency; multiple values fire on each listed day within the period
	// (sorted ascending at parse time, which keeps the candidate sequence
	// non-decreasing for the binary search). Empty means "same day of month
	// as DTSTART" (clamped to month length).
	ByMonthDay []int
	// Count caps the total number of occurrences (0 = unbounded).
	Count int
	// Until is the inclusive final-occurrence UTC instant (zero = unbounded).
	Until time.Time
	// Start is the DTSTART wall-clock anchor with its IANA location attached.
	Start time.Time
}

// ParseRRule parses a stored recurrence string of the form
//
//	DTSTART=20261211T170000;FREQ=WEEKLY;BYDAY=WE;UNTIL=20270409T215959Z
//
// DTSTART is a wall-clock local time interpreted in loc (the schedule's
// IANA timezone); UNTIL is a UTC instant (trailing Z) or a wall-clock time
// in loc. Unknown keys are rejected so a typo cannot silently change
// semantics.
func ParseRRule(s string, loc *time.Location) (*RRule, error) {
	if loc == nil {
		loc = time.UTC
	}
	r := &RRule{Interval: 1}
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ";") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return nil, fmt.Errorf("malformed recurrence part %q", part)
		}
		key = strings.ToUpper(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		if seen[key] {
			return nil, fmt.Errorf("duplicate %s in recurrence rule", key)
		}
		seen[key] = true
		switch key {
		case "DTSTART":
			t, err := parseRuleDateTime(value, loc)
			if err != nil {
				return nil, fmt.Errorf("parsing DTSTART: %w", err)
			}
			r.Start = t
		case "FREQ":
			r.Freq = strings.ToUpper(value)
			switch r.Freq {
			case "DAILY", "WEEKLY", "MONTHLY", "YEARLY":
			default:
				return nil, fmt.Errorf("unsupported FREQ %q (subset supports DAILY/WEEKLY/MONTHLY/YEARLY)", value)
			}
		case "INTERVAL":
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("INTERVAL must be a positive integer, got %q", value)
			}
			r.Interval = n
		case "BYDAY":
			for _, code := range strings.Split(value, ",") {
				code = strings.ToUpper(strings.TrimSpace(code))
				if !validDayCode(code) {
					return nil, fmt.Errorf("invalid BYDAY code %q", code)
				}
				if !contains(r.ByDay, code) {
					r.ByDay = append(r.ByDay, code)
				}
			}
			if len(r.ByDay) == 0 {
				return nil, fmt.Errorf("BYDAY has no day codes")
			}
		case "BYMONTHDAY":
			for _, v := range strings.Split(value, ",") {
				n, err := strconv.Atoi(strings.TrimSpace(v))
				if err != nil || n < 1 || n > 31 {
					return nil, fmt.Errorf("invalid BYMONTHDAY %q", v)
				}
				if !containsInt(r.ByMonthDay, n) {
					r.ByMonthDay = append(r.ByMonthDay, n)
				}
			}
			// Ascending order guarantees the candidate sequence is
			// non-decreasing in the occurrence index, which the binary
			// search in firstIndexAfter requires.
			sort.Ints(r.ByMonthDay)
		case "COUNT":
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 {
				return nil, fmt.Errorf("COUNT must be a positive integer, got %q", value)
			}
			r.Count = n
		case "UNTIL":
			t, err := parseRuleDateTime(value, loc)
			if err != nil {
				return nil, fmt.Errorf("parsing UNTIL: %w", err)
			}
			r.Until = t.UTC()
		default:
			return nil, fmt.Errorf("unsupported recurrence key %q", key)
		}
	}
	if r.Start.IsZero() {
		return nil, fmt.Errorf("recurrence rule missing DTSTART")
	}
	if r.Freq == "" {
		return nil, fmt.Errorf("recurrence rule missing FREQ")
	}
	if r.Freq == "WEEKLY" {
		if len(r.ByDay) == 0 {
			// No BYDAY: weekly repeats on DTSTART's own weekday —
			// normalize so the stored form is self-describing.
			r.ByDay = []string{dayCode(r.Start.Weekday())}
		}
		sortDayCodes(r.ByDay)
	}
	if len(r.ByDay) > 0 && r.Freq != "WEEKLY" {
		return nil, fmt.Errorf("BYDAY is only valid with FREQ=WEEKLY")
	}
	if len(r.ByMonthDay) > 0 && r.Freq != "MONTHLY" && r.Freq != "YEARLY" {
		return nil, fmt.Errorf("BYMONTHDAY is only valid with FREQ=MONTHLY or FREQ=YEARLY")
	}
	return r, nil
}

// String renders the rule back to its canonical stored form. DTSTART is a
// wall-clock local time (no Z) — the schedules.timezone column carries the
// IANA zone that gives it meaning; UNTIL is a UTC instant (with Z) so its
// bound is absolute.
func (r *RRule) String() string {
	var b strings.Builder
	b.WriteString("DTSTART=")
	b.WriteString(r.Start.Format("20060102T150405"))
	b.WriteString(";FREQ=")
	b.WriteString(r.Freq)
	if r.Interval != 1 {
		b.WriteString(";INTERVAL=")
		b.WriteString(strconv.Itoa(r.Interval))
	}
	if len(r.ByDay) > 0 {
		b.WriteString(";BYDAY=")
		b.WriteString(strings.Join(r.ByDay, ","))
	}
	if len(r.ByMonthDay) > 0 {
		parts := make([]string, len(r.ByMonthDay))
		for i, d := range r.ByMonthDay {
			parts[i] = strconv.Itoa(d)
		}
		b.WriteString(";BYMONTHDAY=")
		b.WriteString(strings.Join(parts, ","))
	}
	if r.Count > 0 {
		b.WriteString(";COUNT=")
		b.WriteString(strconv.Itoa(r.Count))
	}
	if !r.Until.IsZero() {
		b.WriteString(";UNTIL=")
		b.WriteString(r.Until.UTC().Format("20060102T150405Z"))
	}
	return b.String()
}

// Next returns the first occurrence instant strictly after `after`, and
// whether one exists (false means the rule is exhausted: COUNT reached or
// past UNTIL). Candidate wall times are computed in the rule's timezone
// and mapped to UTC instants, so DST gaps normalize forward and overlaps
// pick the earlier instant (see the DST note at the top of this file).
func (r *RRule) Next(after time.Time) (time.Time, bool) {
	j := r.firstIndexAfter(after)
	if j < 0 {
		return time.Time{}, false
	}
	inst, ok := r.instant(j)
	if !ok {
		return time.Time{}, false
	}
	if r.Count > 0 && j+1 > r.Count {
		return time.Time{}, false
	}
	if !r.Until.IsZero() && inst.After(r.Until) {
		return time.Time{}, false
	}
	return inst, true
}

// LatestAtOrBefore returns the last occurrence instant at or before `t`,
// and whether one exists. Used by the bounded catch-up pass to find the
// most recent missed occurrence after downtime.
func (r *RRule) LatestAtOrBefore(t time.Time) (time.Time, bool) {
	// The answer is the last index of the walkable prefix bounded by
	// walkLimit.
	limit := r.walkLimit(t)
	if limit <= 0 {
		return time.Time{}, false
	}
	inst, ok := r.instant(limit - 1)
	if !ok {
		return time.Time{}, false
	}
	return inst, true
}

// walkLimit returns the number of walkable candidate indices: the prefix
// bounded by COUNT, UNTIL, and the first candidate strictly after t. Both
// LatestAtOrBefore and recentOccurrencesIn index into this prefix.
func (r *RRule) walkLimit(t time.Time) int {
	limit := maxRuleIterations
	if r.Count > 0 && r.Count < limit {
		limit = r.Count
	}
	if !r.Until.IsZero() {
		if u := r.firstIndexAfter(r.Until); u >= 0 && u < limit {
			limit = u
		}
	}
	if j := r.firstIndexAfter(t); j >= 0 && j < limit {
		limit = j
	}
	if limit < 0 {
		limit = 0
	}
	return limit
}

// recentOccurrencesIn returns up to limit on-grid instants in [lo, hi),
// ascending — the bounded catch-up enumeration. Walking the prefix
// BACKWARD from its newest index costs O(log n + limit) index steps no
// matter how old lo is, so a schedule resumed after a months-long outage
// (or a corrupted next_fire_at) cannot stall the tick thread by
// enumerating every elapsed grid point. Whatever does not fit is the
// caller's to aggregate; this never materializes more than limit instants.
//
// The candidate sequence is non-decreasing in the index — the same property
// firstIndexAfter's binary search relies on — so the backward walk stops at
// the first instant below lo. BYMONTHDAY clamping can place several indices
// on one instant (Feb 29/30 collapse onto Feb 28); duplicates are collapsed.
func (r *RRule) recentOccurrencesIn(lo, hi time.Time, limit int) []time.Time {
	if limit <= 0 {
		return nil
	}
	out := make([]time.Time, 0, limit)
	for i := r.walkLimit(hi) - 1; i >= 0 && len(out) < limit; i-- {
		inst, ok := r.instant(i)
		if !ok {
			break
		}
		if !inst.Before(hi) {
			// On-grid duplicates clamped onto hi itself: hi is exclusive.
			continue
		}
		if inst.Before(lo) {
			// Non-decreasing sequence: every older index is at or below
			// this instant, hence also before lo.
			break
		}
		if len(out) == 0 || !inst.Equal(out[len(out)-1]) {
			out = append(out, inst)
		}
	}
	for l, rr := 0, len(out)-1; l < rr; l, rr = l+1, rr-1 {
		out[l], out[rr] = out[rr], out[l]
	}
	return out
}

// firstIndexAfter binary-searches the smallest candidate index whose
// instant is strictly after target, or returns -1 when no candidate in
// [0, maxRuleIterations) qualifies. The candidate sequence is
// non-decreasing in the index (BYDAY/BYMONTHDAY are sorted at parse time
// and every FREQ's civil arithmetic moves forward), which is what makes
// the binary search exact — and keeps Next/LatestAtOrBefore O(log n)
// instead of rescanning the grid from index 0 on every tick.
func (r *RRule) firstIndexAfter(target time.Time) int {
	lo, hi := 0, maxRuleIterations-1
	if inst, ok := r.instant(hi); !ok || !inst.After(target) {
		return -1
	}
	for lo < hi {
		mid := lo + (hi-lo)/2
		if inst, ok := r.instant(mid); ok && inst.After(target) {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return lo
}

// NextN returns up to n upcoming occurrence instants strictly after
// `after` — the interpreted-schedule echo shown to the owner before a
// schedule goes active (FAC-6 requirement).
func (r *RRule) NextN(after time.Time, n int) []time.Time {
	out := make([]time.Time, 0, n)
	cursor := after
	for len(out) < n {
		next, ok := r.Next(cursor)
		if !ok {
			break
		}
		out = append(out, next)
		cursor = next
	}
	return out
}

// wallTime is an intended wall-clock civil time (the candidate occurrence
// BEFORE timezone normalization). Keeping the intended components separate
// from the normalized instant is what makes DST-gap detection possible:
// time.Date(civil, loc) renders a different wall time exactly on gap days.
type wallTime struct {
	year   int
	month  time.Month
	day    int
	hour   int
	minute int
	second int
}

// instant computes the i-th (0-based) occurrence of the rule as a UTC
// instant. ok=false means the candidate sequence is exhausted.
func (r *RRule) instant(i int) (time.Time, bool) {
	w, ok := r.candidate(i)
	if !ok {
		return time.Time{}, false
	}
	loc := r.Start.Location()
	inst := time.Date(w.year, w.month, w.day, w.hour, w.minute, w.second, 0, loc)
	// DST spring-forward gap: the intended wall time does not exist and Go
	// normalized inst to an earlier one (rendered wall < intended). Fire at
	// the transition instant instead — the first valid instant after the
	// gap (proposed default, design §7 Q4). An overlap wall time DOES exist
	// (twice); Go picks the earlier offset, i.e. the first instant, which
	// is the desired fire-once semantics and needs no correction.
	rendered := inst.In(loc)
	if rendered.Hour() != w.hour || rendered.Minute() != w.minute {
		if t, found := transitionInstant(inst); found {
			return t, true
		}
	}
	return inst, true
}

// transitionInstant binary-searches the first instant at or after `from`
// whose UTC offset differs from from's own offset — the DST transition
// that ends a spring-forward gap. It uses only public API (Format with the
// offset layout) and converges to 1-second resolution.
func transitionInstant(from time.Time) (time.Time, bool) {
	loc := from.Location()
	off := from.Format("-07:00")
	atOffset := func(sec int64) bool {
		return time.Unix(sec, 0).In(loc).Format("-07:00") == off
	}
	// Search in whole seconds: a dyadic halving of a time.Time range never
	// lands exactly on the transition boundary, leaving hi up to a second
	// (or a fractional offset of it) past the true instant.
	lo, hi := from.Unix(), from.Unix()+86400
	if atOffset(hi) {
		hi = from.Unix() + 172800
		if atOffset(hi) {
			return time.Time{}, false
		}
	}
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		if atOffset(mid) {
			lo = mid
		} else {
			hi = mid
		}
	}
	return time.Unix(hi, 0), true
}

// candidate computes the i-th (0-based) intended wall-clock occurrence of
// the rule. ok=false means the rule is exhausted. Civil arithmetic is done
// date-only in UTC (civilAddDays) so timezone normalization never leaks
// into the intended wall time — instant() applies the timezone exactly
// once, with DST-gap detection.
func (r *RRule) candidate(i int) (wallTime, bool) {
	start := r.Start
	interval := r.Interval
	h, mi, s := start.Hour(), start.Minute(), start.Second()
	switch r.Freq {
	case "DAILY":
		y, mo, d := civilAddDays(start, i*interval)
		return wallTime{y, mo, d, h, mi, s}, true
	case "WEEKLY":
		// Week index w = i / len(ByDay); within the week, the day is the
		// sorted BYDAY position. Weeks anchor to DTSTART's own week so
		// "every wed at 5" lands on Wednesdays.
		perWeek := len(r.ByDay)
		w := i / perWeek
		dow := dayCodeToIndex(r.ByDay[i%perWeek])
		ay, amo, ad := civilAddDays(start, -int((int(start.Weekday())+6)%7)) // Monday of DTSTART's week
		y, mo, d := civilAddDaysTo(ay, amo, ad, w*7*interval+dow)
		return wallTime{y, mo, d, h, mi, s}, true
	case "MONTHLY":
		days := r.ByMonthDay
		if len(days) == 0 {
			days = []int{start.Day()}
		}
		// Every Interval-th month: with INTERVAL=2 the month index skips
		// one month per step (m, m+interval, m+2*interval, ...).
		m := (i / len(days)) * interval
		day := days[i%len(days)]
		// Anchor on the first of the target month so day-of-month never
		// overflows into the next month; clamp to month length (Jan 31 +
		// 1 month → Feb 28/29, the calendar convention).
		monthStart := time.Date(start.Year(), start.Month()+time.Month(m), 1, 0, 0, 0, 0, time.UTC)
		last := daysInMonth(monthStart.Year(), monthStart.Month())
		if day > last {
			day = last
		}
		return wallTime{monthStart.Year(), monthStart.Month(), day, h, mi, s}, true
	case "YEARLY":
		// Every Interval-th year. Multiple BYMONTHDAY values fire on each
		// listed day within the year (day 1,15 → two candidates per year),
		// mirroring the MONTHLY branch. Clamping to month length keeps the
		// sequence non-decreasing: equal clamped instants are adjacent in
		// index, which firstIndexAfter's binary search tolerates.
		days := r.ByMonthDay
		if len(days) == 0 {
			days = []int{start.Day()}
		}
		y := start.Year() + (i/len(days))*interval
		day := days[i%len(days)]
		last := daysInMonth(y, start.Month())
		if day > last {
			day = last // e.g. Feb 29 yearly rule → Feb 28 in non-leap years
		}
		return wallTime{y, start.Month(), day, h, mi, s}, true
	}
	return wallTime{}, false
}

// civilAddDays adds whole days to a civil date (date-only arithmetic in a
// fixed UTC location — never touches wall-clock time-of-day, so DST can
// not shift it) and returns the resulting Y/M/D.
func civilAddDays(t time.Time, days int) (int, time.Month, int) {
	y, mo, d := t.Year(), t.Month(), t.Day()
	return civilAddDaysTo(y, mo, d, days)
}

// civilAddDaysTo adds whole days to a Y/M/D civil date, normalizing
// overflow (day 32 → next month) without any timezone involvement.
func civilAddDaysTo(y int, mo time.Month, d, days int) (int, time.Month, int) {
	dd := time.Date(y, mo, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, days)
	return dd.Year(), dd.Month(), dd.Day()
}

func daysInMonth(y int, m time.Month) int {
	return time.Date(y, m+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

func validDayCode(code string) bool {
	return contains([]string{"MO", "TU", "WE", "TH", "FR", "SA", "SU"}, code)
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func containsInt(list []int, n int) bool {
	for _, v := range list {
		if v == n {
			return true
		}
	}
	return false
}

func dayCode(w time.Weekday) string {
	codes := []string{"SU", "MO", "TU", "WE", "TH", "FR", "SA"}
	return codes[int(w)%7]
}

func dayCodeToIndex(code string) int {
	switch code {
	case "MO":
		return 0
	case "TU":
		return 1
	case "WE":
		return 2
	case "TH":
		return 3
	case "FR":
		return 4
	case "SA":
		return 5
	case "SU":
		return 6
	}
	return 0
}

// sortDayCodes normalizes day codes to MO..SU order (in-place).
func sortDayCodes(codes []string) {
	for i := 1; i < len(codes); i++ {
		for j := i; j > 0 && dayCodeToIndex(codes[j]) < dayCodeToIndex(codes[j-1]); j-- {
			codes[j], codes[j-1] = codes[j-1], codes[j]
		}
	}
}

// parseRuleDateTime parses a basic-format iCalendar datetime
// (yyyyMMdd'T'HHmmss[Z]). A trailing Z means a UTC instant; otherwise the
// value is a wall-clock time in loc. RFC3339 is also accepted.
func parseRuleDateTime(value string, loc *time.Location) (time.Time, error) {
	utc := strings.HasSuffix(value, "Z")
	v := strings.TrimSuffix(value, "Z")
	t, err := time.Parse("20060102T150405", v)
	if err != nil {
		if t2, err2 := time.Parse(time.RFC3339, value); err2 == nil {
			if utc {
				return t2.UTC(), nil
			}
			return t2.In(loc), nil
		}
		return time.Time{}, fmt.Errorf("invalid datetime %q", value)
	}
	if utc {
		return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, time.UTC), nil
	}
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), 0, loc), nil
}

// ── Natural-language intake ──────────────────────────────────────────────────

// RecurrenceSpec is the parsed form of a natural-language recurrence
// phrase ("every wed at 5") plus an optional bound ("for the next 4
// months" / "for 10 times"). BuildRRule turns a spec into the stored
// RRULE-subset string anchored at a concrete start instant.
type RecurrenceSpec struct {
	Freq       string // DAILY | WEEKLY | MONTHLY | YEARLY
	Interval   int    // >=1
	ByDay      []string
	ByMonthDay []int
	Count      int // 0 = unbounded
	Until      time.Time
	Hour       int
	Minute     int
	HasTime    bool
}

var (
	recIntervalRe = regexp.MustCompile(`^(\d+)\s+(days?|weeks?)(?:\s+(.+))?$`)
	recTimeAtRe   = regexp.MustCompile(`^(.*?)\s*at\s+(\d{1,2})(?::(\d{2}))?\s*(a\.?m\.?|p\.?m\.?)?$`)
	recTimeBareRe = regexp.MustCompile(`^(.*?)\s+(\d{1,2}):(\d{2})\s*(a\.?m\.?|p\.?m\.?)?$`)
	recMonthDayRe = regexp.MustCompile(`^month\s+(?:on\s+)?(?:day\s+|the\s+)?(\d{1,2})(?:st|nd|rd|th)?$`)
	recDurationRe = regexp.MustCompile(`^(\d+)\s+(times?|seconds?|minutes?|hours?|days?|weeks?|months?|years?)$`)
)

// ParseRecurrencePhrase parses natural-language recurrence expressions:
//
//	"every wed at 5"          → WEEKLY BYDAY=WE 05:00 (bare hour = 24h)
//	"every wednesday at 5 pm" → WEEKLY BYDAY=WE 17:00
//	"every mon, wed and fri at 8:30"
//	"every day at 9:00" / "every 2 days at 7am" / "every 2 days"
//	"every month on day 1 at 9:00"
//
// When the phrase omits the time of day, HasTime=false and the caller
// anchors at the current time.
func ParseRecurrencePhrase(phrase string, now time.Time) (*RecurrenceSpec, error) {
	in := strings.ToLower(strings.TrimSpace(phrase))
	in = strings.NewReplacer("\t", " ").Replace(in)
	for strings.Contains(in, "  ") {
		in = strings.ReplaceAll(in, "  ", " ")
	}
	if !strings.HasPrefix(in, "every ") {
		return nil, fmt.Errorf("recurrence phrase must start with \"every\" (e.g. \"every wed at 5\")")
	}
	body := strings.TrimSpace(strings.TrimPrefix(in, "every "))
	if body == "" {
		return nil, fmt.Errorf("recurrence phrase is empty after \"every\"")
	}

	spec := &RecurrenceSpec{Freq: "WEEKLY", Interval: 1, Hour: now.Hour(), Minute: now.Minute()}

	// Optional interval prefix: "2 days at 7am" / "2 weeks" / "2 days".
	if m := recIntervalRe.FindStringSubmatch(body); m != nil {
		n, _ := strconv.Atoi(m[1])
		if n < 1 {
			return nil, fmt.Errorf("interval must be at least 1")
		}
		spec.Interval = n
		if m[2][0] == 'd' {
			spec.Freq = "DAILY"
		}
		if m[3] != "" {
			body = m[3]
		} else {
			body = ""
		}
	}

	// Optional time-of-day suffix: "at 5", "at 5:00 pm", "at 17:00", or a
	// bare trailing "9:00".
	if rest, h, mi, ok := extractTimeOfDay(body); ok {
		spec.Hour, spec.Minute, spec.HasTime = h, mi, true
		body = rest
	}
	body = strings.TrimSpace(body)

	switch {
	case body == "day" || body == "days":
		spec.Freq = "DAILY"
		spec.ByDay = nil
	case body == "":
		if spec.Freq != "DAILY" {
			// "every at 5" — no cadence word: weekly on now's weekday.
			spec.ByDay = []string{dayCode(now.Weekday())}
		}
	case body == "week":
		spec.Freq = "WEEKLY"
		spec.ByDay = []string{dayCode(now.Weekday())}
	case recMonthDayRe.MatchString(body):
		m := recMonthDayRe.FindStringSubmatch(body)
		d, _ := strconv.Atoi(m[1])
		if d < 1 || d > 31 {
			return nil, fmt.Errorf("day of month must be 1-31")
		}
		spec.Freq = "MONTHLY"
		spec.ByMonthDay = []int{d}
		spec.ByDay = nil
	default:
		days, err := parseDayList(body)
		if err != nil {
			return nil, fmt.Errorf("%w (in phrase %q)", err, phrase)
		}
		spec.Freq = "WEEKLY"
		spec.ByDay = days
	}
	return spec, nil
}

// ParseDurationPhrase parses the bound of a recurrence: "for the next
// 4 months", "for 3 weeks", "for 10 days", "for 10 times". It returns
// (count, until, error): for "N times" count=N with a zero until; for
// time-span phrases until=anchor+N units (UTC instant) with count=0.
func ParseDurationPhrase(phrase string, anchor time.Time) (count int, until time.Time, err error) {
	in := strings.ToLower(strings.TrimSpace(phrase))
	in = strings.TrimPrefix(in, "for the ")
	in = strings.TrimPrefix(in, "for ")
	in = strings.TrimPrefix(in, "next ")
	in = strings.TrimSpace(in)
	m := recDurationRe.FindStringSubmatch(in)
	if m == nil {
		return 0, time.Time{}, fmt.Errorf("could not parse duration %q; try \"for the next 4 months\" or \"for 10 times\"", phrase)
	}
	n, _ := strconv.Atoi(m[1])
	if n < 1 {
		return 0, time.Time{}, fmt.Errorf("duration must be at least 1")
	}
	switch strings.TrimSuffix(m[2], "s") {
	case "time":
		return n, time.Time{}, nil
	case "month":
		return 0, anchor.AddDate(0, n, 0).UTC(), nil
	case "year":
		return 0, anchor.AddDate(n, 0, 0).UTC(), nil
	case "week":
		return 0, anchor.AddDate(0, 0, n*7).UTC(), nil
	case "day":
		return 0, anchor.AddDate(0, 0, n).UTC(), nil
	case "hour":
		return 0, anchor.Add(time.Duration(n) * time.Hour).UTC(), nil
	case "minute":
		return 0, anchor.Add(time.Duration(n) * time.Minute).UTC(), nil
	default: // seconds — bounded horizons this short rarely recur, but honor them
		return 0, anchor.Add(time.Duration(n) * time.Second).UTC(), nil
	}
}

// BuildRRule renders a RecurrenceSpec into the stored RRULE-subset string,
// anchored at start (a wall-clock instant in the schedule's timezone). When
// the phrase carried no explicit time of day, start's own time is used.
func BuildRRule(spec *RecurrenceSpec, start time.Time) string {
	h, mi := spec.Hour, spec.Minute
	if !spec.HasTime {
		h, mi = start.Hour(), start.Minute()
	}
	anchor := time.Date(start.Year(), start.Month(), start.Day(), h, mi, 0, 0, start.Location())
	var b strings.Builder
	b.WriteString("DTSTART=")
	b.WriteString(anchor.Format("20060102T150405"))
	b.WriteString(";FREQ=")
	b.WriteString(spec.Freq)
	if spec.Interval != 1 {
		b.WriteString(";INTERVAL=")
		b.WriteString(strconv.Itoa(spec.Interval))
	}
	if len(spec.ByDay) > 0 {
		b.WriteString(";BYDAY=")
		b.WriteString(strings.Join(spec.ByDay, ","))
	}
	if len(spec.ByMonthDay) > 0 {
		parts := make([]string, len(spec.ByMonthDay))
		for i, d := range spec.ByMonthDay {
			parts[i] = strconv.Itoa(d)
		}
		b.WriteString(";BYMONTHDAY=")
		b.WriteString(strings.Join(parts, ","))
	}
	if spec.Count > 0 {
		b.WriteString(";COUNT=")
		b.WriteString(strconv.Itoa(spec.Count))
	}
	if !spec.Until.IsZero() {
		b.WriteString(";UNTIL=")
		b.WriteString(spec.Until.UTC().Format("20060102T150405Z"))
	}
	return b.String()
}

var dayNameToCode = map[string]string{
	"monday": "MO", "mon": "MO",
	"tuesday": "TU", "tue": "TU", "tues": "TU",
	"wednesday": "WE", "wed": "WE",
	"thursday": "TH", "thu": "TH", "thur": "TH", "thurs": "TH",
	"friday": "FR", "fri": "FR",
	"saturday": "SA", "sat": "SA",
	"sunday": "SU", "sun": "SU",
}

// parseDayList parses "wed", "monday and friday", "mon, wed, fri",
// "mondays" (plural tolerated) into RRULE day codes, normalized to
// MO..SU order.
func parseDayList(s string) ([]string, error) {
	s = strings.NewReplacer(" and ", ",", " & ", ",", " + ", ",").Replace(s)
	var codes []string
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		part = strings.TrimSuffix(part, "s") // "mondays" → "monday"
		if part == "" {
			continue
		}
		code, ok := dayNameToCode[part]
		if !ok {
			return nil, fmt.Errorf("unknown day %q", part)
		}
		if !contains(codes, code) {
			codes = append(codes, code)
		}
	}
	if len(codes) == 0 {
		return nil, fmt.Errorf("no days found")
	}
	sortDayCodes(codes)
	return codes, nil
}

// extractTimeOfDay finds a time-of-day token in body ("at 5", "at 5:00
// pm", trailing "9:00") and returns the remaining cadence text plus the
// hour/minute. ok=false when body carries no time token.
func extractTimeOfDay(body string) (rest string, h, mi int, ok bool) {
	if m := recTimeAtRe.FindStringSubmatch(body); m != nil {
		hh, valid := parseHourToken(m[2], m[4])
		min := 0
		if valid && m[3] != "" {
			min, _ = strconv.Atoi(m[3])
			if min > 59 {
				return body, 0, 0, false
			}
		}
		if valid && min <= 59 {
			return strings.TrimSpace(m[1]), hh, min, true
		}
	}
	if m := recTimeBareRe.FindStringSubmatch(body); m != nil {
		hh, valid := parseHourToken(m[2], m[4])
		min, _ := strconv.Atoi(m[3])
		if valid && min <= 59 {
			return strings.TrimSpace(m[1]), hh, min, true
		}
	}
	return body, 0, 0, false
}

// parseHourToken converts an hour token to 0-23. A meridiem suffix makes
// it a 12-hour value (must be 1-12); without one it is a 24-hour value
// (must be 0-23).
func parseHourToken(tok, meridiem string) (h int, valid bool) {
	hh, err := strconv.Atoi(tok)
	if err != nil {
		return 0, false
	}
	// The intake regexes capture (a\.?m\.?|p\.?m\.?), so every dotted and
	// singleton form below is producible input; an unlisted form would fall
	// to the 24-hour default and silently mis-time "at 5 pm." as 05:00.
	switch meridiem {
	case "pm", "pm.", "p.m", "p.m.", "p_m", "p.", "p":
		if hh < 1 || hh > 12 {
			return 0, false
		}
		if hh == 12 {
			return 12, true
		}
		return hh + 12, true
	case "am", "am.", "a.m", "a.m.", "a_m", "a.", "a":
		if hh < 1 || hh > 12 {
			return 0, false
		}
		if hh == 12 {
			return 0, true
		}
		return hh, true
	default:
		if hh < 0 || hh > 23 {
			return 0, false
		}
		return hh, true
	}
}
