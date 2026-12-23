package gateway

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/identity"
)

// msPtr is a helper for *int config fields.
func msPtr(v int) *int { return &v }

func disabledDebounce() *int { return msPtr(0) }

// manualDebounce replaces Router.afterFn with a deterministic scheduler:
// each scheduled callback is pushed to `scheduled` for the test to fire
// on demand — no sleeps, no real timers.
type manualDebounce struct {
	scheduled chan func()
}

func (m *manualDebounce) afterFn(d time.Duration, f func()) func() {
	m.scheduled <- f
	return func() {}
}

// nextFired blocks until a debounce callback has been scheduled.
func nextFired(t *testing.T, m *manualDebounce) func() {
	t.Helper()
	select {
	case f := <-m.scheduled:
		return f
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for debounce callback")
		return nil
	}
}

// handleAsync runs router.Handle in a goroutine and returns a channel
// that receives the reply.
func handleAsync(router *Router, msg Message) <-chan Reply {
	ch := make(chan Reply, 1)
	go func() { ch <- router.Handle(context.Background(), msg) }()
	return ch
}

func waitReply(t *testing.T, ch <-chan Reply, want string) Reply {
	t.Helper()
	select {
	case r := <-ch:
		if r.Text != want {
			t.Errorf("reply text = %q, want %q", r.Text, want)
		}
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reply")
		return Reply{}
	}
}

// recordingChat captures the text of every chatFn invocation in order.
type recordingChat struct {
	mu    sync.Mutex
	texts []string
}

func (rc *recordingChat) fn(ctx context.Context, user *config.UserConfig, text string, msgCtx MsgContext) (string, error) {
	rc.mu.Lock()
	rc.texts = append(rc.texts, text)
	rc.mu.Unlock()
	return "echo: " + text, nil
}

func (rc *recordingChat) all() []string {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	out := make([]string, len(rc.texts))
	copy(out, rc.texts)
	return out
}

func setupDebounceRouter(t *testing.T, windowMS int, rc *recordingChat) (*Router, *identity.Store, *manualDebounce) {
	t.Helper()
	router, identStore := setupRouter(t, rc.fn)
	router.cfg.Gateways.MessageDebounceMS = msPtr(windowMS)
	m := &manualDebounce{scheduled: make(chan func(), 8)}
	router.afterFn = m.afterFn
	return router, identStore, m
}

func TestDebounceSingleMessageDispatchesAfterWindow(t *testing.T) {
	rc := &recordingChat{}
	router, identStore, m := setupDebounceRouter(t, 2000, rc)
	identStore.LinkAccount("emma", "telegram", "emma-123")
	identStore.LinkAccount("lucas", "telegram", "lucas-123")

	replyCh := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "hello",
	})

	nextFired(t, m)() // window elapses with no follow-up

	waitReply(t, replyCh, "echo: hello")
	got := rc.all()
	if len(got) != 1 || got[0] != "hello" {
		t.Fatalf("chatFn calls = %v, want [hello]", got)
	}
}

func TestDebounceCoalescesConsecutiveMessages(t *testing.T) {
	rc := &recordingChat{}
	router, identStore, m := setupDebounceRouter(t, 2000, rc)
	identStore.LinkAccount("emma", "telegram", "emma-123")
	identStore.LinkAccount("lucas", "telegram", "lucas-123")

	first := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "hello",
	})
	nextFired(t, m) // first message opened the window
	second := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "and also one more thing",
	})
	nextFired(t, m)() // window elapses after the addendum

	waitReply(t, first, "echo: hello\nand also one more thing")
	waitReply(t, second, "") // joiner gets an empty ack
	got := rc.all()
	if len(got) != 1 || got[0] != "hello\nand also one more thing" {
		t.Fatalf("chatFn calls = %v, want one joined turn", got)
	}
}

func TestDebounceCrossUserIsolation(t *testing.T) {
	rc := &recordingChat{}
	router, identStore, m := setupDebounceRouter(t, 2000, rc)
	identStore.LinkAccount("emma", "telegram", "emma-123")
	identStore.LinkAccount("lucas", "telegram", "lucas-123")

	emma := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "emma msg",
	})
	lucas := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "lucas-123", Text: "lucas msg",
	})
	nextFired(t, m)()
	nextFired(t, m)()

	waitReply(t, emma, "echo: emma msg")
	waitReply(t, lucas, "echo: lucas msg")
	got := rc.all()
	if len(got) != 2 {
		t.Fatalf("chatFn calls = %v, want two separate turns", got)
	}
	for _, txt := range got {
		if txt == "emma msg\nlucas msg" || txt == "lucas msg\nemma msg" {
			t.Fatalf("cross-user coalescing must never happen, got %q", txt)
		}
	}
}

func TestDebounceCrossChannelIsolation(t *testing.T) {
	rc := &recordingChat{}
	router, identStore, m := setupDebounceRouter(t, 2000, rc)
	identStore.LinkAccount("emma", "telegram", "emma-123")
	identStore.LinkAccount("lucas", "telegram", "lucas-123")

	dm := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "dm msg",
	})
	group := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", GroupID: "grp-1", Text: "group msg",
	})
	nextFired(t, m)()
	nextFired(t, m)()

	waitReply(t, dm, "echo: dm msg")
	waitReply(t, group, "echo: group msg")
	got := rc.all()
	if len(got) != 2 {
		t.Fatalf("chatFn calls = %v, want two separate turns", got)
	}
}

func TestDebounceAttachmentsAndCommandsNeverCoalesce(t *testing.T) {
	tests := []struct {
		name string
		msg  Message
	}{
		{"attachment", Message{
			Gateway: "telegram", ExternalID: "emma-123", Text: "look at this",
			Attachments: []Attachment{{Type: "image", Data: "abc", MIMEType: "image/png"}},
		}},
		{"command", Message{
			Gateway: "telegram", ExternalID: "emma-123", Text: "/skill list",
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rc := &recordingChat{}
			router, identStore, m := setupDebounceRouter(t, 2000, rc)
			identStore.LinkAccount("emma", "telegram", "emma-123")

			pending := handleAsync(router, Message{
				Gateway: "telegram", ExternalID: "emma-123", Text: "pending text",
			})
			nextFired(t, m) // window open, not yet fired

			direct := handleAsync(router, tc.msg) // flushes the pending turn first
			waitReply(t, direct, "echo: "+tc.msg.Text)
			waitReply(t, pending, "echo: pending text")

			got := rc.all()
			if len(got) != 2 || got[0] != "pending text" || got[1] != tc.msg.Text {
				t.Fatalf("chatFn calls = %v, want [pending text %q] in order", got, tc.msg.Text)
			}
		})
	}
}

func TestDebounceDisabledDispatchesImmediately(t *testing.T) {
	rc := &recordingChat{}
	router, identStore, m := setupDebounceRouter(t, 0, rc)
	identStore.LinkAccount("emma", "telegram", "emma-123")

	replyCh := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "hello",
	})
	waitReply(t, replyCh, "echo: hello")
	select {
	case <-m.scheduled:
		t.Fatal("no debounce window should be scheduled when disabled")
	case <-time.After(100 * time.Millisecond):
	}
}

// TestDebounceCoalescingSpanIsCapped verifies the sliding window cannot be
// extended forever: once the total coalescing span (maxCoalesceSpanFactor ×
// window) is reached, later arrivals join the pending turn but do NOT
// reschedule the timer, bounding the delay.
func TestDebounceCoalescingSpanIsCapped(t *testing.T) {
	rc := &recordingChat{}
	router, identStore, m := setupDebounceRouter(t, 100, rc)
	identStore.LinkAccount("emma", "telegram", "emma-123")

	var mu sync.Mutex
	base := time.Unix(0, 0)
	router.nowFn = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return base
	}
	setNow := func(d time.Duration) {
		mu.Lock()
		base = time.Unix(0, 0).Add(d)
		mu.Unlock()
	}

	first := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "one",
	})
	opened := nextFired(t, m) // first message opened the window

	// Advance past the total coalescing span cap.
	setNow(time.Duration(maxCoalesceSpanFactor+1) * 100 * time.Millisecond)
	second := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "two",
	})

	// Wait (bounded) until the late arrival has joined the pending turn,
	// so the fire below cannot race its scheduling section.
	key := debounceKey("telegram", "emma-123", "")
	deadline := time.Now().Add(5 * time.Second)
	joined := false
	for time.Now().Before(deadline) {
		router.debounceMu.Lock()
		n := 0
		if entry := router.pendingTurns[key]; entry != nil {
			n = len(entry.waiters)
		}
		router.debounceMu.Unlock()
		if n == 2 {
			joined = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !joined {
		t.Fatal("late arrival never joined the pending turn")
	}

	opened() // original timer fires; the joined turn runs once
	waitReply(t, first, "echo: one\ntwo")
	waitReply(t, second, "")

	// The late arrival is past its scheduling section (it received its
	// ack), so a reschedule past the span cap would already be visible
	// here — this check needs no timing grace.
	select {
	case <-m.scheduled:
		t.Fatal("timer must not be rescheduled past the coalescing span cap")
	default:
	}

	got := rc.all()
	if len(got) != 1 || got[0] != "one\ntwo" {
		t.Fatalf("chatFn calls = %v, want one joined turn [one\\ntwo]", got)
	}
}

// TestDebounceReplyReachesLiveWaiterAfterFirstAbandons verifies that a
// waiter which gave up (caller ctx cancelled) does not swallow the reply:
// the first LIVE waiter must receive the full answer.
func TestDebounceReplyReachesLiveWaiterAfterFirstAbandons(t *testing.T) {
	rc := &recordingChat{}
	router, identStore, m := setupDebounceRouter(t, 2000, rc)
	identStore.LinkAccount("emma", "telegram", "emma-123")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	firstDone := make(chan Reply, 1)
	go func() {
		firstDone <- router.Handle(ctx, Message{
			Gateway: "telegram", ExternalID: "emma-123", Text: "one",
		})
	}()
	nextFired(t, m) // first message opened the window

	cancel() // first waiter gives up
	select {
	case r := <-firstDone:
		if r.PolicyAction != "error" {
			t.Fatalf("abandoned waiter reply = %+v, want timeout error", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("abandoned Handle did not return")
	}

	// Wait until the abandonment is recorded on the waiter.
	key := debounceKey("telegram", "emma-123", "")
	deadline := time.Now().Add(5 * time.Second)
	for {
		router.debounceMu.Lock()
		entry := router.pendingTurns[key]
		abandoned := entry != nil && len(entry.waiters) > 0 && entry.waiters[0].abandoned.Load()
		router.debounceMu.Unlock()
		if abandoned {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter abandonment was never recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}

	second := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "two",
	})
	nextFired(t, m)() // window elapses; joined turn runs

	waitReply(t, second, "echo: one\ntwo") // live joiner gets the full reply
	got := rc.all()
	if len(got) != 1 || got[0] != "one\ntwo" {
		t.Fatalf("chatFn calls = %v, want one joined turn [one\\ntwo]", got)
	}
}

// TestDebounceAllWaitersAbandonedSkipsTurn verifies that when every waiter
// has abandoned by the time the window fires, the joined turn is NOT run
// through the pipeline — no invisible LLM turn with tool side effects
// whose reply would be discarded.
func TestDebounceAllWaitersAbandonedSkipsTurn(t *testing.T) {
	rc := &recordingChat{}
	router, identStore, m := setupDebounceRouter(t, 2000, rc)
	identStore.LinkAccount("emma", "telegram", "emma-123")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan Reply, 1)
	go func() {
		done <- router.Handle(ctx, Message{
			Gateway: "telegram", ExternalID: "emma-123", Text: "hello",
		})
	}()
	fire := nextFired(t, m) // window open; turn buffered

	cancel() // the only waiter gives up
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("abandoned Handle did not return")
	}

	// Wait until the abandonment is recorded on the waiter.
	key := debounceKey("telegram", "emma-123", "")
	deadline := time.Now().Add(5 * time.Second)
	for {
		router.debounceMu.Lock()
		entry := router.pendingTurns[key]
		abandoned := entry != nil && len(entry.waiters) > 0 && entry.waiters[0].abandoned.Load()
		router.debounceMu.Unlock()
		if abandoned {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter abandonment was never recorded")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// firePending runs synchronously inside this call, so after it
	// returns any (buggy) pipeline run would already be visible.
	fire() // window elapses; all waiters abandoned → turn skipped

	if got := rc.all(); len(got) != 0 {
		t.Fatalf("turn must be skipped when all waiters abandoned, chatFn ran: %v", got)
	}
	router.debounceMu.Lock()
	_, still := router.pendingTurns[key]
	router.debounceMu.Unlock()
	if still {
		t.Fatal("pending turn was not removed after discard")
	}
}

// TestDebounceJoinedPromptIsCapped verifies that an arrival which would
// push the joined text past maxCoalescedRunes flushes the capped turn
// immediately and starts a new turn with the oversized message, instead
// of building one unbounded prompt.
func TestDebounceJoinedPromptIsCapped(t *testing.T) {
	rc := &recordingChat{}
	router, identStore, m := setupDebounceRouter(t, 2000, rc)
	identStore.LinkAccount("emma", "telegram", "emma-123")

	first := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "one",
	})
	nextFired(t, m) // "one" opened the window (captured, never fired)

	big := strings.Repeat("lorem ipsum dolor sit amet ", 300) // 9000 runes > cap
	second := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: big,
	})

	// The cap flush dispatched "one" synchronously inside second's
	// Handle before "big" opened its own window — so the new callback
	// here can only be big's timer.
	bigFired := nextFired(t, m)

	waitReply(t, first, "echo: one")
	bigFired()
	waitReply(t, second, "echo: "+big)

	got := rc.all()
	if len(got) != 2 {
		t.Fatalf("chatFn calls = %d, want 2 bounded turns: %v", len(got), got)
	}
	if got[0] != "one" {
		t.Fatalf("first turn = %q, want %q", got[0], "one")
	}
	if got[1] != big {
		t.Fatalf("second turn length = %d, want %d (the oversized message, unjoined)", len(got[1]), len(big))
	}
}

// TestDebounceCapFlushDoesNotOrphanConcurrentEntry reproduces the race in
// the length-cap flush path: msg2's flush delivers the pipeline OUTSIDE
// debounceMu; while that runs, msg3 arrives and installs its own entry.
// On re-lock msg2 must join-or-flush msg3's entry — overwriting it would
// orphan msg3's waiter and hang its Handle forever.
func TestDebounceCapFlushDoesNotOrphanConcurrentEntry(t *testing.T) {
	var mu sync.Mutex
	var texts []string
	blocked := make(chan struct{})
	release := make(chan struct{})
	chatFn := func(ctx context.Context, user *config.UserConfig, text string, msgCtx MsgContext) (string, error) {
		mu.Lock()
		texts = append(texts, text)
		first := len(texts) == 1
		mu.Unlock()
		if first {
			// Hold the flushed turn's pipeline open so msg3 can arrive
			// while msg2's Handle sits in the unlocked delivery window.
			close(blocked)
			<-release
		}
		return "echo: " + text, nil
	}

	router, identStore := setupRouter(t, chatFn)
	router.cfg.Gateways.MessageDebounceMS = msPtr(2000)
	m := &manualDebounce{scheduled: make(chan func(), 8)}
	router.afterFn = m.afterFn
	identStore.LinkAccount("emma", "telegram", "emma-123")

	msg1 := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "one",
	})
	nextFired(t, m) // "one" opened its window (captured, never fired)

	big := strings.Repeat("lorem ipsum dolor sit amet ", 300) // 9000 runes > cap
	msg2 := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: big,
	})
	<-blocked // cap flush started; msg2's Handle is inside deliverTurn, lock released

	msg3 := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "three",
	})
	nextFired(t, m) // msg3 installed its own entry with a timer

	close(release) // "one" pipeline completes; msg2 re-locks
	waitReply(t, msg1, "echo: one")

	// msg2 re-locks: joining "three"+big would exceed the cap, so it
	// flushes msg3's entry ("three" runs as its own turn) and installs
	// big as a fresh single-message turn with its own timer.
	waitReply(t, msg3, "echo: three")

	bigFired := nextFired(t, m) // timer for the fresh big turn
	bigFired()
	waitReply(t, msg2, "echo: "+big)

	mu.Lock()
	defer mu.Unlock()
	want := []string{"one", "three", big}
	if len(texts) != len(want) {
		t.Fatalf("chatFn calls = %d, want %d turns: %v", len(texts), len(want), texts)
	}
	for i := range want {
		if texts[i] != want[i] {
			t.Fatalf("chatFn call %d mismatch (len %d vs %d)", i, len(texts[i]), len(want[i]))
		}
	}
}

// TestDebounceShutdownReleasesWaiters verifies graceful shutdown drains
// pending coalescing turns: blocked waiters get an immediate error reply
// and the joined turn never runs on a cancelled lifetime context.
func TestDebounceShutdownReleasesWaiters(t *testing.T) {
	rc := &recordingChat{}
	router, identStore, m := setupDebounceRouter(t, 2000, rc)
	identStore.LinkAccount("emma", "telegram", "emma-123")

	replyCh := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "hello",
	})
	nextFired(t, m) // window open; the turn is still buffered

	router.Shutdown()

	select {
	case r := <-replyCh:
		if r.PolicyAction != "error" {
			t.Fatalf("shutdown reply = %+v, want error", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not release the blocked waiter")
	}
	if got := rc.all(); len(got) != 0 {
		t.Fatalf("chatFn must not run during shutdown, got %v", got)
	}
}

// TestDebounceConcurrentUpdateConfigNoRace exercises the debounce window
// read against a concurrent config reload — the window must be read under
// cfgMu (go test -race fails on the unsynchronized variant).
func TestDebounceConcurrentUpdateConfigNoRace(t *testing.T) {
	rc := &recordingChat{}
	router, identStore, m := setupDebounceRouter(t, 2000, rc)
	identStore.LinkAccount("emma", "telegram", "emma-123")

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			router.UpdateConfig(&config.Config{
				Users: []config.UserConfig{
					{Name: "emma", DisplayName: "Emma", Role: "child", AgeGroup: "age_8_12"},
				},
				Gateways: config.GatewaysConfig{MessageDebounceMS: msPtr(2000)},
			})
		}
	}()

	replyCh := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "hello",
	})
	nextFired(t, m)()
	waitReply(t, replyCh, "echo: hello")
	wg.Wait()
}

func TestDebounceDefaultWindowIsConfigured(t *testing.T) {
	rc := &recordingChat{}
	router, identStore := setupRouter(t, rc.fn)
	// setupRouter disables debounce; restore the package default (nil → 2s).
	router.cfg.Gateways.MessageDebounceMS = nil
	m := &manualDebounce{scheduled: make(chan func(), 8)}
	router.afterFn = m.afterFn
	identStore.LinkAccount("emma", "telegram", "emma-123")

	replyCh := handleAsync(router, Message{
		Gateway: "telegram", ExternalID: "emma-123", Text: "hello",
	})
	nextFired(t, m)()
	waitReply(t, replyCh, "echo: hello")
}
