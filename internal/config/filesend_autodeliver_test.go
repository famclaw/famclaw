package config

import "testing"

// TestFileSendAutoDeliveryEnabled pins the filesend.auto_deliver flag
// semantics (issue #552 review): unset means enabled, an explicit false
// disables auto-delivery of tool-produced files.
func TestFileSendAutoDeliveryEnabled(t *testing.T) {
	f := false
	tr := true
	tests := []struct {
		name string
		cfg  FileSendConfig
		want bool
	}{
		{name: "unset defaults to enabled", cfg: FileSendConfig{}, want: true},
		{name: "explicit true enables", cfg: FileSendConfig{AutoDeliver: &tr}, want: true},
		{name: "explicit false disables", cfg: FileSendConfig{AutoDeliver: &f}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.AutoDeliveryEnabled(); got != tc.want {
				t.Errorf("AutoDeliveryEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}
