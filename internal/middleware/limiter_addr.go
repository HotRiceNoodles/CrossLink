package middleware

import "net/netip"

// rateLimitAddr is the address a limiter counts a client under. An IPv4
// client counts under its full address; an IPv6 client counts under its /64,
// the prefix a network gives one subscriber — counting /128s, one host would
// mint a fresh bucket per address it owns and every per-address limit would
// be void for IPv6. Only limiter keys go through this: audit rows, key IP
// bindings and the loopback check keep the exact address.
func rateLimitAddr(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return ip // not an address after all: count it as given
	}
	addr = addr.WithZone("")
	if addr.Is4In6() {
		addr = addr.Unmap()
	}
	if addr.Is4() {
		return addr.String()
	}
	prefix := addr.As16()
	for i := 8; i < 16; i++ {
		prefix[i] = 0
	}
	return netip.AddrFrom16(prefix).String() + "/64"
}
