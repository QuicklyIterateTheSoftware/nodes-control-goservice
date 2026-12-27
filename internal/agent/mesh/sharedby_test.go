package mesh

import (
	"net/netip"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// WireGuard itself takes packets of a shared network only where this node uses it.
func TestTheAddressesOfAShare(t *testing.T) {
	apps, other := netip.MustParsePrefix("10.231.0.0/20"), netip.MustParsePrefix("172.16.32.0/24")
	p := &control.Peer{Shares: []control.Share{{Subnet: apps}, {Subnet: other}}}
	l := &control.List{}
	if got := sharedBy(l, p); got != "" {
		t.Errorf("without a use: %q", got)
	}
	l.Self.Uses = []control.Use{{Subnet: apps}}
	if got := sharedBy(l, p); got != " 10.231.0.0/20" {
		t.Errorf("%q", got)
	}
}
