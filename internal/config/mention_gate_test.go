package config

import "testing"

func TestRequireMentionInGroups(t *testing.T) {
	tests := []struct {
		name string
		cfg  GatewaysConfig
		want bool
	}{
		{name: "unset defaults to true", cfg: GatewaysConfig{}, want: true},
		{name: "explicit true", cfg: GatewaysConfig{GroupRequireMention: boolPtr(true)}, want: true},
		{name: "explicit false restores answer-all", cfg: GatewaysConfig{GroupRequireMention: boolPtr(false)}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.RequireMentionInGroups(); got != tc.want {
				t.Errorf("RequireMentionInGroups() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSpeakerName(t *testing.T) {
	tests := []struct {
		name    string
		user    UserConfig
		isGroup bool
		want    string
	}{
		{name: "group uses display name", user: UserConfig{Name: "emma", DisplayName: "Emma"}, isGroup: true, want: "Emma"},
		{name: "group falls back to name", user: UserConfig{Name: "emma"}, isGroup: true, want: "emma"},
		{name: "DM has no speaker", user: UserConfig{Name: "emma", DisplayName: "Emma"}, isGroup: false, want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			u := tc.user
			if got := u.SpeakerName(tc.isGroup); got != tc.want {
				t.Errorf("SpeakerName(%v) = %q, want %q", tc.isGroup, got, tc.want)
			}
		})
	}
	var nilUser *UserConfig
	if got := nilUser.SpeakerName(true); got != "" {
		t.Errorf("nil receiver = %q, want empty", got)
	}
}

func boolPtr(b bool) *bool { return &b }
