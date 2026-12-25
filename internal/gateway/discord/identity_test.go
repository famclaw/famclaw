package discord

import (
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// TestEnsureIdentityLazyResolution covers the review finding that Discord
// mention gating read s.State.User.ID directly: when session state was not
// populated (ready handler not yet run, session resume), every group message
// saw an empty bot ID and gating stayed silently dead until restart. The
// lazy /users/@me fallback must resolve the ID, cache it, and honor the
// retry throttle on failure.
func TestEnsureIdentityLazyResolution(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"4242","username":"fambot"}`))
	}))
	defer srv.Close()

	prev := discordgo.EndpointUsers
	discordgo.EndpointUsers = srv.URL + "/users/"
	t.Cleanup(func() { discordgo.EndpointUsers = prev })

	sess, err := discordgo.New("Bot tok")
	if err != nil {
		t.Fatalf("discordgo.New: %v", err)
	}
	b := NewWithSandbox("tok", t.TempDir(), "conversation")
	ctx := context.Background()

	// State not populated: first attempt fails server-side, identity stays
	// unresolved and the attempt is throttled.
	if got := b.ensureIdentity(ctx, sess); got != "" {
		t.Fatalf("expected empty botID despite failing getMe, got %q", got)
	}
	if got := b.ensureIdentity(ctx, sess); got != "" {
		t.Fatalf("throttle not respected: second immediate call resolved %q", got)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("throttled call hit server %d times, want 1", n)
	}

	// After the interval elapses the retry succeeds and is cached.
	b.lastIDRetry = time.Time{}
	if got := b.ensureIdentity(ctx, sess); got != "4242" {
		t.Fatalf("lazy resolution failed, got %q", got)
	}
	if got := b.ensureIdentity(ctx, sess); got != "4242" {
		t.Fatalf("cached botID lost, got %q", got)
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("resolved identity re-hit server: calls=%d, want 2", n)
	}

	// Populated READY state wins over the lazy path without any REST call.
	sess.State.User = &discordgo.User{ID: "state-id"}
	if got := b.ensureIdentity(ctx, sess); got != "state-id" {
		t.Fatalf("state identity not preferred, got %q", got)
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("state-preferred path hit server: calls=%d, want 2", n)
	}
}

// TestEnsureIdentityLogsRejection covers the companion finding that a failed
// lazy resolution logged a bare nil/empty error, hiding the reason group
// mention gating was disabled.
func TestEnsureIdentityLogsRejection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"401: Unauthorized"}`))
	}))
	defer srv.Close()

	prev := discordgo.EndpointUsers
	discordgo.EndpointUsers = srv.URL + "/users/"
	t.Cleanup(func() { discordgo.EndpointUsers = prev })

	sess, err := discordgo.New("Bot tok")
	if err != nil {
		t.Fatalf("discordgo.New: %v", err)
	}
	b := NewWithSandbox("tok", t.TempDir(), "conversation")

	var buf strings.Builder
	prevOut := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prevOut) })

	if got := b.ensureIdentity(context.Background(), sess); got != "" {
		t.Fatalf("expected empty botID on 401, got %q", got)
	}
	out := buf.String()
	if !strings.Contains(out, "401") {
		t.Errorf("log does not carry the API rejection reason: %q", out)
	}
	if strings.Contains(out, "<nil>") {
		t.Errorf("log carries a nil placeholder instead of the reason: %q", out)
	}
}
