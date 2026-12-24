package browser

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/famclaw/famclaw/internal/sandboxpath"
	"github.com/playwright-community/playwright-go"
)

// statePath resolves the per-user storage-state file <dir>/<sanitized-user>.json.
// The user name is passed through sandboxpath.SanitizeDirName (strict
// [A-Za-z0-9._-] allowlist, "."/".." rejected) and the result is asserted to
// stay inside dir, so a crafted user name cannot traverse out of the state
// directory. Names the allowlist rejects (spaces, non-ASCII, …) fall back to
// a sha256-based filename so those users still get persistent state instead
// of a permanently failing browser tool. Only an empty user is an error.
func statePath(dir, user string) (string, error) {
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("browser: state dir not configured")
	}
	name, err := sandboxpath.SanitizeDirName(user)
	if err != nil {
		if strings.TrimSpace(user) == "" {
			return "", fmt.Errorf("browser: invalid user %q for state file: %w", user, err)
		}
		sum := sha256.Sum256([]byte(user))
		name = "user-" + hex.EncodeToString(sum[:])[:32]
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
// user's login. A missing (or stat-unreadable) file is not fatal: the
// context is simply created without saved state. A user name that would
// escape the state dir is an error.
func contextStateOptions(stateDir, user string) ([]playwright.BrowserNewContextOptions, string, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, "", nil
	}
	sp, err := statePath(stateDir, user)
	if err != nil {
		return nil, "", err
	}
	if _, statErr := os.Stat(sp); statErr == nil {
		// Only quarantine on evidence the file itself is unusable: an
		// unreadable or non-JSON-parseable state file. Transient NewContext
		// failures (browser disconnected, timeout) must NOT discard the
		// user's saved logins, so quarantine is decided here, not on any
		// NewContext error.
		if verr := validateStateFile(sp); verr != nil {
			log.Printf("[browser] unusable state file %s: %v; quarantining", sp, verr)
			if qerr := quarantineStateFile(sp); qerr != nil {
				log.Printf("[browser] quarantine %s: %v; starting without saved state", sp, qerr)
			}
			return nil, sp, nil
		}
		return []playwright.BrowserNewContextOptions{{StorageStatePath: &sp}}, sp, nil
	} else if !os.IsNotExist(statErr) {
		// Unusable for reasons other than absence (e.g. permission denied):
		// log and continue without saved state rather than aborting session
		// creation; the save on close is best-effort anyway.
		log.Printf("[browser] stat state file %s: %v; starting without saved state", sp, statErr)
	}
	return nil, sp, nil
}

// validateStateFile confirms the saved state file at path can be read and
// parsed as a Playwright StorageState document.
func validateStateFile(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	var state playwright.StorageState
	if err := json.Unmarshal(data, &state); err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	return nil
}

// quarantineStateFile renames an unusable state file aside (suffix
// .corrupt-<nanos>) so the next session starts fresh instead of failing
// permanently for this user. The quarantined file is kept for operator
// inspection; a failed rename is returned to the caller.
func quarantineStateFile(path string) error {
	corrupt := path + ".corrupt-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := os.Rename(path, corrupt); err != nil {
		return fmt.Errorf("rename %s: %w", path, err)
	}
	log.Printf("[browser] quarantined unusable state file %s as %s", path, corrupt)
	return nil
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
	// MkdirAll only applies the mode when it creates the directory; tighten
	// an already-existing (e.g. pre-created 0755) directory so the
	// documented 0700 guarantee holds either way.
	if err := os.Chmod(dir, 0700); err != nil {
		return fmt.Errorf("browser: chmod state dir %s: %w", dir, err)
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
