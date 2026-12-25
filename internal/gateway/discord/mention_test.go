package discord

import "testing"

func TestMentionsBotDiscord(t *testing.T) {
	tests := []struct {
		name    string
		content string
		botID   string
		want    bool
	}{
		{name: "mention token", content: "<@123> what time is dinner?", botID: "123", want: true},
		{name: "legacy nickname token", content: "<@!123> ping", botID: "123", want: true},
		{name: "other bot mention does not match", content: "<@456> ping", botID: "123", want: false},
		{name: "no bot ID configured", content: "<@123> ping", botID: "", want: false},
		{name: "absent", content: "what time is dinner?", botID: "123", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := mentionsBot(tc.content, tc.botID); got != tc.want {
				t.Errorf("mentionsBot(%q, %q) = %v", tc.content, tc.botID, got)
			}
		})
	}
}

func TestStripBotMentionsDiscord(t *testing.T) {
	tests := []struct {
		name    string
		content string
		botID   string
		want    string
	}{
		{name: "leading token stripped", content: "<@123> what time is dinner?", botID: "123", want: "what time is dinner?"},
		{name: "legacy token stripped", content: "<@!123> ping", botID: "123", want: "ping"},
		{name: "multiple tokens stripped", content: "<@123> hey <@123> ping", botID: "123", want: "hey ping"},
		{name: "no bot ID leaves content", content: "<@123> ping", botID: "", want: "<@123> ping"},
		{name: "internal indentation preserved", content: "<@123> paste:\n    indented code", botID: "123", want: "paste:\n    indented code"},
		{name: "space runs away from token preserved", content: "<@123> a  b", botID: "123", want: "a  b"},
		{name: "text without mention untouched", content: "look at this  table", botID: "123", want: "look at this  table"},
		{name: "mention-only message keeps original content", content: "<@123>", botID: "123", want: "<@123>"},
		{name: "legacy mention-only keeps original content", content: "<@!123>", botID: "123", want: "<@!123>"},
		{name: "multiple mention-only tokens keep original content", content: "<@123> <@123>", botID: "123", want: "<@123> <@123>"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripBotMentions(tc.content, tc.botID); got != tc.want {
				t.Errorf("stripBotMentions(%q, %q) = %q, want %q", tc.content, tc.botID, got, tc.want)
			}
		})
	}
}
