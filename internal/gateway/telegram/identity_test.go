package telegram

import (
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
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

// TestResolveIdentityLogsAPIRejection covers the review finding that the
// HTTP-200-ok=false branch of getMe logged a nil error ("%!v(<nil>)"),
// hiding the real reason (e.g. a revoked token) for the one branch that
// silently disables group mention gating.
func TestResolveIdentityLogsAPIRejection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":false,"error_code":401,"description":"Bot was revoked"}`))
	}))
	defer srv.Close()

	b := NewWithEndpoint("tok", srv.URL)

	var buf strings.Builder
	prevOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prevOut) })

	b.resolveIdentity(context.Background())
	if b.botUsername != "" || b.botID != 0 {
		t.Fatalf("identity resolved despite ok=false: username=%q id=%d", b.botUsername, b.botID)
	}
	out := buf.String()
	if strings.Contains(out, "<nil>") {
		t.Errorf("log carries a nil placeholder instead of the reason: %q", out)
	}
	if !strings.Contains(out, "Bot was revoked") {
		t.Errorf("log does not carry the API's rejection reason: %q", out)
	}
}

// TestResolveIdentityRedactsTokenOnMalformedEndpoint covers the review
// finding that the http.NewRequestWithContext error branch logged a
// *url.Error verbatim — its message embeds the full request URL, so a
// mis-configured endpoint (e.g. containing a space) wrote the live bot
// token to stderr.
func TestResolveIdentityRedactsTokenOnMalformedEndpoint(t *testing.T) {
	const token = "123456:AAH-secret-token-value"

	b := NewWithEndpoint(token, "https://exa mple.invalid")

	var buf strings.Builder
	prevOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prevOut) })

	b.resolveIdentity(context.Background())
	if b.botUsername != "" || b.botID != 0 {
		t.Fatalf("identity resolved despite malformed endpoint: username=%q id=%d", b.botUsername, b.botID)
	}
	out := buf.String()
	if !strings.Contains(out, "getMe request") {
		t.Fatalf("expected the request-build failure to be logged, got: %q", out)
	}
	if strings.Contains(out, token) {
		t.Errorf("bot token leaked to log via malformed-endpoint error: %q", out)
	}
}
