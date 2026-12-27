package core

import "net/netip"

// AddressKey is what an address counts as, for callers and for end_user_ip: the address for IPv4, the /64
// prefix for IPv6. An IPv4-mapped IPv6 address is its IPv4 address.
func AddressKey(a netip.Addr) string {
	a = a.Unmap().WithZone("")
	if a.Is6() {
		p, _ := a.Prefix(64) // cannot fail for an IPv6 address
		return p.String()
	}
	return a.String()
}
