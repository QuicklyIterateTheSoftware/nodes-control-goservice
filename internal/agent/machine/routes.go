package machine

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/uses"
)

// Routes are the machine's routes to shared networks (uses.Machine). It has only those that it made itself: they are of the tunnel
// device and go with it. They need CAP_NET_ADMIN, as the device does.
type Routes struct {
	// Addr is the machine's address in the nodes' network.
	Addr netip.Addr
}

var _ uses.Machine = Routes{}

// protocol marks the routes of the agent (`ip route show proto 97`), so that it takes away no other.
const protocol = 97

// route is one of the kernel's main table.
type route struct {
	by  string
	to  netip.Prefix
	via netip.Addr // 0.0.0.0 for none
}

// routes reads /proc/net/route.
func routes(table string) (out []route) {
	addr := func(hex string) (netip.Addr, bool) {
		n, err := strconv.ParseUint(hex, 16, 32)
		var a [4]byte
		binary.NativeEndian.PutUint32(a[:], uint32(n))
		return netip.AddrFrom4(a), err == nil
	}
	for line := range strings.Lines(table) {
		f := strings.Fields(line)
		if len(f) < 8 {
			continue
		}
		to, ok1 := addr(f[1])
		via, ok2 := addr(f[2])
		mask, ok3 := addr(f[7])
		if !ok1 || !ok2 || !ok3 {
			continue
		}
		ones, _ := net.IPMask(mask.AsSlice()).Size()
		out = append(out, route{f[0], netip.PrefixFrom(to, ones), via})
	}
	return out
}

// Obstacle refuses a subnet of which the machine uses a part itself.
func (Routes) Obstacle(subnet netip.Prefix) error {
	interfaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	at := map[string][]netip.Prefix{}
	for _, i := range interfaces {
		addrs, err := i.Addrs()
		if err != nil {
			return err
		}
		for _, a := range addrs {
			if p, err := netip.ParsePrefix(a.String()); err == nil {
				at[i.Name] = append(at[i.Name], p)
			}
		}
	}
	return obstacle(subnet, at, read("/proc/net/route"), read("/etc/resolv.conf")+"\n"+read("/run/systemd/resolve/resolv.conf"))
}

func obstacle(subnet netip.Prefix, at map[string][]netip.Prefix, table, resolvers string) error {
	for name, prefixes := range at {
		for _, p := range prefixes {
			if name != Interface && subnet.Overlaps(p.Masked()) {
				return fmt.Errorf("this machine has the address %s at %s", p, name)
			}
		}
	}
	for _, r := range routes(table) {
		if r.by == Interface {
			continue
		}
		// One for the whole subnet, such as that of the old VPN, stays in its place and is the way back.
		if r.to.Bits() > subnet.Bits() && subnet.Contains(r.to.Addr()) {
			return fmt.Errorf("this machine has a route to %s by %s", r.to, r.by)
		}
		if subnet.Contains(r.via) {
			return fmt.Errorf("the gateway %s of this machine is in it", r.via)
		}
	}
	for line := range strings.Lines(resolvers) {
		if f := strings.Fields(line); len(f) > 1 && f[0] == "nameserver" {
			if a, err := netip.ParseAddr(f[1]); err == nil && subnet.Contains(a.Unmap()) {
				return fmt.Errorf("the DNS server %s of this machine is in it", a)
			}
		}
	}
	return nil
}

// Reserve is the interface of the closest other route around a subnet. The default route is none: what it knows of private addresses is
// nothing.
func (Routes) Reserve(subnet netip.Prefix) string { return reserve(subnet, read("/proc/net/route")) }

func reserve(subnet netip.Prefix, table string) string {
	var best route
	for _, r := range routes(table) {
		if r.by != Interface && r.to.Bits() > 0 && r.to.Bits() <= subnet.Bits() && r.to.Contains(subnet.Addr()) && r.to.Bits() > max(best.to.Bits(), 0) {
			best = r
		}
	}
	return best.by
}

// halves of a subnet: a route to each wins over one to the whole, whatever its metric.
func halves(p netip.Prefix) [2]netip.Prefix {
	a := p.Addr().As4()
	n := binary.BigEndian.Uint32(a[:]) | 1<<(31-p.Bits())
	binary.BigEndian.PutUint32(a[:], n)
	return [2]netip.Prefix{netip.PrefixFrom(p.Addr(), p.Bits()+1), netip.PrefixFrom(netip.AddrFrom4(a), p.Bits()+1)}
}

// Add makes the two routes.
func (Routes) Add(subnet netip.Prefix) error {
	for _, half := range halves(subnet) {
		if err := change(unix.RTM_NEWROUTE, unix.NLM_F_CREATE|unix.NLM_F_EXCL, half); err != nil && !errors.Is(err, unix.EEXIST) {
			return err
		}
	}
	return nil
}

// Remove takes the two routes away, or finds that they went with the device.
func (Routes) Remove(subnet netip.Prefix) error {
	var errs []error
	for _, half := range halves(subnet) {
		if err := change(unix.RTM_DELROUTE, 0, half); err != nil && !errors.Is(err, unix.ESRCH) {
			errs = append(errs, err)
		}
	}
	if _, err := net.InterfaceByName(Interface); err != nil {
		return nil
	}
	return errors.Join(errs...)
}

func change(kind, flags uint16, to netip.Prefix) error {
	i, err := net.InterfaceByName(Interface)
	if err != nil {
		return err
	}
	return netlink(kind, flags, message(to, i.Index))
}

// message is a struct rtmsg with its attributes.
func message(to netip.Prefix, device int) []byte {
	body := []byte{unix.AF_INET, byte(to.Bits()), 0, 0, unix.RT_TABLE_MAIN, protocol, unix.RT_SCOPE_LINK, unix.RTN_UNICAST, 0, 0, 0, 0}
	a := to.Addr().As4()
	body = append(body, attr(unix.RTA_DST, a[:])...)
	return append(body, attr(unix.RTA_OIF, binary.NativeEndian.AppendUint32(nil, uint32(device)))...)
}

// Connect opens a connection and closes it. One by the routes has to come out of the tunnel: its own address says it.
func (r Routes) Connect(ctx context.Context, by string, at netip.AddrPort) error {
	d := net.Dialer{}
	if by != uses.Routed {
		if by == uses.Tunnel {
			by = Interface
		}
		d.Control = bindTo(by)
	}
	c, err := d.DialContext(ctx, "tcp4", at.String())
	if err != nil {
		return err
	}
	defer c.Close()
	if from, err := netip.ParseAddrPort(c.LocalAddr().String()); by == uses.Routed && (err != nil || from.Addr().Unmap() != r.Addr) {
		return uses.ErrOtherWay
	}
	return nil
}

// DialTunnel connects through the tunnel device, whatever the routes say.
func DialTunnel(ctx context.Context, network, address string) (net.Conn, error) {
	return (&net.Dialer{Control: bindTo(Interface)}).DialContext(ctx, network, address)
}

func bindTo(device string) func(_, _ string, raw syscall.RawConn) error {
	return func(_, _ string, raw syscall.RawConn) error {
		var bound error
		err := raw.Control(func(fd uintptr) { bound = unix.BindToDevice(int(fd), device) })
		return cmp.Or(err, bound)
	}
}
