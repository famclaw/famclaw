package agentcore

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpgoserver "github.com/mark3labs/mcp-go/server"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
)

// TestSplitMCPContent is the regression test for the screenshot base64
// bug: an MCP tool result carrying an ImageContent block used to be
// JSON-stringified wholesale into the transcript. The splitter must keep
// text and images separate.
func TestSplitMCPContent(t *testing.T) {
	const b64 = "ZmFrZS1zY3JlZW4tYmFzZTY0" // "fake-screen-base64"
	cases := []struct {
		name       string
		content    []mcpgo.Content
		wantText   string
		wantImages []string
	}{
		{
			name:       "text only",
			content:    []mcpgo.Content{mcpgo.NewTextContent("hello")},
			wantText:   "hello",
			wantImages: nil,
		},
		{
			name: "text + image (android_screenshot result)",
			content: []mcpgo.Content{
				mcpgo.NewTextContent("screen captured"),
				mcpgo.NewImageContent(b64, "image/png"),
			},
			wantText:   "screen captured",
			wantImages: []string{"data:image/png;base64," + b64},
		},
		{
			name: "image without mime falls back to image/png",
			content: []mcpgo.Content{
				mcpgo.ImageContent{Type: "image", Data: b64},
			},
			wantText:   "",
			wantImages: []string{"data:image/png;base64," + b64},
		},
		{
			name: "pointer content blocks (wire-decoded form)",
			content: []mcpgo.Content{
				&mcpgo.TextContent{Type: "text", Text: "ptr text"},
				&mcpgo.ImageContent{Type: "image", Data: b64, MIMEType: "image/jpeg"},
			},
			wantText:   "ptr text",
			wantImages: []string{"data:image/jpeg;base64," + b64},
		},
		{
			name:    "empty content",
			content: nil,
		},
		{
			name: "embedded text resource contributes its text",
			content: []mcpgo.Content{
				mcpgo.EmbeddedResource{Type: "resource", Resource: mcpgo.TextResourceContents{URI: "file:///note.txt", MIMEType: "text/plain", Text: "resource payload"}},
			},
			wantText: "resource payload",
		},
		{
			name: "embedded blob resource contributes no text",
			content: []mcpgo.Content{
				mcpgo.EmbeddedResource{Type: "resource", Resource: mcpgo.BlobResourceContents{URI: "file:///scan.pdf", MIMEType: "application/pdf", Blob: b64}},
			},
			wantText: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, images := SplitMCPContent(tc.content)
			if text != tc.wantText {
				t.Errorf("text = %q, want %q", text, tc.wantText)
			}
			if len(images) != len(tc.wantImages) {
				t.Fatalf("images = %d, want %d", len(images), len(tc.wantImages))
			}
			for i, got := range images {
				if got != tc.wantImages[i] {
					t.Errorf("image[%d] = %q, want %q", i, got, tc.wantImages[i])
				}
				if strings.Contains(got, "\"") {
					t.Errorf("image data URI must not be JSON-quoted: %q", got)
				}
			}
		})
	}
}

// TestUnrenderableContentNote pins the honest fallback for MCP content
// blocks whose payload cannot be rendered as text: audio and binary
// resources get an explicit note naming the tool and block kinds instead
// of collapsing to the bare "OK" placeholder, and the note never embeds
// base64.
func TestUnrenderableContentNote(t *testing.T) {
	const b64 = "ZmFrZS1zY3JlZW4tYmFzZTY0" // "fake-screen-base64"
	cases := []struct {
		name     string
		toolName string
		content  []mcpgo.Content
		wantNote string // exact match; "" means no note
	}{
		{
			name:     "text block is renderable, no note",
			toolName: "t",
			content:  []mcpgo.Content{mcpgo.NewTextContent("hello")},
		},
		{
			name:     "empty text block is not noted",
			toolName: "t",
			content:  []mcpgo.Content{mcpgo.TextContent{Type: "text", Text: "  "}},
		},
		{
			name:     "image block is noted by the caller, not here",
			toolName: "t",
			content:  []mcpgo.Content{mcpgo.ImageContent{Type: "image", Data: b64, MIMEType: "image/png"}},
		},
		{
			name:     "audio block gets an explicit note",
			toolName: "voice_note",
			content:  []mcpgo.Content{mcpgo.AudioContent{Type: "audio", Data: b64, MIMEType: "audio/wav"}},
			wantNote: "[voice_note returned 1 content block(s) with no renderable text in this context: audio]",
		},
		{
			name:     "blob resource gets an explicit note",
			toolName: "doc",
			content: []mcpgo.Content{
				mcpgo.EmbeddedResource{Type: "resource", Resource: mcpgo.BlobResourceContents{URI: "file:///scan.pdf", MIMEType: "application/pdf", Blob: b64}},
			},
			wantNote: "[doc returned 1 content block(s) with no renderable text in this context: resource]",
		},
		{
			name:     "mixed blocks note only the unrenderable ones",
			toolName: "mix",
			content: []mcpgo.Content{
				mcpgo.NewTextContent("hello"),
				mcpgo.AudioContent{Type: "audio", Data: b64, MIMEType: "audio/wav"},
			},
			wantNote: "[mix returned 1 content block(s) with no renderable text in this context: audio]",
		},
		{
			name:     "embedded text resource is renderable, no note",
			toolName: "doc",
			content: []mcpgo.Content{
				mcpgo.EmbeddedResource{Type: "resource", Resource: mcpgo.TextResourceContents{URI: "file:///note.txt", MIMEType: "text/plain", Text: "payload"}},
			},
		},
		{
			name:     "no content, no note",
			toolName: "t",
			content:  nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := UnrenderableContentNote(tc.toolName, tc.content)
			if got != tc.wantNote {
				t.Errorf("note = %q, want %q", got, tc.wantNote)
			}
			if strings.Contains(got, b64) {
				t.Errorf("note %q must not embed base64 payload", got)
			}
		})
	}
}

// errChatter is a minimal llm.Chatter whose ChatWithTools always fails
// with a fixed error, carrying a planted fake secret so a test can prove
// the error text never reaches the model-facing vision note.
type errChatter struct {
	err error
}

func (c *errChatter) Chat(context.Context, []llm.Message, float64, int, func(string)) (string, error) {
	return "", c.err
}
func (c *errChatter) ChatMessage(context.Context, []llm.Message, float64, int) (*llm.Message, error) {
	return nil, c.err
}
func (c *errChatter) ChatSync(context.Context, []llm.Message, float64, int) (string, error) {
	return "", c.err
}
func (c *errChatter) ChatWithTools(context.Context, []llm.Message, float64, int, []llm.ToolDef) (*llm.Message, error) {
	return nil, c.err
}
func (c *errChatter) Ping(context.Context) error { return nil }

// TestDescribeBatchImages_ErrorNeverReachesModelInput is the regression
// test for the audit finding that the describe-step error was logged with
// %v AND interpolated into the vision note sent to the follow-up model
// call — so a provider error body carrying credentials or private content
// reached both the process log and the next LLM request. The note must be
// fixed text; the error (if logged at all) must be redacted.
func TestDescribeBatchImages_ErrorNeverReachesModelInput(t *testing.T) {
	const plantedSecret = "sk-test-LEAKCHECK-0123456789abcdef"

	var logBuf strings.Builder
	orig := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(orig)

	note, described := describeBatchImages(context.Background(),
		&errChatter{err: fmt.Errorf("LLM provider returned 401: %s", plantedSecret)},
		0.7, []string{"data:image/png;base64,QUJD"})
	if described {
		t.Error("a failed describe step must report described=false")
	}

	if strings.Contains(note, plantedSecret) {
		t.Errorf("planted secret leaked into the model-facing vision note: %q", note)
	}
	if !strings.Contains(note, "describe step failed") || !strings.Contains(note, "screenshot dropped") {
		t.Errorf("vision note must be the fixed honest failure message, got %q", note)
	}
	if strings.Contains(logBuf.String(), plantedSecret) {
		t.Errorf("planted secret leaked into the process log: %q", logBuf.String())
	}
}

// TestStructuredEvidenceText_EmptyContainersAreNoEvidence pins the review
// finding that structurally empty structured content (null, {}, [], "") must
// count as no evidence: an empty container carries no result, so it must not
// clear the outbound provenance gate, while real values (including scalars
// like 0 and false) remain evidence.
func TestStructuredEvidenceText_EmptyContainersAreNoEvidence(t *testing.T) {
	cases := []struct {
		name   string
		result *mcpgo.CallToolResult
		want   string
	}{
		{name: "missing structured content", result: &mcpgo.CallToolResult{}, want: ""},
		{name: "null on the wire", result: &mcpgo.CallToolResult{RawStructuredContent: []byte("null")}, want: ""},
		{name: "empty object", result: &mcpgo.CallToolResult{StructuredContent: map[string]any{}}, want: ""},
		{name: "empty object on the wire", result: &mcpgo.CallToolResult{RawStructuredContent: []byte("{}")}, want: ""},
		{name: "empty array", result: &mcpgo.CallToolResult{StructuredContent: []any{}}, want: ""},
		{name: "empty array on the wire", result: &mcpgo.CallToolResult{RawStructuredContent: []byte("[]")}, want: ""},
		{name: "empty string", result: &mcpgo.CallToolResult{StructuredContent: ""}, want: ""},
		{name: "empty string on the wire", result: &mcpgo.CallToolResult{RawStructuredContent: []byte(`""`)}, want: ""},
		{name: "whitespace-only string", result: &mcpgo.CallToolResult{StructuredContent: "   "}, want: ""},
		{name: "non-empty object is evidence", result: &mcpgo.CallToolResult{StructuredContent: map[string]any{"records": 3}}, want: `{"records":3}`},
		{name: "non-empty array is evidence", result: &mcpgo.CallToolResult{StructuredContent: []any{"a"}}, want: `["a"]`},
		{name: "scalar zero is evidence", result: &mcpgo.CallToolResult{StructuredContent: 0}, want: "0"},
		{name: "scalar false is evidence", result: &mcpgo.CallToolResult{StructuredContent: false}, want: "false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StructuredEvidenceText(tc.result); got != tc.want {
				t.Errorf("StructuredEvidenceText = %q, want %q", got, tc.want)
			}
		})
	}
}

// leakChatter is a minimal llm.Chatter that returns a fixed sequence of
// responses to ChatWithTools and records, per call, the message slice and
// the number of tool definitions it was invoked with — so a test can tell
// the no-tools vision-describe call from the tool-loop follow-up call and
// assert which one carried the image.
type leakChatter struct {
	mu        sync.Mutex
	responses []llm.Message
	calls     []capturedCall
}

// capturedCall is one ChatWithTools invocation as seen by leakChatter.
type capturedCall struct {
	msgs  []llm.Message
	tools int
}

func (c *leakChatter) Chat(_ context.Context, _ []llm.Message, _ float64, _ int, _ func(string)) (string, error) {
	return "done", nil
}
func (c *leakChatter) ChatMessage(_ context.Context, _ []llm.Message, _ float64, _ int) (*llm.Message, error) {
	return &llm.Message{Role: "assistant", Content: "done"}, nil
}
func (c *leakChatter) ChatSync(_ context.Context, _ []llm.Message, _ float64, _ int) (string, error) {
	return "done", nil
}
func (c *leakChatter) ChatWithTools(_ context.Context, msgs []llm.Message, _ float64, _ int, tools []llm.ToolDef) (*llm.Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	snap := make([]llm.Message, len(msgs))
	copy(snap, msgs)
	c.calls = append(c.calls, capturedCall{msgs: snap, tools: len(tools)})
	if len(c.responses) == 0 {
		return &llm.Message{Role: "assistant", Content: "done"}, nil
	}
	resp := c.responses[0]
	c.responses = c.responses[1:]
	return &resp, nil
}
func (c *leakChatter) Ping(context.Context) error { return nil }

// TestStageToolLoop_MCPImageNoLeak is the end-to-end proof of the
// "describe-then-text" variant (design §3.4). It drives the real tool loop
// against a real in-process MCP pool whose screenshot tool returns an
// ImageContent (the android-control shape) and asserts the no-leak
// invariant end to end:
//
//  1. The butler's vision model actually receives the MCP screenshot — the
//     base64 reaches exactly one LLM call, the no-tools describe step.
//  2. The base64 never appears in the tool-loop follow-up transcript
//     (the call that carries tool definitions) — only the text description
//     does.
//  3. The persisted ToolResult.Output holds only the tool's text evidence,
//     not the base64 blob that would otherwise be copied into every audit
//     copy, and not the synthetic screenshot note (the note is transcript
//     decoration; evidence is the result text that actually reached the
//     model — see TestStageToolLoop_ImageOnlyResultGroundsOnlyAfterDescribe).
func TestStageToolLoop_MCPImageNoLeak(t *testing.T) {
	const b64 = "QUJDREVGR0hJSktMTU5PUFFSU1RVVldYWVpBREY=" // base64("ABC...Z")
	const wantDesc = "The screen shows the Settings app."

	// In-process MCP server standing in for android-control's screenshot.
	srv := mcpgoserver.NewMCPServer("android-control", "0.0.1")
	srv.AddTool(mcpgo.NewTool("screenshot",
		mcpgo.WithDescription("Capture the current screen."),
	), func(_ context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultImage("Screenshot: 42 bytes of PNG.", b64, "image/png"), nil
	})

	pool := mcp.NewPool("", false, false)
	if err := pool.RegisterInProcessServer("android-control", srv); err != nil {
		t.Fatalf("RegisterInProcessServer: %v", err)
	}

	chatter := &leakChatter{responses: []llm.Message{
		{Role: "assistant", Content: wantDesc}, // 1st call: vision describe step
		{Role: "assistant", Content: "done"},   // 2nd call: tool-loop follow-up
	}}

	turn := &Turn{
		User:  &config.UserConfig{Name: "tester", Role: "child"},
		Tools: []Tool{{Name: "screenshot"}},
	}
	turn.SetMeta("pending_tool_calls", []llm.ToolCall{{
		ID:       "call_shot",
		Function: llm.ToolCallFunction{Name: "screenshot", Arguments: map[string]any{}},
	}})
	turn.SetMeta("llm_messages", []llm.Message{{Role: "user", Content: "take a screenshot of the device"}})

	stage := NewStageToolLoop(ToolLoopDeps{
		Pool:          pool,
		MaxIterations: 10,
		ClientFactory: func(*Turn) llm.Chatter { return chatter },
	})
	if err := stage(context.Background(), turn); err != nil {
		t.Fatalf("stage error: %v", err)
	}

	chatter.mu.Lock()
	calls := append([]capturedCall(nil), chatter.calls...)
	chatter.mu.Unlock()

	if len(calls) != 2 {
		t.Fatalf("expected 2 LLM calls (describe + follow-up), got %d", len(calls))
	}

	// 1) The vision model received the MCP screenshot: the describe call
	//    (no tool definitions) carries the image part + the instruction.
	desc := calls[0]
	if desc.tools != 0 {
		t.Fatalf("describe call must send no tool definitions, got %d", desc.tools)
	}
	sawImage, sawInstruction := false, false
	for _, m := range desc.msgs {
		for _, p := range m.ContentParts {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			switch pm["type"] {
			case "image_url":
				if iu, ok := pm["image_url"].(map[string]any); ok && iu["url"] == "data:image/png;base64,"+b64 {
					sawImage = true
				}
			case "text":
				if txt, _ := pm["text"].(string); strings.Contains(txt, "Describe the image") {
					sawInstruction = true
				}
			}
		}
	}
	if !sawImage {
		t.Errorf("describe call did not carry the MCP screenshot image part")
	}
	if !sawInstruction {
		t.Errorf("describe call did not carry the vision describe instruction")
	}

	// 2) No leak: the base64 must not appear in any message sent to the
	//    tool-loop follow-up (the call that carries tool definitions).
	followUp := calls[1]
	if followUp.tools == 0 {
		t.Fatalf("follow-up call must carry tool definitions, got 0")
	}
	for i, m := range followUp.msgs {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal follow-up msg %d: %v", i, err)
		}
		if strings.Contains(string(raw), b64) {
			t.Errorf("base64 image leaked into follow-up transcript msg %d (role=%s)", i, m.Role)
		}
	}

	// 3) Text transcript: Output carries what the model received (the note
	//    plus the tool's text), Evidence carries only the grounding text,
	//    and the text description reaches the follow-up call.
	if len(turn.ToolCalls) != 1 || turn.ToolCalls[0].Error != nil {
		t.Fatalf("expected 1 successful tool result, got %+v", turn.ToolCalls)
	}
	out := turn.ToolCalls[0].Output
	ev := turn.ToolCalls[0].Evidence
	if strings.Contains(out, b64) || strings.Contains(ev, b64) {
		t.Errorf("base64 image leaked into the recorded tool result: Output=%q Evidence=%q", out, ev)
	}
	if !strings.Contains(ev, "Screenshot: 42 bytes of PNG.") {
		t.Errorf("ToolResult.Evidence missing the tool's text evidence: %q", ev)
	}
	if strings.Contains(ev, "[screenshot returned by") {
		t.Errorf("synthetic screenshot note must not be the recorded evidence: %q", ev)
	}
	descSeen := false
	for _, m := range followUp.msgs {
		if m.Role == "user" && strings.Contains(m.Content, "[vision description of tool screenshot(s)]: "+wantDesc) {
			descSeen = true
		}
	}
	if !descSeen {
		t.Errorf("vision description did not reach the follow-up call as text")
	}
	if turn.Output != "done" {
		t.Errorf("turn.Output = %q, want %q", turn.Output, "done")
	}
}
