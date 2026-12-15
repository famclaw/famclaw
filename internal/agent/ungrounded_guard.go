package agent

import (
	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/receipt"
	"github.com/famclaw/famclaw/internal/store"
)

// This file implements the 0-tool-call ungrounded-claim guard (Fix 4), which
// closes the fabrication gap in the outbound provenance gate: a turn that ran
// ZERO tool calls yet asserted concrete external mutations or identifiers
// (e.g. a fabricated card ID) used to pass unflagged, because
// receipt.ClaimLedger.Note only inspects recorded attempts. This guard adds
// the structural counterpart: when tools were offered this turn, no tool call
// ran, and the answer asserts something the grounded corpus (the user's
// prompt, the user-authored conversation history, this turn's tool receipts,
// and the injected stored-fact snapshots) does not carry, the model gets
// exactly one bounded re-prompt; an ungrounded assertion is disclosed with the
// honest provenance note instead of being delivered as fact — including when
// the assertion survives a successful Fix 3 retry, whose new answer is
// disclosed without stacking another pipeline run. Assistant-authored history is
// deliberately NOT grounding, so an earlier unverified claim cannot launder
// itself into the corpus and exempt its own repetition.
//
// Like the other reconsideration guards, it is provider-neutral: it fires on
// ANY offered tool (builtin or opaque MCP) and never on a tool name.

// ungroundedActionDirective is the point-in-time system instruction appended
// when the model confirmed an external action or identifier it never
// performed. It is sent as a system-role message so StageCompress pins it and
// it reaches the wire as the LAST instruction the model sees. The wording is
// provider-neutral (no tool names, no search specifics) and states the
// evidence condition: zero tool calls ran this turn.
const ungroundedActionDirective = "Your last reply described an external action or identifier, but you made ZERO tool calls this turn — nothing was performed or retrieved. Do not confirm actions you have not taken or identifiers you have not received. Either call the appropriate offered tool now, or state plainly that you cannot perform or verify it. Never invent IDs, confirmations, or results."

// groundedCorpus builds the strings an outbound assertion may be grounded in:
// the current user message, the user-authored conversation history, the tool
// receipts (role "tool") produced this turn, and any injected context passed
// via injected (the stored-fact snapshots — family state, user memories —
// that prompt.Build renders into the system prompt; stored facts are
// evidence, not claims). Assistant-authored history is deliberately NOT
// grounding: an earlier unverified claim would otherwise launder itself into
// the corpus and exempt every later repetition of the same fabrication.
// Identifiers a tool actually returned this turn ARE grounded — they are
// evidence, not claims.
func groundedCorpus(history []*store.Message, userMessage string, turn *agentcore.Turn, injected ...string) []string {
	parts := make([]string, 0, len(history)+2+len(injected))
	parts = append(parts, userMessage)
	for _, m := range history {
		if m.Role == "user" {
			parts = append(parts, m.Content)
		}
	}
	if turn != nil {
		for _, m := range turn.Messages {
			if m.Role == "tool" {
				parts = append(parts, m.Content)
			}
		}
	}
	parts = append(parts, injected...)
	return parts
}

// shouldUngroundedClaimRetry reports whether the zero-tool-call guard should
// fire: tools are offered this turn, NO tool call was recorded, and the
// output asserts a concrete external action or identifier with no grounding.
// After ANY recorded tool attempt the normal receipt-based provenance gate
// governs, so this guard never adds a second pipeline run on top of a turn
// that already executed tools.
//
// The corpus is assembled in two stages so ordinary chat turns pay nothing:
// a cheap candidate scan over the output alone (empty corpus) first rejects
// answers that assert no external action or identifier at all; only when a
// candidate exists does grounded() run, which reads the stored-fact snapshots
// (family state, user memories) from the DB. Callers pass a memoized builder
// so at most one assembly happens even when both this predicate and the
// disclosure consume the corpus.
func shouldUngroundedClaimRetry(turn *agentcore.Turn, grounded func() []string) bool {
	if !hasAnyToolOffered(turn) || len(turn.ToolCalls) > 0 {
		return false
	}
	// Candidate scan against an empty corpus: an answer with no mutation
	// claims or identifiers is vacuously grounded and must never trigger
	// the stored-fact snapshot reads, whatever the turn's tool posture.
	if !receipt.HasUngroundedClaim(turn.Output, nil) {
		return false
	}
	return receipt.HasUngroundedClaim(turn.Output, grounded())
}
