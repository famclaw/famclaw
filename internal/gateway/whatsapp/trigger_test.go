package whatsapp

import (
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestMentionsByTriggerName(t *testing.T) {
	tests := []struct {
		name        string
		text        string
		triggerName string
		want        bool
	}{
		{name: "exact", text: "famclaw what time is dinner?", triggerName: "famclaw", want: true},
		{name: "case-insensitive", text: "FamClaw: ping", triggerName: "famclaw", want: true},
		{name: "mid-sentence", text: "hey @emma famclaw can you help", triggerName: "famclaw", want: true},
		{name: "no trigger configured", text: "famclaw hello", triggerName: "", want: false},
		{name: "absent", text: "what time is dinner?", triggerName: "famclaw", want: false},
		{name: "absent trigger does not match", text: "famclawson is here", triggerName: "helper", want: false},
		{name: "embedded in longer word does not match", text: "I told famclawson about it", triggerName: "famclaw", want: false},
		{name: "short trigger does not match longer word", text: "family dinner?", triggerName: "fam", want: false},
		{name: "short trigger matches standalone token", text: "hey fam, what's up", triggerName: "fam", want: true},
		{name: "trigger at end of text", text: "hey famclaw", triggerName: "famclaw", want: true},
		{name: "trigger preceded by multi-byte char matches", text: "İstanbul famclaw dinner?", triggerName: "famclaw", want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := mentionsByTriggerName(tc.text, tc.triggerName); got != tc.want {
				t.Errorf("mentionsByTriggerName(%q, %q) = %v", tc.text, tc.triggerName, got)
			}
		})
	}
}

func TestStripTriggerName(t *testing.T) {
	tests := []struct {
		name        string
		text        string
		triggerName string
		want        string
	}{
		{name: "leading trigger stripped", text: "famclaw what time is dinner?", triggerName: "famclaw", want: "what time is dinner?"},
		{name: "case-insensitive strip", text: "FAMCLAW ping", triggerName: "famclaw", want: "ping"},
		{name: "middle trigger stripped, whitespace tidied", text: "hey famclaw can you help", triggerName: "famclaw", want: "hey can you help"},
		{name: "no trigger configured leaves text", text: "famclaw hello", triggerName: "", want: "famclaw hello"},
		{name: "non-matching trigger leaves text", text: "famclawson is here", triggerName: "helper", want: "famclawson is here"},
		{name: "embedded token kept verbatim", text: "I told famclawson about it", triggerName: "famclaw", want: "I told famclawson about it"},
		{name: "short trigger does not mangle longer word", text: "family dinner?", triggerName: "fam", want: "family dinner?"},
		{name: "standalone short trigger stripped", text: "fam what time is it", triggerName: "fam", want: "what time is it"},
		{name: "internal indentation preserved", text: "famclaw paste:\n    indented code", triggerName: "famclaw", want: "paste:\n    indented code"},
		{name: "space runs away from trigger preserved", text: "famclaw a  b", triggerName: "famclaw", want: "a  b"},
		{name: "text without trigger untouched", text: "look at this  table", triggerName: "famclaw", want: "look at this  table"},
		{name: "trigger preceded by multi-byte char stripped", text: "İstanbul famclaw dinner?", triggerName: "famclaw", want: "İstanbul dinner?"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripTriggerName(tc.text, tc.triggerName); got != tc.want {
				t.Errorf("stripTriggerName(%q, %q) = %q, want %q", tc.text, tc.triggerName, got, tc.want)
			}
		})
	}
}

func TestSameUserJID(t *testing.T) {
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{name: "identical", a: "15551234567@s.whatsapp.net", b: "15551234567@s.whatsapp.net", want: true},
		{name: "device suffix ignored", a: "15551234567:23@s.whatsapp.net", b: "15551234567@s.whatsapp.net", want: true},
		{name: "different users", a: "15551234567@s.whatsapp.net", b: "15559999999@s.whatsapp.net", want: false},
		{name: "different servers", a: "15551234567@s.whatsapp.net", b: "15551234567@s.us.whatsapp.net", want: false},
		{name: "group JID is not a user JID", a: "1234567890-1234567890@g.us", b: "15551234567@s.whatsapp.net", want: false},
		{name: "malformed", a: "not-a-jid", b: "15551234567@s.whatsapp.net", want: false},
		{name: "empty", a: "", b: "", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sameUserJID(tc.a, tc.b); got != tc.want {
				t.Errorf("sameUserJID(%q, %q) = %v", tc.a, tc.b, got)
			}
		})
	}
}

func TestIsReplyToBot(t *testing.T) {
	botJID := types.NewJID("15551234567", "s.whatsapp.net")
	botWithDevice := &Bot{device: &store.Device{ID: &botJID}}
	botNoDevice := &Bot{}
	quoted := &waE2E.ContextInfo{Participant: proto.String("15551234567@s.whatsapp.net")}
	quotedOther := &waE2E.ContextInfo{Participant: proto.String("15559999999@s.whatsapp.net")}

	tests := []struct {
		name string
		bot  *Bot
		msg  *waE2E.Message
		want bool
	}{
		{name: "text reply", bot: botWithDevice, msg: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("hi"), ContextInfo: quoted}}, want: true},
		{name: "image reply", bot: botWithDevice, msg: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("look"), ContextInfo: quoted}}, want: true},
		{name: "audio reply", bot: botWithDevice, msg: &waE2E.Message{AudioMessage: &waE2E.AudioMessage{ContextInfo: quoted}}, want: true},
		{name: "video reply", bot: botWithDevice, msg: &waE2E.Message{VideoMessage: &waE2E.VideoMessage{ContextInfo: quoted}}, want: true},
		{name: "document reply", bot: botWithDevice, msg: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{ContextInfo: quoted}}, want: true},
		{name: "sticker reply", bot: botWithDevice, msg: &waE2E.Message{StickerMessage: &waE2E.StickerMessage{ContextInfo: quoted}}, want: true},
		{name: "contact reply", bot: botWithDevice, msg: &waE2E.Message{ContactMessage: &waE2E.ContactMessage{ContextInfo: quoted}}, want: true},
		{name: "location reply", bot: botWithDevice, msg: &waE2E.Message{LocationMessage: &waE2E.LocationMessage{ContextInfo: quoted}}, want: true},
		{name: "reply from another user does not count", bot: botWithDevice, msg: &waE2E.Message{ImageMessage: &waE2E.ImageMessage{ContextInfo: quotedOther}}, want: false},
		{name: "plain message is not a reply", bot: botWithDevice, msg: &waE2E.Message{Conversation: proto.String("hello")}, want: false},
		{name: "no paired device stays passive", bot: botNoDevice, msg: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{ContextInfo: quoted}}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.bot.isReplyToBot(tc.msg); got != tc.want {
				t.Errorf("isReplyToBot() = %v, want %v", got, tc.want)
			}
		})
	}
}
