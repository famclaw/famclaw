package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/famclaw/famclaw/internal/classifier"
	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/gateway"
	"github.com/famclaw/famclaw/internal/policy"
	"github.com/famclaw/famclaw/internal/store"
)

// TestBuildMessagesSpeakerAttribution covers issue #560: in a shared group
// conversation every user-role message renders as "Speaker: content" so
// the model can attribute turns, while DM rows (empty sender) render
// byte-identically.
func TestBuildMessagesSpeakerAttribution(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "speaker.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := db.SaveMessage("conv-group", "emma", "Emma", "user", "I ordered pizza for tonight", "", "", "telegram", "family"); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMessage("conv-group", "lucas", "Lucas", "user", "what did I order?", "", "", "telegram", "family"); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveMessage("conv-group", "parent", "Parent", "user", "thanks!", "", "", "telegram", "family"); err != nil {
		t.Fatal(err)
	}

	cfg := staleSearchTestCfg("")
	cfg.Users[0] = config.UserConfig{Name: "parent", DisplayName: "Parent", Role: "parent"}
	ev, err := policy.NewEvaluator("", "", "")
	if err != nil {
		t.Fatalf("policy.NewEvaluator: %v", err)
	}
	a, err := NewAgent(&cfg.Users[0], cfg, nil, ev, classifier.New(), db, AgentDeps{
		MsgContext: gateway.MsgContext{ConvID: "conv-group", IsGroup: true, GroupID: "family"},
	})
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	history, _ := db.GetConversationHistory("conv-group", 20)
	msgs := a.buildMessages(context.Background(), history, nil, "thanks!", nil, nil)

	want := []string{"Emma: I ordered pizza for tonight", "Lucas: what did I order?", "Parent: thanks!"}
	joined := ""
	for _, m := range msgs {
		joined += m.Content + "\n"
	}
	for _, w := range want {
		if !strings.Contains(joined, w+"\n") {
			t.Errorf("missing attributed message %q in:\n%s", w, joined)
		}
	}

	// DM rows carry no sender: rendering is byte-identical.
	if got := withSpeakerPrefix("", "plain question"); got != "plain question" {
		t.Errorf("DM rendering changed: %q", got)
	}
	if got := withSpeakerPrefix("Emma", "group question"); got != "Emma: group question" {
		t.Errorf("group rendering = %q", got)
	}
}

// TestCarryoverBlockKeepsSpeakerAttribution covers the review finding that
// carried-over rows lost speaker attribution after a conversation rollover.
func TestCarryoverBlockKeepsSpeakerAttribution(t *testing.T) {
	carryover := []*store.Message{
		{Role: "user", Sender: "Emma", Content: "what links did you find last night"},
		{Role: "assistant", Content: "I found three links"},
	}
	blk := renderCarryoverContext(carryover)
	if !strings.Contains(blk, "user: Emma: what links did you find last night") {
		t.Errorf("carryover block lost speaker attribution:\n%s", blk)
	}
	if !strings.Contains(blk, "assistant: I found three links") {
		t.Errorf("assistant carryover row changed:\n%s", blk)
	}
}
