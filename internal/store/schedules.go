package store

// Recurring schedules and their occurrence ledger (Phase 5).
//
// A schedule is a recurrence definition (RRule subset + wall-clock timezone)
// plus the precomputed next_fire_at in UTC. An occurrence row is the
// truthful ledger entry for one scheduled instant: pending → fired (with its
// materialized reminder), or missed / skipped with a reason, or cancelled.
//
// Two invariants, both enforced here in SQL:
//   - No double-fire: UNIQUE(schedule_id, occurrence_at) plus
//     ON CONFLICT DO NOTHING in ClaimAndFireOccurrence — a backward clock
//     jump or a restart re-encountering an old instant can never
//     materialize the same occurrence twice.
//   - No false delivery: occurrence.state never claims "delivered".
//     Delivery truth lives in reminders.delivery_state and is JOINed in
//     the ledger; "fired" means the reminder was materialized, nothing more.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Schedule lifecycle states (schedules.status).
const (
	// ScheduleStatusActive: the scheduler considers next_fire_at for firing.
	ScheduleStatusActive = "active"
	// ScheduleStatusPaused: next_fire_at is held; the scheduler ignores it.
	ScheduleStatusPaused = "paused"
	// ScheduleStatusCancelled: terminal — no further occurrences.
	ScheduleStatusCancelled = "cancelled"
	// ScheduleStatusCompleted: terminal — the rule is exhausted (COUNT
	// reached or UNTIL passed); kept for ledger honesty, not deleted.
	ScheduleStatusCompleted = "completed"
)

// Occurrence ledger states (occurrences.state). 'fired' is a claim of
// materialization only — see the package note about delivery truth.
const (
	OccurrenceStatePending   = "pending"
	OccurrenceStateFired     = "fired"
	OccurrenceStateMissed    = "missed"
	OccurrenceStateSkipped   = "skipped"
	OccurrenceStateCancelled = "cancelled"
)

// ErrOccurrenceExists is returned by ClaimAndFireOccurrence when the
// occurrence row already exists — the no-double-fire guard fired. Callers
// treat this as "already handled, skip", not as an error to retry.
var ErrOccurrenceExists = errors.New("occurrence already exists")

// Schedule is a recurring family reminder: recurrence rule, wall-clock
// timezone, delivery target, and the precomputed next fire instant (UTC).
type Schedule struct {
	ID         int64     `json:"id"`
	OwnerUser  string    `json:"owner_user"`
	Timezone   string    `json:"timezone"`
	Recurrence string    `json:"recurrence"`
	Message    string    `json:"message"`
	Gateway    string    `json:"gateway,omitempty"`
	ExternalID string    `json:"external_id,omitempty"`
	GroupID    string    `json:"group_id,omitempty"`
	IsGroup    bool      `json:"is_group,omitempty"`
	NextFireAt time.Time `json:"next_fire_at"`
	Status     string    `json:"status"`
	CreatedBy  string    `json:"created_by"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// Occurrence is one ledger entry for one scheduled instant of a schedule.
type Occurrence struct {
	ID           int64      `json:"id"`
	ScheduleID   int64      `json:"schedule_id"`
	OccurrenceAt time.Time  `json:"occurrence_at"`
	State        string     `json:"state"`
	FiredAt      *time.Time `json:"fired_at,omitempty"`
	ReminderID   int64      `json:"reminder_id,omitempty"`
	SkipReason   string     `json:"skip_reason,omitempty"`
}

// OccurrenceLedgerRow pairs an occurrence with the delivery truth JOINed
// from its materialized reminder ("" when the occurrence never fired).
type OccurrenceLedgerRow struct {
	Occurrence        Occurrence `json:"occurrence"`
	DeliveryState     string     `json:"delivery_state,omitempty"`
	UndeliveredReason string     `json:"undelivered_reason,omitempty"`
}

// OccurrenceLedger is the scheduled-vs-fired-vs-missed summary for one
// schedule: the honest record the design requires ("never fabricated").
type OccurrenceLedger struct {
	Schedule         *Schedule             `json:"schedule"`
	Rows             []OccurrenceLedgerRow `json:"rows"`
	Counts           map[string]int        `json:"counts"`
	NextScheduled    *time.Time            `json:"next_scheduled,omitempty"`
	DeliveredCount   int                   `json:"delivered_count"`
	UndeliveredCount int                   `json:"undelivered_count"`
}

// validScheduleStatus reports whether s is one of the lifecycle states.
func validScheduleStatus(s string) bool {
	switch s {
	case ScheduleStatusActive, ScheduleStatusPaused, ScheduleStatusCancelled, ScheduleStatusCompleted:
		return true
	}
	return false
}

// CreateSchedule inserts a new schedule. On success s.ID is populated and
// s.CreatedAt/s.UpdatedAt reflect now.
func (d *DB) CreateSchedule(ctx context.Context, s *Schedule, now time.Time) error {
	ts := now.UTC().Format(time.RFC3339)
	res, err := d.sql.ExecContext(ctx, `
		INSERT INTO schedules (owner_user, timezone, recurrence, message, gateway, external_id,
			group_id, is_group, next_fire_at, status, created_by, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.OwnerUser, s.Timezone, s.Recurrence, s.Message, s.Gateway, s.ExternalID,
		s.GroupID, boolToInt(s.IsGroup), s.NextFireAt.UTC().Format(time.RFC3339),
		s.ScheduleStatus(), s.CreatedBy, ts, ts)
	if err != nil {
		return fmt.Errorf("creating schedule: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return fmt.Errorf("creating schedule: %w", err)
	}
	s.ID = id
	s.Status = s.ScheduleStatus()
	s.CreatedAt, _ = time.Parse(time.RFC3339, ts)
	s.UpdatedAt = s.CreatedAt
	return nil
}

// ScheduleStatus normalizes the status for persistence: an empty string
// means the default ('active').
func (s *Schedule) ScheduleStatus() string {
	if s.Status == "" {
		return ScheduleStatusActive
	}
	return s.Status
}

const schedulesSelectColumns = `id, owner_user, timezone, recurrence, message, gateway, external_id,
	group_id, is_group, next_fire_at, status, created_by, created_at, updated_at`

// scanSchedules drains a schedules query result into []*Schedule.
func scanSchedules(rows *sql.Rows) ([]*Schedule, error) {
	defer rows.Close()
	var out []*Schedule
	for rows.Next() {
		s := &Schedule{}
		var nextFire, createdAt, updatedAt string
		var isGroup int
		if err := rows.Scan(&s.ID, &s.OwnerUser, &s.Timezone, &s.Recurrence, &s.Message,
			&s.Gateway, &s.ExternalID, &s.GroupID, &isGroup, &nextFire, &s.Status,
			&s.CreatedBy, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("scanning schedule: %w", err)
		}
		s.IsGroup = isGroup == 1
		s.NextFireAt, _ = time.Parse(time.RFC3339, nextFire)
		s.CreatedAt, _ = time.Parse(time.RFC3339, createdAt)
		s.UpdatedAt, _ = time.Parse(time.RFC3339, updatedAt)
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetSchedule returns one schedule by ID.
func (d *DB) GetSchedule(ctx context.Context, id int64) (*Schedule, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT `+schedulesSelectColumns+` FROM schedules WHERE id = ?`, id)
	if err != nil {
		return nil, fmt.Errorf("querying schedule: %w", err)
	}
	schedules, err := scanSchedules(rows)
	if err != nil {
		return nil, err
	}
	if len(schedules) == 0 {
		return nil, fmt.Errorf("schedule %d: %w", id, sql.ErrNoRows)
	}
	return schedules[0], nil
}

// ListSchedules returns schedules ordered by ID. An empty ownerUser lists
// every owner's schedules; an empty/nil statuses slice lists every status.
// Both filters are parameterized (no string-built SQL).
func (d *DB) ListSchedules(ctx context.Context, ownerUser string, statuses []string) ([]*Schedule, error) {
	where := []string{"1=1"}
	args := make([]any, 0, len(statuses)+1)
	if ownerUser != "" {
		where = append(where, "owner_user = ?")
		args = append(args, ownerUser)
	}
	if len(statuses) > 0 {
		ph := make([]string, len(statuses))
		for i, st := range statuses {
			ph[i] = "?"
			args = append(args, st)
		}
		where = append(where, "status IN ("+strings.Join(ph, ",")+")")
	}
	q := `SELECT ` + schedulesSelectColumns + ` FROM schedules WHERE ` + strings.Join(where, " AND ") + ` ORDER BY id ASC`
	rows, err := d.sql.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("listing schedules: %w", err)
	}
	return scanSchedules(rows)
}

// SetScheduleStatus moves a schedule between lifecycle states, stamping
// updated_at. Invalid target states are rejected before touching the DB.
func (d *DB) SetScheduleStatus(ctx context.Context, id int64, status string, now time.Time) error {
	if !validScheduleStatus(status) {
		return fmt.Errorf("setting schedule status: unknown status %q", status)
	}
	_, err := d.sql.ExecContext(ctx,
		`UPDATE schedules SET status = ?, updated_at = ? WHERE id = ?`,
		status, now.UTC().Format(time.RFC3339), id)
	if err != nil {
		return fmt.Errorf("setting schedule status: %w", err)
	}
	return nil
}

// SetScheduleNextFire advances (or holds) the schedule's next fire instant,
// optionally changing its status in the same statement. The reminder layer
// computes the next instant from the RRULE; the store only persists it.
func (d *DB) SetScheduleNextFire(ctx context.Context, id int64, nextFireAt time.Time, status string, now time.Time) error {
	if status != "" && !validScheduleStatus(status) {
		return fmt.Errorf("setting schedule next fire: unknown status %q", status)
	}
	if status == "" {
		_, err := d.sql.ExecContext(ctx,
			`UPDATE schedules SET next_fire_at = ?, updated_at = ? WHERE id = ?`,
			nextFireAt.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339), id)
		if err != nil {
			return fmt.Errorf("setting schedule next fire: %w", err)
		}
		return nil
	}
	_, err := d.sql.ExecContext(ctx,
		`UPDATE schedules SET next_fire_at = ?, status = ?, updated_at = ? WHERE id = ?`,
		nextFireAt.UTC().Format(time.RFC3339), status, now.UTC().Format(time.RFC3339), id)
	if err != nil {
		return fmt.Errorf("setting schedule next fire: %w", err)
	}
	return nil
}

// SchedulePatch is the full description of one PATCH against a schedule.
// Every field is optional; applying a patch is a single transaction, so the
// status flip, the honest ledger write, the resume cleanup, and the
// re-interpreted definition all commit or none do — a client retry
// re-applies the whole patch, never half of it.
type SchedulePatch struct {
	// Status is the new lifecycle state (nil = unchanged).
	Status *string
	// LedgerRow records an honest ledger fact for a scheduled instant this
	// patch cancels or reschedules away (nil = no write).
	LedgerRow *OccurrenceRow
	// Resume clears cancelled ledger rows so a resumed schedule can claim
	// those instants again. Valid only alongside an active Status.
	Resume bool
	// Definition is the re-interpreted schedule definition to persist
	// (nil = unchanged).
	Definition *ScheduleDefinition
}

// OccurrenceRow is one honest ledger row: a scheduled instant recorded as
// a ledger fact (cancelled, missed, or skipped) with its reason.
type OccurrenceRow struct {
	At     time.Time
	State  string
	Reason string
}

// ScheduleDefinition is a schedule's mutable definition as re-interpreted
// by an edit.
type ScheduleDefinition struct {
	Message    string
	Timezone   string
	Recurrence string
	NextFireAt time.Time
}

// ApplySchedulePatch applies a SchedulePatch in one transaction, closing
// the partial-write windows separate status/definition/ledger writes left
// open. Cross-field invariants are validated before any write: the status
// must be a known lifecycle state, a cancelled ledger row requires status
// cancelled, non-terminal ledger rows are rejected, and Resume requires an
// active status. A cancelled ledger row stands while the cancellation does
// (ClaimAndFireOccurrence hits its no-double-fire guard against it);
// Resume deletes those rows in the same transaction so a resumed schedule
// can claim the instants again.
func (d *DB) ApplySchedulePatch(ctx context.Context, id int64, p SchedulePatch, now time.Time) error {
	if p.Status != nil && !validScheduleStatus(*p.Status) {
		return fmt.Errorf("patching schedule: unknown status %q", *p.Status)
	}
	if p.LedgerRow != nil {
		switch p.LedgerRow.State {
		case OccurrenceStateCancelled:
			if p.Status == nil || *p.Status != ScheduleStatusCancelled {
				return fmt.Errorf("patching schedule: cancelled ledger row requires status cancelled")
			}
		case OccurrenceStateMissed, OccurrenceStateSkipped:
		default:
			return fmt.Errorf("patching schedule: ledger row state must be missed/skipped/cancelled, got %q", p.LedgerRow.State)
		}
	}
	if p.Resume && (p.Status == nil || *p.Status != ScheduleStatusActive) {
		return fmt.Errorf("patching schedule: resume requires status active")
	}
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin schedule patch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	ts := now.UTC().Format(time.RFC3339)
	if p.Status != nil {
		if _, err := tx.ExecContext(ctx,
			`UPDATE schedules SET status = ?, updated_at = ? WHERE id = ?`,
			*p.Status, ts, id); err != nil {
			return fmt.Errorf("patching schedule status: %w", err)
		}
	}
	if p.LedgerRow != nil {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO occurrences (schedule_id, occurrence_at, state, skip_reason)
			VALUES (?, ?, ?, ?)`,
			id, p.LedgerRow.At.UTC().Format(time.RFC3339), p.LedgerRow.State, p.LedgerRow.Reason); err != nil {
			return fmt.Errorf("recording patched occurrence: %w", err)
		}
	}
	if p.Resume {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM occurrences WHERE schedule_id = ? AND state = ?`,
			id, OccurrenceStateCancelled); err != nil {
			return fmt.Errorf("clearing cancelled occurrences: %w", err)
		}
	}
	if p.Definition != nil {
		if _, err := tx.ExecContext(ctx,
			`UPDATE schedules SET message = ?, timezone = ?, recurrence = ?, next_fire_at = ?, updated_at = ? WHERE id = ?`,
			p.Definition.Message, p.Definition.Timezone, p.Definition.Recurrence,
			p.Definition.NextFireAt.UTC().Format(time.RFC3339), ts, id); err != nil {
			return fmt.Errorf("patching schedule definition: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit schedule patch tx: %w", err)
	}
	return nil
}

// GetDueSchedules returns active schedules whose next_fire_at has arrived
// (or passed), oldest first. Paused/cancelled/completed schedules are
// never returned.
func (d *DB) GetDueSchedules(ctx context.Context, now time.Time) ([]*Schedule, error) {
	rows, err := d.sql.QueryContext(ctx, `SELECT `+schedulesSelectColumns+`
		FROM schedules
		WHERE status = ? AND next_fire_at <= ?
		ORDER BY next_fire_at ASC, id ASC`,
		ScheduleStatusActive, now.UTC().Format(time.RFC3339))
	if err != nil {
		return nil, fmt.Errorf("querying due schedules: %w", err)
	}
	return scanSchedules(rows)
}

// ClaimAndFireOccurrence atomically claims one occurrence and materializes
// its reminder in a single transaction: either the occurrence row, the
// reminder row, and the fired claim all commit, or none do. If the
// occurrence already exists (no-double-fire guard), ErrOccurrenceExists is
// returned and nothing is written. The passed Reminder is populated with
// its new ID on success.
func (d *DB) ClaimAndFireOccurrence(ctx context.Context, s *Schedule, occurrenceAt time.Time, r *Reminder, now time.Time) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin fire tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	ts := now.UTC().Format(time.RFC3339)
	occRes, err := tx.ExecContext(ctx, `
		INSERT INTO occurrences (schedule_id, occurrence_at, state)
		VALUES (?, ?, ?)
		ON CONFLICT(schedule_id, occurrence_at) DO NOTHING`,
		s.ID, occurrenceAt.UTC().Format(time.RFC3339), OccurrenceStatePending)
	if err != nil {
		return fmt.Errorf("claiming occurrence: %w", err)
	}
	claimed, err := occRes.RowsAffected()
	if err != nil {
		return fmt.Errorf("claiming occurrence: %w", err)
	}
	if claimed == 0 {
		return ErrOccurrenceExists
	}

	remRes, err := tx.ExecContext(ctx, `
		INSERT INTO reminders (user_name, gateway, external_id, group_id, is_group, message, due_at, dispatched, created_at, setter_gateway, setter_external_id)
		VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)`,
		s.OwnerUser, s.Gateway, s.ExternalID, s.GroupID, boolToInt(s.IsGroup), r.Message,
		occurrenceAt.UTC().Format(time.RFC3339), ts, r.SetterGateway, r.SetterExternalID)
	if err != nil {
		return fmt.Errorf("materializing reminder: %w", err)
	}
	remID, err := remRes.LastInsertId()
	if err != nil {
		return fmt.Errorf("materializing reminder: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE occurrences SET state = ?, fired_at = ?, reminder_id = ?
		WHERE schedule_id = ? AND occurrence_at = ? AND state = ?`,
		OccurrenceStateFired, ts, remID,
		s.ID, occurrenceAt.UTC().Format(time.RFC3339), OccurrenceStatePending); err != nil {
		return fmt.Errorf("claiming fired occurrence: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit fire tx: %w", err)
	}
	r.ID = remID
	return nil
}

// RecordMissedOccurrences writes truthful ledger rows for scheduled
// instants that will NOT fire (e.g. older than the catch-up bound, or
// cancelled), each with the given state and reason. Rows that already
// exist are left untouched (INSERT OR IGNORE): the ledger records what
// happened, never overwrites it. All rows commit in a single transaction so
// a large catch-up batch (e.g. a year of downtime) costs one fsync, not one
// per instant.
func (d *DB) RecordMissedOccurrences(ctx context.Context, scheduleID int64, instants []time.Time, state, reason string, now time.Time) error {
	if state != OccurrenceStateMissed && state != OccurrenceStateSkipped && state != OccurrenceStateCancelled {
		return fmt.Errorf("recording occurrences: state must be missed/skipped/cancelled, got %q", state)
	}
	if len(instants) == 0 {
		return nil
	}
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin occurrence tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, at := range instants {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO occurrences (schedule_id, occurrence_at, state, skip_reason)
			VALUES (?, ?, ?, ?)`,
			scheduleID, at.UTC().Format(time.RFC3339), state, reason); err != nil {
			return fmt.Errorf("recording occurrence: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit occurrence tx: %w", err)
	}
	return nil
}

const occurrenceLedgerJoin = `
		o.id, o.schedule_id, o.occurrence_at, o.state, o.fired_at, o.reminder_id, o.skip_reason,
		       COALESCE(r.delivery_state, ''), COALESCE(r.undelivered_reason, '')
		FROM occurrences o
		LEFT JOIN reminders r ON r.id = o.reminder_id
		WHERE o.schedule_id = ?
		ORDER BY o.occurrence_at ASC, o.id ASC`

// OccurrenceLedger reads the full scheduled-vs-fired-vs-missed record for
// one schedule: every occurrence row, the delivery truth JOINed from its
// reminder, per-state counts, and the schedule's next fire instant (nil
// when the schedule is terminal or already past due).
func (d *DB) OccurrenceLedger(ctx context.Context, scheduleID int64) (*OccurrenceLedger, error) {
	s, err := d.GetSchedule(ctx, scheduleID)
	if err != nil {
		return nil, err
	}
	rows, err := d.sql.QueryContext(ctx, `SELECT `+occurrenceLedgerJoin, scheduleID)
	if err != nil {
		return nil, fmt.Errorf("querying occurrence ledger: %w", err)
	}
	ledger := &OccurrenceLedger{Schedule: s, Counts: map[string]int{}}
	for rows.Next() {
		o := Occurrence{}
		var occAtStr string
		var firedAt sql.NullString
		row := OccurrenceLedgerRow{}
		if err := rows.Scan(&o.ID, &o.ScheduleID, &occAtStr, &o.State, &firedAt,
			&o.ReminderID, &o.SkipReason, &row.DeliveryState, &row.UndeliveredReason); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning occurrence: %w", err)
		}
		o.OccurrenceAt, _ = time.Parse(time.RFC3339, occAtStr)
		if firedAt.Valid {
			if t, err := time.Parse(time.RFC3339, firedAt.String); err == nil {
				o.FiredAt = &t
			}
		}
		row.Occurrence = o
		ledger.Rows = append(ledger.Rows, row)
		ledger.Counts[o.State]++
		switch row.DeliveryState {
		case ReminderStateDelivered:
			ledger.DeliveredCount++
		case ReminderStateUndelivered, ReminderStateUndeliveredRetry:
			ledger.UndeliveredCount++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("querying occurrence ledger: %w", err)
	}
	if s.Status == ScheduleStatusActive && !s.NextFireAt.IsZero() {
		nt := s.NextFireAt
		ledger.NextScheduled = &nt
	}
	return ledger, nil
}
