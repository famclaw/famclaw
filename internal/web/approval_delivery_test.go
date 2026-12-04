package web

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/identity"
	"github.com/famclaw/famclaw/internal/notify"
	"github.com/famclaw/famclaw/internal/store"
)

// TestRequestApprovalDeliveryStatus is a table-driven test that verifies
// requestApproval returns a distinct delivery status for each outcome:
// storage failure, notification failure, success, and idempotent repeat.
func TestRequestApprovalDeliveryStatus(t *testing.T) {
	for _, tc := range []struct {
		name          string
		storeErr      bool
		notifyErr     error
		wantStatus    ApprovalDeliveryStatus
		wantNotifyCnt int
	}{
		{
			name:          "success: stored and notified",
			storeErr:      false,
			notifyErr:     nil,
			wantStatus:    ApprovalDeliveryDelivered,
			wantNotifyCnt: 1,
		},
		{
			name:          "notification failure: stored but parent not reached",
			storeErr:      false,
			notifyErr:     errors.New("gateway timeout"),
			wantStatus:    ApprovalDeliveryFailed,
			wantNotifyCnt: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })

			cfg := &config.Config{
				Users: []config.UserConfig{
					{Name: "parent", Role: "parent"},
					{Name: "emma", DisplayName: "Emma", Role: "child", AgeGroup: "age_8_12"},
				},
			}
			ids := identity.NewStore(db)
			if err := ids.LinkAccount("parent", "telegram", "parent-id"); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			notifyCount := 0
			notifyErr := tc.notifyErr
			notifier := notify.NewMultiNotifier(cfg, ids, func(ctx context.Context, _, _, _ string) error {
				mu.Lock()
				notifyCount++
				mu.Unlock()
				return notifyErr
			})

			lifetime, cancel := context.WithCancel(context.Background())
			defer cancel()
			s := NewServer(lifetime, cfg, "", db, nil, nil, ids, nil, nil, notifier, nil, nil, nil)

			user := &cfg.Users[1]
			ctx := context.Background()
			status, err := s.requestApproval(ctx, user, "social_media", "can I use instagram")

			if tc.storeErr {
				if err == nil {
					t.Fatal("expected storage error, got nil")
				}
				if status != ApprovalDeliveryStoreError {
					t.Fatalf("status = %q, want %q", status, ApprovalDeliveryStoreError)
				}
				return
			}

			if err != nil && status == ApprovalDeliveryDelivered {
				t.Fatalf("unexpected error on delivered status: %v", err)
			}
			if status != tc.wantStatus {
				t.Fatalf("status = %q, want %q (err=%v)", status, tc.wantStatus, err)
			}
			mu.Lock()
			if notifyCount != tc.wantNotifyCnt {
				t.Fatalf("notify called %d times, want %d", notifyCount, tc.wantNotifyCnt)
			}
			mu.Unlock()
		})
	}
}

// TestNewApprovalID guards the same-category race from PR review: two
// request_approval events that share a category (e.g. two social-media
// messages) must each carry a distinct approval_id so the web client's
// pending-bubble Map can match each approval_delivery to its own bubble.
func TestNewApprovalID(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
	}{
		{name: "two same-category approvals", n: 2},
		{name: "burst of in-flight approvals", n: 512},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(map[string]struct{}, tc.n)
			for i := 0; i < tc.n; i++ {
				id := newApprovalID()
				if id == "" {
					t.Fatalf("newApprovalID() = empty string, want non-empty id")
				}
				if _, dup := seen[id]; dup {
					t.Fatalf("newApprovalID() returned duplicate id %q within %d calls", id, tc.n)
				}
				seen[id] = struct{}{}
			}
		})
	}
}

// TestRequestApprovalRepeatRecoversMissedNotification verifies that a repeat
// request after a notification failure retries the send without duplicating
// an already-delivered notification.
func TestRequestApprovalRepeatRecoversMissedNotification(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	cfg := &config.Config{
		Users: []config.UserConfig{
			{Name: "parent", Role: "parent"},
			{Name: "emma", DisplayName: "Emma", Role: "child", AgeGroup: "age_8_12"},
		},
	}
	ids := identity.NewStore(db)
	if err := ids.LinkAccount("parent", "telegram", "parent-id"); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	notifyCount := 0
	notifyErr := errors.New("transient gateway failure")
	notifier := notify.NewMultiNotifier(cfg, ids, func(ctx context.Context, _, _, _ string) error {
		mu.Lock()
		notifyCount++
		defer mu.Unlock()
		return notifyErr
	})

	lifetime, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewServer(lifetime, cfg, "", db, nil, nil, ids, nil, nil, notifier, nil, nil, nil)
	user := &cfg.Users[1]
	ctx := context.Background()

	// First attempt: notification fails.
	status, _ := s.requestApproval(ctx, user, "social_media", "can I use instagram")
	if status != ApprovalDeliveryFailed {
		t.Fatalf("first attempt: status = %q, want %q", status, ApprovalDeliveryFailed)
	}
	mu.Lock()
	if notifyCount != 1 {
		t.Fatalf("first attempt: notify called %d times, want 1", notifyCount)
	}
	mu.Unlock()

	// Simulate gateway recovery.
	mu.Lock()
	notifyErr = nil
	mu.Unlock()

	// Repeat: should recover the missed notification.
	status, _ = s.requestApproval(ctx, user, "social_media", "can I use instagram")
	if status != ApprovalDeliveryDelivered {
		t.Fatalf("repeat attempt: status = %q, want %q", status, ApprovalDeliveryDelivered)
	}
	mu.Lock()
	if notifyCount != 2 {
		t.Fatalf("repeat attempt: notify called %d times total, want 2 (1 failed + 1 recovered)", notifyCount)
	}
	mu.Unlock()

	// Third attempt: notification was already delivered, must NOT duplicate.
	status, _ = s.requestApproval(ctx, user, "social_media", "can I use instagram")
	if status != ApprovalDeliveryDelivered {
		t.Fatalf("third attempt: status = %q, want %q (idempotent)", status, ApprovalDeliveryDelivered)
	}
	mu.Lock()
	if notifyCount != 2 {
		t.Fatalf("third attempt: notify called %d times total, want 2 (no duplicate)", notifyCount)
	}
	mu.Unlock()
}

// TestRequestApprovalStorageFailure verifies that when the DB upsert fails,
// the status is store_error and no notification is attempted.
func TestRequestApprovalStorageFailure(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	cfg := &config.Config{
		Users: []config.UserConfig{
			{Name: "parent", Role: "parent"},
			{Name: "emma", DisplayName: "Emma", Role: "child", AgeGroup: "age_8_12"},
		},
	}
	ids := identity.NewStore(db)
	if err := ids.LinkAccount("parent", "telegram", "parent-id"); err != nil {
		t.Fatal(err)
	}

	notifyCount := 0
	notifier := notify.NewMultiNotifier(cfg, ids, func(ctx context.Context, _, _, _ string) error {
		notifyCount++
		return nil
	})

	lifetime, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewServer(lifetime, cfg, "", db, nil, nil, ids, nil, nil, notifier, nil, nil, nil)

	user := &cfg.Users[1]
	// Use a cancelled context to force the DB upsert to fail.
	ctx, ctxCancel := context.WithCancel(context.Background())
	ctxCancel()

	status, err := s.requestApproval(ctx, user, "violence", "why is the sky blue")
	if status != ApprovalDeliveryStoreError {
		t.Fatalf("status = %q, want %q (err=%v)", status, ApprovalDeliveryStoreError, err)
	}
	if err == nil {
		t.Fatal("expected an error on storage failure")
	}
	if notifyCount != 0 {
		t.Fatalf("notify called %d times, want 0 (no notification on store error)", notifyCount)
	}
}
