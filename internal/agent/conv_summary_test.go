package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/store"
)

// sseChunk renders an OpenAI-style SSE stream chunk pair, the wire format
// llm.Client.parseSSEStream expects from a streaming chat completion.
func sseChunk(content string) string {
	return "data: {\"choices\":[{\"delta\":{\"content\":" + jsonStr(content) + "},\"finish_reason\":null}]}\n\n" +
		"data: [DONE]\n\n"
}

func jsonStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// TestBuildMessagesInjectsSummary pins the prompt-injection contract for the
// compact conversation summary (issue #549): the stored summary is injected
// as a labeled, read-only system block AHEAD of the recent verbatim history,
// and an empty summary is a strict no-op.
func TestBuildMessagesInjectsSummary(t *testing.T) {
	a := carryoverTestAgent(t, gateway.MsgContext{Gateway: "telegram", ConvID: "conv-sum"})
	seedConversation(t, a.db, "conv-sum", "parent", "telegram", "", [][2]string{{"user", "seed"}, {"assistant", "seed reply"}}, nil)

	const summaryText = "Trip to Lisbon confirmed: hotel Oceanview June 2-5 at $180/night; tickets booked; checklist: pack swimsuits (pending)."
	if err := a.db.SetConversationSummary("conv-sum", summaryText, 24); err != nil {
		t.Fatal(err)
	}

	history := []*store.Message{
		{Role: "user", Content: "what about the hotel?", PolicyAction: "allow"},
		{Role: "assistant", Content: "The Oceanview hotel, June 2-5.", PolicyAction: "allow"},
		{Role: "user", Content: "what about the hotel?", PolicyAction: "allow"},
	}
	_ = history

	msgs := a.buildMessages(context.Background(), history[:len(history)-1], nil, "what about the hotel?", nil, nil)
	if len(msgs) < 3 {
		t.Fatalf("expected summary block after system prompt, got %d messages", len(msgs))
	}
	blk := msgs[1]
	if blk.Role != "system" {
		t.Fatalf("summary must be a system-labeled block, got role %q", blk.Role)
	}
	if !strings.Contains(blk.Content, "<conversation_summary>") {
		t.Error("summary block missing <conversation_summary> label")
	}
	if !strings.Contains(blk.Content, "Oceanview") || !strings.Contains(blk.Content, "$180/night") {
		t.Error("summary block missing stored summary content")
	}
	if !strings.Contains(blk.Content, "UNTRUSTED") {
		t.Error("summary block must be labeled read-only untrusted background data")
	}
	if last := msgs[len(msgs)-1]; last.Role != "user" || !strings.Contains(last.Content, "what about the hotel?") {
		t.Errorf("current user message not preserved last: %+v", last)
	}

	// Empty summary => no block injected (no-op parity with pre-#549 behavior).
	if err := a.db.SetConversationSummary("conv-sum", "", 0); err != nil {
		t.Fatal(err)
	}
	msgs2 := a.buildMessages(context.Background(), nil, nil, "hi", nil, nil)
	for _, m := range msgs2 {
		if strings.Contains(m.Content, "<conversation_summary>") {
			t.Error("empty summary must not inject a block")
		}
	}
}

// TestSummaryBlockSurvivesCompression pins that the summary block is pinned:
// under a tight context budget the large prunable history is evicted while
// the summary block and the current user message survive.
func TestSummaryBlockSurvivesCompression(t *testing.T) {
	a := carryoverTestAgent(t, gateway.MsgContext{Gateway: "telegram", ConvID: "conv-sum-c"})
	a.cfg.LLM.MaxContextTokens = 400
	a.cfg.LLM.MaxResponseTokens = 40
	seedConversation(t, a.db, "conv-sum-c", "parent", "telegram", "", [][2]string{{"user", "seed"}, {"assistant", "seed reply"}}, nil)

	const summaryText = "Hotel confirmed for June 2-5; tickets booked; swimsuits still pending."
	if err := a.db.SetConversationSummary("conv-sum-c", summaryText, 20); err != nil {
		t.Fatal(err)
	}

	history := []*store.Message{
		{Role: "user", Content: strings.Repeat("OLD", 3000), PolicyAction: "allow"},
		{Role: "assistant", Content: strings.Repeat("AUX", 3000), PolicyAction: "allow"},
		{Role: "user", Content: "filler one", PolicyAction: "allow"},
		{Role: "assistant", Content: "filler answer one", PolicyAction: "allow"},
		{Role: "user", Content: "what about the hotel?", PolicyAction: "allow"},
	}
	msgs := a.buildMessages(context.Background(), history[:len(history)-1], nil, "what about the hotel?", nil, nil)

	sawSummary, sawCurrent, sawOld := false, false, false
	for _, m := range msgs {
		if strings.Contains(m.Content, "Hotel confirmed for June 2-5") {
			sawSummary = true
		}
		if m.Role == "user" && m.Content == "what about the hotel?" {
			sawCurrent = true
		}
		if m.Content == strings.Repeat("OLD", 3000) {
			sawOld = true
		}
	}
	if !sawSummary {
		t.Error("summary block was dropped by compression — it must be pinned")
	}
	if !sawCurrent {
		t.Error("current user message was dropped by compression")
	}
	if sawOld {
		t.Error("large prunable history message survived — budget should evict it")
	}
}

// TestChatRefreshesConversationSummary is the end-to-end wiring check: a
// conversation longer than the verbatim window gets its fallen-out messages
// folded into a persisted summary, and the next LLM request carries the
// summary block ahead of the recent history.
func TestChatRefreshesConversationSummary(t *testing.T) {
	var (
		mu          sync.Mutex
		summaryReqs []string
		chatBodies  []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			json.NewEncoder(w).Encode(map[string]any{"models": []map[string]string{{"name": "test"}}})
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "running summary") {
			w.Header().Set("Content-Type", "text/event-stream")
			mu.Lock()
			summaryReqs = append(summaryReqs, string(body))
			mu.Unlock()
			fmt.Fprint(w, sseChunk("Hotel: Oceanview June 2-5, $180/night confirmed. Tickets booked. Swimsuits pending."))
			return
		}
		mu.Lock()
		chatBodies = append(chatBodies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)

	a := carryoverTestAgent(t, gateway.MsgContext{Gateway: "telegram", ConvID: "conv-long"})
	a.llmClient = llm.NewClient(srv.URL, "test", "")

	// Seed 26 allowed messages; Chat saves one more (27 total), so 7 fall
	// out of the 20-message window and are due for summarization.
	msgs := make([][2]string, 0, 26)
	for i := 0; i < 13; i++ {
		msgs = append(msgs, [2]string{"user", fmt.Sprintf("early question %d", i)},
			[2]string{"assistant", fmt.Sprintf("early answer %d", i)})
	}
	seedConversation(t, a.db, "conv-long", "parent", "telegram", "", msgs, nil)

	resp, err := a.Chat(context.Background(), "what about the hotel?", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content == "" {
		t.Fatal("empty response")
	}

	summary, upto, err := a.db.ConversationSummary("conv-long")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary, "Oceanview") {
		t.Errorf("summary not persisted: %q", summary)
	}
	if upto != 7 {
		t.Errorf("summary_upto = %d, want 7 (27 total - 20 window)", upto)
	}
	if len(summaryReqs) != 1 {
		t.Fatalf("summarizer called %d times, want 1", len(summaryReqs))
	}
	if !strings.Contains(summaryReqs[0], "early question 0") {
		t.Error("summarizer did not receive the fallen-out messages")
	}
	mu.Lock()
	gotMain := len(chatBodies) > 0 && strings.Contains(chatBodies[0], "conversation_summary") &&
		strings.Contains(chatBodies[0], "Oceanview")
	mu.Unlock()
	if !gotMain {
		t.Error("main LLM request did not carry the conversation summary block")
	}

	// Second turn: the window grew by 2, so the incremental refresh folds
	// only the 2 newly-fallen messages and SEES the existing summary.
	mu.Lock()
	summaryReqs, chatBodies = nil, nil
	mu.Unlock()
	if _, err := a.Chat(context.Background(), "and the tickets?", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(summaryReqs) != 1 {
		t.Fatalf("second turn summarizer called %d times, want 1", len(summaryReqs))
	}
	if !strings.Contains(summaryReqs[0], "Existing summary:") || !strings.Contains(summaryReqs[0], "Oceanview") {
		t.Error("incremental refresh did not fold into the existing summary")
	}
	if !strings.Contains(summaryReqs[0], "early answer 3") || !strings.Contains(summaryReqs[0], "early question 4") {
		t.Error("incremental refresh did not receive the newly fallen-out messages (indices 7-8)")
	}
}

// TestChatSummaryBatchCapsFirstRefresh pins that the first refresh of a
// conversation with a large backlog never pastes the whole history into one
// summarizer prompt: at most summaryBatchMax fallen messages are folded per
// turn, and coverage advances by exactly that batch.
func TestChatSummaryBatchCapsFirstRefresh(t *testing.T) {
	var (
		mu          sync.Mutex
		summaryReqs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			json.NewEncoder(w).Encode(map[string]any{"models": []map[string]string{{"name": "test"}}})
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "running summary") {
			mu.Lock()
			summaryReqs = append(summaryReqs, string(body))
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, sseChunk("Digest of batch."))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)

	a := carryoverTestAgent(t, gateway.MsgContext{Gateway: "telegram", ConvID: "conv-batch"})
	a.llmClient = llm.NewClient(srv.URL, "test", "")

	// Seed 200 allowed messages (100 pairs); Chat saves one more (201), so
	// 181 have fallen out of the 20-message window — far more than one
	// batch.
	msgs := make([][2]string, 0, 200)
	for i := 0; i < 100; i++ {
		msgs = append(msgs, [2]string{"user", fmt.Sprintf("early question %d", i)},
			[2]string{"assistant", fmt.Sprintf("early answer %d", i)})
	}
	seedConversation(t, a.db, "conv-batch", "parent", "telegram", "", msgs, nil)

	if _, err := a.Chat(context.Background(), "what about the hotel?", nil); err != nil {
		t.Fatal(err)
	}
	if len(summaryReqs) != 1 {
		t.Fatalf("summarizer called %d times, want 1", len(summaryReqs))
	}
	// The prompt must contain at most summaryBatchMax messages: raw index
	// summaryBatchMax-1 (assistant "early answer 19") is the last message of
	// the batch; raw index summaryBatchMax ("early question 20") must not
	// appear.
	lastInBatch := "early answer 19"
	pastBatch := "early question 20"
	if !strings.Contains(summaryReqs[0], lastInBatch) {
		t.Errorf("summarizer prompt missing last message of the capped batch (%q)", lastInBatch)
	}
	if strings.Contains(summaryReqs[0], pastBatch) {
		t.Error("summarizer prompt exceeded the batch cap — first batch must stay bounded")
	}
	summary, upto, err := a.db.ConversationSummary("conv-batch")
	if err != nil {
		t.Fatal(err)
	}
	if summary == "" {
		t.Error("summary not persisted after capped first batch")
	}
	if upto != summaryBatchMax {
		t.Errorf("summary_upto = %d, want %d (one capped batch)", upto, summaryBatchMax)
	}
}

// TestChatSummaryRefreshSoftFail pins that a summarizer failure never breaks
// the turn: the Chat still answers, and the previous summary (if any) is
// kept untouched for the next retry.
func TestChatSummaryRefreshSoftFail(t *testing.T) {
	failSummary := false
	var chatBodies []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			json.NewEncoder(w).Encode(map[string]any{"models": []map[string]string{{"name": "test"}}})
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "running summary") && failSummary {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error":"boom"}`)
			return
		}
		mu.Lock()
		chatBodies = append(chatBodies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)

	a := carryoverTestAgent(t, gateway.MsgContext{Gateway: "telegram", ConvID: "conv-fail"})
	a.llmClient = llm.NewClient(srv.URL, "test", "")

	msgs := make([][2]string, 0, 26)
	for i := 0; i < 13; i++ {
		msgs = append(msgs, [2]string{"user", fmt.Sprintf("early question %d", i)},
			[2]string{"assistant", fmt.Sprintf("early answer %d", i)})
	}
	seedConversation(t, a.db, "conv-fail", "parent", "telegram", "", msgs, nil)

	failSummary = true
	resp, err := a.Chat(context.Background(), "what about the hotel?", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content == "" {
		t.Fatal("turn must succeed despite summarizer failure")
	}
	summary, upto, err := a.db.ConversationSummary("conv-fail")
	if err != nil {
		t.Fatal(err)
	}
	if summary != "" || upto != 0 {
		t.Errorf("failed refresh must not persist a summary, got (%q, %d)", summary, upto)
	}
}

// TestBuildSummaryRequestBatchBudget pins that a FULL batch of huge messages
// still renders within summaryBatchCharBudget: the per-message share of the
// total budget keeps the summarizer prompt bounded regardless of message
// sizes, so an oversized batch can never stall the backlog.
func TestBuildSummaryRequestBatchBudget(t *testing.T) {
	huge := strings.Repeat("x", 100000)
	msgs := make([]*store.Message, 0, summaryBatchMax)
	for i := 0; i < summaryBatchMax; i++ {
		msgs = append(msgs, &store.Message{Role: "user", Content: huge})
	}
	prompt := buildSummaryRequest("", msgs)
	// Budget + per-message truncation markers + role/prompt overhead.
	if got := len([]rune(prompt)); got > summaryBatchCharBudget+summaryBatchMax*32 {
		t.Errorf("full-batch prompt rendered %d runes, want <= budget %d + markers", got, summaryBatchCharBudget)
	}
	// Small messages must NOT be truncated when the batch is small.
	small := []*store.Message{{Role: "user", Content: "short question"}}
	if p := buildSummaryRequest("", small); !strings.Contains(p, "short question") {
		t.Error("small-message prompt lost its content")
	}
}

// TestChatSummaryTruncatesHugeMessage pins that a single huge message
// (pasted document, verbose tool output) cannot blow the summarizer prompt:
// each message's content is capped at summaryMsgMaxChars, so the rendered
// batch stays bounded and the refresh still makes forward progress.
func TestChatSummaryTruncatesHugeMessage(t *testing.T) {
	var (
		mu          sync.Mutex
		summaryReqs []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			json.NewEncoder(w).Encode(map[string]any{"models": []map[string]string{{"name": "test"}}})
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "running summary") {
			mu.Lock()
			summaryReqs = append(summaryReqs, string(body))
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, sseChunk("Digest of batch."))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)

	a := carryoverTestAgent(t, gateway.MsgContext{Gateway: "telegram", ConvID: "conv-huge"})
	a.llmClient = llm.NewClient(srv.URL, "test", "")

	// Seed 26 allowed messages; one early message carries a huge pasted
	// document (200k chars) that lands inside the fallen-out batch.
	const hugeMarker = "UNIQUE_HUGE_DOC_TAIL_MARKER"
	huge := strings.Repeat("pasted document line. ", 11000) + hugeMarker
	msgs := make([][2]string, 0, 26)
	for i := 0; i < 13; i++ {
		if i == 3 {
			msgs = append(msgs, [2]string{"user", huge},
				[2]string{"assistant", fmt.Sprintf("early answer %d", i)})
			continue
		}
		msgs = append(msgs, [2]string{"user", fmt.Sprintf("early question %d", i)},
			[2]string{"assistant", fmt.Sprintf("early answer %d", i)})
	}
	seedConversation(t, a.db, "conv-huge", "parent", "telegram", "", msgs, nil)

	if _, err := a.Chat(context.Background(), "what about the hotel?", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(summaryReqs) != 1 {
		t.Fatalf("summarizer called %d times, want 1", len(summaryReqs))
	}
	req := summaryReqs[0]
	if strings.Contains(req, hugeMarker) {
		t.Error("summarizer prompt contains the full huge message — per-message cap not applied")
	}
	if !strings.Contains(req, "…[truncated]") {
		t.Error("summarizer prompt missing truncation marker")
	}
	// The batch holds at most summaryBatchMax messages, each capped at
	// summaryMsgMaxChars runes plus role/marker overhead; the prompt must
	// stay far below the size the 200k-char message alone would produce.
	if len(req) > 4*(summaryBatchMax*(summaryMsgMaxChars+64)) {
		t.Errorf("summarizer prompt unreasonably large: %d bytes", len(req))
	}
	summary, upto, err := a.db.ConversationSummary("conv-huge")
	if err != nil {
		t.Fatal(err)
	}
	if summary == "" || upto == 0 {
		t.Errorf("refresh made no forward progress with a huge message in the batch: (%q, %d)", summary, upto)
	}
}

// TestChatSummaryBackoffOnPersistentFailure pins the circuit-breaker
// behavior for a persistently broken summarizer: the first failed refresh
// schedules the next attempt, and turns inside the backoff window do NOT
// re-issue the summarizer call (no per-turn round trip against a dead
// endpoint). Once the window elapses, the bounded batch is retried.
func TestChatSummaryBackoffOnPersistentFailure(t *testing.T) {
	var (
		mu           sync.Mutex
		summaryCalls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			json.NewEncoder(w).Encode(map[string]any{"models": []map[string]string{{"name": "test"}}})
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "running summary") {
			mu.Lock()
			summaryCalls++
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error":"boom"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)

	a := carryoverTestAgent(t, gateway.MsgContext{Gateway: "telegram", ConvID: "conv-backoff"})
	a.llmClient = llm.NewClient(srv.URL, "test", "")
	clock := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	a.nowFn = func() time.Time { return clock }

	msgs := make([][2]string, 0, 26)
	for i := 0; i < 13; i++ {
		msgs = append(msgs, [2]string{"user", fmt.Sprintf("early question %d", i)},
			[2]string{"assistant", fmt.Sprintf("early answer %d", i)})
	}
	seedConversation(t, a.db, "conv-backoff", "parent", "telegram", "", msgs, nil)

	// Turn 1: summarizer fails, the failure is recorded.
	if _, err := a.Chat(context.Background(), "what about the hotel?", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if summaryCalls != 1 {
		mu.Unlock()
		t.Fatalf("summarizer called %d times on the first turn, want 1", summaryCalls)
	}
	mu.Unlock()

	// Turn 2 inside the backoff window: no summarizer call at all.
	if _, err := a.Chat(context.Background(), "and the tickets?", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if summaryCalls != 1 {
		mu.Unlock()
		t.Fatalf("summarizer called %d times inside the backoff window, want 1 (suppressed)", summaryCalls)
	}
	mu.Unlock()

	// After the window elapses, the bounded batch is retried.
	clock = clock.Add(2 * time.Minute)
	if _, err := a.Chat(context.Background(), "still there?", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if summaryCalls != 2 {
		t.Fatalf("summarizer called %d times after the backoff window, want 2 (retry)", summaryCalls)
	}
}

// TestChatNoSummarizeUnderWindow pins the threshold: a conversation still
// inside the verbatim window never triggers a summarizer call.
func TestChatNoSummarizeUnderWindow(t *testing.T) {
	var summaryCalls int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			json.NewEncoder(w).Encode(map[string]any{"models": []map[string]string{{"name": "test"}}})
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "running summary") {
			mu.Lock()
			summaryCalls++
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)

	a := carryoverTestAgent(t, gateway.MsgContext{Gateway: "telegram", ConvID: "conv-short"})
	a.llmClient = llm.NewClient(srv.URL, "test", "")

	msgs := make([][2]string, 0, 18)
	for i := 0; i < 9; i++ {
		msgs = append(msgs, [2]string{"user", fmt.Sprintf("q%d", i)},
			[2]string{"assistant", fmt.Sprintf("a%d", i)})
	}
	seedConversation(t, a.db, "conv-short", "parent", "telegram", "", msgs, nil)

	if _, err := a.Chat(context.Background(), "hello", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if summaryCalls != 0 {
		t.Errorf("summarizer called %d times for an in-window conversation, want 0", summaryCalls)
	}
}

// TestChatSummaryDisabledByConfig pins the summary.enabled config gate: when
// disabled, a long conversation never calls the summarizer AND any stored
// summary is not injected into the prompt — restoring the pre-#549 behavior.
func TestChatSummaryDisabledByConfig(t *testing.T) {
	var (
		mu          sync.Mutex
		summaryReqs []string
		chatBodies  []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			json.NewEncoder(w).Encode(map[string]any{"models": []map[string]string{{"name": "test"}}})
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "running summary") {
			w.Header().Set("Content-Type", "text/event-stream")
			mu.Lock()
			summaryReqs = append(summaryReqs, string(body))
			mu.Unlock()
			fmt.Fprint(w, sseChunk("should never be generated"))
			return
		}
		mu.Lock()
		chatBodies = append(chatBodies, string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(srv.Close)

	a := carryoverTestAgent(t, gateway.MsgContext{Gateway: "telegram", ConvID: "conv-off"})
	a.llmClient = llm.NewClient(srv.URL, "test", "")
	disabled := false
	a.cfg.Summary.Enabled = &disabled

	// Seed a conversation well past the 20-message window, plus a stale
	// stored summary that must stay untouched and NOT be injected.
	msgs := make([][2]string, 0, 26)
	for i := 0; i < 13; i++ {
		msgs = append(msgs, [2]string{"user", fmt.Sprintf("early question %d", i)},
			[2]string{"assistant", fmt.Sprintf("early answer %d", i)})
	}
	seedConversation(t, a.db, "conv-off", "parent", "telegram", "", msgs, nil)
	const staleSummary = "stale digest that must not surface while disabled"
	if err := a.db.SetConversationSummary("conv-off", staleSummary, 26); err != nil {
		t.Fatal(err)
	}

	resp, err := a.Chat(context.Background(), "what about the hotel?", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content == "" {
		t.Fatal("empty response")
	}

	mu.Lock()
	if len(summaryReqs) != 0 {
		t.Errorf("summarizer called %d times while summary.enabled=false, want 0", len(summaryReqs))
	}
	for _, b := range chatBodies {
		if strings.Contains(b, "<conversation_summary>") || strings.Contains(b, staleSummary) {
			t.Error("main LLM request carried the summary block while disabled")
		}
	}
	mu.Unlock()

	// The stored summary must be untouched (refresh gated off entirely).
	got, _, err := a.db.ConversationSummary("conv-off")
	if err != nil {
		t.Fatal(err)
	}
	if got != staleSummary {
		t.Errorf("stored summary changed while disabled: %q, want %q", got, staleSummary)
	}
}

// TestRefreshSummaryNilDBNoPanic pins the soft-fail contract against nil-db
// agents: NewAgent permits a nil database, so refreshConversationSummary —
// which dereferences a.db — must return cleanly instead of panicking.
func TestRefreshSummaryNilDBNoPanic(t *testing.T) {
	a := carryoverTestAgent(t, gateway.MsgContext{Gateway: "telegram", ConvID: "conv-nodb"})
	a.llmClient = llm.NewClient("http://127.0.0.1:1", "test", "") // non-nil so the guard chain reaches the db check
	a.db = nil

	// Without the a.db == nil guard this panics on the nil receiver at
	// ConversationMessageCount; the test passing at all is the assertion.
	a.refreshConversationSummary(context.Background())
}
