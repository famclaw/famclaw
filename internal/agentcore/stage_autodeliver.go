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
	// LocalPath reports whether an absolute local path (the target of a
	// markdown image link in the final text) lies inside an allowed root,
	// whether or not the file still exists. Such links are stripped because
	// gateways cannot render them.
	LocalPath func(path string) bool
	// PolicyEval consults the OPA tool_policy rules for the send_file tool,
	// exactly like an explicit builtin__send_file call. Auto-delivery is
	// fail-closed: a nil evaluator, an evaluation error, or a denied
	// decision skips delivery for the whole turn (link stripping still
	// runs).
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

// NewStageStripLocalImageLinks returns a stage that replaces markdown image
// links whose target is a deliverable local path with the link's alt text
// (issue #552). It runs BEFORE the output policy gate in the pipeline, so
// the text the gate evaluates is exactly the text that reaches the gateway.
func NewStageStripLocalImageLinks(deps AutoDeliverDeps) Stage {
	return func(_ context.Context, turn *Turn) error {
		stripLocalImageLinks(turn, deps)
		return nil
	}
}

// NewStageAutoDeliverFiles returns a stage that delivers files a tool
// produced but the model forgot to send (issue #552). It runs AFTER the
// output policy gate: a blocked turn delivers nothing. Delivery is
// fail-closed on the OPA tool_policy gate — the send_file tool policy is
// evaluated for the turn's user and a denied (or unevaluable) decision skips
// delivery — and deduplicated per turn, so an explicit send_file is never
// sent twice and pipeline retries cannot re-deliver. The stage never
// mutates turn.Output (link stripping happens in NewStageStripLocalImageLinks
// before the gate, so gated content == sent content). Delivery is
// best-effort: a failed delivery is logged, never fails the turn.
func NewStageAutoDeliverFiles(deps AutoDeliverDeps) Stage {
	return func(ctx context.Context, turn *Turn) error {
		if v, _ := turn.GetMeta(OutputBlockedMetaKey); v == true {
			return nil
		}
		if !deps.sendFileAllowed(ctx, turn) {
			return nil
		}
		delivered := deliveredSet(turn)
		for _, tr := range turn.ToolCalls {
			if tr.Outcome != OutcomeSuccess || tr.Disposition != DispositionAttempted {
				continue
			}
			for _, p := range extractPathCandidates(tr.Output) {
				absPath, ok := deps.Resolve(p)
				if !ok {
					continue
				}
				if _, done := delivered[absPath]; done {
					continue
				}
				if err := deps.Deliver(ctx, absPath); err != nil {
					log.Printf("[agentcore] auto-deliver of tool-produced file %q failed: %v", filepath.Base(absPath), err)
					continue
				}
				delivered = markDelivered(turn, absPath)
				log.Printf("[agentcore] auto-delivered tool-produced file %q (model did not call send_file)", filepath.Base(absPath))
			}
		}
		return nil
	}
}

// sendFileAllowed applies the same OPA tool_policy role gate that an
// explicit builtin__send_file call passes through (stage_policy_tool). It
// fails closed: a nil evaluator, a missing user, or an evaluation error
// denies delivery.
func (d AutoDeliverDeps) sendFileAllowed(ctx context.Context, turn *Turn) bool {
	if d.PolicyEval == nil {
		log.Printf("[agentcore] auto-deliver skipped: no tool_policy evaluator wired")
		return false
	}
	if turn.User == nil {
		return false
	}
	decision, err := d.PolicyEval.EvaluateToolCall(ctx, policy.ToolCallInput{
		User: policy.UserInput{
			Role:     turn.User.Role,
			AgeGroup: turn.User.AgeGroup,
			Name:     turn.User.Name,
		},
		ToolName: "send_file",
	})
	if err != nil {
		log.Printf("[agentcore] auto-deliver skipped: tool_policy eval error (fail-closed): %v", err)
		return false
	}
	return decision.Allow
}

// stripLocalImageLinks replaces markdown image links whose target is an
// absolute local path inside an allowed root with the link's alt text, so
// gateways never render a raw local filesystem path.
func stripLocalImageLinks(turn *Turn, deps AutoDeliverDeps) {
	if turn.Output == "" || deps.LocalPath == nil || !strings.Contains(turn.Output, "](") {
		return
	}
	turn.Output = reLocalImageLink.ReplaceAllStringFunc(turn.Output, func(match string) string {
		sub := reLocalImageLink.FindStringSubmatch(match)
		if deps.LocalPath(sub[2]) {
			return sub[1]
		}
		return match
	})
}

// extractPathCandidates pulls the delivered-file path out of a successful
// tool result's output. Extraction is deliberately narrow (issue #552
// review): only a JSON object that carries a non-empty string "path" field
// qualifies, and objects that also report an "error" field (failure/audit
// payloads echoing a path) never do. List payloads (top-level JSON arrays,
// e.g. file_list results) are rejected outright. Tool outputs that wrap
// their JSON object in prose are still accepted via the first balanced
// object span. Containment, existence, and size validation are the caller's
// job (AutoDeliverDeps.Resolve), never decided here.
func extractPathCandidates(output string) []string {
	t := strings.TrimSpace(output)
	if t == "" {
		return nil
	}
	if strings.HasPrefix(t, "[") {
		return nil
	}
	span := t
	if !strings.HasPrefix(t, "{") {
		var ok bool
		span, ok = firstBalancedObject(t)
		if !ok {
			return nil
		}
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(span), &obj); err != nil {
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

// firstBalancedObject returns the first top-level {...} span in s, tracking
// string literals and escape sequences so braces inside JSON string values
// do not confuse the scan.
func firstBalancedObject(s string) (string, bool) {
	depth := 0
	inString := false
	escaped := false
	start := -1
	for i, r := range s {
		switch {
		case escaped:
			escaped = false
		case inString && r == '\\':
			escaped = true
		case r == '"':
			inString = !inString
		case inString:
		case r == '{':
			if depth == 0 {
				start = i
			}
			depth++
		case r == '}':
			if depth > 0 {
				depth--
				if depth == 0 && start >= 0 {
					return s[start : i+1], true
				}
			}
		}
	}
	return "", false
}
