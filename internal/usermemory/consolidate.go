package usermemory

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/store"
)

// DefaultExtractWindow is how many recent conversation messages per user the
// consolidation pass scans for durable facts when extraction is enabled.
const DefaultExtractWindow = 60

// defaultExtractTimeout bounds one user's LLM extraction call so a slow or
// hung backend cannot stall the whole pass.
const defaultExtractTimeout = 120 * time.Second

// maxExistingMemoriesChars caps the "existing memories" section of the
// extraction prompt so a user at the memory cap cannot produce a huge prompt
// (and token bill) on every consolidation tick.
const maxExistingMemoriesChars = 8000

// defaultInterval is the fallback tick gap when Start is called without a
// positive interval (time.NewTicker panics on non-positive durations).
const defaultInterval = 6 * time.Hour

// Consolidator is the opt-in "sleep-time" background pass for user memories
// (issue #556). Each pass, per user:
//
//  1. (optional) extracts durable facts from the recent conversation window
//     via one bounded LLM call and upserts them,
//  2. deduplicates rows that carry the same normalized value (pinned or
//     most-recently-updated wins),
//  3. prunes unpinned rows beyond MaxMemoriesPerUser, newest first.
//
// It only ever touches the user_memories table — family-state facts,
// approvals, and conversation history are out of scope by construction.
// When ChatterFor is nil the pass degrades to dedup + prune only.
type Consolidator struct {
	store      *Store
	chatterFor func(userName string) (llm.Chatter, error)
	users      []string // empty = every user with at least one memory
	interval   time.Duration
	window     int
	extractTTL time.Duration

	mu     sync.Mutex
	cancel context.CancelFunc
}

// ConsolidatorOption customizes a Consolidator.
type ConsolidatorOption func(*Consolidator)

// WithChatterFor wires the LLM extraction step. Without it the consolidator
// still deduplicates and prunes, but never calls an LLM.
func WithChatterFor(f func(userName string) (llm.Chatter, error)) ConsolidatorOption {
	return func(c *Consolidator) { c.chatterFor = f }
}

// WithUsers restricts consolidation to the given user names (default: all
// users that have memories).
func WithUsers(users []string) ConsolidatorOption {
	return func(c *Consolidator) { c.users = users }
}

// WithInterval overrides the tick gap. <=0 is ignored.
func WithInterval(d time.Duration) ConsolidatorOption {
	return func(c *Consolidator) {
		if d > 0 {
			c.interval = d
		}
	}
}

// WithExtractWindow overrides how many recent messages per user feed the
// extraction prompt. <=0 is ignored.
func WithExtractWindow(n int) ConsolidatorOption {
	return func(c *Consolidator) {
		if n > 0 {
			c.window = n
		}
	}
}

// WithExtractTimeout overrides the per-user LLM extraction deadline. <=0 is ignored.
func WithExtractTimeout(d time.Duration) ConsolidatorOption {
	return func(c *Consolidator) {
		if d > 0 {
			c.extractTTL = d
		}
	}
}

// NewConsolidator builds a Consolidator over the shared *store.DB.
func NewConsolidator(db *store.DB, interval time.Duration, opts ...ConsolidatorOption) *Consolidator {
	c := &Consolidator{
		store:      NewStore(db),
		interval:   interval,
		window:     DefaultExtractWindow,
		extractTTL: defaultExtractTimeout,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Start launches the background ticker. It runs one consolidation pass
// immediately (so a restart converges quickly) and then every interval.
// Calling Start twice is a no-op; Stop cancels the loop.
func (c *Consolidator) Start(ctx context.Context) {
	c.mu.Lock()
	if c.cancel != nil {
		c.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	c.mu.Unlock()

	interval := c.interval
	if interval <= 0 {
		interval = defaultInterval
	}

	go func() {
		c.RunOnce(runCtx)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-t.C:
				c.RunOnce(runCtx)
			}
		}
	}()
}

// Stop halts the background loop started by Start. Safe to call when never
// started, and safe to call multiple times.
func (c *Consolidator) Stop() {
	c.mu.Lock()
	cancel := c.cancel
	c.cancel = nil
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// RunOnce executes one consolidation pass for every target user. It is
// exported so tests (and a manual trigger) can drive it deterministically.
// A pass that panics or errors for one user never blocks the others.
func (c *Consolidator) RunOnce(ctx context.Context) {
	users := c.users
	if len(users) == 0 {
		names, err := c.store.memoryUserNames(ctx)
		if err != nil {
			slog.Warn("memory consolidation: list users", "error", err)
			return
		}
		users = names
	}
	for _, u := range users {
		if ctx.Err() != nil {
			return
		}
		c.consolidateUser(ctx, u)
	}
}

func (c *Consolidator) consolidateUser(ctx context.Context, userName string) {
	if c.chatterFor != nil {
		if err := c.extract(ctx, userName); err != nil {
			slog.Warn("memory consolidation: extract", "user", userName, "error", err)
		}
	}
	if err := c.dedupe(ctx, userName); err != nil {
		slog.Warn("memory consolidation: dedupe", "user", userName, "error", err)
	}
	if err := c.prune(ctx, userName); err != nil {
		slog.Warn("memory consolidation: prune", "user", userName, "error", err)
	}
}

// extract asks the configured LLM backend for durable facts in the recent
// conversation window and upserts whatever valid JSON it returns.
func (c *Consolidator) extract(ctx context.Context, userName string) error {
	chatter, err := c.chatterFor(userName)
	if err != nil || chatter == nil {
		return nil // no backend for this user — skip extraction silently
	}
	msgs, err := c.store.db.RecentMessagesByUser(ctx, userName, c.window)
	if err != nil {
		return fmt.Errorf("load recent messages: %w", err)
	}
	if len(msgs) == 0 {
		return nil
	}

	existing, err := c.store.ListMemories(ctx, userName, "")
	if err != nil {
		return fmt.Errorf("list memories: %w", err)
	}

	callCtx, cancel := context.WithTimeout(ctx, c.extractTTL)
	defer cancel()

	reply, err := chatter.ChatSync(callCtx, buildExtractionPrompt(userName, msgs, existing), 0.0, 1024)
	if err != nil {
		return fmt.Errorf("extraction call: %w", err)
	}
	cands, err := parseExtractedMemories(reply)
	if err != nil {
		return fmt.Errorf("parse extraction reply: %w", err)
	}
	for _, cand := range cands {
		m := &Memory{UserName: userName, Category: cand.Category, Label: cand.Label, Value: cand.Value}
		if err := c.store.UpsertMemory(ctx, m); err != nil {
			slog.Warn("memory consolidation: upsert extracted", "user", userName,
				"category", cand.Category, "label", cand.Label, "error", err)
		}
	}
	if len(cands) > 0 {
		slog.Info("memory consolidation: extracted memories", "user", userName, "count", len(cands))
	}
	return nil
}

type extractedMemory struct {
	Category string `json:"category"`
	Label    string `json:"label"`
	Value    string `json:"value"`
}

// parseExtractedMemories decodes the LLM reply, tolerating markdown code
// fences and stray prose around the JSON object. Invalid or empty entries
// are dropped, not fatal — one bad candidate must not lose the rest.
func parseExtractedMemories(reply string) ([]extractedMemory, error) {
	body := strings.TrimSpace(reply)
	body = strings.TrimPrefix(body, "```json")
	body = strings.TrimPrefix(body, "```")
	body = strings.TrimSuffix(body, "```")
	if i := strings.Index(body, "{"); i >= 0 {
		if j := strings.LastIndex(body, "}"); j > i {
			body = body[i : j+1]
		}
	}
	var doc struct {
		Memories []extractedMemory `json:"memories"`
	}
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		return nil, fmt.Errorf("decoding extraction reply: %w", err)
	}
	out := doc.Memories[:0:0]
	for _, m := range doc.Memories {
		m.Category = strings.TrimSpace(m.Category)
		m.Label = strings.TrimSpace(m.Label)
		m.Value = strings.TrimSpace(m.Value)
		if m.Category == "" || m.Label == "" || !ValidMemoryValue(m.Value) {
			continue
		}
		out = append(out, m)
	}
	return out, nil
}

func buildExtractionPrompt(userName string, msgs []*store.Message, existing []Memory) []llm.Message {
	var b strings.Builder
	b.WriteString("You are the memory librarian for one family member. From the recent conversation below, list durable facts worth remembering long-term (preferences, allergies, important dates, people, pets, routines). Ignore transient chit-chat, questions, and anything already covered by the existing memories. Reply with ONLY a JSON object: {\"memories\": [{\"category\": \"...\", \"label\": \"...\", \"value\": \"...\"}]}. If nothing is durable, reply {\"memories\": []}.\n\n")
	b.WriteString("Existing memories (do not duplicate):\n")
	if len(existing) == 0 {
		b.WriteString("(none)\n")
	} else {
		// Bound the section so a user at the 100-memory cap with near-max
		// values cannot produce a ~200 KB prompt every consolidation tick.
		used := 0
		omitted := 0
		for _, m := range existing {
			line := fmt.Sprintf("- [%s/%s] %s\n", m.Category, m.Label, truncate(m.Value, 300))
			if used+len(line) > maxExistingMemoriesChars {
				omitted++
				continue
			}
			b.WriteString(line)
			used += len(line)
		}
		if omitted > 0 {
			fmt.Fprintf(&b, "(+%d more memories omitted for size)\n", omitted)
		}
	}
	b.WriteString("\nRecent conversation (oldest first):\n")
	// RecentMessagesByUser returns newest first; flip for chronological order.
	for i := len(msgs) - 1; i >= 0; i-- {
		fmt.Fprintf(&b, "%s: %s\n", msgs[i].Role, truncate(msgs[i].Content, 500))
	}
	return []llm.Message{{Role: "user", Content: b.String()}}
}

// truncate cuts s to at most n bytes without splitting a multi-byte rune.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// normalizeValue produces the dedup key: lowercased, trimmed, whitespace-
// collapsed. Two memories with the same normalized value are duplicates.
func normalizeValue(v string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(v))), " ")
}

// dedupe removes duplicate rows within the same category AND label, keeping
// the pinned row or the most-recently-updated one per normalized value. The
// label is part of the key because rows with different labels are distinct
// facts even when their values match (e.g. health/allergy "peanuts" vs
// health/medication "peanuts"); merging those silently lost data.
func (c *Consolidator) dedupe(ctx context.Context, userName string) error {
	memos, err := c.store.ListMemories(ctx, userName, "")
	if err != nil {
		return err
	}
	byValue := make(map[string][]Memory, len(memos))
	for _, m := range memos {
		if normalizeValue(m.Value) == "" {
			continue
		}
		k := m.Category + "\x00" + normalizeValue(m.Label) + "\x00" + normalizeValue(m.Value)
		byValue[k] = append(byValue[k], m)
	}
	for _, group := range byValue {
		if len(group) < 2 {
			continue
		}
		sort.SliceStable(group, func(i, j int) bool {
			if group[i].Pinned != group[j].Pinned {
				return group[i].Pinned
			}
			return group[i].UpdatedAt.After(group[j].UpdatedAt)
		})
		for _, loser := range group[1:] {
			if _, err := c.store.DeleteMemory(ctx, userName, loser.ID); err != nil {
				return fmt.Errorf("delete duplicate memory %d: %w", loser.ID, err)
			}
			slog.Info("memory consolidation: deduplicated", "user", userName, "id", loser.ID,
				"category", loser.Category, "label", loser.Label, "value", loser.Value)
		}
	}
	return nil
}

// prune removes unpinned rows beyond the per-user cap, keeping the
// pinned rows and the most-recently-updated unpinned ones.
func (c *Consolidator) prune(ctx context.Context, userName string) error {
	memos, err := c.store.ListMemories(ctx, userName, "")
	if err != nil {
		return err
	}
	if len(memos) <= MaxMemoriesPerUser {
		return nil
	}
	sort.SliceStable(memos, func(i, j int) bool {
		if memos[i].Pinned != memos[j].Pinned {
			return memos[i].Pinned
		}
		return memos[i].UpdatedAt.After(memos[j].UpdatedAt)
	})
	// Only unpinned rows count against the cap, consistent with the
	// UpsertMemory eviction SQL (pinned = 0). Breaking on the first pinned
	// row would stop enforcement entirely once a user has at least
	// MaxMemoriesPerUser pinned rows.
	unpinned := 0
	for _, m := range memos {
		if m.Pinned {
			continue
		}
		unpinned++
		if unpinned <= MaxMemoriesPerUser {
			continue
		}
		if _, err := c.store.DeleteMemory(ctx, userName, m.ID); err != nil {
			return fmt.Errorf("prune memory %d: %w", m.ID, err)
		}
	}
	return nil
}
