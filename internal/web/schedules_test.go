package web

// Recurring-schedule web surface tests (design §4): a live server with real
// session cookies, exercising the role gates (protect / protectParent /
// owner-or-parent inside the handler), the honest delivery-target error, the
// next-occurrence echo, and the truthful cancelled ledger row.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/classifier"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/identity"
	"github.com/famclaw/famclaw/internal/notify"
	"github.com/famclaw/famclaw/internal/policy"
	"github.com/famclaw/famclaw/internal/store"
)

// schedulesFixture is a live web server over a temp DB with one linked parent
// ("parent"), one linked child ("emma"), and one deliberately unlinked child
// ("olivia") so the honest delivery-target error has a victim.
type schedulesFixture struct {
	ts           *httptest.Server
	db           *store.DB
	parentCookie string
	emmaCookie   string
}

func newSchedulesFixture(t *testing.T) *schedulesFixture {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	sessions := store.NewSessionStore(db.SQL())
	ev, err := policy.NewEvaluator("", "", "")
	if err != nil {
		t.Fatalf("policy.NewEvaluator: %v", err)
	}
	cfg := &config.Config{
		Users: []config.UserConfig{
			{Name: "parent", DisplayName: "Parent", Role: "parent"},
			{Name: "emma", DisplayName: "Emma", Role: "child", AgeGroup: "age_8_12"},
			{Name: "olivia", DisplayName: "Olivia", Role: "child", AgeGroup: "age_8_12"},
		},
	}
	ids := identity.NewStore(db)
	for _, link := range []struct{ name, gateway, externalID string }{
		{"parent", "telegram", "parent-id"},
		{"emma", "telegram", "emma-id"},
	} {
		if err := ids.LinkAccount(link.name, link.gateway, link.externalID); err != nil {
			t.Fatalf("LinkAccount(%s): %v", link.name, err)
		}
	}
	notifier := notify.NewMultiNotifier(cfg, ids, func(ctx context.Context, _, _, _ string) error { return nil })
	lifetime, cancel := context.WithCancel(context.Background())
	s := NewServer(lifetime, cfg, "", db, sessions, nil, ids, ev, classifier.New(), notifier, nil, nil)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(func() {
		cancel()
		waitApprovalCleanup(t, s)
		ts.Close()
	})
	parentCookie, err := sessions.Create(context.Background(), "parent", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("sessions.Create(parent): %v", err)
	}
	emmaCookie, err := sessions.Create(context.Background(), "emma", "127.0.0.1", "test")
	if err != nil {
		t.Fatalf("sessions.Create(emma): %v", err)
	}
	return &schedulesFixture{ts: ts, db: db, parentCookie: parentCookie, emmaCookie: emmaCookie}
}

// do issues a request against the fixture's live server, optionally with a
// session cookie, and returns the status and raw body.
func (f *schedulesFixture) do(t *testing.T, cookie, method, path string, body any) (int, string) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, f.ts.URL+path, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: "famclaw_session", Value: cookie})
	}
	resp, err := f.ts.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(raw)
}

func TestSchedulesCollectionAuthAndGates(t *testing.T) {
	f := newSchedulesFixture(t)
	cases := []struct {
		name       string
		cookie     string
		method     string
		path       string
		body       any
		wantStatus int
		wantBody   string
	}{
		{"unauthenticated GET", "", http.MethodGet, "/api/schedules", nil, http.StatusUnauthorized, "unauthenticated"},
		{"child cannot list", f.emmaCookie, http.MethodGet, "/api/schedules", nil, http.StatusForbidden, "forbidden"},
		{"parent lists empty", f.parentCookie, http.MethodGet, "/api/schedules", nil, http.StatusOK, "[]"},
		{
			"child creates own", f.emmaCookie, http.MethodPost, "/api/schedules",
			map[string]string{"recurrence": "every day at 6:00", "message": "take meds", "timezone": "UTC"},
			http.StatusOK, `"status":"active"`,
		},
		{
			"parent creates for unlinked member is an honest 400", f.parentCookie, http.MethodPost, "/api/schedules",
			map[string]string{"recurrence": "every day at 6:00", "message": "m", "timezone": "UTC", "for_user": "olivia"},
			http.StatusBadRequest, "no linked gateway",
		},
		{
			"parent creates for unknown name", f.parentCookie, http.MethodPost, "/api/schedules",
			map[string]string{"recurrence": "every day at 6:00", "message": "m", "timezone": "UTC", "for_user": "nobody"},
			http.StatusBadRequest, "not a configured family member",
		},
		{
			"child cannot create for another user", f.emmaCookie, http.MethodPost, "/api/schedules",
			map[string]string{"recurrence": "every day at 6:00", "message": "m", "timezone": "UTC", "for_user": "parent"},
			http.StatusForbidden, "only parents",
		},
		{
			"bad recurrence", f.parentCookie, http.MethodPost, "/api/schedules",
			map[string]string{"recurrence": "sometimes at 5", "message": "m"},
			http.StatusBadRequest, "error",
		},
		{"method not allowed", f.parentCookie, http.MethodDelete, "/api/schedules", nil, http.StatusMethodNotAllowed, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := f.do(t, tc.cookie, tc.method, tc.path, tc.body)
			if status != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", status, tc.wantStatus, body)
			}
			if tc.wantBody != "" && !strings.Contains(body, tc.wantBody) {
				t.Fatalf("body %q lacks %q", body, tc.wantBody)
			}
		})
	}
}

func TestSchedulesListEchoesNextOccurrences(t *testing.T) {
	f := newSchedulesFixture(t)
	status, body := f.do(t, f.parentCookie, http.MethodPost, "/api/schedules",
		map[string]string{"recurrence": "every day at 6:00", "message": "take meds", "timezone": "UTC", "for_user": "emma"})
	if status != http.StatusOK {
		t.Fatalf("create: status %d body %s", status, body)
	}
	status, body = f.do(t, f.parentCookie, http.MethodGet, "/api/schedules", nil)
	if status != http.StatusOK {
		t.Fatalf("list: status %d body %s", status, body)
	}
	var items []scheduleView
	if err := json.Unmarshal([]byte(body), &items); err != nil {
		t.Fatalf("decode list: %v (body: %s)", err, body)
	}
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1 (body: %s)", len(items), body)
	}
	if items[0].OwnerUser != "emma" || items[0].Gateway != "telegram" {
		t.Errorf("schedule = %+v", items[0].Schedule)
	}
	if len(items[0].NextOccurrences) != 3 {
		t.Fatalf("next_occurrences = %v, want 3 entries", items[0].NextOccurrences)
	}
	for _, s := range items[0].NextOccurrences {
		if _, err := time.Parse(time.RFC3339, s); err != nil {
			t.Errorf("next occurrence %q is not RFC3339: %v", s, err)
		}
	}
	// The ?owner= filter narrows (and an unknown-owner query stays honest-empty).
	status, body = f.do(t, f.parentCookie, http.MethodGet, "/api/schedules?owner=olivia", nil)
	if status != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("filtered list: status %d body %s", status, body)
	}
}

func TestSchedulesUpdateLifecycleAndEdit(t *testing.T) {
	f := newSchedulesFixture(t)
	// Parent owns one schedule; emma owns another.
	_, body := f.do(t, f.parentCookie, http.MethodPost, "/api/schedules",
		map[string]string{"recurrence": "every day at 6:00", "message": "parent meds", "timezone": "UTC"})
	if !strings.Contains(body, `"id":`) {
		t.Fatalf("parent create body: %s", body)
	}
	var created store.Schedule
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("decode parent schedule: %v", err)
	}
	_, body = f.do(t, f.emmaCookie, http.MethodPost, "/api/schedules",
		map[string]string{"recurrence": "every day at 6:00", "message": "take meds", "timezone": "UTC"})
	var emmaSched store.Schedule
	if err := json.Unmarshal([]byte(body), &emmaSched); err != nil {
		t.Fatalf("decode emma schedule: %v", body)
	}
	emmaID := emmaSched.ID

	cases := []struct {
		name       string
		cookie     string
		method     string
		id         string
		body       any
		wantStatus int
		wantBody   string
	}{
		{"child cannot touch parent's schedule", f.emmaCookie, http.MethodPatch, strconv.FormatInt(created.ID, 10), map[string]string{"status": "paused"}, http.StatusForbidden, "only the owner or a parent"},
		{"parent pauses child's schedule", f.parentCookie, http.MethodPatch, strconv.FormatInt(emmaID, 10), map[string]string{"status": "paused"}, http.StatusOK, `"status":"paused"`},
		{"parent resumes", f.parentCookie, http.MethodPatch, strconv.FormatInt(emmaID, 10), map[string]string{"status": "active"}, http.StatusOK, `"status":"active"`},
		{"invalid status", f.parentCookie, http.MethodPatch, strconv.FormatInt(emmaID, 10), map[string]string{"status": "completed"}, http.StatusBadRequest, "active, paused, or cancelled"},
		{"empty patch", f.parentCookie, http.MethodPatch, strconv.FormatInt(emmaID, 10), map[string]any{}, http.StatusBadRequest, "nothing to update"},
		{"owner edits message", f.emmaCookie, http.MethodPatch, strconv.FormatInt(emmaID, 10), map[string]string{"message": "vitamins"}, http.StatusOK, "vitamins"},
		{"owner edits recurrence", f.emmaCookie, http.MethodPatch, strconv.FormatInt(emmaID, 10), map[string]string{"recurrence": "every 2 days at 7:00"}, http.StatusOK, "INTERVAL=2"},
		{"bad timezone on edit", f.emmaCookie, http.MethodPatch, strconv.FormatInt(emmaID, 10), map[string]string{"timezone": "Not/AZone"}, http.StatusBadRequest, "invalid timezone"},
		{"missing schedule", f.parentCookie, http.MethodPatch, "999", map[string]string{"status": "paused"}, http.StatusNotFound, "not found"},
		{"non-numeric id", f.parentCookie, http.MethodPatch, "abc", map[string]string{"status": "paused"}, http.StatusBadRequest, "invalid schedule id"},
		{"GET not allowed on item", f.parentCookie, http.MethodGet, strconv.FormatInt(emmaID, 10), nil, http.StatusMethodNotAllowed, "PATCH only"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body := f.do(t, tc.cookie, tc.method, "/api/schedules/"+tc.id, tc.body)
			if status != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", status, tc.wantStatus, body)
			}
			if tc.wantBody != "" && !strings.Contains(body, tc.wantBody) {
				t.Fatalf("body %q lacks %q", body, tc.wantBody)
			}
		})
	}
}

// TestSchedulesPatchInvalidRecurrenceDoesNotHalfApply pins the PATCH
// ordering contract: a request carrying BOTH an invalid recurrence and a
// valid status must be rejected cleanly (400) with the status left
// untouched — validation happens before any write, so no half-applied
// state can land.
func TestSchedulesPatchInvalidRecurrenceDoesNotHalfApply(t *testing.T) {
	f := newSchedulesFixture(t)
	_, body := f.do(t, f.emmaCookie, http.MethodPost, "/api/schedules",
		map[string]string{"recurrence": "every day at 6:00", "message": "take meds", "timezone": "UTC"})
	var sch store.Schedule
	if err := json.Unmarshal([]byte(body), &sch); err != nil {
		t.Fatalf("decode created schedule: %v (body: %s)", err, body)
	}
	id := "/api/schedules/" + strconv.FormatInt(sch.ID, 10)

	status, body := f.do(t, f.emmaCookie, http.MethodPatch, id,
		map[string]string{"status": "paused", "recurrence": "sometimes at 5"})
	if status != http.StatusBadRequest {
		t.Fatalf("combined patch: status = %d, want 400 (body: %s)", status, body)
	}
	// The status write must NOT have half-applied: the schedule is still
	// active with its original recurrence.
	status, body = f.do(t, f.parentCookie, http.MethodGet, "/api/schedules?owner=emma", nil)
	if status != http.StatusOK {
		t.Fatalf("list: status %d body %s", status, body)
	}
	if !strings.Contains(body, `"status":"active"`) {
		t.Fatalf("schedule status changed despite rejected patch: %s", body)
	}
	if strings.Contains(body, `"paused"`) {
		t.Fatalf("half-applied status write: %s", body)
	}
	if !strings.Contains(body, "FREQ=DAILY") {
		t.Fatalf("recurrence changed despite rejected patch: %s", body)
	}
}

func TestSchedulesCancelRecordsTruthfulLedger(t *testing.T) {
	f := newSchedulesFixture(t)
	_, body := f.do(t, f.emmaCookie, http.MethodPost, "/api/schedules",
		map[string]string{"recurrence": "every day at 6:00", "message": "take meds", "timezone": "UTC"})
	var sch store.Schedule
	if err := json.Unmarshal([]byte(body), &sch); err != nil {
		t.Fatalf("decode: %v (body: %s)", err, body)
	}
	status, body := f.do(t, f.emmaCookie, http.MethodPatch, "/api/schedules/"+strconv.FormatInt(sch.ID, 10), map[string]string{"status": "cancelled"})
	if status != http.StatusOK {
		t.Fatalf("cancel: status %d body %s", status, body)
	}
	// The cancelled occurrence lands in the ledger — honestly, with the
	// delivery counts left at zero ("fired" never claims "delivered").
	status, body = f.do(t, f.parentCookie, http.MethodGet, "/api/schedules/"+strconv.FormatInt(sch.ID, 10)+"/occurrences", nil)
	if status != http.StatusOK {
		t.Fatalf("ledger: status %d body %s", status, body)
	}
	var ledger store.OccurrenceLedger
	if err := json.Unmarshal([]byte(body), &ledger); err != nil {
		t.Fatalf("decode ledger: %v (body: %s)", err, body)
	}
	if ledger.Counts["cancelled"] != 1 || len(ledger.Rows) != 1 {
		t.Fatalf("ledger counts = %v, rows = %d", ledger.Counts, len(ledger.Rows))
	}
	if ledger.Rows[0].Occurrence.SkipReason != "cancelled_by_owner" {
		t.Errorf("skip_reason = %q", ledger.Rows[0].Occurrence.SkipReason)
	}
	if ledger.DeliveredCount != 0 || ledger.UndeliveredCount != 0 {
		t.Errorf("delivery counts = %d/%d, want 0/0", ledger.DeliveredCount, ledger.UndeliveredCount)
	}
	if ledger.NextScheduled != nil {
		t.Errorf("cancelled schedule still advertises next_scheduled: %v", ledger.NextScheduled)
	}
	// Authz: the ledger is parent-only, and bad ids fail honestly.
	if status, _ := f.do(t, f.emmaCookie, http.MethodGet, "/api/schedules/"+strconv.FormatInt(sch.ID, 10)+"/occurrences", nil); status != http.StatusForbidden {
		t.Fatalf("child ledger status = %d, want 403", status)
	}
	if status, body := f.do(t, f.parentCookie, http.MethodGet, "/api/schedules/999/occurrences", nil); status != http.StatusNotFound || !strings.Contains(body, "not found") {
		t.Fatalf("missing ledger: status %d body %s", status, body)
	}
	if status, body := f.do(t, f.parentCookie, http.MethodGet, "/api/schedules/abc/occurrences", nil); status != http.StatusBadRequest || !strings.Contains(body, "invalid schedule id") {
		t.Fatalf("bad-id ledger: status %d body %s", status, body)
	}
}

// TestSchedulesResumeAfterCancelUnblocksOccurrence pins the cancel/resume
// contract: the cancelled ledger row exists only while the cancellation
// stands, and resuming clears it so the occurrence can fire again instead of
// being silently blocked by the no-double-fire guard.
func TestSchedulesResumeAfterCancelUnblocksOccurrence(t *testing.T) {
	f := newSchedulesFixture(t)
	_, body := f.do(t, f.emmaCookie, http.MethodPost, "/api/schedules",
		map[string]string{"recurrence": "every day at 6:00", "message": "take meds", "timezone": "UTC"})
	var sch store.Schedule
	if err := json.Unmarshal([]byte(body), &sch); err != nil {
		t.Fatalf("decode created schedule: %v (body: %s)", err, body)
	}
	id := "/api/schedules/" + strconv.FormatInt(sch.ID, 10)

	if status, b := f.do(t, f.emmaCookie, http.MethodPatch, id, map[string]string{"status": "cancelled"}); status != http.StatusOK {
		t.Fatalf("cancel: status %d body %s", status, b)
	}
	ledger, err := f.db.OccurrenceLedger(context.Background(), sch.ID)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if ledger.Counts["cancelled"] != 1 {
		t.Fatalf("ledger counts = %v, want cancelled=1", ledger.Counts)
	}

	if status, b := f.do(t, f.emmaCookie, http.MethodPatch, id, map[string]string{"status": "active"}); status != http.StatusOK {
		t.Fatalf("resume: status %d body %s", status, b)
	}
	ledger, err = f.db.OccurrenceLedger(context.Background(), sch.ID)
	if err != nil {
		t.Fatalf("ledger after resume: %v", err)
	}
	if ledger.Counts["cancelled"] != 0 {
		t.Fatalf("cancelled row survived resume: %v", ledger.Counts)
	}
	if ledger.NextScheduled == nil {
		t.Fatal("resumed schedule advertises no next_scheduled")
	}
	got, err := f.db.GetSchedule(context.Background(), sch.ID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	r := &store.Reminder{Message: "take meds"}
	if err := f.db.ClaimAndFireOccurrence(context.Background(), got, got.NextFireAt, r, time.Now()); err != nil {
		t.Fatalf("claim after resume: %v", err)
	}
}

// TestSchedulesEditDoesNotDiscardDueOccurrence pins the edit-path honesty
// contract: a PATCH that re-interprets the rule must not silently discard a
// pending occurrence that is already due. When the re-interpreted grid still
// contains the due instant, it is preserved (the next tick fires it via
// catch-up); when the edit reschedules it away, the instant is recorded as
// missed/rescheduled_by_edit in the SAME transaction as the definition write.
func TestSchedulesEditDoesNotDiscardDueOccurrence(t *testing.T) {
	f := newSchedulesFixture(t)
	// Raw RRULE from 2020 so the grid contains past instants regardless of
	// when the test runs.
	_, body := f.do(t, f.emmaCookie, http.MethodPost, "/api/schedules",
		map[string]string{"recurrence": "DTSTART=20200101T060000;FREQ=DAILY", "message": "take meds", "timezone": "UTC"})
	if !strings.Contains(body, `"id":`) {
		t.Fatalf("create body: %s", body)
	}
	var sch store.Schedule
	if err := json.Unmarshal([]byte(body), &sch); err != nil {
		t.Fatalf("decode created schedule: %v (body: %s)", err, body)
	}
	if sch.ID == 0 {
		t.Fatalf("created schedule has no id (body: %s)", body)
	}
	id := "/api/schedules/" + strconv.FormatInt(sch.ID, 10)

	// Backdate the pending occurrence to a past on-grid instant, as if the
	// tick had not run yet.
	now := time.Now().UTC().Truncate(time.Second)
	six := time.Date(now.Year(), now.Month(), now.Day(), 6, 0, 0, 0, time.UTC)
	dueAt := six
	if !dueAt.Before(now) {
		dueAt = six.AddDate(0, 0, -1)
	}
	if err := f.db.SetScheduleNextFire(context.Background(), sch.ID, dueAt, "", now); err != nil {
		t.Fatalf("backdate next_fire_at: %v", err)
	}

	// Message-only edit: the due instant survives (it is on the
	// re-interpreted grid), so the next tick fires it instead of the edit
	// discarding it.
	if status, b := f.do(t, f.emmaCookie, http.MethodPatch, id, map[string]string{"message": "vitamins"}); status != http.StatusOK {
		t.Fatalf("message edit: status %d body %s", status, b)
	}
	got, err := f.db.GetSchedule(context.Background(), sch.ID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if !got.NextFireAt.Equal(dueAt) {
		t.Fatalf("due instant discarded by message edit: next_fire_at = %v, want %v", got.NextFireAt, dueAt)
	}
	if got.Message != "vitamins" {
		t.Fatalf("message not applied: %q", got.Message)
	}
	ledger, err := f.db.OccurrenceLedger(context.Background(), sch.ID)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if len(ledger.Rows) != 0 {
		t.Fatalf("message edit wrote ledger rows: %+v", ledger.Rows)
	}

	// Recurrence edit reschedules the due instant away: the ledger records
	// it honestly instead of letting it vanish.
	if status, b := f.do(t, f.emmaCookie, http.MethodPatch, id, map[string]string{"recurrence": "every mon at 9:00"}); status != http.StatusOK {
		t.Fatalf("recurrence edit: status %d body %s", status, b)
	}
	ledger, err = f.db.OccurrenceLedger(context.Background(), sch.ID)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if ledger.Counts["missed"] != 1 || len(ledger.Rows) != 1 {
		t.Fatalf("ledger counts = %v, rows = %d, want missed=1", ledger.Counts, len(ledger.Rows))
	}
	if !ledger.Rows[0].Occurrence.OccurrenceAt.Equal(dueAt) || ledger.Rows[0].Occurrence.SkipReason != "rescheduled_by_edit" {
		t.Fatalf("missed row = %+v, want %v/rescheduled_by_edit", ledger.Rows[0].Occurrence, dueAt)
	}
	got, err = f.db.GetSchedule(context.Background(), sch.ID)
	if err != nil {
		t.Fatalf("GetSchedule after recurrence edit: %v", err)
	}
	if !got.NextFireAt.After(now) {
		t.Fatalf("rescheduled next_fire_at = %v, want a future instant", got.NextFireAt)
	}
}

func TestSchedulesCancelRejectsCombinedDefinitionEdit(t *testing.T) {
	// Cancelling and editing the definition in one PATCH is rejected: the
	// cancelled ledger row is anchored at the pending occurrence instant,
	// and a definition edit would move (or consume) that instant — writing
	// the row against either value loses or falsifies the pending occurrence.
	f := newSchedulesFixture(t)
	_, body := f.do(t, f.emmaCookie, http.MethodPost, "/api/schedules",
		map[string]string{"recurrence": "every day at 6:00", "message": "take meds", "timezone": "UTC"})
	var sch store.Schedule
	if err := json.Unmarshal([]byte(body), &sch); err != nil {
		t.Fatalf("decode: %v (body: %s)", err, body)
	}
	id := "/api/schedules/" + strconv.FormatInt(sch.ID, 10)

	cases := []struct {
		name string
		body map[string]string
	}{
		{"message edit", map[string]string{"status": "cancelled", "message": "new meds"}},
		{"recurrence edit", map[string]string{"status": "cancelled", "recurrence": "every 2 days at 7:00"}},
		{"timezone edit", map[string]string{"status": "cancelled", "timezone": "America/Denver"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, respBody := f.do(t, f.emmaCookie, http.MethodPatch, id, tc.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d body = %s, want 400", status, respBody)
			}
			if !strings.Contains(respBody, "cancel") {
				t.Errorf("error body %q does not explain the rejection", respBody)
			}
		})
	}
	// The rejected PATCHes wrote nothing: the schedule is still active with
	// its original definition, and the ledger holds no cancelled row.
	got, err := f.db.GetSchedule(context.Background(), sch.ID)
	if err != nil {
		t.Fatalf("GetSchedule after rejected PATCHes: %v", err)
	}
	if got.Status != store.ScheduleStatusActive {
		t.Errorf("status = %q, want %q", got.Status, store.ScheduleStatusActive)
	}
	if got.Message != "take meds" {
		t.Errorf("message = %q, want the original definition", got.Message)
	}
	status, respBody := f.do(t, f.parentCookie, http.MethodGet, id+"/occurrences", nil)
	if status != http.StatusOK {
		t.Fatalf("ledger: status %d body %s", status, respBody)
	}
	var ledger store.OccurrenceLedger
	if err := json.Unmarshal([]byte(respBody), &ledger); err != nil {
		t.Fatalf("decode ledger: %v (body: %s)", err, respBody)
	}
	if ledger.Counts["cancelled"] != 0 {
		t.Errorf("cancelled rows = %d, want 0", ledger.Counts["cancelled"])
	}
}

// TestSchedulesEditAllowedOnExhaustedSchedule pins the reviewer fix: a
// schedule whose rule is exhausted (COUNT reached / UNTIL passed — status
// completed, next_fire_at at the fired terminal instant) still accepts
// harmless message/timezone edits. The edit persists against the existing
// terminal grid point; nothing is rescheduled or written to the ledger.
func TestSchedulesEditAllowedOnExhaustedSchedule(t *testing.T) {
	f := newSchedulesFixture(t)
	_, body := f.do(t, f.emmaCookie, http.MethodPost, "/api/schedules",
		map[string]string{"recurrence": "every day at 6:00", "message": "take meds", "timezone": "UTC"})
	var sch store.Schedule
	if err := json.Unmarshal([]byte(body), &sch); err != nil {
		t.Fatalf("decode: %v (body: %s)", err, body)
	}
	if sch.ID == 0 {
		t.Fatalf("created schedule has no id (body: %s)", body)
	}
	id := "/api/schedules/" + strconv.FormatInt(sch.ID, 10)

	// Simulate exhaustion the way fireSchedule leaves it: the stored rule
	// can no longer produce a future occurrence (COUNT=1 whose only grid
	// point is in the past), and the schedule sits completed at the fired
	// terminal instant.
	now := time.Now().UTC().Truncate(time.Second)
	firedAt := time.Date(2026, 1, 1, 6, 0, 0, 0, time.UTC)
	exhaustedRule := "DTSTART=20260101T060000;FREQ=DAILY;COUNT=1"
	patch := store.SchedulePatch{Definition: &store.ScheduleDefinition{
		Message: "take meds", Timezone: "UTC", Recurrence: exhaustedRule, NextFireAt: firedAt,
	}}
	if err := f.db.ApplySchedulePatch(context.Background(), sch.ID, patch, now); err != nil {
		t.Fatalf("install exhausted rule: %v", err)
	}
	if err := f.db.SetScheduleNextFire(context.Background(), sch.ID, firedAt, store.ScheduleStatusCompleted, now); err != nil {
		t.Fatalf("simulate exhaustion: %v", err)
	}

	// Message-only edit: applied, with the terminal grid point, recurrence,
	// and completed status untouched — and no ledger row written.
	if status, b := f.do(t, f.emmaCookie, http.MethodPatch, id, map[string]string{"message": "vitamins"}); status != http.StatusOK {
		t.Fatalf("message edit: status %d body %s", status, b)
	}
	got, err := f.db.GetSchedule(context.Background(), sch.ID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if got.Message != "vitamins" {
		t.Errorf("message = %q, want vitamins", got.Message)
	}
	if got.Status != store.ScheduleStatusCompleted {
		t.Errorf("status = %q, want completed", got.Status)
	}
	if !got.NextFireAt.Equal(firedAt) {
		t.Errorf("next_fire_at = %v, want the terminal instant %v", got.NextFireAt, firedAt)
	}
	if got.Recurrence != exhaustedRule {
		t.Errorf("recurrence changed by a message edit: %q", got.Recurrence)
	}
	ledger, err := f.db.OccurrenceLedger(context.Background(), sch.ID)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if len(ledger.Rows) != 0 {
		t.Errorf("message edit wrote ledger rows: %+v", ledger.Rows)
	}

	// Timezone-only edit: normalized and applied against the same terminal
	// grid point.
	if status, b := f.do(t, f.emmaCookie, http.MethodPatch, id, map[string]string{"timezone": "America/Denver"}); status != http.StatusOK {
		t.Fatalf("timezone edit: status %d body %s", status, b)
	}
	got, err = f.db.GetSchedule(context.Background(), sch.ID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if got.Timezone != "America/Denver" {
		t.Errorf("timezone = %q, want America/Denver", got.Timezone)
	}
	if !got.NextFireAt.Equal(firedAt) {
		t.Errorf("next_fire_at = %v, want the terminal instant %v", got.NextFireAt, firedAt)
	}
}

func TestSchedulesConfirmationEchoesTimezoneAndLocalFireTime(t *testing.T) {
	f := newSchedulesFixture(t)
	status, body := f.do(t, f.emmaCookie, http.MethodPost, "/api/schedules",
		map[string]string{"recurrence": "every day at 6:00", "message": "take meds", "timezone": "America/New_York"})
	if status != http.StatusOK {
		t.Fatalf("create: status %d body %s", status, body)
	}
	var created struct {
		ID              int64  `json:"id"`
		Timezone        string `json:"timezone"`
		NextFireAt      string `json:"next_fire_at"`
		NextFireAtLocal string `json:"next_fire_at_local"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatalf("decode create body %q: %v", body, err)
	}
	if created.Timezone != "America/New_York" {
		t.Errorf("timezone = %q, want America/New_York", created.Timezone)
	}
	if created.NextFireAt == "" {
		t.Errorf("next_fire_at missing from %q", body)
	}
	if created.NextFireAtLocal == "" {
		t.Fatalf("next_fire_at_local missing from %q", body)
	}
	if _, err := time.Parse(time.RFC3339, created.NextFireAtLocal); err != nil {
		t.Errorf("next_fire_at_local %q is not RFC3339: %v", created.NextFireAtLocal, err)
	}
	// The local echo is the same instant as next_fire_at, rendered in the
	// schedule's own zone (both parse to one UTC instant).
	utc, err := time.Parse(time.RFC3339, created.NextFireAt)
	if err != nil {
		t.Fatalf("next_fire_at %q: %v", created.NextFireAt, err)
	}
	local, err := time.Parse(time.RFC3339, created.NextFireAtLocal)
	if err != nil {
		t.Fatalf("next_fire_at_local %q: %v", created.NextFireAtLocal, err)
	}
	if !utc.Equal(local) {
		t.Errorf("next_fire_at (%v) and next_fire_at_local (%v) disagree", utc, local)
	}

	// The update confirmation carries the same truthful echo.
	status, body = f.do(t, f.emmaCookie, http.MethodPatch, "/api/schedules/"+strconv.FormatInt(created.ID, 10),
		map[string]string{"message": "take meds + water"})
	if status != http.StatusOK {
		t.Fatalf("update: status %d body %s", status, body)
	}
	var updated struct {
		NextFireAtLocal string `json:"next_fire_at_local"`
		Timezone        string `json:"timezone"`
	}
	if err := json.Unmarshal([]byte(body), &updated); err != nil {
		t.Fatalf("decode update body %q: %v", body, err)
	}
	if updated.Timezone != "America/New_York" || updated.NextFireAtLocal == "" {
		t.Errorf("update echo = %+v (body %q)", updated, body)
	}
}
