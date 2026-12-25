package agentcore

import (
	"context"
	"encoding/json"
	"log"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/famclaw/famclaw/internal/policy"
)

// deliveredFilesMetaKey is the turn-metadata key holding the set of
// absolute paths already delivered this turn (explicit send_file calls and
// auto-deliveries alike). Recording deliveries on the turn keeps the set
// alive across pipeline re-runs (bounded retries reuse the same Turn), so a
// retried turn never delivers the same file twice.
const deliveredFilesMetaKey = "filesend_delivered_paths"

// autoDeliverPlanMetaKey is the turn-metadata key caching the computed
// delivery plan (see deliveryPlan). Both auto-delivery stages read the one
// cached plan, so each candidate path is Resolve-d and OPA tool_policy-gated
// exactly once per turn state instead of once per stage.
const autoDeliverPlanMetaKey = "auto_deliver_plan"

// autoDeliverPlanCache is the cached delivery plan plus the number of tool
// results it was computed from. A pipeline re-run appends tool results to the
// same Turn before re-running the stages, so the count guards against serving
// a stale plan.
type autoDeliverPlanCache struct {
	plan      []string
	toolCalls int
}

// maxAutoDeliveriesPerTurn caps how many distinct files one turn can push
// through the automatic backstop (issue #552 review). A single turn can batch
// many qualifying tool results — the tool loop runs bounded iterations and
// each can carry several calls — and auto-delivery is enabled by default, so
// the cap is a runaway safety valve against flooding a family chat. It limits
// only the automatic backstop: an explicit send_file call the model issues is
// never capped. The strip stage shares the capped plan, so image links beyond
// the cap are left intact rather than promising attachments that will not
// arrive; a cap hit is logged for operators.
const maxAutoDeliveriesPerTurn = 10

// reLocalImageLink matches a markdown image link whose target is an absolute
// local filesystem path. Chat gateways (Discord, Telegram, WhatsApp) cannot
// render such links — the user would see the raw local path — so the stage
// replaces them with their alt text when the target is a deliverable local
// path (issue #552).
var reLocalImageLink = regexp.MustCompile(`!\[([^\]]*)\]\((/[^)\s]+)\)`)

// AutoDeliverDeps carries the delivery capabilities of the auto-delivery
// stage. Every function is injected by the caller (internal/agent), which
// owns the gateway FileSender registry and the sandbox configuration —
// agentcore stays free of gateway/filesend imports, matching the existing
// BuiltinHandler/ActivateDeferred closure pattern.
type AutoDeliverDeps struct {
	// Resolve reports whether path is a deliverable file: confined to the
	// conversation sandbox or a configured extra read-only root, existing,
	// a regular file, and within the size cap. It returns the resolved
	// absolute path. All confinement checks live behind this closure so the
	// fail-closed rules are enforced in exactly one place (filesend).
	Resolve func(path string) (string, bool)
	// Deliver sends the resolved file to the requester's current
	// conversation. Implementations must be idempotent per path within a
	// turn; the stage additionally records each delivered path on the turn.
	Deliver func(ctx context.Context, absPath string) error
	// PolicyEval consults the OPA tool_policy rules for the send_file tool,
	// exactly like an explicit builtin__send_file call: the same bare tool
	// name and the delivery path passed as the call's "path" argument, so a
	// rule that keys on tool name or arguments applies identically to both
	// paths. Auto-delivery is fail-closed: a nil evaluator, an evaluation
	// error, or a denied decision skips delivery for that file.
	PolicyEval ToolPolicyEvaluator
}

// MarkFileDelivered records that absPath was delivered to the requester this
// turn, so the auto-delivery stage never sends it again (e.g. when
// builtin__send_file already delivered it, or a pipeline retry re-runs the
// stage). Recording is copy-on-write (see markDelivered). A nil turn or
// empty path is a no-op.
func MarkFileDelivered(turn *Turn, absPath string) {
	if turn == nil || absPath == "" {
		return
	}
	markDelivered(turn, absPath)
}

// deliveredSet returns the turn's delivered-paths set for read-only use, or
// nil when nothing has been delivered yet. Callers must not mutate the
// returned map: recordings go through markDelivered, which stores a fresh
// copy, so a map handed out earlier is never written to again — two
// concurrent recorders can never hit Go's fatal "concurrent map writes" on
// the same set, however the tool loop evolves.
func deliveredSet(turn *Turn) map[string]struct{} {
	if v, ok := turn.GetMeta(deliveredFilesMetaKey); ok {
		if m, ok := v.(map[string]struct{}); ok {
			return m
		}
	}
	return nil
}

// markDelivered returns a NEW delivered-paths set holding every previous
// entry plus absPath, and stores it on the turn (copy-on-write). The
// previously stored map is never mutated, so any reader that captured it
// keeps a consistent snapshot. The read-copy-write happens under the turn's
// metadata lock in one critical section, so concurrent recorders can never
// lose an entry to a stale read.
func markDelivered(turn *Turn, absPath string) map[string]struct{} {
	turn.metaMu.Lock()
	defer turn.metaMu.Unlock()
	var prev map[string]struct{}
	if v, ok := turn.Metadata[deliveredFilesMetaKey]; ok {
		if m, ok := v.(map[string]struct{}); ok {
			prev = m
		}
	}
	next := make(map[string]struct{}, len(prev)+1)
	for p := range prev {
		next[p] = struct{}{}
	}
	next[absPath] = struct{}{}
	if turn.Metadata == nil {
		turn.Metadata = make(map[string]any)
	}
	turn.Metadata[deliveredFilesMetaKey] = next
	return next
}

// deliveryPlan returns the ordered, de-duplicated list of absolute paths the
// auto-delivery stage will send this turn. A path qualifies only when ALL of
// its delivery gates pass, so the list is the single source of truth shared
// by both auto-delivery stages:
//
//   - it is reported as the entire JSON output of a successful, attempted
//     tool result (extractPathCandidates),
//   - it resolves to a deliverable file (deps.Resolve: confinement,
//     existence, regular file, size cap),
//   - it has not already been delivered this turn (explicit send_file or a
//     prior auto-delivery), and
//   - it passes the same OPA tool_policy gate an explicit builtin__send_file
//     call passes (deps.policyAllowsSendFile, with the path as the call
//     argument).
//
// At most maxAutoDeliveriesPerTurn files qualify per turn; candidates beyond
// the cap are skipped (logged) and left to an explicit send_file if the user
// wants them. Bounded reconsideration retries only fire on turns with zero
// successful tool results (an empty plan), so the per-run cap is also the
// per-turn cap in practice.
//
// The strip stage uses the plan to decide which local image links to remove
// (only links whose target is in the plan — or already delivered — are
// stripped); the delivery stage delivers exactly the plan. The plan is
// computed once per Turn state and cached on the Turn, keyed on the tool
// result count so a re-run that appended tool results recomputes it: each
// candidate path is Resolve-d and OPA tool_policy-gated exactly once per
// turn instead of once per stage. Gate-outcome flags (blocked, redacted)
// are applied by the delivery stage, not here — stripping runs before the
// gate and cannot know its outcome. Both derive their
// decisions from this one function over the same Turn state, so they agree
// except when the filesystem changes between the two stages (strip runs
// before the output gate, delivery after it). Stripping cannot be conditioned
// on the send outcome: the send is after the gate and the gate is the final
// authority on the text that ships, so a stripped link cannot be restored
// post-gate without sending content the gate never evaluated. A transient
// send failure therefore leaves the alt text without its attachment (logged)
// — still better than leaking a raw local path the gateway cannot render.
// Fail-closed: a nil resolver, nil evaluator, or missing user yields an empty
// plan.
func deliveryPlan(ctx context.Context, turn *Turn, deps AutoDeliverDeps) []string {
	if deps.Resolve == nil || deps.PolicyEval == nil || turn.User == nil {
		return nil
	}
	if v, ok := turn.GetMeta(autoDeliverPlanMetaKey); ok {
		if c, ok := v.(autoDeliverPlanCache); ok && c.toolCalls == len(turn.ToolCalls) {
			return c.plan
		}
	}
	delivered := deliveredSet(turn)
	var plan []string
	seen := make(map[string]struct{})
	beyondCap := 0
	for _, tr := range turn.ToolCalls {
		if tr.Outcome != OutcomeSuccess || tr.Disposition != DispositionAttempted {
			continue
		}
		for _, p := range extractPathCandidates(tr.Output) {
			if len(plan) >= maxAutoDeliveriesPerTurn {
				beyondCap++
				continue
			}
			absPath, ok := deps.Resolve(p)
			if !ok {
				continue
			}
			if _, done := delivered[absPath]; done {
				continue
			}
			if _, dup := seen[absPath]; dup {
				continue
			}
			if !deps.policyAllowsSendFile(ctx, turn, absPath) {
				continue
			}
			seen[absPath] = struct{}{}
			plan = append(plan, absPath)
		}
	}
	if beyondCap > 0 {
		log.Printf("[agentcore] auto-deliver: per-turn cap of %d reached; %d further path candidate(s) were not delivered (an explicit send_file call still delivers them)", maxAutoDeliveriesPerTurn, beyondCap)
	}
	turn.SetMeta(autoDeliverPlanMetaKey, autoDeliverPlanCache{plan: plan, toolCalls: len(turn.ToolCalls)})
	return plan
}

// policyAllowsSendFile applies the same OPA tool_policy gate an explicit
// builtin__send_file call passes through stage_tool_loop: the bare tool name
// "send_file" and the delivery path passed as the call's "path" argument, so
// a rule that keys on the tool name or on the arguments applies identically
// to auto-delivery and to a model-issued send_file. Fails closed on an
// evaluation error.
func (d AutoDeliverDeps) policyAllowsSendFile(ctx context.Context, turn *Turn, absPath string) bool {
	decision, err := d.PolicyEval.EvaluateToolCall(ctx, policy.ToolCallInput{
		User: policy.UserInput{
			Role:     turn.User.Role,
			AgeGroup: turn.User.AgeGroup,
			Name:     turn.User.Name,
		},
		ToolName: "send_file",
		Args:     map[string]any{"path": absPath},
	})
	if err != nil {
		log.Printf("[agentcore] auto-deliver: tool_policy eval error for %q (fail-closed): %v", filepath.Base(absPath), err)
		return false
	}
	return decision.Allow
}

// NewStageStripLocalImageLinks returns a stage that replaces markdown image
// links whose target is a file the turn will actually deliver with the
// link's alt text (issue #552). It runs BEFORE the output policy gate, so
// the text the gate evaluates is exactly the text that reaches the gateway.
// A link is stripped only when its target is in the delivery plan (or was
// already delivered); links to files that will not be sent are left intact
// rather than silently dropping an attachment that never arrives. The plan
// is computed before the gate, so the gate outcome cannot be known here: a
// turn the gate later BLOCKS ships the safe fallback instead (the stripped
// text never reaches the user), and a turn the gate redacts delivers no
// attachment by design — the user then sees the alt text without the file,
// the same accepted tradeoff as a transient send failure (never leaking a
// raw local path).
func NewStageStripLocalImageLinks(deps AutoDeliverDeps) Stage {
	return func(ctx context.Context, turn *Turn) error {
		stripLocalImageLinks(ctx, turn, deps)
		return nil
	}
}

// NewStageAutoDeliverFiles returns a stage that delivers the files a tool
// produced but the model forgot to send (issue #552). It runs AFTER the
// output policy gate: a blocked turn delivers nothing, and a turn the gate
// allowed WITH redactions delivers nothing either — redaction only ever saw
// the reply text, so file bytes the gate never inspected are not
// auto-attached (an explicit send_file remains a deliberate model choice).
// It delivers exactly
// deliveryPlan — each path already passed confinement, existence, the size
// cap, the OPA tool_policy gate with its path argument, per-turn
// de-duplication, and the per-turn delivery cap (maxAutoDeliveriesPerTurn) —
// so an explicit send_file is never sent twice and pipeline retries cannot
// re-deliver. The stage never mutates turn.Output (link
// stripping happens in NewStageStripLocalImageLinks before the gate, so
// gated content == sent content). Delivery is best-effort: a failed
// delivery is logged, never fails the turn.
func NewStageAutoDeliverFiles(deps AutoDeliverDeps) Stage {
	return func(ctx context.Context, turn *Turn) error {
		if v, _ := turn.GetMeta(OutputBlockedMetaKey); v == true {
			return nil
		}
		if v, _ := turn.GetMeta(OutputRedactedMetaKey); v == true {
			log.Printf("[agentcore] auto-deliver skipped: output gate applied redactions (the gate never saw the file bytes)")
			return nil
		}
		if deps.PolicyEval == nil {
			log.Printf("[agentcore] auto-deliver skipped: no tool_policy evaluator wired")
			return nil
		}
		for _, absPath := range deliveryPlan(ctx, turn, deps) {
			if _, done := deliveredSet(turn)[absPath]; done {
				continue // a cached plan can postdate an explicit send_file or an earlier re-run
			}
			if err := deps.Deliver(ctx, absPath); err != nil {
				log.Printf("[agentcore] auto-deliver of tool-produced file %q failed: %v", filepath.Base(absPath), err)
				continue
			}
			markDelivered(turn, absPath)
			log.Printf("[agentcore] auto-delivered tool-produced file %q (model did not call send_file)", filepath.Base(absPath))
		}
		return nil
	}
}

// stripLocalImageLinks replaces markdown image links whose target is a file
// the turn will deliver (or already delivered) with the link's alt text, so
// gateways never render a raw local filesystem path. Links whose target is
// not in the delivery plan are left intact. The condition is the plan, not
// the send outcome: the send happens after the output gate and cannot be
// undone there, so a transient send failure leaves the alt text without its
// attachment (logged) — which is still preferable to leaking the raw local
// path the gateway cannot render.
func stripLocalImageLinks(ctx context.Context, turn *Turn, deps AutoDeliverDeps) {
	if turn.Output == "" || deps.Resolve == nil || !strings.Contains(turn.Output, "](") {
		return
	}
	strippable := make(map[string]struct{})
	for _, absPath := range deliveryPlan(ctx, turn, deps) {
		strippable[absPath] = struct{}{}
	}
	for absPath := range deliveredSet(turn) {
		strippable[absPath] = struct{}{}
	}
	if len(strippable) == 0 {
		return
	}
	turn.Output = reLocalImageLink.ReplaceAllStringFunc(turn.Output, func(match string) string {
		sub := reLocalImageLink.FindStringSubmatch(match)
		absPath, ok := deps.Resolve(sub[2])
		if !ok {
			return match
		}
		if _, willDeliver := strippable[absPath]; willDeliver {
			return sub[1]
		}
		return match
	})
}

// extractPathCandidates pulls the delivered-file path out of a successful
// tool result's output. Extraction is deliberately narrow (issue #552
// review): the ENTIRE trimmed output must be a single JSON object carrying a
// non-empty string "path" field. Prose-wrapped JSON never qualifies — a tool
// narrative around the object, or fetched/untrusted content that happens to
// contain one, must not turn into a file delivery — and objects that also
// report an "error" field (failure/audit payloads echoing a path) never do.
// List payloads (top-level JSON arrays, e.g. file_list results) are rejected
// by the unmarshal into an object. Containment, existence, and size
// validation are the caller's job (AutoDeliverDeps.Resolve), never decided
// here.
func extractPathCandidates(output string) []string {
	t := strings.TrimSpace(output)
	if t == "" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(t), &obj); err != nil {
		return nil
	}
	if e, ok := obj["error"]; ok && e != nil {
		return nil
	}
	if s, ok := obj["path"].(string); ok && strings.TrimSpace(s) != "" {
		return []string{s}
	}
	return nil
}
