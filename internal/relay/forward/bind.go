package forward

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"syscall"

	"golang.org/x/sys/unix"
)

// ErrNoInterface: the relay is not in the shared network now.
var ErrNoInterface = errors.New("the relay has no interface in the shared network")

// Through dials only through the interface with an address in subnet. A relay
// that has lost it would else call by its default route: the machine, whose
// own route leads back into the relay, round and round.
func Through(subnet netip.Prefix) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		at, err := netip.ParseAddrPort(addr)
		if err != nil {
			return nil, err
		}
		if !subnet.Contains(at.Addr()) {
			return nil, errRefused
		}
		// Asked for each connection: Docker may make the interface anew.
		name, err := interfaceIn(subnet)
		if err != nil {
			return nil, err
		}
		d := net.Dialer{Control: func(_, _ string, c syscall.RawConn) error {
			var bound error
			err := c.Control(func(fd uintptr) { bound = unix.BindToDevice(int(fd), name) })
			return errors.Join(err, bound)
		}}
		return d.DialContext(ctx, network, addr)
	}
}

func interfaceIn(subnet netip.Prefix) (string, error) {
	all, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, i := range all {
		if i.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				if at, ok := netip.AddrFromSlice(n.IP); ok && subnet.Contains(at.Unmap()) {
					return i.Name, nil
				}
			}
		}
	}
	return "", ErrNoInterface
}
