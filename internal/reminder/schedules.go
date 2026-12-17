package reminder

// Recurring-schedule tick integration (Phase 5).
//
// The scheduler gains an optional ScheduleStore. When set, every tick (and
// the startup ReschedulePending pass) processes due schedules BEFORE the
// one-shot reminder pass, so a schedule occurrence materializes its reminder
// and is delivered through the hardened one-shot pipeline in the same tick
// (design decision D7: delivery reuses the existing bounded-retry,
// undelivered-record, and fallback paths unchanged).
//
// Catch-up bound (design §7, decision D5 = 1): when several occurrences came
// due while the service was down, ONLY the most recent missed instant fires;
// older ones are recorded in the occurrence ledger as missed /
// past_catchup_bound. The no-double-fire guard is the store's
// UNIQUE(schedule_id, occurrence_at) — a restart re-encountering an old
// instant gets store.ErrOccurrenceExists and only advances the grid.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/famclaw/famclaw/internal/store"
)

// ScheduleStore is the persistence boundary the scheduler needs for
// recurring schedules. *store.DB implements it; test mocks implement it too.
// Kept separate from ReminderStore so existing mocks are unaffected.
type ScheduleStore interface {
	GetDueSchedules(ctx context.Context, now time.Time) ([]*store.Schedule, error)
	ClaimAndFireOccurrence(ctx context.Context, s *store.Schedule, occurrenceAt time.Time, r *store.Reminder, now time.Time) error
	RecordMissedOccurrences(ctx context.Context, scheduleID int64, instants []time.Time, state, reason string, now time.Time) error
	SetScheduleNextFire(ctx context.Context, id int64, nextFireAt time.Time, status string, now time.Time) error
	SetScheduleStatus(ctx context.Context, id int64, status string, now time.Time) error
}

// Compile-time proof the real store satisfies the scheduler's boundary.
var _ ScheduleStore = (*store.DB)(nil)

// ReasonPastCatchupBound is the ledger reason recorded on occurrences that
// came due while the service was down and were NOT fired, because the
// catch-up bound (D5 = 1) lets only the most recent missed instant fire.
const ReasonPastCatchupBound = "past_catchup_bound"

// maxCatchupLedgerRows bounds how many individual missed-ledger rows one
// catch-up burst writes: a long outage must not materialize hundreds of
// rows in a single tick. The enumeration itself is bounded too —
// RRule.recentOccurrencesIn walks at most maxCatchupLedgerRows+1 instants
// backward from the most recent missed one, O(log n + bound) index steps
// regardless of the outage's age. When more occurrences were missed, the
// older remainder is aggregated into ONE honest row anchored at the oldest
// dropped instant (distinct from every kept instant, so the ledger's
// UNIQUE (schedule_id, occurrence_at) guard stays meaningful); the most
// recent maxCatchupLedgerRows are recorded individually.
const maxCatchupLedgerRows = 64

// loadScheduleLocation resolves a schedule's wall-clock timezone. The empty
// string and the special name "Local" both mean the server's local zone;
// anything else must be a loadable IANA name ("America/New_York"). The
// scheduler and the tool/web surfaces share this resolution so a schedule
// can never be stored with a timezone the scheduler cannot interpret.
func loadScheduleLocation(tz string) (*time.Location, error) {
	if tz == "" || tz == "Local" {
		return time.Local, nil
	}
	return time.LoadLocation(tz)
}

// localZoneName resolves a stable IANA name for the server's local zone so a
// schedule defaulting to it persists a zone that survives host TZ changes,
// instead of the opaque literal "Local". Go builds time.Local from the TZ
// environment variable at startup: a loadable TZ names the zone exactly, an
// empty TZ means UTC. When neither applies (a system zone without TZ, e.g.
// a container with only /etc/localtime), fall back to "Local" — the zone is
// still interpreted correctly, just not named.
func localZoneName() string {
	tz, ok := os.LookupEnv("TZ")
	if !ok {
		return "Local"
	}
	if tz == "" {
		return "UTC"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return "Local"
	}
	return tz
}

// ErrNoFutureOccurrence reports that a recurrence's grid is exhausted:
// every occurrence is at or before "now" (a COUNT bound met, or an UNTIL
// already past). Callers that edit an existing schedule match it with
// errors.Is: a harmless field edit (message, timezone) must not be
// rejected just because the rule can never fire again.
var ErrNoFutureOccurrence = errors.New("produces no future occurrence")

// TimezoneName normalizes a user-supplied timezone string to the name the
// schedule persists: a loadable IANA name resolves to itself, while "" and
// "Local" resolve to the stable name localZoneName derives from the host.
// An unloadable name is an error.
func TimezoneName(timezone string) (string, error) {
	loc, err := loadScheduleLocation(timezone)
	if err != nil {
		return "", fmt.Errorf("invalid timezone %q: %w", timezone, err)
	}
	if loc != time.Local {
		return loc.String(), nil
	}
	return localZoneName(), nil
}

// InterpretRecurrence normalizes a recurrence input — a natural-language
// phrase ("every wed at 5") plus an optional bound phrase ("for 10 times"),
// or a raw "FREQ=..." RRULE subset — into its stored form: the RRULE-subset
// string, the timezone name to persist (a stable IANA name; see
// localZoneName), and the first fire instant strictly after now.
// CreateRecurringSchedule and the web edit path share this so an edited
// schedule always shows its re-interpreted first occurrence.
func InterpretRecurrence(recurrence, bound, timezone string, now time.Time) (ruleStr, tzName string, nextFire time.Time, err error) {
	if tzName, err = TimezoneName(timezone); err != nil {
		return "", "", time.Time{}, err
	}
	loc, err := loadScheduleLocation(timezone)
	if err != nil {
		return "", "", time.Time{}, err
	}
	ruleStr, err = buildRuleString(recurrence, bound, loc, now)
	if err != nil {
		return "", "", time.Time{}, err
	}
	rule, err := ParseRRule(ruleStr, loc)
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("invalid recurrence: %w", err)
	}
	nextFire, ok := rule.Next(now)
	if !ok {
		return "", "", time.Time{}, fmt.Errorf("recurrence %q %w", recurrence, ErrNoFutureOccurrence)
	}
	return ruleStr, tzName, nextFire, nil
}

// OnGrid reports whether at is one of the rule's occurrence instants (wall
// time expressed in the schedule's timezone). The web edit path uses it to
// decide what to do with a pending occurrence that is already due: on-grid
// means the next tick fires it (D5 catch-up), off-grid means the edit
// rescheduled it away and the ledger must record it honestly. An
// unparseable rule or timezone, or a zero instant, is never on grid.
func OnGrid(ruleStr, timezone string, at time.Time) bool {
	if at.IsZero() {
		return false
	}
	loc, err := loadScheduleLocation(timezone)
	if err != nil {
		return false
	}
	rule, err := ParseRRule(ruleStr, loc)
	if err != nil {
		return false
	}
	next, ok := rule.Next(at.Add(-time.Second))
	return ok && next.Equal(at)
}

// NextOccurrenceEcho returns the schedule's next n occurrence instants as
// RFC3339 UTC strings — the "interpreted next-occurrence echo" the design
// requires on the schedules listing. Best effort: nil when the schedule has
// no next fire instant or its rule/timezone cannot be parsed (the listing
// still shows the schedule itself).
func NextOccurrenceEcho(sch *store.Schedule, n int) []string {
	if sch == nil || sch.NextFireAt.IsZero() || n <= 0 {
		return nil
	}
	loc, err := loadScheduleLocation(sch.Timezone)
	if err != nil {
		return nil
	}
	rule, err := ParseRRule(sch.Recurrence, loc)
	if err != nil {
		return nil
	}
	// Echo from just before the stored grid point so an occurrence that is
	// due but not yet fired still appears first.
	out := rule.NextN(sch.NextFireAt.Add(-time.Second), n)
	strs := make([]string, 0, len(out))
	for _, t := range out {
		strs = append(strs, t.UTC().Format(time.RFC3339))
	}
	return strs
}

// FireTimeEcho renders an occurrence instant as RFC3339 IN THE SCHEDULE'S OWN
// IANA timezone — the wall-clock form a user verifies against when confirming
// a reminder or schedule ("fires at 17:00 in America/New_York"). When the
// timezone cannot be loaded there is NO honest local rendering to give: the
// return is "" and callers must OMIT the echo rather than pair it with the
// stored timezone name (a UTC rendering beside timezone:"Not/AZone" would
// contradict the named zone and mislead the reader). The stored UTC
// next_fire_at always remains in the payload as the unambiguous instant.
func FireTimeEcho(t time.Time, timezone string) string {
	if t.IsZero() {
		return ""
	}
	loc, err := loadScheduleLocation(timezone)
	if err != nil {
		return ""
	}
	return t.In(loc).Format(time.RFC3339)
}

// SetRecurrenceStore installs the schedule store. Without one, schedule
// processing is a no-op (the one-shot reminder behavior is unchanged) —
// this is what keeps existing deployments and tests untouched.
func (s *Scheduler) SetRecurrenceStore(rs ScheduleStore) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.schedules = rs
}

// processSchedules fires every due schedule's occurrence, then advances the
// schedule's grid. Called from processDue and ReschedulePending BEFORE the
// one-shot reminder pass so newly materialized reminders are delivered in
// the same tick.
func (s *Scheduler) processSchedules(ctx context.Context, now time.Time) {
	s.mu.Lock()
	rs := s.schedules
	s.mu.Unlock()
	if rs == nil {
		return
	}
	due, err := rs.GetDueSchedules(ctx, now)
	if err != nil {
		log.Printf("[reminder] event=schedule_due_load reminder_load_failed=true detail=%v", redactErr(err))
		return
	}
	for _, sch := range due {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		default:
		}
		s.fireSchedule(ctx, rs, sch, now)
	}
}

// fireSchedule handles one due schedule:
//
//  1. parse its RRULE in its wall-clock timezone (a bad zone or rule pauses
//     the schedule — an honest terminal-ish state the owner can undo, instead
//     of a per-tick error storm);
//  2. fire the most recent missed instant (catch-up bound D5 = 1), recording
//     older missed instants in the ledger with ReasonPastCatchupBound;
//  3. claim+materialize the occurrence's reminder atomically (the store's
//     UNIQUE guard makes a duplicate claim a no-op — ErrOccurrenceExists);
//  4. advance next_fire_at to the rule's next occurrence, or mark the
//     schedule completed when the rule is exhausted (COUNT/UNTIL).
//
// The materialized reminder is delivered by the regular one-shot pass; this
// function never sends anything itself.
func (s *Scheduler) fireSchedule(ctx context.Context, rs ScheduleStore, sch *store.Schedule, now time.Time) {
	loc, err := loadScheduleLocation(sch.Timezone)
	if err != nil {
		log.Printf("[reminder] event=schedule_paused schedule_id=%d reason=bad_timezone detail=%v", sch.ID, redactErr(err))
		s.pauseSchedule(ctx, rs, sch, now, "bad_timezone")
		return
	}
	rule, err := ParseRRule(sch.Recurrence, loc)
	if err != nil {
		log.Printf("[reminder] event=schedule_paused schedule_id=%d reason=bad_rule detail=%v", sch.ID, redactErr(err))
		s.pauseSchedule(ctx, rs, sch, now, "bad_rule")
		return
	}

	// The instant to fire: the most recent grid point at or before now.
	// next_fire_at is itself on-grid, so this is >= next_fire_at; when the
	// service was down they differ by exactly the missed occurrences.
	fireAt, ok := rule.LatestAtOrBefore(now)
	if !ok {
		// Defensive: the stored grid point is used as-is.
		fireAt = sch.NextFireAt
	}

	// Bounded catch-up (D5): enumerate at most maxCatchupLedgerRows+1
	// missed instants BACKWARD from fireAt — O(log n + bound) index steps
	// regardless of how old next_fire_at is, so a schedule resumed after a
	// long outage cannot stall the tick thread. The older remainder
	// collapses into ONE aggregate row anchored at the oldest dropped
	// instant (sch.NextFireAt); the most recent maxCatchupLedgerRows are
	// recorded individually.
	missed := rule.recentOccurrencesIn(sch.NextFireAt, fireAt, maxCatchupLedgerRows+1)
	if len(missed) > 0 {
		if len(missed) > maxCatchupLedgerRows {
			agg := []time.Time{sch.NextFireAt}
			if rerr := rs.RecordMissedOccurrences(ctx, sch.ID, agg, store.OccurrenceStateMissed, ReasonPastCatchupBound, now); rerr != nil {
				log.Printf("[reminder] event=schedule_missed_aggregate schedule_id=%d recorded=false detail=%v", sch.ID, redactErr(rerr))
			} else {
				// The bounded enumeration cannot know how many instants the
				// aggregate row stands in for — log the anchor, never a count.
				log.Printf("[reminder] event=schedule_catchup_aggregated schedule_id=%d oldest=%s detail=older remainder aggregated into one row",
					sch.ID, sch.NextFireAt.UTC().Format(time.RFC3339))
			}
			missed = missed[len(missed)-maxCatchupLedgerRows:]
		}
		if rerr := rs.RecordMissedOccurrences(ctx, sch.ID, missed, store.OccurrenceStateMissed, ReasonPastCatchupBound, now); rerr != nil {
			// Recording the missed ledger rows failed; still fire the most
			// recent one (the user-facing obligation) — the ledger gap is
			// logged, never silently claimed as recorded.
			log.Printf("[reminder] event=schedule_missed_record schedule_id=%d recorded=false detail=%v", sch.ID, redactErr(rerr))
		} else {
			log.Printf("[reminder] event=schedule_catchup schedule_id=%d fired=%s missed=%d reason=%s",
				sch.ID, fireAt.UTC().Format(time.RFC3339), len(missed), ReasonPastCatchupBound)
		}
	}

	// Setter provenance: the occurrence-materialized reminder records the
	// schedule's gateway identity as its setter — for a self-scheduled
	// reminder that is the owner's own account (created_by still names the
	// human creator) — mirroring the one-shot path so the audit trail never
	// loses who made the occurrence due.
	rem := &store.Reminder{
		Message:          sch.Message,
		SetterGateway:    sch.Gateway,
		SetterExternalID: sch.ExternalID,
	}
	if cerr := rs.ClaimAndFireOccurrence(ctx, sch, fireAt, rem, now); cerr != nil {
		if !errors.Is(cerr, store.ErrOccurrenceExists) {
			log.Printf("[reminder] event=schedule_fire_failed schedule_id=%d detail=%v", sch.ID, redactErr(cerr))
			return
		}
		// Already fired (restart re-encountered this instant, or a clock
		// jump). The UNIQUE guard is doing its job: do NOT re-materialize;
		// fall through to advance the grid so the schedule stops re-appearing.
		log.Printf("[reminder] event=schedule_occurrence_exists schedule_id=%d occurrence=%s", sch.ID, fireAt.UTC().Format(time.RFC3339))
	} else {
		log.Printf("[reminder] event=schedule_fired schedule_id=%d occurrence=%s reminder_id=%d",
			sch.ID, fireAt.UTC().Format(time.RFC3339), rem.ID)
	}

	// Advance the grid: next occurrence, or completed when the rule is
	// exhausted (COUNT reached / UNTIL passed).
	next, hasNext := rule.Next(fireAt)
	status := store.ScheduleStatusActive
	if !hasNext {
		status = store.ScheduleStatusCompleted
		next = fireAt
	}
	if aerr := rs.SetScheduleNextFire(ctx, sch.ID, next, status, now); aerr != nil {
		// Grid could not be advanced: the next tick re-encounters the same
		// (already claimed) instant, gets ErrOccurrenceExists, and retries
		// the advance. The UNIQUE guard bounds this to no double-fire.
		log.Printf("[reminder] event=schedule_advance_failed schedule_id=%d detail=%v", sch.ID, redactErr(aerr))
	}
}

// pauseSchedule records why a schedule was paused and best-effort persists
// the paused state (a failure here only means the next tick retries).
func (s *Scheduler) pauseSchedule(ctx context.Context, rs ScheduleStore, sch *store.Schedule, now time.Time, reason string) {
	if perr := rs.SetScheduleStatus(ctx, sch.ID, store.ScheduleStatusPaused, now); perr != nil {
		log.Printf("[reminder] event=schedule_pause_failed schedule_id=%d reason=%s detail=%v", sch.ID, reason, redactErr(perr))
	}
}
