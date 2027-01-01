package agentcore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"reflect"
	"strings"
	"time"

	"github.com/famclaw/famclaw/internal/compress"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/mcp"
	"github.com/famclaw/famclaw/internal/policy"
	"github.com/famclaw/famclaw/internal/receipt"
	"github.com/famclaw/famclaw/internal/store"
)

// ApprovalStore provides approval persistence for the tool-call approval
// flow. *store.DB satisfies this interface. Its approval projection supplies
// decision_sequence as int64 and expires_at as time.Time directly. Alternative
// stores must preserve those types; missing or differently typed evidence cannot
// supersede a legacy denial.
type ApprovalStore interface {
	UpsertApproval(ctx context.Context, a *store.Approval) (bool, error)
	AllApprovalsForOPA() (map[string]any, error)
}

// toolPolicyInput shapes a per-call OPA input from the turn user.
func toolPolicyInput(turn *Turn, toolName string) policy.ToolCallInput {
	return policy.ToolCallInput{
		User: policy.UserInput{
			Role:     turn.User.Role,
			AgeGroup: turn.User.AgeGroup,
			Name:     turn.User.Name,
		},
		ToolName: bareToolName(toolName),
	}
}

// toolApprovalID computes a deterministic, day-scoped request ID for a
// child's tool call. Two calls with the same user, tool, and args on the
// same UTC day produce the same ID, so a re-issued call finds the existing
// pending approval instead of creating a duplicate.
func toolApprovalID(userName, toolName string, args map[string]any) string {
	day := time.Now().UTC().Format("2006-01-02")
	argJSON, _ := json.Marshal(args)
	h := sha256.Sum256([]byte(userName + ":" + toolName + ":" + string(argJSON) + ":" + day))
	return hex.EncodeToString(h[:8])
}

// A qualified approval can supersede a legacy denial only when the store can
// establish decision order and the qualified approval remains valid. Old rows
// have sequence zero; a positive sequence was assigned after migration.
func laterQualifiedApproval(value any, legacy map[string]any, now time.Time) bool {
	qualified, ok := value.(map[string]any)
	if !ok || qualified["status"] != "approved" {
		return false
	}
	prior, ok := legacy["decision_sequence"].(int64)
	if !ok || prior < 0 {
		return false
	}
	next, ok := qualified["decision_sequence"].(int64)
	if !ok || next <= prior {
		return false
	}
	legacyActor, ok := legacy["decided_by"].(string)
	if !ok || strings.TrimSpace(legacyActor) == "" {
		return false
	}
	actor, ok := qualified["decided_by"].(string)
	if !ok || strings.TrimSpace(actor) == "" {
		return false
	}
	expires, ok := qualified["expires_at"].(time.Time)
	return ok && now.Before(expires)
}

// ToolLoopDeps holds dependencies for the tool loop stage.
type ToolLoopDeps struct {
	Pool          *mcp.Pool
	ClientFactory func(turn *Turn) llm.Chatter
	Temperature   float64
	MaxTokens     int
	MaxIterations int // default 10
	// ContextWindow, when > 0, enables per-iteration compression of the
	// llmMsgs buffer before each follow-up LLM call. Tool reply messages
	// are marked Prunable so they get evicted before user/assistant turns
	// when over budget. This is the v0.5.9 web_fetch overflow fix.
	ContextWindow int
	// BuiltinHandler dispatches builtin tools (spawn_agent, etc.) that are
	// not in the MCP pool. Keyed by tool name prefix "builtin__"; it returns
	// response text as a string and an error.
	BuiltinHandler func(ctx context.Context, name string, args map[string]any) (string, error)
	// PolicyEvaluator gates each tool call through the OPA tool_policy rules.
	// When nil, no per-call policy enforcement is applied (useful for tests).
	PolicyEvaluator ToolPolicyEvaluator
	// ApprovalStore provides approval persistence for the tool-call
	// approval flow. When nil, request_approval decisions fail closed
	// (the tool does not execute).
	ApprovalStore ApprovalStore
	// RebuildHistory toggles the model-authored history rebuild path.
	// When true, each LLM call inside the tool loop is sent
	// [system, rebuilt_user_message] where rebuilt_user_message is
	// produced by RebuildUserMessage from the accumulated HistoryItem
	// slice. When false (default), the legacy append-tool-result path
	// runs. This flag will become the default in a follow-up phase
	// after Phase 1c populates eval/memory/next_goal from model output.
	RebuildHistory bool
	// AbortQueueOnPageChange aborts remaining tool calls in a single LLM
	// response when an earlier mutating call changed the page state (URL or
	// active element). Without this guard, queued actions execute against the
	// stale ref table from before the change. Default false.
	AbortQueueOnPageChange bool
	// EnableLoopDetector enables the breaker's repetition tracking: escalating
	// prose nudges via the rebuilt user_message when the agent repeats the same
	// action 5/8/12 times in a 20-action window. Has no effect unless
	// RebuildHistory is also true (the nudge is injected into the rebuilt user
	// message). Default false.
	EnableLoopDetector bool
	// ReceiptStore persists mutation receipts for outcome feedback and audit.
	// When non-nil, the tool loop records a receipt after each attempted
	// mutation. Same-turn idempotency — not dispatching an identical mutation
	// twice in one loop — is enforced in-loop from the recorded ToolResults;
	// receipts never block a later turn's explicit retry. Provider-neutral:
	// the receipt stores the tool name and args opaquely.
	ReceiptStore receipt.Store
	// ActivateDeferred, when set, gives a direct call to a deferred tool
	// (progressive tool disclosure, issue #540) a chance to implicitly
	// activate it on the live turn instead of being denied as "not
	// available". It returns the canonical tool name that was activated.
	// Authorization stays with the hook: a tool the caller's role may not
	// use simply is not activated, and the standard denial path runs.
	ActivateDeferred func(name string) (string, bool)
}

// NewStageToolLoop returns a stage that executes MCP tool calls from LLM responses.
func NewStageToolLoop(deps ToolLoopDeps) Stage {
	if deps.MaxIterations == 0 {
		deps.MaxIterations = 25
	}

	return func(ctx context.Context, turn *Turn) error {
		if deps.Pool == nil && deps.BuiltinHandler == nil {
			return nil
		}

		// Check if LLM call produced tool calls
		pendingRaw, ok := turn.GetMeta("pending_tool_calls")
		if !ok {
			return nil
		}
		pendingCalls, ok := pendingRaw.([]llm.ToolCall)
		if !ok || len(pendingCalls) == 0 {
			return nil
		}

		msgsRaw, _ := turn.GetMeta("llm_messages")
		llmMsgs, _ := msgsRaw.([]llm.Message)
		if llmMsgs == nil {
			return nil
		}

		client := deps.ClientFactory(turn)
		if client == nil {
			return nil
		}

		// prevURL tracks the most recent URL seen in any mutating tool result.
		// Used by AbortQueueOnPageChange across all iterations of the turn.
		var prevURL string

		// Build the assistant message with tool calls
		assistantMsg := llm.Message{
			Role:      "assistant",
			Content:   turn.Output,
			ToolCalls: pendingCalls,
		}
		llmMsgs = append(llmMsgs, assistantMsg)

		// Capture system prompt and user request for rebuild mode before
		// the loop mutates llmMsgs.
		var history []HistoryItem
		var rbSystemPrompt, rbUserRequest string
		if deps.RebuildHistory {
			for _, m := range llmMsgs {
				if rbSystemPrompt == "" && m.Role == "system" {
					rbSystemPrompt = m.Content
				}
				if m.Role == "user" {
					rbUserRequest = m.Content
				}
			}
		}

		// lastModelText is the text portion of the most recent LLM response —
		// emitted alongside the tool_calls now in pendingCalls. Initialized
		// from turn.Output (the pre-loop assistant response); updated at the
		// end of each iteration after ChatWithTools returns.
		lastModelText := turn.Output

		failedCalls := newUnsuccessfulCallIndex()
		breakerUser := ""
		if turn.User != nil {
			breakerUser = turn.User.Name
		}
		breaker := newToolLoopBreaker(breakerUser)
		// correctiveDone marks the single follow-up LLM call the breaker
		// allows after firing, so the model can close out with the refusal
		// feedback instead of being cut off mid-thought.
		correctiveDone := false
		var flagCache toolFlagIndexCache
		var searchExcerpts []SearchExcerpt

		// Execute tool calls
		for i := 0; i < deps.MaxIterations; i++ {
			if len(pendingCalls) == 0 {
				break
			}

			// Record the turn.ToolCalls length before this iteration so we
			// can collect only this iteration's results for the history item.
			tcStart := len(turn.ToolCalls)

			// Build allowlist from turn.Tools — only tools offered to the LLM
			// can be called, even if the pool or handler would accept them.
			turnAllowed := make(map[string]bool, len(turn.Tools))
			for _, t := range turn.Tools {
				turnAllowed[t.Name] = true
			}

			// Resolve per-tool declarations without conflating tools with the
			// same bare name.
			turnReadOnly, turnRepeatable := flagCache.get(turn.Tools)

			// pageChanged is reset per-batch: set when a mutating tool call
			// produces a different URL than the last known one.
			pageChanged := false

			// batchImages is reset per-batch and holds base64 data URIs from
			// MCP image content (android-control screenshots). It never
			// reaches llmMsgs: the describe step below consumes it and only
			// text continues.
			var batchImages []string

			// imageEvidenceIdxs tracks, per batch, the ToolResults recorded
			// for image-only MCP calls. Their provenance evidence is deferred
			// until the describe step confirms a textual result actually
			// reached the model, so the synthetic screenshot note can never
			// ground the outbound gate on its own.
			var imageEvidenceIdxs []int

			for _, tc := range pendingCalls {
				// An omitted arguments field decodes to nil; explicit null and {}
				// decode to an empty map. Treat these no-argument calls alike.
				if tc.Function.Arguments == nil {
					tc.Function.Arguments = llm.ToolCallArguments{}
				}
				// Abort remaining queued calls if an earlier mutating action
				// changed the page — those refs are now stale.
				if pageChanged && deps.AbortQueueOnPageChange {
					const skipMsg = "[skipped: page changed earlier in batch — re-evaluate]"
					llmMsgs = append(llmMsgs, llm.Message{
						Role:       "tool",
						Content:    skipMsg,
						ToolCallID: tc.ID,
					})
					// This unexecuted skip keeps the received name and has no error,
					// so dedup ignores it; a later allowed call is normalized below.
					// Revisit normalization if skips gain error semantics.
					turn.ToolCalls = append(turn.ToolCalls, ToolResult{
						ToolName:    tc.Function.Name,
						Args:        tc.Function.Arguments,
						Output:      skipMsg,
						Disposition: DispositionSkipped,
						Duration:    0,
					})
					continue
				}
				log.Printf("[agentcore][%s] tool_call: %s", turn.User.Name, tc.Function.Name)
				start := time.Now()

				// Local LLMs occasionally emit the bare tool name
				// ("web_fetch") instead of the namespaced form
				// ("builtin__web_fetch"). If the bare name is unqualified
				// and is not itself offered, rewrite it when the prefixed
				// builtin form is in the turn allowlist. Mismatches
				// still fall through to the unknown-tool error below.
				if !turnAllowed[tc.Function.Name] && !strings.HasPrefix(tc.Function.Name, "builtin__") &&
					!strings.HasPrefix(tc.Function.Name, "mcp__") {
					if turnAllowed["builtin__"+tc.Function.Name] {
						log.Printf("[agentcore][%s] tool_call normalized: %s -> builtin__%s",
							turn.User.Name, tc.Function.Name, tc.Function.Name)
						tc.Function.Name = "builtin__" + tc.Function.Name
					}
				}

				// The breaker blocked this tool after repeated failures this
				// turn: refuse the call instead of executing it.
				if breaker.isBlocked(tc.Function.Name) {
					log.Printf("[agentcore][tool_loop_breaker] refused call to blocked tool %s (user=%s)", tc.Function.Name, breaker.userName)
					llmMsgs = append(llmMsgs, llm.Message{
						Role:       "tool",
						Content:    toolBlockedRefusal,
						ToolCallID: tc.ID,
					})
					turn.ToolCalls = append(turn.ToolCalls, ToolResult{
						ToolName:    tc.Function.Name,
						Args:        tc.Function.Arguments,
						Error:       ErrToolLoopBlocked,
						Output:      toolBlockedRefusal,
						Disposition: DispositionSkipped,
						Duration:    time.Since(start),
					})
					continue
				}

				// Suppress identical unsuccessful or uncertain calls within this
				// turn. An uncertain outcome must not be described as a failure:
				// the original operation may already have taken effect. A call
				// that never executed (denied by policy, pending approval)
				// must not be described as having failed either.
				// Each lookup indexes results appended since the previous call,
				// including earlier denials and skips in this batch.
				if prior, found := failedCalls.find(tc.Function.Name, tc.Function.Arguments, turn.ToolCalls); found {
					reason := "this call was not successful earlier in this turn."
					duplicateErr := ErrToolAlreadyFailed
					switch prior.Disposition {
					case DispositionDenied:
						// A denial has two distinct causes: the tool is absent
						// from the turn allowlist (never executed, and never
						// will be this turn) or a policy gate blocked it.
						// Name which, so the model isn't told an allowlisted
						// tool "was blocked by policy" when the real cause is
						// the allowlist.
						if len(turnAllowed) > 0 && !turnAllowed[tc.Function.Name] {
							reason = "this tool was not available for this turn (not in the turn allowlist); it was denied earlier. Do not retry it this turn."
						} else {
							reason = "this call was blocked by policy earlier in this turn; try a different approach instead of repeating it."
						}
					case DispositionSkipped:
						reason = "this call was skipped earlier in this turn and was not run; try a different approach instead of repeating it."
						if errors.Is(prior.Error, ErrUnknownTool) {
							reason = "tool unavailable; not run; this call was skipped earlier. Try a different approach."
							duplicateErr = fmt.Errorf("%w: %w", ErrToolAlreadyFailed, ErrUnknownTool)
						}
					case DispositionPending:
						reason = "this call is pending approval earlier in this turn; try a different approach instead of repeating it."
					case DispositionAttempted:
						reason = "this exact tool call already failed earlier in this turn; try a different approach instead of repeating it"
						if prior.Outcome == OutcomeUnknown {
							reason = "the outcome of this exact tool call is uncertain; verify before trying again"
						}
					}
					injectToolError(&llmMsgs, turn, tc, duplicateErr, reason, start)
					if prior.Disposition == DispositionAttempted && prior.Outcome == OutcomeFailure {
						// Second identical (tool, args) failure: the model is
						// stuck re-issuing a call that already failed. Block
						// the tool and break instead of spending another
						// iteration on corrective feedback.
						breaker.breakIdenticalRepeat(tc.Function.Name, prior.Error)
					}
					continue
				}

				// Reject tools not in the turn's allowlist (prevents
				// hallucinated/injected calls from bypassing role filtering).
				// A deferred tool (progressive disclosure, issue #540) called
				// directly gets one implicit-activation chance via the hook;
				// anything the hook cannot authorize still takes the denial.
				if len(turnAllowed) > 0 && !turnAllowed[tc.Function.Name] && deps.ActivateDeferred != nil {
					if canonical, ok := deps.ActivateDeferred(tc.Function.Name); ok {
						log.Printf("[agentcore][%s] deferred tool implicitly activated: %s", turn.User.Name, canonical)
						tc.Function.Name = canonical
						turnAllowed[canonical] = true
					}
				}
				if len(turnAllowed) > 0 && !turnAllowed[tc.Function.Name] {
					llmMsgs = append(llmMsgs, llm.Message{
						Role:       "tool",
						Content:    fmt.Sprintf("Error: tool %q not available", tc.Function.Name),
						ToolCallID: tc.ID,
					})
					turn.ToolCalls = append(turn.ToolCalls, ToolResult{
						ToolName:    tc.Function.Name,
						Args:        tc.Function.Arguments,
						Error:       fmt.Errorf("tool %q not in turn allowlist", tc.Function.Name),
						Disposition: DispositionDenied,
						Duration:    time.Since(start),
					})
					continue
				}

				// Same-turn mutation idempotency (issue #578): an identical
				// mutating call whose exact (tool, args) already succeeded
				// earlier in THIS turn is not dispatched again — a second
				// dispatch would risk performing the mutation twice. Read-only
				// repeats are legitimate and pass through, and so do calls the
				// owning package declares Repeatable (pressing ArrowDown five
				// times to scroll is one intent, not five accidental
				// dispatches). Prior turns' receipts are never consulted here,
				// so a later turn's explicit retry is never blocked.
				if !turnRepeatable[tc.Function.Name] && priorSuccessfulMutation(turn.ToolCalls, turnReadOnly, tc.Function.Name, tc.Function.Arguments) {
					injectToolError(&llmMsgs, turn, tc, ErrMutationAlreadyRun,
						"this exact mutation already succeeded earlier in this turn; do not repeat it — repeating it could perform the action twice.", start)
					continue
				}

				// OPA tool_policy gate — replaces the older hardcoded keyword
				// block. On evaluator error, fail closed and log the cause
				// internally; never leak raw evaluator error text to the LLM
				// transcript (could expose internal paths / module names).
				//
				// Action semantics (matching decision.rego):
				//   "allow"              → proceed to execution
				//   "request_approval"   → create pending approval, tell the
				//                          model the parent is being asked
				//   "pending"            → parent already notified, wait
				//   "block"              → refuse with a reason
				if deps.PolicyEvaluator != nil {
					legacyID := toolApprovalID(turn.User.Name, bareToolName(tc.Function.Name), tc.Function.Arguments)
					requestID := "v2-" + toolApprovalID(turn.User.Name, tc.Function.Name, tc.Function.Arguments)
					input := toolPolicyInput(turn, tc.Function.Name)
					input.Args = tc.Function.Arguments
					input.RequestID = requestID
					if deps.ApprovalStore != nil {
						var apErr error
						input.Approvals, apErr = deps.ApprovalStore.AllApprovalsForOPA()
						if apErr != nil {
							// Fail closed: if we cannot read existing approvals,
							// the policy cannot see a prior denial. Proceeding
							// would let a denied executable file_write look like
							// a fresh request — failing open on a child-safety
							// boundary. Block instead.
							log.Printf("[stage_tool_loop] approval store read failed for %s: %v (failing closed)", tc.Function.Name, apErr)
							injectToolError(&llmMsgs, turn, tc, ErrToolBlocked, "approval unavailable", start)
							continue
						}
					}

					// Old bare-name approvals did not identify the implementation.
					// Carry forward only denials, in an isolated OPA input map.
					// Legacy approvals and pending requests need a fresh identity-specific decision.
					if legacy, ok := input.Approvals[legacyID].(map[string]any); ok && legacy["status"] == "denied" && !laterQualifiedApproval(input.Approvals[requestID], legacy, time.Now()) {
						approvals := make(map[string]any, len(input.Approvals)+1)
						for id, approval := range input.Approvals {
							approvals[id] = approval
						}
						approvals[requestID] = legacy
						input.Approvals = approvals
					}

					decision, perr := deps.PolicyEvaluator.EvaluateToolCall(ctx, input)
					if perr != nil {
						log.Printf("[stage_tool_loop] policy evaluator error for %s: %v (failing closed)", tc.Function.Name, perr)
						injectToolError(&llmMsgs, turn, tc, ErrToolBlocked, "blocked by policy", start)
						continue
					}

					switch decision.Action {
					case "allow":
						// proceed to execution below
					case "request_approval":
						// Create a pending approval scoped to this child +
						// tool call. If the store is unavailable or the
						// insert fails, fail CLOSED — the tool must not run.
						if deps.ApprovalStore == nil {
							log.Printf("[stage_tool_loop] approval store nil for %s (failing closed)", tc.Function.Name)
							injectToolError(&llmMsgs, turn, tc, ErrToolBlocked, "approval unavailable", start)
							continue
						}
						a := &store.Approval{
							ID:          requestID,
							UserName:    turn.User.Name,
							UserDisplay: turn.User.DisplayName,
							AgeGroup:    turn.User.AgeGroup,
							Category:    "tool:" + bareToolName(tc.Function.Name),
							QueryText:   approvalDescription(tc.Function.Name, tc.Function.Arguments),
						}
						if _, err := deps.ApprovalStore.UpsertApproval(ctx, a); err != nil {
							log.Printf("[stage_tool_loop] approval creation failed for %s: %v (failing closed)", tc.Function.Name, err)
							injectToolError(&llmMsgs, turn, tc, ErrToolBlocked, "approval unavailable", start)
							continue
						}
						// Tell the LLM the parent is being asked. The tool
						// did NOT execute.
						llmMsgs = append(llmMsgs, llm.Message{
							Role:       "tool",
							Content:    "I'm asking a parent for permission to do this. They'll decide soon.",
							ToolCallID: tc.ID,
						})
						turn.ToolCalls = append(turn.ToolCalls, ToolResult{
							ToolName:    tc.Function.Name,
							Args:        tc.Function.Arguments,
							Error:       ErrApprovalRequested,
							Disposition: DispositionPending,
							Duration:    time.Since(start),
						})
						continue
					case "pending":
						// A prior approval for this request is still waiting.
						// Don't re-request. Only the pending state is confirmed
						// here — neither delivery to a parent nor any scheduled
						// retry — so the tool-role message must not claim either.
						llmMsgs = append(llmMsgs, llm.Message{
							Role:       "tool",
							Content:    "This request is awaiting a parent decision. The tool was not run, so there is no result.",
							ToolCallID: tc.ID,
						})
						turn.ToolCalls = append(turn.ToolCalls, ToolResult{
							ToolName:    tc.Function.Name,
							Args:        tc.Function.Arguments,
							Error:       ErrApprovalPending,
							Disposition: DispositionPending,
							Duration:    time.Since(start),
						})
						continue
					default:
						// "block" or anything unrecognized — fail closed.
						reason := decision.Reason
						if reason == "" {
							reason = "blocked by policy"
						}
						injectToolError(&llmMsgs, turn, tc, ErrToolBlocked, reason, start)
						continue
					}
				}

				// Snapshot the actual invocation before a handler can mutate its arguments.
				invocationArgs := snapshotCallArgs(tc.Function.Arguments)

				// The explicit builtin namespace selects the handler even when an
				// allowed MCP tool has the same bare name.
				if strings.HasPrefix(tc.Function.Name, "builtin__") && deps.BuiltinHandler != nil {
					callCtx := ctx
					var searchSink *searchExcerptSink
					if tc.Function.Name == "builtin__web_search" {
						searchSink = &searchExcerptSink{}
						callCtx = context.WithValue(ctx, searchExcerptKey{}, searchSink)
					}
					result, err := deps.BuiltinHandler(callCtx, tc.Function.Name, tc.Function.Arguments)
					if err == nil && searchSink != nil {
						for _, excerpt := range searchSink.values {
							duplicate := false
							for _, prior := range searchExcerpts {
								if prior == excerpt {
									duplicate = true
									break
								}
							}
							if !duplicate && len(searchExcerpts) < 3 {
								searchExcerpts = append(searchExcerpts, excerpt)
							}
						}
					}
					duration := time.Since(start)
					if err != nil {
						log.Printf("[agentcore] builtin tool %s reported an error (%s)", tc.Function.Name, duration)
						display := ToolErrorDisplayWithCause(tc.Function.Name, turnReadOnlyLookup(turnReadOnly, tc.Function.Name), result, err)
						if hint := breaker.recordFailure(tc.Function.Name, err); hint != "" {
							display += "\n\n" + hint
						}
						llmMsgs = append(llmMsgs, llm.Message{
							Role:       "tool",
							Content:    display,
							ToolCallID: tc.ID,
						})
						turn.ToolCalls = append(turn.ToolCalls, ToolResult{
							ToolName:    tc.Function.Name,
							Args:        invocationArgs,
							Error:       err,
							Output:      display,
							Outcome:     OutcomeFailure,
							Disposition: DispositionAttempted,
							Duration:    duration,
						})
						recordMutationReceipt(ctx, deps.ReceiptStore, turn, turnReadOnly, &turn.ToolCalls[len(turn.ToolCalls)-1])
					} else {
						breaker.recordSuccess(tc.Function.Name)
						log.Printf("[agentcore][%s] tool_ok: %s bytes=%d (%s)", turn.User.Name, tc.Function.Name, len(result), duration)
						// An empty builtin result must not hand the model a
						// blank tool message: it gets the same honest notice
						// an empty MCP result gets, and the notice is
						// recorded as no evidence so it cannot clear the
						// outbound provenance gate.
						toolContent, evidence := result, result
						if strings.TrimSpace(result) == "" {
							toolContent, evidence = mcpEmptyResultNote, ""
						}
						llmMsgs = append(llmMsgs, llm.Message{
							Role:       "tool",
							Content:    toolContent,
							ToolCallID: tc.ID,
						})
						turn.ToolCalls = append(turn.ToolCalls, ToolResult{
							ToolName:    tc.Function.Name,
							Args:        invocationArgs,
							Output:      toolContent,
							Evidence:    evidence,
							Outcome:     OutcomeSuccess,
							Disposition: DispositionAttempted,
							Duration:    duration,
						})
						recordMutationReceipt(ctx, deps.ReceiptStore, turn, turnReadOnly, &turn.ToolCalls[len(turn.ToolCalls)-1])
						if deps.AbortQueueOnPageChange && isMutatingBrowserAction(tc.Function.Name) {
							if u := extractFirstURL(result); u != "" {
								if prevURL != "" && u != prevURL {
									pageChanged = true
								}
								prevURL = u
							}
						}
					}
					if deps.EnableLoopDetector {
						breaker.observeAction(tc.Function.Name, invocationArgs)
					}
					continue
				}

				if deps.Pool == nil || !deps.Pool.HasTool(tc.Function.Name) {
					llmMsgs = append(llmMsgs, llm.Message{
						Role:       "tool",
						Content:    fmt.Sprintf("Error: unknown tool %q", tc.Function.Name),
						ToolCallID: tc.ID,
					})
					turn.ToolCalls = append(turn.ToolCalls, ToolResult{
						ToolName:    tc.Function.Name,
						Args:        invocationArgs,
						Error:       fmt.Errorf("%w %q", ErrUnknownTool, tc.Function.Name),
						Disposition: DispositionSkipped,
						Duration:    time.Since(start),
					})
					continue
				}

				result, err := deps.Pool.CallTool(ctx, tc.Function.Name, tc.Function.Arguments)
				duration := time.Since(start)

				var toolText string
				if err != nil {
					toolText = "Tool outcome uncertain; verify before trying again." + MCPUncertainCauseSuffix(err)
					turn.ToolCalls = append(turn.ToolCalls, ToolResult{
						ToolName:    tc.Function.Name,
						Args:        invocationArgs,
						Error:       err,
						Outcome:     OutcomeUnknown,
						Disposition: DispositionAttempted,
						Duration:    duration,
					})
					recordMutationReceipt(ctx, deps.ReceiptStore, turn, turnReadOnly, &turn.ToolCalls[len(turn.ToolCalls)-1])
				} else if result == nil || result.IsError {
					// MCP error content is untrusted: do not copy or parse it as a
					// builtin search cause. Outcome records unknown versus failure so
					// rebuilt history preserves that distinction with a generic error.
					outcome := OutcomeFailure
					callErr := fmt.Errorf("tool did not return a successful result")
					if result == nil {
						outcome = OutcomeUnknown
						toolText = "Tool outcome uncertain; verify before trying again."
					} else {
						toolText = ToolErrorDisplay(tc.Function.Name, turnReadOnlyLookup(turnReadOnly, tc.Function.Name), "")
						if hint := breaker.recordFailure(tc.Function.Name, callErr); hint != "" {
							toolText += "\n\n" + hint
						}
					}
					turn.ToolCalls = append(turn.ToolCalls, ToolResult{
						ToolName:    tc.Function.Name,
						Args:        invocationArgs,
						Error:       callErr,
						Outcome:     outcome,
						Disposition: DispositionAttempted,
						Duration:    duration,
					})
					recordMutationReceipt(ctx, deps.ReceiptStore, turn, turnReadOnly, &turn.ToolCalls[len(turn.ToolCalls)-1])
				} else {
					breaker.recordSuccess(tc.Function.Name)
					var images []string
					if result != nil && len(result.Content) > 0 {
						toolText, images = SplitMCPContent(result.Content)
					}
					if strings.TrimSpace(toolText) == "" {
						// A tool may return its answer solely as structured
						// content; preserve it as evidence instead of handing
						// the model an empty tool message. Whitespace-only text
						// counts as none.
						toolText = StructuredEvidenceText(result)
					}
					// Evidence is the result text this call actually returned —
					// captured BEFORE the image-note rewrite below, so the
					// synthetic screenshot note can never masquerade as evidence.
					evidence := toolText
					if len(images) > 0 {
						// MCP image results (android-control screenshots)
						// must never be JSON-stringified into the transcript
						// (the old behaviour), nor appended to llmMsgs as raw
						// image_url parts: image+tools in one request makes
						// local multimodal models silently drop tool calls
						// (data/fc-vision-plus-tools), base64 blows the
						// context window, and a tool-role image is invisible
						// to the vision path. Instead the raw base64 stays in
						// this loop-local buffer: after the batch we run the
						// no-tools describe step once (describeBatchImages)
						// and only its text description continues into the
						// follow-up call, history rebuild, compression and
						// any audit copy. The base64 reaches exactly one
						// place: the describe request.
						batchImages = append(batchImages, images...)
						note := fmt.Sprintf("[screenshot returned by %s; vision description follows]", tc.Function.Name)
						if strings.TrimSpace(evidence) != "" {
							note += ": " + evidence
						} else {
							// Whitespace-only text is no textual result;
							// normalizing keeps the deferral check and the
							// ledger's emptiness rule in agreement.
							evidence = ""
						}
						toolText = note
						if evidence == "" {
							// Image-only result: no textual result has reached
							// the model yet. Its evidence is deferred until the
							// describe step confirms the description that
							// continues into the follow-up call (below).
							imageEvidenceIdxs = append(imageEvidenceIdxs, len(turn.ToolCalls))
						}
					}
					if strings.TrimSpace(evidence) == "" && len(images) == 0 {
						// The call completed but returned no renderable
						// content: the model gets an honest notice, and the
						// result is recorded as no evidence so it cannot
						// clear the outbound provenance gate. Blocks whose
						// payload this loop cannot render (audio, binary
						// resources) are named by the notice instead of
						// claiming nothing came back — the subagent dispatch
						// path applies the same rule.
						evidence = ""
						toolText = mcpEmptyResultNote
						if result != nil && len(result.Content) > 0 {
							if note := UnrenderableContentNote(tc.Function.Name, result.Content); note != "" {
								toolText = note
							}
						}
					}
					turn.ToolCalls = append(turn.ToolCalls, ToolResult{
						ToolName:    tc.Function.Name,
						Args:        invocationArgs,
						Output:      toolText,
						Evidence:    evidence,
						Outcome:     OutcomeSuccess,
						Disposition: DispositionAttempted,
						Duration:    duration,
					})
					recordMutationReceipt(ctx, deps.ReceiptStore, turn, turnReadOnly, &turn.ToolCalls[len(turn.ToolCalls)-1])
				}

				llmMsgs = append(llmMsgs, llm.Message{
					Role:       "tool",
					Content:    toolText,
					ToolCallID: tc.ID,
				})
				if deps.EnableLoopDetector {
					breaker.observeAction(tc.Function.Name, invocationArgs)
				}
				if err == nil && deps.AbortQueueOnPageChange && isMutatingBrowserAction(tc.Function.Name) {
					if u := extractFirstURL(toolText); u != "" {
						if prevURL != "" && u != prevURL {
							pageChanged = true
						}
						prevURL = u
					}
				}
			}

			// The breaker stopped this turn: let the model close out with
			// exactly one corrective cycle (refusal/correction feedback ->
			// final answer), then end. Never burn the remaining iterations.
			if breaker.brokeOut && !correctiveDone {
				correctiveDone = true
			}

			// Vision describe: MCP image tool results (android-control
			// screenshots) are consumed here — one no-tools describe call for
			// the whole batch — so only a text description continues into
			// the follow-up LLM call. Never send image parts alongside tool
			// definitions in this loop (see data/fc-vision-plus-tools).
			var visionNote string
			if len(batchImages) > 0 {
				var described bool
				visionNote, described = describeBatchImages(ctx, client, deps.Temperature, batchImages)
				if described {
					// The description continues into the follow-up call: it IS
					// the textual result the model received, so it grounds the
					// image-only results recorded this batch. A failed describe
					// leaves them without evidence, so a fabricated screenshot
					// description cannot clear the provenance gate.
					for _, idx := range imageEvidenceIdxs {
						turn.ToolCalls[idx].Evidence = visionNote
					}
				}
			}

			if deps.RebuildHistory {
				// Collect tool results from this iteration and append a history item.
				iterResults := turn.ToolCalls[tcStart:]
				resultStrs := make([]string, 0, len(iterResults))
				for _, tr := range iterResults {
					resultStrs = append(resultStrs, rebuildResultLine(tr))
				}
				if visionNote != "" {
					resultStrs = append(resultStrs, visionNote)
				}
				eval, memory, nextGoal := ParseSelfSummary(lastModelText)
				if eval == "" {
					eval = "(n/a)"
				}
				if memory == "" {
					memory = "(n/a)"
				}
				if nextGoal == "" {
					nextGoal = "(n/a)"
				}
				history = append(history, HistoryItem{
					StepNum:  i + 1,
					Eval:     eval,
					Memory:   memory,
					NextGoal: nextGoal,
					Results:  resultStrs,
				})
				// Rebuild the full message slice from accumulated history so
				// the next LLM call sees [system, fresh_user_message_block]
				// instead of the ever-growing append of raw tool messages.
				// Only prepend a system message if the original conversation
				// had one — forcing an empty system message changes the
				// prompt shape and can alter model behavior.
				stepInfo := ""
				if deps.EnableLoopDetector {
					if nudge := breaker.repetitionNudge(); nudge != "" {
						stepInfo = nudge
					}
				}
				llmMsgs = llmMsgs[:0]
				if rbSystemPrompt != "" {
					llmMsgs = append(llmMsgs, llm.Message{Role: "system", Content: rbSystemPrompt})
				}
				llmMsgs = append(llmMsgs, llm.Message{
					Role:    "user",
					Content: RebuildUserMessage(history, AgentState{UserRequest: rbUserRequest, StepInfo: stepInfo}, nil),
				})
			} else {
				// Per-iteration compression. Tool messages are marked Prunable
				// so they get evicted before user/assistant turns when over
				// budget. Before this guard, a single big tool result (the
				// v0.5.9 web_fetch overflow bug) would push the next LLM call
				// past n_ctx with no recovery path.
				if deps.ContextWindow > 0 {
					prunable := make(map[int]bool, len(llmMsgs))
					for j, m := range llmMsgs {
						if m.Role == "tool" {
							prunable[j] = true
						}
					}
					cmsgs := LLMToCompress(llmMsgs, prunable)
					opts := compress.Options{ContextWindow: deps.ContextWindow}
					idx := compress.CompressIndices(cmsgs, opts)
					llmMsgs = CompressToLLM(llmMsgs, idx)
				}
			}

			// Legacy path: hand the vision description to the follow-up call
			// as a user-role message (text only — the image parts were
			// consumed by the describe step and never enter this buffer).
			if visionNote != "" && !deps.RebuildHistory {
				llmMsgs = append(llmMsgs, llm.Message{Role: "user", Content: visionNote})
			}

			// Call LLM again with tool results
			toolDefs := toolsToLLMDefs(turn.Tools)
			msg, err := client.ChatWithTools(ctx, llmMsgs, deps.Temperature, deps.MaxTokens, toolDefs)
			if err != nil {
				return fmt.Errorf("LLM error in tool loop iteration %d: %w", i+1, err)
			}

			turn.Output = msg.Content
			pendingCalls = msg.ToolCalls
			lastModelText = msg.Content

			if correctiveDone {
				// The breaker already fired: this corrective response closes
				// the turn; tool calls it requests are not run.
				pendingCalls = nil
			}

			if !deps.RebuildHistory && len(pendingCalls) > 0 {
				llmMsgs = append(llmMsgs, *msg)
			}
		}
		// Whether the model authored answer text this turn, captured BEFORE the
		// search-excerpt fallback can fill an empty reply with snippets.
		// Snippets are not a model answer: the outcome warning still leads a
		// reply that is nothing but excerpts (issue #578).
		modelAnswered := strings.TrimSpace(turn.Output) != ""
		if !modelAnswered {
			turn.Output = renderSearchExcerpts(searchExcerpts)
		}

		// Summarize attempted outcomes separately from policy and skipped
		// dispositions, including turns that exhaust the iteration budget.
		// The user-facing warning is plain English and covers only outcomes
		// the user must know about; the detailed state-machine diagnostics
		// are logged for audit instead of being dumped on the chat reply.
		readOnlyIdx, _ := flagCache.get(turn.Tools)
		warning, internalNotes := classifyOutcomeNotes(turn.ToolCalls, readOnlyIdx)
		if internalNotes != "" {
			log.Printf("[agentcore][%s] tool_outcome_internal: %s", turn.User.Name, internalNotes)
		}
		// Final tool-less synthesis on cap/break exit (issue #575): when the
		// loop ends on the iteration cap or the breaker with no
		// model-authored answer, the last LLM response is almost always a
		// bare tool-call message. Issuing exactly one extra no-tools call
		// lets the model summarize what already succeeded instead of
		// discarding the multi-step session behind a dead-end canned string.
		// The canned notes remain the fallback when synthesis itself fails
		// or returns empty text.
		synthesized := false
		if (breaker.brokeOut || len(pendingCalls) > 0) && strings.TrimSpace(turn.Output) == "" {
			if text, ok := synthesizeTurnSummary(ctx, client, llmMsgs, deps.Temperature, deps.MaxTokens); ok {
				turn.Output = text
				synthesized = true
				// Downstream stages and audit logs only see turn.Output;
				// record that this answer was synthesized after a cut-short
				// exit so it stays distinguishable from a normal stopped turn.
				turn.SetMeta("final_synthesized", true)
				exit := "tool-loop cap"
				if breaker.brokeOut {
					exit = "tool-loop break"
				}
				log.Printf("[agentcore][%s] final answer synthesized after %s", turn.User.Name, exit)
			}
		}

		// The model's result-bearing answer, captured before any runtime note
		// is prepended. The outbound provenance gate inspects only this, so the
		// gate is independent of the per-tool outcome warnings above it.
		asserted := strings.TrimSpace(turn.Output) != ""
		if breaker.brokeOut {
			// The turn ended because the breaker stopped a failing tool-call
			// loop, not because the iteration budget ran out: disclose the
			// break honestly in plain English (the detailed breakSummary is
			// logged by the breaker) and suppress the misleading
			// iteration-limit note. A synthesized progress summary keeps the
			// same break-disclosure prefix, so the honest abort disclosure is
			// guaranteed deterministically rather than relying on the model
			// to mention that the turn was cut short.
			log.Printf("[agentcore][%s] tool_loop_break: %s", breaker.userName, breaker.breakSummary)
			pendingCalls = nil
			if turn.Output == "" {
				turn.Output = userBreakNote
			} else {
				turn.Output = userBreakNote + "\n\n" + turn.Output
			}
		}
		if len(pendingCalls) > 0 {
			// The model's last text is an intermediate report, not a completed
			// answer: it still requests calls the budget prevented us from
			// executing. The detailed cap diagnostic is logged, not shown;
			// the user keeps the intermediate text plus the plain-English
			// warning for any mutating-tool outcomes.
			var capNames []string
			for _, pc := range pendingCalls {
				capNames = append(capNames, pc.Function.Name)
			}
			log.Printf("[agentcore][%s] tool_iteration_cap: %s not run", turn.User.Name, formatToolNames(capNames))
			if synthesized {
				// The synthesized summary asserts results, so the outbound
				// provenance gate runs on it exactly as it does on a normal
				// stopped-turn answer; the outcome warning still leads.
				if note := outboundProvenanceNote(turn.ToolCalls, true, true); note != "" {
					turn.Output = note + "\n\n" + turn.Output
				}
				if warning != "" {
					turn.Output = warning + "\n\n" + turn.Output
				}
			} else {
				if warning != "" {
					warning += " "
				}
				if turn.Output != "" {
					turn.Output = warning + userCapNote + "\n\n" + turn.Output
				} else {
					turn.Output = warning + userCapNote
				}
			}
		} else {
			// The model stopped (no further tool calls requested).
			//
			// Outbound provenance gate (DEP-145 b): an answer that asserts a
			// result must map to a real tool_ok this turn. When every requested
			// interaction failed or was denied/skipped/pending, flag the
			// unverified claim. Language- and tool-name-neutral: it records
			// success flags only, so renaming an external tool (unchanged
			// schema and results) does not change the gate.
			//
			// Applied before the outcome warning so the per-tool warning still
			// leads the response (existing contract).
			if note := outboundProvenanceNote(turn.ToolCalls, true, asserted); note != "" {
				if turn.Output == "" {
					turn.Output = note
				} else {
					turn.Output = note + "\n\n" + turn.Output
				}
			}
			// Issue #578: the outcome warning leads ONLY when the model authored
			// no answer text this turn. When the model already answered, the
			// detailed outcomes stay in internalNotes, the audit log, and the
			// tool-role messages fed back to the model — the model reports real
			// failures naturally instead of the reply being prefixed with canned
			// mutation/skip banners. Fail-closed safety is preserved for the
			// empty-answer case: the warning still leads.
			//
			// One narrow exception (PR #579 review disposition): a mutating
			// call that executed with an uncertain outcome — a transport or
			// timeout error whose effect may have taken hold — stays disclosed
			// even on an answered turn, because it is the only outcome class
			// where an undisclosed side effect is possible. Definitive
			// successes and failures, recovered skips, and read-only calls
			// stay banner-free.
			if warning != "" && (!modelAnswered || uncertainMutationReported(turn.ToolCalls, readOnlyIdx)) {
				if turn.Output == "" {
					turn.Output = warning
				} else {
					turn.Output = warning + "\n\n" + turn.Output
				}
			}
		}

		return nil
	}
}

// Natural plain-English fallbacks shown to the user when the turn ends
// without a model-authored answer. Detailed state-machine diagnostics go to
// the logs instead (see classifyOutcomeNotes and tool_loop_breaker.go).
const (
	userBreakNote = "I ran into repeated errors and couldn't finish that."
	userCapNote   = "I wasn't able to finish that this time."
)

// synthesisDirective is the concise system directive appended to the single
// tool-less final LLM call issued when the tool loop exits on the
// iteration cap or the loop breaker with no model-authored answer (issue
// #575). It confines the summary to verified tool results so the synthesis
// can never invent unverified claims.
const synthesisDirective = "The tool budget for this turn is exhausted; no further tool calls will run. " +
	"Using only the tool results already in this conversation, write the final answer: summarize strictly " +
	"what succeeded (including any files or artifacts created) and what remains to be done if the user " +
	"wants you to continue. Never claim anything not backed by a tool result above."

// synthesizeTurnSummary issues the single final tool-less LLM call asking the
// model to summarize verified progress from the tool results already in msgs.
// It reports ok=false when the call errors, returns no message, or comes back
// with empty text, so the caller falls back to the canned cap/break note. The
// trailing assistant message carrying the unexecuted tool calls (legacy append
// path) is dropped: those call IDs have no tool responses, and a tool-less
// request must not dangle them. Per-call deadlines are owned by the Chatter
// implementation (the production client applies its configured WithTimeout to
// every call, and the inherited ctx cancels on shutdown).
func synthesizeTurnSummary(ctx context.Context, client llm.Chatter, msgs []llm.Message, temp float64, maxTokens int) (string, bool) {
	synthMsgs := make([]llm.Message, len(msgs), len(msgs)+1)
	copy(synthMsgs, msgs)
	if n := len(synthMsgs); n > 0 && synthMsgs[n-1].Role == "assistant" && len(synthMsgs[n-1].ToolCalls) > 0 {
		synthMsgs = synthMsgs[:n-1]
	}
	synthMsgs = append(synthMsgs, llm.Message{Role: "system", Content: synthesisDirective})
	msg, err := client.ChatWithTools(ctx, synthMsgs, temp, maxTokens, nil)
	if err != nil {
		log.Printf("[agentcore] tool-loop synthesis call failed: %v", err)
		return "", false
	}
	if msg == nil {
		log.Printf("[agentcore] tool-loop synthesis returned no message")
		return "", false
	}
	text := strings.TrimSpace(msg.Content)
	if text == "" {
		return "", false
	}
	return text, true
}

type toolFlagEntry struct {
	name       string
	readOnly   bool
	repeatable bool
}

type toolFlagIndexCache struct {
	metadata   []toolFlagEntry
	readOnly   map[string]bool
	repeatable map[string]bool
}

// get reuses the indices only while each ordered name and flag matches.
func (c *toolFlagIndexCache) get(tools []Tool) (map[string]bool, map[string]bool) {
	if c.readOnly != nil && c.repeatable != nil && len(c.metadata) == len(tools) {
		same := true
		for i, tool := range tools {
			if c.metadata[i].name != tool.Name || c.metadata[i].readOnly != tool.ReadOnly || c.metadata[i].repeatable != tool.Repeatable {
				same = false
				break
			}
		}
		if same {
			return c.readOnly, c.repeatable
		}
	}
	c.metadata = make([]toolFlagEntry, len(tools))
	for i, tool := range tools {
		c.metadata[i] = toolFlagEntry{name: tool.Name, readOnly: tool.ReadOnly, repeatable: tool.Repeatable}
	}
	c.readOnly = buildReadOnlyIndex(tools)
	c.repeatable = buildRepeatableIndex(tools)
	return c.readOnly, c.repeatable
}

// buildToolFlagIndex gives exact names priority and only adds unambiguous bare aliases.
// Duplicate exact names carry the flag only when every declaration says so.
func buildToolFlagIndex(tools []Tool, flag func(Tool) bool) map[string]bool {
	exact := make(map[string]bool, len(tools))
	for _, tool := range tools {
		if prior, ok := exact[tool.Name]; ok {
			exact[tool.Name] = prior && flag(tool)
		} else {
			exact[tool.Name] = flag(tool)
		}
	}
	aliases := make(map[string][]string, len(exact))
	for name := range exact {
		bare := bareToolName(name)
		if bare != name && !strings.HasPrefix(bare, "builtin__") && !strings.HasPrefix(bare, "mcp__") {
			aliases[bare] = append(aliases[bare], name)
		}
	}
	for bare, owners := range aliases {
		if _, exists := exact[bare]; !exists && len(owners) == 1 {
			exact[bare] = exact[owners[0]]
		}
	}
	return exact
}

// buildReadOnlyIndex indexes the read-only declarations of tools.
func buildReadOnlyIndex(tools []Tool) map[string]bool {
	return buildToolFlagIndex(tools, func(t Tool) bool { return t.ReadOnly })
}

// buildRepeatableIndex indexes the repeatable-mutation declarations of tools.
func buildRepeatableIndex(tools []Tool) map[string]bool {
	return buildToolFlagIndex(tools, func(t Tool) bool { return t.Repeatable })
}

// turnReadOnlyLookup defaults unknown and ambiguous identities to mutating.
func turnReadOnlyLookup(set map[string]bool, name string) bool {
	return set[name]
}

// classifyOutcomeNotes splits a turn's tool outcomes into two renderings:
//
//   - userNote: the plain-English disclosure prepended to the chat reply.
//     It only covers outcomes the user must know about — mutating-tool
//     failures or uncertain outcomes (which may have partially taken
//     effect), denials, and pending approvals. Read-only and skipped
//     dispositions are internal diagnostics, never user-facing jargon.
//   - internalNote: the detailed state-machine prose (read-only effects,
//     skips) that is logged and audited, and fed back to the model through
//     the loop's tool-role messages — but never shown to the end user.
//
// Neither rendering claims that a failed or uncertain call had no effects,
// and neither treats an unexecuted policy or duplicate disposition as
// execution. ReadOnly identifies a declaration, not proof of effects.
// Tools absent from the registry remain potentially mutating.
func classifyOutcomeNotes(calls []ToolResult, readOnly map[string]bool) (userNote, internalNote string) {
	isReadOnly := func(name string) bool {
		return turnReadOnlyLookup(readOnly, name)
	}

	var success bool
	var mutationFailures, readOnlyFailures []string
	var mutationUnknowns, readOnlyUnknowns []string
	var denied, pending, skipped bool
	var userSkipped bool
	for i, call := range calls {
		switch call.Disposition {
		case DispositionAttempted:
			switch call.Outcome {
			case OutcomeSuccess:
				success = true
			case OutcomeFailure:
				if isReadOnly(call.ToolName) {
					readOnlyFailures = append(readOnlyFailures, call.ToolName)
				} else {
					mutationFailures = append(mutationFailures, call.ToolName)
				}
			default:
				if isReadOnly(call.ToolName) {
					readOnlyUnknowns = append(readOnlyUnknowns, call.ToolName)
				} else {
					mutationUnknowns = append(mutationUnknowns, call.ToolName)
				}
			}
		case DispositionDenied:
			denied = true
		case DispositionPending:
			pending = true
		case DispositionSkipped:
			skipped = true
			// A same-turn idempotency skip (ErrMutationAlreadyRun) is not a
			// user-facing "couldn't be run" outcome: the mutation already ran
			// successfully this turn (issue #578). The internal note still
			// records that a skip occurred.
			if !recoveredByLaterSuccess(calls, i) && !errors.Is(call.Error, ErrMutationAlreadyRun) {
				userSkipped = true
			}
		}
	}

	// userSkipped is set only when the skip was NOT recovered by a later
	// successful call to the same tool (issue #550), so the user-facing
	// "couldn't be run" disclosure never fires for a recovered skip; the
	// internal audit note still records that a skip occurred.

	// Mutation notes come first — they are the safety-relevant ones: a
	// mutating action may have partially succeeded, so the user is warned
	// in plain English. Every applicable category is emitted, not just the
	// first, so no category is silently dropped.
	var userNotes, internalNotes []string
	if len(mutationFailures) > 0 && success {
		userNotes = append(userNotes, fmt.Sprintf("Some tool calls succeeded, but %s reported a failure; some changes may have occurred. Verify before trying again.", formatToolNames(mutationFailures)))
	} else if len(mutationFailures) > 0 {
		userNotes = append(userNotes, fmt.Sprintf("%s reported a failure; some changes may still have occurred. Verify before trying again.", formatToolNames(mutationFailures)))
	}
	if success && (len(mutationUnknowns) > 0 || len(readOnlyUnknowns) > 0) && len(mutationFailures) == 0 && len(readOnlyFailures) == 0 {
		userNotes = append(userNotes, "Some tool calls succeeded.")
	}
	if len(mutationUnknowns) > 0 {
		userNotes = append(userNotes, fmt.Sprintf("%s outcome is uncertain; some changes may have occurred. Verify before trying again.", formatToolNames(mutationUnknowns)))
	}
	if denied {
		userNotes = append(userNotes, "A tool call was denied and was not run.")
	}
	if pending {
		userNotes = append(userNotes, "A tool call is pending approval and was not run.")
	}
	if userSkipped {
		// The user must still learn the request was not fulfilled; only the
		// state-machine prose stays internal. A skip recovered by a later
		// successful call to the same tool this turn (issue #550) is not
		// reported — the action did run.
		userNotes = append(userNotes, "Some requested actions couldn't be run.")
	}

	if len(readOnlyFailures) > 0 && success {
		internalNotes = append(internalNotes, fmt.Sprintf("Some tool calls succeeded. %s (marked read-only) reported a failure; its effects are not verified.", formatToolNames(readOnlyFailures)))
	} else if len(readOnlyFailures) > 0 {
		internalNotes = append(internalNotes, fmt.Sprintf("%s (marked read-only) reported a failure; its effects are not verified.", formatToolNames(readOnlyFailures)))
	}
	if len(readOnlyUnknowns) > 0 {
		internalNotes = append(internalNotes, fmt.Sprintf("%s (marked read-only) outcome is uncertain; its effects are not verified.", formatToolNames(readOnlyUnknowns)))
	}
	if skipped {
		internalNotes = append(internalNotes, "A tool call was skipped and was not run.")
	}
	return strings.Join(userNotes, " "), strings.Join(internalNotes, " ")
}

// uncertainMutationReported reports whether any mutating tool call in the
// turn executed with an uncertain outcome — a transport or timeout error
// whose effect may have taken hold. Only attempted calls count: denied,
// pending, skipped, and undispatched calls never executed, so they cannot
// carry an undisclosed side effect (OutcomeUnknown is the zero value and
// must not be read alone), and read-only calls have no effect to disclose.
// This is the one outcome class that stays user-facing even when the model
// already answered (PR #579 review disposition on issue #578).
func uncertainMutationReported(calls []ToolResult, readOnly map[string]bool) bool {
	for _, call := range calls {
		if call.Disposition == DispositionAttempted && call.Outcome == OutcomeUnknown &&
			!turnReadOnlyLookup(readOnly, call.ToolName) {
			return true
		}
	}
	return false
}

// recoveredByLaterSuccess reports whether the skipped call at index i was
// superseded later in the same turn by a successful call to the same tool
// (issue #550). Only an ErrUnknownTool skip can be recovered this way —
// that is the deferred-tool dead-end the model escapes by activating the
// group and retrying. Names are compared through bareToolName so a bare
// and a namespaced spelling of the same tool still match.
func recoveredByLaterSuccess(calls []ToolResult, i int) bool {
	call := calls[i]
	if !errors.Is(call.Error, ErrUnknownTool) {
		return false
	}
	name := bareToolName(call.ToolName)
	for _, later := range calls[i+1:] {
		if later.Disposition == DispositionAttempted && later.Outcome == OutcomeSuccess &&
			bareToolName(later.ToolName) == name {
			return true
		}
	}
	return false
}

// outcomeWarning renders the user-facing plain-English disclosure for a
// turn's tool outcomes (see classifyOutcomeNotes).
func outcomeWarning(calls []ToolResult, registry []Tool) string {
	user, _ := classifyOutcomeNotes(calls, buildReadOnlyIndex(registry))
	return user
}

// outcomeInternalNotes renders the detailed diagnostic prose for a turn's
// tool outcomes. It is logged and audited, never shown to the end user.
func outcomeInternalNotes(calls []ToolResult, readOnly map[string]bool) string {
	_, internal := classifyOutcomeNotes(calls, readOnly)
	return internal
}

// formatToolNames renders a list of tool names as a quoted, human-readable
// phrase. Empty or duplicate names are filtered; when no names remain it
// falls back to the generic "a tool" so existing callers without tool
// names are unaffected.
func formatToolNames(names []string) string {
	seen := make(map[string]bool)
	var unique []string
	for _, n := range names {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		unique = append(unique, n)
	}
	if len(unique) == 0 {
		return "a tool"
	}
	quoted := make([]string, len(unique))
	for i, n := range unique {
		quoted[i] = fmt.Sprintf("%q", n)
	}
	switch len(quoted) {
	case 1:
		return quoted[0]
	case 2:
		return quoted[0] + " and " + quoted[1]
	default:
		return strings.Join(quoted[:len(quoted)-1], ", ") + ", and " + quoted[len(quoted)-1]
	}
}

// injectToolError appends a tool-error message to llmMsgs and records a
// failed ToolResult on the turn. Extracts the repeated error-injection
// pattern used across the policy gate and tool-dispatch paths.
func injectToolError(llmMsgs *[]llm.Message, turn *Turn, tc llm.ToolCall, err error, reason string, start time.Time) {
	disposition := DispositionDenied
	if errors.Is(err, ErrToolAlreadyFailed) || errors.Is(err, ErrMutationAlreadyRun) {
		disposition = DispositionSkipped
	}
	*llmMsgs = append(*llmMsgs, llm.Message{
		Role:       "tool",
		Content:    fmt.Sprintf("Error: %s", reason),
		ToolCallID: tc.ID,
	})
	turn.ToolCalls = append(turn.ToolCalls, ToolResult{
		ToolName:    tc.Function.Name,
		Args:        tc.Function.Arguments,
		Error:       err,
		Disposition: disposition,
		Duration:    time.Since(start),
	})
}

// ErrToolAlreadyFailed is set on a ToolResult when the tool loop detects
// that an identical (tool name + arguments) call already failed earlier in
// this turn. The call is short-circuited -- not re-executed -- to break the
// repeated apology-retry loop where the model re-emits a call that already
// failed. It complements the policy gates ErrToolBlocked /
// ErrApprovalRequested / ErrApprovalPending, which gate execution via the
// OPA tool_policy engine.
var ErrToolAlreadyFailed = fmt.Errorf("tool call already failed this turn")

// ErrUnknownTool identifies a call that could not be dispatched to a registered tool.
var ErrUnknownTool = errors.New("unknown tool")

// ErrMutationAlreadyRun is set on a ToolResult when the same-turn mutation
// idempotency guard short-circuits a mutating call whose exact (tool, args)
// already succeeded earlier in this turn. The call is not re-executed: a
// second dispatch would risk performing the mutation twice.
var ErrMutationAlreadyRun = errors.New("mutation already succeeded this turn")

// priorSuccessfulMutation reports whether an identical mutating call already
// succeeded earlier in this turn: same tool name, deep-equal arguments, and a
// recorded successful attempt. Read-only tools are exempt — repeating a read
// is legitimate — and the caller additionally exempts tools declared
// Repeatable, whose identical repeats are the intended semantics. Map
// comparison is order independent, matching priorUnsuccessfulCall. Successful
// calls from earlier turns are not part of turn.ToolCalls, so a later turn's
// explicit retry is never blocked.
func priorSuccessfulMutation(results []ToolResult, readOnly map[string]bool, name string, args map[string]any) bool {
	if readOnly[name] {
		return false
	}
	for _, r := range results {
		if r.Disposition == DispositionAttempted && r.Outcome == OutcomeSuccess &&
			r.ToolName == name && reflect.DeepEqual(r.Args, args) {
			return true
		}
	}
	return false
}

// recordMutationReceipt persists a receipt for an attempted mutation tool
// call. It is a no-op for non-attempted dispositions, read-only tools, or
// when the store/conv are unavailable. A replay (ErrExists) is silently
// ignored — the original receipt is authoritative.
func recordMutationReceipt(ctx context.Context, store receipt.Store, turn *Turn, readOnly map[string]bool, tr *ToolResult) {
	if store == nil || turn.ConvID == "" || turn.User == nil {
		return
	}
	if tr.Disposition != DispositionAttempted {
		return
	}
	if readOnly[tr.ToolName] {
		return
	}
	var outcome receipt.Outcome
	switch tr.Outcome {
	case OutcomeSuccess:
		outcome = receipt.OutcomeConfirmed
	case OutcomeFailure:
		outcome = receipt.OutcomeFailed
	default:
		outcome = receipt.OutcomeUnknown
	}
	r := &receipt.Receipt{
		ID:             receipt.Fingerprint(turn.User.Name, turn.ConvID, tr.ToolName, tr.Args),
		UserName:       turn.User.Name,
		ConversationID: turn.ConvID,
		ToolName:       tr.ToolName,
		Outcome:        outcome,
		CreatedAt:      time.Now().UTC(),
	}
	if err := store.RecordReceipt(ctx, r); err != nil && !errors.Is(err, receipt.ErrExists) {
		log.Printf("[agentcore] receipt record error for %s: %v", tr.ToolName, err)
	}
}

// priorUnsuccessfulCall finds a matching prior error or attempted non-success.
// Map comparison is order independent; successful attempts may run again.
// The index calls this scan when the query cannot be encoded as an index key,
// including non-JSON values and values exceeding the encoding budget.
func priorUnsuccessfulCall(name string, args map[string]any, results []ToolResult) (ToolResult, bool) {
	for _, r := range results {
		// Skips with errors (such as unavailable tools) are deduplicated.
		// Intentional page-change skips have no error and may be retried.
		if r.Error == nil && !(r.Disposition == DispositionAttempted && r.Outcome != OutcomeSuccess) {
			continue
		}
		if r.ToolName == name && reflect.DeepEqual(r.Args, args) {
			return r, true
		}
	}
	return ToolResult{}, false
}

// approvalDescription builds a human-readable summary of the tool call
// that a parent sees when reviewing a pending approval. It is derived from
// the actual tool name and arguments - never hardcoded - so the parent
// knows exactly what they are approving.
func approvalDescription(toolName string, args map[string]any) string {
	var b strings.Builder
	b.WriteString(toolName)
	b.WriteString(" - ")
	if path, ok := args["path"].(string); ok && path != "" {
		b.WriteString("path ")
		b.WriteString(path)
	} else {
		b.WriteString("no path specified")
	}
	return b.String()
}

// isMutatingBrowserAction reports whether name is a browser action that can
// change the current page (navigate, click, fill, select, press_key). These
// are the actions checked for URL changes by the AbortQueueOnPageChange guard.
func isMutatingBrowserAction(name string) bool {
	switch name {
	case "builtin__browser_navigate",
		"builtin__browser_click",
		"builtin__browser_fill",
		"builtin__browser_select",
		"builtin__browser_press_key":
		return true
	}
	return false
}

// extractFirstURL parses the URL from a tool result that starts with
// "URL: <url>\n". Returns "" when the text does not start with that prefix.
// This mirrors the snapshotReply format used by the browser handlers.
func extractFirstURL(text string) string {
	const prefix = "URL: "
	if !strings.HasPrefix(text, prefix) {
		return ""
	}
	rest := text[len(prefix):]
	if idx := strings.IndexByte(rest, '\n'); idx >= 0 {
		return rest[:idx]
	}
	return rest
}

// rebuildResultLine formats one ToolResult into the bracketed history string
// used by the RebuildHistory path. Format:
//
//	[toolname args=<json,120char> ok bytes=N]
//	[toolname args=<json,120char> err=message]
//
// The whole line is truncated to 240 characters.
func rebuildResultLine(tr ToolResult) string {
	argsJSON := "{}"
	if len(tr.Args) > 0 {
		if b, err := json.Marshal(tr.Args); err == nil {
			argsJSON = string(b)
		}
	}
	const argsMax = 120
	if len(argsJSON) > argsMax {
		argsJSON = argsJSON[:argsMax]
	}

	var line string
	if tr.Error != nil || tr.Disposition == DispositionSkipped {
		// Diagnostic causes and input arguments can contain secrets. Rebuilt
		// history uses structural state and allowlisted search classifications;
		// fixed transport-cause labels remain in the immediate tool message.
		state := "tool reported an error"
		switch tr.Disposition {
		case DispositionDenied:
			state = "denied; not run"
		case DispositionPending:
			state = "approval pending; not run"
		case DispositionSkipped:
			state = "skipped; not run"
			if errors.Is(tr.Error, ErrUnknownTool) {
				state = "tool unavailable; not run"
			}
		case DispositionAttempted:
			if tr.Outcome == OutcomeUnknown {
				state = "outcome uncertain; effects may have occurred"
			} else if tr.ToolName == "builtin__web_search" && IsSafeWebSearchMarker(tr.Output) {
				state = tr.Output
			}
		}
		label := "err"
		if tr.Disposition == DispositionSkipped {
			label = "skip"
		}
		line = fmt.Sprintf("[%s args=[redacted] %s=%s]", tr.ToolName, label, state)
	} else {
		line = fmt.Sprintf("[%s args=%s ok bytes=%d]", tr.ToolName, argsJSON, len(tr.Output))
	}
	// Collapse CR/LF/tab so an embedded tool name or result cannot break the
	// one-line-per-result contract of the rebuilt history block.
	line = strings.NewReplacer("\r", " ", "\n", " ", "\t", " ").Replace(line)
	const lineMax = 240
	if len(line) > lineMax {
		line = line[:lineMax]
	}
	return line
}

// shouldPrependFailureNote reports whether the false-completion correction
// note should be prepended to the model's output.
//
// The decision is purely structural — it never inspects the output text —
// so it is language-agnostic by construction: a false completion is
// detected when the model produced a final answer (modelStopped) but
// every tool call in the turn failed. Because the check has no language
// to match, a success claim in any language (English, Spanish, Japanese,
// Arabic, etc.) is caught exactly when the tools actually failed, and
// genuine completions (where at least one tool succeeded) are never
// flagged.
//
// The caller owns the note wording and the prepend/append decision; this
// function only answers whether this turn is a false completion.
func shouldPrependFailureNote(toolCalls []ToolResult, modelStopped bool) bool {
	if !modelStopped || len(toolCalls) == 0 {
		return false
	}
	for _, tr := range toolCalls {
		if tr.Error == nil {
			return false
		}
	}
	return true
}

// outboundProvenanceNote derives the outbound provenance disclosure for a
// finished turn from its recorded tool interactions. It delegates to
// receipt.ClaimLedger, which records each success together with the evidence
// that call actually returned — never tool semantics or names — so the gate
// is identical in every language and is unaffected by an external tool being
// renamed with unchanged schema and results. Mutation-style builtins confirm
// completed side effects with an explicit result string, so a genuinely
// completed action clears the gate through that evidence; empty evidence
// means the call returned nothing at all, and the conservative disclosure is
// deliberate. It returns the disclosure only when the model stopped
// (modelStopped) with a result-bearing answer (asserted) that no evidenced
// tool_ok this turn backs; otherwise it returns the empty string.
func outboundProvenanceNote(toolCalls []ToolResult, modelStopped, asserted bool) string {
	led := receipt.NewClaimLedger()
	for _, tr := range toolCalls {
		// Grounding is bound to the evidence each call actually returned:
		// a tool_ok whose evidence is empty supplies no evidence and cannot
		// clear the gate. Output carries what the model received — including
		// honest notices — and never grounds on its own.
		led.Record(tr.Disposition == DispositionAttempted && tr.Outcome == OutcomeSuccess, tr.Evidence)
	}
	return led.Note(modelStopped, asserted)
}
