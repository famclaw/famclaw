package reminder

// Table-driven tests for the recurring-schedule tick integration
// (internal/reminder/schedules.go): same-tick delivery through the existing
// one-shot pipeline, the D5 catch-up bound, the no-double-fire guard,
// pause-on-bad-config, rule exhaustion, and the elapsed-occurrence
// enumeration.

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/store"
)

// claimedOccurrence records one ClaimAndFireOccurrence call, including the
// setter provenance the fired reminder carries.
type claimedOccurrence struct {
	scheduleID       int64
	at               time.Time
	setterGateway    string
	setterExternalID string
}

// missedRecord records one RecordMissedOccurrences call.
type missedRecord struct {
	scheduleID int64
	instants   []time.Time
	state      string
	reason     string
}

// advanceCall records one SetScheduleNextFire call.
type advanceCall struct {
	id       int64
	nextFire time.Time
	status   string
}

// mockScheduleStore implements ScheduleStore for testing. When db is set,
// a successful claim materializes the reminder there exactly like the real
// store does (due_at = occurrence_at, pending state) — that is what lets
// these tests verify same-tick delivery through the hardened one-shot pass.
type mockScheduleStore struct {
	mu         sync.Mutex
	db         *mockDB
	due        []*store.Schedule
	dueErr     error
	claimErr   error
	setNextErr error
	pauseErr   error
	claimed    []claimedOccurrence
	missedRec  []missedRecord
	advanced   []advanceCall
	paused     []int64
}

func (m *mockScheduleStore) GetDueSchedules(ctx context.Context, now time.Time) ([]*store.Schedule, error) {
	if m.dueErr != nil {
		return nil, m.dueErr
	}
	out := make([]*store.Schedule, len(m.due))
	copy(out, m.due)
	return out, nil
}

func (m *mockScheduleStore) ClaimAndFireOccurrence(ctx context.Context, s *store.Schedule, occurrenceAt time.Time, r *store.Reminder, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.claimErr != nil {
		return m.claimErr
	}
	// Mirror the real store's UNIQUE(schedule_id, occurrence_at) guard: a
	// repeated claim of the same instant reports ErrOccurrenceExists.
	for _, c := range m.claimed {
		if c.scheduleID == s.ID && c.at.Equal(occurrenceAt) {
			return store.ErrOccurrenceExists
		}
	}
	m.claimed = append(m.claimed, claimedOccurrence{
		scheduleID: s.ID, at: occurrenceAt,
		setterGateway: r.SetterGateway, setterExternalID: r.SetterExternalID,
	})
	if m.db != nil {
		// Mirror the real store: the reminder row's delivery target comes
		// from the schedule, not from the passed reminder.
		r.UserName = s.OwnerUser
		r.Gateway = s.Gateway
		r.ExternalID = s.ExternalID
		r.GroupID = s.GroupID
		r.IsGroup = s.IsGroup
		r.DueAt = occurrenceAt
		return m.db.CreateReminder(ctx, r)
	}
	return nil
}

func (m *mockScheduleStore) RecordMissedOccurrences(ctx context.Context, scheduleID int64, instants []time.Time, state, reason string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.missedRec = append(m.missedRec, missedRecord{scheduleID: scheduleID, instants: instants, state: state, reason: reason})
	return nil
}

func (m *mockScheduleStore) SetScheduleNextFire(ctx context.Context, id int64, nextFireAt time.Time, status string, now time.Time) error {
	if m.setNextErr != nil {
		return m.setNextErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.advanced = append(m.advanced, advanceCall{id: id, nextFire: nextFireAt, status: status})
	return nil
}

func (m *mockScheduleStore) SetScheduleStatus(ctx context.Context, id int64, status string, now time.Time) error {
	if m.pauseErr != nil {
		return m.pauseErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if status == store.ScheduleStatusPaused {
		m.paused = append(m.paused, id)
	}
	return nil
}

func schedTime(t *testing.T, s string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatalf("parsing %q: %v", s, err)
	}
	return ts
}

func newScheduleTestScheduler(t *testing.T, mss *mockScheduleStore, sender gateway.Sender, now time.Time) *Scheduler {
	t.Helper()
	db := newMockDB()
	dispatcher := NewDispatcher()
	dispatcher.RegisterSender("telegram", sender)
	s := NewScheduler(db, dispatcher, time.Hour)
	s.SetClock(func() time.Time { return now })
	if mss != nil {
		mss.db = db
		s.SetRecurrenceStore(mss)
	}
	return s
}

func TestProcessSchedulesSameTickDelivery(t *testing.T) {
	now := schedTime(t, "2026-12-11T12:00:00Z")
	sch := &store.Schedule{
		ID: 1, OwnerUser: "alice", Timezone: "UTC",
		Recurrence: "FREQ=DAILY;DTSTART=20261211T120000",
		Message:    "water the plants",
		Gateway:    "telegram",
		ExternalID: "123",
		NextFireAt: now,
		CreatedBy:  "alice",
	}
	ms := &mockSender{}
	mss := &mockScheduleStore{due: []*store.Schedule{sch}}
	s := newScheduleTestScheduler(t, mss, ms, now)

	s.processDue(context.Background())

	sent := ms.getSent()
	if len(sent) != 1 {
		t.Fatalf("sent = %d, want 1 (same-tick delivery)", len(sent))
	}
	if sent[0].chatID != "123" || sent[0].text != "⏰ Reminder: water the plants" {
		t.Errorf("sent = %+v", sent[0])
	}
	if len(mss.claimed) != 1 || !mss.claimed[0].at.Equal(now) {
		t.Errorf("claimed = %+v, want one at %v", mss.claimed, now)
	}
	if len(mss.missedRec) != 0 {
		t.Errorf("missed records = %+v, want none", mss.missedRec)
	}
	if len(mss.advanced) != 1 || !mss.advanced[0].nextFire.Equal(now.Add(24*time.Hour)) || mss.advanced[0].status != store.ScheduleStatusActive {
		t.Errorf("advanced = %+v, want next=%v status=active", mss.advanced, now.Add(24*time.Hour))
	}
}

func TestProcessSchedulesCatchupBound(t *testing.T) {
	// Daily rule; service was down for 2 occurrences (Dec 9, Dec 10).
	// D5 bound = 1: only the most recent missed instant (Dec 11 12:00)
	// fires; the older ones go to the ledger as missed.
	now := schedTime(t, "2026-12-11T12:00:00Z")
	sch := &store.Schedule{
		ID: 1, OwnerUser: "alice", Timezone: "UTC",
		Recurrence: "FREQ=DAILY;DTSTART=20261208T120000",
		Message:    "feed the fish",
		Gateway:    "telegram",
		ExternalID: "123",
		NextFireAt: schedTime(t, "2026-12-09T12:00:00Z"),
	}
	ms := &mockSender{}
	mss := &mockScheduleStore{due: []*store.Schedule{sch}}
	s := newScheduleTestScheduler(t, mss, ms, now)

	s.processDue(context.Background())

	if len(mss.missedRec) != 1 {
		t.Fatalf("missed records = %d, want 1", len(mss.missedRec))
	}
	mr := mss.missedRec[0]
	if mr.reason != ReasonPastCatchupBound || mr.state != store.OccurrenceStateMissed || len(mr.instants) != 2 {
		t.Fatalf("missed record = %+v", mr)
	}
	if !mr.instants[0].Equal(schedTime(t, "2026-12-09T12:00:00Z")) || !mr.instants[1].Equal(schedTime(t, "2026-12-10T12:00:00Z")) {
		t.Errorf("missed instants = %v", mr.instants)
	}
	if len(mss.claimed) != 1 || !mss.claimed[0].at.Equal(now) {
		t.Errorf("claimed = %+v, want exactly one at %v", mss.claimed, now)
	}
	sent := ms.getSent()
	if len(sent) != 1 {
		t.Errorf("sent = %d, want 1", len(sent))
	}
	if len(mss.advanced) != 1 || !mss.advanced[0].nextFire.Equal(now.Add(24*time.Hour)) {
		t.Errorf("advanced = %+v", mss.advanced)
	}
}

func TestProcessSchedulesOccurrenceExistsNoRefire(t *testing.T) {
	// Restart re-encountered an already-claimed instant: the store's
	// UNIQUE guard reports ErrOccurrenceExists — the scheduler must NOT
	// re-materialize the reminder, but still advances the grid so the
	// schedule stops re-appearing every tick.
	now := schedTime(t, "2026-12-11T12:00:00Z")
	sch := &store.Schedule{
		ID: 1, OwnerUser: "alice", Timezone: "UTC",
		Recurrence: "FREQ=DAILY;DTSTART=20261211T120000",
		Message:    "water the plants",
		Gateway:    "telegram",
		ExternalID: "123",
		NextFireAt: now,
	}
	ms := &mockSender{}
	mss := &mockScheduleStore{due: []*store.Schedule{sch}, claimErr: store.ErrOccurrenceExists}
	s := newScheduleTestScheduler(t, mss, ms, now)

	s.processDue(context.Background())

	if got := len(ms.getSent()); got != 0 {
		t.Errorf("sent = %d, want 0 (no double-fire)", got)
	}
	if len(s.db.(*mockDB).reminders) != 0 {
		t.Errorf("reminders materialized = %d, want 0", len(s.db.(*mockDB).reminders))
	}
	if len(mss.advanced) != 1 || mss.advanced[0].status != store.ScheduleStatusActive {
		t.Errorf("advanced = %+v, want one active advance", mss.advanced)
	}
}

func TestProcessSchedulesNilStoreNoop(t *testing.T) {
	// Without SetRecurrenceStore the one-shot behavior is unchanged.
	now := schedTime(t, "2026-12-11T12:00:00Z")
	ms := &mockSender{}
	s := newScheduleTestScheduler(t, nil, ms, now)
	s.db.(*mockDB).reminders = append(s.db.(*mockDB).reminders, &store.Reminder{
		ID: 7, UserName: "alice", Gateway: "telegram", ExternalID: "123",
		Message: "one-shot still works", DueAt: now, DeliveryState: store.ReminderStatePending,
	})

	s.processDue(context.Background())

	if sent := ms.getSent(); len(sent) != 1 || sent[0].text != "⏰ Reminder: one-shot still works" {
		t.Errorf("sent = %+v", sent)
	}
}

func TestProcessSchedulesBadConfigPauses(t *testing.T) {
	tests := []struct {
		name       string
		timezone   string
		recurrence string
	}{
		{name: "bad timezone", timezone: "Not/AZone", recurrence: "FREQ=DAILY;DTSTART=20261211T120000"},
		{name: "bad rule", timezone: "UTC", recurrence: "FREQ=HOURLY;DTSTART=20261211T120000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := schedTime(t, "2026-12-11T12:00:00Z")
			sch := &store.Schedule{
				ID: 1, OwnerUser: "alice", Timezone: tt.timezone, Recurrence: tt.recurrence,
				Message: "m", Gateway: "telegram", ExternalID: "123", NextFireAt: now,
			}
			ms := &mockSender{}
			mss := &mockScheduleStore{due: []*store.Schedule{sch}}
			s := newScheduleTestScheduler(t, mss, ms, now)

			s.processDue(context.Background())

			if len(mss.paused) != 1 || mss.paused[0] != 1 {
				t.Errorf("paused = %v, want [1]", mss.paused)
			}
			if len(mss.claimed) != 0 || len(ms.getSent()) != 0 {
				t.Errorf("claimed=%d sent=%d, want 0/0", len(mss.claimed), len(ms.getSent()))
			}
		})
	}
}

func TestProcessSchedulesRuleExhaustionCompletes(t *testing.T) {
	// COUNT=1 rule whose only occurrence came due while down: it fires once
	// (catch-up bound allows the most recent missed instant) and the
	// schedule terminalizes as completed.
	now := schedTime(t, "2026-12-11T12:00:00Z")
	sch := &store.Schedule{
		ID: 1, OwnerUser: "alice", Timezone: "UTC",
		Recurrence: "FREQ=DAILY;COUNT=1;DTSTART=20261210T120000",
		Message:    "last one",
		Gateway:    "telegram",
		ExternalID: "123",
		NextFireAt: schedTime(t, "2026-12-10T12:00:00Z"),
	}
	ms := &mockSender{}
	mss := &mockScheduleStore{due: []*store.Schedule{sch}}
	s := newScheduleTestScheduler(t, mss, ms, now)

	s.processDue(context.Background())

	if len(mss.claimed) != 1 || !mss.claimed[0].at.Equal(schedTime(t, "2026-12-10T12:00:00Z")) {
		t.Fatalf("claimed = %+v, want one at 2026-12-10T12:00:00Z", mss.claimed)
	}
	if len(mss.advanced) != 1 || mss.advanced[0].status != store.ScheduleStatusCompleted {
		t.Errorf("advanced = %+v, want status=completed", mss.advanced)
	}
	if len(mss.missedRec) != 0 {
		t.Errorf("missed = %+v, want none (only one occurrence existed)", mss.missedRec)
	}
}

func TestProcessSchedulesDueQueryError(t *testing.T) {
	now := schedTime(t, "2026-12-11T12:00:00Z")
	ms := &mockSender{}
	mss := &mockScheduleStore{dueErr: context.DeadlineExceeded}
	s := newScheduleTestScheduler(t, mss, ms, now)

	s.processDue(context.Background()) // must not panic

	if len(mss.claimed) != 0 {
		t.Errorf("claimed = %+v, want none", mss.claimed)
	}
}

func TestReschedulePendingFiresDueSchedules(t *testing.T) {
	// Startup pass: an occurrence that came due while the service was down
	// is caught up and delivered through the same hardened pipeline.
	now := schedTime(t, "2026-12-11T12:00:00Z")
	sch := &store.Schedule{
		ID: 1, OwnerUser: "alice", Timezone: "UTC",
		Recurrence: "FREQ=DAILY;DTSTART=20261211T120000",
		Message:    "startup catch-up",
		Gateway:    "telegram",
		ExternalID: "123",
		NextFireAt: now,
	}
	ms := &mockSender{}
	mss := &mockScheduleStore{due: []*store.Schedule{sch}}
	s := newScheduleTestScheduler(t, mss, ms, now)

	s.ReschedulePending(context.Background())

	if sent := ms.getSent(); len(sent) != 1 || sent[0].text != "⏰ Reminder: startup catch-up" {
		t.Errorf("sent = %+v", sent)
	}
	if len(mss.claimed) != 1 {
		t.Errorf("claimed = %d, want 1", len(mss.claimed))
	}
}

func TestRecentOccurrencesIn(t *testing.T) {
	rule, err := ParseRRule("FREQ=DAILY;DTSTART=20261201T120000", time.UTC)
	if err != nil {
		t.Fatalf("ParseRRule: %v", err)
	}
	since := schedTime(t, "2026-12-05T12:00:00Z")
	// The newest 65 instants of a 200-day outage window, ascending:
	// since+135d ... since+199d.
	boundedWant := make([]time.Time, 65)
	for i := range boundedWant {
		boundedWant[i] = since.Add(time.Duration(135+i) * 24 * time.Hour)
	}
	tests := []struct {
		name  string
		r     *RRule
		lo    time.Time
		hi    time.Time
		limit int
		want  []time.Time
	}{
		{name: "nothing missed", r: rule, lo: since, hi: since, limit: 65},
		{name: "hi before lo", r: rule, lo: since, hi: since.Add(-time.Hour), limit: 65},
		{name: "limit zero", r: rule, lo: since, hi: since.Add(24 * time.Hour), limit: 0},
		{name: "one missed", r: rule, lo: since, hi: since.Add(24 * time.Hour), limit: 65, want: []time.Time{since}},
		{name: "three missed", r: rule, lo: since, hi: since.Add(72 * time.Hour), limit: 65,
			want: []time.Time{since, since.Add(24 * time.Hour), since.Add(48 * time.Hour)}},
		// Bounded enumeration: a 200-day outage yields exactly `limit`
		// instants — the newest ones — regardless of the window's age.
		{name: "huge outage bounded to limit", r: rule,
			lo: since.Add(-199 * 24 * time.Hour), hi: since.Add(200 * 24 * time.Hour), limit: 65,
			want: boundedWant},
		// BYMONTHDAY clamping collapses Feb 29/30 onto Feb 28 in a
		// non-leap year; the backward walk must dedupe those to one row.
		{name: "clamped duplicates deduped",
			r:  mustRule(t, "DTSTART=20270201T090000;FREQ=MONTHLY;BYMONTHDAY=28,29,30", time.UTC),
			lo: schedTime(t, "2027-02-01T00:00:00Z"), hi: schedTime(t, "2027-04-01T00:00:00Z"), limit: 65,
			want: []time.Time{
				schedTime(t, "2027-02-28T09:00:00Z"),
				schedTime(t, "2027-03-28T09:00:00Z"),
				schedTime(t, "2027-03-29T09:00:00Z"),
				schedTime(t, "2027-03-30T09:00:00Z"),
			}},
		// hi is exclusive even when clamped duplicates land exactly on it.
		{name: "hi excludes equal instants",
			r:  mustRule(t, "DTSTART=20270201T090000;FREQ=MONTHLY;BYMONTHDAY=28,29,30", time.UTC),
			lo: schedTime(t, "2027-02-01T00:00:00Z"), hi: schedTime(t, "2027-02-28T09:00:00Z"), limit: 65},
		// COUNT bounds the walkable prefix: only Dec 1-3 exist even though
		// the window reaches Dec 9 — the backward walk must not enumerate
		// past the COUNT clamp.
		{name: "count bound respected",
			r:  mustRule(t, "FREQ=DAILY;COUNT=3;DTSTART=20261201T120000", time.UTC),
			lo: since.Add(-4 * 24 * time.Hour), hi: since.Add(4 * 24 * time.Hour), limit: 65,
			want: []time.Time{since.Add(-4 * 24 * time.Hour), since.Add(-3 * 24 * time.Hour), since.Add(-2 * 24 * time.Hour)}},
		// Backward walk across the DST spring-forward gap keeps absolute
		// time order: Mar 14's corrected instant (the 09:00Z transition)
		// sits between Mar 13 09:30Z and Mar 15 08:30Z.
		{name: "dst gap window ordered",
			r:  mustRule(t, "DTSTART=20270313T023000;FREQ=DAILY", denver(t)),
			lo: schedTime(t, "2027-03-13T00:00:00Z"), hi: schedTime(t, "2027-03-16T00:00:00Z"), limit: 65,
			want: []time.Time{
				schedTime(t, "2027-03-13T09:30:00Z"),
				schedTime(t, "2027-03-14T09:00:00Z"),
				schedTime(t, "2027-03-15T08:30:00Z"),
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.r.recentOccurrencesIn(tt.lo, tt.hi, tt.limit)
			if len(got) != len(tt.want) {
				t.Fatalf("got %d instants %v, want %d %v", len(got), got, len(tt.want), tt.want)
			}
			for i := range got {
				if !got[i].Equal(tt.want[i]) {
					t.Errorf("instant %d = %v, want %v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestFireScheduleCarriesSetterProvenance(t *testing.T) {
	// The occurrence-materialized reminder must carry setter provenance:
	// the schedule's gateway identity — for a self-scheduled reminder that
	// is the creator's own account (created_by still names the human
	// creator) — mirroring the one-shot reminder path, so the audit trail
	// never loses who made the occurrence due.
	now := schedTime(t, "2026-12-11T12:00:00Z")
	sch := &store.Schedule{
		ID: 7, OwnerUser: "alice", Timezone: "UTC",
		Recurrence: "FREQ=DAILY;DTSTART=20261211T120000",
		Message:    "feed the fish",
		Gateway:    "telegram",
		ExternalID: "123",
		NextFireAt: now,
		CreatedBy:  "alice",
	}
	ms := &mockSender{}
	mss := &mockScheduleStore{due: []*store.Schedule{sch}}
	s := newScheduleTestScheduler(t, mss, ms, now)

	s.processDue(context.Background())

	if len(mss.claimed) != 1 {
		t.Fatalf("claimed = %+v, want exactly one", mss.claimed)
	}
	if mss.claimed[0].setterGateway != "telegram" || mss.claimed[0].setterExternalID != "123" {
		t.Errorf("setter provenance = (%q, %q), want (telegram, 123)",
			mss.claimed[0].setterGateway, mss.claimed[0].setterExternalID)
	}
}

// TestProcessSchedulesFailedDeliveryRecordsUndelivered is the P1-E honest-
// reporting guarantee: a fired occurrence whose delivery fails permanently is
// never silently dropped — the SAME hardened one-shot path records the
// content in the undelivered store after the bounded retry budget, so the
// ledger never claims more than actually happened.
func TestProcessSchedulesFailedDeliveryRecordsUndelivered(t *testing.T) {
	now := schedTime(t, "2026-12-11T12:00:00Z")
	sch := &store.Schedule{
		ID: 1, OwnerUser: "alice", Timezone: "UTC",
		Recurrence: "FREQ=DAILY;DTSTART=20261211T120000",
		Message:    "water the plants",
		Gateway:    "telegram",
		ExternalID: "dead-chat",
		NextFireAt: now,
	}
	fl := &failSender{}
	mss := &mockScheduleStore{due: []*store.Schedule{sch}}
	s := newScheduleTestScheduler(t, mss, fl, now)
	us := &mockUndelivered{}
	s.SetUndeliveredStore(us)

	ctx := context.Background()
	// Drive ticks as the 30s ticker would until the bounded retry budget
	// gives up (or a sane bound elapses — never loop forever).
	rounds := 0
	for len(us.get()) == 0 && rounds < MaxDeliveryAttempts+2 {
		s.processDue(ctx)
		rounds++
	}

	recs := us.get()
	if len(recs) != 1 {
		t.Fatalf("undelivered records = %d, want 1 (rounds=%d)", len(recs), rounds)
	}
	if recs[0].Message != "water the plants" || recs[0].UserName != "alice" ||
		recs[0].Gateway != "telegram" || recs[0].ChatID != "dead-chat" ||
		recs[0].Reason != ReasonRetriesExhausted {
		t.Errorf("record = %+v, want the original content with reason %q", recs[0], ReasonRetriesExhausted)
	}
	// The occurrence fired exactly once despite the repeated delivery
	// failures — the UNIQUE guard, not the retry loop, bounds materialization.
	if len(mss.claimed) != 1 {
		t.Errorf("claimed = %d, want 1 (no re-fire on delivery failure)", len(mss.claimed))
	}
	// The reminder left the pending set: the undelivered record is the
	// durable truth, not a live retry queue.
	if pending, _ := s.db.(*mockDB).GetPendingReminders(ctx); len(pending) != 0 {
		t.Errorf("pending reminders = %d, want 0 after give-up", len(pending))
	}
}

// TestOnGrid pins the on-grid check the web edit path uses to decide what
// happens to a pending occurrence that is already due: an instant on the
// re-interpreted grid is preserved (the tick fires it via catch-up), an
// off-grid instant means the edit rescheduled it away (ledger records it).
func TestOnGrid(t *testing.T) {
	tests := []struct {
		name string
		rule string
		tz   string
		at   time.Time
		want bool
	}{
		{
			name: "instant on grid",
			rule: "DTSTART=20261211T060000;FREQ=DAILY",
			tz:   "UTC",
			at:   time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC),
			want: true,
		},
		{
			name: "one second off grid",
			rule: "DTSTART=20261211T060000;FREQ=DAILY",
			tz:   "UTC",
			at:   time.Date(2026, 12, 11, 6, 0, 1, 0, time.UTC),
			want: false,
		},
		{
			name: "before the grid starts",
			rule: "DTSTART=20261211T060000;FREQ=DAILY",
			tz:   "UTC",
			at:   time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC),
			want: false,
		},
		{
			name: "yearly BYMONTHDAY list: both listed days on grid",
			rule: "DTSTART=20260615T090000;FREQ=YEARLY;BYMONTHDAY=1,15",
			tz:   "America/Denver",
			at:   time.Date(2026, 6, 15, 15, 0, 0, 0, time.UTC), // Jun 15 09:00 MDT
			want: true,
		},
		{
			name: "yearly BYMONTHDAY list: unlisted day off grid",
			rule: "DTSTART=20260615T090000;FREQ=YEARLY;BYMONTHDAY=1,15",
			tz:   "America/Denver",
			at:   time.Date(2026, 6, 16, 15, 0, 0, 0, time.UTC),
			want: false,
		},
		{
			name: "DST transition instant is on grid",
			rule: "DTSTART=20270313T023000;FREQ=DAILY",
			tz:   "America/Denver",
			at:   time.Date(2027, 3, 14, 9, 0, 0, 0, time.UTC), // the shifted transition instant
			want: true,
		},
		{
			name: "invalid rule is not on grid",
			rule: "FREQ=DAILY",
			tz:   "UTC",
			at:   time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC),
			want: false,
		},
		{
			name: "unknown timezone is not on grid",
			rule: "DTSTART=20261211T060000;FREQ=DAILY",
			tz:   "Not/AZone",
			at:   time.Date(2026, 12, 11, 6, 0, 0, 0, time.UTC),
			want: false,
		},
		{
			name: "zero instant is not on grid",
			rule: "DTSTART=20261211T060000;FREQ=DAILY",
			tz:   "UTC",
			at:   time.Time{},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := OnGrid(tt.rule, tt.tz, tt.at); got != tt.want {
				t.Fatalf("OnGrid(%q, %q, %v) = %v, want %v", tt.rule, tt.tz, tt.at, got, tt.want)
			}
		})
	}
}

func TestProcessSchedulesCatchupLedgerBounded(t *testing.T) {
	// A daily rule whose service was down for 200 days: the D5 fire bound
	// is unchanged (only the most recent instant fires), but the missed
	// ledger burst must be bounded — at most maxCatchupLedgerRows individual
	// rows, with the older remainder aggregated into one honest row anchored
	// at the oldest dropped instant (UNIQUE-safe: the anchor is distinct
	// from every kept row).
	now := schedTime(t, "2026-12-11T12:00:00Z")
	since := now.Add(-200 * 24 * time.Hour)
	sch := &store.Schedule{
		ID: 1, OwnerUser: "alice", Timezone: "UTC",
		Recurrence: "FREQ=DAILY;DTSTART=20260101T120000",
		Message:    "feed the fish",
		Gateway:    "telegram",
		ExternalID: "123",
		NextFireAt: since,
	}
	ms := &mockSender{}
	mss := &mockScheduleStore{due: []*store.Schedule{sch}}
	s := newScheduleTestScheduler(t, mss, ms, now)

	s.processDue(context.Background())

	if len(mss.claimed) != 1 || !mss.claimed[0].at.Equal(now) {
		t.Fatalf("claimed = %+v, want exactly one at %v (D5 bound = 1)", mss.claimed, now)
	}
	total := 0
	aggregated := false
	for _, mr := range mss.missedRec {
		total += len(mr.instants)
		if len(mr.instants) == 1 && mr.instants[0].Equal(since) && mr.reason == ReasonPastCatchupBound && mr.state == store.OccurrenceStateMissed {
			aggregated = true
		}
	}
	if total > maxCatchupLedgerRows+1 {
		t.Fatalf("missed rows = %d, want at most %d (one aggregate + %d individual)", total, maxCatchupLedgerRows+1, maxCatchupLedgerRows)
	}
	if !aggregated {
		t.Errorf("no aggregate row anchored at the oldest dropped instant %v", since)
	}
	// The most recent missed instant is recorded individually, and the
	// dropped remainder is strictly older than the kept window.
	latest := now.Add(-24 * time.Hour)
	found := false
	for _, mr := range mss.missedRec {
		for _, at := range mr.instants {
			if at.Equal(latest) {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("most recent missed instant %v not recorded individually", latest)
	}
}

func TestInterpretRecurrencePinsHostZone(t *testing.T) {
	// A schedule defaulting to the server's local zone must persist a stable
	// IANA name, not the literal "Local": Go builds time.Local from the TZ
	// environment variable at startup, so TZ names the zone exactly, an
	// empty TZ means UTC, and anything else falls back to "Local".
	now := schedTime(t, "2026-12-11T12:00:00Z")
	interpretTZ := func(t *testing.T) string {
		t.Helper()
		_, tzName, _, err := InterpretRecurrence("FREQ=DAILY", "", "", now)
		if err != nil {
			t.Fatalf("InterpretRecurrence: %v", err)
		}
		return tzName
	}
	tests := []struct {
		name string
		tz   *string // nil = unset
		want string
	}{
		{"TZ names an IANA zone", ptr("America/Denver"), "America/Denver"},
		{"empty TZ means UTC", ptr(""), "UTC"},
		{"unresolvable TZ falls back to Local", ptr("Not/AZone"), "Local"},
		{"unset TZ falls back to Local", nil, "Local"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.tz != nil {
				t.Setenv("TZ", *tt.tz)
			} else {
				if orig, ok := os.LookupEnv("TZ"); ok {
					t.Cleanup(func() { os.Setenv("TZ", orig) })
				}
				os.Unsetenv("TZ")
			}
			if got := interpretTZ(t); got != tt.want {
				t.Errorf("tzName = %q, want %q", got, tt.want)
			}
		})
	}
}

func ptr(s string) *string { return &s }

// TestInterpretRecurrenceExhaustedSentinel pins the error contract the web
// edit path matches: an exhausted rule (COUNT reached / UNTIL passed) fails
// InterpretRecurrence with the ErrNoFutureOccurrence sentinel — while the
// rendered message stays stable for API clients.
func TestInterpretRecurrenceExhaustedSentinel(t *testing.T) {
	rule := "DTSTART=20260101T090000;FREQ=DAILY;UNTIL=20260102T090000"
	_, _, _, err := InterpretRecurrence(rule, "", "UTC", time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	if err == nil {
		t.Fatal("err = nil, want the exhaustion error")
	}
	if !errors.Is(err, ErrNoFutureOccurrence) {
		t.Errorf("err = %v, want ErrNoFutureOccurrence", err)
	}
	if !strings.Contains(err.Error(), "produces no future occurrence") {
		t.Errorf("err = %v, want the stable rendered message", err)
	}
}
