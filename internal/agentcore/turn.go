// Package agentcore implements the composable pipeline engine for FamClaw's agent.
// Each user message flows through a sequence of stages (classify, policy, LLM, etc.)
// assembled into pipelines for different modes (family chat, CLI, subagent).
package agentcore

import (
	"sync"

	"github.com/famclaw/famclaw/internal/classifier"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/policy"
)

// Turn holds all state for one user message through the pipeline.
// Each stage reads and writes fields on the Turn as it processes.
type Turn struct {
	// Input
	User   *config.UserConfig
	Input  string // raw user message
	ConvID string // conversation scope for cross-turn state (receipts, etc.)

	// Built by stages
	Messages []Message           // conversation history being built
	Category classifier.Category // set by StageClassify
	Policy   policy.Decision     // set by StagePolicyInput

	// Tools
	Tools     []Tool       // available tools after filtering
	ToolCalls []ToolResult // tool calls made this turn

	// Output
	Output     string // final response text
	LLMProfile string // which LLM profile to use
	Streamed   bool   // whether the response was streamed

	// Metadata lets stages pass arbitrary data forward. Access goes through
	// SetMeta/GetMeta/DeleteMeta, which serialize on metaMu so concurrent
	// stage goroutines (e.g. parallel tool calls recording deliveries) can
	// never race on the map itself.
	Metadata map[string]any

	metaMu sync.Mutex
}

// Message is a conversation message (mirrors llm.Message to avoid circular import).
type Message struct {
	Role         string     `json:"role"`
	Content      string     `json:"content"`
	ContentParts []any      // multimodal content (images) — mirrors llm.Message.ContentParts
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`
	// ToolCallID identifies which tool call this result answers. Set on
	// tool-role messages; empty for all other roles. Carried through
	// compression so tool-call groups stay intact.
	ToolCallID string `json:"tool_call_id,omitempty"`
}

// ToolCall is a tool invocation requested by the LLM.
type ToolCall struct {
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction holds the tool name and arguments.
type ToolCallFunction struct {
	Name      string         `json:"name"`
	Arguments map[string]any `json:"arguments"`
}

// SetMeta stores a value in the turn's metadata map (initializes if nil).
// Safe for concurrent use.
func (t *Turn) SetMeta(key string, value any) {
	t.metaMu.Lock()
	defer t.metaMu.Unlock()
	if t.Metadata == nil {
		t.Metadata = make(map[string]any)
	}
	t.Metadata[key] = value
}

// GetMeta retrieves a value from the turn's metadata map. Safe for
// concurrent use.
func (t *Turn) GetMeta(key string) (any, bool) {
	t.metaMu.Lock()
	defer t.metaMu.Unlock()
	if t.Metadata == nil {
		return nil, false
	}
	v, ok := t.Metadata[key]
	return v, ok
}

// DeleteMeta removes a value from the turn's metadata map. It is a no-op when
// the key is absent (delete on a nil map is safe). Stages use it to clear
// handoff state — the tool-loop keys pending_tool_calls and llm_messages — so
// a Turn reused by a retry does not re-execute a batch from an earlier
// attempt. Safe for concurrent use.
func (t *Turn) DeleteMeta(key string) {
	t.metaMu.Lock()
	defer t.metaMu.Unlock()
	delete(t.Metadata, key)
}
