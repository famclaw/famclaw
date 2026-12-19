package emulator

import (
	"os"
	"path/filepath"
	"testing"
)

// writeTempFile creates a temp file with the given content for config tests.
func writeTempFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "emulators.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writing temp config: %v", err)
	}
	return path
}
