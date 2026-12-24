package machine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/tun"
)

// Interface is the name of the tunnel device.
const Interface = "nodes0"

// Tunnel makes the tunnel device, with the address in the network: that gives the machine its one route for it. The
// device is gone when it is closed, or when this process ends. It needs CAP_NET_ADMIN and /dev/net/tun.
func Tunnel(addr netip.Addr, network netip.Prefix, mtu int) (tun.Device, error) {
	if err := unused(network); err != nil {
		return nil, err
	}
	dev, err := tun.CreateTUN(Interface, mtu)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return nil, fmt.Errorf("the tunnel device cannot be made: %w (it needs /dev/net/tun and the capability NET_ADMIN)", err)
	}
	if err != nil {
		return nil, fmt.Errorf("the tunnel device cannot be made: %w", err)
	}
	if err := setUp(addr, network); err != nil {
		_ = dev.Close()
		return nil, fmt.Errorf("the tunnel device %s cannot be set up: %w", Interface, err)
	}
	return dev, nil
}

// Listen takes TCP connections at the machine's address in the nodes' network, and only those that come out of the tunnel
// device: a neighbour in the LAN could send packets for this address too.
func Listen(at netip.AddrPort) (net.Listener, error) {
	c := net.ListenConfig{Control: func(_, _ string, raw syscall.RawConn) error {
		var bound error
		err := raw.Control(func(fd uintptr) { bound = unix.BindToDevice(int(fd), Interface) })
		return errors.Join(err, bound)
	}}
	return c.Listen(context.Background(), "tcp4", at.String())
}

// unused refuses when something else on this machine uses the network: its packets would go to the wrong place.
func unused(network netip.Prefix) error {
	interfaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	for _, i := range interfaces {
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if p, err := netip.ParsePrefix(a.String()); err == nil && i.Name != Interface && network.Overlaps(p.Masked()) {
				return fmt.Errorf("the interface %s has the address %s, and %s is the nodes' network", i.Name, p, network)
			}
		}
	}
	return freeOfRoutes(read("/proc/net/route"), network)
}

// freeOfRoutes refuses a route into the network. A larger one around it, such as the default route, does no harm.
func freeOfRoutes(table string, network netip.Prefix) error {
	for line := range strings.Lines(table) {
		f := strings.Fields(line)
		if len(f) < 8 || f[0] == Interface {
			continue
		}
		to, err1 := strconv.ParseUint(f[1], 16, 32)
		mask, err2 := strconv.ParseUint(f[7], 16, 32)
		if err1 != nil || err2 != nil {
			continue
		}
		var a, m [4]byte
		binary.NativeEndian.PutUint32(a[:], uint32(to))
		binary.NativeEndian.PutUint32(m[:], uint32(mask))
		if ones, _ := net.IPv4Mask(m[0], m[1], m[2], m[3]).Size(); ones >= network.Bits() && network.Contains(netip.AddrFrom4(a)) {
			return fmt.Errorf("the interface %s has a route to %s/%d, and %s is the nodes' network", f[0], netip.AddrFrom4(a), ones, network)
		}
	}
	return nil
}

func setUp(addr netip.Addr, network netip.Prefix) error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	_ = noIPv6Address() // a kernel without IPv6 has nothing to switch off
	mask := net.CIDRMask(network.Bits(), 32)
	for _, step := range []struct {
		call uint
		set  func(*unix.Ifreq) error
	}{
		{unix.SIOCSIFADDR, func(r *unix.Ifreq) error { return r.SetInet4Addr(addr.AsSlice()) }},
		{unix.SIOCSIFNETMASK, func(r *unix.Ifreq) error { return r.SetInet4Addr(mask) }},
		{unix.SIOCSIFFLAGS, func(r *unix.Ifreq) error { r.SetUint16(unix.IFF_UP | unix.IFF_RUNNING); return nil }},
	} {
		r, err := unix.NewIfreq(Interface)
		if err == nil {
			err = step.set(r)
		}
		if err == nil {
			err = unix.IoctlIfreq(fd, step.call, r)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// noIPv6Address keeps the kernel from giving the device a link-local address, and with it routes that nobody needs.
func noIPv6Address() error {
	i, err := net.InterfaceByName(Interface)
	if err != nil {
		return err
	}
	const addrGenMode, none = 8, 1 // IFLA_INET6_ADDR_GEN_MODE, IN6_ADDR_GEN_MODE_NONE
	attr := func(kind uint16, content []byte) []byte {
		b := binary.NativeEndian.AppendUint16(nil, uint16(4+len(content)))
		b = append(binary.NativeEndian.AppendUint16(b, kind), content...)
		return append(b, make([]byte, (4-len(b)%4)%4)...)
	}
	body := make([]byte, unix.SizeofIfInfomsg)
	binary.NativeEndian.PutUint32(body[4:], uint32(i.Index))
	body = append(body, attr(unix.IFLA_AF_SPEC, attr(unix.AF_INET6, attr(addrGenMode, []byte{none})))...)
	message := make([]byte, unix.SizeofNlMsghdr)
	h := (*unix.NlMsghdr)(unsafe.Pointer(&message[0]))
	h.Len, h.Type, h.Flags, h.Seq = uint32(len(message)+len(body)), unix.RTM_NEWLINK, unix.NLM_F_REQUEST|unix.NLM_F_ACK, 1

	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 2})
	if err := unix.Sendto(fd, append(message, body...), 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return err
	}
	answer := make([]byte, 4096)
	n, _, err := unix.Recvfrom(fd, answer, 0)
	if err != nil {
		return err
	}
	if n >= unix.SizeofNlMsghdr+4 {
		if code := int32(binary.NativeEndian.Uint32(answer[unix.SizeofNlMsghdr:])); code < 0 {
			return unix.Errno(-code)
		}
	}
	return nil
}
