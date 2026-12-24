package browser

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/famclaw/famclaw/internal/sandboxpath"
	"github.com/playwright-community/playwright-go"
)

// statePath resolves the per-user storage-state file <dir>/<sanitized-user>.json.
// The user name is passed through sandboxpath.SanitizeDirName (strict
// [A-Za-z0-9._-] allowlist, "."/".." rejected) and the result is asserted to
// stay inside dir, so a crafted user name cannot traverse out of the state
// directory.
func statePath(dir, user string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("browser: state dir not configured")
	}
	name, err := sandboxpath.SanitizeDirName(user)
	if err != nil {
		return "", fmt.Errorf("browser: invalid user %q for state file: %w", user, err)
	}
	path := filepath.Join(dir, name+".json")
	cleaned := filepath.Clean(path)
	dirClean := filepath.Clean(dir)
	if cleaned == dirClean || !strings.HasPrefix(cleaned, dirClean+string(os.PathSeparator)) {
		return "", fmt.Errorf("browser: state file path escaped state dir: %q", path)
	}
	return cleaned, nil
}

// contextStateOptions builds the Browser.NewContext options for a user
// session from the configured state dir. With an empty stateDir it returns
// no options (ephemeral behavior, stateFile == ""). With a state dir it
// returns the resolved state file path; when a state file already exists
// the options carry it as StorageStatePath so the new context resumes the
// user's login. A missing file is the normal first-run case and yields no
// StorageStatePath. A user name that would escape the state dir is an error.
func contextStateOptions(stateDir, user string) ([]playwright.BrowserNewContextOptions, string, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, "", nil
	}
	sp, err := statePath(stateDir, user)
	if err != nil {
		return nil, "", err
	}
	if _, statErr := os.Stat(sp); statErr == nil {
		return []playwright.BrowserNewContextOptions{{StorageStatePath: &sp}}, sp, nil
	} else if !os.IsNotExist(statErr) {
		return nil, "", fmt.Errorf("browser: stat state file %s: %w", sp, statErr)
	}
	return nil, sp, nil
}

// ensureStateDir creates the state directory (0700 — it holds session
// cookies) if it does not exist yet.
func ensureStateDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("browser: create state dir %s: %w", dir, err)
	}
	return nil
}

// saveStorageState writes state atomically to path with 0600 permissions:
// serialize to a temp file in the same directory, fsync, rename over the
// target. A crash mid-write can never leave a truncated state file, and the
// cookies never sit world-readable.
func saveStorageState(path string, state *playwright.StorageState) error {
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("browser: marshal storage state: %w", err)
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".state-*.tmp")
	if err != nil {
		return fmt.Errorf("browser: create temp state file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once the rename succeeds
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("browser: write temp state file: %w", err)
	}
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return fmt.Errorf("browser: chmod temp state file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("browser: fsync temp state file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("browser: close temp state file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("browser: rename state file into place: %w", err)
	}
	return nil
}
