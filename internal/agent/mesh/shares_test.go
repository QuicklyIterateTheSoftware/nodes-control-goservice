package mesh

import (
	"net"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

var (
	apps    = netip.MustParsePrefix("10.231.0.0/20")
	service = netip.MustParseAddr("10.231.7.33")
)

// share has a node share apps, with a service in it once the nodes run.
func (a *node) share(t testing.TB) {
	dir, err := os.MkdirTemp("", "nodes") // a socket's path has at most 107 bytes
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	a.shares, a.relay = []control.Share{{Subnet: apps}}, dir+"/relay/relay.sock"
}

func closed(t testing.TB, what string, from *agenttest.Host, to *agenttest.Host, port uint16) {
	t.Helper()
	if from.Dial(to, port, 700*time.Millisecond) == nil {
		t.Errorf("%s gets through", what)
	}
}

// All that uses the share gets there: over a direct path, through a gateway, and the machine that shares.
func TestASharedNetwork(t *testing.T) {
	t.Parallel()
	w, a, b, g1, _ := home(t, 0)
	c := w.add(5, "c", "", "nat", false)
	other := w.add(6, "other", "", "nat", false)
	b.share(t)
	a.uses, b.uses, c.uses = []netip.Prefix{apps}, []netip.Prefix{apps}, []netip.Prefix{apps}
	a.ports, b.ports = []control.Port{{TCP: true, Port: 80}}, []control.Port{{TCP: true, Port: 80}}
	w.start()
	if a.host.Dial(&agenttest.Host{Addr: service}, 443, 300*time.Millisecond) == nil {
		t.Error("a service without a relay")
	}
	vip, leave := agenttest.NewRelay(t, b.relay, service)
	vip.Listen(t, 443)
	both(t, a, b, "direct", 25*time.Second)
	both(t, c, b, "gateway g1", 20*time.Second)
	both(t, other, b, "gateway g1", 20*time.Second)
	for _, from := range []*node{a, b, c} {
		if err := from.host.Dial(vip, 443, 5*time.Second); err != nil {
			t.Errorf("%s: %v", from.Name, err)
		}
	}
	closed(t, "a node that is not to use it", other.host, vip, 443)
	closed(t, "a gateway that is not to use it", g1.host, vip, 443)
	if s := agenttest.NewStream(t, a.host, vip, 444, 32<<10); s.Flows(5*time.Second) != nil || s.End() != nil {
		t.Error("a larger flow does not arrive whole")
	}

	// Nothing in the shared network opens a connection to a node, not even where nodes may.
	for _, to := range []*node{a, b} {
		to.host.Listen(t, 80)
		closed(t, "a connection from the shared network to "+to.Name, vip, to.host, 80)
		if vip.Ping(to.host, 400*time.Millisecond) == nil {
			t.Errorf("a ping from the shared network to %s", to.Name)
		}
	}
	if err := a.host.Dial(b.host, 80, 2*time.Second); err != nil {
		t.Errorf("the allowed port between nodes: %v", err)
	}
	if err := b.host.Dial(a.host, 80, 2*time.Second); err != nil {
		t.Errorf("the allowed port between nodes: %v", err)
	}

	// Another relay after the first one, and a node that is not to use it any more.
	leave()
	eventually(t, "the relay is gone", time.Second, func() bool { up, _, _ := b.mesh.Relay(); return !up && !b.mesh.Reaches(b.Addr) })
	closed(t, "a relay that is gone", a.host, vip, 443)
	vip.Relay(t, b.relay)
	eventually(t, "the next relay", 5*time.Second, func() bool { return a.host.Dial(vip, 443, time.Second) == nil })
	a.uses = nil
	w.apply()
	closed(t, "a use that ended", a.host, vip, 443)
	if err := c.host.Dial(vip, 443, 5*time.Second); err != nil {
		t.Errorf("another use ended with it: %v", err)
	}
	b.shares = nil
	w.apply()
	if _, err := os.Stat(b.relay); err == nil {
		t.Error("the socket stays")
	}
}

// Only the node that shares speaks for its network, and it only answers.
func TestNobodySpeaksForASharedNetwork(t *testing.T) {
	t.Parallel()
	w, a, b, _, _ := home(t, 0)
	c := w.add(5, "c", "", "nat", false)
	b.share(t)
	c.uses = []netip.Prefix{apps}
	c.ports = []control.Port{{TCP: false, Port: 53}}
	w.start()
	vip, _ := agenttest.NewRelay(t, b.relay, service)
	both(t, a, b, "direct", 25*time.Second)
	both(t, c, b, "gateway g1", 20*time.Second)
	time.Sleep(time.Second)
	question := []byte{0x10, 0, 0, 53, 0, 8, 0, 0} // UDP to an allowed port
	pong := []byte{0, 0, 0xff, 0xff, 0, 0, 0, 0}   // which always gets in from where it may come
	in, relayed := c.mesh.Counts().Received, b.mesh.Counts()
	for _, tunnel := range []byte{0, 1} {
		at := func(n *node) *tunnelOf { return &tunnelOf{n, tunnel} }
		at(a).throw(raw(1, service, c.Addr, pong))
		at(b).throw(raw(17, service, c.Addr, question))
		at(b).throw(raw(1, netip.MustParseAddr("10.231.16.1"), c.Addr, pong)) // beside the share
		at(a).throw(raw(17, c.Addr, service, question))                       // into the share, as another node
	}
	time.Sleep(500 * time.Millisecond)
	if got := c.mesh.Counts().Received - in; got != 0 {
		t.Errorf("%d packets came in", got)
	}
	if now := b.mesh.Counts(); now.Busy != relayed.Busy {
		t.Errorf("%+v, before %+v", now, relayed)
	}
	// What the relay sends has an address of the share, and goes to a node.
	refused := b.mesh.Counts().Refused
	for _, p := range [][]byte{
		raw(1, c.Addr, a.Addr, pong), raw(1, netip.MustParseAddr("10.231.16.1"), a.Addr, pong), raw(1, service, netip.MustParseAddr("8.8.8.8"), pong),
		raw(1, service, netip.MustParseAddr("100.97.0.77"), pong), raw(protocolProbe, service, a.Addr, pong), {0x45, 0}, make([]byte, 1500),
	} {
		vip.TUN.Inject(p)
	}
	eventually(t, "seven refused", 2*time.Second, func() bool { return b.mesh.Counts().Refused == refused+7 })
	blocked := b.mesh.Counts().Blocked
	vip.TUN.Inject(raw(6, service, b.Addr, append([]byte{1, 187, 200, 0, 0, 0, 0, 1, 0, 0, 0, 1, 0x50, 0x10, 0, 0}, 0, 0, 0, 0)))
	eventually(t, "a part of a connection that nobody here began", 2*time.Second, func() bool { return b.mesh.Counts().Blocked == blocked+1 })
}

type tunnelOf struct {
	n    *node
	gate byte
}

func (t *tunnelOf) throw(p []byte) {
	to := t.n.mesh.outside
	if t.gate != 0 {
		to = t.n.mesh.via[t.gate].Load()
	}
	t.n.mesh.throw(to, p)
}

// A connection from before the routes changed has the source address of the other way. It is ended, and only in a network in use.
func TestAConnectionOfAnotherWayIsReset(t *testing.T) {
	t.Parallel()
	w, a, b, _, _ := home(t, 0)
	b.share(t)
	a.uses = []netip.Prefix{apps}
	w.nodes = []*node{a, b}
	w.directs[0].at = "192.168.1.4:27812"
	written := &writes{Cable: a.host.TUN.Plug(), got: make(chan []byte, 10)}
	w.start(b)
	memory, _ := Divide(w.limit)
	m, err := Start(Options{PrivateKey: a.private, Port: a.port, Memory: memory, TUN: written, Bind: a.machine, Now: time.Now, Log: w.log()}, w.list(a))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	old := netip.MustParseAddr("100.96.0.2")
	segment := func(to string, flags byte, data ...byte) []byte {
		return raw(6, old, netip.MustParseAddr(to), append([]byte{200, 0, 1, 187, 0, 0, 0, 9, 0, 0, 0, 7, 0x50, flags, 0, 0, 0, 0, 0, 0}, data...))
	}
	for _, silent := range [][]byte{segment("10.232.0.1", tcpAck), segment("8.8.8.8", tcpAck), segment("10.231.7.33", tcpRst), raw(17, old, service, make([]byte, 20)), segment("10.231.7.33", tcpAck)[:38]} {
		written.Inject(silent)
	}
	written.Inject(segment("10.231.7.33", tcpAck, 1, 2, 3))
	written.Inject(segment("10.231.7.33", tcpSyn))
	for _, want := range []struct {
		flags    byte
		seq, ack byte
	}{{tcpRst, 7, 0}, {tcpRst | tcpAck, 0, 10}} {
		select {
		case p := <-written.got:
			sum := uint32(protocolTCP + tcpHeader)
			for i := 12; i < len(p); i += 2 {
				sum += uint32(p[i])<<8 + uint32(p[i+1])
			}
			for sum > 0xffff {
				sum = sum>>16 + sum&0xffff
			}
			if len(p) != 40 || !whole(p) || [4]byte(p[12:16]) != service.As4() || [4]byte(p[16:20]) != old.As4() || p[21] != 187 || p[22] != 200 || p[33] != want.flags || p[27] != want.seq || p[31] != want.ack || sum != 0xffff {
				t.Errorf("% x", p)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no reset")
		}
	}
	if len(written.got) != 0 {
		t.Errorf("% x", <-written.got)
	}
}

// writes sees what the kernel gets.
type writes struct {
	*agenttest.Cable
	got chan []byte
}

func (w *writes) Read(b [][]byte, sizes []int, offset int) (int, error) {
	return w.Cable.Read(b, sizes, offset)
}
func (w *writes) Write(b [][]byte, offset int) (int, error) {
	for _, p := range b {
		w.got <- append([]byte(nil), p[offset:]...)
	}
	return len(b), nil
}

// A relay that takes nothing costs its packets, and nothing else.
func TestARelayThatHangs(t *testing.T) {
	t.Parallel()
	w, a, b, _, _ := home(t, 0)
	b.share(t)
	a.uses, b.uses = []netip.Prefix{apps}, []netip.Prefix{apps}
	b.ports = []control.Port{{TCP: true, Port: 80}}
	w.start()
	both(t, a, b, "direct", 25*time.Second)
	b.host.Listen(t, 80)
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: b.relay, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	eventually(t, "the relay", time.Second, func() bool { return b.mesh.Reaches(b.Addr) })
	p := raw(17, a.Addr, service, make([]byte, 1000))
	p[24], p[25] = 0x03, 0xe8
	stop, flood := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
		<-flood
	}()
	go func() {
		defer close(flood)
		for end := time.Now().Add(4 * time.Second); time.Now().Before(end); {
			select {
			case <-stop:
				return
			default:
			}
			if a.mesh.mine.used.Load() > a.mesh.mine.most/4 {
				time.Sleep(time.Millisecond)
				continue
			}
			for range 8 {
				a.host.TUN.Inject(p)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	eventually(t, "lost packets", 6*time.Second, func() bool {
		if way := a.way(b); way != "direct" {
			t.Fatalf("the way to %s is %s", b.Name, way)
		}
		return b.mesh.Counts().Busy > 0
	})
	if err := a.host.Dial(b.host, 80, 5*time.Second); err != nil {
		t.Errorf("between the nodes: %v", err)
	}
	eventually(t, "it is taken for dead", 6*time.Second, func() bool {
		if way := a.way(b); way != "direct" {
			t.Fatalf("the way to %s is %s", b.Name, way)
		}
		up, _, _ := b.mesh.Relay()
		return !up
	})
	<-flood
	eventually(t, "every buffer is back", 6*time.Second, func() bool {
		p := b.mesh.peers[a.N()].Load()
		return p.share.used.Load() == 0 && p.relay.used.Load() == 0
	})
	vip, _ := agenttest.NewRelay(t, b.relay, service)
	vip.Listen(t, 443)
	if err := a.host.Dial(vip, 443, 5*time.Second); err != nil {
		t.Errorf("the next one: %v", err)
	}
}

// What a relay says of itself counts while it is there and goes on saying so.
func TestWhatARelaySays(t *testing.T) {
	t.Parallel()
	w, _, b, _, _ := home(t, 0)
	b.share(t)
	w.start()
	var relay *net.UnixConn
	eventually(t, "the socket", 5*time.Second, func() (ok bool) {
		c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: b.relay, Net: "unixpacket"})
		relay = c
		return err == nil
	})
	defer relay.Close()
	check, silent := netip.MustParseAddrPort("10.231.0.5:443"), "the relay says nothing"
	says := func(c netip.AddrPort, problem string) {
		t.Helper()
		eventually(t, problem+c.String(), 5*time.Second, func() bool { up, now, _ := b.mesh.Relay(); return up && now.Check == c && now.Problem == problem })
	}
	says(netip.AddrPort{}, silent)
	_, _ = relay.Write(wire.Status{Services: 2, Check: check}.Text())
	says(check, "")
	before := b.mesh.Counts().Refused
	_, _ = relay.Write([]byte(`{"services":"many"}`))
	eventually(t, "a message that is none", 5*time.Second, func() bool { return b.mesh.Counts().Refused == before+1 })
	says(check, "")
	e := b.mesh.exit.Load()
	last := *e.said.Load()
	last.at = last.at.Add(-wire.Silent)
	e.said.Store(&last)
	says(netip.AddrPort{}, silent)
	_, _ = relay.Write(wire.Status{Services: 2, Check: check}.Text())
	says(check, "")
	next, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: b.relay, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	says(netip.AddrPort{}, silent)
}

// A Mesh that does nothing is alive; one whose loops hang is not.
func TestAlive(t *testing.T) {
	t.Parallel()
	w, a, _, _, _ := home(t, 0)
	w.start()
	const within = 10 * time.Second
	now := time.Now()
	for i := range 5 {
		if !a.mesh.Alive(now.Add(time.Duration(i)*time.Second), within) {
			t.Fatal("an idle one")
		}
	}
	late := now.Add(30 * time.Second)
	if a.mesh.Alive(late, within) {
		t.Error("the paths are not watched any more")
	}
	m := &Mesh{}
	m.life.departing.Store(now.UnixNano())
	if !m.Alive(now.Add(time.Second), within) || m.Alive(late, within) {
		t.Error("a packet of the kernel that never goes")
	}
	m = &Mesh{}
	m.life.entered.Store(5)
	m.life.left.Store(4)
	if !m.Alive(now, within) || m.Alive(late, within) {
		t.Error("a packet of a tunnel that never arrives")
	}
	m = &Mesh{}
	for i := range 10 { // always one inside, and never the same
		m.life.entered.Store(uint64(i + 1))
		m.life.left.Store(uint64(i))
		if !m.Alive(now.Add(time.Duration(i)*time.Minute), within) {
			t.Error("a busy one")
		}
	}
}

// The node that shares checks itself who may get in: the others are not asked, and one of them may be in wrong hands.
func TestOnlyUsersGetIn(t *testing.T) {
	t.Parallel()
	w, a, b, _, _ := home(t, 0)
	c := w.add(5, "c", "", "nat", false)
	b.share(t)
	let := func(users ...*node) {
		b.shares = []control.Share{{Subnet: apps, Users: []netip.Addr{}}}
		for _, u := range users {
			b.shares[0].Users = append(b.shares[0].Users, u.Addr)
		}
	}
	let(c)
	a.uses, b.uses, c.uses = []netip.Prefix{apps}, []netip.Prefix{apps}, []netip.Prefix{apps}
	w.start()
	both(t, a, b, "direct", 25*time.Second)
	both(t, c, b, "gateway g1", 20*time.Second)
	busy := b.mesh.Counts().Busy // here is what gets in, as long as there is no relay
	closed(t, "a node that uses it by itself", a.host, &agenttest.Host{Addr: service}, 443)
	if now := b.mesh.Counts().Busy; now != busy {
		t.Errorf("%d of its packets were for the relay", now-busy)
	}
	vip, _ := agenttest.NewRelay(t, b.relay, service)
	vip.Listen(t, 443)
	refused := b.mesh.Counts().Refused
	closed(t, "a node that uses it by itself", a.host, vip, 443)
	if b.mesh.Counts().Refused == refused {
		t.Error("nothing was refused")
	}
	for _, from := range []*node{b, c} {
		if err := from.host.Dial(vip, 443, 5*time.Second); err != nil {
			t.Errorf("%s: %v", from.Name, err)
		}
	}
	let(a, c)
	w.apply()
	eventually(t, "the next user", 5*time.Second, func() bool { return a.host.Dial(vip, 443, time.Second) == nil })
	let()
	w.apply()
	w.apply()
	if err := c.host.Dial(vip, 443, 5*time.Second); err != nil {
		t.Errorf("a node hears of the end of its use over this way, and it is closed at once: %v", err)
	}
	later := *b.mesh.shares.Load()
	if left := time.Until(time.Unix(0, later[0].until[c.N()])); left <= 0 || left > parting {
		t.Errorf("it gets in for %s more", left)
	}
	later = slices.Clone(later)
	later[0].until = [256]int64{}
	b.mesh.shares.Store(&later)
	w.apply()
	closed(t, "a share without users", c.host, vip, 443)
	// An answer to one who is no user any more stays here.
	refused = b.mesh.Counts().Refused
	vip.TUN.Inject(raw(1, service, c.Addr, []byte{0, 0, 0xff, 0xff, 0, 0, 0, 0}))
	eventually(t, "it is refused", 2*time.Second, func() bool { return b.mesh.Counts().Refused == refused+1 })
}

// The time after the end of a use is that of one node, not of its number, and nothing makes it longer.
func TestTheTimeAfterAUse(t *testing.T) {
	now := time.Now()
	ids := &[256]string{5: "five", 6: "six"}
	users := func(n ...byte) *[256]string {
		out := &[256]string{}
		for _, i := range n {
			out[i] = ids[i]
		}
		return out
	}
	one := shared{subnet: apps, own: true, users: users(5, 6)}
	two := shared{subnet: apps, own: true, users: users(6)}
	two.part(&[]shared{one}, ids, now)
	three := shared{subnet: apps, own: true, users: users()}
	three.part(&[]shared{two}, ids, now.Add(time.Minute))
	for n, end := range map[byte]time.Duration{5: parting, 6: time.Minute + parting, 7: 0} {
		if !three.lets(n, now.Add(end-1)) && end > 0 || three.lets(n, now.Add(end)) {
			t.Errorf("node %d", n)
		}
	}
	other := shared{subnet: apps, own: true, users: users()}
	other.part(&[]shared{two}, &[256]string{5: "another", 6: "another"}, now)
	if other.lets(5, now) || other.lets(6, now) {
		t.Error("another node with the number gets in")
	}
}

// Restricted ports of a share are enforced on toRelay, departToShare (own share), and fromRelay with no parting grace.
func TestRestrictedPortsOfASharedNetwork(t *testing.T) {
	t.Parallel()
	w, a, b, _, _ := home(t, 0)
	c := w.add(5, "c", "", "nat", false)
	b.share(t)
	b.shares[0].RestrictedPorts = []control.RestrictedPort{{Port: 5432, Nodes: []netip.Addr{a.Addr}}}
	a.uses, b.uses, c.uses = []netip.Prefix{apps}, []netip.Prefix{apps}, []netip.Prefix{apps}
	w.start()
	vip, _ := agenttest.NewRelay(t, b.relay, service)
	vip.Listen(t, 443)
	vip.Listen(t, 5432)
	both(t, a, b, "direct", 25*time.Second)
	both(t, c, b, "gateway g1", 20*time.Second)

	// Open port 443 works for all users (a, b, c).
	for _, from := range []*node{a, b, c} {
		if err := from.host.Dial(vip, 443, 5*time.Second); err != nil {
			t.Errorf("open 443 from %s: %v", from.Name, err)
		}
	}
	// Restricted port 5432 works ONLY for named node a; blocked for c (toRelay) and b itself (departToShare).
	if err := a.host.Dial(vip, 5432, 5*time.Second); err != nil {
		t.Errorf("restricted 5432 from named node a: %v", err)
	}
	closed(t, "restricted 5432 from non-named node c", c.host, vip, 5432)
	closed(t, "restricted 5432 from sharing node b when not named", b.host, vip, 5432)

	// Live modification: swap allowed node from a to b. Immediate effect, no parting grace for a!
	b.shares[0].RestrictedPorts = []control.RestrictedPort{{Port: 5432, Nodes: []netip.Addr{b.Addr}}}
	w.apply()
	if err := b.host.Dial(vip, 5432, 5*time.Second); err != nil {
		t.Errorf("restricted 5432 from sharing node b after adding b: %v", err)
	}
	closed(t, "restricted 5432 from a immediately after removal", a.host, vip, 5432)

	// fromRelay blocks replies from restricted port 5432 to non-named remote node c and to a.
	refused := b.mesh.Counts().Refused
	tcpReply := func(srcPort uint16, dst netip.Addr) []byte {
		tcp := make([]byte, tcpHeader)
		tcp[0], tcp[1] = byte(srcPort>>8), byte(srcPort)
		tcp[2], tcp[3] = 0xc0, 0x01
		tcp[12], tcp[13] = 0x50, tcpAck
		return raw(protocolTCP, service, dst, tcp)
	}
	vip.TUN.Inject(tcpReply(5432, c.Addr))
	vip.TUN.Inject(tcpReply(5432, a.Addr))
	eventually(t, "fromRelay refuses restricted replies to non-named nodes", 2*time.Second, func() bool {
		return b.mesh.Counts().Refused >= refused+2
	})

	// Empty allowed nodes list closes the port to everyone, including b.
	b.shares[0].RestrictedPorts = []control.RestrictedPort{{Port: 5432, Nodes: nil}}
	w.apply()
	closed(t, "restricted 5432 with empty nodes from b", b.host, vip, 5432)
	// Open port 443 still works.
	if err := b.host.Dial(vip, 443, 5*time.Second); err != nil {
		t.Errorf("open 443 after closing 5432: %v", err)
	}

	// Unit checks on letsPort: DNS to subnet.Addr().Next():53 is never blocked,
	// non-first TCP fragments and truncated TCP headers are dropped.
	var allowA [256]bool
	allowA[a.N()] = true
	s := shared{
		subnet:    apps,
		own:       true,
		portUsers: map[uint16][256]bool{5432: allowA, 53: {}},
	}
	dnsAddr := apps.Addr().Next()
	dnsTCP := func() []byte {
		tcp := make([]byte, tcpHeader)
		tcp[2], tcp[3] = 0, 53
		tcp[12] = 0x50
		return raw(protocolTCP, c.Addr, dnsAddr, tcp)
	}()
	if !s.letsPort(c.N(), dnsTCP, dnsAddr.As4(), 2) {
		t.Error("DNS TCP to subnet.Addr().Next():53 was blocked")
	}
	dnsUDP := raw(protocolUDP, c.Addr, dnsAddr, []byte{0x10, 0, 0, 53, 0, 8, 0, 0})
	if !s.letsPort(c.N(), dnsUDP, dnsAddr.As4(), 2) {
		t.Error("DNS UDP to subnet.Addr().Next():53 was blocked")
	}
	// Non-first TCP fragment (fragOff = 1) must be dropped.
	frag := raw(protocolTCP, a.Addr, service, make([]byte, tcpHeader))
	frag[7] = 1
	if s.letsPort(a.N(), frag, service.As4(), 2) {
		t.Error("non-first TCP fragment was allowed")
	}
	// Truncated TCP header (< 20 bytes) must be dropped.
	trunc := raw(protocolTCP, a.Addr, service, make([]byte, 8))
	if s.letsPort(a.N(), trunc, service.As4(), 2) {
		t.Error("truncated TCP header was allowed")
	}
	// Devices can never reach restricted port 5432 (forDevices only allows 443 and DNS 53).
	devTCP := func(port uint16) []byte {
		tcp := make([]byte, tcpHeader)
		tcp[2], tcp[3] = byte(port>>8), byte(port)
		tcp[12] = 0x50
		return raw(protocolTCP, netip.MustParseAddr("100.99.0.1"), service, tcp)
	}
	if forDevices(devTCP(5432), 2, service.As4(), &s) {
		t.Error("device packet to restricted port 5432 was allowed")
	}
	if !forDevices(devTCP(443), 2, service.As4(), &s) {
		t.Error("device packet to open port 443 was blocked")
	}
}
