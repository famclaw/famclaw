package sandboxpath

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// maxAttachmentNameCollisions bounds the collision-avoidance suffix search
// so a pathological directory full of same-name files cannot loop forever.
const maxAttachmentNameCollisions = 100

// WriteAttachment writes attachment data into the sandbox root and returns
// the path relative to that root (the name the agent's file_* tools see).
// The filename is reduced to its base component so a crafted upload name
// cannot traverse out of the sandbox, and the target is created with
// O_EXCL: if a file with that name already exists, a numeric suffix is
// appended before the extension ("report.md" → "report-1.md") so repeated
// uploads never silently overwrite a previously saved file.
func WriteAttachment(root string, fileName string, data []byte) (string, error) {
	// Reduce filename to its base component to prevent path traversal.
	name := filepath.Base(fileName)
	// Reject empty/dot names.
	if name == "" || name == "." || name == ".." {
		return "", fmt.Errorf("invalid attachment filename: %q", fileName)
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("getting absolute sandbox path: %w", err)
	}
	if err := os.MkdirAll(absRoot, 0o700); err != nil {
		return "", fmt.Errorf("creating sandbox directory: %w", err)
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 0; i <= maxAttachmentNameCollisions; i++ {
		candidate := stem + ext
		if i > 0 {
			candidate = fmt.Sprintf("%s-%d%s", stem, i, ext)
		}
		absTarget := filepath.Join(absRoot, candidate)
		// Defense-in-depth containment assertion: the base-component name
		// can never escape, but assert it anyway (mirrors ConversationRoot).
		rel, err := filepath.Rel(absRoot, absTarget)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return "", fmt.Errorf("attachment filename attempts to escape sandbox: %q", fileName)
		}
		f, err := os.OpenFile(absTarget, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			if werr := writeAndClose(f, data); werr != nil {
				return "", werr
			}
			return candidate, nil
		}
		if !os.IsExist(err) {
			return "", fmt.Errorf("writing attachment to sandbox: %w", err)
		}
	}
	return "", fmt.Errorf("too many existing attachments named %q in sandbox", fileName)
}

// writeAndClose writes data to f and closes it, surfacing any close error:
// on buffered/deferred-write filesystems (NFS, some overlay/FUSE mounts) a
// failed close can drop the payload even when Write succeeded, so it must
// never be silently discarded. The write error takes precedence; a failed
// cleanup close is appended for diagnostics.
func writeAndClose(f *os.File, data []byte) error {
	if _, err := f.Write(data); err != nil {
		if cerr := f.Close(); cerr != nil {
			return fmt.Errorf("writing attachment to sandbox: %w (close failed: %v)", err, cerr)
		}
		return fmt.Errorf("writing attachment to sandbox: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("closing attachment file in sandbox: %w", err)
	}
	return nil
}
