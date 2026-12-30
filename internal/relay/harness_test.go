package relay

// Tests of qits-gateway-service's data plane, with the socket in the place of its WireGuard.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"

	"qits.wohlben.eu/nodes-control-goservice/internal/relay/flowlog"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/forward"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/kerneltcp"
	relaynetstack "qits.wohlben.eu/nodes-control-goservice/internal/relay/netstack"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

const (
	peerAddr = "100.97.0.2"
	dnsAlias = "dev-dns"
)

// world is the shared network: the names, and the local listeners that stand for the addresses in it.
type world struct {
	dnsUp   atomic.Bool
	mu      sync.Mutex
	targets map[string]string // "proto ip:port" to a local address
}

func (w *world) lookup(_ context.Context, host string) ([]netip.Addr, error) {
	if host == dnsAlias && w.dnsUp.Load() {
		return []netip.Addr{netip.MustParseAddr("10.231.1.53")}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func (w *world) set(what, local string) { w.mu.Lock(); defer w.mu.Unlock(); w.targets[what] = local }

func (w *world) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	w.mu.Lock()
	local, ok := w.targets[network+" "+addr]
	if !ok {
		local = w.targets[network+" closed"]
	}
	w.mu.Unlock()
	var d net.Dialer
	return d.DialContext(ctx, network, local)
}

func newWorld(t *testing.T) *world {
	w := &world{targets: map[string]string{
		"tcp 10.231.0.5:443":   tcpService(t, "tcp-service"),
		"udp 10.231.1.53:5300": udpService(t, "the-dns"),
		"tcp 10.231.1.53:5300": tcpService(t, "the-dns"),
		"tcp closed":           closedPort(t),
	}}
	w.dnsUp.Store(true)
	return w
}

func share() wire.Share {
	at := func(s string) netip.Addr { return netip.MustParseAddr(s) }
	return wire.Share{Subnet: netip.MustParsePrefix("10.231.0.0/20"), Ports: []uint16{443}, DNS: dnsAlias + ":5300",
		Services: []netip.Addr{at("10.231.0.5"), at("10.231.0.6"), at("10.231.0.7")}}
}

// relayed is a relay with its directories, and the agent's end of the socket.
type relayed struct {
	*Relay
	dir  string
	stop func()

	mu     sync.Mutex
	status []wire.Status // what the agent was told
	leave  func()        // ends the agent
	send   func([]byte)  // a packet of a node, as it is
}

func (g *relayed) write(t *testing.T, s wire.Share) {
	t.Helper()
	check := ""
	if len(s.CheckPorts) > 0 {
		check = fmt.Sprintf(`,"checkPorts":%s`, strings.ReplaceAll(fmt.Sprint(s.CheckPorts), " ", ","))
	}
	raw := []byte(fmt.Sprintf(`{"subnet":%q,"ports":%s%s,"dns":%q,"services":%s}`, s.Subnet, strings.ReplaceAll(fmt.Sprint(s.Ports), " ", ","), check, s.DNS, list(s.Services)))
	path := filepath.Join(g.dir, wire.ShareFile)
	if err := errors.Join(os.WriteFile(path+".new", raw, 0o600), os.Rename(path+".new", path)); err != nil {
		t.Fatal(err)
	}
}

func list(all []netip.Addr) string {
	out := []string{}
	for _, a := range all {
		out = append(out, fmt.Sprintf("%q", a))
	}
	return "[" + strings.Join(out, ",") + "]"
}

func (g *relayed) told() (s wire.Status) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.status) > 0 {
		s = g.status[len(g.status)-1]
	}
	return s
}

func (g *relayed) file() wire.Status {
	raw, _ := os.ReadFile(filepath.Join(g.dir, wire.StatusFile))
	s, _ := wire.ParseStatus(raw)
	return s
}

// startRelay starts one in front of a world, and the agent with another node behind it.
func startRelay(t *testing.T, w *world, rec *flows, more ...func(*Options)) (*relayed, *peer) {
	t.Helper()
	dir, err := os.MkdirTemp("", "rly") // the path of a socket is short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	g := &relayed{dir: dir}
	g.write(t, share())
	p := g.agent(t)
	g.startInstance(t, w, rec, more...)
	return g, p
}

// startInstance starts a relay process against g's existing agent socket and directories.
func (g *relayed) startInstance(t *testing.T, w *world, rec *flows, more ...func(*Options)) {
	t.Helper()
	o := Options{
		SocketDir: g.dir, ShareDir: g.dir, StatusDir: g.dir, Log: slog.New(slog.DiscardHandler), Lookup: w.lookup, Dial: w.dial, Flows: rec.add,
		Pressure: func() bool { return false }, Look: 10 * time.Millisecond, Test: 100 * time.Millisecond, TestFirst: 20 * time.Millisecond,
	}
	for _, f := range more {
		f(&o)
	}
	before := o.Adjust
	o.Adjust = func(f *forward.Forwarder) {
		f.AliasTTL = -1 // follow the names at once
		if before != nil {
			before(f)
		}
	}
	g.mu.Lock()
	g.status = nil
	g.mu.Unlock()
	var err error
	if g.Relay, err = start(&o); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { defer close(ended); _ = g.run(ctx) }()
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Error("the relay does not end")
		}
	})
	g.stop = stop
	t.Cleanup(stop)
	waitUntil(t, "the agent has the relay, which knows the network", func() bool { s := g.told(); return s.Connected && s.Services == 3 })
}

// kill ends the relay abruptly without writing any further packets to the agent, like SIGKILL.
func (g *relayed) kill() {
	if c := g.link.conn.Swap(nil); c != nil {
		_ = c.Close()
	}
	g.stop()
}

// peer is another node: its own network stack at the agent's end of the socket.
type peer struct{ net *netstack.Net }

// agent listens, and hands the packets of one node to the relay that calls.
func (g *relayed) agent(t *testing.T) *peer {
	t.Helper()
	path := filepath.Join(g.dir, wire.Socket)
	_ = os.Remove(path)
	ln, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: path, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	dev, stack, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr(peerAddr)}, nil, wire.MTU)
	if err != nil {
		t.Fatal(err)
	}
	var conn atomic.Pointer[net.UnixConn]
	go func() {
		for {
			c, err := ln.AcceptUnix()
			if err != nil {
				return
			}
			enlarge(c)
			conn.Store(c)
			buf := make([]byte, 2048)
			for {
				n, err := c.Read(buf)
				if err != nil {
					break
				}
				if !wire.IsStatus(buf[:n]) {
					_, _ = dev.Write([][]byte{append([]byte(nil), buf[:n]...)}, 0)
				} else if s, err := wire.ParseStatus(buf[:n]); err != nil {
					t.Errorf("a status that cannot be read: %v", err)
				} else {
					g.mu.Lock()
					g.status = append(g.status, s)
					g.mu.Unlock()
				}
			}
		}
	}()
	go func() {
		bufs, sizes := [][]byte{make([]byte, 2048)}, []int{0}
		for {
			if _, err := dev.Read(bufs, sizes, 0); err != nil {
				return
			}
			if c := conn.Load(); c != nil {
				_, _ = c.Write(bufs[0][:sizes[0]])
			}
		}
	}()
	g.send = func(p []byte) {
		if c := conn.Load(); c != nil {
			_, _ = c.Write(p)
		}
	}
	g.leave = sync.OnceFunc(func() {
		_ = ln.Close()
		if c := conn.Load(); c != nil {
			_ = c.Close()
		}
		_ = dev.Close()
	})
	t.Cleanup(g.leave)
	return &peer{stack}
}

// tcpService answers every line with "<name>:<line>".
func tcpService(t *testing.T, name string) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					fmt.Fprintf(c, "%s:%s", name, line)
				}
			}()
		}
	}()
	return l.Addr().String()
}

// udpService answers every datagram with "<name>:<datagram>".
func udpService(t *testing.T, name string) string {
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := c.ReadFrom(buf)
			if err != nil {
				return
			}
			_, _ = c.WriteTo(append([]byte(name+":"), buf[:n]...), from)
		}
	}()
	return c.LocalAddr().String()
}

func closedPort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

type flows struct {
	mu   sync.Mutex
	list []flowlog.Record
}

func (f *flows) add(r flowlog.Record) {
	f.mu.Lock()
	f.list = append(f.list, r)
	f.mu.Unlock()
}

// waitFor returns the first final record matching match, waiting up to 10 s.
func (f *flows) waitFor(t *testing.T, what string, match func(flowlog.Record) bool) flowlog.Record {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		for _, r := range f.list {
			if !r.Interim && match(r) {
				f.mu.Unlock()
				return r
			}
		}
		f.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no flow record for %s; records: %+v", what, f.list)
	return flowlog.Record{}
}

func (p *peer) tcp(t *testing.T, addr, line string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := p.net.DialContextTCPAddrPort(ctx, netip.MustParseAddrPort(addr))
	if err != nil {
		return "", err
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(c, "%s\n", line); err != nil {
		return "", err
	}
	got, err := bufio.NewReader(c).ReadString('\n')
	return strings.TrimSpace(got), err
}

func (p *peer) udp(t *testing.T, addr, msg string) (string, error) {
	t.Helper()
	c, err := p.net.DialUDPAddrPort(netip.AddrPort{}, netip.MustParseAddrPort(addr))
	if err != nil {
		return "", err
	}
	defer c.Close()
	buf := make([]byte, 2048)
	// The first datagram may race the handshake: send again until answered.
	for range 10 {
		if _, err := c.Write([]byte(msg)); err != nil {
			return "", err
		}
		_ = c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		n, err := c.Read(buf)
		if err == nil {
			return string(buf[:n]), nil
		}
	}
	return "", errors.New("no UDP answer")
}

func isRefused(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "refused") || strings.Contains(err.Error(), "reset"))
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// standInKernel is a second network stack in the kernel's place, so these
// tests need no NET_ADMIN. Its accepted connections implement Abort() so
// kerneltcp.Conn.Abort() sends real TCP RSTs.
func standInKernel(mtu int) (tun.Device, net.Listener, error) {
	dev, err := relaynetstack.New(kerneltcp.Local, mtu)
	if err != nil {
		return nil, nil, err
	}
	var wq waiter.Queue
	ep, tcpErr := dev.Stack.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if tcpErr != nil {
		dev.Close()
		return nil, nil, errors.New(tcpErr.String())
	}
	bind := tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(kerneltcp.Local.As4()), Port: 4000}
	if tcpErr := ep.Bind(bind); tcpErr != nil {
		ep.Close()
		dev.Close()
		return nil, nil, errors.New(tcpErr.String())
	}
	if tcpErr := ep.Listen(1024); tcpErr != nil {
		ep.Close()
		dev.Close()
		return nil, nil, errors.New(tcpErr.String())
	}
	ln := &standInListener{
		ep:     ep,
		wq:     &wq,
		addr:   net.TCPAddrFromAddrPort(netip.AddrPortFrom(kerneltcp.Local, 4000)),
		closed: make(chan struct{}),
	}
	return dev, ln, nil
}

type standInListener struct {
	ep     tcpip.Endpoint
	wq     *waiter.Queue
	addr   net.Addr
	closed chan struct{}
	once   sync.Once
}

func (l *standInListener) Accept() (net.Conn, error) {
	ep, wq, err := l.ep.Accept(nil)
	if _, ok := err.(*tcpip.ErrWouldBlock); ok {
		entry, ch := waiter.NewChannelEntry(waiter.ReadableEvents | waiter.EventHUp | waiter.EventErr)
		l.wq.EventRegister(&entry)
		defer l.wq.EventUnregister(&entry)
		for {
			ep, wq, err = l.ep.Accept(nil)
			if _, ok := err.(*tcpip.ErrWouldBlock); !ok {
				break
			}
			select {
			case <-ch:
			case <-l.closed:
				return nil, net.ErrClosed
			}
		}
	}
	if err != nil {
		select {
		case <-l.closed:
			return nil, net.ErrClosed
		default:
			return nil, errors.New(err.String())
		}
	}
	return &abortableConn{TCPConn: gonet.NewTCPConn(wq, ep), ep: ep}, nil
}

func (l *standInListener) Close() error {
	l.once.Do(func() {
		close(l.closed)
		l.ep.Close()
	})
	return nil
}

func (l *standInListener) Addr() net.Addr { return l.addr }

type abortableConn struct {
	*gonet.TCPConn
	ep tcpip.Endpoint
}

func (c *abortableConn) Abort() { c.ep.Abort() }
