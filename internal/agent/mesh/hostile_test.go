package mesh

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/conn"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
)

// forger is a machine's socket whose datagrams can have another source. It counts what is sent to the nodes' own
// addresses, which a kernel would route back into nodes0.
type forger struct {
	*agenttest.Machine
	only   string // the real source of those that are forged; empty: all
	as     atomic.Pointer[netip.AddrPort]
	forged atomic.Int64
	looped atomic.Int64
}

func (f *forger) Open(port uint16) ([]conn.ReceiveFunc, uint16, error) {
	fns, actual, err := f.Machine.Open(port)
	if err != nil {
		return fns, actual, err
	}
	in := fns[0]
	fns[0] = func(bufs [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		n, err := in(bufs, sizes, eps)
		if as := f.as.Load(); as != nil {
			for i := range n {
				if sizes[i] > 0 && (f.only == "" || eps[i].DstIP().String() == f.only) {
					eps[i], _ = f.ParseEndpoint(as.String())
					f.forged.Add(1)
				}
			}
		}
		return n, err
	}
	return fns, actual, err
}

func (f *forger) Send(bufs [][]byte, to conn.Endpoint) error {
	if a := to.DstIP(); netip.MustParsePrefix("100.97.0.0/24").Contains(a) || netip.MustParsePrefix("100.98.0.0/16").Contains(a) {
		f.looped.Add(int64(len(bufs)))
		return nil
	}
	return f.Machine.Send(bufs, to)
}

// feed is a tunnel device that packets can be put into.
type feed struct {
	*agenttest.Cable
	q      chan []byte
	closed chan struct{}
	once   sync.Once
}

func (*feed) BatchSize() int { return batch }

func (l *feed) Close() error { l.once.Do(func() { close(l.closed) }); return l.Cable.Close() }

func (l *feed) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	select {
	case p := <-l.q:
		sizes[0] = copy(bufs[0][offset:], p)
		return 1, nil
	case <-l.closed:
		return 0, io.EOF
	}
}

func (w *world) startWith(a *node) (*forger, *feed) {
	w.t.Helper()
	l := &feed{Cable: a.host.TUN.Plug(), q: make(chan []byte, 500), closed: make(chan struct{})}
	f := &forger{Machine: a.machine}
	memory, err := Divide(w.limit)
	if err != nil {
		w.t.Fatal(err)
	}
	a.mesh, err = Start(Options{PrivateKey: a.private, Port: a.port, Memory: memory, TUN: l, Bind: f, Now: time.Now,
		Log: slog.New(slog.NewTextHandler(logTo{w.t, nil}, nil))}, w.list(a))
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(a.mesh.Close)
	return f, l
}

// A valid datagram whose outer source is an address of the nodes would send the answers into the own tunnel, for ever.
func TestAForgedSourceInsideTheNetworkIsNoEndpoint(t *testing.T) {
	for _, source := range []string{"100.97.0.4:27812", "100.98.1.4:27812"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			w, a, b, g1, g2 := home(t, 0)
			w.start(b, g1, g2)
			f, _ := w.startWith(a)
			both(t, a, b, "direct", 25*time.Second)
			at := netip.MustParseAddrPort(source)
			f.only = "192.168.1.4"
			f.as.Store(&at)
			eventually(t, "a forged datagram", 20*time.Second, func() bool { return f.forged.Load() > 3 })
			time.Sleep(200 * time.Millisecond)
			if at := a.mesh.outside.endpoints()[b.Key]; at.Addr().String() != "192.168.1.4" {
				t.Errorf("the endpoint is %s", at)
			}
			if n := f.looped.Load(); n > 0 {
				t.Errorf("%d datagrams went to the nodes' own addresses", n)
			}
		})
	}
}

func TestNothingIsSentIntoTheOwnNetwork(t *testing.T) {
	w := newWorld(t, 0)
	a := w.add(3, "a", "", "nat", false)
	f, _ := w.startWith(a)
	for _, at := range []string{"100.97.0.9:27812", "100.98.0.9:27812"} {
		to, _ := f.ParseEndpoint(at)
		if err := a.mesh.questions.bind.Send([][]byte{make([]byte, 96)}, to); err == nil || f.looped.Load() > 0 {
			t.Errorf("%s: %v", at, err)
		}
	}
}

// A forged source moves the endpoint of the only gateway just when it restarts.
func TestAWrongEndpointIsLeftAgain(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0)
	g := w.add(1, "g1", "", "203.0.113.1", true)
	a := w.add(3, "a", "192.168.1.3", "nat", false)
	w.start(g)
	f, _ := w.startWith(a)
	eventually(t, "up", 25*time.Second, func() bool { return a.way(g) == "gateway g1" })
	at := netip.MustParseAddrPort("203.0.113.99:27812")
	f.as.Store(&at)
	eventually(t, "a forged datagram", 20*time.Second, func() bool { return a.mesh.outside.endpoints()[g.Key] == at })
	g.mesh.Close()
	f.as.Store(nil)
	time.Sleep(2 * time.Second)
	w.start(g)
	eventually(t, "it is called at its own address again", 40*time.Second, func() bool { return a.way(g) == "gateway g1" })
}

// offline is a node with a hundred others that are not there, and one that is.
func offline(t *testing.T) (w *world, a, b, g *node, l *feed) {
	w = newWorld(t, 0)
	w.limit = MinLimit
	g = w.add(1, "g1", "", "203.0.113.1", true)
	a = w.add(3, "a", "", "nat", false)
	b = w.add(4, "b", "", "nat", false)
	for n := byte(10); n < 110; n++ {
		w.add(n, "off", "", "nat", false)
	}
	w.start(g, b)
	_, l = w.startWith(a)
	both(t, a, b, "gateway g1", 25*time.Second)
	return
}

// works watches for a while that a reaches b.
func works(t *testing.T, a, b *node) {
	t.Helper()
	memory, _ := Divide(MinLimit)
	most := 0
	for range 100 {
		time.Sleep(100 * time.Millisecond)
		_, used := a.mesh.buffers.Used()
		most = max(most, used)
		if way := a.way(b); way != "gateway g1" {
			t.Fatalf("the way to the node that is there: %s, with %d of %d buffers in use", way, used, memory.send)
		}
	}
	t.Logf("at most %d of %d buffers in use", most, memory.send)
}

func TestPacketsForDeadNodesDoNotWait(t *testing.T) {
	t.Parallel()
	_, a, b, _, l := offline(t)
	for n := 10; n < 110; n++ { // they were there once
		p := a.mesh.peers[n].Load()
		a.mesh.mu.Lock()
		p.now.Store((*p.ways.Load())[0])
		a.mesh.mu.Unlock()
	}
	time.Sleep(6 * time.Second)
	for range 60 {
		for n := byte(10); n < 110; n++ {
			for range 16 {
				l.q <- raw(17, a.Addr, netip.AddrFrom4([4]byte{100, 97, 0, n}), make([]byte, 100))
			}
		}
	}
	works(t, a, b)
}

// Whoever keeps sessions from being made, a gateway for instance, gets no more than a part of the shared buffers:
// here the packets are in the tunnels already.
func TestNoSetOfNodesTakesAllBuffers(t *testing.T) {
	t.Parallel()
	_, a, b, g, _ := offline(t)
	m := a.mesh
	via := m.via[g.N()].Load()
	for range 60 {
		for n := byte(10); n < 110; n++ {
			for range 16 {
				q := m.pool.get(&m.mine, 120)
				if q == nil {
					continue
				}
				copy(q.b[:], raw(17, a.Addr, netip.AddrFrom4([4]byte{100, 97, 0, n}), make([]byte, 100)))
				via.put(q, false)
			}
			time.Sleep(200 * time.Microsecond)
		}
	}
	works(t, a, b)
}

// A gateway does not keep packets for a node that is not there.
func TestAGatewayDropsPacketsForDeadNodes(t *testing.T) {
	t.Parallel()
	_, a, b, g, _ := offline(t)
	before := g.mesh.Counts().Forwarded
	message := make([]byte, 148)
	message[0] = 1
	for n := byte(10); n < 110; n++ {
		p := make([]byte, ipHeader+udpHeader+len(message))
		header(p, len(p), protocolUDP, inner(1, 3), inner(1, n))
		p[20], p[21], p[22], p[23], p[25] = innerPort>>8, innerPort&0xff, innerPort>>8, innerPort&0xff, byte(udpHeader+len(message))
		copy(p[28:], message)
		g.mesh.pass(p)
	}
	if n := g.mesh.Counts().Forwarded - before; n > 20 { // the probes of a and b meanwhile
		t.Errorf("%d are forwarded", n)
	}
	works(t, a, b)
}

func TestEveryPeerTogetherLeavesPacketBuffers(t *testing.T) {
	w := newWorld(t, 0)
	a := w.add(3, "a", "", "nat", false)
	for n := byte(10); n < 30; n++ {
		w.add(n, "p", "", "nat", false)
	}
	w.startWith(a)
	m := a.mesh
	for i := range m.peers {
		if p := m.peers[i].Load(); p != nil {
			for m.pool.get(&p.share, 100) != nil {
			}
		}
	}
	if m.pool.get(&m.mine, 100) == nil {
		t.Error("twenty nodes took all buffers")
	}
}

func TestOneQuestionWaitsForEachPeer(t *testing.T) {
	w := newWorld(t, 0)
	g := w.add(1, "g1", "", "203.0.113.1", true)
	for n := byte(10); n < 40; n++ {
		p := w.add(n, "p", "192.168.1.9", "nat", false)
		w.directs = append(w.directs, direct{g, p, "192.168.7.7:27812"})
	}
	w.start(g)
	m := g.mesh
	for i := range m.peers { // as if each had called the public address
		if p := m.peers[i].Load(); p != nil {
			m.outside.setEndpoint(p.key, netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, byte(i)}), 40000))
		}
	}
	for range 6 {
		m.mu.Lock()
		m.tryDirect()
		m.mu.Unlock()
	}
	time.Sleep(200 * time.Millisecond)
	stacks := make([]byte, 16<<20)
	if n := bytes.Count(stacks[:runtime.Stack(stacks, true)], []byte("questions).ask(")); n > 30 {
		t.Errorf("%d questions wait for 30 peers", n)
	}
}

// A name can say anything: it is held to the rules of a literal address.
func TestAResolvedAddressIsChecked(t *testing.T) {
	w := newWorld(t, 0)
	g := w.add(1, "g1", "", "203.0.113.1", true)
	g.Endpoints[0].Host = "g1.example.org"
	a := w.add(3, "a", "", "nat", false)
	memory, _ := Divide(w.limit)
	answers := []string{"127.0.0.1", "169.254.169.254", "224.0.0.1", "100.97.0.9", "100.98.1.9", "0.0.0.0", "fe80::1", "::ffff:127.0.0.1"}
	var good atomic.Bool
	m, err := Start(Options{PrivateKey: a.private, Port: a.port, Memory: memory, TUN: a.host.TUN.Plug(), Bind: a.machine, Now: time.Now,
		Log: slog.New(slog.DiscardHandler), Resolve: func(context.Context, string) (out []netip.Addr, err error) {
			for _, s := range answers {
				out = append(out, netip.MustParseAddr(s))
			}
			if good.Load() {
				out = append(out, netip.MustParseAddr("203.0.113.44"))
			}
			return out, errors.Join()
		}}, w.list(a))
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	dial := func() string {
		p := m.peers[1].Load()
		m.mu.Lock()
		w := p.at(0)
		w.missed, w.place = misses, 0
		m.nextPlace(p, w)
		m.mu.Unlock()
		time.Sleep(100 * time.Millisecond)
		return m.outside.endpoints()[g.Key].String()
	}
	if at := dial(); at != "203.0.113.1:27812" {
		t.Errorf("it dials %s", at)
	}
	good.Store(true)
	if at := dial(); at != "203.0.113.44:27812" {
		t.Errorf("it dials %s, not the good one of the answers", at)
	}
}
