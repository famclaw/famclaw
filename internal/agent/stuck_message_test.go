package agent

import (
	"testing"

	"github.com/famclaw/famclaw/internal/receipt"
)

func TestIsRepeatGuardStuckMessage(t *testing.T) {
	note := receipt.UnverifiedResultNote
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{name: "plain stuck message", in: repeatStuckMessage, want: true},
		{name: "tool-succeeded stuck message", in: repeatToolSucceededStuckMessage, want: true},
		{name: "tool-blocked stuck message", in: repeatToolBlockedStuckMessage, want: true},
		{name: "generic follow-up variant", in: repeatStuckFollowUpMessage, want: true},
		{name: "tool-succeeded follow-up variant", in: repeatToolSucceededFollowUpMessage, want: true},
		{name: "tool-blocked follow-up variant", in: repeatToolBlockedFollowUpMessage, want: true},
		{name: "terminal hand-off variant", in: repeatStuckTerminalMessage, want: true},
		{name: "follow-up variant behind the provenance note", in: note + "\n\n" + repeatToolBlockedFollowUpMessage, want: true},
		{name: "stuck message behind the provenance note", in: note + "\n\n" + repeatStuckMessage, want: true},
		{name: "stuck message with surrounding whitespace", in: "  " + repeatStuckMessage + "\n", want: true},
		{name: "ordinary answer", in: "The library closes at 9.", want: false},
		{name: "empty", in: "", want: false},
		{name: "near-miss edit of a stuck message", in: repeatStuckMessage + " Really.", want: false},
		{name: "provenance note alone is not a stuck message", in: note, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsRepeatGuardStuckMessage(tc.in); got != tc.want {
				t.Errorf("IsRepeatGuardStuckMessage(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}
