package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/filesend"
	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/store"
	"github.com/famclaw/famclaw/internal/subagent"
)

// researchStatusToolName is the namespaced builtin name for the status tool.
const researchStatusToolName = "builtin__research_status"

// ResearchStatusTool returns the agentcore.Tool definition for the
// research_status tool. It is always-on (Roles nil = all roles) so that any
// user can inspect tasks they spawned; the handler scopes results to the
// requesting user only. Parents get allow-all via policy regardless.
func ResearchStatusTool() agentcore.Tool {
	return agentcore.Tool{
		Name:     researchStatusToolName,
		ReadOnly: true, // read-only tool: failures must not warn about state changes
		Description: "Check the status of a previously-spawned research task. If agent_id is " +
			"omitted, lists your recent research tasks (running, completed, failed, " +
			"timed_out, interrupted) with their results — even when the result could not " +
			"be delivered to your chat.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent_id": map[string]any{
					"type":        "string",
					"description": "The research task id (e.g. agent-1) to look up. Omit to list recent tasks.",
				},
			},
		},
		Source: "builtin",
	}
}

// handleResearchStatus is the handler for the research_status tool.
func (a *Agent) handleResearchStatus(ctx context.Context, args map[string]any) (string, error) {
	if a.db == nil {
		return "No database available to look up research status.", nil
	}

	agentID, _ := args["agent_id"].(string)
	var rows []*store.ResearchStatus
	if agentID != "" {
		s, err := a.db.GetResearchStatus(ctx, a.user.Name, agentID)
		if err != nil {
			return "", fmt.Errorf("research_status: %w", err)
		}
		if s == nil {
			return fmt.Sprintf("No research task %q found for you. Use `spawn_agent` to start one.", agentID), nil
		}
		rows = []*store.ResearchStatus{s}
	} else {
		more, err := a.db.ListResearchStatusByUser(ctx, a.user.Name, 20)
		if err != nil {
			return "", fmt.Errorf("research_status: %w", err)
		}
		rows = more
	}

	if len(rows) == 0 {
		return "You have no research tasks on record. Use `spawn_agent` to start one.", nil
	}

	var b strings.Builder
	for i, r := range rows {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(formatResearchStatus(r))
	}
	return b.String(), nil
}

// formatResearchStatus renders a single research status record for display.
func formatResearchStatus(r *store.ResearchStatus) string {
	mark := "delivered ✅"
	if !r.Delivered {
		mark = "NOT delivered ❌"
		if r.DeliveryErr != "" {
			mark += " — " + r.DeliveryErr
		}
	}
	dur := ""
	if r.EndedAt != nil {
		dur = fmt.Sprintf(" (%s)", r.EndedAt.Sub(r.StartedAt).Round(time.Second).String())
	}
	return fmt.Sprintf("%s · %s%s · %s\n%s", r.AgentID, r.Status, dur, mark, r.Deliverable)
}

// chatIDOf computes the gateway chat id to send to from a message context.
func chatIDOf(m gateway.MsgContext) string {
	if m.IsGroup && m.GroupID != "" {
		return m.GroupID
	}
	return m.ExternalID
}

// buildResearchDeliverable formats the terminal message a research task
// produces for the originating conversation, based on its outcome. The
// message is user-facing: it never exposes the internal agent-N task label
// (issue #557) — users reference tasks through the research_status tool,
// which lists them by id on request.
func buildResearchDeliverable(state store.ResearchStatusState, resultText string, timeoutSec int) string {
	switch state {
	case store.ResearchStatusTimedOut:
		return fmt.Sprintf("The research task I started timed out after %d seconds. I saved what it found — you can check its status with the research_status tool.", timeoutSec)
	case store.ResearchStatusFailed:
		return fmt.Sprintf("❌ Research task failed: %s", resultText)
	case store.ResearchStatusInterrupted:
		return fmt.Sprintf("⚠️ %s", resultText)
	case store.ResearchStatusCompleted:
		return fmt.Sprintf("🔬 Research complete:\n%s", resultText)
	default:
		return fmt.Sprintf("📋 Research update: %s", resultText)
	}
}

// classifySubagentResult maps a completed subagent result + its context state
// to a research status state and the result text to persist/display. A
// deadline-exceeded error takes precedence over a generic error so timeouts
// are classified as timed_out rather than failed.
func classifySubagentResult(result subagent.Result, subCtx context.Context) (store.ResearchStatusState, string) {
	if result.Error == nil {
		return store.ResearchStatusCompleted, result.Output
	}
	if subCtx.Err() != nil && errors.Is(subCtx.Err(), context.DeadlineExceeded) {
		return store.ResearchStatusTimedOut, result.Error.Error()
	}
	return store.ResearchStatusFailed, result.Error.Error()
}

// resolveSubagentOutcome decides the terminal research status from whichever
// path the background goroutine reached: either the subagent posted a result
// on its channel, or the subagent's context was done first. Both paths are
// classified through classifySubagentResult so that a fast failure (e.g. a
// blocked-domain tool error) is reported as Failed, never re-labelled as a
// 300-second timeout.
//
// This is the single funnel for the select{} in handleSpawnAgent. The old
// inline ctx.Done() branch unconditionally returned ResearchStatusTimedOut
// regardless of whether subCtx.Err() was DeadlineExceeded (a real timeout)
// or Canceled (the server-lifetime context cancelled at shutdown), so a
// one-second failure became "timed out after 300 seconds".
//
// The subCtx passed here is derived from the server-lifetime context (not the
// inbound chat-turn ctx), so the Done-branch now covers two real cases:
//   - DeadlineExceeded (genuine 300s timeout) → classified as TimedOut.
//   - Canceled (graceful shutdown via gwCancel) → classified as Failed with
//     the actual reason, so the result is recorded truthfully instead of
//     vanishing when the process exits.
func resolveSubagentOutcome(resultCh <-chan subagent.Result, subCtx context.Context) (store.ResearchStatusState, string) {
	select {
	case result := <-resultCh:
		// Subagent completed (success, error, or deadline).
		return classifySubagentResult(result, subCtx)
	case <-subCtx.Done():
		// No result arrived before the context was done. This fires on a
		// genuine timeout (DeadlineExceeded) or on graceful shutdown
		// (Canceled — the server-lifetime context was cancelled). Both are
		// routed through the same classifier so a shutdown cancellation is
		// recorded as Failed with the actual reason, NOT re-rendered as a
		// fabricated 300-second timeout.
		return classifySubagentResult(subagent.Result{Error: subCtx.Err()}, subCtx)
	}
}

// finalizeResearch persists the terminal status of a research task, attempts
// to deliver the result to the originating conversation, records the delivery
// outcome, and surfaces the result into the conversation history so the user
// sees it on their next message even if the channel delivery failed.
//
// artifacts are absolute file paths the subagent produced during its run
// (captured from its file_write calls); each verified artifact is delivered
// to the originating conversation alongside the summary, and the successfully
// delivered references are checkpointed on the task record (issue #557).
func (a *Agent) finalizeResearch(ctx context.Context, agentID string, state store.ResearchStatusState, resultText string, timeoutSec int, prompt string, msgCtx gateway.MsgContext, artifacts []string) {
	deliverable := buildResearchDeliverable(state, resultText, timeoutSec)

	// Only completed tasks deliver artifacts: failed/timed-out tasks can
	// leave partial scratch files behind, and pushing those into the family
	// chat is noise rather than a handoff.
	if state != store.ResearchStatusCompleted {
		artifacts = nil
	}

	// Deliver any artifacts the subagent produced before the summary message,
	// so the user sees the files first and the summary last.
	deliveredArtifacts := a.deliverResearchArtifacts(agentID, msgCtx, artifacts)
	artifactRefs := marshalJSONOrNull(deliveredArtifacts)

	// Attempt delivery of the summary first so the terminal status can record
	// the outcome.
	delivered, sendErr := a.deliverResultToOrigin(agentID, deliverable, msgCtx)
	if sendErr != nil {
		// The failure is already logged inside deliverResultToOrigin; here we
		// only surface it to the status record and conversation history so it
		// is never silently swallowed.
		log.Printf("[agent][%s] research %s delivery failed: %v", a.user.Name, agentID, sendErr)
	}

	// Structured handoff payload: the machine-readable companion to the
	// user-facing deliverable, checkpointed on the task row so the parent
	// side (and any future resume path) has the full outcome without parsing
	// chat text.
	handoff := marshalJSONOrNull(map[string]any{
		"agent_id":  agentID,
		"status":    string(state),
		"summary":   deliverable,
		"artifacts": deliveredArtifacts,
	})

	now := a.now()
	status := store.ResearchStatus{
		AgentID:        agentID,
		UserName:       a.user.Name,
		Prompt:         prompt,
		Status:         state,
		Result:         resultText,
		Deliverable:    deliverable,
		Delivered:      delivered,
		DeliveryErr:    errString(sendErr),
		Gateway:        gatewayOrUnknown(msgCtx.Gateway),
		ChatID:         chatIDOf(msgCtx),
		HandoffPayload: handoff,
		ArtifactRefs:   artifactRefs,
		StartedAt:      now, // created_at/started_at are preserved from the running insert on conflict
		EndedAt:        &now,
	}
	if a.db != nil {
		if err := a.db.UpsertResearchStatus(&status); err != nil {
			log.Printf("[agent][%s] save research status %s: %v", a.user.Name, agentID, err)
		}
	}

	// Surface the outcome into the conversation history. We deliberately use
	// msgCtx.Gateway — the gateway the request ARRIVED on — not a.auditGateway
	// (the agent construction-time value). Per-message gateway recording must
	// capture the actual originating platform: a research task spawned from a
	// Discord message must be attributed to Discord even if the agent was
	// constructed with a different default gateway.
	if a.db != nil && a.convID != "" {
		if err := a.db.SaveMessage(a.convID, a.user.Name, "", "assistant", deliverable, "", "", gatewayOrUnknown(msgCtx.Gateway), msgCtx.GroupID); err != nil {
			log.Printf("[agent][%s] save research result to conversation %s: %v", a.user.Name, a.convID, err)
		}
	}
}

// persistResearchStart records the "running" status for a research task at the
// moment it is spawned, checkpointing the subagent configuration (preset and
// allowed tools) so a restart or later inspection can reconstruct what the
// task was asked to do. No-op when there is no DB.
func (a *Agent) persistResearchStart(agentID, prompt string, timeoutSec int, preset string, tools []string, msgCtx gateway.MsgContext) {
	if a.db == nil {
		return
	}
	now := a.now()
	status := store.ResearchStatus{
		AgentID:   agentID,
		UserName:  a.user.Name,
		Prompt:    prompt,
		Status:    store.ResearchStatusRunning,
		Preset:    preset,
		Tools:     marshalJSONOrNull(tools),
		StartedAt: now,
		CreatedAt: now,
		Gateway:   gatewayOrUnknown(msgCtx.Gateway),
		ChatID:    chatIDOf(msgCtx),
	}
	if err := a.db.UpsertResearchStatus(&status); err != nil {
		log.Printf("[agent][%s] save research running %s: %v", a.user.Name, agentID, err)
	}
}

// artifactTracker observes a subagent's builtin tool calls to collect the
// files it produces (file_write) and the files it already delivered itself
// (send_file), so finalizeResearch can hand verified artifacts to the
// originating conversation exactly once (issue #557).
type artifactTracker struct {
	a       *Agent
	mu      sync.Mutex
	written []string
	sent    map[string]bool
}

func newArtifactTracker(a *Agent) *artifactTracker {
	return &artifactTracker{a: a, sent: make(map[string]bool)}
}

// wrap returns a BuiltinHandler that delegates to inner and records
// file_write/send_file outcomes. Only successful calls are recorded; a path
// that escapes the sandbox is skipped (it was never written).
func (t *artifactTracker) wrap(inner func(ctx context.Context, name string, args map[string]any) (string, error)) func(ctx context.Context, name string, args map[string]any) (string, error) {
	return func(ctx context.Context, name string, args map[string]any) (string, error) {
		out, err := inner(ctx, name, args)
		if err != nil {
			return out, err
		}
		switch name {
		case "builtin__file_write", "file_write":
			path, _ := args["path"].(string)
			if path == "" {
				return out, nil
			}
			if abs, aerr := t.a.confinePath(path); aerr == nil {
				t.mu.Lock()
				t.written = append(t.written, abs)
				t.mu.Unlock()
			}
		case "builtin__send_file", "send_file":
			path, _ := args["path"].(string)
			if path == "" {
				return out, nil
			}
			if abs, aerr := t.a.confinePath(path); aerr == nil {
				t.mu.Lock()
				t.sent[abs] = true
				t.mu.Unlock()
			}
		}
		return out, nil
	}
}

// collected returns the written artifacts that were not already delivered by
// the subagent itself, de-duplicated, in write order.
func (t *artifactTracker) collected() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]string, 0, len(t.written))
	seen := make(map[string]bool, len(t.written))
	for _, p := range t.written {
		if t.sent[p] || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// deliverResearchArtifacts sends each artifact file the subagent produced to
// the originating conversation through the shared filesend delivery path
// (existence, regular-file, and size-cap checks included). Delivery failures
// are logged, never fatal — the summary message still goes out. Returns the
// absolute paths that were successfully delivered, for checkpointing.
// maxArtifactDeliveries bounds how many artifact files a single research task
// pushes into the originating conversation, so a subagent that writes one note
// per source cannot flood the family chat at finalize time. Each send gets
// its own bounded budget (the same deliverySendTimeout the summary send uses)
// instead of sharing the finalizer's single deadline, so several large files
// cannot exhaust each other's budget.
const maxArtifactDeliveries = 5

func (a *Agent) deliverResearchArtifacts(agentID string, msgCtx gateway.MsgContext, artifacts []string) []string {
	if len(artifacts) == 0 {
		return nil
	}
	fileSenders, auditDB := a.fileSendDeps()
	if len(fileSenders) == 0 {
		log.Printf("[agent][%s] research %s produced %d artifact(s) but no file sender is registered for gateway %q", a.user.Name, agentID, len(artifacts), msgCtx.Gateway)
		return nil
	}
	dest := gateway.OutboundDestination{ExternalID: msgCtx.ExternalID, GroupID: msgCtx.GroupID}
	delivered := make([]string, 0, min(len(artifacts), maxArtifactDeliveries))
	seen := make(map[string]bool, len(artifacts))
	for _, absPath := range artifacts {
		if len(delivered) >= maxArtifactDeliveries {
			log.Printf("[agent][%s] research %s capped artifact delivery at %d of %d file(s)", a.user.Name, agentID, maxArtifactDeliveries, len(artifacts))
			break
		}
		if absPath == "" || seen[absPath] {
			continue
		}
		seen[absPath] = true
		sendCtx, sendCancel := context.WithTimeout(context.Background(), deliverySendTimeout)
		_, err := filesend.DeliverResolved(sendCtx, auditDB, fileSenders, a.user.Name, a.gatewayForSave(), gatewayOrUnknown(msgCtx.Gateway), dest, absPath, absPath, "")
		sendCancel()
		if err != nil {
			log.Printf("[agent][%s] research %s artifact delivery failed for %q: %v", a.user.Name, agentID, absPath, err)
			continue
		}
		delivered = append(delivered, absPath)
	}
	return delivered
}

// marshalJSONOrNull serializes v to a JSON string, returning "" when v is
// unset or marshaling fails (the empty string is the column default meaning
// "not set"). A nil or empty []string counts as unset: json.Marshal would
// emit the literal "null", which is non-empty and would defeat the
// COALESCE(NULLIF(...)) preservation guard on later upserts. Never surfaces a
// marshal error to the caller: checkpointing is best-effort metadata, not a
// delivery path.
func marshalJSONOrNull(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.([]string); ok && len(s) == 0 {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// errString returns "" for a nil error, otherwise err.Error().
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
