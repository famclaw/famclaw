package browser

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/playwright-community/playwright-go"
)

// fakeBrowser simulates Playwright NewContext failures: failState rejects
// contexts created from a saved state file (corrupt-state shape),
// failAlways simulates a transient browser error for any context.
type fakeBrowser struct {
	playwright.Browser
	failState  bool
	failAlways bool
}

func (f *fakeBrowser) NewContext(opts ...playwright.BrowserNewContextOptions) (playwright.BrowserContext, error) {
	if f.failAlways {
		return nil, errors.New("browser disconnected")
	}
	if f.failState && len(opts) > 0 && opts[0].StorageStatePath != nil {
		return nil, errors.New("corrupt storage state")
	}
	return &fakeContext{}, nil
}

type fakeContext struct {
	playwright.BrowserContext
}

func (f *fakeContext) NewPage() (playwright.Page, error) {
	return &struct{ playwright.Page }{}, nil
}

func TestStatePath_Confinement(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		user    string
		wantErr bool
		want    string // expected base name when no error and not hashed
		hashed  bool   // expect a sha256-based "user-<hex>.json" fallback name
	}{
		{name: "plain user", user: "anna", want: "anna.json"},
		{name: "dotted user", user: "ann.smith-2_x", want: "ann.smith-2_x.json"},
		{name: "parent traversal", user: "../escape", hashed: true},
		{name: "absolute path", user: "/etc/passwd", hashed: true},
		{name: "dot-dot only", user: "..", hashed: true},
		{name: "dot only", user: ".", hashed: true},
		{name: "nested path", user: "a/b", hashed: true},
		{name: "space in user", user: "an na", hashed: true},
		{name: "non-ASCII user", user: "anna ✓", hashed: true},
		{name: "empty user", user: "", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := statePath(dir, tc.user)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("statePath(%q) = %q, want error", tc.user, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("statePath(%q): unexpected error: %v", tc.user, err)
			}
			base := filepath.Base(got)
			if tc.hashed {
				if !strings.HasPrefix(base, "user-") || !strings.HasSuffix(base, ".json") || len(base) != len("user-")+32+len(".json") {
					t.Errorf("statePath(%q) = %q, want hashed user-<32hex>.json", tc.user, got)
				}
			} else if base != tc.want {
				t.Errorf("statePath(%q) = %q, want base %q", tc.user, got, tc.want)
			}
			// Containment: the resolved path must live inside dir.
			if !strings.HasPrefix(filepath.Clean(got), filepath.Clean(dir)+string(os.PathSeparator)) {
				t.Errorf("statePath(%q) = %q escaped state dir %q", tc.user, got, dir)
			}
		})
	}
}

func TestStatePath_EmptyDir(t *testing.T) {
	if _, err := statePath("", "anna"); err == nil {
		t.Fatal("statePath with empty dir: want error, got nil")
	}
}

func TestEnsureStateDir(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "nested", "state")
	if err := ensureStateDir(dir); err != nil {
		t.Fatalf("ensureStateDir: %v", err)
	}
	st, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat state dir: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0700 {
		t.Errorf("state dir mode = %o, want 700", perm)
	}
	// Idempotent: creating again over an existing dir succeeds.
	if err := ensureStateDir(dir); err != nil {
		t.Fatalf("ensureStateDir (second call): %v", err)
	}
	// An already-existing looser directory is tightened to 0700.
	loose := filepath.Join(base, "preexisting")
	if err := os.MkdirAll(loose, 0755); err != nil {
		t.Fatalf("seed loose dir: %v", err)
	}
	if err := os.Chmod(loose, 0755); err != nil {
		t.Fatalf("chmod loose dir: %v", err)
	}
	if err := ensureStateDir(loose); err != nil {
		t.Fatalf("ensureStateDir (pre-existing 0755): %v", err)
	}
	st, err = os.Stat(loose)
	if err != nil {
		t.Fatalf("stat loose dir: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0700 {
		t.Errorf("pre-existing dir mode = %o, want tightened to 700", perm)
	}
	// Empty dir is a no-op, not an error.
	if err := ensureStateDir(""); err != nil {
		t.Fatalf("ensureStateDir(\"\"): %v", err)
	}
}

func TestSaveStorageState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "anna.json")
	state := &playwright.StorageState{
		Cookies: []playwright.Cookie{{Name: "session", Value: "abc123"}},
	}
	if err := saveStorageState(path, state); err != nil {
		t.Fatalf("saveStorageState: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	if !strings.Contains(string(data), "abc123") {
		t.Errorf("state file content = %q, want it to contain the cookie value", data)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat state file: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0600 {
		t.Errorf("state file mode = %o, want 600", perm)
	}
	// Overwrite: a second save replaces content atomically and keeps 0600.
	state.Cookies[0].Value = "updated"
	if err := saveStorageState(path, state); err != nil {
		t.Fatalf("saveStorageState (overwrite): %v", err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read overwritten state file: %v", err)
	}
	if !strings.Contains(string(data), "updated") || strings.Contains(string(data), "abc123") {
		t.Errorf("overwritten state file content = %q, want the updated cookie value only", data)
	}
	// No temp files left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temp file %q left behind in state dir", e.Name())
		}
	}
}

func TestContextStateOptions(t *testing.T) {
	dir := t.TempDir()
	t.Run("empty state dir is ephemeral", func(t *testing.T) {
		opts, stateFile, err := contextStateOptions("", "anna")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(opts) != 0 || stateFile != "" {
			t.Errorf("got opts=%v stateFile=%q, want none", opts, stateFile)
		}
	})
	t.Run("first run with no state file", func(t *testing.T) {
		opts, stateFile, err := contextStateOptions(dir, "anna")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(opts) != 0 {
			t.Errorf("first run: got opts=%v, want none (no StorageStatePath)", opts)
		}
		want := filepath.Join(dir, "anna.json")
		if stateFile != want {
			t.Errorf("stateFile = %q, want %q (the file to save to on close)", stateFile, want)
		}
	})
	t.Run("existing state file is loaded", func(t *testing.T) {
		state := &playwright.StorageState{Cookies: []playwright.Cookie{{Name: "session", Value: "xyz"}}}
		if err := saveStorageState(filepath.Join(dir, "bob.json"), state); err != nil {
			t.Fatalf("seed state file: %v", err)
		}
		opts, stateFile, err := contextStateOptions(dir, "bob")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(opts) != 1 || opts[0].StorageStatePath == nil {
			t.Fatalf("got opts=%v, want one option carrying StorageStatePath", opts)
		}
		if *opts[0].StorageStatePath != filepath.Join(dir, "bob.json") {
			t.Errorf("StorageStatePath = %q, want %q", *opts[0].StorageStatePath, filepath.Join(dir, "bob.json"))
		}
		if stateFile != filepath.Join(dir, "bob.json") {
			t.Errorf("stateFile = %q, want the same path", stateFile)
		}
	})
	t.Run("traversal user falls back to hashed filename", func(t *testing.T) {
		_, stateFile, err := contextStateOptions(dir, "../escape")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		base := filepath.Base(stateFile)
		if !strings.HasPrefix(base, "user-") || !strings.HasSuffix(base, ".json") {
			t.Errorf("stateFile = %q, want hashed user-<hex>.json inside the state dir", stateFile)
		}
	})
	t.Run("stat error other than NotExist falls back without saved state", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "blocker")
		if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
			t.Fatalf("seed blocker file: %v", err)
		}
		// stateDir is a regular file, so stat(<stateDir>/anna.json) fails
		// with ENOTDIR — not fatal, just no saved state.
		opts, stateFile, err := contextStateOptions(blocker, "anna")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(opts) != 0 {
			t.Errorf("got opts=%v, want none (fall back to empty context)", opts)
		}
		if stateFile == "" {
			t.Error("stateFile = \"\", want the path so a fresh state can be saved on close")
		}
	})
}

func TestQuarantineStateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "anna.json")
	if err := os.WriteFile(path, []byte("corrupt"), 0600); err != nil {
		t.Fatalf("seed state file: %v", err)
	}
	if err := quarantineStateFile(path); err != nil {
		t.Fatalf("quarantineStateFile: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("original state file still exists after quarantine (stat err = %v)", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "anna.json.corrupt-") {
		t.Errorf("dir entries = %v, want one .corrupt-* quarantined file", entries)
	}
}

func TestGetOrCreateSession_CorruptStateFileRecovers(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "anna.json")
	if err := os.WriteFile(bad, []byte("{{{not json"), 0600); err != nil {
		t.Fatalf("seed corrupt state file: %v", err)
	}
	// failState proves the corrupt file is quarantined before NewContext:
	// with it bypassed, no StorageStatePath is ever handed to Playwright.
	p := &Pool{
		cfg:      Config{StateDir: dir},
		browser:  &fakeBrowser{failState: true},
		sessions: make(map[string]*userSession),
	}
	sess, err := p.getOrCreateSession("anna")
	if err != nil {
		t.Fatalf("getOrCreateSession: %v", err)
	}
	if _, err := os.Stat(bad); !os.IsNotExist(err) {
		t.Errorf("corrupt state file not removed (stat err = %v)", err)
	}
	if sess.statePath != bad {
		t.Errorf("statePath = %q, want %q so a fresh state saves on close", sess.statePath, bad)
	}
}

func TestGetOrCreateSession_TransientNewContextFailureKeepsState(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "anna.json")
	state := &playwright.StorageState{Cookies: []playwright.Cookie{{Name: "session", Value: "keepme"}}}
	if err := saveStorageState(good, state); err != nil {
		t.Fatalf("seed state file: %v", err)
	}
	p := &Pool{
		cfg:      Config{StateDir: dir},
		browser:  &fakeBrowser{failAlways: true},
		sessions: make(map[string]*userSession),
	}
	if _, err := p.getOrCreateSession("anna"); err == nil {
		t.Fatal("want error from transient NewContext failure, got nil")
	}
	// A transient browser error must not quarantine the healthy state file.
	if _, err := os.Stat(good); err != nil {
		t.Errorf("healthy state file was lost on transient failure: %v", err)
	}
}
