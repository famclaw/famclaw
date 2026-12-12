package skillbridge

import (
	"os"
	"path/filepath"
	"testing"
)

// writeResolverSkill lays a SKILL.md on disk exactly the way a completed
// `skill install` leaves the registry root.
func writeResolverSkill(t *testing.T, dir, name string) {
	t.Helper()
	skillDir := filepath.Join(dir, name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("creating skill dir %s: %v", skillDir, err)
	}
	content := "---\nname: " + name + "\ndescription: Test skill " + name + " for resolver wiring\nversion: \"1.0\"\n---\nDo the " + name + " thing.\n"
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("writing SKILL.md for %s: %v", name, err)
	}
}

// TestRegistryResolverFor pins the FAC-42 invariant: the per-message skill
// resolver reflects runtime disk mutations (install/enable/disable) and
// role-specific enablement, so the prompt inventory never diverges from the
// registry until restart.
func TestRegistryResolverFor(t *testing.T) {
	tests := []struct {
		name           string
		roleEnablement map[string][]string
		role           string
		preinstall     []string
		mutate         func(t *testing.T, dir string, reg *Registry)
		want           []string
	}{
		{
			name:       "pre-installed enabled skill is resolved",
			preinstall: []string{"alpha"},
			want:       []string{"alpha"},
		},
		{
			name:       "runtime install appears on the next resolve",
			preinstall: []string{"alpha"},
			mutate: func(t *testing.T, dir string, _ *Registry) {
				writeResolverSkill(t, dir, "beta")
			},
			want: []string{"alpha", "beta"},
		},
		{
			name:       "runtime disable hides the skill",
			preinstall: []string{"alpha", "beta"},
			mutate: func(t *testing.T, _ string, reg *Registry) {
				if err := reg.Disable("alpha"); err != nil {
					t.Fatalf("disabling alpha: %v", err)
				}
			},
			want: []string{"beta"},
		},
		{
			name:       "re-enable restores the skill",
			preinstall: []string{"alpha"},
			mutate: func(t *testing.T, _ string, reg *Registry) {
				if err := reg.Disable("alpha"); err != nil {
					t.Fatalf("disabling alpha: %v", err)
				}
				if err := reg.Enable("alpha"); err != nil {
					t.Fatalf("enabling alpha: %v", err)
				}
			},
			want: []string{"alpha"},
		},
		{
			name:           "role restriction hides skills not enabled for the role",
			roleEnablement: map[string][]string{"child": {"beta"}},
			role:           "child",
			preinstall:     []string{"alpha", "beta"},
			want:           []string{"beta"},
		},
		{
			name:           "role restriction exposes the enabled skill",
			roleEnablement: map[string][]string{"child": {"alpha"}},
			role:           "child",
			preinstall:     []string{"alpha"},
			want:           []string{"alpha"},
		},
		{
			name:           "unrestricted role keeps the full inventory",
			roleEnablement: map[string][]string{"child": {"beta"}},
			role:           "parent",
			preinstall:     []string{"alpha", "beta"},
			want:           []string{"alpha", "beta"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, name := range tc.preinstall {
				writeResolverSkill(t, dir, name)
			}
			reg := NewRegistry(dir, nil, InstallConfig{}, tc.roleEnablement)
			if tc.mutate != nil {
				tc.mutate(t, dir, reg)
			}

			got := reg.ResolverFor(tc.role)()
			present := skillNames(got)
			if len(present) != len(tc.want) {
				t.Fatalf("resolved %d skills %v, want %d %v", len(present), present, len(tc.want), tc.want)
			}
			for _, name := range tc.want {
				if !present[name] {
					t.Errorf("skill %q missing from resolved inventory %v", name, present)
				}
			}
		})
	}
}

// TestRegistryResolverForReadError pins the fail-safe: an unreadable skills
// dir degrades to "no skills advertised" (nil) instead of serving a stale
// inventory or panicking.
func TestRegistryResolverForReadError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "skills")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "probe"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(dir, nil, InstallConfig{}, nil)

	// Break the registry root: ReadDir now fails with a non-ENOENT error.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := reg.ResolverFor("parent")(); got != nil {
		t.Errorf("resolver on unreadable dir = %v, want nil (fail-safe, no stale inventory)", got)
	}
}

// TestRegistryResolverForNilRegistry pins that an unwired registry (nil
// receiver — e.g. Server literals in tests that never serve chat) yields a
// resolver returning nil instead of panicking.
func TestRegistryResolverForNilRegistry(t *testing.T) {
	var reg *Registry
	if got := reg.ResolverFor("parent")(); got != nil {
		t.Errorf("resolver on nil registry = %v, want nil", got)
	}
}
