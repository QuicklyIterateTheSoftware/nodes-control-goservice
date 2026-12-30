package mesh

import (
	"cmp"
	"encoding/binary"
	"net/netip"
	"slices"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// The networks that nodes share. A packet to one of another node goes into the tunnel to that node, which hands it to its relay; one to
// this node's own goes straight to the relay here. Only answers come back.

const (
	protocolTCP = 6

	tcpFin, tcpSyn, tcpRst, tcpAck = 0x01, 0x02, 0x04, 0x10
	tcpHeader                      = 20
)

// shared is a network that this node uses, or shares itself.
type shared struct {
	subnet    netip.Prefix
	n         byte // the last number of the node that shares it
	own       bool
	used      bool
	users     *[256]string         // of its own: by the last number, the id of who may get in; nil is every node
	until     [256]int64           // of its own: who was a user before gets in until then
	parted    [256]string          // the ids of these
	portUsers map[uint16][256]bool // of its own: restricted TCP ports -> allowed node last-octet; nil when none
}

// parting is how long a node still gets in after its use has ended. It hears of that end over this very way.
const parting = 2 * time.Minute

func (s *shared) lets(n byte, now time.Time) bool {
	return s.users == nil || s.users[n] != "" || now.UnixNano() < s.until[n]
}

// letsPort reports whether node n may exchange packet b with a share that has restricted ports.
// shareAddr is the address in the shared subnet (dst outbound, src inbound) and portOffset is the port offset in the TCP header (2 dst, 0 src).
func (s *shared) letsPort(n byte, b []byte, shareAddr [4]byte, portOffset int) bool {
	if len(s.portUsers) == 0 || b[9] != protocolTCP {
		return true
	}
	if binary.BigEndian.Uint16(b[6:])&0x1fff != 0 || len(b) < ipHeader+tcpHeader {
		return false
	}
	port := binary.BigEndian.Uint16(b[ipHeader+portOffset:])
	if port == portDNS && netip.AddrFrom4(shareAddr) == s.subnet.Addr().Next() {
		return true
	}
	allowed, restricted := s.portUsers[port]
	return !restricted || allowed[n]
}

// part gives the users of before their time, when they are still the same nodes.
func (s *shared) part(before *[]shared, ids *[256]string, now time.Time) {
	if before == nil || s.users == nil {
		return
	}
	for _, was := range *before {
		if !was.own || was.subnet != s.subnet || was.users == nil {
			continue
		}
		for n, id := range was.users {
			if id == "" {
				id = was.parted[n]
			} else {
				was.until[n] = now.Add(parting).UnixNano()
			}
			if id != "" && ids[n] == id && s.users[n] == "" {
				s.until[n], s.parted[n] = was.until[n], id
			}
		}
	}
}

func (m *Mesh) shared(a [4]byte) *shared {
	all, at := m.shares.Load(), netip.AddrFrom4(a)
	if all == nil {
		return nil
	}
	for i := range *all {
		if (*all)[i].subnet.Contains(at) {
			return &(*all)[i]
		}
	}
	return nil
}

// sharedBy are the networks of a node that this one uses, as more addresses that the node may send from.
func sharedBy(l *control.List, p *control.Peer) (addrs string) {
	for _, s := range p.Shares {
		if l.Uses(s.Subnet) {
			addrs += " " + s.Subnet.String()
		}
	}
	return addrs
}

// setShares has m.mu.
func (m *Mesh) setShares(l *control.List) {
	now := []shared{}
	before := m.shares.Load()
	m.uploads = control.UploadLimit{}
	var ids [256]string
	ids[m.n] = l.Self.ID
	for _, p := range l.Peers {
		ids[p.N()] = p.ID
	}
	for _, s := range l.Self.Shares {
		m.uploads = s.Uploads
		own := shared{subnet: s.Subnet, n: m.n, own: true, used: l.Uses(s.Subnet)}
		if s.Users != nil {
			own.users = &[256]string{}
			for _, a := range s.Users {
				if l.Network.Contains(a) {
					n := a.As4()[3]
					own.users[n] = cmp.Or(ids[n], "?") // one that is not in the list has no tunnel
				}
			}
			own.part(before, &ids, time.Now())
		}
		if len(s.RestrictedPorts) > 0 {
			own.portUsers = make(map[uint16][256]bool, len(s.RestrictedPorts))
			malformed := false
			for _, rp := range s.RestrictedPorts {
				if rp.Port == 0 {
					malformed = true
					break
				}
				var allowed [256]bool
				for _, a := range rp.Nodes {
					if a.Is4() && l.Network.Contains(a) {
						allowed[a.As4()[3]] = true
					}
				}
				own.portUsers[rp.Port] = allowed
			}
			if malformed {
				continue
			}
		}
		now = append(now, own)
	}
	for _, p := range l.Peers {
		for _, s := range p.Shares {
			if l.Uses(s.Subnet) {
				now = append(now, shared{subnet: s.Subnet, n: p.N(), used: true})
			}
		}
	}
	m.shares.Store(&now)
	if before != nil {
		for _, s := range *before {
			if !slices.ContainsFunc(now, func(o shared) bool { return o.subnet == s.subnet && o.n == s.n && o.own == s.own && o.used == s.used }) {
				m.firewall.ForgetNetwork(s.subnet)
			}
		}
	}
	m.keepExit()
	m.sayUploads()
}

// departToShare sends a packet of this machine to a shared network.
func (m *Mesh) departToShare(s *shared, b []byte, now time.Time) {
	if [4]byte(b[12:16]) != m.addr {
		if s.used {
			m.reset(b)
		}
		m.refused.Add(1)
		return
	}
	// A tunnel that is dialled at an address in there would run in itself.
	loop := b[9] == protocolUDP && len(b) >= ipHeader+udpHeader && m.o.Port != 0 && binary.BigEndian.Uint16(b[ipHeader:]) == uint16(m.o.Port)
	if !s.used || loop || b[9] == protocolProbe || (s.own && !s.letsPort(m.n, b, [4]byte(b[16:20]), 2)) || !m.firewall.OutToShare(b, now) {
		m.refused.Add(1)
		return
	}
	if s.own {
		if m.relay(&m.mine, b) {
			m.sent.Add(1)
		}
		return
	}
	if m.clashes(b, now) { // only after the firewall has noted it, see begin
		m.firewall.ForgetTCP([4]byte(b[16:20]), binary.BigEndian.Uint16(b[ipHeader:]), portHTTPS)
		m.reset(b)
		m.refused.Add(1)
		return
	}
	if p := m.peers[s.n].Load(); p != nil {
		m.send(p, b, now, &m.mine)
	} else {
		m.refused.Add(1)
	}
}

// toRelay takes a packet of another node for the network that this one shares.
func (m *Mesh) toRelay(b []byte, now time.Time) bool {
	s, p := m.shared([4]byte(b[16:20])), m.peers[b[15]].Load()
	if s == nil || !s.own || p == nil || !s.lets(b[15], now) || !s.letsPort(b[15], b, [4]byte(b[16:20]), 2) || p.addr != [4]byte(b[12:16]) || len(b) > MaxMTU || b[9] == protocolProbe {
		return false
	}
	p.traffic.Store(now.UnixNano())
	m.relay(&p.relay, b)
	return true
}

// relay hands a packet to the relay, or drops it when none is there or too many wait.
func (m *Mesh) relay(owner *share, b []byte) bool {
	e := m.exit.Load()
	if e == nil || e.conn.Load() == nil {
		m.busy.Add(1)
		return false
	}
	q := m.pool.get(owner, len(b))
	if q == nil {
		m.busy.Add(1)
		return false
	}
	copy(q.b[:], b)
	return e.put(q)
}

// fromRelay takes a packet of the relay, which is at b[offset:].
func (m *Mesh) fromRelay(buf []byte, offset int, now time.Time) {
	b := buf[offset:]
	if !whole(b) || len(b) > MaxMTU || b[9] == protocolProbe {
		m.refused.Add(1)
		return
	}
	s, to := m.shared([4]byte(b[12:16])), [4]byte(b[16:20])
	if s == nil || !s.own {
		m.refused.Add(1)
		return
	}
	if ofDevices(to[:3]) {
		m.toDevice(s, b)
		return
	}
	if to == m.addr {
		if !s.letsPort(m.n, b, [4]byte(b[12:16]), 0) {
			m.refused.Add(1)
			return
		}
		if m.firewall.InFromRelay(b, now) {
			m.received.Add(1)
			_, _ = m.o.TUN.Write([][]byte{buf}, offset)
		}
		return
	}
	// The other node lets in only what answers it.
	if p := m.peers[to[3]].Load(); p != nil && p.addr == to && s.lets(to[3], now) && s.letsPort(to[3], b, [4]byte(b[12:16]), 0) {
		m.send(p, b, now, &m.mine)
		return
	}
	m.refused.Add(1)
}

// reset ends a connection that began over another way: its packets have the source address of that one, so no answer could find its
// way back here, and it would hang for minutes.
func (m *Mesh) reset(b []byte) {
	if buf, r := resetOf(b); r != nil {
		_, _ = m.o.TUN.Write([][]byte{buf}, len(buf)-len(r))
	}
}

// resetOf is the reset that answers a packet, nil when none does. buf has it at its end, with room before it for a tunnel device.
func resetOf(b []byte) (buf, out []byte) {
	if b[9] != protocolTCP || binary.BigEndian.Uint16(b[6:])&0x1fff != 0 || len(b) < ipHeader+tcpHeader {
		return nil, nil
	}
	t := b[ipHeader:]
	flags, data := t[13], int(t[12]>>4)*4
	if flags&tcpRst != 0 || data < tcpHeader || data > len(t) {
		return nil, nil
	}
	const offset = 16
	buf = make([]byte, offset+ipHeader+tcpHeader)
	out = buf[offset:]
	header(out, len(out), protocolTCP, [4]byte(b[16:20]), [4]byte(b[12:16]))
	r := out[ipHeader:]
	copy(r[0:2], t[2:4])
	copy(r[2:4], t[0:2])
	r[12] = tcpHeader / 4 << 4
	if flags&tcpAck != 0 { // as RFC 9293 has it, 3.10.7.1
		copy(r[4:8], t[8:12])
		r[13] = tcpRst
	} else {
		n := uint32(len(t) - data)
		if flags&tcpSyn != 0 {
			n++
		}
		if flags&tcpFin != 0 {
			n++
		}
		binary.BigEndian.PutUint32(r[8:], binary.BigEndian.Uint32(t[4:])+n)
		r[13] = tcpRst | tcpAck
	}
	sum := uint32(protocolTCP + tcpHeader)
	for i := 12; i < len(out); i += 2 {
		sum += uint32(binary.BigEndian.Uint16(out[i:]))
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	binary.BigEndian.PutUint16(r[16:], ^uint16(sum))
	return buf, out
}

// Reaches reports whether packets for a node, or for the relay here when it is this one, have somewhere to go.
func (m *Mesh) Reaches(node netip.Addr) bool {
	if node.As4() == m.addr {
		up, _, _ := m.Relay()
		return up
	}
	p := m.peers[node.As4()[3]].Load()
	if p == nil || p.addr != node.As4() {
		return false
	}
	w := p.now.Load()
	return w != nil && w.up.Load()
}

// life is what tells a working Mesh from one that hangs.
type life struct {
	departing     atomic.Int64 // since when fromKernel has packets in its hands, 0 while it waits for some
	watched       atomic.Int64 // the last round of watch, which needs m.mu
	entered, left atomic.Uint64
	stuck         uint64 // left, when Alive last found somebody inside
	since         time.Time
}

// Alive reports whether the packets of both directions and the paths have moved within the time. Only one may ask at a time.
func (m *Mesh) Alive(now time.Time, within time.Duration) bool {
	old := func(at int64) bool { return at != 0 && now.Sub(time.Unix(0, at)) > within }
	l := &m.life
	left := l.left.Load() // before entered, or a packet between the two would look stuck
	if inside := l.entered.Load() != left; !inside || left != l.stuck || l.since.IsZero() {
		l.stuck, l.since = left, now
	}
	return !old(l.departing.Load()) && !old(l.watched.Load()) && now.Sub(l.since) <= within
}
