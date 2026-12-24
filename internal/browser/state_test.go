package browser

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/playwright-community/playwright-go"
)

func TestStatePath_Confinement(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		user    string
		wantErr bool
		want    string // expected base name when no error
	}{
		{name: "plain user", user: "anna", want: "anna.json"},
		{name: "dotted user", user: "ann.smith-2_x", want: "ann.smith-2_x.json"},
		{name: "parent traversal", user: "../escape", wantErr: true},
		{name: "absolute path", user: "/etc/passwd", wantErr: true},
		{name: "dot-dot only", user: "..", wantErr: true},
		{name: "dot only", user: ".", wantErr: true},
		{name: "nested path", user: "a/b", wantErr: true},
		{name: "empty user", user: "", wantErr: true},
		{name: "space in user", user: "an na", wantErr: true},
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
			if filepath.Base(got) != tc.want {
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
	t.Run("traversal user rejected", func(t *testing.T) {
		if _, _, err := contextStateOptions(dir, "../escape"); err == nil {
			t.Fatal("want error for traversal user name, got nil")
		}
	})
}
