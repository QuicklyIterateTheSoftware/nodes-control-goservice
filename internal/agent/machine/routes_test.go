package machine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/uses"
)

var apps = netip.MustParsePrefix("10.231.0.0/20")

// line is one of /proc/net/route.
func line(by, to, via string) string {
	p := netip.MustParsePrefix(to)
	hex := func(a []byte) string { return fmt.Sprintf("%08X", binary.NativeEndian.Uint32(a)) }
	return fmt.Sprintf("%s\t%s\t%s\t0001\t0\t0\t0\t%s\t0\t0\t0\n", by, hex(p.Addr().AsSlice()), hex(netip.MustParseAddr(via).AsSlice()), hex(net.CIDRMask(p.Bits(), 32)))
}

func TestWhatStandsInTheWay(t *testing.T) {
	const none = "0.0.0.0"
	head := "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n"
	fine := head + line("eth0", "0.0.0.0/0", "192.168.1.1") + line("qits0", "10.231.0.0/20", none) + line("wg1", "10.0.0.0/8", none) + line("eth0", "192.168.1.0/24", none) +
		line(Interface, "10.231.0.0/21", none)
	at := map[string][]netip.Prefix{"eth0": {netip.MustParsePrefix("192.168.1.20/24")}, Interface: {netip.MustParsePrefix("100.97.0.2/24")}, "docker0": {netip.MustParsePrefix("172.17.0.1/16")}}
	dns := "search x\nnameserver 10.255.255.254\nnameserver 100.96.0.1\nnameserver fd00::1\nnameserver\n"
	if err := obstacle(apps, at, fine, dns); err != nil {
		t.Error(err)
	}
	for name, err := range map[string]error{
		"a more specific route":   obstacle(apps, at, fine+line("wg0", "10.231.4.0/24", none), dns),
		"half of it":              obstacle(apps, at, fine+line("wg0", "10.231.8.0/21", none), dns),
		"the gateway":             obstacle(apps, at, fine+line("eth0", "0.0.0.0/0", "10.231.0.9"), dns),
		"a DNS server":            obstacle(apps, at, fine, "nameserver 10.231.7.1"),
		"a LAN inside":            obstacle(apps, map[string][]netip.Prefix{"eth0": {netip.MustParsePrefix("10.231.3.7/24")}}, fine, dns),
		"a LAN around":            obstacle(apps, map[string][]netip.Prefix{"eth0": {netip.MustParsePrefix("10.1.0.7/8")}}, fine, dns),
		"a network of containers": obstacle(apps, map[string][]netip.Prefix{"br-0123456789ab": {netip.MustParsePrefix("10.231.0.1/16")}}, fine, dns),
	} {
		if err == nil {
			t.Errorf("%s does not stand in the way", name)
		}
	}
	if by := reserve(apps, fine); by != "qits0" {
		t.Errorf("the other way is %q", by)
	}
	if by := reserve(apps, head+line("eth0", "0.0.0.0/0", "192.168.1.1")+line("a", "10.231.0.0/21", none)+line("b", "10.231.8.0/21", none)+line(Interface, "10.231.0.0/20", none)); by != "" {
		t.Errorf("the other way is %q", by)
	}
}

func TestHalves(t *testing.T) {
	for subnet, want := range map[string]string{
		"10.231.0.0/20":     "[10.231.0.0/21 10.231.8.0/21]",
		"172.16.0.0/16":     "[172.16.0.0/17 172.16.128.0/17]",
		"192.168.7.240/28":  "[192.168.7.240/29 192.168.7.248/29]",
		"172.16.255.128/25": "[172.16.255.128/26 172.16.255.192/26]",
	} {
		if got := fmt.Sprint(halves(netip.MustParsePrefix(subnet))); got != want {
			t.Errorf("%s: %s", subnet, got)
		}
	}
}

const inNamespace = "NODES_TEST_NAMESPACE"

// With a real kernel, in a network namespace of its own. Where a container may not have one, this has to run on a machine:
// go test -c ./internal/agent/machine && sudo ./machine.test -test.run Kernel -test.v
func TestRoutesOfTheKernel(t *testing.T) {
	if os.Getenv(inNamespace) == "" {
		cmd := exec.CommandContext(t.Context(), "/proc/self/exe", "-test.run=^TestRoutesOfTheKernel$", "-test.v")
		cmd.Env = append(os.Environ(), inNamespace+"=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags: syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET, Pdeathsig: syscall.SIGKILL,
			UidMappings: []syscall.SysProcIDMap{{HostID: os.Getuid(), Size: 1}}, GidMappings: []syscall.SysProcIDMap{{HostID: os.Getgid(), Size: 1}},
		}
		out, err := cmd.CombinedOutput()
		if exit := (*exec.ExitError)(nil); err != nil && !errors.As(err, &exit) {
			t.Skipf("this kernel gives no network namespace to a test: %v", err)
		}
		if text := string(out); strings.Contains(text, "--- SKIP") {
			t.Skip(text)
		} else if err != nil {
			t.Error(text)
		}
		return
	}
	runtime.LockOSThread()
	network := netip.MustParsePrefix("100.97.0.0/24")
	me := netip.MustParseAddr("100.97.0.2")
	dev, err := Tunnel(me, network, 1280)
	if err != nil {
		t.Skipf("no tunnel device: %v", err)
	}
	r := Routes{Addr: me}
	if err := r.Obstacle(apps); err != nil {
		t.Fatal(err)
	}
	// The way of the old VPN, here by the loopback device.
	lo, err := net.InterfaceByName("lo")
	if err != nil {
		t.Fatal(err)
	}
	if err := up("lo"); err != nil {
		t.Fatal(err)
	}
	if err := netlink(unix.RTM_NEWROUTE, unix.NLM_F_CREATE, message(apps, lo.Index)); err != nil {
		t.Fatal(err)
	}
	if by := r.Reserve(apps); by != "lo" {
		t.Errorf("the other way is %q", by)
	}
	count := func() (n int) {
		for _, e := range routes(read("/proc/net/route")) {
			if e.by == Interface && apps.Contains(e.to.Addr()) {
				n++
			}
		}
		return n
	}
	for range 2 {
		if err := r.Add(apps); err != nil || count() != 2 {
			t.Fatalf("%v, %d routes", err, count())
		}
	}
	if err := r.Obstacle(apps); err != nil {
		t.Errorf("its own routes: %v", err)
	}
	// Packets for both halves go into the tunnel, with this machine's address.
	packets := make(chan [2]netip.Addr, 100)
	go func() {
		bufs, sizes := make([][]byte, dev.BatchSize()), make([]int, dev.BatchSize())
		for i := range bufs {
			bufs[i] = make([]byte, 2048)
		}
		for {
			n, err := dev.Read(bufs, sizes, 16)
			if err != nil {
				return
			}
			for i := range n {
				if p := bufs[i][16 : 16+sizes[i]]; len(p) >= 20 && p[0]>>4 == 4 {
					packets <- [2]netip.Addr{netip.AddrFrom4([4]byte(p[12:16])), netip.AddrFrom4([4]byte(p[16:20]))}
				}
			}
		}
	}()
	sees := func(what, by string, at string, want bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		to := netip.MustParseAddrPort(at)
		if r.Connect(ctx, by, to) == nil {
			t.Errorf("%s: a connection to nobody", what)
		}
		got := false
		for len(packets) > 0 {
			p := <-packets
			got = got || p == [2]netip.Addr{me, to.Addr()}
		}
		if got != want {
			t.Errorf("%s: in the tunnel %v", what, got)
		}
	}
	sees("the first half", uses.Routed, "10.231.0.7:443", true)
	sees("the second half", uses.Routed, "10.231.15.7:443", true)
	if err := r.Remove(apps); err != nil || count() != 0 {
		t.Errorf("%v, %d routes are left", err, count())
	}
	if err := r.Remove(apps); err != nil {
		t.Errorf("once more: %v", err)
	}
	if r.Reserve(apps) != "lo" {
		t.Error("the other route is gone, too")
	}
	sees("by the routes, without its own", uses.Routed, "10.231.0.7:443", false)
	sees("into the tunnel, without a route", uses.Tunnel, "10.231.0.7:443", true)
	if err := r.Add(apps); err != nil {
		t.Fatal(err)
	}
	_ = dev.Close()
	if err := r.Remove(apps); err != nil || count() != 0 {
		t.Errorf("after the device: %v, %d routes", err, count())
	}
}

func up(device string) error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	q, err := unix.NewIfreq(device)
	if err != nil {
		return err
	}
	q.SetUint16(unix.IFF_UP | unix.IFF_RUNNING)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, q)
}
