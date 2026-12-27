package forward

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The relay dials through its interface in the shared network and through no other. Here that is lo.
func TestThrough(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	home := netip.MustParsePrefix("127.0.0.0/8")
	for _, network := range []string{"tcp", "udp"} {
		c, err := Through(home)(ctx, network, l.Addr().String())
		if err != nil {
			t.Fatal(network, err)
		}
		raw, err := c.(syscall.Conn).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		_ = raw.Control(func(fd uintptr) {
			if name, err := unix.GetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE); err != nil || name != "lo" {
				t.Errorf("%s: bound to %q, %v", network, name, err)
			}
		})
		_ = c.Close()
	}
	if _, err := Through(home)(ctx, "tcp", "10.231.7.33:443"); !errors.Is(err, errRefused) {
		t.Errorf("a target outside of the network: %v", err)
	}
	// This machine is not in the network. It has a route to everywhere all the same, which must not be taken.
	if _, err := Through(netip.MustParsePrefix("198.51.100.0/24"))(ctx, "tcp", "198.51.100.7:443"); !errors.Is(err, ErrNoInterface) {
		t.Errorf("without an interface: %v", err)
	}
	// A Forwarder without another dialer uses it.
	f := &Forwarder{}
	f.SetRules(Rules{Subnet: netip.MustParsePrefix("198.51.100.0/24")})
	if _, err := f.dial(ctx, "tcp", Target{Addr: netip.MustParseAddrPort("198.51.100.7:443")}); !errors.Is(err, ErrNoInterface) {
		t.Errorf("the default of the forwarder: %v", err)
	}
}
