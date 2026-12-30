package mesh

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

var (
	moved = netip.MustParsePrefix("10.231.32.0/20") // the network of another node, and a service in it
	there = netip.MustParseAddr("10.231.32.5")
	// closest and beyond are a network that devices could reach, and one that no config of a device leads to.
	closest = netip.MustParsePrefix("10.231.64.0/20")
	beyond  = netip.MustParsePrefix("172.16.32.0/24")
)

func (a *node) shareOf(t testing.TB, subnet netip.Prefix) {
	a.share(t)
	a.shares = []control.Share{{Subnet: subnet}}
}

// elsewhere is an entrance g with one device, 3, which uses the network of the node b.
func elsewhere(t testing.TB) (w *world, g, b *node, phone *agenttest.Phone) {
	w, _, b, g, _ = home(t, 0)
	g.share(t)
	b.shareOf(t, moved)
	g.uses = []netip.Prefix{apps, moved}
	return w, g, b, g.phone(t, w, 3)
}

// joined waits until the entrance, a gateway, and another node have a path.
func joined(t testing.TB, g, b *node) {
	t.Helper()
	eventually(t, "a path between the entrance and the node that shares", 20*time.Second, func() bool { return b.way(g) == "gateway g1" && g.way(b) != control.WayNone })
}

func (m *Mesh) passages() (out []passage) {
	m.passing.mu.Lock()
	defer m.passing.mu.Unlock()
	for _, e := range m.passing.out {
		out = append(out, *e)
	}
	slices.SortFunc(out, func(a, b passage) int { // two looks at the same table are equal
		return cmp.Or(slices.Compare(a.service[:], b.service[:]), cmp.Compare(a.at, b.at))
	})
	return out
}

// numbered is a segment with sequence numbers.
func numbered(from, to netip.Addr, src, dst uint16, flags byte, seq, ack uint32) []byte {
	b := segment(from, to, src, dst, flags)
	binary.BigEndian.PutUint32(b[24:], seq)
	binary.BigEndian.PutUint32(b[28:], ack)
	sumUp(b)
	return b
}

// sumUp calculates both checksums anew.
func sumUp(b []byte) {
	header(b, len(b), b[9], [4]byte(b[12:16]), [4]byte(b[16:20]))
	b[36], b[37] = 0, 0
	sum := uint32(protocolTCP + len(b) - ipHeader)
	for i := 12; i < len(b); i++ {
		sum += uint32(b[i]) << (8 * (1 - i%2))
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	binary.BigEndian.PutUint16(b[36:], ^uint16(sum))
}

// listen is a relay of a node that only listens.
func listen(t testing.TB, a *node) *net.UnixConn {
	t.Helper()
	c, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: a.relay, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	eventually(t, "the relay that listens", 3*time.Second, func() bool { up, _, _ := a.mesh.Relay(); return up })
	return c
}

// TestADevice again, for the network of another node: a device comes to the services at 443, and to nothing else.
func TestADeviceAtAnotherNode(t *testing.T) {
	t.Parallel()
	w, g, b, phone := elsewhere(t)
	a, other := w.nodes[2], g.phone(t, w, 4)
	a.shares = []control.Share{{Subnet: beyond}, {Subnet: closest}}
	g.uses = append(g.uses, beyond) // and not closest
	for _, n := range w.nodes {
		n.ports = []control.Port{{TCP: true, Port: 443}, {TCP: true, Port: 27813}, {TCP: false, Port: 53}}
	}
	w.start()
	vip, leave := agenttest.NewRelay(t, b.relay, there)
	for _, port := range []uint16{443, 80, 27813} {
		vip.Listen(t, port)
		for _, h := range []*agenttest.Host{a.host, b.host, g.host, other.Host} {
			h.Listen(t, port)
		}
	}
	phone.On(t, g.Key, entrance, "0.0.0.0/0")
	other.On(t, g.Key, entrance, "0.0.0.0/0")
	joined(t, g, b)
	if err := g.host.Dial(vip, 443, 5*time.Second); err != nil {
		t.Fatalf("the machine: %v", err)
	}
	closed(t, "a network that nobody has opened", phone.Host, vip, 443)
	g.mesh.Open(moved, a.Key)
	closed(t, "one that another machine has shared", phone.Host, vip, 443)
	for subnet, key := range map[netip.Prefix]string{moved: b.Key, beyond: a.Key, closest: a.Key} { // whatever anybody opens
		g.mesh.Open(subnet, key)
	}
	for _, p := range []*agenttest.Phone{phone, other} {
		if err := p.Dial(vip, 443, 5*time.Second); err != nil {
			t.Fatalf("HTTPS: %v", err)
		}
	}
	for _, port := range []uint16{80, 27813, 53} {
		closed(t, fmt.Sprint("another port of a service, ", port), phone.Host, vip, port)
	}
	for name, to := range map[string]*agenttest.Host{"the entrance": g.host, "the node that shares": b.host, "a node": a.host, "another device": other.Host} {
		for _, port := range []uint16{443, 80, 27813} {
			closed(t, fmt.Sprint("a device to ", name, " at ", port), phone.Host, to, port)
		}
	}
	for name, to := range map[string]*agenttest.Host{"a service": vip, "the entrance": g.host, "the node that shares": b.host, "another device": other.Host} {
		if phone.Ping(to, 400*time.Millisecond) == nil {
			t.Errorf("a ping to %s", name)
		}
	}
	phone.Listen(t, 443)
	closed(t, "the shared network to a device", vip, phone.Host, 443)

	// By hand. The relay sees what arrives: only the marks, from the entrance and one of its ports.
	leave()
	plain := listen(t, b)
	dns := moved.Addr().Next()
	bad := func(change func(p []byte)) []byte {
		p := numbered(phone.Addr, there, 5000, 443, tcpSyn, 1, 0)
		change(p)
		return p
	}
	for what, p := range map[string][]byte{
		"HTTPS over UDP": datagram(phone.Addr, there, 5000, 443), "DNS over UDP": datagram(phone.Addr, dns, 5000, 53), "DNS over TCP": segment(phone.Addr, dns, 5000, 53, tcpSyn),
		"HTTPS at the first address": segment(phone.Addr, dns, 5000, 443, tcpSyn), "DNS at a service": datagram(phone.Addr, there, 5000, 53), "another port": segment(phone.Addr, there, 5000, 80, tcpSyn),
		"a fragment": bad(func(p []byte) { p[6] = 0x20 }), "a later fragment": bad(func(p []byte) { p[7] = 1 }), "ICMP": raw(1, phone.Addr, there, make([]byte, 8)),
		"a question of the agents": raw(protocolProbe, phone.Addr, there, make([]byte, 40)), "no ports": raw(protocolTCP, phone.Addr, there, make([]byte, 6)),
		"half a header": raw(protocolTCP, phone.Addr, there, make([]byte, 19)), "a header beyond the end": bad(func(p []byte) { p[32] = 0x60 }), "a header too short": bad(func(p []byte) { p[32] = 0x40 }),
		"options of IP": bad(func(p []byte) { p[0] = 0x46 }), "a shorter one": bad(func([]byte) {})[:30],
		"IPv6": bad(func(p []byte) { p[0] = 0x65 }), "too long": raw(protocolTCP, phone.Addr, there, append(bad(func([]byte) {})[20:], make([]byte, 1241)...)),
		"SYN and FIN": bad(func(p []byte) { p[33] = tcpSyn | tcpFin }), "SYN and RST": bad(func(p []byte) { p[33] = tcpSyn | tcpRst }), "SYN and ACK": bad(func(p []byte) { p[33] = tcpSyn | tcpAck }),
		"no flags": bad(func(p []byte) { p[33] = 0 }), "a part of an unknown connection": bad(func(p []byte) { p[33] = tcpAck }), "the end of one": bad(func(p []byte) { p[33] = tcpRst }),
		"beside the network": segment(phone.Addr, netip.MustParseAddr("10.231.48.1"), 5000, 443, tcpSyn), "one that the entrance does not use": segment(phone.Addr, closest.Addr().Next().Next(), 5000, 443, tcpSyn),
		"one outside of the route": segment(phone.Addr, netip.MustParseAddr("172.16.32.5"), 5000, 443, tcpSyn), "the address of another device": segment(other.Addr, there, 5000, 443, tcpSyn),
		"the address of the entrance": segment(g.Addr, there, 5000, 443, tcpSyn), "the address of a node": segment(a.Addr, there, 5000, 443, tcpSyn),
	} {
		g.mesh.sweepPassing(time.Now().Add(time.Hour)) // the marks of before
		phone.TUN.Inject(p)
		var seq uint32
		var marks []uint32
		mark := func(wait time.Duration) { // each is another connection: when the last one is there, no other is still on its way
			seq = rand.Uint32()
			marks = append(marks, seq)
			phone.TUN.Inject(numbered(phone.Addr, there, uint16(20000+rand.IntN(20000)), 443, tcpSyn, seq, 0))
			_ = plain.SetReadDeadline(time.Now().Add(wait))
		}
		wait := time.Second
		mark(wait)
		buf := make([]byte, 2000)
		for {
			n, err := plain.Read(buf)
			if err != nil {
				if wait *= 2; wait > 10*time.Second {
					t.Fatalf("after %s: %v", what, err)
				}
				mark(wait) // a busy machine can lose one
				continue
			}
			got := buf[:n]
			if [4]byte(got[12:16]) != g.Addr.As4() || [4]byte(got[16:20]) != there.As4() || got[9] != protocolTCP || binary.BigEndian.Uint32(got[24:]) == 1 {
				t.Fatalf("%s gets through: % x", what, got)
			}
			if from := binary.BigEndian.Uint16(got[20:]); from < firstPassingPort || from >= firstPassingPort+passingPorts || binary.BigEndian.Uint16(got[22:]) != 443 {
				t.Fatalf("% x", got)
			}
			if binary.BigEndian.Uint32(got[24:]) == seq {
				want := slices.Clone(got)
				if sumUp(want); !slices.Equal(got, want) {
					t.Errorf("the checksums of % x, not % x", got, want)
				}
				break
			}
		}
		for _, e := range g.mesh.passages() { // one for another node would not be seen at this relay
			if e.service != there.As4() || !slices.Contains(marks, e.first) {
				t.Errorf("%s begins a connection: %+v", what, e)
			}
		}
	}
	// Closed, everything ends at once.
	g.mesh.Open(moved, "")
	if n := len(g.mesh.passages()); n != 0 {
		t.Errorf("%d connections in a closed network", n)
	}
}

// An open download ends with the use, with the share, with the key and with the word of the control service; and nothing of it comes back.
func TestTheEndOfTheWayOfDevices(t *testing.T) {
	t.Parallel()
	w, g, b, phone := elsewhere(t)
	w.start()
	own, _ := agenttest.NewRelay(t, g.relay, service)
	own.Listen(t, 443)
	phone.On(t, g.Key, entrance, "10.231.0.0/16")
	joined(t, g, b)
	key := b.Key
	for i, end := range []struct {
		what        string
		close, back func()
		alone       bool // the device keeps the entrance's own network
	}{
		{"the use is off, for the agent", func() { g.mesh.Open(moved, "") }, func() {}, true},
		{"the use is off, in the list", func() { g.uses = g.uses[:1]; w.apply() }, func() { g.uses = append(g.uses, moved); w.apply() }, true},
		{"the share is gone", func() { b.shares = nil; w.apply() }, func() { b.shares = []control.Share{{Subnet: moved}}; w.apply() }, true},
		{"the node has another key", func() {
			b.Key = phone.Key[:20] + b.Key[20:]
			_ = g.mesh.Apply(w.list(g))
		}, func() { b.Key = key; _ = g.mesh.Apply(w.list(g)) }, true},
		{"nobody was heard for a day", func() {
			l := w.list(g)
			l.Self.Devices = nil
			_ = g.mesh.Apply(l)
		}, func() { _ = g.mesh.Apply(w.list(g)) }, false},
	} {
		g.mesh.Open(moved, key)
		eventually(t, "the socket", 5*time.Second, func() bool { _, err := os.Stat(b.relay); return err == nil })
		vip, _ := agenttest.NewRelay(t, b.relay, netip.AddrFrom4([4]byte{10, 231, 32, byte(10 + i)})) // the last stream still has its service
		up := agenttest.NewStream(t, phone.Host, vip, 443, 4<<10)
		if err := up.Flows(5 * time.Second); err != nil {
			t.Fatalf("%s: %v", end.what, err)
		}
		end.close()
		if n := len(g.mesh.passages()); n != 0 {
			t.Errorf("%s: %d connections", end.what, n)
		}
		had := settled(t, end.what+": the download", up.Received) // what the entrance has already
		time.Sleep(1500 * time.Millisecond)
		if up.Received() != had {
			t.Errorf("%s: a download goes on", end.what)
		}
		closed(t, end.what+": a new connection", phone.Host, vip, 443)
		if err := phone.Dial(own, 443, 2*time.Second); (err == nil) != end.alone {
			t.Errorf("%s: the entrance's own network: %v", end.what, err)
		}
		end.back()
		time.Sleep(700 * time.Millisecond)
		if up.Received() != had {
			t.Errorf("%s, and back: the old connection goes on", end.what)
		}
	}
}

// settled waits until what was under way has arrived, and returns the count: until it has not changed for 300 ms.
func settled(t testing.TB, what string, count func() int64) int64 {
	t.Helper()
	had, since := count(), time.Now()
	eventually(t, what+" comes to rest", 10*time.Second, func() bool {
		if n := count(); n != had {
			had, since = n, time.Now()
		}
		return time.Since(since) > 300*time.Millisecond
	})
	return had
}

// deaf is the kernel of a device that answers nothing. It counts what it gets.
type deaf struct {
	tun.Device
	got atomic.Int64
}

func (d *deaf) Write(b [][]byte, _ int) (int, error) {
	d.got.Add(int64(len(b)))
	return len(b), nil
}

// received counts what a device gets, but for the handshakes and keepalives of WireGuard.
func received(w *world, name string) *atomic.Int64 {
	n := &atomic.Int64{}
	w.net.Watch(func(_, to string, b []byte) {
		if to == name && b[0] == 4 && len(b) > wireguard {
			n.Add(1)
		}
	})
	return n
}

// A sharing node in wrong hands reaches a device only with an answer to what the device has begun.
func TestOnlyAnswersReachADevice(t *testing.T) {
	t.Parallel()
	w, g, b, phone := elsewhere(t)
	w.start()
	g.mesh.Open(moved, b.Key)
	relay := listen(t, b)
	kernel := &deaf{Device: phone.TUN.Device} // a real one ends what it does not know with a reset, whenever that comes
	phone.TUN.Device = kernel
	phone.On(t, g.Key, entrance, "10.231.0.0/16")
	joined(t, g, b)
	from, at, first := uint16(5000), uint16(0), uint32(0)
	ask := func() { // the port of the device, the one at the entrance, and the number of the SYN
		t.Helper()
		buf := make([]byte, 2000)
		for wait := time.Second; wait < 20*time.Second; wait *= 2 {
			// Each try is another connection. Packets keep their order, so when the last one is there, no other is still on its way.
			from, first = from+1, rand.Uint32()
			phone.TUN.Inject(numbered(phone.Addr, there, from, 443, tcpSyn, first, 0))
			for _ = relay.SetReadDeadline(time.Now().Add(wait)); ; {
				n, err := relay.Read(buf)
				if err != nil {
					break
				}
				if n == 40 && binary.BigEndian.Uint32(buf[24:]) == first {
					at = binary.BigEndian.Uint16(buf[20:])
					return
				}
			}
		}
		t.Fatal("no SYN at the relay")
	}
	ask()
	got := &kernel.got
	stopped := func() (n uint64) {
		for _, m := range []*Mesh{b.mesh, g.mesh} {
			n += m.Counts().Refused + m.Counts().Blocked
		}
		return n
	}
	none := func(what string, p []byte) {
		t.Helper()
		before, had, was := g.mesh.passages(), got.Load(), stopped()
		if _, err := relay.Write(p); err != nil {
			t.Fatal(err)
		}
		eventually(t, what+" is refused", 10*time.Second, func() bool { return stopped() > was })
		if n := got.Load() - had; n != 0 {
			t.Errorf("%s: the device gets %d packets", what, n)
		}
		if now := g.mesh.passages(); !slices.Equal(now, before) {
			t.Errorf("%s changes a connection: %+v, before %+v", what, now, before)
		}
	}
	always := func() {
		t.Helper()
		for what, p := range map[string][]byte{
			"a new connection": numbered(there, g.Addr, 443, at, tcpSyn, 7, 0), "one straight to the device": numbered(there, phone.Addr, 443, 443, tcpSyn, 7, 0),
			"an answer straight to it": numbered(there, phone.Addr, 443, from, tcpSyn|tcpAck, 7, first+1), "another service": numbered(there.Next(), g.Addr, 443, at, tcpSyn|tcpAck, 7, first+1),
			"another port of the service": numbered(there, g.Addr, 80, at, tcpSyn|tcpAck, 7, first+1), "another port here": numbered(there, g.Addr, 443, at^1, tcpSyn|tcpAck, 7, first+1),
			"the port of the device": numbered(there, g.Addr, 443, from, tcpSyn|tcpAck, 7, first+1), "UDP": datagram(there, g.Addr, 443, at), "a ping": raw(1, there, g.Addr, []byte{8, 0, 0, 0, 0, 0, 0, 0}),
			"no part of the network": numbered(netip.MustParseAddr("10.231.48.1"), g.Addr, 443, at, tcpSyn|tcpAck, 7, first+1),
		} {
			none(what, p)
		}
		for what, change := range map[string]func(p []byte){
			"a fragment": func(p []byte) { p[6] = 0x20 }, "a later fragment": func(p []byte) { p[7] = 1 }, "SYN and FIN": func(p []byte) { p[33] = tcpSyn | tcpFin | tcpAck },
			"a header beyond the end": func(p []byte) { p[32] = 0x60 }, "a header too short": func(p []byte) { p[32] = 0x40 }, "options of IP": func(p []byte) { p[0] = 0x46 },
		} {
			p := numbered(there, g.Addr, 443, at, tcpSyn|tcpAck, 7, first+1)
			change(p)
			none(what, p)
		}
	}
	always()
	// Before the service has answered, only the answer to this SYN counts.
	none("an older connection", numbered(there, g.Addr, 443, at, tcpAck, 7, first+1))
	none("an answer to another SYN", numbered(there, g.Addr, 443, at, tcpSyn|tcpAck, 7, first+2))
	none("the end of an older connection", numbered(there, g.Addr, 443, at, tcpRst|tcpAck, 7, first))
	none("an end without a number", numbered(there, g.Addr, 443, at, tcpRst, first+1, 0))
	passes := func(what string, p []byte) {
		t.Helper()
		had := got.Load()
		if _, err := relay.Write(p); err != nil {
			t.Fatal(err)
		}
		eventually(t, what, 10*time.Second, func() bool { return got.Load() > had })
	}
	passes("the answer", numbered(there, g.Addr, 443, at, tcpSyn|tcpAck, 7, first+1))
	always()
	for what, change := range map[string]func(p []byte){ // of a device in its own connection
		"SYN and ACK": func(p []byte) { p[33] = tcpSyn | tcpAck }, "SYN and FIN": func(p []byte) { p[33] = tcpSyn | tcpFin }, "SYN and RST": func(p []byte) { p[33] = tcpSyn | tcpRst },
		"a header beyond the end": func(p []byte) { p[32] = 0x60 }, "a header too short": func(p []byte) { p[32] = 0x40 }, "a fragment": func(p []byte) { p[6] = 0x20 },
	} {
		p, before := numbered(phone.Addr, there, from, 443, tcpAck, first+1, 8), g.mesh.passages()
		change(p)
		g.mesh.fromDevice(p, time.Now())
		if now := g.mesh.passages(); !slices.Equal(now, before) {
			t.Errorf("%s of the device passes: %+v", what, now)
		}
	}
	passes("more of it", numbered(there, g.Addr, 443, at, tcpAck, 8, first+1))
	passes("its end", numbered(there, g.Addr, 443, at, tcpFin|tcpAck, 8, first+1))

	// One that the service refuses leaves nothing.
	ask()
	passes("a refusal", numbered(there, g.Addr, 443, at, tcpRst|tcpAck, 0, first+1))
	if slices.ContainsFunc(g.mesh.passages(), func(e passage) bool { return e.outward.port == from }) {
		t.Error("a refused connection stays")
	}
	none("after that", numbered(there, g.Addr, 443, at, tcpSyn|tcpAck, 7, first+1))
	if n := settled(t, "the device", got.Load); n != 4 {
		t.Errorf("the device got %d packets, not the 4 answers", n)
	}
}

// The plan's main danger: a device and the machine with the same service and the same port at the entrance.
func TestADeviceAndTheMachineNeverMix(t *testing.T) {
	t.Parallel()
	w, g, b, phone := elsewhere(t)
	kernel := &writes{Cable: g.host.TUN.Plug(), got: make(chan []byte, 10000)}
	g.tun = kernel
	w.start()
	m := g.mesh
	m.passing.mu.Lock()
	m.passing.port = func() uint16 { return 20000 }
	m.passing.mu.Unlock()
	m.Open(moved, b.Key)
	vip, _ := agenttest.NewRelay(t, b.relay, there)
	phone.On(t, g.Key, entrance, "10.231.0.0/16")
	joined(t, g, b)
	gets := func(what string, flags byte, ack uint32) {
		t.Helper()
		select {
		case p := <-kernel.got:
			if [4]byte(p[12:16]) != there.As4() || [4]byte(p[16:20]) != g.Addr.As4() || p[33] != flags || binary.BigEndian.Uint32(p[28:]) != ack {
				t.Errorf("%s: % x", what, p)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: nothing", what)
		}
	}

	// The device is first. The machine's connection ends at once, and the device's goes on.
	stream := agenttest.NewStream(t, phone.Host, vip, 443, 4<<10)
	if all := m.passages(); len(all) != 1 || all[0].at != 20000 {
		t.Fatalf("%+v", all)
	}
	kernel.Inject(numbered(g.Addr, there, 20000, 443, tcpSyn, 100, 0))
	gets("the machine's SYN", tcpRst|tcpAck, 101)
	kernel.Inject(numbered(g.Addr, there, 20000, 443, tcpAck, 100, 77))
	gets("a part of a connection of the machine", tcpRst, 0)
	kernel.Inject(numbered(g.Addr, there, 20000, 443, tcpRst, 100, 77))
	if m.firewall.Knows(there.As4(), 20000, 443, time.Now()) {
		t.Error("the firewall still has the machine's connection")
	}
	if err := stream.Flows(3 * time.Second); err != nil {
		t.Error(err)
	}
	if err := stream.End(); err != nil {
		t.Errorf("the device's connection: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(kernel.got); n != 0 {
		t.Errorf("the machine got %d packets of the device, such as % x", n, <-kernel.got)
	}

	// The machine is first: the device gets the next port, and each its own answers.
	m.passing.mu.Lock()
	m.passing.port = func() uint16 { return 21000 } // the service may still know the last one
	m.passing.mu.Unlock()
	m.sweepPassing(time.Now().Add(time.Hour))
	kernel.Inject(numbered(g.Addr, there, 21000, 443, tcpSyn, 200, 0)) // the stream still listens
	gets("the answer for the machine", tcpSyn|tcpAck, 201)
	for range 3 {
		if err := phone.Dial(vip, 443, 5*time.Second); err != nil {
			t.Fatalf("the device beside the machine: %v", err)
		}
	}
	for _, e := range m.passages() {
		if e.at == 21000 {
			t.Error("the device has the machine's port")
		}
	}
	for len(kernel.got) > 0 {
		if p := <-kernel.got; binary.BigEndian.Uint16(p[22:]) != 21000 {
			t.Errorf("the machine gets % x", p)
		}
	}

	// The machine begins just before the device looks into the firewall, with the table's lock taken: it is noted there already.
	s, asked, sent := m.shared(there.As4()), false, make(chan struct{})
	m.passing.mu.Lock()
	m.passing.port = func() uint16 {
		if asked {
			return 22000
		}
		asked = true
		go func() {
			defer close(sent)
			m.departToShare(s, numbered(g.Addr, there, 22000, 443, tcpSyn, 1, 0), time.Now())
		}()
		for end := time.Now().Add(3 * time.Second); !m.firewall.Knows(there.As4(), 22000, 443, time.Now()); time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Error("the machine looks for the devices' connections before the firewall has its own: two at the same moment do not see each other")
				break
			}
		}
		return 22000
	}
	m.passing.mu.Unlock()
	m.fromDevice(numbered(phone.Addr, there, 22000, 443, tcpSyn, 1, 0), time.Now())
	<-sent
	if !slices.ContainsFunc(m.passages(), func(e passage) bool { return e.outward.port == 22000 && e.at == 22001 }) {
		t.Errorf("the device beside a machine that is as quick: %+v", m.passages())
	}

	// Both at the same moment, again and again: never do both have the port. The machine goes the way of its packets.
	m.passing.mu.Lock()
	var next atomic.Uint32
	m.passing.port = func() uint16 { return uint16(next.Load()) }
	m.passing.mu.Unlock()
	machine, device := 0, 0
	for i := range uint32(20000) {
		port, now := uint16(firstPassingPort+i%passingPorts), time.Now()
		next.Store(uint32(port))
		var start, end sync.WaitGroup
		start.Add(1)
		side := func(p []byte, send func([]byte)) {
			later := time.Duration(rand.IntN(4000))
			end.Go(func() {
				start.Wait()
				for began := time.Now(); time.Since(began) < later; {
				}
				send(p)
			})
		}
		side(numbered(g.Addr, there, port, 443, tcpSyn, 1, 0), func(p []byte) { m.departToShare(s, p, now) })
		side(numbered(phone.Addr, there, port, 443, tcpSyn, 1, 0), func(p []byte) { m.fromDevice(p, now) })
		start.Done()
		end.Wait()
		m.passing.mu.Lock()
		theirs := m.passing.back[backward{there.As4(), port}] != nil
		m.passing.mu.Unlock()
		ours := m.firewall.Knows(there.As4(), port, 443, now)
		if ours && theirs {
			t.Fatalf("round %d: both have the port %d", i, port)
		}
		if ours {
			machine++
		}
		if theirs {
			device++
		}
		m.firewall.ForgetTCP(there.As4(), port, 443)
		m.sweepPassing(now.Add(time.Hour))
		for len(kernel.got) > 0 {
			<-kernel.got
		}
	}
	t.Logf("the machine had the port %d times, the device %d", machine, device)
	if machine == 0 || device == 0 {
		t.Error("one of them never has it")
	}
}

// The next device at the address of a removed one gets nothing of its connections.
func TestARemovedDeviceAtAnotherNode(t *testing.T) {
	t.Parallel()
	w, g, b, phone := elsewhere(t)
	stays := g.phone(t, w, 4)
	next := w.net.NewPhone(t, "next", phone.Addr, "198.51.100.150")
	w.start()
	g.mesh.Open(moved, b.Key)
	vip, leave := agenttest.NewRelay(t, b.relay, there)
	for _, p := range []*agenttest.Phone{phone, stays, next} {
		p.On(t, g.Key, entrance, "10.231.0.0/16")
	}
	joined(t, g, b)
	up := agenttest.NewStream(t, phone.Host, vip, 443, 4<<10)
	if err := up.Flows(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	old := g.mesh.passages()
	g.devices = append(g.devices[1:], control.Device{ID: "next", Addr: next.Addr, Key: next.Key}) // in one list
	w.apply()
	if n := len(g.mesh.passages()); n != 0 {
		t.Errorf("%d connections of the removed one", n)
	}
	had := settled(t, "the old download", up.Received)
	time.Sleep(2 * time.Second)
	if up.Received() != had {
		t.Error("the removed one still sends")
	}
	eventually(t, "the next one", 10*time.Second, func() bool { return next.Dial(vip, 443, time.Second) == nil })
	if err := stays.Dial(vip, 443, 5*time.Second); err != nil {
		t.Errorf("another device went with it: %v", err)
	}
	leave()
	relay := listen(t, b)
	got := received(w, "next")
	had = settled(t, "the next one", got.Load)
	for range 5 {
		_, _ = relay.Write(numbered(there, g.Addr, 443, old[0].at, tcpAck, 7, old[0].first+1))
	}
	time.Sleep(300 * time.Millisecond)
	if n := got.Load() - had; n != 0 {
		t.Errorf("the next one gets %d old answers", n)
	}
	// A packet of the removed one that is just inside begins nothing.
	now := g.mesh.clients[4].Load()
	c := &client{id: now.id, key: now.key, addr: now.addr, peer: now.peer}
	before := len(g.mesh.passages())
	g.mesh.passOn(c, numbered(stays.Addr, there, 7000, 443, tcpSyn, 1, 0), time.Now())
	if len(g.mesh.passages()) != before {
		t.Error("a removed device begins a connection")
	}
}

// A new agent knows nothing of before: nothing passes until somebody opens the network, and then the old connections are told to end.
func TestARestartOfTheEntranceOpensNothing(t *testing.T) {
	t.Parallel()
	w, g, b, phone := elsewhere(t)
	w.start()
	g.mesh.Open(moved, b.Key)
	vip, _ := agenttest.NewRelay(t, b.relay, there)
	phone.On(t, g.Key, entrance, "10.231.0.0/16")
	joined(t, g, b)
	up := agenttest.NewStream(t, phone.Host, vip, 443, 4<<10)
	if err := up.Flows(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	old := g.mesh.passages()
	time.Sleep(6 * time.Second) // WireGuard makes one handshake in 5 s
	g.clients = g.mesh.Clients()
	g.mesh.Close()
	w.start(g)
	own, _ := agenttest.NewRelay(t, g.relay, service)
	own.Listen(t, 443)
	joined(t, g, b)
	eventually(t, "the device is back at the entrance's own network", 20*time.Second, func() bool { return phone.Dial(own, 443, time.Second) == nil })
	had := settled(t, "the old download", up.Received)
	closed(t, "a new connection after the start", phone.Host, vip, 443)
	time.Sleep(2 * time.Second)
	if up.Received() != had {
		t.Error("the old connection goes on after the start")
	}
	if n := len(g.mesh.passages()); n != 0 {
		t.Errorf("%d connections before anybody opened the network", n)
	}
	select {
	case err := <-up.Ended():
		t.Errorf("a closed network answers: %v", err)
	default:
	}
	g.mesh.Open(moved, b.Key)
	eventually(t, "a new connection", 10*time.Second, func() bool { return phone.Dial(vip, 443, time.Second) == nil })
	select {
	case err := <-up.Ended():
		if err == nil {
			t.Error("the old connection has ended in order")
		}
	case <-time.After(30 * time.Second):
		t.Error("the old connection gets no reset")
	}
	if up.Received() != had {
		t.Error("the old connection went on")
	}
	if slices.ContainsFunc(g.mesh.passages(), func(e passage) bool { return e.first == old[0].first }) {
		t.Error("the old connection is back in the table")
	}
}

// Devices that open all that they can leave connections and buffers to the machine.
func TestDevicesDoNotStarveTheMachine(t *testing.T) {
	t.Parallel()
	w, g, b, phone := elsewhere(t)
	phones := []*agenttest.Phone{phone, g.phone(t, w, 4), g.phone(t, w, 5)}
	a, elsewhere := w.nodes[2], netip.MustParseAddr("10.231.64.5")
	a.shares, g.uses = []control.Share{{Subnet: closest}}, append(g.uses, closest)
	var mu sync.Mutex
	var full []string
	w.heard = func(line string) {
		if _, rest, ok := strings.Cut(line, " limit="); ok && strings.Contains(line, "no room for a device's connection") {
			mu.Lock()
			full = append(full, strings.Fields(rest)[0])
			mu.Unlock()
		}
	}
	w.start()
	m := g.mesh
	m.Open(moved, b.Key)
	m.Open(closest, a.Key)
	vip, _ := agenttest.NewRelay(t, b.relay, there)
	vip.Listen(t, 443)
	joined(t, g, b)
	now := time.Now()
	for i, k := range []struct {
		phone   int
		service netip.Addr
		want    int
	}{{0, there, maxPassingEach}, {1, there, maxPassingNode}, {1, elsewhere, maxPassing}, {2, elsewhere, maxPassing}} {
		for port := range uint16(300) {
			m.fromDevice(numbered(phones[k.phone].Addr, k.service, 1000+port, 443, tcpSyn, 1, 0), now)
		}
		if n := len(m.passages()); n != k.want {
			t.Errorf("after step %d there are %d connections, not %d", i, n, k.want)
		}
	}
	mu.Lock()
	if !slices.Equal(full, []string{"device", "node", "table"}) { // each once, however many were refused
		t.Errorf("the log names the limits %v", full)
	}
	mu.Unlock()
	if len(m.passing.back) != maxPassing {
		t.Errorf("%d ports for %d connections", len(m.passing.back), maxPassing)
	}
	eventually(t, "every buffer is back", 5*time.Second, func() bool { return m.devices.used.Load() == 0 })
	if err := g.host.Dial(vip, 443, 5*time.Second); err != nil {
		t.Errorf("the machine: %v", err)
	}
	// What is over makes room at once.
	m.fromDevice(numbered(phones[2].Addr, there, 1000, 443, tcpSyn, 1, 0), time.Now().Add(ended+time.Second))
	if all := m.passages(); len(all) != 1 || all[0].device != phones[2].Addr.As4() {
		t.Errorf("%d connections, the old ones and a new one", len(all))
	}
	silentOne := there.Next()
	m.sweepPassing(now.Add(time.Hour))
	m.fromDevice(numbered(phone.Addr, silentOne, 1000, 443, tcpSyn, 1, 0), now)
	// Without a buffer of its own (an answer would need one too, so there is none) a device gets none of the machine's, in both directions.
	c := m.clients[3].Load()
	var held []*pkt
	for q := m.pool.get(&c.share, 100); q != nil; q = m.pool.get(&c.share, 100) {
		held = append(held, q)
	}
	busy, all := m.Counts().Busy, m.passages()
	m.fromDevice(numbered(phone.Addr, silentOne, 1000, 443, tcpSyn, 1, 0), now)
	if n := m.Counts().Busy - busy; n != 1 {
		t.Errorf("a device without buffers: %d packets lost, not 1", n)
	}
	if err := g.host.Dial(vip, 443, 5*time.Second); err != nil {
		t.Errorf("the machine beside it: %v", err)
	}
	for _, q := range held {
		m.pool.put(q)
	}
	// They go when their time is over, and one that waits longer than the relay asks still counts.
	m.sweepPassing(now.Add(unanswered))
	if n := len(m.passages()); n != len(all) {
		t.Errorf("%d of %d after %s", n, len(all), unanswered)
	}
	m.sweepPassing(time.Now().Add(ended + time.Second))
	if n := len(m.passages()); n != 0 {
		t.Errorf("%d stay", n)
	}
}

func TestHowLongAConnectionOfADeviceIsKnown(t *testing.T) {
	m, p, c := &Mesh{}, &peer{key: "b"}, &client{addr: [4]byte{100, 99, 0, 3}}
	m.peers[4].Store(p)
	m.clients[3].Store(c)
	m.shares.Store(&[]shared{{subnet: moved, n: 4, used: true}})
	m.passing.open = map[netip.Prefix]string{moved: "b"}
	now := time.Now()
	for what, k := range map[string]struct {
		e     passage
		flags byte // of a packet now
		most  time.Duration
	}{
		"without an answer": {passage{complete: true}, 0, 30 * time.Second},
		"not completed":     {passage{answered: true}, 0, 90 * time.Second},
		"open":              {passage{answered: true, complete: true}, tcpAck, 10 * time.Minute},
		"half closed there": {passage{answered: true, complete: true, otherEnds: true}, tcpFin, 10 * time.Minute},
		"half closed here":  {passage{answered: true, complete: true, deviceEnds: true}, tcpFin, 10 * time.Minute},
		"closed":            {passage{answered: true, complete: true, deviceEnds: true, otherEnds: true}, tcpFin, 90 * time.Second},
		"reset":             {passage{answered: true, complete: true}, tcpRst, 90 * time.Second},
	} {
		k.e.outward, k.e.client, k.e.peer, k.e.last = outward{device: c.addr, service: there.As4()}, c, p, now
		k.e.ends(k.flags, now)
		if !m.counts(&k.e, now.Add(k.most)) || m.counts(&k.e, now.Add(k.most+1)) {
			t.Errorf("%s: not %s", what, k.most)
		}
	}
}

// A node that shares goes on sending for connections that are over, or whose device is gone. They end all the same, and make room.
func TestASharingNodeHoldsNoConnection(t *testing.T) {
	t.Parallel()
	w, g, b, phone := elsewhere(t)
	w.start(g)
	m := g.mesh
	m.Open(moved, b.Key)
	s, start := m.shared(there.As4()), time.Now()
	device := func(port uint16, flags byte, now time.Time) {
		m.fromDevice(numbered(phone.Addr, there, port, 443, flags, 1, 1), now)
	}
	other := func(at uint16, flags byte, now time.Time) {
		m.passBack(s, numbered(there, g.Addr, 443, at, flags, 1, 2), now)
	}
	const reset, closed, gone, alive = 0, 1, 2, 3
	for port := range uint16(maxPassingEach) {
		device(port, tcpSyn, start)
	}
	all := m.passages()
	for _, e := range all {
		other(e.at, tcpSyn|tcpAck, start)
		device(e.port, tcpAck, start)
		switch e.port % 4 {
		case reset:
			device(e.port, tcpRst, start)
		case closed:
			device(e.port, tcpFin|tcpAck, start)
			other(e.at, tcpFin|tcpAck, start)
		}
	}
	count := func(now time.Time) (n [4]int) {
		m.sweepPassing(now)
		for _, e := range m.passages() {
			n[e.port%4]++
		}
		return n
	}
	if n := count(start); n != [4]int{32, 32, 32, 32} {
		t.Fatalf("%v at the start", n)
	}
	for at := 5 * time.Second; at <= 15*time.Minute; at += 5 * time.Second {
		now := start.Add(at)
		for _, e := range all {
			other(e.at, tcpAck, now)
			switch e.port % 4 { // what the kernel of a device answers
			case reset:
				device(e.port, tcpRst, now)
			case closed, alive:
				device(e.port, tcpAck, now)
			}
		}
		want := [4]int{0, 0, 32, 32}
		if at <= ended {
			want = [4]int{32, 32, 32, 32}
		} else if at > silent {
			want = [4]int{0, 0, 0, 32}
		}
		if n := count(now); n != want {
			t.Fatalf("after %s: %v reset, closed, without their device and alive, not %v", at, n, want)
		}
	}
	// Soon after the end nothing of the device passes any more, so the relay does not keep what is forgotten here. A new SYN does.
	now := start.Add(16 * time.Minute)
	device(alive, tcpRst, now)
	sent := func(flags byte, now time.Time) bool {
		before := m.Counts().Refused
		device(alive, flags, now)
		return m.Counts().Refused == before
	}
	if !sent(tcpAck, now.Add(farewell)) || sent(tcpAck, now.Add(farewell+1)) || !sent(tcpSyn, now.Add(farewell+2)) || !sent(tcpAck, now.Add(ended+time.Second)) {
		t.Error("what passes after the end")
	}
}

// A new list can take the network away while a packet of it is looked at.
func TestAListWhileAnAnswerComes(t *testing.T) {
	m, c := &Mesh{addr: [4]byte{100, 97, 0, 1}, passing: passing{open: map[netip.Prefix]string{moved: "b"}}}, &client{addr: [4]byte{100, 99, 0, 3}}
	p, with, without := &peer{key: "b"}, &[]shared{{subnet: moved, n: 4, used: true}}, &[]shared{}
	m.peers[4].Store(p)
	m.clients[3].Store(c)
	m.shares.Store(with)
	e := m.begin(outward{c.addr, 5000, there.As4()}, c, p, 1, time.Now())
	stop, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		for {
			select {
			case <-stop:
				return
			default:
				m.shares.Store(without)
				m.shares.Store(with)
			}
		}
	}()
	for range 200000 {
		packets := [][]byte{numbered(there, netip.AddrFrom4(m.addr), 443, e.at, tcpSyn, 1, 0)}
		m.arrived(&tunnel{}, packets, 0)
	}
	close(stop)
	<-ended
	if n := m.refused.Load() + m.firewall.Dropped(); n != 200000 { // by the table, or by the firewall when the network was away
		t.Errorf("%d refused", n)
	}
}

// The checksums after a change are those of a full calculation, and a wrong one stays wrong.
func TestReaddress(t *testing.T) {
	for i := range 50000 {
		b := raw(protocolTCP, netip.AddrFrom4([4]byte{100, 99, 0, byte(i)}), there, make([]byte, tcpHeader+rand.IntN(MaxMTU-ipHeader-tcpHeader+1)))
		for j := range b[ipHeader:] {
			b[ipHeader+j] = byte(rand.Uint32())
			if i%7 == 0 {
				b[ipHeader+j] = byte(i%2) * 0xff
			}
		}
		sumUp(b)
		var to [4]byte
		binary.BigEndian.PutUint32(to[:], rand.Uint32())
		addr, port, n, want := 12+4*rand.IntN(2), 2*rand.IntN(2), uint16(rand.Uint32()), slices.Clone(b)
		copy(want[addr:], to[:])
		binary.BigEndian.PutUint16(want[ipHeader+port:], n)
		sumUp(want)
		wrong := slices.Clone(b)
		wrong[36] ^= 0x10
		if readdress(b, addr, to, port, n); !slices.Equal(b, want) {
			t.Fatalf("round %d, %d bytes: % x, not % x", i, len(b), b[:40], want[:40])
		}
		if readdress(wrong, addr, to, port, n); wrong[36] == want[36] && wrong[37] == want[37] {
			t.Fatal("a wrong checksum is right now")
		}
	}
}

// Whatever a device or a sharing node sends: nothing breaks, and what passes has the form and the addresses that it has to have.
func FuzzPassing(f *testing.F) {
	w, g, b, phone := elsewhere(f)
	w.start(g)
	m := g.mesh
	m.Open(moved, b.Key)
	f.Add([]byte{}, uint8(0), uint8(0), false)
	f.Add(numbered(phone.Addr, there, 5000, 443, tcpSyn, 1, 0)[20:], uint8(0), uint8(0), false)
	f.Add(numbered(there, g.Addr, 443, 20000, tcpSyn|tcpAck, 1, 1)[20:], uint8(0), uint8(0), true)
	f.Add(numbered(there, g.Addr, 443, 20000, tcpAck, 1, 1)[20:], uint8(0x20), uint8(1), true)
	f.Add(make([]byte, 1300), uint8(0), uint8(0), true)
	f.Fuzz(func(t *testing.T, payload []byte, high, low uint8, back bool) {
		if len(payload) > 1400 {
			return
		}
		now := time.Now()
		m.sweepPassing(now.Add(time.Hour))
		m.passing.mu.Lock()
		m.passing.port = func() uint16 { return 20000 }
		m.passing.mu.Unlock()
		if back {
			m.fromDevice(numbered(phone.Addr, there, 5000, 443, tcpSyn, 0, 0), now)
		}
		total := func() (n uint64) {
			for _, e := range m.passages() {
				n += e.bytes
			}
			return n
		}
		p := raw(protocolTCP, phone.Addr, there, payload)
		if back {
			p = raw(protocolTCP, there, g.Addr, payload)
		}
		p[6], p[7] = high, low
		before, was, mine := total(), slices.Clone(p), true
		if back {
			mine = m.passBack(m.shared(there.As4()), p, now)
		} else {
			m.fromDevice(p, now)
		}
		if total() == before && slices.Equal(p, was) {
			return // refused, or nobody's
		}
		sent, from, to, at := p[ipHeader:], g.Addr, there, []int{22, 443}
		if back {
			from, to, at = there, phone.Addr, []int{20, 443}
		}
		if !mine || len(p) < ipHeader+tcpHeader || len(p) > MaxMTU || high&0x3f != 0 || low != 0 || [4]byte(p[12:16]) != from.As4() || [4]byte(p[16:20]) != to.As4() || int(binary.BigEndian.Uint16(p[at[0]:])) != at[1] ||
			sent[13]&(tcpSyn|tcpFin) == tcpSyn|tcpFin || !slices.Equal(sent[4:16], was[24:36]) || !slices.Equal(sent[18:], was[38:]) || back && sent[13]&tcpAck == 0 {
			t.Errorf("% x became % x", was, p)
		}
	})
}
