package usermemory

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/store"
)

// fakeChatter is a stub llm.Chatter that returns a canned reply.
type fakeChatter struct {
	reply    string
	err      error
	calls    int
	lastReqs []llm.Message
}

func (f *fakeChatter) Chat(ctx context.Context, messages []llm.Message, temp float64, maxTokens int, onToken func(string)) (string, error) {
	return f.ChatSync(ctx, messages, temp, maxTokens)
}
func (f *fakeChatter) ChatMessage(ctx context.Context, messages []llm.Message, temp float64, maxTokens int) (*llm.Message, error) {
	return &llm.Message{Role: "assistant", Content: f.reply}, f.err
}
func (f *fakeChatter) ChatWithTools(ctx context.Context, messages []llm.Message, temp float64, maxTokens int, tools []llm.ToolDef) (*llm.Message, error) {
	return &llm.Message{Role: "assistant", Content: f.reply}, f.err
}
func (f *fakeChatter) ChatSync(ctx context.Context, messages []llm.Message, temp float64, maxTokens int) (string, error) {
	f.calls++
	f.lastReqs = messages
	return f.reply, f.err
}

// deadlineChatter fails the call if the extraction context carries no
// deadline (or is already expired), proving extractTTL is actually wired.
type deadlineChatter struct{ reply string }

func (d *deadlineChatter) Chat(ctx context.Context, messages []llm.Message, temp float64, maxTokens int, onToken func(string)) (string, error) {
	return d.ChatSync(ctx, messages, temp, maxTokens)
}
func (d *deadlineChatter) ChatMessage(ctx context.Context, messages []llm.Message, temp float64, maxTokens int) (*llm.Message, error) {
	return &llm.Message{Role: "assistant", Content: d.reply}, nil
}
func (d *deadlineChatter) ChatWithTools(ctx context.Context, messages []llm.Message, temp float64, maxTokens int, tools []llm.ToolDef) (*llm.Message, error) {
	return &llm.Message{Role: "assistant", Content: d.reply}, nil
}
func (d *deadlineChatter) ChatSync(ctx context.Context, messages []llm.Message, temp float64, maxTokens int) (string, error) {
	if dl, ok := ctx.Deadline(); !ok || time.Now().After(dl) {
		return "", fmt.Errorf("extraction context has no live deadline (ok=%v)", ok)
	}
	return d.reply, nil
}

func TestConsolidator_ExtractHasLiveDeadline(t *testing.T) {
	db := newTestStore(t)
	s := NewStore(db)
	ctx := context.Background()
	if err := db.SaveMessage("conv-dl", "dl", "", "user", "I prefer window seats", "", "allow", "telegram"); err != nil {
		t.Fatalf("seed message: %v", err)
	}
	if err := s.UpsertMemory(ctx, &Memory{UserName: "dl", Category: "preferences", Label: "drink", Value: "tea"}); err != nil {
		t.Fatalf("seed memory: %v", err)
	}
	cons := NewConsolidator(db, time.Hour,
		WithChatterFor(func(string) (llm.Chatter, error) {
			return &deadlineChatter{reply: `{"memories":[{"category":"preferences","label":"seat","value":"window"}]}`}, nil
		}))
	cons.RunOnce(ctx)
	got, err := s.SearchMemories(ctx, "dl", "", "seat")
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(got) == 0 || got[0].Value != "window" {
		t.Fatalf("extraction did not persist: %+v", got)
	}
}

func newTestStore(t *testing.T) *store.DB {
	t.Helper()
	dbPath := "/tmp/consolidate_test_" + time.Now().Format("20060102150405.000000000") + ".db"
	db, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close(); os.Remove(dbPath) })
	return db
}

func TestConsolidator_StartZeroIntervalDoesNotPanic(t *testing.T) {
	db := newTestStore(t)
	cons := NewConsolidator(db, 0)
	cons.Start(context.Background())
	cons.Stop() // must not panic on time.NewTicker(0)
}

func TestParseExtractedMemories(t *testing.T) {
	tests := []struct {
		name  string
		reply string
		want  int
	}{
		{"plain json", `{"memories":[{"category":"preferences","label":"coffee","value":"black"}]}`, 1},
		{"fenced json", "```json\n{\"memories\":[{\"category\":\"p\",\"label\":\"l\",\"value\":\"v\"}]}\n```", 1},
		{"prose around json", `Sure! {"memories":[{"category":"p","label":"l","value":"v"}]} Hope that helps.`, 1},
		{"empty list", `{"memories":[]}`, 0},
		{"drops invalid entries", `{"memories":[{"category":"","label":"l","value":"v"},{"category":"p","label":"l","value":""},{"category":"p","label":"l","value":"ok"}]}`, 1},
		{"malformed json", `not json at all`, -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseExtractedMemories(tc.reply)
			if tc.want < 0 {
				if err == nil {
					t.Fatalf("expected error, got %d memories", len(got))
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != tc.want {
				t.Fatalf("got %d memories, want %d", len(got), tc.want)
			}
		})
	}
}

func TestNormalizeValue(t *testing.T) {
	tests := []struct{ in, want string }{
		{"  Black, NO Sugar  ", "black, no sugar"},
		{"black    sugar", "black sugar"},
		{"", ""},
	}
	for _, tc := range tests {
		if got := normalizeValue(tc.in); got != tc.want {
			t.Errorf("normalizeValue(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestConsolidator_ExtractsAndDedupes(t *testing.T) {
	db := newTestStore(t)
	s := NewStore(db)
	ctx := context.Background()

	// Pre-seed a memory that the extraction should NOT duplicate.
	if err := s.UpsertMemory(ctx, &Memory{
		UserName: "alice", Category: "preferences", Label: "coffee", Value: "black, no sugar",
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Extraction reads the recent conversation window — seed one message.
	if err := db.SaveMessage("conv-alice", "alice", "", "user", "I switched to green tea lately", "", "allow", "telegram"); err != nil {
		t.Fatalf("seed message: %v", err)
	}

	fc := &fakeChatter{reply: `{"memories":[
		{"category":"preferences","label":"tea","value":"green tea, no sugar"},
		{"category":"preferences","label":"coffee","value":"Black No Sugar"}
	]}`}
	cons := NewConsolidator(db, time.Hour, WithChatterFor(func(string) (llm.Chatter, error) { return fc, nil }))
	cons.RunOnce(ctx)

	memos, err := s.ListMemories(ctx, "alice", "")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	// The extraction candidate duplicating "black, no sugar" must be
	// deduped away (case-insensitive normalized match), keeping one row.
	coffeeCount := 0
	for _, m := range memos {
		if m.Label == "coffee" {
			coffeeCount++
		}
	}
	if coffeeCount != 1 {
		t.Errorf("expected 1 coffee row after dedupe, got %d (%+v)", coffeeCount, memos)
	}
	found := false
	for _, m := range memos {
		if m.Label == "tea" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected extracted tea memory, got %+v", memos)
	}
	if fc.calls == 0 {
		t.Error("expected extraction call")
	}
}

func TestConsolidator_NoChatterStillDedupes(t *testing.T) {
	db := newTestStore(t)
	s := NewStore(db)
	ctx := context.Background()

	// Two rows with the same normalized value under different keys.
	for _, m := range []*Memory{
		{UserName: "bob", Category: "a", Label: "x", Value: "same value"},
		{UserName: "bob", Category: "b", Label: "y", Value: "SAME  VALUE"},
	} {
		if err := s.UpsertMemory(ctx, m); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	cons := NewConsolidator(db, time.Hour) // no ChatterFor
	cons.RunOnce(ctx)

	memos, _ := s.ListMemories(ctx, "bob", "")
	if len(memos) != 1 {
		t.Errorf("expected dedupe to 1 row, got %d: %+v", len(memos), memos)
	}
}

func TestConsolidator_PinSurvivesPrune(t *testing.T) {
	db := newTestStore(t)
	s := NewStore(db)
	ctx := context.Background()

	// Fill beyond the cap with unpinned rows plus one pinned row that is
	// the OLDEST — eviction-by-recency alone would drop it.
	pinned := &Memory{UserName: "carol", Category: "health", Label: "allergy", Value: "peanuts"}
	if err := s.UpsertMemory(ctx, pinned); err != nil {
		t.Fatalf("seed pinned: %v", err)
	}
	if _, err := s.SetMemoryPinned(ctx, "carol", pinned.ID, true); err != nil {
		t.Fatalf("pin: %v", err)
	}
	for i := 0; i < MaxMemoriesPerUser+5; i++ {
		m := &Memory{UserName: "carol", Category: "misc", Label: fmt.Sprintf("m%03d", i), Value: fmt.Sprintf("value %d", i)}
		if err := s.UpsertMemory(ctx, m); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}

	cons := NewConsolidator(db, time.Hour)
	cons.RunOnce(ctx)

	got, err := s.GetMemoryByKey(ctx, "carol", "health", "allergy")
	if err != nil {
		t.Fatalf("pinned memory vanished after prune: %v", err)
	}
	if !got.Pinned {
		t.Error("expected pinned flag to survive")
	}
	memos, _ := s.ListMemories(ctx, "carol", "")
	unpinned := 0
	for _, m := range memos {
		if !m.Pinned {
			unpinned++
		}
	}
	if unpinned > MaxMemoriesPerUser {
		t.Errorf("expected unpinned rows <= %d, got %d", MaxMemoriesPerUser, unpinned)
	}
}

func TestConsolidator_Idempotent(t *testing.T) {
	db := newTestStore(t)
	s := NewStore(db)
	ctx := context.Background()

	if err := s.UpsertMemory(ctx, &Memory{UserName: "dave", Category: "c", Label: "l", Value: "v"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	fc := &fakeChatter{reply: `{"memories":[{"category":"c","label":"l2","value":"v2"}]}`}
	cons := NewConsolidator(db, time.Hour, WithChatterFor(func(string) (llm.Chatter, error) { return fc, nil }))

	cons.RunOnce(ctx)
	first, _ := s.ListMemories(ctx, "dave", "")
	cons.RunOnce(ctx)
	second, _ := s.ListMemories(ctx, "dave", "")

	if len(first) != len(second) {
		t.Fatalf("second pass changed count: %d -> %d", len(first), len(second))
	}
	for i := range first {
		if first[i].Label != second[i].Label || first[i].Value != second[i].Value {
			t.Errorf("row drifted: %+v vs %+v", first[i], second[i])
		}
	}
}

func TestConsolidator_ExtractionErrorIsolated(t *testing.T) {
	db := newTestStore(t)
	s := NewStore(db)
	ctx := context.Background()

	if err := s.UpsertMemory(ctx, &Memory{UserName: "erin", Category: "c", Label: "l", Value: "keep me"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	fc := &fakeChatter{err: fmt.Errorf("backend down")}
	cons := NewConsolidator(db, time.Hour, WithChatterFor(func(string) (llm.Chatter, error) { return fc, nil }))
	cons.RunOnce(ctx) // must not panic or lose existing rows

	memos, _ := s.ListMemories(ctx, "erin", "")
	if len(memos) != 1 || memos[0].Value != "keep me" {
		t.Errorf("existing memory lost on extraction error: %+v", memos)
	}
}

func TestRenderCore_Budget(t *testing.T) {
	now := time.Now()
	snap := &Snapshot{MemoriesByCategory: map[string][]Memory{
		"preferences": {
			{Label: "coffee", Value: strings.Repeat("black", 50), UpdatedAt: now},
			{Label: "tea", Value: strings.Repeat("green", 50), UpdatedAt: now.Add(-time.Hour)},
			{Label: "snack", Value: strings.Repeat("crackers", 50), UpdatedAt: now.Add(-2 * time.Hour)},
		},
	}}

	// Negative budget = unlimited (legacy behavior).
	all := snap.RenderCore(-1)
	for _, label := range []string{"coffee", "tea", "snack"} {
		if !strings.Contains(all, label) {
			t.Errorf("unlimited budget dropped %q", label)
		}
	}
	if strings.Contains(all, "recall_user_memory") {
		t.Error("unlimited render should not carry an overflow note")
	}

	// Bounded budget: the newest memory fits, the oldest is dropped.
	tiny := snap.RenderCore(500)
	if !strings.Contains(tiny, "recall_user_memory") {
		t.Errorf("expected overflow note pointing at recall tool, got: %s", tiny)
	}
	if !strings.Contains(tiny, "coffee") {
		t.Error("expected most-recent memory (coffee) in core block")
	}
	if strings.Contains(tiny, "snack") {
		t.Error("expected oldest memory (snack) to be dropped under tight budget")
	}

	// Pinned memories always ride in the core block, even past budget.
	pinnedSnap := &Snapshot{MemoriesByCategory: map[string][]Memory{
		"health": {{Label: "allergy", Value: "peanuts", Pinned: true, UpdatedAt: now.Add(-72 * time.Hour)}},
	}}
	core := pinnedSnap.RenderCore(10)
	if !strings.Contains(core, "peanuts") {
		t.Errorf("pinned memory must always be included, got: %s", core)
	}

	// Nil/empty snapshots render "".
	var nilSnap *Snapshot
	if nilSnap.RenderCore(100) != "" {
		t.Error("nil snapshot should render empty")
	}
}
