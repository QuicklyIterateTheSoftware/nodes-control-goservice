package mesh

import (
	"net/netip"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

const delay = 10 * time.Millisecond

func end(t *testing.T, streams ...*agenttest.Stream) {
	t.Helper()
	for _, s := range streams {
		if err := s.End(); err != nil {
			t.Error(err)
		}
	}
}

// A connection survives every change of the path, and goes back to the direct one.
func TestAPathThatBreaksIsReplaced(t *testing.T) {
	t.Parallel()
	w, a, b, _, _ := home(t, delay)
	a.ports, b.ports = []control.Port{{TCP: true, Port: 81}, {Port: 82}}, []control.Port{{TCP: true, Port: 80}, {Port: 82}}
	w.start()
	t.Logf("direct after %s", both(t, a, b, "direct", 25*time.Second))
	there, back := agenttest.NewStream(t, a.host, b.host, 80, 8<<10), agenttest.NewStream(t, b.host, a.host, 81, 8<<10)
	beatThere, beatBack := agenttest.NewBeat(t, a.host, b.host, 82), agenttest.NewBeat(t, b.host, a.host, 82)
	time.Sleep(6 * time.Second) // the other paths prove themselves
	for _, c := range []struct {
		name, from, to, where string
		cut                   bool
		way                   string
		pause                 time.Duration
	}{
		{"the direct path is lost in one direction", "a", "b", "lan", true, "gateway g1", 5 * time.Second},
		{"and in the other", "b", "a", "lan", true, "gateway g1", time.Second},
		{"the first gateway is lost", "g1", "a", "wan", true, "gateway g2", 5 * time.Second},
		{"the direct path is back in one direction", "a", "b", "lan", false, "gateway g2", time.Second},
		{"and in the other", "b", "a", "lan", false, "direct", time.Second},
	} {
		beatThere.Mark()
		beatBack.Mark()
		w.net.Cut(c.from, c.to, c.where, c.cut)
		took := both(t, a, b, c.way, 25*time.Second)
		time.Sleep(2 * time.Second)
		for _, s := range []*agenttest.Stream{there, back} { // before the pauses are read: TCP may be silent for longer
			if err := s.Flows(20 * time.Second); err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
		}
		if beatThere.Pause() > c.pause || beatBack.Pause() > c.pause {
			t.Errorf("%s: silence of %s and %s", c.name, beatThere.Pause(), beatBack.Pause())
		}
		if way := a.way(b); way != c.way {
			t.Errorf("%s: %s", c.name, way)
		}
		t.Logf("%s: %s after %s, silence %s and %s", c.name, c.way, took, beatThere.Pause(), beatBack.Pause())
	}
	end(t, there, back)
}

// a and b are behind different routers: only gateways, then a defined connection that only a can open.
func TestOnlyOneSideCanCall(t *testing.T) {
	t.Parallel()
	w := newWorld(t, delay)
	w.add(1, "g1", "", "203.0.113.1", true)
	a, b := w.add(3, "a", "192.168.1.3", "nat", false), w.add(4, "b", "", "203.0.113.4", false)
	a.ports, b.ports = []control.Port{{TCP: true, Port: 81}}, []control.Port{{TCP: true, Port: 80}}
	w.start()
	both(t, a, b, "gateway g1", 20*time.Second)
	back := agenttest.NewStream(t, b.host, a.host, 81, 8<<10)
	back.Mark()
	w.directs = []direct{{a, b, "203.0.113.4:27812"}}
	w.apply()
	t.Logf("direct after %s, silence %s", both(t, a, b, "direct", 15*time.Second), back.Pause())
	if back.Pause() > time.Second {
		t.Errorf("a new direct connection interrupts for %s", back.Pause())
	}
	back.Mark()
	w.net.LoseMappings()
	time.Sleep(3 * time.Second)
	if back.Pause() > 4*time.Second {
		t.Errorf("after the router forgot: %s", back.Pause())
	}
	t.Logf("the router forgot everything: silence %s, way %s", back.Pause(), a.way(b))
	w.directs = nil
	back.Mark()
	w.apply()
	both(t, a, b, "gateway g1", 20*time.Second)
	if back.Pause() > time.Second {
		t.Errorf("the end of a direct connection interrupts for %s", back.Pause())
	}
	end(t, back)
}

// Two gateways reach each other, and a node that comes back finds the others again.
func TestARestart(t *testing.T) {
	t.Parallel()
	w, a, b, g1, g2 := home(t, delay)
	for _, n := range w.nodes {
		n.ports = []control.Port{{TCP: true, Port: 80}, {TCP: true, Port: 81}}
	}
	w.start()
	both(t, a, b, "direct", 25*time.Second)
	eventually(t, "the gateways", 20*time.Second, func() bool { return g1.way(g2) == "gateway g2" && g2.way(g1) == "gateway g1" })
	direct, gate := agenttest.NewStream(t, a.host, b.host, 80, 8<<10), agenttest.NewStream(t, g1.host, b.host, 81, 8<<10)
	time.Sleep(6 * time.Second)
	for name, n := range map[string]*node{"the called node": b, "a gateway": g1, "the calling node": a} {
		direct.Mark()
		gate.Mark()
		n.mesh.Close()
		time.Sleep(time.Second)
		w.start(n)
		time.Sleep(9 * time.Second)
		if direct.Pause() > 9*time.Second || gate.Pause() > 9*time.Second {
			t.Errorf("%s restarts: silence %s and %s", name, direct.Pause(), gate.Pause())
		}
		t.Logf("%s restarts, down for 1 s: silence of a>b %s, of g1>b %s; a>b now %s", name, direct.Pause(), gate.Pause(), a.way(b))
	}
	both(t, a, b, "direct", 30*time.Second)
	end(t, direct, gate)
}

func TestTheFirewallIsOnEveryPath(t *testing.T) {
	t.Parallel()
	w, a, b, g1, g2 := home(t, 0)
	b.ports = []control.Port{{TCP: true, Port: 80}}
	a.ports = []control.Port{{TCP: true, Port: 81}} // for the tests of its own answers
	w.start()
	for _, port := range []uint16{80, 22} {
		b.host.Listen(t, port)
	}
	a.host.Listen(t, 22)
	both(t, a, b, "direct", 25*time.Second)
	check := func(path string, from *node) {
		t.Helper()
		if err := from.host.Ping(b.host, 3*time.Second); err != nil {
			t.Errorf("%s: ping: %v", path, err)
		}
		if err := b.host.Ping(from.host, 3*time.Second); err != nil {
			t.Errorf("%s: ping back: %v", path, err)
		}
		if err := from.host.Dial(b.host, 80, 3*time.Second); err != nil {
			t.Errorf("%s: the allowed port: %v", path, err)
		}
		before := b.mesh.Counts().Blocked
		if err := from.host.Dial(b.host, 22, 1500*time.Millisecond); err == nil || b.mesh.Counts().Blocked == before {
			t.Errorf("%s: another port: %v", path, err)
		}
	}
	check("direct", a)
	eventually(t, "g1", 10*time.Second, func() bool { return g1.way(b) != "none" })
	check("from a gateway", g1)
	w.net.Cut("a", "b", "lan", true)
	both(t, a, b, "gateway g1", 20*time.Second)
	check("through a gateway", a)
	w.net.Cut("a", "g1", "wan", true)
	both(t, a, b, "gateway g2", 10*time.Second)
	check("through the other gateway", a)

	// A changed list opens and closes ports at once, and nothing else changes.
	b.ports = []control.Port{{TCP: true, Port: 22}}
	w.apply()
	if a.host.Dial(b.host, 22, 3*time.Second) != nil || a.host.Dial(b.host, 80, time.Second) == nil {
		t.Error("the new ports are not in force")
	}
	_ = g2
}

// Whoever is taken out of the lists of the others gets nothing, whatever its own agent does.
func TestARemovedNodeGetsNothing(t *testing.T) {
	t.Parallel()
	w, a, b, g1, g2 := home(t, 0)
	c := w.add(5, "c", "", "nat", false)
	for _, n := range w.nodes {
		n.ports = []control.Port{{TCP: true, Port: 80}, {TCP: true, Port: 90}}
	}
	w.start()
	both(t, a, b, "direct", 25*time.Second)
	both(t, c, b, "gateway g1", 20*time.Second)
	both(t, c, a, "gateway g1", 20*time.Second)
	b.host.Listen(t, 80)
	g1.host.Listen(t, 80)
	other := agenttest.NewStream(t, c.host, b.host, 90, 8<<10) // must not notice
	time.Sleep(time.Second)
	other.Mark()
	a.removed = true // its own agent goes on, with its old list
	w.apply()
	for name, to := range map[string]*node{"the node with a direct connection": b, "a gateway": g1, "the other gateway": g2, "a node through a gateway": c} {
		if err := a.host.Ping(to.host, 2*time.Second); err == nil {
			t.Errorf("the removed node still reaches %s", name)
		}
	}
	eventually(t, "it notices", 10*time.Second, func() bool { return a.way(b) == "none" && a.way(g1) == "none" && a.way(c) == "none" })
	if other.Pause() > 500*time.Millisecond {
		t.Errorf("the others were interrupted for %s", other.Pause())
	}
	end(t, other)
	for _, n := range []*node{b, c, g1, g2} {
		if n.way(a) != "unknown" {
			t.Errorf("%s still knows it", n.Name)
		}
	}
	// And it can come back.
	a.removed = false
	w.apply()
	both(t, a, b, "direct", 40*time.Second)
}

// raw is a packet of the world's own making.
func raw(protocol byte, from, to netip.Addr, payload []byte) []byte {
	p := make([]byte, ipHeader+len(payload))
	header(p, len(p), protocol, from.As4(), to.As4())
	copy(p[ipHeader:], payload)
	return p
}

func (m *Mesh) throw(t *tunnel, p []byte) {
	q := m.pool.get(&m.mine, len(p))
	copy(q.b[:], p)
	t.put(q, false)
}

// A node of the network that sends whatever it likes from inside its own agent.
func TestAForgerGetsNothingThrough(t *testing.T) {
	t.Parallel()
	w, a, b, g1, _ := home(t, 0)
	c := w.add(5, "c", "", "nat", false)
	w.start()
	both(t, a, b, "direct", 25*time.Second)
	both(t, c, b, "gateway g1", 20*time.Second)
	time.Sleep(6 * time.Second)
	ping := []byte{8, 0, 0xf7, 0xff, 0, 0, 0, 0}
	udpTo := func(port uint16, content []byte) []byte {
		u := []byte{0x6c, 0xa4, byte(port >> 8), byte(port), 0, byte(8 + len(content)), 0, 0}
		return append(u, content...)
	}
	wireguardLike := append([]byte{4, 0, 0, 0}, make([]byte, 44)...)
	addr := func(s string) netip.Addr { return netip.MustParseAddr(s) }
	time.Sleep(200 * time.Millisecond)
	in := func(n *node) uint64 { return n.mesh.Counts().Received }
	base := map[*node]uint64{a: in(a), b: in(b), c: in(c), g1: in(g1)}

	// To the gateway and to b, in every tunnel that reaches them.
	out, inside := a.mesh.outside, a.mesh.via[1].Load()
	for name, p := range map[string][]byte{
		"another node's address":             raw(1, c.Addr, b.Addr, ping),
		"another node's address, to a gate":  raw(1, c.Addr, g1.Addr, ping),
		"a foreign source":                   raw(1, addr("8.8.8.8"), b.Addr, ping),
		"a node, unencrypted by a gateway":   raw(1, a.Addr, c.Addr, ping),
		"the gateway's host":                 raw(1, a.Addr, addr("172.17.0.1"), ping),
		"the internet":                       raw(1, a.Addr, addr("8.8.8.8"), ping),
		"broadcast":                          raw(1, a.Addr, addr("100.97.0.255"), ping),
		"multicast":                          raw(1, a.Addr, addr("224.0.0.1"), ping),
		"loopback":                           raw(1, a.Addr, addr("127.0.0.1"), ping),
		"another's inner address":            raw(17, innerAddr(1, 5), innerAddr(1, 4), udpTo(innerPort, wireguardLike)),
		"no WireGuard":                       raw(17, innerAddr(1, 3), innerAddr(1, 4), udpTo(innerPort, make([]byte, 48))),
		"another port":                       raw(17, innerAddr(1, 3), innerAddr(1, 4), udpTo(53, wireguardLike)),
		"a ping between inner addresses":     raw(1, innerAddr(1, 3), innerAddr(1, 4), ping),
		"nobody's inner address":             raw(17, innerAddr(1, 3), innerAddr(1, 77), udpTo(innerPort, wireguardLike)),
		"the gateway's own inner address":    raw(17, innerAddr(1, 3), innerAddr(1, 1), udpTo(innerPort, wireguardLike)),
		"itself":                             raw(17, innerAddr(1, 3), innerAddr(1, 3), udpTo(innerPort, wireguardLike)),
		"another gateway's network":          raw(17, innerAddr(2, 3), innerAddr(2, 4), udpTo(innerPort, wireguardLike)),
		"an address without a node from out": raw(17, innerAddr(1, 3), addr("10.0.0.1"), udpTo(innerPort, wireguardLike)),
	} {
		a.mesh.throw(out, p)
		if name != "a node, unencrypted by a gateway" { // which is the honest way in there
			a.mesh.throw(inside, p)
		}
		if name != "another's inner address" && g1.mesh.pass(p) {
			t.Errorf("the gateway passes on %s", name)
		}
	}
	v6 := make([]byte, 60)
	v6[0] = 0x60
	a.mesh.throw(out, v6)
	options := raw(1, a.Addr, b.Addr, append(make([]byte, 4), ping...))
	options[0] = 0x46 // source routing and other options
	a.mesh.throw(out, options)
	fragment := raw(17, innerAddr(1, 3), innerAddr(1, 4), udpTo(innerPort, wireguardLike))
	fragment[6] = 0x20
	a.mesh.throw(out, fragment)
	time.Sleep(time.Second)
	for n, before := range base {
		if got := in(n) - before; got != 0 {
			t.Errorf("%s took %d packets", n.Name, got)
		}
	}
	// That one is stopped earlier: WireGuard at the gateway ties the inner address to the key, too. The probes of the
	// paths go through meanwhile, some 30 a second.
	forwarded := g1.mesh.Counts().Forwarded
	for range 1000 {
		a.mesh.throw(out, raw(17, innerAddr(1, 5), innerAddr(1, 4), udpTo(innerPort, wireguardLike)))
	}
	time.Sleep(time.Second)
	if got := g1.mesh.Counts().Forwarded - forwarded; got > 200 {
		t.Errorf("the gateway passed on %d packets with another node's address", got)
	}
	// The kernel of a sends for others, too: a machine that forwards, or a program with a raw socket.
	refused := a.mesh.Counts().Refused
	a.host.TUN.Inject(raw(1, c.Addr, b.Addr, ping))
	a.host.TUN.Inject(raw(1, a.Addr, innerAddr(1, 4), ping))
	a.host.TUN.Inject(raw(protocolProbe, a.Addr, b.Addr, []byte("q0000")))
	eventually(t, "three refused", time.Second, func() bool { return a.mesh.Counts().Refused == refused+3 })
	if err := a.host.Ping(b.host, time.Second); err != nil {
		t.Errorf("an honest ping: %v", err)
	}
}

// A node that is no gateway any more passes nothing on.
func TestAGatewayIsSwitchedOff(t *testing.T) {
	t.Parallel()
	w, a, b, g1, _ := home(t, 0)
	w.directs = nil
	b.ports = []control.Port{{TCP: true, Port: 80}}
	w.start()
	both(t, a, b, "gateway g1", 20*time.Second)
	s := agenttest.NewStream(t, a.host, b.host, 80, 8<<10)
	time.Sleep(6 * time.Second)
	g1.Gateway, g1.Endpoints = false, nil
	if err := g1.mesh.Apply(w.list(g1)); err != nil { // the others do not know yet
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	forwarded := g1.mesh.Counts().Forwarded
	both(t, a, b, "gateway g2", 10*time.Second)
	time.Sleep(4 * time.Second) // TCP waits longer after each loss
	if g1.mesh.Counts().Forwarded != forwarded {
		t.Error("it still passes packets on")
	}
	s.Mark()
	w.apply()
	time.Sleep(2 * time.Second)
	if s.Pause() > time.Second {
		t.Errorf("silence of %s", s.Pause())
	}
	end(t, s)
}

// Lines that lose large packets without a word. Every packet of 1280 bytes has 1340 on a direct line, and 1400 on the
// way to a gateway.
func TestALineThatLosesLargePackets(t *testing.T) {
	t.Parallel()
	t.Run("1400 is enough for every path", func(t *testing.T) {
		t.Parallel()
		w, a, b, _, _ := home(t, delay)
		b.ports = []control.Port{{TCP: true, Port: 80}}
		w.net.Limit("a", "wan", 1400)
		w.net.Limit("a", "lan", 1400)
		w.start()
		both(t, a, b, "direct", 25*time.Second)
		s := agenttest.NewStream(t, a.host, b.host, 80, 32<<10)
		time.Sleep(5 * time.Second)
		w.net.Cut("a", "b", "lan", true)
		both(t, a, b, "gateway g1", 10*time.Second)
		time.Sleep(5 * time.Second) // TCP waits longer after each loss, and begins slowly
		before := s.Received()
		time.Sleep(2 * time.Second)
		if got := s.Received() - before; got < 1<<20 {
			t.Errorf("%d bytes through the gateway", got)
		}
		end(t, s)
	})
	t.Run("a direct line of 1300 is not used", func(t *testing.T) {
		t.Parallel()
		w, a, b, _, _ := home(t, delay)
		b.ports = []control.Port{{TCP: true, Port: 80}}
		w.net.Limit("a", "lan", 1300)
		w.start()
		both(t, a, b, "gateway g1", 25*time.Second)
		time.Sleep(4 * time.Second)
		s := agenttest.NewStream(t, a.host, b.host, 80, 32<<10)
		time.Sleep(8 * time.Second) // time enough to go back to the direct one
		if way := a.way(b); way != "gateway g1" || s.Pause() > time.Second || s.Received() < 4<<20 {
			t.Errorf("%s, silence of %s, %d bytes", way, s.Pause(), s.Received())
		}
		for _, p := range a.mesh.Paths() {
			if p.Peer == b.ID && p.Problem != "only small packets get through to 192.168.1.4:27812" {
				t.Errorf("the problem is told as %q", p.Problem)
			}
		}
		end(t, s)
	})
	t.Run("when the only line has 1300, small packets go on", func(t *testing.T) {
		t.Parallel()
		w, a, b, _, _ := home(t, delay)
		w.directs = nil
		w.net.Limit("a", "wan", 1300)
		w.start()
		both(t, a, b, "gateway g1", 25*time.Second)
		time.Sleep(5 * time.Second)
		for range 10 {
			if err := a.host.Ping(b.host, 2*time.Second); err != nil {
				t.Fatal(err)
			}
			time.Sleep(200 * time.Millisecond)
		}
	})
}

// On every path, each peer is taken with its own address only: a node, a gateway, and the one in the middle.
func TestNobodyPosesAsAnother(t *testing.T) {
	t.Parallel()
	w, a, b, g1, g2 := home(t, 0)
	w.start()
	both(t, a, b, "direct", 25*time.Second)
	for _, from := range w.nodes {
		for _, to := range w.nodes {
			if from != to {
				eventually(t, from.Name+" to "+to.Name, 20*time.Second, func() bool {
					for _, w := range *from.mesh.peers[to.N()].Load().ways.Load() {
						if !func() bool { from.mesh.mu.Lock(); defer from.mesh.mu.Unlock(); return w.alive }() {
							return false
						}
					}
					return true
				})
			}
		}
	}
	ping := []byte{8, 0, 0xf7, 0xff, 0, 0, 0, 0}
	tried := 0
	for _, from := range w.nodes {
		for _, to := range w.nodes {
			for _, way := range *from.mesh.peersOf(to) {
				before := to.mesh.Counts().Received
				honest := raw(1, from.Addr, to.Addr, ping)
				from.mesh.throw(way.t, honest)
				eventually(t, "the honest one", 2*time.Second, func() bool { return to.mesh.Counts().Received > before })
				time.Sleep(20 * time.Millisecond) // and its answer
				before = to.mesh.Counts().Received
				for _, posed := range w.nodes {
					if posed != from {
						from.mesh.throw(way.t, raw(1, posed.Addr, to.Addr, ping))
						tried++
					}
				}
				time.Sleep(30 * time.Millisecond)
				if got := to.mesh.Counts().Received - before; got != 0 {
					t.Errorf("%s poses as another at %s, gate %d: %d packets", from.Name, to.Name, way.t.gate, got)
				}
			}
		}
	}
	if tried < 60 {
		t.Errorf("only %d tries", tried)
	}
	_, _ = g1, g2
}

func (m *Mesh) peersOf(n *node) *[]*way {
	if p := m.peers[n.N()].Load(); p != nil {
		return p.ways.Load()
	}
	return &[]*way{}
}

// A line that is full loses the answers, or brings them too late, and carries other packets all the same. The only way is not given up for it.
func TestTheOnlyWayIsUsedWithoutAnswers(t *testing.T) {
	t.Parallel()
	w := newWorld(t, 0)
	g := w.add(1, "g1", "", "203.0.113.1", true)
	a := w.add(3, "a", "", "nat", false)
	g.ports = []control.Port{{Port: 9}}
	w.start()
	eventually(t, "a way", 25*time.Second, func() bool { return a.way(g) == "gateway g1" })
	beat := agenttest.NewBeat(t, a.host, g.host, 9)
	time.Sleep(time.Second)
	beat.Mark()
	w.net.Cut("g1", "a", "wan", true)
	eventually(t, "no answers", 5*time.Second, func() bool { return a.way(g) == "none" && !a.mesh.Reaches(g.Addr) })
	time.Sleep(4 * time.Second)
	if gone := beat.Pause(); gone > time.Second {
		t.Errorf("nothing was sent for %s", gone)
	}
	arrived := g.mesh.Counts().Received
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		a.host.TUN.Inject(raw(17, a.Addr, g.Addr, []byte{0, 1, 0, 9, 0, 8, 0, 0}))
	}
	if n := g.mesh.Counts().Received - arrived; n < 2*trickle || n > 8*trickle {
		t.Errorf("%d packets of a flood went over a way without answers in 3 s", n)
	}
	w.net.Cut("g1", "a", "wan", false)
	eventually(t, "the way is back", 7*time.Second, func() bool { return a.way(g) == "gateway g1" })
}
