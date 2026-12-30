package relay

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"

	"qits.wohlben.eu/nodes-control-goservice/internal/relay/flowlog"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

func TestWhatIsOpen(t *testing.T) {
	t.Run("gVisor carries TCP", func(t *testing.T) { t.Parallel(); testWhatIsOpen(t, nil) })
	t.Run("the kernel carries TCP", func(t *testing.T) { t.Parallel(); testWhatIsOpen(t, standInKernel) })
}

func testWhatIsOpen(t *testing.T, kernel func(int) (tun.Device, net.Listener, error)) {
	w, rec := newWorld(t), &flows{}
	postgres := tcpService(t, "postgres")
	w.set("tcp 10.231.0.5:5432", postgres)
	w.set("tcp 10.231.9.9:443", postgres) // a container that is no service
	w.set("tcp 192.168.1.1:443", postgres)
	g, p := startRelay(t, w, rec, func(o *Options) { o.Kernel = kernel })
	open := func(addr, want string) {
		t.Helper()
		if got, err := p.tcp(t, addr, "hello"); err != nil || got != want+":hello" {
			t.Errorf("%s: %q, %v", addr, got, err)
		}
	}
	closed := func(addr string) {
		t.Helper()
		if got, err := p.tcp(t, addr, "x"); !isRefused(err) {
			t.Errorf("%s: %q, %v, want a refused connection", addr, got, err)
		}
	}
	open("10.231.0.5:443", "tcp-service")
	r := rec.waitFor(t, "the flow", func(r flowlog.Record) bool { return r.DstIP == "10.231.0.5" })
	if r.Node != peerAddr || r.Result != flowlog.OK || r.DstPort != 443 || r.BytesIn != 6 || r.BytesOut != 18 {
		t.Errorf("the record: %+v", r)
	}
	// A service that does not listen: the agents rely on it that this is no connection, not one that ends at once.
	closed("10.231.0.6:443")
	for _, addr := range []string{"10.231.0.5:5432", "10.231.9.9:443", "192.168.1.1:443", "10.231.0.1:443", "10.231.0.1:80"} {
		closed(addr)
	}
	if got, err := p.udp(t, "10.231.0.1:53", "query"); err != nil || got != "the-dns:query" {
		t.Errorf("DNS over UDP: %q, %v", got, err)
	}
	open("10.231.0.1:53", "the-dns")
	w.dnsUp.Store(false)
	closed("10.231.0.1:53")

	// The share is another one. What cannot be read changes nothing.
	s := share()
	s.Ports, s.Services = []uint16{5432}, s.Services[:1]
	g.write(t, s)
	waitUntil(t, "another port is open", func() bool { got, _ := p.tcp(t, "10.231.0.5:5432", "a"); return got == "postgres:a" })
	closed("10.231.0.5:443")
	for _, bad := range []string{"", "{", `{"subnet":"10.231.0.0/20","ports":[],"services":[]}`, `{"subnet":"10.231.0.0/20","ports":[443],"services":["8.8.8.8"]}`} {
		if err := os.WriteFile(filepath.Join(g.dir, wire.ShareFile), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		open("10.231.0.5:5432", "postgres")
	}
	if err := os.Remove(filepath.Join(g.dir, wire.ShareFile)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	open("10.231.0.5:5432", "postgres")
}

// The relay says that it works only while a connection through it reaches a service and the agent takes its packets.
func TestTheStatus(t *testing.T) {
	w, rec := newWorld(t), &flows{}
	listening := w.targets["tcp 10.231.0.5:443"]
	w.set("tcp 10.231.0.5:443", w.targets["tcp closed"])
	g, _ := startRelay(t, w, rec, func(o *Options) { o.Kernel = standInKernel })
	waitUntil(t, "it says why not", func() bool { return strings.Contains(g.told().Problem, "10.231.0.5:443") })
	if s := g.file(); s.Check.IsValid() || !s.Worked.IsZero() || !s.Connected {
		t.Errorf("%+v", s)
	}
	w.set("tcp 10.231.0.7:443", listening)
	want := netip.MustParseAddrPort("10.231.0.7:443")
	waitUntil(t, "it works", func() bool { s := g.told(); return s.Check == want && s.Problem == "" && !s.Worked.IsZero() })
	waitUntil(t, "the file says it, too", func() bool { return g.file().Check == want })
	// Another service that comes back is no reason to name another one.
	w.set("tcp 10.231.0.5:443", listening)
	time.Sleep(300 * time.Millisecond)
	if s := g.told(); s.Check != want {
		t.Errorf("%+v", s)
	}
	for _, r := range rec.list {
		t.Errorf("its own connections are in the log: %+v", r)
	}

	// Without the agent it does not work, whatever it reaches.
	g.leave()
	waitUntil(t, "the agent is gone", func() bool { return !g.file().Connected })
	before := g.file().Worked
	time.Sleep(300 * time.Millisecond)
	if s := g.file(); !s.Worked.Equal(before) || !s.Check.IsValid() {
		t.Errorf("%+v, worked before at %s", s, before)
	}
	p := g.agent(t) // the next one
	waitUntil(t, "it works again", func() bool { return g.file().Worked.After(before) })
	if got, err := p.tcp(t, "10.231.0.5:443", "again"); err != nil || got != "tcp-service:again" {
		t.Errorf("%q, %v", got, err)
	}

	s := share()
	s.Services = nil
	g.write(t, s)
	waitUntil(t, "no service is left", func() bool { s := g.told(); return !s.Check.IsValid() && s.Services == 0 && s.Problem != "" })
}

// Nobody else is the tester: what a node sends with that address goes nowhere, and neither the log nor the status has it.
func TestNobodyElseIsTheTester(t *testing.T) {
	w, rec := newWorld(t), &flows{}
	w.set("tcp 10.231.0.9:443", w.targets["tcp 10.231.0.5:443"])
	var mu sync.Mutex
	dialled := 0
	s := share()
	s.Services = append(s.Services, netip.MustParseAddr("10.231.0.9")) // the test of the relay itself is content with the first
	g, _ := startRelay(t, w, rec, func(o *Options) {
		dial := o.Dial
		o.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == "10.231.0.9:443" {
				mu.Lock()
				dialled++
				mu.Unlock()
			}
			return dial(ctx, network, addr)
		}
	})
	g.write(t, s)
	waitUntil(t, "the fourth service", func() bool { return g.told().Services == 4 })
	count := func() int { mu.Lock(); defer mu.Unlock(); return dialled }
	g.send(syn(tester, "10.231.0.9", 443))
	time.Sleep(200 * time.Millisecond)
	if n := count(); n != 0 {
		t.Errorf("a node that says it is the tester got %d connections", n)
	}
	g.send(syn(peerAddr, "10.231.0.9", 443)) // the same packet of a node
	waitUntil(t, "a node gets one", func() bool { return count() == 1 })
}

// syn is the first packet of a TCP connection.
func syn(from, to string, port uint16) []byte {
	b := make([]byte, 40)
	b[0], b[3], b[8], b[9] = 0x45, 40, 64, 6
	src, dst := netip.MustParseAddr(from).As4(), netip.MustParseAddr(to).As4()
	copy(b[12:], src[:])
	copy(b[16:], dst[:])
	binary.BigEndian.PutUint16(b[20:], 40000)
	binary.BigEndian.PutUint16(b[22:], port)
	b[32], b[33] = 0x50, 2
	binary.BigEndian.PutUint16(b[34:], 65535)
	sum := func(parts ...[]byte) uint16 {
		n := uint32(0)
		for _, p := range parts {
			for i := 0; i < len(p); i += 2 {
				n += uint32(p[i])<<8 | uint32(p[i+1])
			}
		}
		for n > 0xffff {
			n = n>>16 + n&0xffff
		}
		return ^uint16(n)
	}
	binary.BigEndian.PutUint16(b[10:], sum(b[:20]))
	binary.BigEndian.PutUint16(b[36:], sum(b[12:20], []byte{0, 6, 0, 20}, b[20:]))
	return b
}

// silentService accepts connections, replies "ok\n" to the first line, and then
// reads silently until the peer resets or closes the connection.
func silentService(t *testing.T) (addr string, errs <-chan error) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	ch := make(chan error, 4)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				if _, err := r.ReadString('\n'); err != nil {
					ch <- err
					return
				}
				if _, err := fmt.Fprint(c, "ok\n"); err != nil {
					ch <- err
					return
				}
				_, err := r.ReadByte()
				ch <- err
			}()
		}
	}()
	return l.Addr().String(), ch
}

func isReset(err error) bool {
	return err != nil && (errors.Is(err, syscall.ECONNRESET) || strings.Contains(err.Error(), "reset"))
}

// On an orderly stop, an idle TCP connection with no keepalive ends with a reset
// on both sides within seconds, and a replacement relay serves new connections (nodes-54).
func TestOrderlyStopResetsIdleConnections(t *testing.T) {
	t.Run("gVisor carries TCP", func(t *testing.T) { t.Parallel(); testOrderlyStop(t, nil) })
	t.Run("the kernel carries TCP", func(t *testing.T) { t.Parallel(); testOrderlyStop(t, standInKernel) })
}

func testOrderlyStop(t *testing.T, kernel func(int) (tun.Device, net.Listener, error)) {
	w, rec := newWorld(t), &flows{}
	svcAddr, upstreamErr := silentService(t)
	w.set("tcp 10.231.0.6:443", svcAddr)
	g, p := startRelay(t, w, rec, func(o *Options) { o.Kernel = kernel })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := p.net.DialContextTCPAddrPort(ctx, netip.MustParseAddrPort("10.231.0.6:443"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := fmt.Fprint(c, "hi\n"); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "ok\n" {
		t.Fatalf("handshake: %q, %v", line, err)
	}

	peerErr := make(chan error, 1)
	go func() {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		_, err := c.Read(make([]byte, 1))
		peerErr <- err
	}()

	g.stop()

	select {
	case err := <-peerErr:
		if !isReset(err) {
			t.Errorf("peer got %v, want a reset", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("peer connection hung after orderly relay stop")
	}
	select {
	case err := <-upstreamErr:
		if !isReset(err) {
			t.Errorf("upstream got %v, want a reset", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upstream connection hung after orderly relay stop")
	}
	r := rec.waitFor(t, "the aborted flow", func(r flowlog.Record) bool { return r.DstIP == "10.231.0.6" })
	if r.Result != flowlog.Reset {
		t.Errorf("flow result = %q, want %q", r.Result, flowlog.Reset)
	}

	// A replacement relay takes over and serves new connections.
	g.startInstance(t, w, rec, func(o *Options) { o.Kernel = kernel })
	if got, err := p.tcp(t, "10.231.0.5:443", "after"); err != nil || got != "tcp-service:after" {
		t.Fatalf("replacement relay: %q, %v", got, err)
	}
}

// After a kill (SIGKILL), a new relay cannot reset a completely silent connection
// without keepalive, but answers any packet of that unknown connection with a TCP reset (nodes-54).
func TestKilledRelayResetsOnNextPacket(t *testing.T) {
	t.Run("gVisor carries TCP", func(t *testing.T) { t.Parallel(); testKilledRelay(t, nil) })
	t.Run("the kernel carries TCP", func(t *testing.T) { t.Parallel(); testKilledRelay(t, standInKernel) })
}

func testKilledRelay(t *testing.T, kernel func(int) (tun.Device, net.Listener, error)) {
	w, rec := newWorld(t), &flows{}
	svcAddr, _ := silentService(t)
	w.set("tcp 10.231.0.6:443", svcAddr)
	g, p := startRelay(t, w, rec, func(o *Options) { o.Kernel = kernel })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, err := p.net.DialContextTCPAddrPort(ctx, netip.MustParseAddrPort("10.231.0.6:443"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := fmt.Fprint(c, "hi\n"); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "ok\n" {
		t.Fatalf("handshake: %q, %v", line, err)
	}

	g.kill()
	g.startInstance(t, w, rec, func(o *Options) { o.Kernel = kernel })
	if got, err := p.tcp(t, "10.231.0.5:443", "fresh"); err != nil || got != "tcp-service:fresh" {
		t.Fatalf("new relay: %q, %v", got, err)
	}

	// While the peer stays completely silent, no packet reaches the new relay so the connection hangs.
	_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, err := c.Read(make([]byte, 1)); !isTimeout(err) {
		t.Fatalf("silent connection after kill got %v, want timeout", err)
	}

	// Once the peer sends a non-SYN packet, the new relay answers with a TCP reset.
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("ping\n")); err != nil && !isReset(err) {
		t.Fatalf("write after kill: %v", err)
	}
	if _, err := c.Read(make([]byte, 1)); !isReset(err) {
		t.Fatalf("read after non-SYN packet got %v, want reset", err)
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// CheckPorts keeps health checks on open-to-all ports so a restricted port cannot hijack check.
func TestCheckPortsPrefersOpenPorts(t *testing.T) {
	t.Parallel()
	w, rec := newWorld(t), &flows{}
	svcAddr, _ := silentService(t)
	w.set("tcp 10.231.0.99:5432", svcAddr)
	// Do NOT register 10.231.0.99:443 yet; only 5432 answers.
	g, _ := startRelay(t, w, rec, func(o *Options) {
		o.TestFirst = 50 * time.Millisecond
		o.Test = 50 * time.Millisecond
	})
	g.write(t, wire.Share{
		Subnet:     netip.MustParsePrefix("10.231.0.0/20"),
		Ports:      []uint16{443, 5432},
		CheckPorts: []uint16{443},
		Services:   []netip.Addr{netip.MustParseAddr("10.231.0.99")},
	})
	waitUntil(t, "relay saw 1 service", func() bool { return g.told().Services == 1 })
	time.Sleep(250 * time.Millisecond)
	if c := g.told().Check; c.IsValid() {
		t.Fatalf("restricted port 5432 hijacked check: %s", c)
	}

	// Once open port 443 answers, check picks 443.
	w.set("tcp 10.231.0.99:443", svcAddr)
	waitUntil(t, "check reaches 443", func() bool { return g.told().Check == netip.MustParseAddrPort("10.231.0.99:443") })

	// When CheckPorts is empty (restricted-only share), tester falls back to Ports.
	g.write(t, wire.Share{
		Subnet:   netip.MustParsePrefix("10.231.0.0/20"),
		Ports:    []uint16{5432},
		Services: []netip.Addr{netip.MustParseAddr("10.231.0.99")},
	})
	waitUntil(t, "check falls back to 5432", func() bool { return g.told().Check == netip.MustParseAddrPort("10.231.0.99:5432") })
}
