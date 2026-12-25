package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/famclaw/famclaw/internal/classifier"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/identity"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/notify"
	"github.com/famclaw/famclaw/internal/policy"
	"github.com/famclaw/famclaw/internal/skillbridge"
	"github.com/famclaw/famclaw/internal/store"
)

// pendingRegistration tracks a user who was shown a "which family member
// are you?" numbered list and is expected to reply with a number. Lives
// at most 5 minutes — see cleanExpiredPending.
type pendingRegistration struct {
	gateway     string
	externalID  string
	displayName string
	unlinked    []config.UserConfig
	askedAt     time.Time
}

// Router routes inbound gateway messages through the policy pipeline.
// Uses a SessionPool for per-user serial, cross-user concurrent processing.
type Router struct {
	cfg         *config.Config
	identStore  *identity.Store
	clf         *classifier.Classifier
	evaluator   *policy.Evaluator
	db          *store.DB
	notifier    *notify.MultiNotifier
	chatFn      ChatFunc
	pool        *SessionPool
	registry    *skillbridge.Registry
	configPath  string
	cfgMu       sync.RWMutex
	transcriber Transcriber // converts audio attachments to text before policy gates; nil = disabled

	pendingMu   sync.Mutex
	pendingRegs map[string]*pendingRegistration

	// Inbound coalescing (issue #535): rapid consecutive plain-text
	// messages from the same user in the same channel are joined into
	// a single agent turn. See dispatchTurn.
	debounceMu   sync.Mutex
	pendingTurns map[string]*pendingTurn
	// afterFn schedules f to run after d; returns a stop function.
	// Injectable so tests drive the debounce window deterministically.
	afterFn func(d time.Duration, f func()) (stop func())
	// lifetimeCtx roots coalesced-turn dispatch: a fired debounce turn
	// is background work, so it must outlive the inbound request ctx
	// (the first waiter may time out while later waiters still wait)
	// yet be cancelled on graceful shutdown — same rule as the session
	// pool's shutdown context.
	lifetimeCtx context.Context
	// nowFn supplies the clock for the coalescing-span cap; injectable
	// so tests exercise the cap deterministically.
	nowFn func() time.Time
}

// pendingTurn is the coalescing buffer for one (gateway, user, channel)
// key. Every inbound Handle that joins the turn blocks on its own waiter;
// when the debounce window elapses the joined message is dispatched once
// and the full reply goes to the first live waiter, the rest receive an
// empty ack (gateways skip empty replies).
type pendingTurn struct {
	userName string
	msg      Message
	waiters  []*turnWaiter
	stop     func()
	// deadline caps the total coalescing span: arrivals at or after it
	// join the turn but do NOT extend the timer, so a chatterbox cannot
	// reset the window forever and starve the turn.
	deadline time.Time
}

// turnWaiter is one blocked Handle call. abandoned is set when the
// caller returns via ctx cancellation so firePending can skip it — a
// buffered channel nobody reads would otherwise swallow the reply.
type turnWaiter struct {
	ch        chan Reply
	abandoned atomic.Bool
}

// maxCoalesceSpanFactor bounds the total coalescing span as a multiple of
// the debounce window (default window 2s → at most ~6× window ≈ 12s of
// joined messages before the turn is guaranteed to fire).
const maxCoalesceSpanFactor = 5

// maxCoalescedRunes caps the total joined text length so a burst (long
// pastes in chunks, flaky-client retries) cannot produce one unbounded
// prompt that risks exceeding the model context and failing the whole
// turn. Hitting the cap flushes the current turn immediately; the
// arriving message starts the next one. Comfortably above realistic
// rapid-fire addenda (platform per-message caps are ≤ 4096 chars).
const maxCoalescedRunes = 8000

// joinedRunes returns the rune count of joining a and b with a newline.
func joinedRunes(a, b string) int {
	return utf8.RuneCountInString(a) + 1 + utf8.RuneCountInString(b)
}

// UpdateConfig replaces the router's configuration with the provided config.
// It locks the config mutex internally, so callers must NOT already hold it.
func (r *Router) UpdateConfig(newCfg *config.Config) {
	r.cfgMu.Lock()
	defer r.cfgMu.Unlock()
	r.cfg = newCfg
}

// ReloadConfig implements reload.Reloader. It delegates to UpdateConfig
// so the registry can drive a uniform reload loop.
func (r *Router) ReloadConfig(newCfg *config.Config) error {
	r.UpdateConfig(newCfg)
	return nil
}

// NewRouter creates a Router with all required dependencies.
// The ctx is used as the parent for the session pool's shutdown context;
// passing the application lifecycle context lets session goroutines exit
// cleanly on graceful shutdown.
// transcriber converts inbound audio attachments into text before the
// router's classifier and policy evaluation so the transcript receives
// exactly the same age/approval gating as typed text; nil disables voice
// transcription (audio attachments then produce a visible error reply).
func NewRouter(
	ctx context.Context,
	cfg *config.Config,
	identStore *identity.Store,
	clf *classifier.Classifier,
	evaluator *policy.Evaluator,
	db *store.DB,
	notifier *notify.MultiNotifier,
	chatFn ChatFunc,
	registry *skillbridge.Registry,
	configPath string,
	transcriber Transcriber,
) *Router {
	r := &Router{
		cfg:         cfg,
		identStore:  identStore,
		clf:         clf,
		evaluator:   evaluator,
		db:          db,
		notifier:    notifier,
		chatFn:      chatFn,
		registry:    registry,
		configPath:  configPath,
		transcriber: transcriber,
		pendingRegs: make(map[string]*pendingRegistration),

		pendingTurns: make(map[string]*pendingTurn),
		lifetimeCtx:  ctx,
		nowFn:        time.Now,
		afterFn: func(d time.Duration, f func()) func() {
			timer := time.AfterFunc(d, f)
			return func() { timer.Stop() }
		},
	}
	// Session pool dispatches heavy work (classify → policy → LLM) per-user
	r.pool = NewSessionPool(ctx, r.process)
	return r
}

// Shutdown cancels the session pool, signalling all session goroutines to
// exit and cancelling in-flight processing.
func (r *Router) Shutdown() {
	r.drainPendingTurns()
	r.pool.Shutdown()
}

// drainPendingTurns stops every pending coalescing timer and releases its
// waiters with an error reply. Without this, graceful shutdown would leave
// blocked Handle calls waiting on debounce windows that fire during
// teardown, dispatching turns on an already-cancelled lifetime context and
// doing wasted work. Entries are removed under debounceMu, so a concurrent
// firePending either drains before or after — never double-delivers.
func (r *Router) drainPendingTurns() {
	r.debounceMu.Lock()
	entries := make([]*pendingTurn, 0, len(r.pendingTurns))
	for key, entry := range r.pendingTurns {
		entries = append(entries, entry)
		if entry.stop != nil {
			entry.stop()
			entry.stop = nil
		}
		delete(r.pendingTurns, key)
	}
	r.debounceMu.Unlock()

	for _, entry := range entries {
		for _, w := range entry.waiters {
			if w.abandoned.Load() {
				continue
			}
			select {
			case w.ch <- Reply{Text: "Request timed out.", PolicyAction: "error"}:
			default:
			}
		}
	}
}

// Handle resolves identity (fast), then dispatches to the per-user session pool.
// Returns immediately after identity resolution — heavy work runs per-user serially.
func (r *Router) Handle(ctx context.Context, msg Message) Reply {
	// ── Step 1: Identity resolve (fast, in caller goroutine) ─────────────
	user, err := r.identStore.Resolve(ctx, msg.Gateway, msg.ExternalID)
	if err != nil {
		log.Printf("[router] identity error: %v", err)
		return Reply{Text: "Something went wrong. Please try again.", PolicyAction: "error"}
	}
	if user == nil {
		return r.handleUnknownAccount(ctx, msg)
	}

	userCfg := r.currentConfig().GetUser(user.Name)
	if userCfg == nil {
		log.Printf("[router] user %q not in config", user.Name)
		return Reply{Text: identity.UnknownAccountMessage(), PolicyAction: "onboarding"}
	}

	// ── Group mention gate ────────────────────────────────────────────────
	// In group chats the bot answers only when @mentioned or replied to
	// (default; gateways.group_require_mention=false restores answer-all).
	// Non-triggering group messages are still captured silently into the
	// group's SHARED history with speaker attribution, so a triggered turn
	// can see what the family discussed — but they never reach the LLM.
	if r.isPassiveGroupMessage(msg) {
		r.captureGroupMessage(ctx, msg, userCfg)
		return Reply{}
	}

	// ── Step 2: Dispatch to per-user session (heavy work serialized per user),
	// coalescing rapid consecutive messages into a single agent turn.
	return r.dispatchTurn(ctx, user.Name, msg)
}

// isPassiveGroupMessage reports whether a group message should be captured
// silently instead of triggering an agent turn: a group message that neither
// @mentions nor replies to the bot, while the mention gate is active
// (default). DMs are never passive.
func (r *Router) isPassiveGroupMessage(msg Message) bool {
	if !msg.IsGroup || msg.GroupID == "" {
		return false
	}
	if !r.currentConfig().Gateways.RequireMentionInGroups() {
		return false
	}
	return !msg.MentionsBot && !msg.RepliesToBot
}

// captureGroupMessage records a non-triggering group message into the
// group's shared conversation history — no LLM call, no reply. Only known
// users with policy-allowed content are persisted (blocked or pending turns
// never enter shared context), mirroring the policy gate of a full turn.
func (r *Router) captureGroupMessage(ctx context.Context, msg Message, userCfg *config.UserConfig) {
	text := strings.TrimSpace(msg.Text)
	if text == "" && hasAudioAttachment(msg.Attachments) && r.transcriber != nil {
		transcript, err := r.transcribeAttachments(ctx, msg.Attachments, "")
		if err != nil {
			log.Printf("[router] %s: group voice capture transcription failed: %v", userCfg.Name, err)
		} else {
			text = strings.TrimSpace(transcript)
		}
	}
	if text == "" {
		return
	}
	convID := r.conversationIDFor(ctx, msg, userCfg.Name)
	cat := r.clf.Classify(text)
	adjustedUser := r.adjustedUserFor(ctx, userCfg)
	approvals, _ := r.db.AllApprovalsForOPA()
	decision, err := r.evaluator.Evaluate(ctx, policy.Input{
		User: policy.UserInput{
			Role:     adjustedUser.Role,
			AgeGroup: adjustedUser.AgeGroup,
			Name:     adjustedUser.Name,
		},
		Query:     policy.QueryInput{Category: string(cat), Text: text},
		RequestID: approvalID(userCfg.Name, string(cat)),
		Approvals: approvals,
	})
	if err != nil {
		log.Printf("[router] %s: passive capture policy error: %v — not captured", userCfg.Name, err)
		return
	}
	if decision.Action != "allow" {
		// Blocked / approval-pending content must not leak into the
		// shared group context; the sender gets no reply either.
		log.Printf("[router] %s: group message not captured (policy %s)", userCfg.Name, decision.Action)
		return
	}
	if err := r.db.SaveMessage(convID, userCfg.Name, senderForSave(msg, userCfg), "user", text, string(cat), "", msg.Gateway, msg.GroupID); err != nil {
		log.Printf("[router] %s: capture group message: %v", userCfg.Name, err)
	}
}

// adjustedUserFor returns the user config with any DB-persisted role/age
// override applied. A DB error falls back to the config row.
func (r *Router) adjustedUserFor(ctx context.Context, userCfg *config.UserConfig) *config.UserConfig {
	effectiveRole, effectiveAgeGroup, err := r.db.GetEffectiveRoleAge(ctx, userCfg.Name, userCfg.Role, userCfg.AgeGroup)
	if err != nil {
		log.Printf("[router] %s: GetEffectiveRoleAge error: %v — falling back to config", userCfg.Name, err)
		return userCfg
	}
	if effectiveRole != userCfg.Role || effectiveAgeGroup != userCfg.AgeGroup {
		copied := *userCfg
		copied.Role = effectiveRole
		copied.AgeGroup = effectiveAgeGroup
		return &copied
	}
	return userCfg
}

// conversationIDFor computes the stable conversation ID for an inbound
// message using the idle-gap rule. Group messages anchor to the group's
// SHARED conversation (looked up without a user filter, so every member
// continues the same conversation); DMs anchor per user, scoped to the
// message's gateway so a Telegram DM never continues a Discord or group
// conversation (issue #560). A DB error is logged and treated as a cold
// start rather than blocking the user.
func (r *Router) conversationIDFor(ctx context.Context, msg Message, userName string) string {
	now := time.Now().UTC()
	var lastConvID string
	var lastMsg time.Time
	var hasLast bool
	var convErr error
	seed := userName
	if msg.IsGroup && msg.GroupID != "" {
		seed = msg.Gateway + ":group:" + msg.GroupID
		lastConvID, lastMsg, hasLast, convErr = r.db.LastMessageInChannel(ctx, msg.Gateway, msg.GroupID)
	} else {
		lastConvID, lastMsg, hasLast, convErr = r.db.LastMessage(ctx, userName, msg.Gateway)
	}
	if convErr != nil {
		log.Printf("[router] %s: last-message lookup error: %v — treating as cold start", userName, convErr)
	}
	return store.ConversationID(seed, lastMsg, hasLast, lastConvID, now)
}

// senderForSave returns the speaker attribution to store with a user-role
// message: the display name for shared group turns (history rendering
// prefixes it so the model can attribute speakers), empty for DMs and
// assistant rows.
func senderForSave(msg Message, userCfg *config.UserConfig) string {
	return userCfg.SpeakerName(msg.IsGroup && msg.GroupID != "")
}

// currentConfig snapshots the config pointer under cfgMu. UpdateConfig
// swaps the pointer, so a snapshot taken under the read lock is safe to
// use even while a reload is in flight.
func (r *Router) currentConfig() *config.Config {
	r.cfgMu.RLock()
	defer r.cfgMu.RUnlock()
	return r.cfg
}

// debounceWindow returns the configured coalescing window, read under
// cfgMu so a concurrent config reload cannot race with inbound handling.
func (r *Router) debounceWindow() time.Duration {
	return r.currentConfig().Gateways.MessageDebounce()
}

// debounceKey identifies the coalescing unit: one user in one channel.
// Different users, gateways, or channels never coalesce.
func debounceKey(gateway, externalID, groupID string) string {
	return gateway + "\x00" + externalID + "\x00" + groupID
}

// coalescable reports whether msg may be joined with a pending turn.
// Messages with attachments or leading "/" commands (and empty texts)
// are never coalesced — they dispatch on their own.
func coalescable(msg Message) bool {
	if len(msg.Attachments) > 0 {
		return false
	}
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		return false
	}
	return !strings.HasPrefix(text, "/")
}

// dispatchTurn delivers msg to the per-user session pool, joining it with
// any still-pending plain-text message from the same user in the same
// channel (issue #535). When the configured window (gateways.
// message_debounce_ms, default 2s, 0 disables) elapses with no newer
// message, the joined text runs through the pipeline as ONE agent turn;
// the full reply goes to the first waiter and later waiters receive an
// empty ack. Non-coalescable messages flush any pending turn first so
// reply order always matches message order. An arrival that would push
// the joined text past maxCoalescedRunes flushes the capped turn and
// starts a new one, bounding the prompt size.
func (r *Router) dispatchTurn(ctx context.Context, userName string, msg Message) Reply {
	key := debounceKey(msg.Gateway, msg.ExternalID, msg.GroupID)

	window := r.debounceWindow()
	if window <= 0 || !coalescable(msg) {
		r.firePending(key)
		return r.pool.Dispatch(ctx, userName, msg)
	}

	// Loop: a cap flush delivers the pipeline OUTSIDE the lock, so on
	// re-lock a concurrent arrival may have installed a fresh entry for
	// this key. Overwriting it would orphan that arrival's waiter (its
	// Handle would block forever), so re-check the map every iteration
	// and join-or-flush instead of blindly installing.
	for {
		r.debounceMu.Lock()
		entry, ok := r.pendingTurns[key]
		if ok && joinedRunes(entry.msg.Text, msg.Text) > maxCoalescedRunes {
			// Length cap reached: flush the capped turn now so a burst
			// of long messages becomes several bounded turns instead of
			// one oversized prompt that could exceed the model context.
			delete(r.pendingTurns, key)
			if entry.stop != nil {
				entry.stop()
				entry.stop = nil
			}
			capped := entry
			r.debounceMu.Unlock()
			r.deliverTurn(capped)
			continue
		}
		if !ok {
			entry = &pendingTurn{
				userName: userName,
				msg:      msg,
				deadline: r.nowFn().Add(maxCoalesceSpanFactor * window),
			}
			r.pendingTurns[key] = entry
		} else {
			entry.msg.Text = entry.msg.Text + "\n" + msg.Text
		}
		w := &turnWaiter{ch: make(chan Reply, 1)}
		entry.waiters = append(entry.waiters, w)
		// Beyond the span cap, arrivals join the turn but do not extend
		// the window: the pending timer keeps its existing schedule,
		// bounding the delay no matter how fast messages keep arriving.
		if !ok || r.nowFn().Before(entry.deadline) {
			if entry.stop != nil {
				entry.stop()
			}
			entry.stop = r.afterFn(window, func() { r.firePending(key) })
		}
		r.debounceMu.Unlock()

		select {
		case reply := <-w.ch:
			return reply
		case <-ctx.Done():
			w.abandoned.Store(true)
			return Reply{Text: "Request timed out.", PolicyAction: "error"}
		}
	}
}

// firePending delivers the pending turn for key (if any) now. Called by
// the debounce timer and before any non-coalescable message so ordering
// is preserved.
func (r *Router) firePending(key string) {
	if entry := r.takePending(key); entry != nil {
		r.deliverTurn(entry)
	}
}

// takePending removes the pending turn for key from the map and stops its
// timer, returning it for delivery. Returns nil when no turn is pending.
func (r *Router) takePending(key string) *pendingTurn {
	r.debounceMu.Lock()
	defer r.debounceMu.Unlock()
	entry, ok := r.pendingTurns[key]
	if !ok {
		return nil
	}
	delete(r.pendingTurns, key)
	if entry.stop != nil {
		entry.stop()
		entry.stop = nil
	}
	return entry
}

// deliverTurn runs a taken turn through the pipeline and hands the reply
// to its waiters. The entry must have been taken under debounceMu, and
// this MUST run without holding it — the pipeline blocks.
func (r *Router) deliverTurn(entry *pendingTurn) {
	// If every waiter already gave up, nobody can receive the answer —
	// skip the pipeline entirely rather than running an invisible LLM
	// turn (with its tool side effects) whose reply would be discarded.
	// No new waiters can appear: dispatchTurn only appends while the
	// entry is still in the map, and it was removed under the lock
	// before this call.
	live := 0
	for _, w := range entry.waiters {
		if !w.abandoned.Load() {
			live++
		}
	}
	if live == 0 {
		log.Printf("[router] coalesced turn for %s discarded: all waiters abandoned", entry.userName)
		return
	}

	reply := r.pool.Dispatch(r.lifetimeCtx, entry.userName, entry.msg)
	delivered := false
	for _, w := range entry.waiters {
		if w.abandoned.Load() {
			// Caller already returned — skip it so the reply never
			// lands in a buffered channel nobody will read.
			continue
		}
		if !delivered {
			select {
			case w.ch <- reply:
				delivered = true
			default:
			}
			continue
		}
		// Later joiners get an empty ack; gateways skip empty replies.
		select {
		case w.ch <- Reply{}:
		default:
		}
	}
}

// process handles the heavy pipeline: classify → policy → LLM.
// Called by the SessionPool — one at a time per user, concurrent across users.
func (r *Router) process(ctx context.Context, msg Message) Reply {
	// Re-resolve identity (needed for userCfg in this goroutine)
	user, err := r.identStore.Resolve(ctx, msg.Gateway, msg.ExternalID)
	if err != nil {
		log.Printf("[router] identity re-resolve error: %v", err)
		return Reply{Text: "Something went wrong. Please try again.", PolicyAction: "error"}
	}
	if user == nil {
		return Reply{Text: identity.OnboardingMessage(), PolicyAction: "onboarding"}
	}
	userCfg := r.currentConfig().GetUser(user.Name)
	if userCfg == nil {
		return Reply{Text: identity.UnknownAccountMessage(), PolicyAction: "onboarding"}
	}

	// ── Compute stable conversation ID via idle-gap rule ────────────────
	// Computed before the classifier so that a transcription failure (which
	// returns early) can still persist the user's voice message to the
	// conversation history — never silently drop it. The conversation
	// continues as long as the gap since the user's last message is under
	// ConversationIdleTimeout (6h). This replaces the old day-bucketing
	// that silently reset every conversation at midnight.
	convID := r.conversationIDFor(ctx, msg, user.Name)

	// ── Transcribe audio attachments BEFORE classify/policy ──────────────
	// Transcription MUST happen before the classifier and policy evaluation
	// so the transcript receives exactly the same age/approval gating as a
	// typed message. If a voice message reached the agent after the router's
	// policy gate, a child's spoken request could bypass the approval flow
	// (the agent's pipeline blocks the text but never creates the approval
	// or notifies a parent — that logic lives in this router).
	if hasAudioAttachment(msg.Attachments) {
		transcript, err := r.transcribeAttachments(ctx, msg.Attachments, msg.Text)
		if err != nil {
			// Never silent: persist the voice message and a visible
			// error reply, then return. The original msg.Text (likely
			// empty for a pure voice note) is saved as the user turn.
			log.Printf("[router] %s: voice transcription failed: %v", user.Name, err)
			if err := r.db.SaveMessage(convID, user.Name, senderForSave(msg, userCfg), "user", msg.Text, "", "error", msg.Gateway, msg.GroupID); err != nil {
				log.Printf("[gateway][%s] save voice-fail user message: %v", user.Name, err)
			}
			if err := r.db.SaveMessage(convID, user.Name, "", "assistant", VoiceUnavailableMsg, "", "error", msg.Gateway, msg.GroupID); err != nil {
				log.Printf("[gateway][%s] save voice-fail assistant response: %v", user.Name, err)
			}
			return Reply{Text: VoiceUnavailableMsg, PolicyAction: "error"}
		}
		if transcript != "" {
			msg.Text = transcript
			// Strip audio attachments so the agent's fallback
			// transcribeAttachments is a no-op (no double transcription).
			// Image attachments are preserved for the multimodal path.
			msg.Attachments = filterImageAttachments(msg.Attachments)
		}
	}

	// ── Classify ─────────────────────────────────────────────────────────
	cat := r.clf.Classify(msg.Text)
	log.Printf("[router] %s/%s user=%s cat=%s", msg.Gateway, msg.ExternalID, user.Name, cat)

	// ── Step 3: Policy evaluate ──────────────────────────────────────────
	requestID := approvalID(user.Name, string(cat))
	approvals, _ := r.db.AllApprovalsForOPA()

	// Check for a DB-persisted role/age override that supersedes the config
	// row, so the override applies to policy evaluation here and to the
	// downstream agent (which re-runs policy internally for output-gate,
	// tool-call gate, and parent-auto-apply privilege).
	adjustedUser := r.adjustedUserFor(ctx, userCfg)

	decision, err := r.evaluator.Evaluate(ctx, policy.Input{
		User: policy.UserInput{
			Role:     adjustedUser.Role,
			AgeGroup: adjustedUser.AgeGroup,
			Name:     adjustedUser.Name,
		},
		Query:     policy.QueryInput{Category: string(cat), Text: msg.Text},
		RequestID: requestID,
		Approvals: approvals,
	})
	if err != nil {
		log.Printf("[router] policy error: %v", err)
		return Reply{Text: "Policy evaluation error. Please try again.", PolicyAction: "error"}
	}

	// ── Step 4: Handle non-allow decisions (LLM is NEVER called) ─────────
	switch decision.Action {
	case "block":
		text := fmt.Sprintf("I'm sorry, I can't help with that topic. %s", decision.Reason)
		if err := r.db.SaveMessage(convID, user.Name, senderForSave(msg, adjustedUser), "user", msg.Text, string(cat), "block", msg.Gateway, msg.GroupID); err != nil {
			log.Printf("[gateway][%s] save blocked user message: %v", user.Name, err)
		}
		if err := r.db.SaveMessage(convID, user.Name, "", "assistant", text, string(cat), "block", msg.Gateway, msg.GroupID); err != nil {
			log.Printf("[gateway][%s] save blocked assistant response: %v", user.Name, err)
		}
		return Reply{Text: text, PolicyAction: "block"}

	case "request_approval":
		if err := r.createApproval(ctx, adjustedUser, string(cat), msg.Text, requestID); err != nil {
			log.Printf("[gateway][%s] approval request failed: %v", user.Name, err)
			return Reply{Text: "I was unable to submit your request for approval. Please try again.", PolicyAction: "error"}
		}
		text := "I've asked a parent to approve this topic for you. They'll get a notification — once they approve, just ask me again!"
		if err := r.db.SaveMessage(convID, user.Name, senderForSave(msg, adjustedUser), "user", msg.Text, string(cat), "request_approval", msg.Gateway, msg.GroupID); err != nil {
			log.Printf("[gateway][%s] save approval-pending user message: %v", user.Name, err)
		}
		if err := r.db.SaveMessage(convID, user.Name, "", "assistant", text, string(cat), "request_approval", msg.Gateway, msg.GroupID); err != nil {
			log.Printf("[gateway][%s] save approval-pending assistant response: %v", user.Name, err)
		}
		return Reply{Text: text, PolicyAction: "request_approval"}

	case "pending":
		text := "A parent has already been notified about this request. Once they approve, you can ask me!"
		if err := r.db.SaveMessage(convID, user.Name, senderForSave(msg, adjustedUser), "user", msg.Text, string(cat), "pending", msg.Gateway, msg.GroupID); err != nil {
			log.Printf("[gateway][%s] save pending user message: %v", user.Name, err)
		}
		if err := r.db.SaveMessage(convID, user.Name, "", "assistant", text, string(cat), "pending", msg.Gateway, msg.GroupID); err != nil {
			log.Printf("[gateway][%s] save pending assistant response: %v", user.Name, err)
		}
		return Reply{Text: text, PolicyAction: "pending"}
	}

	// ── Step 5: Handle skill commands or LLM chat (only reached when policy returns "allow") ──────
	// Check if this is a parent-only skill command
	if fields := strings.Fields(msg.Text); len(fields) >= 1 && r.registry != nil && strings.EqualFold(fields[0], "skill") {
		if adjustedUser.Role != "parent" {
			return Reply{Text: "Only a parent can manage skills.", PolicyAction: "block"}
		}
		return r.handleSkillCommand(ctx, adjustedUser.Name, fields)
	}
	// Check if this is a parent-only MCP command
	if fields := strings.Fields(msg.Text); len(fields) >= 1 && strings.EqualFold(fields[0], "mcp") {
		if adjustedUser.Role != "parent" {
			return Reply{Text: "Only a parent can manage MCP servers.", PolicyAction: "block"}
		}
		return r.handleMCPCommand(ctx, adjustedUser.Name, fields)
	}
	response, err := r.chatFn(ctx, adjustedUser, msg.Text, MsgContext{
		Gateway:     msg.Gateway,
		ExternalID:  msg.ExternalID,
		GroupID:     msg.GroupID,
		IsGroup:     msg.IsGroup,
		Attachments: msg.Attachments,
		ConvID:      convID,
	})
	if err != nil {
		log.Printf("[router] chat error: %v", err)
		// Surface a more actionable hint when the model truncated its tool
		// call arguments. Bubbles through wrapped error chains.
		if errors.Is(err, llm.ErrToolCallArgsTruncated) {
			return Reply{Text: "My tool call got cut off mid-thought. Could you rephrase or try again?", PolicyAction: "error"}
		}
		return Reply{Text: "I had trouble thinking of a response. Try again?", PolicyAction: "error"}
	}

	return Reply{Text: response, PolicyAction: "allow"}
}

// hasAudioAttachment reports whether any attachment in the slice is audio.
func hasAudioAttachment(attachments []Attachment) bool {
	for _, att := range attachments {
		if att.Type == "audio" {
			return true
		}
	}
	return false
}

// filterImageAttachments returns a new slice containing only non-audio
// attachments (images, etc.). Audio attachments are stripped so the agent
// does not double-transcribe.
func filterImageAttachments(attachments []Attachment) []Attachment {
	result := make([]Attachment, 0, len(attachments))
	for _, att := range attachments {
		if att.Type != "audio" {
			result = append(result, att)
		}
	}
	return result
}

// transcribeAttachments transcribes every audio attachment in the message
// context into text, combining the result with any existing caption text.
// This runs BEFORE the router's classifier and policy evaluation so the
// transcript receives exactly the same age/approval gating as a typed
// message. Non-audio attachments (images) are ignored — they follow the
// multimodal path.
//
// Returns ("", nil) when there are no audio attachments so text-only
// messages are unaffected. Returns a wrapped error when transcription
// fails; the caller surface it as a visible reply (never a silent drop).
func (r *Router) transcribeAttachments(ctx context.Context, attachments []Attachment, userMessage string) (string, error) {
	var audioAtts []Attachment
	for _, att := range attachments {
		if att.Type == "audio" {
			audioAtts = append(audioAtts, att)
		}
	}
	if len(audioAtts) == 0 {
		return "", nil
	}
	if r.transcriber == nil {
		return "", fmt.Errorf("voice transcription is not configured")
	}

	parts := make([]string, 0, len(audioAtts)+1)
	if userMessage != "" {
		parts = append(parts, userMessage)
	}
	for _, att := range audioAtts {
		raw, err := base64.StdEncoding.DecodeString(att.Data)
		if err != nil {
			return "", fmt.Errorf("decoding audio attachment: %w", err)
		}
		if len(raw) == 0 {
			return "", fmt.Errorf("audio attachment is empty after decoding")
		}
		transcript, err := r.transcriber.TranscribeAudio(ctx, raw, att.MIMEType)
		if err != nil {
			return "", fmt.Errorf("transcribing voice: %w", err)
		}
		transcript = strings.TrimSpace(transcript)
		if transcript == "" {
			return "", fmt.Errorf("transcription returned empty text")
		}
		parts = append(parts, transcript)
	}
	return strings.Join(parts, "\n"), nil
}

func (r *Router) createApproval(ctx context.Context, user *config.UserConfig, category, queryText, requestID string) error {
	a := &store.Approval{
		ID:          requestID,
		UserName:    user.Name,
		UserDisplay: user.DisplayName,
		AgeGroup:    user.AgeGroup,
		Category:    category,
		QueryText:   queryText,
	}
	isNew, err := r.db.UpsertApproval(ctx, a)
	if err != nil {
		log.Printf("[router] approval upsert: %v", err)
		return fmt.Errorf("upserting approval %q: %w", requestID, err)
	}
	if isNew && r.notifier != nil {
		if user.Role == "parent" {
			log.Printf("[router] approval %s from parent %s — skipping notify (kid-only policy)", a.ID, user.Name)
		} else {
			cfg := r.currentConfig()
			baseURL := cfg.Server.BaseURL()
			approveURL := fmt.Sprintf("%s/decide?id=%s&action=approve&token=%s",
				baseURL, a.ID, notify.GenerateToken(a.ID, "approve", cfg.Server.Secret))
			denyURL := fmt.Sprintf("%s/decide?id=%s&action=deny&token=%s",
				baseURL, a.ID, notify.GenerateToken(a.ID, "deny", cfg.Server.Secret))
			if err := r.notifier.Notify(ctx, a, approveURL, denyURL); err != nil {
				log.Printf("[router] approval %s: notification delivery had failures (see [notify] logs for per-gateway detail)", a.ID)
			}
		}
	}
	return nil
}

func approvalID(userName, category string) string {
	day := time.Now().UTC().Format("2006-01-02")
	h := sha256.Sum256([]byte(userName + ":" + category + ":" + day))
	return hex.EncodeToString(h[:8])
}

// StartAll starts all enabled gateway bots as goroutines.
// It returns a stop function that blocks until every gateway goroutine has
// exited. Cancel the context to signal shutdown, then call the stop function
// to wait for clean exit — ensuring no gateway goroutine outlives shutdown.
//
// Panics are recovered. Failed gateways restart with exponential backoff.
func StartAll(ctx context.Context, gateways []Gateway, handler func(ctx context.Context, msg Message) Reply) func() {
	var wg sync.WaitGroup
	for _, gw := range gateways {
		wg.Add(1)
		go func(gw Gateway) {
			defer wg.Done()
			runGateway(ctx, gw, handler)
		}(gw)
	}
	return func() {
		wg.Wait()
	}
}

func runGateway(ctx context.Context, gw Gateway, handler func(ctx context.Context, msg Message) Reply) {
	backoff := time.Second
	maxBackoff := 60 * time.Second

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[gateway] %s PANIC (recovered): %v", gw.Name(), r)
				}
			}()
			log.Printf("[gateway] starting %s", gw.Name())
			select {
			case <-ctx.Done():
				return
			default:
			}
			if err := gw.Start(ctx, handler); err != nil {
				if ctx.Err() != nil {
					return // context cancelled, normal shutdown
				}
				log.Printf("[gateway] %s stopped: %v — restarting in %v", gw.Name(), err, backoff)
			}
		}()

		// Don't restart if context is done
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}

		// Exponential backoff: 1s → 2s → 4s → ... → 60s
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// handleUnknownAccount runs when Resolve returned no user. Three paths:
//  1. The user is replying to a still-fresh "which family member?" prompt
//     → consume the choice via handleRegistrationReply.
//  2. Their platform display name matches an unlinked FamClaw user
//     → auto-link silently, send a friendly "linked!" message.
//  3. Otherwise → if any users remain unlinked, present a numbered list
//     and stash a pendingRegistration; if no unlinked users remain,
//     reject with the private-family message. No createNewUser path —
//     account creation is parents-only by design.
//
// Note: auto-link by display-name match is a deliberately weak auth
// boundary (anyone with a matching first name on Telegram/Discord can
// claim an unlinked account). Mitigated by parents-only-creates-users.
// Stronger auth would need a one-time pairing code from the dashboard.
func (r *Router) handleUnknownAccount(ctx context.Context, msg Message) Reply {
	r.cleanExpiredPending()

	if err := r.identStore.RecordUnknown(ctx, msg.Gateway, msg.ExternalID, msg.DisplayName); err != nil {
		log.Printf("[router] record unknown: %v", err)
		// non-fatal — telemetry must not break message flow
	}

	key := msg.Gateway + ":" + msg.ExternalID

	r.pendingMu.Lock()
	pending := r.pendingRegs[key]
	r.pendingMu.Unlock()

	if pending != nil && time.Since(pending.askedAt) < 5*time.Minute {
		return r.handleRegistrationReply(ctx, msg, pending)
	}

	// Exclude parent-role users from gateway-side registration. Parent
	// accounts can only be linked through the dashboard (which is gated by
	// the parent PIN). Without this filter, a stranger whose display name
	// happens to match a parent's first name could take over the parent
	// account via auto-link or numbered-list claim — which would grant
	// settings access. Children can still be hijacked the same way, but
	// the damage is bounded by child-role policy + no settings access.
	allUnlinked := r.identStore.UnlinkedUsers(r.currentConfig(), msg.Gateway)
	unlinked := make([]config.UserConfig, 0, len(allUnlinked))
	for _, u := range allUnlinked {
		if u.Role == "parent" {
			continue
		}
		unlinked = append(unlinked, u)
	}

	if msg.DisplayName != "" {
		firstWord := strings.Split(msg.DisplayName, " ")[0]
		for _, u := range unlinked {
			if strings.EqualFold(u.DisplayName, msg.DisplayName) ||
				strings.EqualFold(u.Name, msg.DisplayName) ||
				strings.EqualFold(u.DisplayName, firstWord) {
				if err := r.identStore.LinkAccount(u.Name, msg.Gateway, msg.ExternalID); err != nil {
					log.Printf("[router] auto-link error: %v", err)
					return Reply{
						Text:         "Something went wrong linking your account. Please try again.",
						PolicyAction: "onboarding",
					}
				}
				if err := r.identStore.ClearUnknown(ctx, msg.Gateway, msg.ExternalID); err != nil {
					log.Printf("[router] clear unknown after auto-link: %v", err)
				}
				log.Printf("[router] auto-linked %s/%s → %s (name match)",
					msg.Gateway, msg.ExternalID, u.Name)
				return Reply{
					Text: fmt.Sprintf(
						"Hi %s! I matched your %s profile and linked your account. You can start chatting!",
						u.DisplayName, msg.Gateway),
					PolicyAction: "onboarding",
				}
			}
		}
	}

	if len(unlinked) == 0 {
		return Reply{
			Text: "This bot belongs to a private family. If you're a family member, " +
				"ask a parent to add your account in the FamClaw dashboard.",
			PolicyAction: "onboarding",
		}
	}

	greeting := "Hi"
	if msg.DisplayName != "" {
		greeting = "Hi " + msg.DisplayName
	}

	var options strings.Builder
	fmt.Fprintf(&options, "%s! Which family member are you?\n\n", greeting)
	for i, u := range unlinked {
		fmt.Fprintf(&options, "%d. %s\n", i+1, u.DisplayName)
	}

	r.pendingMu.Lock()
	r.pendingRegs[key] = &pendingRegistration{
		gateway:     msg.Gateway,
		externalID:  msg.ExternalID,
		displayName: msg.DisplayName,
		unlinked:    unlinked,
		askedAt:     time.Now(),
	}
	r.pendingMu.Unlock()

	return Reply{Text: options.String(), PolicyAction: "onboarding"}
}

// handleRegistrationReply parses a numbered-list reply and links the
// chosen unlinked FamClaw user to the platform account.
//
// The pendingRegs entry is removed only after a valid choice — invalid
// input keeps the entry so a single typo doesn't drop the user back into
// the auto-link/numbered-list flow from scratch.
func (r *Router) handleRegistrationReply(ctx context.Context, msg Message, pending *pendingRegistration) Reply {
	text := strings.TrimSpace(msg.Text)
	choice, err := strconv.Atoi(text)
	if err != nil || choice < 1 || choice > len(pending.unlinked) {
		return Reply{
			Text: fmt.Sprintf("Please reply with a number between 1 and %d.",
				len(pending.unlinked)),
			PolicyAction: "onboarding",
		}
	}

	chosen := pending.unlinked[choice-1]
	if err := r.identStore.LinkAccount(chosen.Name, msg.Gateway, msg.ExternalID); err != nil {
		log.Printf("[router] link error: %v", err)
		return Reply{Text: "Something went wrong. Please try again.", PolicyAction: "onboarding"}
	}

	// Link succeeded — remove the pending entry so a stale entry can't
	// shadow this user's now-linked identity on later messages.
	r.pendingMu.Lock()
	delete(r.pendingRegs, msg.Gateway+":"+msg.ExternalID)
	r.pendingMu.Unlock()

	if err := r.identStore.ClearUnknown(ctx, msg.Gateway, msg.ExternalID); err != nil {
		log.Printf("[router] clear unknown after registration link: %v", err)
	}

	log.Printf("[router] linked %s/%s → %s (user choice)",
		msg.Gateway, msg.ExternalID, chosen.Name)
	return Reply{
		Text: fmt.Sprintf(
			"Welcome, %s! Your account is now linked. You can start chatting!",
			chosen.DisplayName),
		PolicyAction: "onboarding",
	}
}

// cleanExpiredPending drops any pendingRegistration older than 5 minutes.
// Called at the top of every unknown-account flow so the map can't grow
// unboundedly if a user starts the flow and walks away.
func (r *Router) cleanExpiredPending() {
	r.pendingMu.Lock()
	defer r.pendingMu.Unlock()
	now := time.Now()
	for key, p := range r.pendingRegs {
		if now.Sub(p.askedAt) > 5*time.Minute {
			delete(r.pendingRegs, key)
		}
	}
}

// handleSkillCommand processes parent-only skill management commands.
//
// Mutating commands (install/enable/disable) change what executable MCP
// skill servers run, so each is audit-logged with the invoking parent and
// its outcome — this path bypasses the normal policy/persistence flow.
func (r *Router) handleSkillCommand(ctx context.Context, actor string, fields []string) Reply {
	if len(fields) < 2 {
		return Reply{Text: "Skill management: skill list | skill install <name> | skill enable <name> | skill disable <name>", PolicyAction: "skill"}
	}

	cmd := strings.ToLower(fields[1])
	switch cmd {
	case "list":
		skills, err := r.registry.List()
		if err != nil {
			log.Printf("[router][skill] parent %s: list failed: %v", actor, err)
			return Reply{Text: "Skill command failed. Please try again.", PolicyAction: "error"}
		}
		if len(skills) == 0 {
			return Reply{Text: "No skills installed.", PolicyAction: "skill"}
		}
		var parts []string
		for _, s := range skills {
			parts = append(parts, fmt.Sprintf("%s — %s", s.Name, s.Description))
		}
		return Reply{Text: "Installed skills:\n" + strings.Join(parts, "\n"), PolicyAction: "skill"}

	case "install":
		if len(fields) < 3 {
			return Reply{Text: "Usage: skill install <nameOrPath>", PolicyAction: "skill"}
		}
		skill, err := r.registry.Install(ctx, fields[2])
		if err != nil {
			log.Printf("[router][skill] parent %s: install %q failed: %v", actor, fields[2], err)
			return Reply{Text: "Skill command failed. Please try again.", PolicyAction: "error"}
		}
		log.Printf("[router][skill] parent %s installed skill %q", actor, skill.Name)
		return Reply{Text: "Installed skill: " + skill.Name, PolicyAction: "skill"}

	case "enable":
		if len(fields) < 3 {
			return Reply{Text: "Usage: skill enable <name>", PolicyAction: "skill"}
		}
		if err := r.registry.Enable(fields[2]); err != nil {
			log.Printf("[router][skill] parent %s: enable %q failed: %v", actor, fields[2], err)
			return Reply{Text: "Skill command failed. Please try again.", PolicyAction: "error"}
		}
		log.Printf("[router][skill] parent %s enabled skill %q", actor, fields[2])
		return Reply{Text: "Enabled skill: " + fields[2], PolicyAction: "skill"}

	case "disable":
		if len(fields) < 3 {
			return Reply{Text: "Usage: skill disable <name>", PolicyAction: "skill"}
		}
		if err := r.registry.Disable(fields[2]); err != nil {
			log.Printf("[router][skill] parent %s: disable %q failed: %v", actor, fields[2], err)
			return Reply{Text: "Skill command failed. Please try again.", PolicyAction: "error"}
		}
		log.Printf("[router][skill] parent %s disabled skill %q", actor, fields[2])
		return Reply{Text: "Disabled skill: " + fields[2], PolicyAction: "skill"}

	default:
		return Reply{Text: "Unknown skill command: " + fields[1] + ". Try: list, install, enable, disable", PolicyAction: "skill"}
	}
}
