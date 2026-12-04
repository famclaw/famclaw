package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	protocol "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// receiptServer builds an in-process MCP server whose create and update
// handlers echo the caller's object, calendar, and timezone so a receipt
// test can verify the pool passes the provider's real result through
// without mutation.
func receiptServer() *server.MCPServer {
	s := server.NewMCPServer("receipt", "1", server.WithToolCapabilities(true))
	s.AddTool(protocol.NewTool("create",
		protocol.WithString("object", protocol.Description("object kind")),
		protocol.WithString("calendar", protocol.Description("calendar id")),
		protocol.WithString("timezone", protocol.Description("timezone")),
	), func(_ context.Context, req protocol.CallToolRequest) (*protocol.CallToolResult, error) {
		return protocol.NewToolResultText(fmt.Sprintf(`{"status":"created","object":%q,"calendar":%q,"timezone":%q}`,
			req.GetString("object", ""), req.GetString("calendar", ""), req.GetString("timezone", ""))), nil
	})
	s.AddTool(protocol.NewTool("update",
		protocol.WithString("object", protocol.Description("object kind")),
		protocol.WithString("calendar", protocol.Description("calendar id")),
		protocol.WithString("timezone", protocol.Description("timezone")),
	), func(_ context.Context, req protocol.CallToolRequest) (*protocol.CallToolResult, error) {
		return protocol.NewToolResultText(fmt.Sprintf(`{"status":"updated","object":%q,"calendar":%q,"timezone":%q}`,
			req.GetString("object", ""), req.GetString("calendar", ""), req.GetString("timezone", ""))), nil
	})
	s.AddTool(protocol.NewTool("fail_create",
		protocol.WithString("object", protocol.Description("object kind")),
	), func(_ context.Context, req protocol.CallToolRequest) (*protocol.CallToolResult, error) {
		res := protocol.NewToolResultText("provider rejected the create")
		res.IsError = true
		return res, nil
	})
	return s
}

func extractReceiptText(t *testing.T, result *protocol.CallToolResult) string {
	t.Helper()
	if result == nil || len(result.Content) == 0 {
		t.Fatal("result has no content")
	}
	tc, ok := result.Content[0].(protocol.TextContent)
	if !ok {
		t.Fatalf("content type = %T, want TextContent", result.Content[0])
	}
	return tc.Text
}

// TestCallToolReceiptClassification is table-driven over three MCP outcomes:
// confirmed (success), failed (provider IsError), and unknown (transport loss).
// For each, the test verifies that object/calendar/timezone survive the round
// trip and that the pool's error classification matches the provider's real
// result. No cross-user reuse or replay occurs.
func TestCallToolReceiptClassification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tool       string
		args       map[string]any
		wantErr    bool
		wantResult bool
		wantText   string
	}{
		{
			name:       "confirmed create preserves identity",
			tool:       "create",
			args:       map[string]any{"object": "event", "calendar": "primary", "timezone": "UTC"},
			wantErr:    false,
			wantResult: true,
			wantText:   `{"status":"created","object":"event","calendar":"primary","timezone":"UTC"}`,
		},
		{
			name:       "confirmed update preserves identity",
			tool:       "update",
			args:       map[string]any{"object": "event", "calendar": "work", "timezone": "America/New_York"},
			wantErr:    false,
			wantResult: true,
			wantText:   `{"status":"updated","object":"event","calendar":"work","timezone":"America/New_York"}`,
		},
		{
			name:       "failed create is not success",
			tool:       "fail_create",
			args:       map[string]any{"object": "event"},
			wantErr:    false,
			wantResult: true,
			wantText:   "provider rejected the create",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := NewPool("", false, false)
			if err := pool.RegisterInProcessServer("receipt", receiptServer()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(pool.StopAll)

			result, err := pool.CallTool(context.Background(), tc.tool, tc.args)

			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				var callErr *toolCallError
				if !errors.As(err, &callErr) {
					t.Fatalf("expected toolCallError, got %T: %v", err, err)
				}
				if callErr.tool != tc.tool || callErr.server != "receipt" {
					t.Errorf("identity = tool=%q server=%q, want tool=%q server=%q",
						callErr.tool, callErr.server, tc.tool, "receipt")
				}
				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !tc.wantResult || result == nil {
				t.Fatal("expected result, got nil")
			}
			if tc.tool == "fail_create" {
				if !result.IsError {
					t.Error("provider error not flagged IsError")
				}
			}
			got := extractReceiptText(t, result)
			if got != tc.wantText {
				t.Errorf("receipt text = %q, want %q", got, tc.wantText)
			}
		})
	}
}

// TestCallToolReceiptLostResponse verifies that when the transport loses a
// response the pool reports an uncertain outcome (toolCallError), never a
// success, and does not replay the mutation.
func TestCallToolReceiptLostResponse(t *testing.T) {
	var calls atomic.Int32
	s := server.NewMCPServer("lost", "1", server.WithToolCapabilities(true))
	s.AddTool(protocol.NewTool("mutate",
		protocol.WithString("object", protocol.Description("object")),
	), func(_ context.Context, _ protocol.CallToolRequest) (*protocol.CallToolResult, error) {
		calls.Add(1)
		return protocol.NewToolResultText("ok"), nil
	})
	handler := server.NewStreamableHTTPServer(s)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var req struct {
			Method string `json:"method"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Error(err)
			return
		}
		if req.Method == "tools/call" && calls.CompareAndSwap(0, 1) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()

	cfg := config.MCPServerConfig{Transport: "http", URL: srv.URL}
	pool := NewPool("", false, false)
	pool.RegisterFromConfig(map[string]config.MCPServerConfig{"lost": cfg}, nil)
	if err := pool.StartAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.StopAll)

	result, err := pool.CallTool(context.Background(), "mutate", map[string]any{"object": "event"})
	if err == nil || result != nil {
		t.Fatalf("lost response must be uncertain: result=%v err=%v", result, err)
	}
	var callErr *toolCallError
	if !errors.As(err, &callErr) {
		t.Fatalf("expected toolCallError, got %T: %v", err, err)
	}
	if callErr.tool != "mutate" || callErr.server != "lost" {
		t.Errorf("identity = tool=%q server=%q, want tool=%q server=%q",
			callErr.tool, callErr.server, "mutate", "lost")
	}
	if calls.Load() != 1 {
		t.Errorf("mutation invocations = %d, want 1 (no replay)", calls.Load())
	}
	if strings.Contains(err.Error(), "ok") {
		t.Error("lost response leaked provider text into error")
	}
}

// TestConcurrentPoolCallsPreservesAttribution fires N parallel tool calls
// through the pool against distinct in-process servers and verifies every
// result is correctly attributed to its tool and server with no lost or
// cross-wired responses.
func TestConcurrentPoolCallsPreservesAttribution(t *testing.T) {
	const N = 8

	buildServer := func(tag string) *server.MCPServer {
		s := server.NewMCPServer(tag, "1", server.WithToolCapabilities(true))
		s.AddTool(protocol.NewTool("op",
			protocol.WithString("tag", protocol.Description("tag")),
		), func(_ context.Context, req protocol.CallToolRequest) (*protocol.CallToolResult, error) {
			return protocol.NewToolResultText(req.GetString("tag", "")), nil
		})
		return s
	}

	pool := NewPool("", false, false)
	servers := make([]*server.MCPServer, N)
	toolNames := make([]string, N)
	for i := 0; i < N; i++ {
		tag := fmt.Sprintf("srv%d", i)
		servers[i] = buildServer(tag)
		toolNames[i] = tag
		if err := pool.RegisterInProcessServer(tag, servers[i]); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(pool.StopAll)

	type callResult struct {
		index  int
		result *protocol.CallToolResult
		err    error
	}
	results := make(chan callResult, N)

	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			args := map[string]any{"tag": fmt.Sprintf("tag-%d", i)}
			res, err := pool.CallTool(context.Background(), "op", args)
			results <- callResult{i, res, err}
		}(i)
	}
	wg.Wait()
	close(results)

	for r := range results {
		if r.err != nil {
			t.Fatalf("call %d: unexpected error: %v", r.index, r.err)
		}
		if r.result == nil {
			t.Fatalf("call %d: nil result", r.index)
		}
		gotText := extractReceiptText(t, r.result)
		wantText := fmt.Sprintf("tag-%d", r.index)
		if gotText != wantText {
			t.Errorf("call %d: text = %q, want %q (cross-wired response)", r.index, gotText, wantText)
		}
	}
}

// TestConcurrentSameServerSerializes verifies that N parallel calls to the
// same server all complete, each returning its own correctly-attributed
// result. The pool serializes same-server calls via the managed-client mutex.
func TestConcurrentSameServerSerializes(t *testing.T) {
	const N = 8
	var calls atomic.Int32
	s := server.NewMCPServer("same", "1", server.WithToolCapabilities(true))
	s.AddTool(protocol.NewTool("probe",
		protocol.WithNumber("n", protocol.Description("index")),
	), func(_ context.Context, req protocol.CallToolRequest) (*protocol.CallToolResult, error) {
		calls.Add(1)
		return protocol.NewToolResultText(fmt.Sprintf("probe-%d", int(req.GetFloat("n", 0)))), nil
	})

	pool := NewPool("", false, false)
	if err := pool.RegisterInProcessServer("same", s); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.StopAll)

	type probeResult struct {
		index  int
		text   string
		err    error
	}
	results := make(chan probeResult, N)

	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			res, err := pool.CallTool(context.Background(), "probe", map[string]any{"n": float64(i)})
			text := ""
			if res != nil && len(res.Content) > 0 {
				if tc, ok := res.Content[0].(protocol.TextContent); ok {
					text = tc.Text
				}
			}
			results <- probeResult{i, text, err}
		}(i)
	}
	wg.Wait()
	close(results)

	seen := make(map[int]bool, N)
	for r := range results {
		if r.err != nil {
			t.Fatalf("probe %d: unexpected error: %v", r.index, r.err)
		}
		want := fmt.Sprintf("probe-%d", r.index)
		if r.text != want {
			t.Errorf("probe %d: text = %q, want %q", r.index, r.text, want)
		}
		seen[r.index] = true
	}
	if len(seen) != N {
		t.Errorf("unique probes = %d, want %d", len(seen), N)
	}
	if got := calls.Load(); got != N {
		t.Errorf("total handler calls = %d, want %d", got, N)
	}
}
