package firewall

import (
	"encoding/binary"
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
	in("the answer to a connection", true, packet(tcp, peer, me, 0, segment(22, 1000, syn|ack)...))
	in("a part of a connection", true, packet(tcp, peer, me, 0, segment(22, 1000, ack)...))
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
