package mesh

import (
	"encoding/binary"
	"net/netip"
	"sync/atomic"
)

const (
	protocolUDP = 17
	// protocolProbe is the number that RFC 3692 sets aside for experiments. No program can use it here: the
	// firewall lets only TCP, UDP and ICMP out, and probes never reach the kernel.
	protocolProbe = 253

	// innerPort is the UDP port of the tunnels through a gateway, in the gateway's network.
	innerPort = 27812
	// innerNetwork is 100.98: node n is 100.98.g.n for gateway g. These addresses exist in the tunnel to that
	// gateway only.
	innerNetwork0, innerNetwork1 = 100, 98

	ipHeader  = 20
	udpHeader = 8
	// wireguard is what a WireGuard packet has around its content.
	wireguard = 32

	// MaxMTU is the largest packet between two nodes. Through a gateway it has 1400 bytes on the line, and 1420 over
	// IPv6: that fits through PPPoE, DS-Lite and most mobile networks.
	MaxMTU = 1280
	// outerMTU is the largest packet in a tunnel to a gateway for that.
	outerMTU = MaxMTU + wireguard + udpHeader + ipHeader
)

// whole reports whether p is one whole IPv4 packet without options, such as source routes.
func whole(p []byte) bool {
	return len(p) >= ipHeader && p[0] == 0x45 && int(binary.BigEndian.Uint16(p[2:])) == len(p)
}

// header writes an IPv4 header without options for a packet of n bytes in all.
func header(p []byte, n int, protocol byte, src, dst [4]byte) {
	clear(p[:ipHeader])
	p[0], p[8], p[9] = 0x45, 64, protocol
	binary.BigEndian.PutUint16(p[2:], uint16(n))
	copy(p[12:], src[:])
	copy(p[16:], dst[:])
	sum := uint32(0)
	for i := 0; i < ipHeader; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(p[i:]))
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	binary.BigEndian.PutUint16(p[10:], ^uint16(sum))
}

func inner(gateway, node byte) [4]byte { return [4]byte{innerNetwork0, innerNetwork1, gateway, node} }

func innerAddr(gateway, node byte) netip.Addr { return netip.AddrFrom4(inner(gateway, node)) }

// carried is the WireGuard message in a packet of a gateway's network, or nil when the packet is anything else.
// A gateway passes on nothing else, so a node cannot reach another one's services through it unencrypted.
func carried(p []byte) []byte {
	if p[9] != protocolUDP || len(p) < ipHeader+udpHeader+wireguard || binary.BigEndian.Uint16(p[6:])&0x3fff != 0 ||
		binary.BigEndian.Uint16(p[20:]) != innerPort || binary.BigEndian.Uint16(p[22:]) != innerPort ||
		int(binary.BigEndian.Uint16(p[24:])) != len(p)-ipHeader {
		return nil
	}
	m := p[ipHeader+udpHeader:]
	if m[0] < 1 || m[0] > 4 || m[1] != 0 || m[2] != 0 || m[3] != 0 {
		return nil
	}
	return m
}

// first reports whether a WireGuard message goes before others: handshakes, and data as short as a probe.
func first(message []byte) bool { return message[0] != 4 || len(message) <= 2*wireguard }

// share is the part of the packet buffers that one node may fill, so that a flood leaves room for the others.
type share struct {
	used atomic.Int32
	most int32
	of   *share // a larger one that this is a part of
}

// take takes one buffer, when there is one left for it.
func (s *share) take() bool {
	if s.used.Add(1) > s.most || s.of != nil && !s.of.take() {
		s.used.Add(-1)
		return false
	}
	return true
}

func (s *share) give() {
	s.used.Add(-1)
	if s.of != nil {
		s.of.give()
	}
}

// pkt is a packet between two tunnels of the agent, or between one and the kernel.
type pkt struct {
	owner *share
	n     int
	b     [1408]byte
}

func (p *pkt) bytes() []byte { return p.b[:p.n] }

// packets are the buffers of waiting packets: made when needed, and never more than most.
type packets struct {
	free chan *pkt
	made atomic.Int32
	most int32
}

func newPackets(most int) *packets { return &packets{free: make(chan *pkt, most), most: int32(most)} }

// get is nil when the owner's share or everything is used.
func (q *packets) get(owner *share, n int) *pkt {
	if n > len(pkt{}.b) {
		return nil
	}
	if !owner.take() {
		return nil
	}
	var p *pkt
	select {
	case p = <-q.free:
	default:
		if q.made.Add(1) > q.most {
			q.made.Add(-1)
			owner.give()
			return nil
		}
		p = new(pkt)
	}
	p.owner, p.n = owner, n
	return p
}

func (q *packets) put(p *pkt) {
	p.owner.give()
	p.owner = nil
	q.free <- p
}
