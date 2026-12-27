package firewall

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

func packet(protocol byte, src, dst [4]byte, fragment uint16, payload ...byte) []byte {
	p := append(make([]byte, 20), payload...)
	p[0], p[9] = 0x45, protocol
	binary.BigEndian.PutUint16(p[2:], uint16(len(p)))
	binary.BigEndian.PutUint16(p[6:], fragment)
	copy(p[12:], src[:])
	copy(p[16:], dst[:])
	return p
}

func ports(from, to uint16, more ...byte) []byte {
	b := binary.BigEndian.AppendUint16(nil, from)
	return append(binary.BigEndian.AppendUint16(b, to), more...)
}

func segment(from, to uint16, flags byte) []byte {
	return append(ports(from, to), 0, 0, 0, 0, 0, 0, 0, 0, 0x50, flags, 0, 0, 0, 0, 0, 0)
}

func TestWhatComesIn(t *testing.T) {
	me, peer, other := [4]byte{100, 97, 0, 2}, [4]byte{100, 97, 0, 3}, [4]byte{100, 97, 0, 4}
	now := time.Now()
	var f Firewall
	in := func(name string, want bool, p []byte) {
		t.Helper()
		if f.In(p, now) != want {
			t.Errorf("%s: let in %v, want %v", name, !want, want)
		}
	}
	datagram := func(from, to uint16) []byte { return ports(from, to, 0, 8, 0, 0) }
	const syn, ack, fin, rst = 2, 16, 1, 4

	in("a ping", true, packet(icmp, peer, me, 0, 8, 0, 0, 0, 0, 0, 0, 0))
	in("the answer to a ping", true, packet(icmp, peer, me, 0, 0, 0, 0, 0, 0, 0, 0, 0))
	in("a redirect", false, packet(icmp, peer, me, 0, 5, 0, 0, 0, 0, 0, 0, 0))
	in("a timestamp request", false, packet(icmp, peer, me, 0, 13, 0, 0, 0, 0, 0, 0, 0))
	in("a new connection", false, packet(tcp, peer, me, 0, segment(1000, 22, syn)...))
	in("a new connection with FIN", false, packet(tcp, peer, me, 0, segment(1000, 22, syn|fin)...))
	in("a new connection with RST", false, packet(tcp, peer, me, 0, segment(1000, 22, syn|rst)...))
	in("the answer to no connection", false, packet(tcp, peer, me, 0, segment(22, 1000, syn|ack)...))
	in("a part of no connection", false, packet(tcp, peer, me, 0, segment(22, 1000, ack)...))
	f.Out(packet(tcp, me, peer, 0, segment(1000, 22, syn)...), now)
	in("the answer to a connection", true, packet(tcp, peer, me, 0, segment(22, 1000, syn|ack)...))
	in("a part of a connection", true, packet(tcp, peer, me, 0, segment(22, 1000, ack)...))
	in("a part of one with another node", false, packet(tcp, other, me, 0, segment(22, 1000, ack)...))
	in("a datagram of the same ports", false, packet(udp, peer, me, 0, datagram(22, 1000)...))
	in("a cut TCP header", false, packet(tcp, peer, me, 0, segment(1000, 22, ack)[:12]...))
	in("a datagram", false, packet(udp, peer, me, 0, datagram(53, 1000)...))
	for _, protocol := range []byte{0, 2, 4, 41, 47, 50, 132, 253, 255} {
		in("another protocol", false, packet(protocol, peer, me, 0, make([]byte, 64)...))
		if f.Out(packet(protocol, me, peer, 0, make([]byte, 64)...), now) {
			t.Errorf("protocol %d leaves", protocol)
		}
	}
	in("a later fragment", true, packet(tcp, peer, me, 100, make([]byte, 64)...))
	in("a fragment over the header", false, packet(tcp, peer, me, 1, make([]byte, 64)...))
	short := packet(icmp, peer, me, 0, 8, 0, 0, 0, 0, 0, 0, 0)
	short[0] = 0x4f
	in("a header longer than the packet", false, short)

	f.Allow([]control.Port{{TCP: true, Port: 22}, {Port: 53}})
	in("the allowed TCP port", true, packet(tcp, peer, me, 0, segment(1000, 22, syn)...))
	in("another TCP port", false, packet(tcp, peer, me, 0, segment(1000, 23, syn)...))
	in("the UDP port over TCP", false, packet(tcp, peer, me, 0, segment(1000, 53, syn)...))
	in("the allowed UDP port", true, packet(udp, peer, me, 0, datagram(1000, 53)...))
	in("the TCP port over UDP", false, packet(udp, peer, me, 0, datagram(1000, 22)...))
	f.Allow(nil)
	in("a port that was closed again", false, packet(tcp, peer, me, 0, segment(1000, 22, syn)...))

	if !f.Out(packet(udp, me, peer, 0, datagram(1000, 53)...), now) {
		t.Error("a datagram does not leave")
	}
	in("the answer to a datagram", true, packet(udp, peer, me, 0, datagram(53, 1000)...))
	in("the same from another node", false, packet(udp, other, me, 0, datagram(53, 1000)...))
	in("the same from another port", false, packet(udp, peer, me, 0, datagram(54, 1000)...))
	now = now.Add(answered + time.Second)
	in("a late answer", false, packet(udp, peer, me, 0, datagram(53, 1000)...))
	f.Out(packet(udp, me, peer, 0, datagram(1000, 53)...), now)
	f.Forget(peer)
	in("an answer of the next node at the address", false, packet(udp, peer, me, 0, datagram(53, 1000)...))
}

// An error is let in only when it is about a packet of this node to the sender.
// The agent's own port is open only while it listens there, and no other is.
func TestThePortOfTheAgent(t *testing.T) {
	me, peer, now := [4]byte{100, 97, 0, 2}, [4]byte{100, 97, 0, 3}, time.Now()
	var f Firewall
	in := func(protocol byte, port uint16) bool {
		p := packet(protocol, peer, me, 0, segment(1000, port, syn)...)
		return f.In(p, now)
	}
	for _, on := range []bool{false, true, false} {
		f.Pass(on)
		if in(tcp, control.ForwardPort) != on || in(udp, control.ForwardPort) || in(tcp, control.ForwardPort+1) || in(tcp, 22) {
			t.Errorf("passing %t: other ports are open", on)
		}
	}
}

func TestErrorsAboutOtherPackets(t *testing.T) {
	me, peer, other := [4]byte{100, 97, 0, 2}, [4]byte{100, 97, 0, 3}, [4]byte{100, 97, 0, 4}
	lan, far := [4]byte{192, 168, 1, 20}, [4]byte{1, 1, 1, 1}
	var f Firewall
	for _, kind := range []byte{3, 11} {
		about := func(from, to [4]byte, cut int) []byte {
			quoted := packet(udp, from, to, 0, ports(40000, 53, 0, 8, 0, 0)...)
			return packet(icmp, peer, me, 0, append([]byte{kind, 4, 0, 0, 0, 0, 2, 40}, quoted[:cut]...)...)
		}
		if !f.In(about(me, peer, 28), time.Now()) {
			t.Errorf("type %d about an own packet is not let in", kind)
		}
		for name, p := range map[string][]byte{
			"another connection": about(lan, far, 28), "another target": about(me, far, 28), "another node": about(me, other, 28),
			"another source": about(lan, peer, 28), "nothing": about(me, peer, 0), "a cut header": about(me, peer, 19),
		} {
			if f.In(p, time.Now()) {
				t.Errorf("type %d about %s is let in", kind, name)
			}
		}
	}
}

// The answers of an allowed service need no memory: one node cannot push out the conversations with another.
func TestAnAllowedPortTakesNoMemory(t *testing.T) {
	me, peer := [4]byte{100, 97, 0, 2}, [4]byte{100, 97, 0, 3}
	var f Firewall
	f.Allow([]control.Port{{Port: 53}, {TCP: true, Port: 22}})
	for i := range uint16(1000) {
		f.Out(packet(udp, me, peer, 0, ports(53, i, 0, 8, 0, 0)...), time.Now())
		f.Out(packet(tcp, me, peer, 0, segment(22, i, 16)...), time.Now())
	}
	if len(f.flows) > 0 {
		t.Errorf("%d conversations", len(f.flows))
	}
}

// Connections go on after a restart of the agent, which forgets them.
func TestConnectionsOfBeforeTheStart(t *testing.T) {
	me, peer := [4]byte{100, 97, 0, 2}, [4]byte{100, 97, 0, 3}
	began := time.Now()
	f := Firewall{Began: began}
	const syn, ack, fin = 2, 16, 1
	part := packet(tcp, peer, me, 0, segment(22, 1000, ack)...)
	if !f.In(part, began.Add(time.Minute)) {
		t.Error("a part of a connection right after the start is refused")
	}
	if f.In(packet(tcp, peer, me, 0, segment(1000, 22, syn)...), began.Add(time.Minute)) {
		t.Error("a new connection right after the start")
	}
	f.Out(packet(tcp, me, peer, 0, segment(1000, 22, ack)...), began.Add(time.Minute))
	if !f.In(part, began.Add(10*time.Hour)) {
		t.Error("the connection that this machine went on with is refused")
	}
	if f.In(packet(tcp, peer, me, 0, segment(23, 1000, ack)...), began.Add(settling+time.Second)) {
		t.Error("a part of no connection, long after the start")
	}
	// One that has ended is forgotten soon, also when its last packet is a mere acknowledgement.
	f.Out(packet(tcp, me, peer, 0, segment(1000, 22, fin|ack)...), began.Add(11*time.Hour))
	f.Out(packet(tcp, me, peer, 0, segment(1000, 22, ack)...), began.Add(11*time.Hour))
	if !f.In(part, began.Add(11*time.Hour+time.Minute)) || f.In(part, began.Add(11*time.Hour+answered+time.Second)) {
		t.Error("an ended connection is forgotten at once, or not at all")
	}
}

// The kernel answers a stray packet with a reset. Nobody can fill the memory with those.
func TestAResetIsNoConversation(t *testing.T) {
	me, evil, dns := [4]byte{100, 97, 0, 2}, [4]byte{100, 97, 0, 3}, [4]byte{100, 97, 0, 9}
	began := time.Now()
	f := Firewall{Began: began}
	const ack, rst = 16, 4
	f.Out(packet(udp, me, dns, 0, ports(5000, 53, 0, 8, 0, 0)...), began)
	for i := range 3 * maxFlows {
		from, to := uint16(i), uint16(1+i>>16)
		if !f.In(packet(tcp, evil, me, 0, segment(from, to, ack)...), began) {
			t.Fatal("a part of a connection right after the start is refused")
		}
		for _, flags := range []byte{rst, rst | ack} {
			if !f.Out(packet(tcp, me, evil, 0, segment(to, from, flags)...), began.Add(time.Second)) {
				t.Fatal("a reset does not leave")
			}
		}
	}
	if len(f.flows) != 1 || !f.In(packet(udp, dns, me, 0, ports(53, 5000, 0, 8, 0, 0)...), began.Add(time.Minute)) {
		t.Errorf("%d conversations; the one with another node is lost", len(f.flows))
	}
	// A reset ends the connection that it belongs to.
	f.Out(packet(tcp, me, evil, 0, segment(1000, 22, ack)...), began)
	f.Out(packet(tcp, me, evil, 0, segment(1000, 22, rst)...), began)
	if f.In(packet(tcp, evil, me, 0, segment(22, 1000, ack)...), began.Add(settling+time.Second)) {
		t.Error("a connection goes on after its reset")
	}
}

func TestTheMemoryOfConversationsIsBounded(t *testing.T) {
	var f Firewall
	now := time.Now()
	for i := range 3 * maxFlows {
		f.Out(packet(udp, [4]byte{1}, [4]byte{100, 97, 0, byte(i >> 16)}, 0, ports(uint16(i), 53, 0, 8, 0, 0)...), now)
		if len(f.flows) > maxFlows {
			t.Fatalf("%d conversations", len(f.flows))
		}
	}
}

// What is in a shared network only answers, also where nodes may begin, and what this machine's own relay gives only answers what is
// known.
func TestASharedNetworkOnlyAnswers(t *testing.T) {
	now := time.Unix(1e9, 0)
	me, vip := [4]byte{100, 97, 0, 2}, [4]byte{10, 231, 7, 33}
	f := &Firewall{Began: now}
	f.Allow([]control.Port{{TCP: true, Port: 80}, {Port: 53}})
	f.Pass(true)
	both := func(p []byte) (share, relay bool) { return f.InFromShare(p, now), f.InFromRelay(p, now) }
	for name, p := range map[string][]byte{
		"a new connection to an allowed port": packet(6, vip, me, 0, segment(443, 80, syn)...),
		"one to the agent's port":             packet(6, vip, me, 0, segment(443, control.ForwardPort, syn)...),
		"UDP to an allowed port":              packet(17, vip, me, 0, ports(443, 53)...),
		"a ping":                              packet(1, vip, me, 0, 8, 0, 0, 0, 0, 0, 0, 0),
	} {
		if share, relay := both(p); share || relay {
			t.Errorf("%s: %v, %v", name, share, relay)
		}
	}
	answer := packet(6, vip, me, 0, segment(443, 80, ack)...)
	if share, relay := both(answer); !share || relay {
		t.Errorf("a connection from before the start: %v, %v", share, relay)
	}
	f.Began = now.Add(-time.Hour)
	if !f.OutToShare(packet(6, me, vip, 0, segment(80, 443, syn)...), now) { // also from an allowed port
		t.Error("nothing goes out")
	}
	if share, relay := both(answer); !share || !relay {
		t.Errorf("the answer: %v, %v", share, relay)
	}
	f.ForgetNetwork(netip.MustParsePrefix("10.232.0.0/20"))
	if share, _ := both(answer); !share {
		t.Error("another network was forgotten")
	}
	f.ForgetNetwork(netip.MustParsePrefix("10.231.0.0/20"))
	if share, relay := both(answer); share || relay {
		t.Error("the network was not forgotten")
	}
}
