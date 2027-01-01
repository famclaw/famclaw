package agentcore

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/famclaw/famclaw/internal/diag"
)

// ErrToolLoopBlocked marks a call the tool-loop breaker refused: the tool
// failed enough times this turn that further calls to it are refused for the
// rest of the turn.
var ErrToolLoopBlocked = errors.New("tool refused after repeated failures this turn")

const (
	// toolFailHintThreshold is the execution-failure count at which a tool
	// gets one corrective hint appended to its tool result.
	toolFailHintThreshold = 2
	// toolFailBreakThreshold is the execution-failure count at which a tool
	// is blocked for the rest of the turn and the loop breaks.
	toolFailBreakThreshold = 3
	// oscillationMinRun is the minimum consecutive-failure run length (no
	// success in between) before the breaker checks for a repeating cycle.
	oscillationMinRun = 4
	// repWindowCap is the rolling-window capacity of the repetition tracker:
	// the last 20 executed actions (issue #578, merged from ActionLoopDetector).
	repWindowCap = 20
	// Repetition-nudge thresholds, in same-action occurrences within the
	// rolling window: escalating prose severity. The nudge is non-blocking —
	// the action always runs.
	repNudgeHint    = 5
	repReconsiderAt = 8
	repStopAt       = 12
)

// replanGuidance maps a sanitized failure category to the short cause phrase
// quoted in the re-plan hint. Only stable category names and canned phrases
// appear here: raw error strings and secrets never reach the model this way.
const (
	// categoryInvalidArguments and categoryMissingActivation are the
	// argument-shape failure categories derived in failureCategory when
	// diag.Classify has no stable class for the error. Named so the
	// guidance map and the classifier can never drift apart.
	categoryInvalidArguments  = "invalid_arguments"
	categoryMissingActivation = "missing_activation"
)

var replanGuidance = map[string]string{
	diag.ClassTimeout:           "the call timed out",
	diag.ClassConnectionRefused: "the connection was refused",
	diag.ClassConnectionReset:   "the connection dropped midway",
	diag.ClassTLS:               "the service certificate was rejected",
	diag.ClassAuth:              "the service rejected the credentials or permission",
	diag.ClassNotFound:          "the requested item or address was not found",
	diag.ClassRateLimited:       "the service is throttling requests",
	diag.ClassPermission:        "permission was denied on this machine",
	diag.ClassSandbox:           "the security sandbox blocked the operation",
	diag.ClassCancelled:         "the call was cancelled",
	diag.ClassUnavailable:       "the service is down or unreachable",
	categoryInvalidArguments:    "the arguments were invalid or missing",
	categoryMissingActivation:   "the tool or its activation is missing",
}

// failureCategory returns the sanitized failure category for err: the stable
// diag class when one matches, else an argument-shape category derived from
// the error text, else "unknown". Only category names are ever shown; the
// raw error text itself never leaves the server.
func failureCategory(err error) string {
	if class := diag.Classify(err); class != "" && class != diag.ClassUnknown {
		return class
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "invalid"), strings.Contains(msg, "required"), strings.Contains(msg, "missing argument"):
		return categoryInvalidArguments
	case strings.Contains(msg, "not activated"), strings.Contains(msg, "not available"), strings.Contains(msg, "disabled"):
		return categoryMissingActivation
	default:
		return diag.ClassUnknown
	}
}

// replanHint builds the single error-aware recovery hint appended to a tool
// result when the same tool has already failed toolFailHintThreshold times
// this turn. It names the failing tool and its sanitized failure category
// and instructs the model to re-plan: change the arguments, choose a
// different tool, or stop and report the error honestly. The failure count
// is formatted from the actual count so a tuned threshold can never tell
// the model a false number. This hint is the one-shot recovery budget: if
// the next call fails again, the breaker hard-blocks the tool
// (toolFailBreakThreshold).
func replanHint(name string, fails int, err error) string {
	guidance, ok := replanGuidance[failureCategory(err)]
	if !ok {
		guidance = "the call failed"
	}
	return fmt.Sprintf(
		"Re-plan before continuing: %q has failed %d time(s) this turn because %s. "+
			"Change the specific invalid or missing argument, choose a different tool, or stop calling this tool and report the error you received.",
		name, fails, guidance)
}

// toolBlockedRefusal is the tool-result content for a call refused because
// the breaker already blocked that tool.
const toolBlockedRefusal = "Error: this tool was refused for the rest of the turn after repeated failed calls. Do not call it again; report the error you received."

// toolLoopBreaker is a per-turn, deterministic guard against failed
// tool-call loops. It counts execution failures per tool, appends one
// corrective hint at the hint threshold, blocks the tool and breaks the
// iteration loop at the break threshold or when the failure run starts
// alternating between tools, and escalates an identical repeat of a failed
// call (the dedup short-circuit) straight to a break. Only execution
// failures count: denials, pending approvals, skips, and uncertain outcomes
// are not failures and never trip the breaker. It also carries the
// non-blocking repetition tracker (issue #578, merged from
// ActionLoopDetector): when the stage enables it, observeAction feeds a
// rolling window of executed-action hashes and repetitionNudge surfaces
// escalating prose hints. Telemetry goes to the structured logs (which the
// diag log ring captures); raw error text is redacted before it is logged.
type toolLoopBreaker struct {
	userName     string
	failures     map[string]int
	failureRun   []string
	blocked      map[string]bool
	brokeOut     bool
	breakSummary string
	repWindow    []string // SHA-256[:12] hashes of executed actions
	repCap       int      // rolling-window capacity; default repWindowCap
}

func newToolLoopBreaker(userName string) *toolLoopBreaker {
	return &toolLoopBreaker{
		userName: userName,
		failures: make(map[string]int),
		blocked:  make(map[string]bool),
	}
}

// recordSuccess records one successful execution of name: the
// consecutive-failure run resets (a success is progress and disables
// oscillation detection until the run grows again) and name's own failure
// counter clears, so demonstrated recovery restarts the hint/break budget
// for that tool. Counters of other tools are untouched.
func (b *toolLoopBreaker) recordSuccess(name string) {
	b.failureRun = b.failureRun[:0]
	delete(b.failures, name)
}

// recordFailure records one execution failure of name and returns the
// corrective hint to append to the tool result ("" when no hint applies).
// At the break threshold — or when the consecutive run starts alternating —
// it blocks the tool, sets brokeOut, and composes the honest break summary.
func (b *toolLoopBreaker) recordFailure(name string, err error) string {
	b.failures[name]++
	fails := b.failures[name]
	b.failureRun = append(b.failureRun, name)
	log.Printf("[agentcore][tool_loop_breaker] failure: tool=%s user=%s count=%d error_class=%s",
		name, b.userName, fails, diag.Classify(err))

	var hint string
	if fails == toolFailHintThreshold {
		hint = replanHint(name, fails, err)
	}
	switch {
	case fails >= toolFailBreakThreshold:
		b.breakTool(name, fails, err)
	case b.oscillationPeriod() > 0:
		b.breakOscillation()
	}
	return hint
}

// breakIdenticalRepeat escalates the dedup short-circuit: the model
// re-emitted a call that already failed this turn with identical arguments.
// That is the strongest stuck signal, so the tool is blocked and the loop
// breaks instead of spending another iteration on corrective feedback.
func (b *toolLoopBreaker) breakIdenticalRepeat(name string, err error) {
	if b.brokeOut {
		return
	}
	b.blocked[name] = true
	b.brokeOut = true
	b.breakSummary = fmt.Sprintf("Stopped calling %q: an identical call already failed earlier this turn; further calls to it were refused and no further tool calls were run.", name)
	log.Printf("[agentcore][tool_loop_breaker] break: identical repeat tool=%s user=%s error_class=%s",
		name, b.userName, diag.Classify(err))
}

// breakTool blocks name after toolFailBreakThreshold execution failures.
func (b *toolLoopBreaker) breakTool(name string, fails int, err error) {
	if b.brokeOut {
		return
	}
	b.blocked[name] = true
	b.brokeOut = true
	b.breakSummary = fmt.Sprintf("Stopped calling %q after %d failed attempts this turn; further calls to it were refused and no further tool calls were run.", name, fails)
	log.Printf("[agentcore][tool_loop_breaker] break: threshold tool=%s user=%s failures=%d",
		name, b.userName, fails)
}

// breakOscillation blocks the tools in the detected repeating cycle.
func (b *toolLoopBreaker) breakOscillation() {
	if b.brokeOut {
		return
	}
	m := b.oscillationPeriod()
	cycle := append([]string(nil), b.failureRun[len(b.failureRun)-m:]...)
	for _, name := range cycle {
		b.blocked[name] = true
	}
	b.brokeOut = true
	b.breakSummary = fmt.Sprintf("Stopped after %s kept alternating between failures with no progress this turn; further calls were refused and no further tool calls were run.", formatToolNames(cycle))
	log.Printf("[agentcore][tool_loop_breaker] break: oscillation among %s user=%s run=%d",
		formatToolNames(cycle), b.userName, len(b.failureRun))
}

// isBlocked reports whether the breaker already blocked name this turn.
func (b *toolLoopBreaker) isBlocked(name string) bool { return b.blocked[name] }

// observeAction records one executed tool call for repetition tracking
// (issue #578, merged from ActionLoopDetector). action is the tool name;
// args is the invocation snapshot. The action hash goes into the rolling
// window, evicting the oldest when full. It is intentionally NON-BLOCKING:
// the action always runs; repetitionNudge surfaces escalating prose hints.
func (b *toolLoopBreaker) observeAction(action string, args map[string]any) {
	// Defensive default: a zero-value breaker (repCap == 0) used without
	// newToolLoopBreaker would otherwise panic here — with cap 0 the
	// eviction branch slices an empty window. Default to repWindowCap.
	if b.repCap <= 0 {
		b.repCap = repWindowCap
	}
	jsonArgs, err := json.Marshal(args)
	if err != nil {
		jsonArgs = []byte(fmt.Sprintf("%v", args))
	}
	raw := []byte(action + "\x00" + string(jsonArgs))
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])[:12]

	if len(b.repWindow) >= b.repCap {
		b.repWindow = b.repWindow[1:]
	}
	b.repWindow = append(b.repWindow, hash)
}

// repetitionNudge returns the prose nudge for the next rebuilt user message,
// or "" when no repetition pattern is currently triggering. The thresholds
// are same-action occurrences within the rolling window:
//
//	>= repStopAt:      "STOP. You have done this same action 12 times. ..."
//	>= repReconsiderAt: "You're repeating the same action. Reconsider — ..."
//	>= repNudgeHint:    "If this repetition is intentional, fine. ..."
//
// Returns the highest-severity matching message, or "" if no threshold met.
func (b *toolLoopBreaker) repetitionNudge() string {
	counts := make(map[string]int, len(b.repWindow))
	for _, h := range b.repWindow {
		counts[h]++
	}
	maxCount := 0
	for _, c := range counts {
		if c > maxCount {
			maxCount = c
		}
	}
	switch {
	case maxCount >= repStopAt:
		return "STOP. You have done this same action 12 times. Try a fundamentally different approach (different site, different element, or stop and report what you have found)."
	case maxCount >= repReconsiderAt:
		return "You're repeating the same action. Reconsider — call browser_extract to read the page text, or browser_snapshot for a fresh ref table."
	case maxCount >= repNudgeHint:
		return "If this repetition is intentional, fine. Otherwise reconsider your approach."
	default:
		return ""
	}
}

// oscillationPeriod returns the length of the repeating tool cycle at the end
// of the consecutive-failure run (period >= 2, run at least
// oscillationMinRun long), or 0 when the run shows no cycle. A,B,A,B -> 2;
// A,B,C,A,B,C -> 3; any success resets the run and disables detection until
// the run grows again.
func (b *toolLoopBreaker) oscillationPeriod() int {
	n := len(b.failureRun)
	if n < oscillationMinRun {
		return 0
	}
	for m := 2; m <= n/2; m++ {
		match := true
		for i := 0; i < m; i++ {
			if b.failureRun[n-2*m+i] != b.failureRun[n-m+i] {
				match = false
				break
			}
		}
		if match {
			return m
		}
	}
	return 0
}
