package agent

import (
	"strings"
	"unicode/utf8"

	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/receipt"
	"github.com/famclaw/famclaw/internal/store"
)

// Cross-turn repeat guard (Slice A). The Dec-12 incident showed the model
// re-emitting a stale assistant answer verbatim across DIFFERENT user
// messages with zero tool attempts — identical output pairs anchoring
// themselves into the conversation history. This guard fires when the output
// about to be delivered duplicates an assistant message already in the
// conversation window AND no tool actually succeeded this turn: Chat
// re-prompts ONCE with a pinned directive; a second duplicate is replaced by
// an honest stuck message so the duplicate is never delivered or saved,
// breaking the anchoring chain.
//
// Provider-neutral by construction: detection is string-structural and the
// grounding exemption keys on recorded success receipts, never tool names —
// MCP tool renames are invariant.
//
// Accepted degradation: string-structural detection cannot tell a stale
// re-emission from a user-requested verbatim repetition ("repeat what you
// just said"). Exempting repetition requests would require language-
// dependent intent classification of user messages, which contradicts the
// language-neutral design above, so the degradation is accepted: such turns
// get the directive re-prompt, and only a VERBATIM second repetition is
// replaced. Rephrasing satisfies a repetition request without tripping the
// guard, and a tool-backed re-verification grounds the turn.

// repeatGuardDirective is the pinned system directive appended to the turn
// on the single bounded re-prompt. Double-append is guarded in Chat.
const repeatGuardDirective = "Your previous output repeated an earlier answer verbatim without new verification this turn. Do not repeat it. Re-verify using the tools actually offered this turn; if none can verify, say so plainly."

// repeatStuckMessage replaces a SECOND duplicate. It is honest, in the
// assistant voice, and never contains the duplicate text itself.
const repeatStuckMessage = "I caught myself repeating an earlier answer without re-verifying it — I can't confirm the current state right now. Ask me to re-check, or verify manually."

// repeatToolSucceededStuckMessage replaces a SECOND duplicate on a turn where
// a tool DID run and succeed but returned no verifiable evidence (empty or
// whitespace-only result). It must acknowledge that a tool ran — claiming
// "no verification happened" would be inaccurate, and treating the empty
// evidence as grounding would contradict the receipt semantics (main's
// provenance gate deliberately records empty evidence as no evidence).
const repeatToolSucceededStuckMessage = "A tool ran for me this turn, but it returned no verifiable result — and I caught myself repeating an earlier answer instead of re-checking. I can't confirm the current state right now. Ask me to re-check, or verify manually."

// repeatToolBlockedStuckMessage replaces a duplicate on a turn where the tool
// interaction never executed — denied, awaiting approval (pending), or
// skipped. It must say so plainly instead of implying the model merely chose
// to repeat itself: the action was blocked, and re-checking requires
// resolving the block first (answer-reliability: never hide the real reason).
const repeatToolBlockedStuckMessage = "The action I needed for this turn was blocked — denied, skipped, or awaiting approval — so I can't confirm the current state right now, and I won't repeat an earlier answer in place of verifying it. Ask me to re-check once the action is unblocked, or verify manually."

// repeatStuckFollowUpMessage is the concise follow-up variant delivered when
// the repeat guard would emit a stuck string the conversation's most recent
// assistant message already carries: back-to-back turns must never spam the
// exact same canned fallback (issue #570 — the Dec incident shape fired the
// identical string 9 turns in a row). Every follow-up variant is deliberately
// shorter than minRepeatGuardDuplicateRunes so it can never itself anchor a
// duplicate match (pinned by TestRepeatGuardFollowUpVariantsStayBelowFloor),
// and reads naturally as a reply to the prior stuck message rather than
// repeating it verbatim.
const repeatStuckFollowUpMessage = "I'm still unable to confirm the current state — ask me to re-check, or verify manually."

// repeatToolSucceededFollowUpMessage is the follow-up variant for a turn
// where a tool DID run but returned no verifiable evidence: the suppression
// must not quietly drop that fact (answer-reliability: never hide the real
// reason), so the follow-up keeps the tool-succeeded qualifier.
const repeatToolSucceededFollowUpMessage = "A tool ran but returned nothing verifiable — ask me to re-check, or verify manually."

// repeatToolBlockedFollowUpMessage is the follow-up variant for a turn where
// the tool interaction never executed (denied, skipped, or awaiting approval):
// the follow-up must keep naming the block rather than collapsing to the
// generic "unable to confirm" string, which would hide why re-checking is
// needed (answer-reliability: never hide the real reason).
const repeatToolBlockedFollowUpMessage = "The action is still blocked — ask me to re-check once it's unblocked, or verify manually."

// repeatStuckTerminalMessage is the loop-breaking hand-off variant (PR #574
// review — residual alternation): comparing only the single most recent
// assistant message can oscillate (base → follow-up → base → follow-up ...)
// while a broken local model keeps re-duplicating a stale answer, which is
// still a consecutive spam loop. When the two most recent assistant messages
// are BOTH repeat-guard variants — i.e. this turn would be at least the third
// consecutive canned emission — the terminal hand-off is delivered instead,
// and it is absorbing: while the guard keeps firing, the same terminal string
// repeats rather than restarting the carousel. That repetition is the
// documented exception to the no-identical-back-to-back guarantee: it is not a
// stale re-emission but a constant, honest hand-off back to the user. Like
// the follow-ups it stays below minRepeatGuardDuplicateRunes and is registered
// in IsRepeatGuardStuckMessage (pinned by
// TestRepeatGuardFollowUpVariantsStayBelowFloor).
const repeatStuckTerminalMessage = "I keep returning to the same unverified answer — ask me to re-check, or verify manually."

// minRepeatGuardDuplicateRunes is the minimum normalized length (in runes) an
// output must have to count as a stale re-emission. Short boilerplate replies
// ("Yes, it's on your calendar.", "Sure — done.", "You're welcome.") can be
// legitimately identical when the user repeats a question and the correct
// answer is short; flagging those would degrade a correct answer into the
// stuck message. The incident shape re-emitted a ~200-rune verification
// paragraph, far above this floor.
const minRepeatGuardDuplicateRunes = 100

// normalizeForRepeatCompare canonicalizes text for duplicate comparison:
// case-fold and collapse all whitespace runs. Unicode-safe via
// strings.Fields (splits on unicode.IsSpace).
func normalizeForRepeatCompare(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// outputDuplicatesAssistantHistory reports whether output duplicates an
// assistant message in the conversation window under
// normalizeForRepeatCompare. Only assistant-role messages count: a user
// repeating their own question is not the model anchoring. Empty output never
// counts as a duplicate — the empty-response guard owns that case — and
// output shorter than minRepeatGuardDuplicateRunes is treated as legitimate
// short-answer repetition, never as the stale re-emission shape.
//
// The guard's own stuck messages are EXCLUDED from the comparison corpus
// (issue #570): once a stuck message is persisted as an assistant message,
// a prior fallback must never itself anchor a duplicate match on the next
// turn — that self-reinforcement is what turned one guard firing into nine
// identical emissions in a row.
func outputDuplicatesAssistantHistory(history []*store.Message, output string) bool {
	norm := normalizeForRepeatCompare(output)
	if utf8.RuneCountInString(norm) < minRepeatGuardDuplicateRunes {
		return false
	}
	for _, m := range history {
		if m == nil || m.Role != "assistant" {
			continue
		}
		if IsRepeatGuardStuckMessage(m.Content) {
			continue
		}
		if normalizeForRepeatCompare(m.Content) == norm {
			return true
		}
	}
	return false
}

// stripProvenanceNote removes the outbound provenance disclosure agentcore
// prepends to an asserted answer when no tool returned evidence this turn
// (receipt.UnverifiedResultNote), so duplicate detection compares the model's
// answer, not the wrapper: a second duplicate wrapped in the honest
// unverified-result note is still a duplicate, and the never-delivered-or-
// saved contract has to see through it. The note is stripped ONLY from its
// wrapper position — leading the output, or starting the second paragraph
// behind agentcore's single-paragraph per-tool outcome warning (joined with
// spaces, so the warning never contains the separator itself) — never from
// anywhere else. Any other echo of the note stays part of the compared
// text, so a mid-sentence quotation cannot truncate the comparison into an
// unrelated history message. The one structural exception is an echo shaped
// exactly like the wrapper (a single paragraph, then the note), which is
// indistinguishable from the real wrapper; stripping it is still safe
// because the tail must still exactly match history to fire the guard, and
// the wrapper shape is exactly what must be stripped for a real duplicate
// under it to be caught.
func stripProvenanceNote(output string) string {
	const sep = "\n\n"
	prefix := receipt.UnverifiedResultNote + sep
	if strings.HasPrefix(output, prefix) {
		return strings.TrimPrefix(output, prefix)
	}
	if i := strings.Index(output, prefix); i > 0 {
		if head := output[:i]; strings.HasSuffix(head, sep) && !strings.Contains(head[:len(head)-len(sep)], "\n\n") {
			return output[i+len(prefix):]
		}
	}
	return output
}

// turnHasGroundedSuccess reports whether any tool call this turn recorded a
// real grounding receipt: succeeded (attempted + success outcome) AND returned
// non-empty evidence to the model (receipt.ClaimLedger semantics). Grounded
// turns are exempt: the answer IS backed by fresh verifiable results, so
// repeating grounded content is legitimate. Receipts, not text, decide.
func turnHasGroundedSuccess(turn *agentcore.Turn) bool {
	if turn == nil {
		return false
	}
	led := receipt.NewClaimLedger()
	for i := range turn.ToolCalls {
		tr := &turn.ToolCalls[i]
		led.Record(tr.Disposition == agentcore.DispositionAttempted && tr.Outcome == agentcore.OutcomeSuccess, tr.Evidence)
	}
	return led.AnySuccess()
}

// shouldRepeatGuard is the guard predicate: the output duplicates an earlier
// assistant answer in the window and this turn recorded no tool success. Both
// the first-offense check in Chat and the second-offense check after the
// bounded re-prompt run on this single predicate, so the provenance wrapper
// never disguises a duplicate at either stage: stripProvenanceNote is applied
// here (not at the call sites), keeping the two checks symmetric.
func (a *Agent) shouldRepeatGuard(history []*store.Message, turn *agentcore.Turn) bool {
	return turn != nil && outputDuplicatesAssistantHistory(history, stripProvenanceNote(turn.Output)) && !turnHasGroundedSuccess(turn)
}

// repeatGuardStuckMessageFor picks the accurate stuck message for a turn the
// repeat guard is suppressing. The message must reflect what actually
// happened: a tool that ran without verifiable evidence gets a message
// acknowledging that; a tool that never executed (denied, pending approval,
// skipped) gets a message naming the block rather than implying the model
// simply repeated itself; otherwise the plain stuck message. When the picked
// message is already the conversation's most recent assistant message, a
// reason-preserving follow-up variant is delivered instead (consecutive turns
// never repeat the identical canned string, and the follow-up never hides
// the real reason the base message carried). When the two most recent
// assistant messages are both guard variants — the carousel would keep
// oscillating instead of terminating — the terminal hand-off is delivered
// instead (see repeatStuckTerminalMessage).
func repeatGuardStuckMessageFor(history []*store.Message, turn *agentcore.Turn) string {
	base := stuckMessageForTurn(turn)
	if sameStuckMessageAsLastAssistant(history, base) {
		return followUpMessageForTurn(turn)
	}
	if consecutiveGuardEmissions(history) {
		return repeatStuckTerminalMessage
	}
	return base
}

// stuckMessageForTurn picks the accurate stuck message for a turn WITHOUT the
// consecutive-emission dedup — the base selection every stuck variant derives
// from.
func stuckMessageForTurn(turn *agentcore.Turn) string {
	if turnHasToolSuccess(turn) {
		return repeatToolSucceededStuckMessage
	}
	if turnHasBlockedToolCall(turn) {
		return repeatToolBlockedStuckMessage
	}
	return repeatStuckMessage
}

// followUpMessageForTurn picks the concise follow-up variant matching what
// happened this turn, mirroring stuckMessageForTurn's precedence (success
// outranks a blocked call in the same turn): the suppression must never drop
// the reason the base message carried (answer-reliability: never hide the
// real reason).
func followUpMessageForTurn(turn *agentcore.Turn) string {
	if turnHasToolSuccess(turn) {
		return repeatToolSucceededFollowUpMessage
	}
	if turnHasBlockedToolCall(turn) {
		return repeatToolBlockedFollowUpMessage
	}
	return repeatStuckFollowUpMessage
}

// lastAssistantContent returns the content of the most recent assistant
// message in the conversation window, or "" when there is none.
func lastAssistantContent(history []*store.Message) string {
	for i := len(history) - 1; i >= 0; i-- {
		if m := history[i]; m != nil && m.Role == "assistant" {
			return m.Content
		}
	}
	return ""
}

// secondToLastAssistantContent returns the content of the second most recent
// assistant message in the conversation window, or "" when there is none.
func secondToLastAssistantContent(history []*store.Message) string {
	seen := 0
	for i := len(history) - 1; i >= 0; i-- {
		if m := history[i]; m != nil && m.Role == "assistant" {
			seen++
			if seen == 2 {
				return m.Content
			}
		}
	}
	return ""
}

// consecutiveGuardEmissions reports whether the two most recent assistant
// messages are BOTH repeat-guard variants (any stuck, follow-up, or terminal
// string; provenance-note wrapper tolerated): the guard has already spoken
// for at least two consecutive turns, so emitting another base/follow-up
// would keep the carousel oscillating instead of terminating (PR #574
// review — residual alternation).
func consecutiveGuardEmissions(history []*store.Message) bool {
	return IsRepeatGuardStuckMessage(lastAssistantContent(history)) &&
		IsRepeatGuardStuckMessage(secondToLastAssistantContent(history))
}

// sameStuckMessageAsLastAssistant reports whether the conversation's most
// recent assistant message already carries the stuck string msg — possibly
// behind the outbound provenance note, which is stripped before comparing.
func sameStuckMessageAsLastAssistant(history []*store.Message, msg string) bool {
	prev := lastAssistantContent(history)
	return prev != "" && normalizeForRepeatCompare(stripProvenanceNote(prev)) == normalizeForRepeatCompare(msg)
}

// suppressRepeatStuckSpam caps consecutive identical stuck-message emissions
// (issue #570) and terminates the carousel (PR #574 review): when the
// conversation's most recent assistant message is already the same stuck
// string about to be delivered, the concise generic follow-up variant is
// delivered instead; when the two most recent assistant messages are both
// guard variants, the terminal hand-off is delivered instead. Used on
// emission sites that have no turn-accurate variant to preserve (the base is
// always the plain stuck message there); repeatGuardStuckMessageFor routes
// through followUpMessageForTurn to keep the base message's reason in the
// follow-up.
func suppressRepeatStuckSpam(history []*store.Message, msg string) string {
	if msg == "" {
		return msg
	}
	if sameStuckMessageAsLastAssistant(history, msg) {
		return repeatStuckFollowUpMessage
	}
	if consecutiveGuardEmissions(history) {
		return repeatStuckTerminalMessage
	}
	return msg
}

// turnHasBlockedToolCall reports whether any tool call this turn was blocked
// BEFORE executing — denied, awaiting approval (pending), or skipped. On such
// turns the stuck message must name the block instead of implying the model
// chose to repeat an earlier answer.
func turnHasBlockedToolCall(turn *agentcore.Turn) bool {
	if turn == nil {
		return false
	}
	for i := range turn.ToolCalls {
		tr := &turn.ToolCalls[i]
		switch tr.Disposition {
		case agentcore.DispositionDenied, agentcore.DispositionPending, agentcore.DispositionSkipped:
			return true
		}
	}
	return false
}

// turnHasToolSuccess reports whether any tool call this turn recorded an
// attempted success — regardless of whether it returned evidence. Used to
// pick an accurate stuck message: a tool DID run on such turns, so the
// message must not imply that nothing was verified.
func turnHasToolSuccess(turn *agentcore.Turn) bool {
	if turn == nil {
		return false
	}
	for i := range turn.ToolCalls {
		tr := &turn.ToolCalls[i]
		if tr.Disposition == agentcore.DispositionAttempted && tr.Outcome == agentcore.OutcomeSuccess {
			return true
		}
	}
	return false
}

// turnHasRecordedToolAttempt reports whether ANY tool interaction was
// recorded this turn (attempted, failed, uncertain, denied, skipped, or
// pending — not just successes). When the repeat guard fires on such a turn,
// Chat must NOT re-run the pipeline: a second tool stage could re-execute a
// mutating call whose first outcome was uncertain or partially applied. The
// stuck message is delivered instead. Pure-conversation turns (no tool
// interaction at all) are the only ones eligible for the bounded re-prompt.
func turnHasRecordedToolAttempt(turn *agentcore.Turn) bool {
	return turn != nil && len(turn.ToolCalls) > 0
}

// IsRepeatGuardStuckMessage reports whether s is one of the repeat guard's
// stuck-message replacements — optionally carrying the outbound provenance
// disclosure prepended ahead of it (the note is prepended after the guard
// replaces the output, so a flagged answer can read note + "\n\n" + stuck
// message). The check is structural: it strips the known note prefix and
// compares against the guard's own constants, never semantic analysis of
// the answer. Used by the feedback ledger to correlate a down-rated answer
// with a repeat-guard event.
func IsRepeatGuardStuckMessage(s string) bool {
	body := strings.TrimSpace(s)
	body = strings.TrimSpace(strings.TrimPrefix(body, receipt.UnverifiedResultNote))
	return body == repeatStuckMessage ||
		body == repeatToolSucceededStuckMessage ||
		body == repeatToolBlockedStuckMessage ||
		body == repeatStuckFollowUpMessage ||
		body == repeatToolSucceededFollowUpMessage ||
		body == repeatToolBlockedFollowUpMessage ||
		body == repeatStuckTerminalMessage
}
