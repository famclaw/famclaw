package telegram

import "testing"

func TestPlainTextMentionsBot(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		username string
		want     bool
	}{
		{name: "plain token", text: "@fambot what time is dinner?", username: "fambot", want: true},
		{name: "case-insensitive", text: "@FAMBOT ping", username: "fambot", want: true},
		{name: "longer username does not match", text: "@fambotx ping", username: "fambot", want: false},
		{name: "token at end of text", text: "hey @fambot", username: "fambot", want: true},
		{name: "no username configured", text: "@fambot ping", username: "", want: false},
		{name: "absent", text: "what time is dinner?", username: "fambot", want: false},
		{name: "embedded in email-like token does not match", text: "anna@fambot.example can you check this?", username: "fambot", want: false},
		{name: "token preceded by multi-byte char matches", text: "İstanbul @fambot dinner?", username: "fambot", want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := plainTextMentionsBot(tc.text, tc.username); got != tc.want {
				t.Errorf("plainTextMentionsBot(%q, %q) = %v", tc.text, tc.username, got)
			}
		})
	}
}

func TestMentionsBotEntities(t *testing.T) {
	tests := []struct {
		name     string
		msg      tgMessage
		text     string // resolved content passed to mentionsBot; defaults to msg.Text
		username string
		botID    int64
		want     bool
	}{
		{
			name:     "mention entity matches",
			msg:      tgMessage{Text: "@fambot dinner?", Entities: []tgEntity{{Type: "mention", Offset: 0, Length: 7}}},
			username: "fambot",
			want:     true,
		},
		{
			name:     "mention entity of another bot does not match",
			msg:      tgMessage{Text: "@otherbot dinner?", Entities: []tgEntity{{Type: "mention", Offset: 0, Length: 10}}},
			username: "fambot",
			want:     false,
		},
		{
			name: "text_mention entity for bot user matches",
			msg: tgMessage{
				Text:     "dinner?",
				Entities: []tgEntity{{Type: "text_mention", Offset: 0, Length: 0, User: &tgUser{ID: 42}}},
			},
			botID: 42,
			want:  true,
		},
		{
			name: "text_mention entity for another user does not match",
			msg: tgMessage{
				Text:     "dinner?",
				Entities: []tgEntity{{Type: "text_mention", Offset: 0, Length: 0, User: &tgUser{ID: 7}}},
			},
			botID: 42,
			want:  false,
		},
		{
			name:     "no entities falls back to plain text",
			msg:      tgMessage{Text: "@fambot dinner?"},
			username: "fambot",
			want:     true,
		},
		{
			name:     "mention in media caption counts",
			msg:      tgMessage{Caption: "@fambot what is this?"},
			text:     "@fambot what is this?",
			username: "fambot",
			want:     true,
		},
		{
			name: "entity offsets are UTF-16 units after a non-BMP emoji",
			msg: tgMessage{
				Text:     "🎉 @fambot dinner?",
				Entities: []tgEntity{{Type: "mention", Offset: 3, Length: 7}},
			},
			username: "fambot",
			want:     true,
		},
		{
			name: "entity offsets after a multi-byte BMP character",
			msg: tgMessage{
				Text:     "héllo @fambot dinner?",
				Entities: []tgEntity{{Type: "mention", Offset: 6, Length: 7}},
			},
			username: "fambot",
			want:     true,
		},
		{
			name: "entity offset past end is ignored",
			msg: tgMessage{
				Text:     "no mention here",
				Entities: []tgEntity{{Type: "mention", Offset: 99, Length: 7}},
			},
			username: "fambot",
			want:     false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			text := tc.text
			if text == "" {
				text = tc.msg.Text
			}
			if got := mentionsBot(&tc.msg, text, tc.username, tc.botID); got != tc.want {
				t.Errorf("mentionsBot = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStripBotMentions(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		username string
		want     string
	}{
		{name: "leading token stripped", text: "@fambot what time is dinner?", username: "fambot", want: "what time is dinner?"},
		{name: "case-insensitive strip", text: "@FAMBOT ping", username: "fambot", want: "ping"},
		{name: "longer username kept", text: "@fambotx ping", username: "fambot", want: "@fambotx ping"},
		{name: "no username leaves text", text: "@fambot ping", username: "", want: "@fambot ping"},
		{name: "internal indentation preserved", text: "@fambot paste:\n    indented code", username: "fambot", want: "paste:\n    indented code"},
		{name: "space runs away from token preserved", text: "@fambot a  b", username: "fambot", want: "a  b"},
		{name: "text without mention untouched", text: "look at this  table", username: "fambot", want: "look at this  table"},
		{name: "email-like token kept verbatim", text: "anna@fambot.example can you check this?", username: "fambot", want: "anna@fambot.example can you check this?"},
		{name: "token preceded by multi-byte char stripped", text: "İstanbul @fambot dinner?", username: "fambot", want: "İstanbul dinner?"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripBotMentions(tc.text, tc.username); got != tc.want {
				t.Errorf("stripBotMentions(%q, %q) = %q, want %q", tc.text, tc.username, got, tc.want)
			}
		})
	}
}
