package reminder

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/store"
)

// --- delivery-outcome truthfulness ---

// TestDispatchOutcomeTruthfulness pins the terminal outcome for each failure
// class of an outbound reminder dispatch:
//   - a missing sender (gateway not running/configured) keeps the same
//     bounded delivery-attempt window as a transient failure (a sender can
//     appear later — startup ordering, config reload), and only when that
//     window exhausts does the reminder terminalize — with the explicit
//     "no_sender" reason, never the misleading "retries_exhausted", never
//     delivered;
//   - an unreachable target with a working sender keeps the bounded transient
//     retry and terminalizes as "retries_exhausted";
//   - a dead chat (gateway.ErrInvalidChat) terminalizes immediately as
//     "invalid_chat".
//
// In every case the reminder must end in a truthful undelivered state, the
// content must be recorded exactly once, and the fallback notice must name
// the real reason without leaking the raw platform error.
func TestDispatchOutcomeTruthfulness(t *testing.T) {
	cases := []struct {
		name string
		// sender wiring
		registered bool
		senderErr  error
		// expectations
		wantState     string
		wantReason    string
		wantAttempts  int
		wantNoticeSub []string
	}{
		{
			name:         "missing sender terminalizes with explicit reason after the bounded window",
			registered:   false,
			wantState:    store.ReminderStateUndelivered,
			wantReason:   ReasonNoSender,
			wantAttempts: MaxDeliveryAttempts,
			wantNoticeSub: []string{
				"take out the trash", "kid", "no connection to discord",
			},
		},
		{
			name:         "unreachable sender retries are bounded then terminalized",
			registered:   true,
			senderErr:    errors.New("unknown channel"),
			wantState:    store.ReminderStateUndelivered,
			wantReason:   ReasonRetriesExhausted,
			wantAttempts: MaxDeliveryAttempts,
			wantNoticeSub: []string{
				"take out the trash", "kid", "attempts",
			},
		},
		{
			name:         "dead chat terminalizes immediately",
			registered:   true,
			senderErr:    gateway.ErrInvalidChat,
			wantState:    store.ReminderStateUndelivered,
			wantReason:   ReasonInvalidChat,
			wantAttempts: 0,
			wantNoticeSub: []string{
				"take out the trash", "kid", "no longer exists",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newMockDB()
			clock := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
			dispatcher := NewDispatcher()
			if tc.registered {
				dispatcher.RegisterSender("discord", &errSender{err: tc.senderErr})
			}
			fb := &mockFallback{}
			us := &mockUndelivered{}
			s := NewScheduler(db, dispatcher, 10*time.Millisecond)
			s.SetClock(func() time.Time { return clock })
			s.SetFallback(fb)
			s.SetUndeliveredStore(us)

			ctx := context.Background()
			if err := db.CreateReminder(ctx, &store.Reminder{
				UserName: "kid", Gateway: "discord", ExternalID: "chan-1",
				Message: "take out the trash", DueAt: clock.Add(-time.Minute),
			}); err != nil {
				t.Fatalf("create reminder: %v", err)
			}

			// Drive ticks until the reminder leaves the pending state, bounded
			// so a regression that never terminalizes fails the test instead
			// of hanging.
			var ticks int
			for {
				s.processDue(ctx)
				ticks++
				pending, _ := db.GetPendingReminders(ctx)
				if len(pending) == 0 {
					break
				}
				if ticks > MaxDeliveryAttempts+MaxTerminalAttempts+2 {
					t.Fatalf("reminder never reached a terminal state after %d ticks", ticks)
				}
			}

			if got := db.deliveryAttempts[1]; got != tc.wantAttempts {
				t.Errorf("delivery attempts = %d, want %d", got, tc.wantAttempts)
			}
			for _, r := range db.reminders {
				if r.ID != 1 {
					continue
				}
				if r.DeliveryState != tc.wantState {
					t.Errorf("delivery_state = %q, want %q", r.DeliveryState, tc.wantState)
				}
				if r.DeliveryState == store.ReminderStateDelivered {
					t.Fatalf("reminder marked delivered although nothing was sent")
				}
				if r.UndeliveredReason != tc.wantReason {
					t.Errorf("undelivered_reason = %q, want %q", r.UndeliveredReason, tc.wantReason)
				}
			}
			recs := us.get()
			if len(recs) != 1 {
				t.Fatalf("undelivered records = %d, want 1 (content recorded exactly once)", len(recs))
			}
			if recs[0].Reason != tc.wantReason {
				t.Errorf("recorded reason = %q, want %q", recs[0].Reason, tc.wantReason)
			}
			if recs[0].Message != "take out the trash" {
				t.Errorf("recorded message = %q, want the reminder content", recs[0].Message)
			}
			if fb.attemptsCount() != 1 {
				t.Errorf("fallback notices = %d, want exactly 1", fb.attemptsCount())
			}
			sent := fb.getSent()
			if len(sent) == 1 {
				for _, sub := range tc.wantNoticeSub {
					if !strings.Contains(sent[0].text, sub) {
						t.Errorf("fallback notice %q should contain %q", sent[0].text, sub)
					}
				}
				if strings.Contains(sent[0].text, "unknown channel") {
					t.Errorf("fallback notice must not leak the raw platform error: %q", sent[0].text)
				}
			}
		})
	}
}

// TestNoSenderRecoveryWindow pins the reviewer-required invariant: a missing
// sender is treated as a transient condition within the bounded delivery
// window, so a sender that appears LATE (gateway startup ordering, config
// reload) still delivers the reminder — no undelivered record, no false
// terminalization.
func TestNoSenderRecoveryWindow(t *testing.T) {
	db := newMockDB()
	clock := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
	dispatcher := NewDispatcher() // no sender yet
	ms := &mockSender{}
	us := &mockUndelivered{}
	s := NewScheduler(db, dispatcher, 10*time.Millisecond)
	s.SetClock(func() time.Time { return clock })
	s.SetUndeliveredStore(us)

	ctx := context.Background()
	if err := db.CreateReminder(ctx, &store.Reminder{
		UserName: "kid", Gateway: "discord", ExternalID: "chan-1",
		Message: "late sender", DueAt: clock.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("create reminder: %v", err)
	}

	// First tick: no sender — must stay pending (window open).
	s.processDue(ctx)
	if got := db.deliveryAttempts[1]; got != 1 {
		t.Fatalf("delivery attempts after first no-sender tick = %d, want 1", got)
	}
	if r := db.reminders[0]; r.DeliveryState != store.ReminderStatePending {
		t.Fatalf("delivery_state = %q, want pending (window must stay open)", r.DeliveryState)
	}

	// Sender registers a moment later; the next tick delivers.
	dispatcher.RegisterSender("discord", ms)
	s.processDue(ctx)

	if len(ms.getSent()) != 1 {
		t.Fatalf("sent = %v, want the reminder delivered once the sender appeared", ms.getSent())
	}
	if r := db.reminders[0]; r.DeliveryState != store.ReminderStateDelivered {
		t.Errorf("delivery_state = %q, want delivered", r.DeliveryState)
	}
	if got := len(us.get()); got != 0 {
		t.Errorf("undelivered records = %d, want 0 (recovered within the window)", got)
	}
}

// TestRestartRecovery covers what a process restart owes a reminder:
//   - a reminder that came due while the service was down is delivered by
//     ReschedulePending (not left pending forever);
//   - a reminder parked in undelivered_retry by the PREVIOUS process is
//     resumed and terminalized truthfully — never marked delivered.
func TestRestartRecovery(t *testing.T) {
	t.Run("pending reminder that came due during downtime is delivered on restart", func(t *testing.T) {
		db := newMockDB()
		clock := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
		ctx := context.Background()
		if err := db.CreateReminder(ctx, &store.Reminder{
			UserName: "kid", Gateway: "telegram", ExternalID: "42",
			Message: "while you were away", DueAt: clock.Add(-time.Hour),
		}); err != nil {
			t.Fatalf("create reminder: %v", err)
		}

		// Fresh process: sender registered, recovery pass runs.
		dispatcher := NewDispatcher()
		ms := &mockSender{}
		dispatcher.RegisterSender("telegram", ms)
		s := NewScheduler(db, dispatcher, 10*time.Millisecond)
		s.SetClock(func() time.Time { return clock })
		s.ReschedulePending(ctx)

		if len(ms.getSent()) != 1 {
			t.Fatalf("sent = %v, want the pending reminder delivered on restart", ms.getSent())
		}
		for _, r := range db.reminders {
			if r.DeliveryState != store.ReminderStateDelivered || r.UndeliveredReason != "" {
				t.Errorf("reminder state = %q/%q, want delivered with no undelivered reason",
					r.DeliveryState, r.UndeliveredReason)
			}
		}
	})

	t.Run("undelivered_retry parked by a previous process is terminalized, never delivered", func(t *testing.T) {
		db := newMockDB()
		clock := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)
		ctx := context.Background()
		if err := db.CreateReminder(ctx, &store.Reminder{
			UserName: "kid", Gateway: "discord", ExternalID: "chan-9",
			Message: "parked overnight", DueAt: clock.Add(-time.Hour),
		}); err != nil {
			t.Fatalf("create reminder: %v", err)
		}
		// Previous process parked it with the full terminal budget consumed
		// except the last step (TerminalAttempts == MaxTerminalAttempts-1...
		// the pass bumps to the budget then terminalizes).
		if err := db.BeginUndeliveredRetry(ctx, 1, ReasonRetriesExhausted); err != nil {
			t.Fatalf("BeginUndeliveredRetry: %v", err)
		}

		// Restart with NO sender for discord: the recovery pass must resolve
		// the parked reminder truthfully, not deliver it and not lose it.
		dispatcher := NewDispatcher()
		us := &mockUndelivered{}
		fb := &mockFallback{}
		s := NewScheduler(db, dispatcher, 10*time.Millisecond)
		s.SetClock(func() time.Time { return clock })
		s.SetUndeliveredStore(us)
		s.SetFallback(fb)
		s.ReschedulePending(ctx)

		if got := len(us.get()); got != 1 {
			t.Fatalf("undelivered records = %d, want the parked reminder recorded on restart", got)
		}
		for _, r := range db.reminders {
			if r.ID != 1 {
				continue
			}
			if r.DeliveryState == store.ReminderStateDelivered {
				t.Fatalf("parked reminder marked delivered; a never-delivered reminder must never be delivered")
			}
			if r.DeliveryState != store.ReminderStateUndelivered {
				t.Errorf("delivery_state = %q, want %q after the recovery pass", r.DeliveryState, store.ReminderStateUndelivered)
			}
		}
	})
}

// --- confirmation payload truthfulness (timezone + resolved fire time) ---

func TestConfirmationPayloadsCarryTimezoneAndFireTime(t *testing.T) {
	cases := []struct {
		name string
		tz   string
		// expectations on the tool payload
		wantTZField   string
		wantFireField string // "due_at" for one-shot, "next_fire_at_local" for recurring
	}{
		{name: "explicit IANA zone", tz: "America/New_York", wantTZField: "America/New_York", wantFireField: "next_fire_at_local"},
		{name: "UTC zone", tz: "UTC", wantTZField: "UTC", wantFireField: "next_fire_at_local"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := newToolTestDB(t)
			linkUser(t, db, "mom", "telegram", "mom-chat")
			cfg := parentCfg()
			out, err := HandleAddRecurringReminder(context.Background(), db, cfg, parentUser(),
				"telegram", "mom-chat", "", false,
				"every day at 6:00", "take meds", tc.tz, "", "")
			if err != nil {
				t.Fatalf("HandleAddRecurringReminder: %v", err)
			}
			var res map[string]any
			if err := json.Unmarshal([]byte(out), &res); err != nil {
				t.Fatalf("unmarshal %q: %v", out, err)
			}
			if res["timezone"] != tc.wantTZField {
				t.Errorf("timezone = %v, want %q", res["timezone"], tc.wantTZField)
			}
			if res["next_fire_at"] == nil || res["next_fire_at"] == "" {
				t.Errorf("next_fire_at missing from %v", res)
			}
			if res[tc.wantFireField] == nil || res[tc.wantFireField] == "" {
				t.Errorf("%s missing from %v", tc.wantFireField, res)
			}
			if s, _ := res[tc.wantFireField].(string); s != "" {
				if _, err := time.Parse(time.RFC3339, s); err != nil {
					t.Errorf("%s = %q is not RFC3339: %v", tc.wantFireField, s, err)
				}
			}
		})
	}

	t.Run("one-shot reminder payload names the zone and the resolved instant", func(t *testing.T) {
		t.Setenv("TZ", "America/New_York")
		db, closeDB := newTestDB(t)
		defer closeDB()
		linkUser(t, db, "kid", "telegram", "42")

		out, err := HandleAddReminder(context.Background(), db, childCfg(), childUser(),
			"telegram", "42", "", false,
			"tomorrow at 9:00", "brush teeth", "")
		if err != nil {
			t.Fatalf("HandleAddReminder: %v", err)
		}
		var res map[string]any
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("unmarshal %q: %v", out, err)
		}
		if res["timezone"] != "America/New_York" {
			t.Errorf("timezone = %v, want America/New_York (named from TZ)", res["timezone"])
		}
		if res["due_at"] == nil || res["due_at"] == "" {
			t.Fatalf("due_at missing from %v", res)
		}
		if _, err := time.Parse(time.RFC3339, res["due_at"].(string)); err != nil {
			t.Errorf("due_at = %v is not RFC3339: %v", res["due_at"], err)
		}
	})
}

// TestFireTimeEcho pins the wall-clock rendering used in confirmation
// payloads: RFC3339 in the schedule's own IANA zone, honest UTC fallback for
// an unloadable zone, empty string for a zero instant.
func TestFireTimeEcho(t *testing.T) {
	instant := time.Date(2026, 1, 15, 22, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		tz   string
		want string
	}{
		{name: "IANA zone renders local wall clock", tz: "America/New_York", want: "2026-01-15T17:00:00-05:00"},
		{name: "UTC renders Z", tz: "UTC", want: "2026-01-15T22:00:00Z"},
		// An unloadable zone has NO honest local rendering: the echo must be
		// omitted (empty) rather than contradicting the stored timezone name.
		{name: "unloadable zone omits the echo", tz: "Not/AZone", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := FireTimeEcho(instant, tc.tz); got != tc.want {
				t.Errorf("FireTimeEcho(%v, %q) = %q, want %q", instant, tc.tz, got, tc.want)
			}
		})
	}
	if got := FireTimeEcho(time.Time{}, "UTC"); got != "" {
		t.Errorf("zero instant = %q, want empty string", got)
	}
}

// TestTimezoneNameResolution pins the explicit-name resolution the
// confirmation payloads expose: a loadable TZ names the zone, an empty TZ is
// UTC, anything else stays honestly "Local".
func TestTimezoneNameResolution(t *testing.T) {
	cases := []struct {
		name string
		tz   *string // nil leaves TZ unset
		want string
	}{
		{name: "loadable TZ names the zone", tz: strPtr("America/New_York"), want: "America/New_York"},
		{name: "empty TZ means UTC", tz: strPtr(""), want: "UTC"},
		{name: "unloadable TZ stays Local", tz: strPtr("Not/AZone"), want: "Local"},
		{name: "unset TZ stays Local", tz: nil, want: "Local"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.tz == nil {
				if orig, ok := os.LookupEnv("TZ"); ok {
					t.Cleanup(func() { os.Setenv("TZ", orig) })
				} else {
					t.Cleanup(func() { os.Unsetenv("TZ") })
				}
				os.Unsetenv("TZ")
			} else {
				t.Setenv("TZ", *tc.tz)
			}
			got, err := TimezoneName("")
			if err != nil {
				t.Fatalf("TimezoneName: %v", err)
			}
			if got != tc.want {
				t.Errorf("TimezoneName(\"\") = %q, want %q", got, tc.want)
			}
		})
	}
}

func strPtr(s string) *string { return &s }
