// Package sandboxpath resolves per-conversation sandbox roots shared by the
// agent file_* tools and the gateway bots that write inbound file
// attachments, so both sides compute the exact same directory.
//
// Layout: with the "conversation" sandbox scope (the default), every DM maps
// to <base>/conversations/<gateway>/<externalID> and every group/channel maps
// to <base>/conversations/<gateway>/<groupID>. Keying includes the gateway so
// the same user on different platforms gets separate subtrees. With the
// "global" scope, the base root is used directly.
//
// This package is the single source of truth for that layout: internal/agent
// confines file_* tools to it, and internal/gateway/discord writes inbound
// file attachments into it (Telegram inlines photos/audio as base64 and never
// writes attachment files to disk). Both sides must agree, or a "Saved
// attachment: X" note would point the model at a path its own file_* tools
// cannot see.
package sandboxpath

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/famclaw/famclaw/internal/gateway"
)

// SanitizeDirName returns a string safe to use as a directory name component.
// It uses a strict allowlist approach: only [A-Za-z0-9._-] characters are permitted.
func SanitizeDirName(s string) (string, error) {
	if s == "" {
		return "", fmt.Errorf("identity cannot be empty")
	}

	// Strict allowlist: only [A-Za-z0-9._-] characters are permitted
	for _, r := range s {
		if !(r >= 'A' && r <= 'Z') && !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '.' && r != '_' && r != '-' {
			return "", fmt.Errorf("identity %q contains disallowed characters", s)
		}
	}

	// Disallow . and .. after replacement.
	if s == "." || s == ".." {
		return "", fmt.Errorf("identity %q is reserved after sanitization", s)
	}
	if len(s) > 255 {
		return "", fmt.Errorf("identity %q exceeds 255 characters", s)
	}
	return s, nil
}

// EffectiveRoot returns the sandbox root to use for the given message
// context. base is the configured base sandbox root ("" is rejected); scope
// selects the partitioning: "global" returns base unchanged, "" (unset) and
// "conversation" return the per-conversation partition, and any other value
// is rejected.
func EffectiveRoot(base string, scope string, msgCtx gateway.MsgContext) (string, error) {
	if base == "" {
		return "", fmt.Errorf("sandbox root not configured")
	}
	if scope == "" {
		scope = "conversation" // default to per-conversation isolation
	}
	switch scope {
	case "global":
		return base, nil
	case "conversation":
		return ConversationRoot(base, msgCtx)
	default:
		return "", fmt.Errorf("invalid sandbox scope %q", scope)
	}
}

// ConversationRoot computes the per-conversation sandbox root from the
// message context. Each DM maps to conversations/<gateway>/<externalID> and
// each group/channel maps to conversations/<gateway>/<groupID>. The gateway
// name, external ID, and group ID are all passed through SanitizeDirName
// (strict [A-Za-z0-9._-] allowlist) so a crafted identity cannot traverse
// out of the sandbox tree. This is the per-conversation partitioning that
// replaces the shelved per-user scope from issue #221.
func ConversationRoot(base string, msgCtx gateway.MsgContext) (string, error) {
	if msgCtx.Gateway == "" {
		return "", fmt.Errorf("gateway is empty for conversation scope")
	}
	gw, err := SanitizeDirName(msgCtx.Gateway)
	if err != nil {
		return "", fmt.Errorf("sanitizing gateway name: %w", err)
	}
	var id string
	if msgCtx.IsGroup {
		if msgCtx.GroupID == "" {
			return "", fmt.Errorf("group ID is empty for group conversation scope")
		}
		id, err = SanitizeDirName(msgCtx.GroupID)
		if err != nil {
			return "", fmt.Errorf("sanitizing group ID: %w", err)
		}
	} else {
		if msgCtx.ExternalID == "" {
			return "", fmt.Errorf("external ID is empty for DM conversation scope")
		}
		id, err = SanitizeDirName(msgCtx.ExternalID)
		if err != nil {
			return "", fmt.Errorf("sanitizing external ID: %w", err)
		}
	}
	root := filepath.Join(base, "conversations", gw, id)
	// Defense-in-depth: ensure the computed root stays within base even
	// though SanitizeDirName already rejects separators. This is the
	// Go-level containment assertion — no kernel sandbox backs this up
	// (Landlock only covers MCP subprocesses, not the file_* handlers in
	// the main process).
	cleaned := filepath.Clean(root)
	baseClean := filepath.Clean(base)
	if cleaned == baseClean {
		return "", fmt.Errorf("computed sandbox root escaped base: %q", root)
	}
	if !strings.HasPrefix(cleaned, baseClean+string(os.PathSeparator)) {
		return "", fmt.Errorf("computed sandbox root escaped base: %q", root)
	}
	return root, nil
}
