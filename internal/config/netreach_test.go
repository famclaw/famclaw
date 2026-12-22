package config

import (
	"net"
	"testing"
)

func ipNetAddr(t *testing.T, ip string, mask net.IPMask) *net.IPNet {
	t.Helper()
	parsed := net.ParseIP(ip)
	if parsed == nil {
		t.Fatalf("test fixture %q is not a valid IP", ip)
	}
	return &net.IPNet{IP: parsed, Mask: mask}
}

func TestIsLoopbackHost(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{host: "127.0.0.1", want: true},
		{host: "::1", want: true},
		{host: "localhost", want: true},
		{host: "127.0.1.1", want: true},
		{host: "127.255.255.254", want: true},
		{host: "0.0.0.0", want: false},
		{host: "::", want: false},
		{host: "203.0.113.42", want: false},
		{host: "169.254.10.5", want: false},
		{host: "", want: false},
		{host: "not-an-ip", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			if got := IsLoopbackHost(tt.host); got != tt.want {
				t.Errorf("IsLoopbackHost(%q) = %v, want %v", tt.host, got, tt.want)
			}
		})
	}
}

func TestLANIPv4s(t *testing.T) {
	tests := []struct {
		name  string
		addrs []net.Addr
		want  []string
	}{
		{
			name:  "empty input",
			addrs: nil,
			want:  []string{},
		},
		{
			name: "single LAN IPv4",
			addrs: []net.Addr{
				ipNetAddr(t, "127.0.0.1", net.CIDRMask(8, 32)),
				ipNetAddr(t, "203.0.113.42", net.CIDRMask(24, 32)),
			},
			want: []string{"203.0.113.42"},
		},
		{
			name: "loopback and link-local filtered",
			addrs: []net.Addr{
				ipNetAddr(t, "127.0.0.1", net.CIDRMask(8, 32)),
				ipNetAddr(t, "169.254.10.5", net.CIDRMask(16, 32)),
				ipNetAddr(t, "10.0.0.5", net.CIDRMask(24, 32)),
			},
			want: []string{"10.0.0.5"},
		},
		{
			name: "IPv6 excluded",
			addrs: []net.Addr{
				ipNetAddr(t, "fe80::1", net.CIDRMask(64, 128)),
				ipNetAddr(t, "2001:db8::1", net.CIDRMask(64, 128)),
			},
			want: []string{},
		},
		{
			name: "duplicates deduped, order preserved",
			addrs: []net.Addr{
				ipNetAddr(t, "203.0.113.42", net.CIDRMask(24, 32)),
				ipNetAddr(t, "10.0.0.5", net.CIDRMask(24, 32)),
				ipNetAddr(t, "203.0.113.42", net.CIDRMask(24, 32)),
			},
			want: []string{"203.0.113.42", "10.0.0.5"},
		},
		{
			name: "non IPNet entries skipped",
			addrs: []net.Addr{
				&net.UnixAddr{Name: "/tmp/x", Net: "unix"},
				ipNetAddr(t, "172.16.0.3", net.CIDRMask(24, 32)),
			},
			want: []string{"172.16.0.3"},
		},
		{
			name:  "IPv4-mapped IPv6 address normalized",
			addrs: []net.Addr{ipNetAddr(t, "::ffff:198.51.100.10", net.CIDRMask(120, 128))},
			want:  []string{"198.51.100.10"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := LANIPv4s(tt.addrs)
			if len(got) != len(tt.want) {
				t.Fatalf("LANIPv4s() = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("LANIPv4s()[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestSystemLANIPv4s_DoesNotPanic(t *testing.T) {
	// The host-stack wrapper must degrade gracefully: on a machine with
	// only loopback (or a failing stack) it returns empty, never panics.
	got := SystemLANIPv4s()
	for _, ip := range got {
		parsed := net.ParseIP(ip)
		if parsed == nil || parsed.To4() == nil || parsed.IsLoopback() {
			t.Errorf("SystemLANIPv4s() returned unusable address %q", ip)
		}
	}
}
