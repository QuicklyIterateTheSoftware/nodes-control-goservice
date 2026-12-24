package agent

import (
	"net/netip"
	"testing"
)

// The addresses of URL's name stay where every release looks for them.
func TestTheAddressesOfBothNames(t *testing.T) {
	a, b := []netip.Addr{netip.MustParseAddr("192.0.2.1")}, []netip.Addr{netip.MustParseAddr("192.0.2.2")}
	for url, names := range map[string][2]string{
		"https://nodes.example.org":             {"nodes.example.org", "nodes.public.example.org"},
		"https://nodes.public.example.org:8443": {"nodes.public.example.org", "nodes.example.org"},
	} {
		s := &State{URL: url}
		*s.addressesOf(names[0]), *s.addressesOf(names[1]) = a, b
		known := s.known()
		if len(s.Addresses) != 1 || s.Addresses[0] != a[0] || len(known) != 2 || known[names[0]][0] != a[0] || known[names[1]][0] != b[0] {
			t.Errorf("%s: %v and %v, %v", url, s.Addresses, s.OtherAddresses, known)
		}
		if s.audience() != "nodes-control.example.org" {
			t.Errorf("%s: tokens for %s", url, s.audience())
		}
	}
}
