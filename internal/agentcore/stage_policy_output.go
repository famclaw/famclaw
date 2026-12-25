package agentcore

import (
	"context"
	"log"
	"strings"

	"github.com/famclaw/famclaw/internal/policy"
)

const outputGateBlockedMessage = "I'm unable to send this response right now. Please try again."

// OutputBlockedMetaKey is the turn-metadata key set when the output gate
// replaces the draft with the safe fallback message. Readers (auto-delivery,
// token drain in internal/agent) must treat a blocked turn as "nothing
// ships". Exported so the writer and every reader share one constant
// instead of duplicated string literals.
const OutputBlockedMetaKey = "output_blocked"

// OutputRedactedMetaKey is the turn-metadata key set when the output gate
// allowed the turn but replaced policy-flagged strings with "[redacted]".
// Auto-delivery reads it and ships nothing: redaction only ever saw the
// reply text, so file bytes the gate never inspected must not be
// auto-attached on a redacted turn (an explicit send_file remains a model
// choice). Scoped per attempt like OutputBlockedMetaKey — a clean allow on
// a retry clears a stale flag.
const OutputRedactedMetaKey = "output_redacted"

// NewStagePolicyOutput returns a stage that evaluates LLM output against the
// OPA output policy. Fail-closed: on evaluation error or denial the turn
// output is replaced with a user-friendly safe message and the underlying
// reason is logged to stderr for operator audit. No error is returned so the
// pipeline does not abort on a policy eval hiccup.
func NewStagePolicyOutput(eval *policy.Evaluator) Stage {
	return func(ctx context.Context, turn *Turn) error {
		if eval == nil {
			log.Printf("[stage_policy_output] nil evaluator — fail-closed")
			turn.Output = outputGateBlockedMessage
			return nil
		}
		userRole := turn.User.Role
		ageGroup := turn.User.AgeGroup
		gateway := "" // Turn does not carry a gateway field

		dec, err := eval.EvaluateOutput(ctx, policy.OutputInput{
			User:          policy.UserInput{Role: userRole, AgeGroup: ageGroup},
			Gateway:       gateway,
			DraftResponse: turn.Output,
		})
		if err != nil {
			// Fail-closed: block on policy evaluation error
			log.Printf("[stage_policy_output] EvaluateOutput error (fail-closed): %v", err)
			turn.Output = outputGateBlockedMessage
			return nil
		}
		if !dec.Allow {
			// dec.Reason is an internal audit string ("hard-blocked content
			// detected", "role not recognized", etc.). Don't leak it to the
			// user — keep it in logs and emit a friendly fallback.
			log.Printf("[stage_policy_output] output blocked: %s", dec.Reason)
			turn.Output = outputGateBlockedMessage
			turn.SetMeta(OutputBlockedMetaKey, true)
			return nil
		}
		// Bounded retries / reconsideration reuse this Turn: clear any block
		// flag from an earlier attempt so a retry that now passes the gate is
		// not still treated as blocked by auto-delivery and the token drain.
		turn.DeleteMeta(OutputBlockedMetaKey)
		if len(dec.Redact) > 0 {
			out := turn.Output
			for _, s := range dec.Redact {
				if s == "" {
					continue
				}
				out = strings.ReplaceAll(out, s, "[redacted]")
			}
			turn.Output = out
			turn.SetMeta(OutputRedactedMetaKey, true)
		} else {
			turn.DeleteMeta(OutputRedactedMetaKey)
		}
		return nil
	}
}
