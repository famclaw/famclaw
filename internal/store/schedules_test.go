package store

// Table-driven tests for the recurring-schedule store layer
// (internal/store/schedules.go): schedule CRUD/status transitions, the
// no-double-fire claim transaction, truthful missed/skipped ledger rows,
// and the scheduled-vs-fired-vs-missed ledger with JOINed delivery truth.

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parsing %q: %v", s, err)
	}
	return ts
}

func testSchedule(nextFire time.Time) *Schedule {
	return &Schedule{
		OwnerUser:  "alice",
		Timezone:   "America/Denver",
		Recurrence: "FREQ=WEEKLY;BYDAY=WE;DTSTART=20261216T170000",
		Message:    "water the plants",
		Gateway:    "telegram",
		ExternalID: "123",
		NextFireAt: nextFire,
		CreatedBy:  "alice",
	}
}

func TestScheduleCreateGetRoundTrip(t *testing.T) {
	now := mustTime(t, "2026-12-11T12:00:00Z")
	next := mustTime(t, "2026-12-16T17:00:00Z")
	s := testSchedule(next)

	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()

	if err := db.CreateSchedule(ctx, s, now); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	if s.ID == 0 {
		t.Fatal("CreateSchedule did not populate ID")
	}
	if !s.CreatedAt.Equal(now) {
		t.Errorf("CreatedAt = %v, want %v", s.CreatedAt, now)
	}

	got, err := db.GetSchedule(ctx, s.ID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if got.OwnerUser != "alice" || got.Timezone != "America/Denver" || got.Message != "water the plants" ||
		got.Gateway != "telegram" || got.ExternalID != "123" || got.Status != ScheduleStatusActive ||
		got.CreatedBy != "alice" || !got.NextFireAt.Equal(next) {
		t.Errorf("round-trip mismatch: %+v", got)
	}
}

func TestScheduleGetMissing(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	if _, err := db.GetSchedule(context.Background(), 9999); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("GetSchedule(missing) err = %v, want ErrNoRows", err)
	}
}

func TestSetScheduleStatusTransitions(t *testing.T) {
	tests := []struct {
		name    string
		from    string
		to      string
		wantOK  bool
		wantErr string
	}{
		{name: "active to paused", from: ScheduleStatusActive, to: ScheduleStatusPaused, wantOK: true},
		{name: "paused to active", from: ScheduleStatusPaused, to: ScheduleStatusActive, wantOK: true},
		{name: "active to cancelled", from: ScheduleStatusActive, to: ScheduleStatusCancelled, wantOK: true},
		{name: "active to completed", from: ScheduleStatusActive, to: ScheduleStatusCompleted, wantOK: true},
		{name: "unknown status rejected", from: ScheduleStatusActive, to: "bogus", wantOK: false, wantErr: "unknown status"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, cleanup := newTestDB(t)
			defer cleanup()
			ctx := context.Background()
			now := time.Now().UTC().Truncate(time.Second)
			s := testSchedule(now.Add(time.Hour))
			if err := db.CreateSchedule(ctx, s, now); err != nil {
				t.Fatalf("CreateSchedule: %v", err)
			}
			if tt.from != ScheduleStatusActive {
				if err := db.SetScheduleStatus(ctx, s.ID, tt.from, now); err != nil {
					t.Fatalf("seed status %s: %v", tt.from, err)
				}
			}
			err := db.SetScheduleStatus(ctx, s.ID, tt.to, now.Add(time.Minute))
			if !tt.wantOK {
				if err == nil {
					t.Fatalf("SetScheduleStatus(%q) = nil, want error", tt.to)
				}
				return
			}
			if err != nil {
				t.Fatalf("SetScheduleStatus(%q): %v", tt.to, err)
			}
			got, err := db.GetSchedule(ctx, s.ID)
			if err != nil {
				t.Fatalf("GetSchedule: %v", err)
			}
			if got.Status != tt.to {
				t.Errorf("status = %q, want %q", got.Status, tt.to)
			}
		})
	}
}

func TestSetScheduleNextFire(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	s := testSchedule(now.Add(time.Hour))
	if err := db.CreateSchedule(ctx, s, now); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	next := now.Add(48 * time.Hour)
	if err := db.SetScheduleNextFire(ctx, s.ID, next, "", now.Add(time.Minute)); err != nil {
		t.Fatalf("SetScheduleNextFire: %v", err)
	}
	got, _ := db.GetSchedule(ctx, s.ID)
	if !got.NextFireAt.Equal(next) {
		t.Errorf("next_fire_at = %v, want %v", got.NextFireAt, next)
	}
	if got.Status != ScheduleStatusActive {
		t.Errorf("status = %q, want unchanged active", got.Status)
	}

	// Advance + terminalize in one statement (COUNT-exhausted rule).
	done := now.Add(96 * time.Hour)
	if err := db.SetScheduleNextFire(ctx, s.ID, done, ScheduleStatusCompleted, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("SetScheduleNextFire(completed): %v", err)
	}
	got, _ = db.GetSchedule(ctx, s.ID)
	if got.Status != ScheduleStatusCompleted || !got.NextFireAt.Equal(done) {
		t.Errorf("after complete: status=%q next=%v", got.Status, got.NextFireAt)
	}

	if err := db.SetScheduleNextFire(ctx, s.ID, done, "bogus", now); err == nil {
		t.Fatal("SetScheduleNextFire(bogus status) = nil, want error")
	}
}

func TestListSchedulesFilters(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	a := testSchedule(now.Add(time.Hour)) // alice, active
	if err := db.CreateSchedule(ctx, a, now); err != nil {
		t.Fatalf("CreateSchedule a: %v", err)
	}
	b := testSchedule(now.Add(2 * time.Hour))
	b.OwnerUser = "max"
	if err := db.CreateSchedule(ctx, b, now); err != nil {
		t.Fatalf("CreateSchedule b: %v", err)
	}
	c := testSchedule(now.Add(3 * time.Hour))
	c.Message = "paused one"
	if err := db.CreateSchedule(ctx, c, now); err != nil {
		t.Fatalf("CreateSchedule c: %v", err)
	}
	if err := db.SetScheduleStatus(ctx, c.ID, ScheduleStatusPaused, now); err != nil {
		t.Fatalf("pause c: %v", err)
	}

	tests := []struct {
		name     string
		owner    string
		statuses []string
		wantIDs  []int64
	}{
		{name: "all", owner: "", statuses: nil, wantIDs: []int64{a.ID, b.ID, c.ID}},
		{name: "owner filter", owner: "max", statuses: nil, wantIDs: []int64{b.ID}},
		{name: "status filter", owner: "", statuses: []string{ScheduleStatusPaused}, wantIDs: []int64{c.ID}},
		{name: "owner+status", owner: "alice", statuses: []string{ScheduleStatusActive}, wantIDs: []int64{a.ID}},
		{name: "no match", owner: "nobody", statuses: nil, wantIDs: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := db.ListSchedules(ctx, tt.owner, tt.statuses)
			if err != nil {
				t.Fatalf("ListSchedules: %v", err)
			}
			if len(got) != len(tt.wantIDs) {
				t.Fatalf("got %d schedules, want %d", len(got), len(tt.wantIDs))
			}
			for i, id := range tt.wantIDs {
				if got[i].ID != id {
					t.Errorf("row %d: id = %d, want %d", i, got[i].ID, id)
				}
			}
		})
	}
}

func TestGetDueSchedules(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)

	past := testSchedule(now.Add(-time.Hour))
	if err := db.CreateSchedule(ctx, past, now); err != nil {
		t.Fatalf("CreateSchedule past: %v", err)
	}
	future := testSchedule(now.Add(time.Hour))
	if err := db.CreateSchedule(ctx, future, now); err != nil {
		t.Fatalf("CreateSchedule future: %v", err)
	}
	paused := testSchedule(now.Add(-2 * time.Hour))
	if err := db.CreateSchedule(ctx, paused, now); err != nil {
		t.Fatalf("CreateSchedule paused: %v", err)
	}
	if err := db.SetScheduleStatus(ctx, paused.ID, ScheduleStatusPaused, now); err != nil {
		t.Fatalf("pause: %v", err)
	}

	got, err := db.GetDueSchedules(ctx, now)
	if err != nil {
		t.Fatalf("GetDueSchedules: %v", err)
	}
	if len(got) != 1 || got[0].ID != past.ID {
		t.Fatalf("due schedules = %+v, want only past.ID=%d", got, past.ID)
	}
}

func TestClaimAndFireOccurrence(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	s := testSchedule(now.Add(-time.Minute))
	if err := db.CreateSchedule(ctx, s, now); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	occAt := now.Add(-time.Minute)

	r := &Reminder{Message: "water the plants", SetterGateway: "telegram", SetterExternalID: "alice"}
	if err := db.ClaimAndFireOccurrence(ctx, s, occAt, r, now); err != nil {
		t.Fatalf("ClaimAndFireOccurrence: %v", err)
	}
	if r.ID == 0 {
		t.Fatal("ClaimAndFireOccurrence did not populate reminder ID")
	}
	// The materialized reminder must carry the schedule's delivery target
	// AND the setter provenance it was created with (who made the
	// occurrence due — never silently empty).
	var userName, gateway, dueStr, state, setterGateway, setterExternalID string
	if err := db.sql.QueryRowContext(ctx,
		`SELECT user_name, gateway, due_at, delivery_state, setter_gateway, setter_external_id FROM reminders WHERE id = ?`, r.ID).
		Scan(&userName, &gateway, &dueStr, &state, &setterGateway, &setterExternalID); err != nil {
		t.Fatalf("re-read materialized reminder: %v", err)
	}
	dueAt, _ := time.Parse(time.RFC3339, dueStr)
	if state != ReminderStatePending || userName != "alice" || gateway != "telegram" || !dueAt.Equal(occAt) {
		t.Errorf("materialized reminder: user=%q gw=%q due=%v state=%q", userName, gateway, dueAt, state)
	}
	if setterGateway != "telegram" || setterExternalID != "alice" {
		t.Errorf("setter provenance = (%q, %q), want (telegram, alice)", setterGateway, setterExternalID)
	}

	ledger, err := db.OccurrenceLedger(ctx, s.ID)
	if err != nil {
		t.Fatalf("OccurrenceLedger: %v", err)
	}
	if ledger.Counts[OccurrenceStateFired] != 1 {
		t.Fatalf("fired count = %d, want 1", ledger.Counts[OccurrenceStateFired])
	}
	if len(ledger.Rows) != 1 || ledger.Rows[0].Occurrence.ReminderID != r.ID ||
		ledger.Rows[0].Occurrence.FiredAt == nil {
		t.Fatalf("ledger rows = %+v", ledger.Rows)
	}

	// No-double-fire: the same instant cannot be claimed twice (backward
	// clock jump / restart re-encountering an old instant).
	r2 := &Reminder{Message: "water the plants"}
	if err := db.ClaimAndFireOccurrence(ctx, s, occAt, r2, now.Add(time.Second)); !errors.Is(err, ErrOccurrenceExists) {
		t.Fatalf("second claim err = %v, want ErrOccurrenceExists", err)
	}
	var count int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM reminders`).Scan(&count); err != nil {
		t.Fatalf("counting reminders: %v", err)
	}
	if count != 1 {
		t.Errorf("reminders = %d after double claim, want 1", count)
	}
}

func TestRecordMissedOccurrences(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	s := testSchedule(now.Add(-72 * time.Hour))
	if err := db.CreateSchedule(ctx, s, now); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	old := now.Add(-72 * time.Hour)
	recent := now.Add(-time.Hour)
	if err := db.RecordMissedOccurrences(ctx, s.ID, []time.Time{old}, OccurrenceStateMissed, "past_catchup_bound", now); err != nil {
		t.Fatalf("RecordMissedOccurrences: %v", err)
	}
	if err := db.RecordMissedOccurrences(ctx, s.ID, []time.Time{old}, OccurrenceStateMissed, "past_catchup_bound", now); err != nil {
		t.Fatalf("re-record (idempotent): %v", err)
	}

	ledger, err := db.OccurrenceLedger(ctx, s.ID)
	if err != nil {
		t.Fatalf("OccurrenceLedger: %v", err)
	}
	if ledger.Counts[OccurrenceStateMissed] != 1 {
		t.Fatalf("missed count = %d, want 1 (OR IGNORE must not duplicate)", ledger.Counts[OccurrenceStateMissed])
	}
	if ledger.Rows[0].Occurrence.SkipReason != "past_catchup_bound" {
		t.Errorf("skip_reason = %q", ledger.Rows[0].Occurrence.SkipReason)
	}
	if ledger.Rows[0].Occurrence.FiredAt != nil {
		t.Error("missed occurrence must not have fired_at")
	}

	// A fired occurrence is never overwritten by a later missed record.
	r := &Reminder{Message: "m"}
	if err := db.ClaimAndFireOccurrence(ctx, s, recent, r, now); err != nil {
		t.Fatalf("ClaimAndFireOccurrence: %v", err)
	}
	if err := db.RecordMissedOccurrences(ctx, s.ID, []time.Time{recent}, OccurrenceStateMissed, "late", now); err != nil {
		t.Fatalf("RecordMissedOccurrences over fired: %v", err)
	}
	ledger, _ = db.OccurrenceLedger(ctx, s.ID)
	if ledger.Counts[OccurrenceStateFired] != 1 || ledger.Counts[OccurrenceStateMissed] != 1 {
		t.Errorf("counts = %v, want fired=1 missed=1", ledger.Counts)
	}

	if err := db.RecordMissedOccurrences(ctx, s.ID, nil, "bogus", "x", now); err == nil {
		t.Error("RecordMissedOccurrences(bogus state) = nil, want error")
	}
}

// TestApplySchedulePatchCancelResumeRoundTrip pins the atomic PATCH
// contract: cancelling writes the status flip and the cancelled ledger row
// in one transaction (the row stands while the cancellation does), and
// resuming clears the row in the same transaction as the status flip so the
// occurrence can be claimed again instead of vanishing against the
// no-double-fire guard.
func TestApplySchedulePatchCancelResumeRoundTrip(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	s := testSchedule(now.Add(time.Hour))
	if err := db.CreateSchedule(ctx, s, now); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	occAt := now.Add(time.Hour)

	cancelled := ScheduleStatusCancelled
	patch := SchedulePatch{
		Status:    &cancelled,
		LedgerRow: &OccurrenceRow{At: occAt, State: OccurrenceStateCancelled, Reason: "cancelled_by_owner"},
	}
	if err := db.ApplySchedulePatch(ctx, s.ID, patch, now); err != nil {
		t.Fatalf("cancel patch: %v", err)
	}
	got, err := db.GetSchedule(ctx, s.ID)
	if err != nil || got.Status != ScheduleStatusCancelled {
		t.Fatalf("status after cancel = %+v (err %v), want cancelled", got, err)
	}
	ledger, err := db.OccurrenceLedger(ctx, s.ID)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if ledger.Counts[OccurrenceStateCancelled] != 1 || ledger.Rows[0].Occurrence.SkipReason != "cancelled_by_owner" {
		t.Fatalf("ledger after cancel = counts %v rows %+v", ledger.Counts, ledger.Rows)
	}
	// The cancelled row stands while the cancellation does: claiming the
	// pending instant hits the no-double-fire guard.
	r := &Reminder{Message: "water the plants"}
	if err := db.ClaimAndFireOccurrence(ctx, got, occAt, r, now); !errors.Is(err, ErrOccurrenceExists) {
		t.Fatalf("claim against cancelled occurrence err = %v, want ErrOccurrenceExists", err)
	}

	// Resume clears the cancelled row in the same transaction as the status
	// flip; the occurrence becomes claimable again.
	active := ScheduleStatusActive
	resume := SchedulePatch{Status: &active, Resume: true}
	if err := db.ApplySchedulePatch(ctx, s.ID, resume, now); err != nil {
		t.Fatalf("resume patch: %v", err)
	}
	if err := db.ApplySchedulePatch(ctx, s.ID, resume, now); err != nil {
		t.Fatalf("resume patch (no cancelled rows to clear): %v", err)
	}
	if err := db.ClaimAndFireOccurrence(ctx, got, occAt, r, now); err != nil {
		t.Fatalf("claim after resume: %v", err)
	}
	ledger, err = db.OccurrenceLedger(ctx, s.ID)
	if err != nil {
		t.Fatalf("ledger after claim: %v", err)
	}
	if ledger.Counts[OccurrenceStateCancelled] != 0 || ledger.Counts[OccurrenceStateFired] != 1 {
		t.Fatalf("counts = %v, want cancelled=0 fired=1", ledger.Counts)
	}
}

// TestApplySchedulePatchValidation pins the pre-write validation: a rejected
// patch writes NOTHING — no half-applied status flip, no orphan ledger row.
func TestApplySchedulePatchValidation(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	s := testSchedule(now.Add(time.Hour))
	if err := db.CreateSchedule(ctx, s, now); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	bogus := "bogus"
	tests := []struct {
		name  string
		patch SchedulePatch
	}{
		{"unknown status", SchedulePatch{Status: &bogus}},
		{"cancelled ledger row without cancelled status", SchedulePatch{LedgerRow: &OccurrenceRow{At: s.NextFireAt, State: OccurrenceStateCancelled, Reason: "r"}}},
		{"ledger row with non-terminal state", SchedulePatch{LedgerRow: &OccurrenceRow{At: s.NextFireAt, State: OccurrenceStateFired, Reason: "r"}}},
		{"resume without active status", SchedulePatch{Resume: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := db.ApplySchedulePatch(ctx, s.ID, tt.patch, now); err == nil {
				t.Fatalf("ApplySchedulePatch(%+v) = nil, want validation error", tt.patch)
			}
		})
	}
	// Nothing was written: the schedule is untouched and the ledger is empty.
	got, err := db.GetSchedule(ctx, s.ID)
	if err != nil || got.Status != ScheduleStatusActive {
		t.Fatalf("schedule changed despite rejected patches: %+v (err %v)", got, err)
	}
	ledger, err := db.OccurrenceLedger(ctx, s.ID)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if len(ledger.Rows) != 0 {
		t.Fatalf("ledger rows = %+v, want none", ledger.Rows)
	}
}

// TestApplySchedulePatchCancelledContextWritesNothing pins the atomicity
// guarantee: when the transaction cannot run, none of the patch's writes
// land — a client retry re-applies the whole patch, never half of it.
func TestApplySchedulePatchCancelledContextWritesNothing(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	now := time.Now().UTC().Truncate(time.Second)
	s := testSchedule(now.Add(time.Hour))
	if err := db.CreateSchedule(context.Background(), s, now); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelled := ScheduleStatusCancelled
	patch := SchedulePatch{
		Status:    &cancelled,
		LedgerRow: &OccurrenceRow{At: s.NextFireAt, State: OccurrenceStateCancelled, Reason: "cancelled_by_owner"},
	}
	if err := db.ApplySchedulePatch(ctx, s.ID, patch, now); err == nil {
		t.Fatal("ApplySchedulePatch with cancelled context = nil, want error")
	}
	got, _ := db.GetSchedule(context.Background(), s.ID)
	if got.Status != ScheduleStatusActive {
		t.Fatalf("status half-applied: %q, want active", got.Status)
	}
	ledger, _ := db.OccurrenceLedger(context.Background(), s.ID)
	if len(ledger.Rows) != 0 {
		t.Fatalf("ledger half-applied: %+v, want no rows", ledger.Rows)
	}
}

// TestApplySchedulePatchDefinitionAndMissedLedger pin the edit-reschedule
// contract: the re-interpreted definition and the honest missed ledger row
// for the due instant it reschedules away commit together or not at all.
func TestApplySchedulePatchDefinitionAndMissedLedger(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	s := testSchedule(now.Add(-time.Hour))
	if err := db.CreateSchedule(ctx, s, now); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	dueAt := now.Add(-time.Hour)
	next := now.Add(48 * time.Hour)
	patch := SchedulePatch{
		LedgerRow:  &OccurrenceRow{At: dueAt, State: OccurrenceStateMissed, Reason: "rescheduled_by_edit"},
		Definition: &ScheduleDefinition{Message: "vitamins", Timezone: "America/New_York", Recurrence: "DTSTART=20261215T090000;FREQ=MONTHLY;BYMONTHDAY=1", NextFireAt: next},
	}
	if err := db.ApplySchedulePatch(ctx, s.ID, patch, now); err != nil {
		t.Fatalf("definition patch: %v", err)
	}
	got, err := db.GetSchedule(ctx, s.ID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if got.Message != "vitamins" || got.Timezone != "America/New_York" || got.Recurrence != patch.Definition.Recurrence || !got.NextFireAt.Equal(next) {
		t.Fatalf("definition not applied: %+v", got)
	}
	if got.Status != ScheduleStatusActive {
		t.Errorf("status = %q, want unchanged active", got.Status)
	}
	ledger, err := db.OccurrenceLedger(ctx, s.ID)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if ledger.Counts[OccurrenceStateMissed] != 1 || len(ledger.Rows) != 1 ||
		!ledger.Rows[0].Occurrence.OccurrenceAt.Equal(dueAt) || ledger.Rows[0].Occurrence.SkipReason != "rescheduled_by_edit" {
		t.Fatalf("missed row = counts %v rows %+v, want one missed/rescheduled_by_edit at %v", ledger.Counts, ledger.Rows, dueAt)
	}
}

func TestRecordMissedOccurrencesBatchInOneTransaction(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	s := testSchedule(now.Add(-400 * time.Hour))
	if err := db.CreateSchedule(ctx, s, now); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	instants := make([]time.Time, 400)
	for i := range instants {
		instants[i] = now.Add(time.Duration(-400+i) * time.Hour)
	}
	if err := db.RecordMissedOccurrences(ctx, s.ID, instants, OccurrenceStateMissed, "past_catchup_bound", now); err != nil {
		t.Fatalf("batch RecordMissedOccurrences: %v", err)
	}
	ledger, err := db.OccurrenceLedger(ctx, s.ID)
	if err != nil {
		t.Fatalf("OccurrenceLedger: %v", err)
	}
	if ledger.Counts[OccurrenceStateMissed] != 400 || len(ledger.Rows) != 400 {
		t.Fatalf("missed count = %d, rows = %d, want 400/400", ledger.Counts[OccurrenceStateMissed], len(ledger.Rows))
	}
	// Re-running the batch must not duplicate rows (INSERT OR IGNORE in tx).
	if err := db.RecordMissedOccurrences(ctx, s.ID, instants, OccurrenceStateMissed, "past_catchup_bound", now); err != nil {
		t.Fatalf("re-record batch: %v", err)
	}
	ledger, _ = db.OccurrenceLedger(ctx, s.ID)
	if ledger.Counts[OccurrenceStateMissed] != 400 {
		t.Fatalf("missed count after re-record = %d, want 400", ledger.Counts[OccurrenceStateMissed])
	}
}

func TestOccurrenceLedgerDeliveryTruth(t *testing.T) {
	db, cleanup := newTestDB(t)
	defer cleanup()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	s := testSchedule(now.Add(time.Hour))
	if err := db.CreateSchedule(ctx, s, now); err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	deliver := &Reminder{Message: "a"}
	if err := db.ClaimAndFireOccurrence(ctx, s, now.Add(-time.Hour), deliver, now); err != nil {
		t.Fatalf("fire a: %v", err)
	}
	if err := db.MarkReminderDispatched(ctx, deliver.ID, now); err != nil {
		t.Fatalf("MarkReminderDispatched: %v", err)
	}
	lost := &Reminder{Message: "b"}
	if err := db.ClaimAndFireOccurrence(ctx, s, now.Add(-2*time.Hour), lost, now); err != nil {
		t.Fatalf("fire b: %v", err)
	}
	if err := db.MarkUndelivered(ctx, lost.ID, now, "dead channel"); err != nil {
		t.Fatalf("MarkUndelivered: %v", err)
	}

	ledger, err := db.OccurrenceLedger(ctx, s.ID)
	if err != nil {
		t.Fatalf("OccurrenceLedger: %v", err)
	}
	if ledger.DeliveredCount != 1 || ledger.UndeliveredCount != 1 {
		t.Errorf("delivered=%d undelivered=%d, want 1/1", ledger.DeliveredCount, ledger.UndeliveredCount)
	}
	if ledger.NextScheduled == nil || !ledger.NextScheduled.Equal(s.NextFireAt) {
		t.Errorf("NextScheduled = %v, want %v", ledger.NextScheduled, s.NextFireAt)
	}
	byReminder := map[int64]OccurrenceLedgerRow{}
	for _, row := range ledger.Rows {
		byReminder[row.Occurrence.ReminderID] = row
	}
	if row := byReminder[deliver.ID]; row.DeliveryState != ReminderStateDelivered {
		t.Errorf("delivered row state = %q", row.DeliveryState)
	}
	if row := byReminder[lost.ID]; row.DeliveryState != ReminderStateUndelivered || row.UndeliveredReason != "dead channel" {
		t.Errorf("undelivered row = %+v", row)
	}

	// Terminal schedule: no next-scheduled claim in the ledger.
	if err := db.SetScheduleStatus(ctx, s.ID, ScheduleStatusCancelled, now); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	ledger, _ = db.OccurrenceLedger(ctx, s.ID)
	if ledger.NextScheduled != nil {
		t.Errorf("NextScheduled = %v for cancelled schedule, want nil", ledger.NextScheduled)
	}
}
