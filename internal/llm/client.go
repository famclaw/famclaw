// Package llm provides a client for LLM inference via any OpenAI-compatible API.
// Works with: Ollama (v0.1.24+), llama.cpp server, Groq, OpenAI, OpenRouter.
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// ErrToolCallArgsTruncated is returned when an OpenAI-spec string-encoded
// tool-call arguments payload cannot be parsed because the inner JSON is
// incomplete. Local models occasionally truncate mid-emit under load.
// Callers can use errors.Is to surface a clean retry message instead of
// failing the whole turn with a low-level parser error.
var ErrToolCallArgsTruncated = errors.New("tool call arguments JSON truncated")

// Message is a conversation turn.
type Message struct {
	Role    string `json:"role"` // system | user | assistant | tool
	Content string `json:"content,omitempty"`
	// For multimodal content (images, etc.). If set (non-nil and non-empty),
	// takes precedence over Content when marshaling to JSON.
	ContentParts []any
	ToolCalls    []ToolCall `json:"tool_calls,omitempty"`   // present when LLM requests tool use
	ToolCallID   string     `json:"tool_call_id,omitempty"` // required on role=tool replies (OpenAI)

	// ReasoningContent is a non-standard field whose meaning is
	// model-dependent: qwen3/nemotron/gpt-oss carry deliberation
	// (chain-of-thought) here, while gemma-4-26b carries the final answer.
	// We DO NOT include it when sending the message back (omitempty); at
	// receive time mergeReasoningForModel() reconciles it — the gateway's
	// authoritative merge_reasoning_content_in_choices wins when known,
	// otherwise the model-aware heuristic (mergeReasoning) applies.
	ReasoningContent string `json:"reasoning_content,omitempty"`
	// Reasoning captures the plain "reasoning" field emitted by some
	// Ollama/LiteLLM gateways (e.g. Gemma-4-26b, qwen3.6-27b). Its meaning
	// is model-dependent like ReasoningContent: mergeReasoningForModel()
	// hoists a genuine answer into Content or keeps deliberation private
	// (gateway flag first, model-aware heuristic otherwise), and clears
	// the field either way. It is not sent back in requests because
	// MarshalJSON omits it.
	Reasoning string `json:"reasoning,omitempty"`
}

// MarshalJSON implements custom JSON marshaling for Message.
// If ContentParts is set (non-nil and non-empty), it is used for the "content"
// field as an array (multimodal). Otherwise, the Content string field is used.
//
// Non-assistant roles (system, user, tool) always emit a "content" key, even
// when empty — llama-server rejects messages that omit it, while assistant
// messages may legitimately omit content when they carry only tool_calls.
func (m Message) MarshalJSON() ([]byte, error) {
	// If ContentParts is set and non-empty, use it
	if m.ContentParts != nil && len(m.ContentParts) > 0 {
		return json.Marshal(struct {
			Role             string     `json:"role"`
			Content          []any      `json:"content"`
			ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
			ToolCallID       string     `json:"tool_call_id,omitempty"`
			ReasoningContent string     `json:"reasoning_content,omitempty"`
		}{
			Role:             m.Role,
			Content:          m.ContentParts,
			ToolCalls:        m.ToolCalls,
			ToolCallID:       m.ToolCallID,
			ReasoningContent: m.ReasoningContent,
		})
	}

	// Non-assistant roles (system, user, tool) must always emit a "content"
	// key, even when empty. llama-server (and llama.cpp) reject requests whose
	// non-assistant messages omit content ("All non-assistant messages must
	// contain 'content'"), whereas vLLM tolerates the omission — which is why
	// this only surfaced when switching to a llama.cpp-backed model. Assistant
	// messages legitimately omit content when they carry only tool_calls, so
	// for them we keep the historical omitempty behavior. A *string lets us
	// distinguish "explicitly empty" (emit "") from "omit" (nil).
	contentPtr := &m.Content
	if m.Role == "assistant" && m.Content == "" {
		contentPtr = nil
	}

	return json.Marshal(struct {
		Role             string     `json:"role"`
		Content          *string    `json:"content,omitempty"`
		ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
		ToolCallID       string     `json:"tool_call_id,omitempty"`
		ReasoningContent string     `json:"reasoning_content,omitempty"`
	}{
		Role:             m.Role,
		Content:          contentPtr,
		ToolCalls:        m.ToolCalls,
		ToolCallID:       m.ToolCallID,
		ReasoningContent: m.ReasoningContent,
	})
}

// reasoningClass classifies what a model's reasoning field means. The
// classification drives mergeReasoning so CoT handling does not rely on
// natural-language word patterns (which only cover English: they miss
// non-English CoT while suppressing non-English legitimate answers).
type reasoningClass int

const (
	// classDeliberation: known thinking models (qwen3.6/3.8 family,
	// nemotron, gpt-oss) carry chain-of-thought in the reasoning field.
	// Reasoning is never hoisted into an empty Content.
	classDeliberation reasoningClass = iota
	// classAnswerInReasoning: gemma-4-26b-family models carry the final
	// answer in the reasoning field; unknown models default here. Hoist
	// with control-token stripping, gated by the structural CoT check.
	classAnswerInReasoning
)

// reasoningClassForModel maps a model name to a reasoningClass by
// family-substring match (case-insensitive).
func reasoningClassForModel(model string) reasoningClass {
	m := strings.ToLower(model)
	switch {
	case strings.Contains(m, "qwen3"),
		strings.Contains(m, "nemotron"),
		strings.Contains(m, "gpt-oss"):
		return classDeliberation
	default:
		return classAnswerInReasoning
	}
}

// mergeReasoning reconciles the buffered reasoning fields into Content when
// Content is empty. The model name decides the policy:
//
//   - Known thinking models (qwen3 family, nemotron, gpt-oss): the
//     reasoning field is deliberation — never hoisted. An empty reply is
//     preferable to leaking the model's internal monologue.
//   - Answer-in-reasoning models (gemma-4-26b) and unknown models: hoist
//     with control-token stripping, gated by the structural CoT check.
//
// The reasoning fields are cleared in all cases so the message round-trips
// clean.
func (m *Message) mergeReasoning(model string) {
	class := reasoningClassForModel(model)
	if class == classDeliberation {
		m.ReasoningContent = ""
		m.Reasoning = ""
		return
	}
	if strings.TrimSpace(m.Content) == "" {
		// Prefer ReasoningContent, but if it yields nothing (e.g. it was
		// suppressed), fall through to Reasoning so a genuine answer held
		// in either field still surfaces.
		if m.ReasoningContent != "" {
			m.Content = mergeReasoningField(m.ReasoningContent, class)
		}
		if strings.TrimSpace(m.Content) == "" && m.Reasoning != "" {
			m.Content = mergeReasoningField(m.Reasoning, class)
		}
	}
	m.ReasoningContent = ""
	m.Reasoning = ""
}

// mergeReasoningField returns the reasoning field's payload when it should
// surface in Content. Control tokens mark a thinking format where the
// stripped text IS the answer (gemma channel format), so it hoists
// unconditionally; otherwise only language-agnostic structural CoT
// markers suppress the payload.
func mergeReasoningField(raw string, class reasoningClass) string {
	if class == classDeliberation {
		return ""
	}
	stripped := strings.TrimSpace(stripControlTokens(raw))
	if stripped == "" {
		return ""
	}
	if hasControlTokens(raw) {
		return stripped
	}
	if isChainOfThought(stripped) {
		return ""
	}
	return stripped
}

// hasControlTokens reports whether the text contains any Gemma control
// token fragments (see reControlToken in inline_tool_calls.go). This is a
// lightweight presence check — callers that need the actual stripped text
// should use stripControlTokens.
func hasControlTokens(s string) bool {
	return reControlToken.MatchString(s)
}

// reThinkingTag matches <thinking> / </thinking> style
// thinking blocks (gpt-oss harmony, deepseek, qwen thinking formats) and
// plain think tags.
var reThinkingTag = regexp.MustCompile(`(?i)<\s*/?\s*think(?:ing)?\s*>`)

// reFinalAnswerSep matches parser final-answer separator lines such as
// "FINAL ANSWER:" or "Final Answer -". These are format markers — the
// parser's answer boundary — not natural-language deliberation.
var reFinalAnswerSep = regexp.MustCompile(`(?mi)^[ \t]*(?:final[ \t_-]*answer)[ \t]*[:\-—]`)

// isChainOfThought reports whether the text carries structural markers of
// model deliberation. Deliberation-phrase heuristics ("let me think",
// "step 1:", "i need to use the ...") are intentionally absent: word
// patterns are language-specific. reasoningClassForModel is the primary
// CoT defense; this check only contributes language-agnostic structural
// signals.
func isChainOfThought(s string) bool {
	if reThinkingTag.MatchString(s) {
		return true
	}
	// A final-answer separator with text BEFORE it: the field is a
	// reasoning trace, not a bare answer. "FINAL ANSWER: 42" alone is the
	// answer and is kept.
	if loc := reFinalAnswerSep.FindAllStringIndex(s, -1); len(loc) > 0 {
		if strings.TrimSpace(s[:loc[0][0]]) != "" {
			return true
		}
	}
	return false
}

// mergeReasoningForce hoists the reasoning field into Content when Content
// is empty, WITHOUT the chain-of-thought filter. Use it only when the
// gateway's merge_reasoning_content_in_choices=true declares the reasoning
// field to carry the model's final answer (gemma-4-26b, deepseek-r1 style)
// — the operator's setting outranks the heuristic, so even CoT-looking
// text is shown rather than dropped.
func (m *Message) mergeReasoningForce() {
	if strings.TrimSpace(m.Content) == "" {
		raw := m.ReasoningContent
		if raw == "" {
			raw = m.Reasoning
		}
		if raw != "" {
			m.Content = strings.TrimSpace(stripControlTokens(raw))
		}
	}
	m.ReasoningContent = ""
	m.Reasoning = ""
}

// mergeReasoningForModel reconciles the reasoning fields with the gateway's
// authoritative setting when one is known, and with the model-aware
// heuristic otherwise:
//
//   - merge=true: the reasoning field carries the answer — hoist it
//     unconditionally (mergeReasoningForce).
//   - merge=false: the reasoning field is deliberation — keep it private.
//   - unknown (detection off, gateway unreachable, model not listed):
//     fall through to the model-aware mergeReasoning.
func (c *Client) mergeReasoningForModel(ctx context.Context, m *Message) {
	flag := c.reasoningFlag(ctx)
	switch {
	case flag != nil && *flag:
		m.mergeReasoningForce()
	case flag != nil:
		m.ReasoningContent = ""
		m.Reasoning = ""
	default:
		m.mergeReasoning(c.model)
	}
}

// reasoningFlag returns the gateway's authoritative
// merge_reasoning_content_in_choices for this client's model, or nil when
// the cache is absent or has no answer (model-aware heuristic decides).
func (c *Client) reasoningFlag(ctx context.Context) *bool {
	if c.reasoningCache == nil {
		return nil
	}
	return c.reasoningCache.MergeSetting(ctx, c.model)
}

// ToolCall represents a tool invocation requested by the LLM.
type ToolCall struct {
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"` // "function"
	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction holds the tool name and arguments.
//
// Arguments is a custom type to bridge the OpenAI spec mismatch with
// local models: the spec says `arguments` is a JSON-encoded STRING
// (each call site then json.Unmarshals it into the tool's expected
// schema). Some lenient servers also send a raw object. Both formats
// are accepted; call sites still see map[string]any.
type ToolCallFunction struct {
	Name      string            `json:"name"`
	Arguments ToolCallArguments `json:"arguments"`
}

// ToolCallArguments accepts either a JSON-encoded string (per the
// OpenAI tool-calling spec) or a JSON object (lenient servers).
// Callers see it as map[string]any either way.
type ToolCallArguments map[string]any

// UnmarshalJSON accepts both the spec-compliant string form and the
// lenient object form. Empty string, literal null, and string-encoded null
// decode to an empty map (the LLM emitted no arguments).
func (a *ToolCallArguments) UnmarshalJSON(data []byte) error {
	// Handle literal null before object decoding; encoded null is handled below.
	if len(data) == 0 || string(data) == "null" {
		*a = ToolCallArguments{}
		return nil
	}
	if data[0] == '"' {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return fmt.Errorf("decoding string-encoded arguments: %w", err)
		}
		if s == "" {
			*a = ToolCallArguments{}
			return nil
		}
		m := make(map[string]any)
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			// Treat unterminated/incomplete JSON specifically so callers can
			// distinguish a model truncation (retry-friendly) from a real
			// parser bug (developer error).
			if isIncompleteJSON(err) {
				return fmt.Errorf("%w: %v (raw: %q)", ErrToolCallArgsTruncated, err, s)
			}
			return fmt.Errorf("parsing arguments JSON from string: %w", err)
		}
		if m == nil {
			m = make(map[string]any)
		}
		*a = m
		return nil
	}
	m := make(map[string]any)
	if err := json.Unmarshal(data, &m); err != nil {
		return fmt.Errorf("decoding arguments object: %w", err)
	}
	*a = m
	return nil
}

// MarshalJSON serializes arguments as a JSON-encoded string, per the
// OpenAI tool-calling spec: function.arguments must be a string, not a
// raw JSON object. Without this, the default map[string]any marshaling
// produces a bare object, which strict backends (vllm, OpenAI, Azure)
// reject with HTTP 400. This is the symmetric counterpart to
// UnmarshalJSON above.
//
// The method is declared on a VALUE receiver (not *ToolCallArguments)
// because the Arguments field is held by value in ToolCallFunction.
// encoding/json will not invoke a pointer-receiver MarshalJSON on a
// non-addressable value, which would silently emit a JSON object in
// production. A nil or empty map emits "{}" (the JSON string form of
// an empty object), never null or "", so a downstream model never
// receives null arguments.
func (a ToolCallArguments) MarshalJSON() ([]byte, error) {
	if len(a) == 0 {
		return []byte(`"{}"`), nil
	}
	inner, err := json.Marshal(map[string]any(a))
	if err != nil {
		return nil, fmt.Errorf("marshaling tool call arguments: %w", err)
	}
	return json.Marshal(string(inner))
}

// ToolDef describes a tool for the LLM to call (OpenAI function calling format).
type ToolDef struct {
	Type     string      `json:"type"` // "function"
	Function ToolDefFunc `json:"function"`
}

// ToolDefFunc is the function description inside a ToolDef.
type ToolDefFunc struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"` // JSON Schema
}

// Chatter is implemented by any LLM backend (OpenAI-compatible HTTP, claude CLI, etc.).
type Chatter interface {
	Chat(ctx context.Context, messages []Message, temp float64, maxTokens int, onToken func(string)) (string, error)
	ChatMessage(ctx context.Context, messages []Message, temp float64, maxTokens int) (*Message, error)
	ChatWithTools(ctx context.Context, messages []Message, temp float64, maxTokens int, tools []ToolDef) (*Message, error)
	ChatSync(ctx context.Context, messages []Message, temp float64, maxTokens int) (string, error)
}

// ClaudeCodeSystemPrefix must be prepended to system prompts when using Claude Code API.
const ClaudeCodeSystemPrefix = "You are Claude Code, Anthropic's official CLI for Claude."

// Compile-time assertion that *Client satisfies Chatter.
var _ Chatter = (*Client)(nil)

// Client talks to an OpenAI-compatible LLM server.
type Client struct {
	baseURL string
	model   string
	apiKey  string
	http    *http.Client
	// Default timeout for LLM calls (5 minutes is too long for many operations)
	defaultTimeout time.Duration

	// Shared gateway auto-detect cache (nil = detection off: every merge
	// decision falls back to the model-aware heuristic).
	reasoningCache *ReasoningCache
}

// NewClient creates a new LLM client with API key auth.
// baseURL should be the API base (e.g. "http://localhost:11434" for Ollama,
// "https://api.groq.com/openai/v1" for Groq).
// When apiKey is non-empty, an Authorization: Bearer header is sent.
func NewClient(baseURL, model, apiKey string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		model:   model,
		apiKey:  apiKey,
		http: &http.Client{
			Timeout: 5 * time.Minute, // LLMs can be slow on RPi
		},
		defaultTimeout: 5 * time.Minute,
	}
}

// WithTimeout sets a per-call timeout for LLM requests. The timeout applies
// to each individual Chat, ChatMessage, and ChatWithTools call via a context
// deadline. If not called, the default 5-minute timeout is used.
func (c *Client) WithTimeout(d time.Duration) *Client {
	if d > 0 {
		c.defaultTimeout = d
	}
	return c
}

// WithReasoningCache attaches the shared reasoning auto-detect cache. When
// present, the gateway's authoritative merge_reasoning_content_in_choices
// wins over the model-name heuristic for this client's merge decisions.
func (c *Client) WithReasoningCache(rc *ReasoningCache) *Client {
	c.reasoningCache = rc
	return c
}

// setAuth sets the Authorization header on a request.
func (c *Client) setAuth(ctx context.Context, req *http.Request) error {
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	return nil
}

// chatEndpoint returns the chat completions URL.
// Ollama: baseURL already includes the host, append /v1/chat/completions.
// Cloud APIs: baseURL already includes /v1, append /chat/completions.
func (c *Client) chatEndpoint() string {
	if strings.HasSuffix(c.baseURL, "/v1") {
		return c.baseURL + "/chat/completions"
	}
	return c.baseURL + "/v1/chat/completions"
}

// openaiRequest is the OpenAI-compatible chat completions request body.
type openaiRequest struct {
	Model       string    `json:"model"`
	Messages    []Message `json:"messages"`
	Stream      bool      `json:"stream"`
	Temperature float64   `json:"temperature,omitempty"`
	MaxTokens   int       `json:"max_tokens,omitempty"`
	Tools       []ToolDef `json:"tools,omitempty"`
}

// openaiResponse is the non-streaming response body.
type openaiResponse struct {
	Choices []openaiChoice `json:"choices"`
}

type openaiChoice struct {
	Message      Message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

// openaiStreamChunk is a single SSE chunk from a streaming response.
type openaiStreamChunk struct {
	Choices []openaiStreamChoice `json:"choices"`
}

type openaiStreamChoice struct {
	Delta        openaiDelta `json:"delta"`
	FinishReason *string     `json:"finish_reason"`
}

type openaiDelta struct {
	Role             string     `json:"role,omitempty"`
	Content          string     `json:"content,omitempty"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	Reasoning        string     `json:"reasoning,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
}

// DegenerationFallback is the honest fail-soft reply delivered when a
// response truncated at the token cap is detected as a repetition loop and
// the bounded retry also degenerates or fails. It replaces the raw
// scratchpad/loop text the model produced (butler incident 2026-08-22:
// qwen3.6 leaked its thinking into content, looped on `I will propose the
// "X".`, and hit the 4096-token cap).
const DegenerationFallback = "I couldn't finish that thought - my reply got stuck repeating itself. Could you ask again, and I'll keep it brief?"

// Degeneration-loop detection. A model that has fallen into a repetition
// loop burns its whole token budget re-emitting the same short sequence;
// the signature is a word 4-gram recurring many times in one long
// response. Words are lowercased and stripped of surrounding punctuation
// before counting, so loops that vary one word per iteration
// ("propose the \"A\"", "propose the \"B\"") still expose their 4-word
// skeleton ("i will propose the").
const (
	degenerationNGramSize = 4 // words per n-gram
	degenerationMinWords  = 40
	degenerationMinCount  = 5 // occurrences of one 4-gram that mark a loop
)

// hasDegenerationLoop reports whether text carries the signature of a
// repetition loop: a word 4-gram occurring degenerationMinCount times in a
// response long enough to matter. Callers gate this on
// finish_reason=="length" — a response that ran out of tokens — so a long
// clean answer that merely reuses a phrase a few times is untouched.
func hasDegenerationLoop(text string) bool {
	words := make([]string, 0, 256)
	for _, raw := range strings.Fields(text) {
		w := strings.TrimFunc(strings.ToLower(raw), func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsNumber(r)
		})
		if w != "" {
			words = append(words, w)
		}
	}
	n := degenerationNGramSize
	if len(words) < degenerationMinWords {
		return false
	}
	seen := make(map[string]int, (len(words)-n+1)/2)
	for i := 0; i+n <= len(words); i++ {
		key := strings.Join(words[i:i+n], "\x00")
		seen[key]++
		if seen[key] >= degenerationMinCount {
			return true
		}
	}
	return false
}

// degenerationTrapped reports whether a finished response is the incident
// shape: truncated at the token cap with no pending tool work (a truncated
// tool-call payload is a different failure that the tool loop already
// retries) AND no usable answer to deliver — either a repetition loop in
// the content, or no content at all because the model spent its whole
// budget on reasoning that is kept private (the smart tier's
// merge_reasoning_content_in_choices=false, or a classDeliberation model).
// Both shapes are a thought that ran out of tokens, and both are worth the
// bounded retry. A response that stopped cleanly is never trapped, and the
// non-streaming path never reaches the empty case because chatOnce already
// errors on empty content with no tool calls.
func degenerationTrapped(finishReason, content string, toolCalls int) bool {
	if finishReason != "length" || toolCalls != 0 {
		return false
	}
	return strings.TrimSpace(content) == "" || hasDegenerationLoop(content)
}

// degenerationRetryParams derives the adjusted sampling parameters for the
// single bounded retry: the temperature is halved (floored at 0.1 unless
// the caller was already greedy) and the token cap is halved when it is
// large enough that halving still leaves a usable reply — the cap is the
// degeneration budget, so a shorter one makes loops cheaper and answers
// more likely to finish. Small caps are kept so the retry is not tighter
// than the original. The floor never raises the temperature: a caller
// already below it keeps its own value, since a degeneration retry that
// samples hotter than the attempt that looped is the wrong direction.
func degenerationRetryParams(temp float64, maxTokens int) (float64, int) {
	retryTemp := temp / 2
	if retryTemp > 0 && retryTemp < 0.1 {
		retryTemp = min(temp, 0.1)
	}
	retryCap := maxTokens
	if maxTokens > 256 {
		retryCap = maxTokens / 2
	}
	return retryTemp, retryCap
}

// chatResult pairs a finalized LLM message with the finish_reason the
// server reported, so the degeneration guard can key on truncation.
type chatResult struct {
	msg          *Message
	finishReason string
}

// ProviderStatusError reports a non-2xx LLM provider response by status
// only. The provider's raw error body is deliberately never read into the
// error: it can echo request credentials or private request content, and
// this error flows into process logs and vision-fallback notes that reach
// the next model request. Callers get the status code and a fixed,
// provider-neutral class instead.
type ProviderStatusError struct {
	StatusCode int
}

// Class returns a provider-neutral classification of the status code.
func (e *ProviderStatusError) Class() string {
	switch {
	case e.StatusCode == http.StatusTooManyRequests:
		return "rate_limited"
	case e.StatusCode >= 500:
		return "provider_server_error"
	case e.StatusCode >= 400:
		return "provider_request_error"
	default:
		return "provider_error"
	}
}

func (e *ProviderStatusError) Error() string {
	return fmt.Sprintf("LLM provider returned %d (%s)", e.StatusCode, e.Class())
}

// doLLMRequest builds and executes one LLM HTTP request, returning the raw
// response for the caller to decode, along with the cancel func for the
// per-call timeout context. That context governs the whole exchange,
// including reading the (possibly long-lived streaming) body, so the
// caller must defer cancel() BEFORE deferring resp.Body.Close() — an early
// cancel makes body reads fail with "context canceled". Non-2xx responses
// are surfaced as a *ProviderStatusError carrying only the status code —
// the body is never read, so provider-supplied text (which may embed
// credentials or private request content) cannot reach logs or the next
// model request; no cleanup is needed by the caller on those paths.
func (c *Client) doLLMRequest(ctx context.Context, req openaiRequest) (*http.Response, context.CancelFunc, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, nil, fmt.Errorf("marshaling chat request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, "POST", c.chatEndpoint(), bytes.NewReader(body))
	if err != nil {
		return nil, nil, fmt.Errorf("creating chat request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if err := c.setAuth(ctx, httpReq); err != nil {
		return nil, nil, err
	}
	// Use a configurable per-call timeout instead of the global client timeout
	deadlineCtx, cancel := context.WithTimeout(ctx, c.defaultTimeout)
	httpReq = httpReq.WithContext(deadlineCtx)

	resp, err := c.http.Do(httpReq)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("LLM request failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		cancel()
		return nil, nil, &ProviderStatusError{StatusCode: resp.StatusCode}
	}
	return resp, cancel, nil
}

// Chat sends a conversation to the LLM and streams the response token by token.
// The token callback is called for each streamed token; the full response is also returned.
//
// Degeneration guard: when the stream ends with finish_reason=="length"
// and carries no usable answer — a repetition loop, or no content at all
// because the budget went to private reasoning — the request is retried
// once with reduced temperature and a shorter cap. If the retry also
// degenerates, comes back empty, or errors, the honest DegenerationFallback
// replaces the unusable text. Callers
// that buffer onToken chunks receive the retry's chunks too; the agent's
// drain logic emits the returned text verbatim whenever it differs from
// the joined buffer, so a degenerate first attempt never reaches a
// gateway.
func (c *Client) Chat(ctx context.Context, messages []Message, temp float64, maxTokens int, onToken func(string)) (string, error) {
	full, finish, err := c.streamOnce(ctx, messages, temp, maxTokens, onToken)
	if err != nil {
		return "", err
	}
	if !degenerationTrapped(finish, full, 0) {
		return full, nil
	}
	retryTemp, retryCap := degenerationRetryParams(temp, maxTokens)
	log.Printf("[llm] degeneration guard: streamed response truncated at the cap with no usable answer (model=%s) - retrying once (temp %.2f->%.2f, cap %d->%d)", c.model, temp, retryTemp, maxTokens, retryCap)
	retryFull, retryFinish, retryErr := c.streamOnce(ctx, messages, retryTemp, retryCap, onToken)
	switch {
	case retryErr != nil:
		log.Printf("[llm] degeneration guard: streamed retry failed: %v - delivering fail-soft message", retryErr)
	case strings.TrimSpace(retryFull) == "":
		// No answer content survived the retry: the model spent the halved
		// cap on reasoning that is kept private (merge flag false, or a
		// classDeliberation model). Streaming callers set turn.Streamed, so
		// the agent's empty-response guard is skipped and an empty string
		// would reach the user as a blank reply.
		log.Printf("[llm] degeneration guard: streamed retry produced no answer content - delivering fail-soft message")
	case degenerationTrapped(retryFinish, retryFull, 0):
		log.Printf("[llm] degeneration guard: streamed retry still degenerating - delivering fail-soft message")
	default:
		return retryFull, nil
	}
	return DegenerationFallback, nil
}

// streamOnce performs one streaming LLM round trip. onToken may be nil; it
// is invoked for each stripped answer chunk as it arrives.
func (c *Client) streamOnce(ctx context.Context, messages []Message, temp float64, maxTokens int, onToken func(string)) (string, string, error) {
	resp, cancel, err := c.doLLMRequest(ctx, openaiRequest{
		Model:       c.model,
		Messages:    messages,
		Stream:      true,
		Temperature: temp,
		MaxTokens:   maxTokens,
	})
	if err != nil {
		return "", "", err
	}
	defer cancel()
	defer resp.Body.Close()
	return c.parseSSEStream(resp.Body, onToken, c.reasoningFlag(ctx))
}

// parseSSEStream reads an SSE stream (data: {...}\n) and extracts answer
// tokens. Answer tokens (delta.content) are delivered to onToken live as they
// arrive, with Gemma control-token stripping that survives chunk boundaries
// (stripWithCarry). Reasoning tokens (delta.reasoning_content /
// delta.reasoning) are accumulated, not streamed: for thinking models they
// carry chain-of-thought, which must never reach the user mid-stream. The two
// fields are kept in separate builders so the end-of-stream reconciliation
// mirrors mergeReasoning's precedence (ReasoningContent over Reasoning)
// instead of concatenating two distinct reasoning streams into one garbled
// string.
//
// mergeFlag is the gateway's authoritative merge_reasoning_content_in_choices
// for this model (nil when unknown, e.g. detection off or gateway
// unreachable). It steers only the end-of-stream reconciliation, the same
// way mergeReasoningForModel does for non-streaming responses:
//   - true: hoist the buffered reasoning unconditionally — the gateway says
//     the reasoning field carries the answer.
//   - false: keep the buffered reasoning private — the gateway says it is
//     deliberation.
//   - nil: decide by the model-aware policy (reasoningClassForModel).
func (c *Client) parseSSEStream(body io.Reader, onToken func(string), mergeFlag *bool) (string, string, error) {
	var full strings.Builder
	var carry string
	var reasoningContent strings.Builder
	var reasoning strings.Builder
	var finishReason string
	scanner := bufio.NewScanner(body)

	for scanner.Scan() {
		line := scanner.Text()

		// SSE format: "data: {...}" or "data: [DONE]"
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			break
		}

		var chunk openaiStreamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			log.Printf("[llm] sstream: skipping malformed chunk: %v", err)
			continue
		}

		for _, choice := range chunk.Choices {
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				finishReason = *choice.FinishReason
			}
			// Answer content (delta.content) is the reply — stream it live,
			// stripping control tokens that may be split across chunks.
			if token := choice.Delta.Content; token != "" {
				emit, newCarry := stripWithCarry(carry, token)
				carry = newCarry
				if emit != "" {
					full.WriteString(emit)
					if onToken != nil {
						onToken(emit)
					}
				}
			}
			// Reasoning fields are buffered, not streamed live.
			if choice.Delta.ReasoningContent != "" {
				reasoningContent.WriteString(choice.Delta.ReasoningContent)
			}
			if choice.Delta.Reasoning != "" {
				reasoning.WriteString(choice.Delta.Reasoning)
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return full.String(), finishReason, err
	}

	// Flush any remaining carry at stream end. A split token is now complete
	// and will be stripped by stripControlTokens.
	if carry != "" {
		cleaned := stripControlTokens(carry)
		if cleaned != "" {
			full.WriteString(cleaned)
			if onToken != nil {
				onToken(cleaned)
			}
		}
	}

	// An answer already streamed live; any buffered reasoning was
	// deliberation and is dropped (Content wins, matching mergeReasoning).
	if strings.TrimSpace(full.String()) != "" {
		return full.String(), finishReason, nil
	}

	// No answer content: reconcile the buffered reasoning with the same
	// policy as mergeReasoningForModel — prefer reasoning_content, fall
	// through to reasoning so a genuine answer in either field hoists.
	var hoisted string
	switch {
	case mergeFlag != nil && *mergeFlag:
		// The gateway says the reasoning field carries the answer: hoist
		// with control-token stripping, no CoT gate.
		hoisted = strings.TrimSpace(stripControlTokens(reasoningContent.String()))
		if hoisted == "" {
			hoisted = strings.TrimSpace(stripControlTokens(reasoning.String()))
		}
	case mergeFlag != nil:
		// The gateway says the reasoning field is deliberation: keep it
		// private even when the model name would hoist.
	default:
		// Unknown: the model-aware policy decides. Known thinking models
		// (classDeliberation) yield "" from both, so deliberation never
		// reaches the user.
		class := reasoningClassForModel(c.model)
		hoisted = mergeReasoningField(reasoningContent.String(), class)
		if strings.TrimSpace(hoisted) == "" {
			hoisted = mergeReasoningField(reasoning.String(), class)
		}
	}
	if hoisted != "" && onToken != nil {
		onToken(hoisted)
	}
	return hoisted, finishReason, nil
}

// ChatMessage sends a conversation and returns the full response Message including tool calls.
// Uses non-streaming mode to get the complete message with tool_calls in a single response.
func (c *Client) ChatMessage(ctx context.Context, messages []Message, temp float64, maxTokens int) (*Message, error) {
	return c.chatFull(ctx, messages, temp, maxTokens, nil)
}

// ChatWithTools sends a conversation with tool definitions and returns the response.
// The LLM may return tool_calls in the response for the caller to execute.
func (c *Client) ChatWithTools(ctx context.Context, messages []Message, temp float64, maxTokens int, tools []ToolDef) (*Message, error) {
	return c.chatFull(ctx, messages, temp, maxTokens, tools)
}

// chatFull does a non-streaming chat call and returns the full Message with tool calls.
//
// Degeneration guard: a response truncated at the token cap that contains a
// repetition loop is retried once with reduced temperature and a shorter
// cap; if that also degenerates or fails, an honest fail-soft message is
// returned instead of the loop text (nil error — the caller delivers it as
// a normal reply, still gated by the output policy).
func (c *Client) chatFull(ctx context.Context, messages []Message, temp float64, maxTokens int, tools []ToolDef) (*Message, error) {
	first, err := c.chatOnce(ctx, messages, temp, maxTokens, tools)
	if err != nil {
		return nil, err
	}
	if !degenerationTrapped(first.finishReason, first.msg.Content, len(first.msg.ToolCalls)) {
		return first.msg, nil
	}
	retryTemp, retryCap := degenerationRetryParams(temp, maxTokens)
	log.Printf("[llm] degeneration guard: repetition loop in truncated response (model=%s) - retrying once (temp %.2f->%.2f, cap %d->%d)", c.model, temp, retryTemp, maxTokens, retryCap)
	retry, retryErr := c.chatOnce(ctx, messages, retryTemp, retryCap, tools)
	if retryErr == nil && !degenerationTrapped(retry.finishReason, retry.msg.Content, len(retry.msg.ToolCalls)) {
		return retry.msg, nil
	}
	if retryErr != nil {
		log.Printf("[llm] degeneration guard: retry failed: %v - delivering fail-soft message", retryErr)
	} else {
		log.Printf("[llm] degeneration guard: retry still degenerating - delivering fail-soft message")
	}
	return &Message{Role: "assistant", Content: DegenerationFallback}, nil
}

// chatOnce performs one non-streaming LLM round trip and finalizes the
// response: reasoning-field reconciliation, inline tool-call salvage,
// control-token stripping, and the empty-reply check.
func (c *Client) chatOnce(ctx context.Context, messages []Message, temp float64, maxTokens int, tools []ToolDef) (*chatResult, error) {
	resp, cancel, err := c.doLLMRequest(ctx, openaiRequest{
		Model:       c.model,
		Messages:    messages,
		Temperature: temp,
		MaxTokens:   maxTokens,
		Tools:       tools,
	})
	if err != nil {
		return nil, err
	}
	defer cancel()
	defer resp.Body.Close()

	var result openaiResponse
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("parsing LLM response: %w", err)
	}

	if len(result.Choices) == 0 {
		return nil, fmt.Errorf("LLM returned no choices")
	}

	msg := &result.Choices[0].Message
	// Reconcile the reasoning fields before any further processing. The
	// gateway's authoritative setting wins when known; otherwise the
	// model-aware policy applies: thinking models (qwen3, nemotron,
	// gpt-oss) keep their deliberation private; answer-in-reasoning models
	// (gemma-4-26b) and unknown models hoist a genuine answer into Content.
	c.mergeReasoningForModel(ctx, msg)
	// Rescue inline <tool_call> XML blocks that small local models emit
	// when they violate the trained "tool call comes BEFORE prose, not
	// after" instruction. Without this, the raw XML leaks to the user as
	// visible text and the bot looks broken.
	salvageInlineToolCalls(msg)
	// Belt-and-braces: strip any remaining Gemma control tokens
	// so that no model-internal token format can ever reach the user,
	// even if a new unrecognised variant appears.
	msg.Content = strings.TrimSpace(stripControlTokens(msg.Content))
	// An empty reply is never acceptable — the family must never see
	// a blank message. If the model produced no content AND no tool
	// calls, return an honest error instead of a silent void.
	if strings.TrimSpace(msg.Content) == "" && len(msg.ToolCalls) == 0 {
		return nil, fmt.Errorf("LLM produced an empty response with no tool calls")
	}
	return &chatResult{msg: msg, finishReason: result.Choices[0].FinishReason}, nil
}

// isIncompleteJSON identifies truncation-style decode errors from
// encoding/json. The stdlib returns io.ErrUnexpectedEOF or a
// *json.SyntaxError with "unexpected end of JSON input" depending on
// where in the stream the cut happened.
func isIncompleteJSON(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "unexpected end of JSON input") ||
		strings.Contains(msg, "unexpected EOF")
}

// ChatSync sends a conversation and returns the full response (non-streaming).
func (c *Client) ChatSync(ctx context.Context, messages []Message, temp float64, maxTokens int) (string, error) {
	return c.Chat(ctx, messages, temp, maxTokens, nil)
}

// HardwareRecommendation returns a model recommendation based on available RAM.
//
// Picks are from the community default benchmark (see
// data/fc-model-benchmark/report.md): only qwen3-family models with proven
// native tool calling. gemma4:e4b (8.9 GB) is excluded because it cannot fit
// an 8 GB Pi 5, gemma4:e2b is borderline, and phi4-mini is excluded because
// it fakes tool calls (0/3). qwen3:1.7b (1.3 GB) is the Pi-class default;
// qwen3:4b is offered when there is comfortable headroom (16 GB+).
func HardwareRecommendation(ramMB int) string {
	switch {
	case ramMB >= 16384:
		// 16 GB+: qwen3:4b (2.3 GB) fits with comfortable headroom and is
		// the benchmark's richer-prose runner-up.
		return "qwen3:4b"
	case ramMB >= 8192:
		// 8-16 GB: Pi 5 class — qwen3:1.7b (1.3 GB, ~2 GB RAM) is the
		// benchmark-proven default with real tool calls.
		return "qwen3:1.7b"
	case ramMB >= 2048:
		// 2-8 GB: qwen3:1.7b still fits (~2 GB) with headroom, so prefer it
		// over the larger qwen3:4b to avoid OOM on constrained RAM.
		return "qwen3:1.7b"
	default:
		// < 2 GB: no qwen3 tier fits comfortably; fall back to a tiny model.
		return "tinyllama"
	}
}
