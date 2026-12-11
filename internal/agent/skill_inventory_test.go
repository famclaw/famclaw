package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/classifier"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/llm"
	"github.com/famclaw/famclaw/internal/policy"
	"github.com/famclaw/famclaw/internal/skillbridge"
	"github.com/famclaw/famclaw/internal/store"
)

// writeSkillFixture lays a SKILL.md on disk exactly the way a completed
// `skill install` leaves the registry root: a directory named after the
// skill holding a parsed frontmatter file.
func writeSkillFixture(t *testing.T, dir, name string) {
	t.Helper()
	skillDir := filepath.Join(dir, name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("creating skill dir %s: %v", skillDir, err)
	}
	content := fmt.Sprintf("---\nname: %s\ndescription: Test skill %s for inventory wiring\nversion: \"1.0\"\n---\nDo the %s thing.\n", name, name, name)
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("writing SKILL.md for %s: %v", name, err)
	}
}

// inventoryTestAgent builds an Agent wired exactly like the production chat
// paths (cmd/famclaw/main.go chatFn, internal/web ws handler): a registry on
// disk, a scripted offline LLM that records every prompt it receives, and a
// parent user. skills is the per-message inventory resolver handed to the
// agent — the point of the tests below is WHAT that resolver must keep
// reflecting.
func inventoryTestAgent(t *testing.T, db *store.DB, user *config.UserConfig, mock *staleSearchChatter, skills func() []*skillbridge.Skill) *Agent {
	t.Helper()
	ev, err := policy.NewEvaluator("", "", "")
	if err != nil {
		t.Fatalf("policy.NewEvaluator: %v", err)
	}
	cfg := &config.Config{
		LLM:   config.LLMConfig{Temperature: 0.7, MaxResponseTokens: 200, MaxContextTokens: 8000},
		Users: []config.UserConfig{*user},
	}
	a, err := NewAgent(user, cfg, mock, ev, classifier.New(), db, AgentDeps{
		MsgContext: gateway.MsgContext{ConvID: "fac42-conv"},
		Skills:     skills,
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}
	return a
}

// TestSkillInventoryReflectsRuntimeMutations is the offline FAC-42 repro: the
// 2026-11-29 butler incident answered "what skills do you have?" from an
// inventory frozen before the runtime installs existed. Production wiring
// snapshotted the enabled list ONCE at startup and froze it into the chat
// closure / web agent; runtime `skill install|enable|disable` mutations only
// touch disk, so the prompt inventory diverged from the registry until
// restart. The invariant pinned here: the skill inventory presented in the
// system prompt is resolved fresh from the registry per message, so a skill
// installed, disabled, or re-enabled at runtime is reflected on the very next
// turn.
func TestSkillInventoryReflectsRuntimeMutations(t *testing.T) {
	tests := []struct {
		name          string
		mutate        func(t *testing.T, skillsDir string, reg *skillbridge.Registry)
		wantInTurn2   []string
		wantNotInTurn []string
	}{
		{
			name: "runtime install is advertised on the next turn",
			mutate: func(t *testing.T, dir string, _ *skillbridge.Registry) {
				writeSkillFixture(t, dir, "beta-skill")
			},
			wantInTurn2: []string{"alpha-skill", "beta-skill"},
		},
		{
			name: "runtime disable removes the skill from the next turn",
			mutate: func(t *testing.T, _ string, reg *skillbridge.Registry) {
				if err := reg.Disable("alpha-skill"); err != nil {
					t.Fatalf("disabling alpha-skill: %v", err)
				}
			},
			wantNotInTurn: []string{"alpha-skill"},
		},
		{
			name: "re-enable restores the skill on the next turn",
			mutate: func(t *testing.T, _ string, reg *skillbridge.Registry) {
				if err := reg.Disable("alpha-skill"); err != nil {
					t.Fatalf("disabling alpha-skill: %v", err)
				}
				if err := reg.Enable("alpha-skill"); err != nil {
					t.Fatalf("enabling alpha-skill: %v", err)
				}
			},
			wantInTurn2: []string{"alpha-skill"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			skillsDir := t.TempDir()
			writeSkillFixture(t, skillsDir, "alpha-skill")
			reg := skillbridge.NewRegistry(skillsDir, nil, skillbridge.InstallConfig{}, nil)

			db, err := store.Open(filepath.Join(t.TempDir(), "skill-inventory.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })

			mock := &staleSearchChatter{script: []*llm.Message{
				{Role: "assistant", Content: "turn-1 answer"},
				{Role: "assistant", Content: "turn-2 answer"},
			}}
			a := inventoryTestAgent(t, db, &config.UserConfig{Name: "parent", Role: "parent"}, mock, reg.ResolverFor("parent"))

			if _, err := a.Chat(context.Background(), "What skills do you have?", nil); err != nil {
				t.Fatalf("turn 1: %v", err)
			}
			if len(mock.recorded) != 1 {
				t.Fatalf("recorded LLM inputs = %d, want 1", len(mock.recorded))
			}
			if sys := firstSystemPrompt(mock.recorded[0]); !strings.Contains(sys, "alpha-skill") {
				t.Errorf("turn 1 system prompt lacks the pre-installed skill alpha-skill:\n%s", sys)
			}

			// Runtime mutation: a parent installs/disables/re-enables a skill
			// from chat ("skill install beta-skill") or the dashboard. Only
			// disk changes.
			tc.mutate(t, skillsDir, reg)

			if _, err := a.Chat(context.Background(), "What skills do you have now?", nil); err != nil {
				t.Fatalf("turn 2: %v", err)
			}
			if len(mock.recorded) != 2 {
				t.Fatalf("recorded LLM inputs = %d, want 2", len(mock.recorded))
			}
			sys := firstSystemPrompt(mock.recorded[1])
			for _, want := range tc.wantInTurn2 {
				if !strings.Contains(sys, want) {
					t.Errorf("FAC-42: turn-2 system prompt lacks %q (stale inventory):\n%s", want, sys)
				}
			}
			for _, absent := range tc.wantNotInTurn {
				if strings.Contains(sys, absent) {
					t.Errorf("FAC-42: turn-2 system prompt still advertises %q:\n%s", absent, sys)
				}
			}
		})
	}
}
