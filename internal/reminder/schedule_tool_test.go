package reminder

// Table-driven tests for builtin__add_recurring_reminder (design P1-D):
// rule normalization (phrase, bound, raw RRULE, rejection cases), timezone
// resolution, and the wrapper's role/delivery-target gating.

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/identity"
	"github.com/famclaw/famclaw/internal/store"
)

func newToolTestDB(t *testing.T) *store.DB {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestCreateRecurringSchedule(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name        string
		recurrence  string
		bound       string
		timezone    string
		wantErr     string
		wantRuleHas []string
		wantNext    string // RFC3339; "" = don't assert
		wantTZ      string
	}{
		{
			// now = 12:00Z = 05:00 in Denver (MST, UTC-7), so today's 06:00
			// wall clock is still in the future: 13:00Z.
			name: "daily phrase in named zone", recurrence: "every day at 6:00", timezone: "America/Denver",
			wantRuleHas: []string{"FREQ=DAILY"}, wantNext: "2026-12-11T13:00:00Z", wantTZ: "America/Denver",
		},
		{
			name: "interval phrase", recurrence: "every 2 days at 7:00", timezone: "UTC",
			wantRuleHas: []string{"FREQ=DAILY", "INTERVAL=2"}, wantNext: "2026-12-13T07:00:00Z", wantTZ: "UTC",
		},
		{
			name: "count bound", recurrence: "every day at 6:00", bound: "for 3 times", timezone: "UTC",
			wantRuleHas: []string{"COUNT=3"}, wantNext: "2026-12-12T06:00:00Z", wantTZ: "UTC",
		},
		{
			name: "default timezone is Local", recurrence: "every day at 6:00", timezone: "",
			wantNext: "", wantTZ: "Local",
		},
		{
			name: "raw RRULE passes through", recurrence: "FREQ=WEEKLY;BYDAY=WE", timezone: "UTC",
			wantRuleHas: []string{"FREQ=WEEKLY", "BYDAY=WE"}, wantTZ: "UTC",
		},
		{name: "empty recurrence", recurrence: "  ", wantErr: "must not be empty"},
		{name: "bad phrase", recurrence: "sometimes at 5", wantErr: "must start with"},
		{name: "bad timezone", recurrence: "every day", timezone: "Not/AZone", wantErr: "invalid timezone"},
		{name: "bound with raw RRULE", recurrence: "FREQ=DAILY", bound: "for 3 times", wantErr: "bound is not supported"},
		{
			name: "exhausted rule", recurrence: "FREQ=DAILY;COUNT=1;DTSTART=20261210T060000", timezone: "UTC",
			wantErr: "no future occurrence",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := newToolTestDB(t)
			sch, err := CreateRecurringSchedule(context.Background(), db, "emma", "telegram", "emma-id", "", false, "emma",
				tt.recurrence, "take meds", tt.timezone, tt.bound, now)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("CreateRecurringSchedule: %v", err)
			}
			if sch.ID == 0 {
				t.Fatal("schedule ID not populated")
			}
			if sch.Timezone != tt.wantTZ {
				t.Errorf("timezone = %q, want %q", sch.Timezone, tt.wantTZ)
			}
			for _, frag := range tt.wantRuleHas {
				if !strings.Contains(sch.Recurrence, frag) {
					t.Errorf("rule %q lacks %q", sch.Recurrence, frag)
				}
			}
			if tt.wantNext != "" && sch.NextFireAt.UTC().Format(time.RFC3339) != tt.wantNext {
				t.Errorf("next_fire_at = %s, want %s", sch.NextFireAt.UTC().Format(time.RFC3339), tt.wantNext)
			}
			// The stored row must round-trip through GetSchedule.
			got, err := db.GetSchedule(context.Background(), sch.ID)
			if err != nil {
				t.Fatalf("GetSchedule: %v", err)
			}
			if got.Recurrence != sch.Recurrence || !got.NextFireAt.Equal(sch.NextFireAt) {
				t.Errorf("stored row = %+v", got)
			}
		})
	}
}

func TestCreateRecurringScheduleEmptyMessage(t *testing.T) {
	db := newToolTestDB(t)
	_, err := CreateRecurringSchedule(context.Background(), db, "emma", "telegram", "emma-id", "", false, "emma",
		"every day at 6:00", "   ", "UTC", "", time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC))
	if err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("err = %v, want message-empty error", err)
	}
}

// TestCreateRecurringScheduleStoreFailureSentinel pins the error contract
// HTTP callers rely on: a persistence failure is tagged with
// ErrScheduleStore (so the web layer answers a generic 500 instead of
// echoing driver detail), while validation failures stay untagged 400s.
func TestCreateRecurringScheduleStoreFailureSentinel(t *testing.T) {
	db := newToolTestDB(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	if err := db.Close(); err != nil {
		t.Fatalf("closing db: %v", err)
	}
	_, err := CreateRecurringSchedule(context.Background(), db, "emma", "telegram", "emma-id", "", false, "emma",
		"every day at 6:00", "take meds", "UTC", "", now)
	if err == nil {
		t.Fatal("CreateRecurringSchedule on closed db = nil error, want store failure")
	}
	if !errors.Is(err, ErrScheduleStore) {
		t.Fatalf("err = %v, want it to match ErrScheduleStore", err)
	}

	// Validation failures must NOT carry the store sentinel.
	db2 := newToolTestDB(t)
	_, err = CreateRecurringSchedule(context.Background(), db2, "emma", "telegram", "emma-id", "", false, "emma",
		"sometimes at 5", "take meds", "UTC", "", now)
	if err == nil {
		t.Fatal("CreateRecurringSchedule with bad phrase = nil error, want validation error")
	}
	if errors.Is(err, ErrScheduleStore) {
		t.Fatalf("validation err = %v, must not match ErrScheduleStore", err)
	}
}

func TestHandleAddRecurringReminderWrapper(t *testing.T) {
	cfg := &config.Config{Users: []config.UserConfig{
		{Name: "parent", Role: "parent"},
		{Name: "emma", DisplayName: "Emma", Role: "child", AgeGroup: "age_13_17"},
	}}
	parentUser := &config.UserConfig{Name: "parent", Role: "parent"}
	childUser := &config.UserConfig{Name: "emma", Role: "child"}

	t.Run("self creation echoes the schedule", func(t *testing.T) {
		db := newToolTestDB(t)
		out, err := HandleAddRecurringReminder(context.Background(), db, cfg, childUser, "telegram", "emma-id", "", false,
			"every day at 6:00", "take meds", "UTC", "", "")
		if err != nil {
			t.Fatalf("HandleAddRecurringReminder: %v", err)
		}
		var res map[string]any
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("unmarshal %q: %v", out, err)
		}
		if res["for_user"] != "emma" || res["status"] != "active" {
			t.Errorf("result = %v", res)
		}
		if res["schedule_id"] == nil {
			t.Errorf("schedule_id missing from %v", res)
		}
	})

	t.Run("child cannot create for another user", func(t *testing.T) {
		db := newToolTestDB(t)
		_, err := HandleAddRecurringReminder(context.Background(), db, cfg, childUser, "telegram", "emma-id", "", false,
			"every day at 6:00", "m", "UTC", "", "parent")
		if err == nil || !strings.Contains(err.Error(), "only parents") {
			t.Fatalf("err = %v, want parent-only error", err)
		}
	})

	t.Run("parent for unlinked target is an honest error", func(t *testing.T) {
		db := newToolTestDB(t)
		_, err := HandleAddRecurringReminder(context.Background(), db, cfg, parentUser, "telegram", "parent-id", "", false,
			"every day at 6:00", "m", "UTC", "", "emma")
		if err == nil || !strings.Contains(err.Error(), "no linked gateway account") {
			t.Fatalf("err = %v, want unlinked-target error", err)
		}
	})

	t.Run("parent for unconfigured name", func(t *testing.T) {
		db := newToolTestDB(t)
		_, err := HandleAddRecurringReminder(context.Background(), db, cfg, parentUser, "telegram", "parent-id", "", false,
			"every day at 6:00", "m", "UTC", "", "nobody")
		if err == nil || !strings.Contains(err.Error(), "not a configured family member") {
			t.Fatalf("err = %v, want unconfigured-name error", err)
		}
	})

	t.Run("parent for linked target delivers there", func(t *testing.T) {
		db := newToolTestDB(t)
		ids := identity.NewStore(db)
		if err := ids.LinkAccount("emma", "telegram", "emma-id"); err != nil {
			t.Fatalf("LinkAccount: %v", err)
		}
		out, err := HandleAddRecurringReminder(context.Background(), db, cfg, parentUser, "telegram", "parent-id", "", false,
			"every day at 6:00", "take meds", "UTC", "", "Emma")
		if err != nil {
			t.Fatalf("HandleAddRecurringReminder: %v", err)
		}
		var res map[string]any
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("unmarshal %q: %v", out, err)
		}
		if res["for_user"] != "emma" {
			t.Errorf("for_user = %v, want canonical emma", res["for_user"])
		}
		schs, err := db.ListSchedules(context.Background(), "emma", nil)
		if err != nil || len(schs) != 1 {
			t.Fatalf("ListSchedules = %v, %v", schs, err)
		}
		if schs[0].Gateway != "telegram" || schs[0].ExternalID != "emma-id" {
			t.Errorf("delivery target = %q/%q", schs[0].Gateway, schs[0].ExternalID)
		}
	})
}
