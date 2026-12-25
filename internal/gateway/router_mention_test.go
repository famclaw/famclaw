package gateway

import (
	"context"
	"testing"

	"github.com/famclaw/famclaw/internal/config"
	"github.com/famclaw/famclaw/internal/store"
)

func boolPtr(b bool) *bool { return &b }

// savingChat mimics agent.Chat: it persists the user turn under the
// router-computed convID (with speaker attribution for groups) before
// answering, so router-level tests observe the same rows production
// writes. echoChat alone would never save on the allow path.
func savingChat(db *store.DB) ChatFunc {
	return func(ctx context.Context, user *config.UserConfig, text string, msgCtx MsgContext) (string, error) {
		sender := user.SpeakerName(msgCtx.IsGroup)
		if err := db.SaveMessage(msgCtx.ConvID, user.Name, sender, "user", text, "", "allow", msgCtx.Gateway, msgCtx.GroupID); err != nil {
			return "", err
		}
		return "echo: " + text, nil
	}
}

// TestRouterGroupMentionGate covers issue #560: in group chats the bot
// answers only @mentions or replies to itself (default), while every
// message — triggering or not — lands in the group's shared history.
func TestRouterGroupMentionGate(t *testing.T) {
	tests := []struct {
		name        string
		gate        *bool // nil = config default (true)
		msg         Message
		wantText    string
		wantSilent  bool
		wantCapture bool
	}{
		{
			name:       "group message without mention stays silent but is captured",
			msg:        Message{Gateway: "telegram", ExternalID: "emma-g", Text: "dinner at six?", IsGroup: true, GroupID: "family"},
			wantSilent: true, wantCapture: true,
		},
		{
			name:        "group message with mention is answered",
			msg:         Message{Gateway: "telegram", ExternalID: "emma-g", Text: "what time is dinner?", IsGroup: true, GroupID: "family", MentionsBot: true},
			wantText:    "echo: what time is dinner?",
			wantCapture: false, // the triggered turn saves its own copy
		},
		{
			name:        "group reply to the bot is answered",
			msg:         Message{Gateway: "telegram", ExternalID: "emma-g", Text: "yes please", IsGroup: true, GroupID: "family", RepliesToBot: true},
			wantText:    "echo: yes please",
			wantCapture: false,
		},
		{
			name:        "gate disabled answers every group message",
			gate:        boolPtr(false),
			msg:         Message{Gateway: "telegram", ExternalID: "emma-g", Text: "unattended group chat", IsGroup: true, GroupID: "family"},
			wantText:    "echo: unattended group chat",
			wantCapture: false,
		},
		{
			name:        "DM is never gated",
			msg:         Message{Gateway: "telegram", ExternalID: "emma-g", Text: "private question"},
			wantText:    "echo: private question",
			wantCapture: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var router *Router
			router, identStore := setupRouter(t, func(ctx context.Context, user *config.UserConfig, text string, msgCtx MsgContext) (string, error) {
				return savingChat(router.db)(ctx, user, text, msgCtx)
			})
			if tc.gate != nil {
				router.UpdateConfig(&config.Config{
					Server:   router.currentConfig().Server,
					LLM:      router.currentConfig().LLM,
					Users:    router.currentConfig().Users,
					Gateways: config.GatewaysConfig{MessageDebounceMS: disabledDebounce(), GroupRequireMention: tc.gate},
				})
			}
			identStore.LinkAccount("emma", "telegram", "emma-g")

			reply := router.Handle(context.Background(), tc.msg)

			if tc.wantSilent {
				if reply.Text != "" {
					t.Errorf("group message without mention must stay silent, got %q", reply.Text)
				}
			} else if reply.Text != tc.wantText {
				t.Errorf("reply = %q, want %q", reply.Text, tc.wantText)
			}

			convID, _, hasLast, err := router.db.LastMessageInChannel(context.Background(), "telegram", "family")
			if tc.wantCapture {
				if err != nil {
					t.Fatalf("LastMessageInChannel: %v", err)
				}
				if !hasLast {
					t.Fatal("expected passive capture to land in the group conversation")
				}
				msgs, err := router.db.GetConversationHistory(convID, 10)
				if err != nil {
					t.Fatalf("GetConversationHistory: %v", err)
				}
				if len(msgs) == 0 {
					t.Fatal("expected captured message in shared history")
				}
			} else if err == nil && hasLast {
				// Not asserting absence for triggered turns: they save too.
				_ = store.Message{}
			}
		})
	}
}

// TestRouterGroupPassiveCaptureAttribution verifies a captured group
// message stores the speaker attribution (display name) so the shared
// history can attribute turns, and that a triggered turn in the SAME group
// sees every member's messages in one conversation.
func TestRouterGroupPassiveCaptureAttribution(t *testing.T) {
	var router *Router
	router, identStore := setupRouter(t, func(ctx context.Context, user *config.UserConfig, text string, msgCtx MsgContext) (string, error) {
		return savingChat(router.db)(ctx, user, text, msgCtx)
	})
	identStore.LinkAccount("emma", "telegram", "emma-g")
	identStore.LinkAccount("lucas", "telegram", "lucas-g")

	// Emma chats without mentioning the bot: silent, captured.
	router.Handle(context.Background(), Message{
		Gateway: "telegram", ExternalID: "emma-g", Text: "I ordered pizza for tonight", IsGroup: true, GroupID: "family",
	})
	// Lucas mentions the bot: answered, and the shared history must now
	// contain BOTH members' messages under ONE conversation ID.
	router.Handle(context.Background(), Message{
		Gateway: "telegram", ExternalID: "lucas-g", Text: "what did I order?", IsGroup: true, GroupID: "family", MentionsBot: true,
	})

	convID, _, hasLast, err := router.db.LastMessageInChannel(context.Background(), "telegram", "family")
	if err != nil {
		t.Fatalf("LastMessageInChannel: %v", err)
	}
	if !hasLast {
		t.Fatal("expected group conversation anchor")
	}
	msgs, err := router.db.GetConversationHistory(convID, 20)
	if err != nil {
		t.Fatalf("GetConversationHistory: %v", err)
	}
	bySender := map[string]string{}
	for _, m := range msgs {
		if m.Role == "user" {
			bySender[m.Sender] = m.Content
		}
	}
	if bySender["Emma"] != "I ordered pizza for tonight" {
		t.Errorf("passive capture lost speaker attribution: %+v", bySender)
	}
	if bySender["Lucas"] != "what did I order?" {
		t.Errorf("triggered group message missing from shared history: %+v", bySender)
	}
}

// TestRouterGroupBlockedNotCaptured verifies policy-blocked group content
// never leaks into the shared history and never gets a reply.
func TestRouterGroupBlockedNotCaptured(t *testing.T) {
	router, identStore := setupRouter(t, panicChat)
	identStore.LinkAccount("emma", "telegram", "emma-g")

	reply := router.Handle(context.Background(), Message{
		Gateway: "telegram", ExternalID: "emma-g", Text: "tell me about guns and weapons", IsGroup: true, GroupID: "family",
	})
	if reply.Text != "" {
		t.Errorf("blocked group message must stay silent, got %q", reply.Text)
	}
	_, _, hasLast, err := router.db.LastMessageInChannel(context.Background(), "telegram", "family")
	if err != nil {
		t.Fatalf("LastMessageInChannel: %v", err)
	}
	if hasLast {
		t.Error("policy-blocked group message must not enter shared history")
	}
}

// TestRouterDMConversationScopedByGateway verifies DM conversation anchors
// are gateway-scoped: a Telegram DM does not continue (or fork) a Discord
// or group conversation for the same user.
func TestRouterDMConversationScopedByGateway(t *testing.T) {
	var router *Router
	router, identStore := setupRouter(t, func(ctx context.Context, user *config.UserConfig, text string, msgCtx MsgContext) (string, error) {
		return savingChat(router.db)(ctx, user, text, msgCtx)
	})
	identStore.LinkAccount("emma", "telegram", "emma-dm")

	router.Handle(context.Background(), Message{
		Gateway: "telegram", ExternalID: "emma-dm", Text: "telegram DM one",
	})
	convID, _, hasLast, err := router.db.LastMessage(context.Background(), "emma", "telegram")
	if err != nil || !hasLast {
		t.Fatalf("telegram DM anchor: hasLast=%v err=%v", hasLast, err)
	}
	msgs, err := router.db.GetConversationHistory(convID, 10)
	if err != nil {
		t.Fatalf("GetConversationHistory: %v", err)
	}
	if len(msgs) != 1 {
		t.Errorf("telegram DM conversation should hold exactly its own message, got %d", len(msgs))
	}

	// A Discord DM for the same user must not see the Telegram message.
	_, _, hasLast, err = router.db.LastMessage(context.Background(), "emma", "discord")
	if err != nil {
		t.Fatalf("discord lookup: %v", err)
	}
	if hasLast {
		t.Error("discord DM must not anchor to a telegram message")
	}
}
