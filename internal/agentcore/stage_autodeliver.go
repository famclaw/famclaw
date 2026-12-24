package agentcore

import (
	"context"
	"encoding/json"
	"log"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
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

// reEmbeddedPath is the lenient fallback for extracting a "path": "..." pair
// from tool output that wraps JSON in prose (MCP servers often do).
var reEmbeddedPath = regexp.MustCompile(`"path"\s*:\s*"((?:[^"\\]|\\.)*)"`)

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
}

// MarkFileDelivered records that absPath was delivered to the requester this
// turn, so the auto-delivery stage never sends it again (e.g. when
// builtin__send_file already delivered it, or a pipeline retry re-runs the
// stage). A nil turn or empty path is a no-op.
func MarkFileDelivered(turn *Turn, absPath string) {
	if turn == nil || absPath == "" {
		return
	}
	set := deliveredSet(turn)
	set[absPath] = struct{}{}
	turn.SetMeta(deliveredFilesMetaKey, set)
}

// deliveredSet returns the turn's delivered-paths set, creating (and
// attaching to the turn) an empty one when absent. The returned map is the
// stored map — mutations are visible to later readers.
func deliveredSet(turn *Turn) map[string]struct{} {
	if v, ok := turn.GetMeta(deliveredFilesMetaKey); ok {
		if m, ok := v.(map[string]struct{}); ok {
			return m
		}
	}
	m := make(map[string]struct{})
	turn.SetMeta(deliveredFilesMetaKey, m)
	return m
}

// NewStageAutoDeliverFiles returns a stage that delivers files a tool
// produced but the model forgot to send (issue #552). After the tool loop
// it scans this turn's successful tool results for a "path" field pointing
// at a file inside the conversation sandbox or a configured extra read-only
// root, and delivers each such file through the injected Deliver closure
// unless it was already delivered this turn (explicit send_file or an
// earlier auto-delivery). It also strips unrenderable local markdown image
// links from the final text. Delivery is best-effort: a failed delivery is
// logged, never fails the turn.
func NewStageAutoDeliverFiles(deps AutoDeliverDeps) Stage {
	return func(ctx context.Context, turn *Turn) error {
		stripLocalImageLinks(turn, deps)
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
				delivered[absPath] = struct{}{}
				log.Printf("[agentcore] auto-delivered tool-produced file %q (model did not call send_file)", filepath.Base(absPath))
			}
		}
		return nil
	}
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

// extractPathCandidates pulls candidate file paths out of a successful tool
// result's output. It first tries a strict JSON object with a "path" string
// field, then falls back to a lenient scan for an embedded "path": "..."
// pair (MCP tools often wrap JSON in prose). The returned strings are the
// raw path values — containment, existence, and size validation are the
// caller's job (AutoDeliverDeps.Resolve), never decided here.
func extractPathCandidates(output string) []string {
	if strings.TrimSpace(output) == "" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(output), &obj); err == nil {
		if s, ok := obj["path"].(string); ok && strings.TrimSpace(s) != "" {
			return []string{s}
		}
		return nil
	}
	var out []string
	for _, m := range reEmbeddedPath.FindAllStringSubmatch(output, -1) {
		s, err := strconv.Unquote(`"` + m[1] + `"`)
		if err != nil {
			s = m[1]
		}
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}
