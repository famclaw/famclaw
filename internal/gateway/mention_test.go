package gateway

import "testing"

func TestMentionsToken(t *testing.T) {
	tests := []struct {
		name  string
		text  string
		token string
		want  bool
	}{
		{name: "plain token", text: "@fambot what time is dinner?", token: "@fambot", want: true},
		{name: "case-insensitive", text: "@FAMBOT ping", token: "@fambot", want: true},
		{name: "longer username does not match", text: "@fambotx ping", token: "@fambot", want: false},
		{name: "token at end of text", text: "hey @fambot", token: "@fambot", want: true},
		{name: "empty token never matches", text: "@fambot ping", token: "", want: false},
		{name: "absent", text: "what time is dinner?", token: "@fambot", want: false},
		{name: "embedded in email-like token does not match", text: "anna@fambot.example can you check this?", token: "@fambot", want: false},
		{name: "bare word trigger does not match longer word", text: "I told famclawson about it", token: "famclaw", want: false},
		{name: "short trigger does not match prefix of longer word", text: "family dinner?", token: "fam", want: false},
		{name: "token preceded by multi-byte char matches", text: "İstanbul @fambot dinner?", token: "@fambot", want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := MentionsToken(tc.text, tc.token); got != tc.want {
				t.Errorf("MentionsToken(%q, %q) = %v, want %v", tc.text, tc.token, got, tc.want)
			}
		})
	}
}

func TestStripToken(t *testing.T) {
	tests := []struct {
		name  string
		text  string
		token string
		want  string
	}{
		{name: "leading token stripped", text: "@fambot what time is dinner?", token: "@fambot", want: "what time is dinner?"},
		{name: "case-insensitive strip", text: "@FAMBOT ping", token: "@fambot", want: "ping"},
		{name: "empty token leaves text", text: "@fambot ping", token: "", want: "@fambot ping"},
		{name: "longer username kept", text: "@fambotx ping", token: "@fambot", want: "@fambotx ping"},
		{name: "middle token stripped, whitespace tidied", text: "hey @fambot can you help", token: "@fambot", want: "hey can you help"},
		{name: "space runs away from token preserved", text: "@fambot a  b", token: "@fambot", want: "a  b"},
		{name: "internal indentation preserved", text: "@fambot paste:\n    indented code", token: "@fambot", want: "paste:\n    indented code"},
		{name: "text without token untouched", text: "look at this  table", token: "@fambot", want: "look at this  table"},
		{name: "email-like token kept verbatim", text: "anna@fambot.example can you check this?", token: "@fambot", want: "anna@fambot.example can you check this?"},
		{name: "embedded word kept verbatim", text: "I told famclawson about it", token: "famclaw", want: "I told famclawson about it"},
		{name: "token preceded by multi-byte char stripped", text: "İstanbul @fambot dinner?", token: "@fambot", want: "İstanbul dinner?"},
		{name: "mention-only message keeps original text", text: "@fambot", token: "@fambot", want: "@fambot"},
		{name: "mention-only with padding keeps original text", text: "  @fambot  ", token: "@fambot", want: "  @fambot  "},
		{name: "trigger-only message keeps original text", text: "famclaw", token: "famclaw", want: "famclaw"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripToken(tc.text, tc.token); got != tc.want {
				t.Errorf("StripToken(%q, %q) = %q, want %q", tc.text, tc.token, got, tc.want)
			}
		})
	}
}
