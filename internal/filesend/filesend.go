// Package filesend implements the builtin__send_file tool, which delivers a
// file from the current conversation's sandbox back to the requester's own
// chat. It closes the outbound half of the file story: inbound attachments
// land in the sandbox (gateway adapters) and outbound files were previously
// impossible — gateway.Reply carried text only, so a file the agent produced
// (e.g. via file_write) could never reach the user.
//
// Safety model: what may be read is bounded by the per-conversation sandbox
// (the same confinePath guarantee as file_read), optionally extended by
// read-only outbox directories (filesend.extra_read_dirs — send_file only),
// and where it goes is the requester's own channel or DM (no cross-user
// targeting). Which roles may call the tool is decided by OPA tool_policy.
package filesend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/famclaw/famclaw/internal/agentcore"
	"github.com/famclaw/famclaw/internal/gateway"
)

// ToolName is the name of the send_file tool.
const ToolName = "builtin__send_file"

// MaxFileBytes caps outbound files at the smaller of the gateway bot upload
// limits (Discord bots: 25 MiB; Telegram bots: 50 MB), so every FileSender
// gateway accepts what the tool delivers.
const MaxFileBytes = 25 * 1024 * 1024

// SendTimeout bounds a single delivery so a slow gateway cannot stall the
// agent tool loop. Mirrors sendmsg.SendTimeout.
const SendTimeout = 30 * time.Second

// MaxCaptionChars mirrors Discord's 2000-character message limit: the caption
// travels as the message content alongside the file, so an over-long caption
// is rejected locally with an actionable error instead of failing at the
// Discord API.
const MaxCaptionChars = 2000

// Tool returns the agentcore.Tool definition for builtin__send_file.
// The tool is registered for all roles; OPA tool_policy decides who may
// actually call it (see tool_policy.rego).
func Tool() agentcore.Tool {
	return agentcore.Tool{
		Name:        ToolName,
		Description: "Send a file from this conversation's workspace to the user (an image, document, or any file you created). 'path' uses the same rules as file_read. Call it after the file exists — for example after file_write creates a report or a tool produces an image. 'caption' is an optional short message shown alongside the file.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{
					"type":        "string",
					"description": "File to send, relative to the conversation workspace (same rules as file_read).",
				},
				"caption": map[string]any{
					"type":        "string",
					"description": "Optional short message to show alongside the file.",
				},
			},
			"required": []string{"path"},
		},
		Source: "builtin",
	}
}

// DB is the store surface filesend needs. *store.DB implements it.
type DB interface {
	LogAudit(ctx context.Context, actorName, gateway, toolName string, args []byte) error
}

// ErrNoFileSenderForGateway is returned when the current gateway has no
// FileSender implementation (file delivery is not available there yet).
var ErrNoFileSenderForGateway = errors.New("file delivery is not available on this gateway yet")

// Handle confines path to the conversation sandbox, enforces the size and
// filename limits, and delivers the file through the FileSender registered
// for the current gateway. On success it records an audit entry and returns
// a confirmation string for the LLM transcript.
//
// auditGateway is the gateway recorded in the audit log (gatewayForSave():
// the message context's gateway, or "unknown" when the context carries none —
// in which case delivery fails before any audit). sandboxRoot is the
// conversation sandbox root ("" disables the sandbox — the call fails).
// extraReadDirs lists additional read-only roots (config filesend.extra_read_dirs)
// that send_file alone may deliver from: an absolute path that the sandbox
// confinement rejects is retried against each configured root. They are
// consulted only here — file_read/file_write/file_stat/file_list stay
// sandbox-confined. Empty or unset preserves sandbox-only behavior.
func Handle(ctx context.Context, db DB, fileSenders map[string]gateway.FileSender, actor, auditGateway, deliveryGateway string, dest gateway.OutboundDestination, sandboxRoot string, extraReadDirs []string, path, caption string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("send_file requires a 'path' argument")
	}
	if n := utf8.RuneCountInString(caption); n > MaxCaptionChars {
		return "", fmt.Errorf("send_file: caption is %d characters, above the %d character limit — shorten it and retry", n, MaxCaptionChars)
	}
	absPath, err := ResolvePath(sandboxRoot, extraReadDirs, path)
	if err != nil {
		return "", fmt.Errorf("resolving send_file path: %w", err)
	}
	return DeliverResolved(ctx, db, fileSenders, actor, auditGateway, deliveryGateway, dest, absPath, path, caption)
}

// ResolvePath confines path to the conversation sandbox and, failing that,
// retries an absolute path against each configured extra read-only root
// (filesend.extra_read_dirs). It is the shared containment entry point for
// send_file and for auto-delivery of tool-produced files: relative paths are
// sandbox-joined only (a relative path never addresses an extra root), and
// symlink escapes are rejected by ConfinePath.
func ResolvePath(sandboxRoot string, extraReadDirs []string, path string) (string, error) {
	absPath, err := ConfinePath(sandboxRoot, path)
	if err != nil {
		// Fail-closed fallback: only an absolute path may be retried against
		// the configured extra read-only roots.
		if len(extraReadDirs) > 0 && filepath.IsAbs(path) {
			if altPath, altErr := confineExtraReadDir(extraReadDirs, path); altErr == nil {
				return altPath, nil
			}
		}
		return "", err
	}
	return absPath, nil
}

// DeliverResolved validates absPath (regular file, size cap), delivers it
// through the FileSender registered for deliveryGateway, records the audit
// entry, and returns a confirmation string for the LLM transcript.
// auditPath is the path recorded in the audit log (the caller-supplied
// original, which may differ from the resolved absolute path). It is the
// shared delivery core for send_file and for auto-delivery of
// tool-produced files, so both enforce identical checks.
func DeliverResolved(ctx context.Context, db DB, fileSenders map[string]gateway.FileSender, actor, auditGateway, deliveryGateway string, dest gateway.OutboundDestination, absPath, auditPath, caption string) (string, error) {
	fi, err := os.Stat(absPath)
	if err != nil {
		return "", fmt.Errorf("stating file: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("send_file: %q is not a regular file", auditPath)
	}
	if fi.Size() > MaxFileBytes {
		return "", fmt.Errorf("send_file: %q is %d bytes, above the %d byte delivery limit", filepath.Base(absPath), fi.Size(), MaxFileBytes)
	}
	name := filepath.Base(absPath)

	sender, ok := fileSenders[deliveryGateway]
	if !ok || sender == nil {
		return "", fmt.Errorf("%w: %q", ErrNoFileSenderForGateway, deliveryGateway)
	}

	data, err := os.ReadFile(absPath)
	if err != nil {
		return "", fmt.Errorf("reading file: %w", err)
	}
	// Re-check the cap on the bytes actually delivered: the sandbox is
	// shared with concurrent tool calls, subagents, and MCP subprocesses,
	// so a file can grow past the cap between the stat above and this read.
	if len(data) > MaxFileBytes {
		return "", fmt.Errorf("send_file: %q is %d bytes, above the %d byte delivery limit", name, len(data), MaxFileBytes)
	}

	deadlineCtx, cancel := context.WithTimeout(ctx, SendTimeout)
	defer cancel()
	if err := sender.SendFile(deadlineCtx, dest, gateway.OutboundFile{Name: name, Data: data}, caption); err != nil {
		// Log the error for debugging and observability
		log.Printf("[filesend] failed to send file %q via %s: %v", name, deliveryGateway, err)
		return "", fmt.Errorf("sending file via %s: %w", deliveryGateway, err)
	}

	// Audit: who sent which file where. Never leak the content — files may
	// hold sensitive data, and the transcript already records the tool call.
	if db != nil {
		auditArgs := map[string]any{
			"path":    auditPath,
			"name":    name,
			"bytes":   len(data),
			"caption": caption,
		}
		if b, jerr := json.Marshal(auditArgs); jerr == nil {
			if err := db.LogAudit(ctx, actor, auditGateway, ToolName, b); err != nil {
				// Delivery already succeeded — never fail the tool call for a
				// lost audit row, but make the observability gap visible.
				log.Printf("[filesend] audit insert failed after successful send_file of %s: %v", name, err)
			}
		}
	}
	// Report the byte count of what was actually delivered (data may have
	// changed between the stat above and the read; fi.Size() would be the
	// stat-time value).
	return fmt.Sprintf("sent %q (%d bytes) to the user", name, len(data)), nil
}

// ConfinePath resolves path against the conversation sandbox root and
// returns the absolute, symlink-resolved target, refusing any path that
// escapes the root. It is the shared containment rule for every tool that
// touches conversation files (file_read/write/stat/list and send_file), so
// the escape checks live in one place.
//
// A relative path is joined under the root; an absolute path is accepted
// only if it stays inside the root. EvalSymlinks defeats symlink escapes
// (a link inside the sandbox pointing out resolves outside and is rejected
// by the filepath.Rel check).
func ConfinePath(sandboxRoot, path string) (string, error) {
	if sandboxRoot == "" {
		return "", errors.New("sandbox root not configured")
	}
	// Ensure sandbox root is absolute and evaluated for symlinks.
	root, err := filepath.EvalSymlinks(filepath.Clean(sandboxRoot))
	if err != nil {
		return "", fmt.Errorf("invalid sandbox root: %w", err)
	}
	var absPath string
	if filepath.IsAbs(path) {
		if absPath, err = filepath.EvalSymlinks(filepath.Clean(path)); err != nil {
			return "", fmt.Errorf("failed to clean path: %w", err)
		}
	} else {
		if absPath, err = filepath.EvalSymlinks(filepath.Clean(filepath.Join(root, path))); err != nil {
			return "", fmt.Errorf("failed to join and clean path: %w", err)
		}
	}
	// Check that the path is within the sandbox root using filepath.Rel to
	// avoid string prefix issues.
	rel, err := filepath.Rel(root, absPath)
	if err != nil {
		return "", fmt.Errorf("computing relative path: %w", err)
	}
	if escapesRoot(rel) {
		return "", fmt.Errorf("path %q escapes sandbox root %q", path, root)
	}
	return absPath, nil
}

// escapesRoot reports whether a filepath.Rel result points outside the root
// ("..", "../..." or an absolute rel path).
func escapesRoot(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel)
}

// WithinRoots reports whether an absolute path is contained in the
// conversation sandbox or any configured extra read-only root. Unlike
// ConfinePath it does not require the target to exist (a missing file is
// resolved lexically after symlink evaluation of what does exist), and it
// never delivers anything — it only classifies paths, e.g. to decide which
// markdown image links in assistant text are unrenderable local paths.
func WithinRoots(sandboxRoot string, extraReadDirs []string, path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	roots := make([]string, 0, len(extraReadDirs)+1)
	if sandboxRoot != "" {
		roots = append(roots, sandboxRoot)
	}
	roots = append(roots, extraReadDirs...)
	// Resolve the candidate path once; re-evaluating it per root would
	// repeat filesystem syscalls for every configured root.
	evalPath, err := filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil {
		evalPath = filepath.Clean(path)
	}
	for _, root := range roots {
		evalRoot, err := filepath.EvalSymlinks(filepath.Clean(root))
		if err != nil {
			evalRoot = filepath.Clean(root)
		}
		if rel, err := filepath.Rel(evalRoot, evalPath); err == nil && !escapesRoot(rel) {
			return true
		}
	}
	return false
}

// confineExtraReadDir resolves an absolute path against each configured
// extra read-only root (filesend.extra_read_dirs) and returns the first
// absolute, symlink-resolved target contained in one of them. It reuses
// ConfinePath per root, so a ".." escape, a symlink pointing out of the
// root, or a missing file is rejected there exactly as for the sandbox.
// The size and regular-file checks in Handle apply to the result unchanged.
func confineExtraReadDir(extraReadDirs []string, path string) (string, error) {
	for _, root := range extraReadDirs {
		absPath, err := ConfinePath(root, path)
		if err == nil {
			return absPath, nil
		}
	}
	return "", fmt.Errorf("path %q is not inside any configured extra read dir", path)
}
