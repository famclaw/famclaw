package telegram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// TestEnsureIdentityRetriesAfterStartupFailure covers the review finding
// that a failed startup getMe left mention detection off for the whole
// process lifetime: the first group message retries lazily (throttled),
// and once resolved no further retries happen.
func TestEnsureIdentityRetriesAfterStartupFailure(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"id":42,"username":"fambot"}}`))
	}))
	defer srv.Close()

	b := NewWithEndpoint("tok", srv.URL)
	ctx := context.Background()

	// Startup-style failure leaves identity unresolved.
	b.ensureIdentity(ctx)
	if b.botUsername != "" || b.botID != 0 {
		t.Fatalf("identity resolved despite failing getMe: %+v", b)
	}

	// Throttled: an immediate second attempt must not hit the server.
	b.ensureIdentity(ctx)
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("throttle not respected, getMe called %d times", got)
	}

	// After the interval elapses the retry succeeds.
	b.lastGetMeRetry = time.Time{}
	b.ensureIdentity(ctx)
	if b.botUsername != "fambot" || b.botID != 42 {
		t.Fatalf("retry did not resolve identity: username=%q id=%d", b.botUsername, b.botID)
	}

	// Resolved identity never retries again.
	b.ensureIdentity(ctx)
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("resolved identity retried getMe, calls=%d", got)
	}
}
