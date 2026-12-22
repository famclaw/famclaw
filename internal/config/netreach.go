package config

import "net"

// IsLoopbackHost reports whether host binds only the local machine —
// "localhost" or any address in 127.0.0.0/8 or ::1 (net.IP.IsLoopback) —
// i.e. no other device on the network can reach the server through it.
// Counterpart to IsWildcardHost; shared by the boot start-guide
// (cmd/famclaw) so loopback-only installs are never told to open a LAN
// URL that cannot work.
func IsLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// LANIPv4s filters addrs — the []net.Addr shape net.InterfaceAddrs
// returns — down to unique non-loopback, non-link-local IPv4 addresses,
// preserving interface order. Pure so the filtering rule is table-tested
// without touching the host network stack.
func LANIPv4s(addrs []net.Addr) []string {
	seen := make(map[string]struct{}, len(addrs))
	out := make([]string, 0, len(addrs))
	for _, addr := range addrs {
		netIP, ok := addr.(*net.IPNet)
		if !ok || netIP.IP == nil {
			continue
		}
		ip4 := netIP.IP.To4()
		if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
			continue
		}
		s := ip4.String()
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

// SystemLANIPv4s reports the machine's usable LAN IPv4 addresses via the
// host network stack. It returns nil when detection fails; callers treat
// that as "nothing to advertise" rather than a boot error.
func SystemLANIPv4s() []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	return LANIPv4s(addrs)
}
