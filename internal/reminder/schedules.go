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
	"log"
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
	loc, err := time.LoadLocation(sch.Timezone)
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

	if missed := elapsedOccurrences(rule, sch.NextFireAt, fireAt); len(missed) > 0 {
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

	rem := &store.Reminder{Message: sch.Message}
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

// elapsedOccurrences enumerates the on-grid instants in [since, upTo) —
// occurrences that came due while the service was down. The most recent one
// (upTo itself) fires per the catch-up bound; everything older is returned
// for the missed ledger. since is assumed to be on-grid (it is a stored
// next_fire_at produced by this same rule).
func elapsedOccurrences(rule *RRule, since, upTo time.Time) []time.Time {
	var out []time.Time
	cur := since
	for cur.Before(upTo) {
		out = append(out, cur)
		next, ok := rule.Next(cur)
		if !ok || !next.Before(upTo) {
			break
		}
		cur = next
	}
	return out
}
