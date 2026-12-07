package subagent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/famclaw/famclaw/internal/receipt"
)

// TestExecute_InventedToolNarrationGated pins the subagent side of the
// outbound provenance gate: a subagent that invents a tool name gets no
// execution for it (uniform unknown-tool reply), and when it stops with a
// result-bearing answer that answer is flagged as unverified because no real
// tool_ok receipt backs it. The gate inspects receipts only, so it is
// language-neutral and independent of which tool the subagent invented.
func TestExecute_InventedToolNarrationGated(t *testing.T) {
	turn := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turn++
		var msg map[string]any
		if turn == 1 {
			msg = map[string]any{
				"role":    "assistant",
				"content": "",
				"tool_calls": []map[string]any{{
					"id":   "call_1",
					"type": "function",
					"function": map[string]any{
						"name":      "invented_tool",
						"arguments": map[string]any{"key": "val"},
					},
				}},
			}
		} else {
			msg = map[string]any{"role": "assistant", "content": "Done — the value is 42."}
		}
		resp := map[string]any{"choices": []map[string]any{{"message": msg, "finish_reason": "stop"}}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	cfg := Config{Prompt: "do a thing", LLMProfile: "test-local", MaxTurns: 5}
	deps := ExecutorDeps{Config: testConfig(server.URL), MaxTokens: 100}

	out, err := Execute(context.Background(), cfg, deps)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	want := receipt.UnverifiedResultNote + "\n\nDone — the value is 42."
	if out != want {
		t.Errorf("output = %q, want %q", out, want)
	}
	if turn != 2 {
		t.Errorf("LLM turns = %d, want 2 (one tool turn + final answer)", turn)
	}
}

// TestExecute_SucceededToolNarrationUngated is the positive control: a
// subagent whose tool completed with a real tool_ok stops with a
// result-bearing answer that must pass through without the disclosure.
func TestExecute_SucceededToolNarrationUngated(t *testing.T) {
	turn := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		turn++
		var msg map[string]any
		if turn == 1 {
			msg = map[string]any{
				"role":    "assistant",
				"content": "",
				"tool_calls": []map[string]any{{
					"id":   "call_1",
					"type": "function",
					"function": map[string]any{
						"name":      "builtin__web_fetch",
						"arguments": `{"url":"http://example.com"}`,
					},
				}},
			}
		} else {
			msg = map[string]any{"role": "assistant", "content": "final answer using the fetched page"}
		}
		resp := map[string]any{"choices": []map[string]any{{"message": msg, "finish_reason": "stop"}}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	cfg := Config{Prompt: "fetch and summarize", LLMProfile: "test-local", MaxTurns: 5, Tools: []string{"web_fetch"}}
	deps := ExecutorDeps{
		Config:      testConfig(server.URL),
		MaxTokens:   100,
		BuiltinDefs: testBuiltinDefs("builtin__web_fetch"),
		BuiltinHandler: func(context.Context, string, map[string]any) (string, error) {
			return "<html>fake page</html>", nil
		},
	}

	out, err := Execute(context.Background(), cfg, deps)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if out != "final answer using the fetched page" {
		t.Errorf("output = %q, want %q (a real tool_ok must not trigger the gate)", out, "final answer using the fetched page")
	}
	if turn != 2 {
		t.Errorf("LLM turns = %d, want 2", turn)
	}
}
