package skillbridge

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
)

func TestRegistryReload_RoleEnablement(t *testing.T) {
	dirA := t.TempDir()
	writeResolverSkill(t, dirA, "alpha")
	writeResolverSkill(t, dirA, "beta")

	tests := []struct {
		name           string
		roleEnablement map[string][]string
		role           string
		want           []string
	}{
		{
			name:           "tighten role visibility",
			roleEnablement: map[string][]string{"child": {"beta"}},
			role:           "child",
			want:           []string{"beta"},
		},
		{
			name:           "loosen to nil grants unrestricted access",
			roleEnablement: nil,
			role:           "child",
			want:           []string{"alpha", "beta"},
		},
		{
			name:           "explicit empty list hides every skill for the role",
			roleEnablement: map[string][]string{"child": {}},
			role:           "child",
			want:           nil,
		},
		{
			name:           "unrestricted role keeps the full inventory",
			roleEnablement: map[string][]string{"child": {"beta"}},
			role:           "parent",
			want:           []string{"alpha", "beta"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewRegistry(dirA, nil, InstallConfig{}, map[string][]string{"child": {"alpha"}})
			if err := reg.Reload(dirA, tc.roleEnablement, InstallConfig{}); err != nil {
				t.Fatalf("Reload: %v", err)
			}
			skills, err := reg.ListForRole(tc.role)
			if err != nil {
				t.Fatalf("ListForRole(%q): %v", tc.role, err)
			}
			got := skillNames(skills)
			if len(got) != len(tc.want) {
				t.Fatalf("resolved %d skills %v, want %d %v", len(got), got, len(tc.want), tc.want)
			}
			for _, name := range tc.want {
				if !got[name] {
					t.Errorf("skill %q missing from resolved inventory %v", name, got)
				}
			}
		})
	}
}

func TestRegistryReload_DirSwap(t *testing.T) {
	dirA := t.TempDir()
	writeResolverSkill(t, dirA, "alpha")
	dirB := t.TempDir()
	writeResolverSkill(t, dirB, "beta")

	reg := NewRegistry(dirA, nil, InstallConfig{}, nil)
	if err := reg.Reload(dirB, nil, InstallConfig{}); err != nil {
		t.Fatalf("Reload to new dir: %v", err)
	}
	skills, err := reg.List()
	if err != nil {
		t.Fatalf("List after swap: %v", err)
	}
	got := skillNames(skills)
	if len(got) != 1 || !got["beta"] {
		t.Fatalf("resolved %v, want [beta]", got)
	}
}

func TestRegistryReload_EmptyDirKeepsRoot(t *testing.T) {
	dirA := t.TempDir()
	writeResolverSkill(t, dirA, "alpha")
	reg := NewRegistry(dirA, nil, InstallConfig{}, nil)

	if err := reg.Reload("", nil, InstallConfig{}); err != nil {
		t.Fatalf("Reload with empty dir: %v", err)
	}
	skills, err := reg.List()
	if err != nil {
		t.Fatalf("List after empty-dir reload: %v", err)
	}
	got := skillNames(skills)
	if len(got) != 1 || !got["alpha"] {
		t.Fatalf("resolved %v, want [alpha]", got)
	}
}

// TestRegistryReload_RejectsUnreadableDir pins the fail-safe: a new root that
// exists but cannot be read is rejected BEFORE the swap, so the reload fails
// loudly instead of silently emptying the inventory.
func TestRegistryReload_RejectsUnreadableDir(t *testing.T) {
	dirA := t.TempDir()
	writeResolverSkill(t, dirA, "alpha")
	reg := NewRegistry(dirA, nil, InstallConfig{}, nil)

	bad := filepath.Join(t.TempDir(), "notadir")
	if err := os.WriteFile(bad, []byte("x"), 0o644); err != nil {
		t.Fatalf("seeding bad dir: %v", err)
	}
	if err := reg.Reload(bad, nil, InstallConfig{}); err == nil {
		t.Fatal("expected Reload to reject an unreadable dir")
	}
	skills, err := reg.List()
	if err != nil {
		t.Fatalf("List after rejected reload: %v", err)
	}
	got := skillNames(skills)
	if len(got) != 1 || !got["alpha"] {
		t.Fatalf("inventory changed after rejected reload: %v, want [alpha]", got)
	}
}

// TestRegistryReload_NonexistentDirAllowed pins that a dir which will be
// created later (first Install MkdirAlls it) does not fail the reload.
func TestRegistryReload_NonexistentDirAllowed(t *testing.T) {
	reg := NewRegistry(t.TempDir(), nil, InstallConfig{}, nil)
	future := filepath.Join(t.TempDir(), "later")
	if err := reg.Reload(future, nil, InstallConfig{}); err != nil {
		t.Fatalf("Reload to nonexistent dir: %v", err)
	}
}

func TestReloadReloader_Adapter(t *testing.T) {
	dirA := t.TempDir()
	writeResolverSkill(t, dirA, "alpha")
	dirB := t.TempDir()
	writeResolverSkill(t, dirB, "beta")
	reg := NewRegistry(dirA, nil, InstallConfig{}, map[string][]string{"child": {"alpha"}})

	newCfg := &config.Config{
		Skills: config.SkillsConfig{
			Dir:            dirB,
			RoleEnablement: map[string][]string{"child": {"beta"}},
		},
		SecCheck: config.SecCheckConfig{
			Enabled:      true,
			AutoSecCheck: true,
			BlockOnFail:  true,
			Paranoia:     "strict",
		},
	}
	if err := (ReloadReloader{Registry: reg}).ReloadConfig(newCfg); err != nil {
		t.Fatalf("ReloadConfig: %v", err)
	}

	skills, err := reg.ListForRole("child")
	if err != nil {
		t.Fatalf("ListForRole: %v", err)
	}
	got := skillNames(skills)
	if len(got) != 1 || !got["beta"] {
		t.Fatalf("resolved %v, want [beta]", got)
	}

	install := reg.installSnapshot()
	if !install.Enabled || !install.AutoSecCheck || !install.BlockOnFail || install.Paranoia != "strict" {
		t.Errorf("install gate not swapped: %+v", install)
	}
}

// TestRegistryReload_ConcurrentReaders is the -race guard: chat goroutines
// resolving the inventory while a config reload swaps dir/enablement must
// neither race nor serve skills outside the configured roots.
func TestRegistryReload_ConcurrentReaders(t *testing.T) {
	dirA := t.TempDir()
	writeResolverSkill(t, dirA, "alpha")
	writeResolverSkill(t, dirA, "beta")
	dirB := t.TempDir()
	writeResolverSkill(t, dirB, "beta")
	reg := NewRegistry(dirA, nil, InstallConfig{}, map[string][]string{"child": {"alpha"}})

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				skills, err := reg.ListForRole("child")
				if err != nil {
					t.Errorf("ListForRole: %v", err)
					return
				}
				for _, s := range skills {
					if s.Name != "alpha" && s.Name != "beta" {
						t.Errorf("unexpected skill %q in resolved inventory", s.Name)
						return
					}
				}
			}
		}()
	}

	for i := 0; i < 200; i++ {
		dir, re := dirA, map[string][]string{"child": {"alpha"}}
		if i%2 == 1 {
			dir, re = dirB, map[string][]string{"child": {"beta"}}
		}
		if err := reg.Reload(dir, re, InstallConfig{}); err != nil {
			t.Errorf("reload %d: %v", i, err)
			break
		}
	}
	close(stop)
	wg.Wait()

	if err := reg.Reload(dirB, map[string][]string{"child": {"beta"}}, InstallConfig{}); err != nil {
		t.Fatalf("final reload: %v", err)
	}
	skills, err := reg.ListForRole("child")
	if err != nil {
		t.Fatalf("final ListForRole: %v", err)
	}
	got := skillNames(skills)
	if len(got) != 1 || !got["beta"] {
		t.Fatalf("final resolved %v, want [beta]", got)
	}
}
