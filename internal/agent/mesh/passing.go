package mesh

import (
	"encoding/binary"
	"math/rand/v2"
	"net/netip"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// The way of a device to the services of a network that another node shares. The entrance puts its own address and a port of its own in
// place of the device's, and the device's back into the answers. So the other node sees the entrance, which is a user of its share, and
// needs to know nothing of devices.
//
// Everything is closed until Open says that this node itself uses the network, and each packet is checked anew, in both directions.

const (
	// Its ports are below those that Linux gives to programs by default, so the machine's own connections seldom have one.
	firstPassingPort = 16384
	passingPorts     = 16384

	// The relay of the other node counts them all as this node's, which may have 512: half of them stay for the machine.
	maxPassing     = 256
	maxPassingEach = maxPassing / 2
	// One node that shares cannot take the room of the others.
	maxPassingNode = maxPassing / 4 * 3

	// unanswered is how long an entry stays after a SYN without an answer. The relay dials for at most 5 s.
	unanswered = 30 * time.Second
	// ended is how long it stays after the end of the connection, or before the device has completed it. No packet moves that end, only a new
	// SYN of the device: else the node that shares could keep the entry for ever, also with the answers that it gets out of the device.
	ended = 90 * time.Second
	// farewell is how long after the end packets of the device still pass. The relay forgets a connection 2 minutes after the last one, so
	// a device cannot have many more of them there than here by an end that only looks like one.
	farewell = 10 * time.Second
	// silent is how long it stays without a packet of the device. The relay asks every 60 s, and the device answers while the connection lives.
	// Packets of the other side do not count: a device that is gone would have its connections as long as the other node likes.
	silent = 10 * time.Minute

	// passingLines is how many connections are logged at once at most.
	passingLines = 20
	// fullEvery is the shortest time between two lines about the same limit.
	fullEvery = time.Minute
)

// passing is the table of these connections.
type passing struct {
	mu    sync.Mutex              // may be taken with Mesh.mu, never the other way round
	open  map[netip.Prefix]string // the key of the node that shares it, with which this node uses it
	out   map[outward]*passage
	back  map[backward]*passage
	swept time.Time            // when somebody last looked for old ones because there was no room
	said  map[string]time.Time // when each limit was last logged
	port  func() uint16        // where the search for a free one begins; nil is anywhere
}

// outward is a connection as the device has it, and backward as the service has it: always at 443.
type outward struct {
	device  [4]byte
	port    uint16
	service [4]byte
}

type backward struct {
	service [4]byte
	port    uint16
}

type passage struct {
	outward
	at     uint16 // the port here
	client *client
	peer   *peer  // the node that shares
	first  uint32 // the sequence number of the SYN that began it

	answered, complete    bool // by the service, and by the device after that
	deviceEnds, otherEnds bool // a FIN of that side
	began                 time.Time
	last                  time.Time // the last packet of the device
	over                  time.Time // when the connection ended, by a reset or by both sides; zero while it is open
	bytes                 uint64
}

// Open lets devices into a network of another node, as long as the node with this key shares it. Without a key it is closed, and all
// connections there end. It must not wait for m.mu: whoever calls may hold what somebody with m.mu waits for.
func (m *Mesh) Open(subnet netip.Prefix, key string) {
	p := &m.passing
	p.mu.Lock()
	if p.open == nil {
		p.open = map[netip.Prefix]string{}
	}
	if p.open[subnet] = key; key == "" {
		delete(p.open, subnet)
	}
	gone := m.sweep(time.Now())
	p.mu.Unlock()
	m.sayPassed(gone)
}

// passable is the node that gets a device's packets for an address, nil when they are to go nowhere. It has passing.mu.
func (m *Mesh) passable(to [4]byte) *peer {
	s := m.shared(to)
	if s == nil || s.own || !s.used || s.subnet.Bits() < control.DeviceRoute.Bits() || !control.DeviceRoute.Contains(s.subnet.Addr()) {
		return nil
	}
	if p := m.peers[s.n].Load(); p != nil && p.key == m.passing.open[s.subnet] {
		return p
	}
	return nil
}

// counts reports whether a connection still does: its device, its network and the node there are those of its beginning. It has passing.mu.
func (m *Mesh) counts(e *passage, now time.Time) bool {
	most := silent
	if !e.answered {
		most = unanswered
	} else if !e.complete {
		most = ended
	}
	return now.Sub(e.last) <= most && (e.over.IsZero() || now.Sub(e.over) <= ended) && m.clients[e.device[3]].Load() == e.client && m.passable(e.service) == e.peer
}

// ends notes the end of the connection once: with a reset, or when both sides have sent a FIN.
func (e *passage) ends(flags byte, now time.Time) {
	if e.over.IsZero() && (flags&tcpRst != 0 || e.deviceEnds && e.otherEnds) {
		e.over = now
	}
}

// sweep takes out what does not count any more, and returns it for sayPassed. It has passing.mu.
func (m *Mesh) sweep(now time.Time) (gone []*passage) {
	for _, e := range m.passing.out {
		if !m.counts(e, now) {
			m.passing.drop(e)
			gone = append(gone, e)
		}
	}
	return gone
}

func (p *passing) drop(e *passage) {
	delete(p.out, e.outward)
	delete(p.back, backward{e.service, e.at})
}

// sweepPassing is sweep for whoever has not passing.mu.
func (m *Mesh) sweepPassing(now time.Time) {
	m.passing.mu.Lock()
	gone := m.sweep(now)
	m.passing.mu.Unlock()
	m.sayPassed(gone)
}

// sayPassed logs connections that ended: the relay of the other node knows them only as this node's. It has no lock that a packet needs.
func (m *Mesh) sayPassed(gone []*passage) {
	said, left := 0, 0
	for _, e := range gone {
		if !e.complete {
			continue
		}
		if said++; said > passingLines {
			left++
			continue
		}
		m.o.Log.Info("a device's connection to another node has ended", "device", e.client.id, "service", netip.AddrFrom4(e.service).String(),
			"seconds", int(e.last.Sub(e.began).Seconds()), "bytes", e.bytes)
	}
	if left > 0 {
		m.o.Log.Info("more connections of devices have ended", "notLogged", left)
	}
}

// sayFull logs that a device got no connection, and which limit it was: each at most once in fullEvery.
func (m *Mesh) sayFull(limit string, c *client, to *peer, now time.Time) {
	p := &m.passing
	p.mu.Lock()
	last, said := p.said[limit]
	if said = said && now.Sub(last) < fullEvery; !said {
		if p.said == nil {
			p.said = map[string]time.Time{}
		}
		p.said[limit] = now
	}
	all := len(p.out)
	p.mu.Unlock()
	if !said {
		m.o.Log.Warn("no room for a device's connection to another node", "limit", limit, "device", c.id, "node", netip.AddrFrom4(to.addr).String(), "connections", all)
	}
}

// full is the limit that leaves no room for a connection of this device to this node, "" for none. It has passing.mu.
func (p *passing) full(device [4]byte, to *peer) string {
	own, there := 0, 0
	for _, e := range p.out {
		if e.device == device {
			own++
		}
		if e.peer == to {
			there++
		}
	}
	switch {
	case len(p.out) >= maxPassing:
		return "table"
	case own >= maxPassingEach:
		return "device"
	case there >= maxPassingNode:
		return "node"
	}
	return ""
}

// begin makes the entry of a connection, or returns nil when there is no room. It has passing.mu.
func (m *Mesh) begin(at outward, c *client, to *peer, first uint32, now time.Time) *passage {
	p := &m.passing
	if p.full(at.device, to) != "" {
		return nil
	}
	if p.out == nil {
		p.out, p.back = map[outward]*passage{}, map[backward]*passage{}
	}
	start := rand.N[uint16](passingPorts)
	if p.port != nil {
		start = p.port() - firstPassingPort
	}
	for i := range uint16(maxPassing) {
		e := &passage{outward: at, at: firstPassingPort + (start+i)%passingPorts, client: c, peer: to, first: first, began: now, last: now}
		k := backward{at.service, e.at}
		if p.back[k] != nil {
			continue
		}
		// The entry and the look at the machine's connections are under one lock. The machine has its connection noted by the firewall first and
		// looks here after that (departToShare), so of two at the same moment one always sees the other.
		p.out[at], p.back[k] = e, e
		if !m.firewall.Knows(at.service, e.at, portHTTPS, now) {
			return e
		}
		p.drop(e)
	}
	return nil
}

// clashes reports whether a packet of the machine has the port of a device's connection to the same service. The firewall must
// have noted it before.
func (m *Mesh) clashes(b []byte, now time.Time) bool {
	if b[9] != protocolTCP || binary.BigEndian.Uint16(b[6:])&0x1fff != 0 || len(b) < ipHeader+tcpHeader || binary.BigEndian.Uint16(b[ipHeader+2:]) != portHTTPS {
		return false
	}
	m.passing.mu.Lock()
	defer m.passing.mu.Unlock()
	e := m.passing.back[backward{[4]byte(b[16:20]), binary.BigEndian.Uint16(b[ipHeader:])}]
	return e != nil && m.counts(e, now)
}

// tcpOf reads what counts of a whole, unfragmented TCP packet. It is not ok when the lengths or flags are none that TCP has.
func tcpOf(b []byte) (flags byte, seq, ack uint32, ok bool) {
	t := b[ipHeader:]
	flags = t[13] & (tcpFin | tcpSyn | tcpRst | tcpAck)
	if n := int(t[12]>>4) * 4; n < tcpHeader || n > len(t) || flags&tcpSyn != 0 && flags&(tcpFin|tcpRst) != 0 {
		return 0, 0, 0, false
	}
	return flags, binary.BigEndian.Uint32(t[4:]), binary.BigEndian.Uint32(t[8:]), true
}

// passOn takes a packet of a device for a network of another node. forDevices has let it through.
func (m *Mesh) passOn(c *client, b []byte, now time.Time) {
	flags, seq, _, ok := tcpOf(b)
	if !ok || flags&(tcpSyn|tcpAck) == tcpSyn|tcpAck {
		m.refused.Add(1)
		return
	}
	at := outward{c.addr, binary.BigEndian.Uint16(b[ipHeader:]), [4]byte(b[16:20])}
	p := &m.passing
	p.mu.Lock()
	to := m.passable(at.service)
	if to == nil || m.clients[c.addr[3]].Load() != c { // removed a moment ago
		p.mu.Unlock()
		m.refused.Add(1)
		return
	}
	var gone []*passage
	var limit string
	e := p.out[at]
	if e != nil && !m.counts(e, now) {
		p.drop(e)
		gone, e = append(gone, e), nil
	}
	if e == nil && flags == tcpSyn {
		if e = m.begin(at, c, to, seq, now); e == nil && now.Sub(p.swept) >= time.Second { // a flood of them must not keep the lock
			p.swept = now
			gone = append(gone, m.sweep(now)...)
			e = m.begin(at, c, to, seq, now)
		}
		if e == nil {
			limit = p.full(at.device, to)
		}
	} else if e != nil && !e.answered && flags&tcpRst == 0 && (flags != tcpSyn || seq != e.first) {
		e = nil // nothing of it can be right before the service has answered the one that is on its way
	} else if e != nil && flags&tcpSyn == 0 && !e.over.IsZero() && now.Sub(e.over) > farewell {
		e = nil
	}
	if e == nil {
		p.mu.Unlock()
		m.sayPassed(gone)
		if limit != "" {
			m.sayFull(limit, c, to, now)
		}
		m.refused.Add(1)
		// Its program hears of it at once, and tries again.
		if _, r := resetOf(b); r != nil {
			m.toClient(c, r)
		}
		return
	}
	e.last = now
	e.bytes += uint64(len(b))
	switch {
	case flags&tcpSyn != 0: // the same port again, after a connection that has ended or not
		e.deviceEnds, e.otherEnds, e.over = false, false, time.Time{}
	case flags&tcpRst == 0:
		e.complete = true
		e.deviceEnds = e.deviceEnds || flags&tcpFin != 0
	}
	e.ends(flags, now)
	port := e.at
	p.mu.Unlock()
	m.sayPassed(gone)
	readdress(b, 12, m.addr, 0, port)
	m.send(to, b, now, &c.share)
}

// passBack takes a packet of a service in s, the network of another node, that answers a device. It returns false when that is no connection of a device; then
// it can be one of the machine.
func (m *Mesh) passBack(s *shared, b []byte, now time.Time) bool {
	if b[9] != protocolTCP || binary.BigEndian.Uint16(b[6:])&0x1fff != 0 || len(b) < ipHeader+tcpHeader || binary.BigEndian.Uint16(b[ipHeader:]) != portHTTPS {
		return false
	}
	service := [4]byte(b[12:16])
	p := &m.passing
	p.mu.Lock()
	e := p.back[backward{service, binary.BigEndian.Uint16(b[ipHeader+2:])}]
	if e == nil || !m.counts(e, now) {
		p.mu.Unlock()
		return false
	}
	flags, _, ack, ok := tcpOf(b)
	// Nobody there begins a connection. The first answer has to be one to this very SYN: the relay may still have an older connection with the
	// port, of another device or of before a start of this agent.
	if !ok || !forDevices(b, 0, service, s) || flags&(tcpSyn|tcpAck) == tcpSyn ||
		!e.answered && (flags&tcpAck == 0 || flags&(tcpSyn|tcpRst) == 0 || ack != e.first+1) {
		p.mu.Unlock()
		m.refused.Add(1)
		return true
	}
	e.bytes += uint64(len(b))
	if !e.answered && flags&tcpRst != 0 {
		p.drop(e) // refused: the relay has nothing of it, and a program that tries again and again needs no more entries
	}
	e.answered = true
	e.otherEnds = e.otherEnds || flags&tcpFin != 0
	e.ends(flags, now)
	p.mu.Unlock()
	e.peer.traffic.Store(now.UnixNano())
	readdress(b, 16, e.device, 2, e.port)
	m.toClient(e.client, b)
	return true
}

// readdress puts another address and port into a TCP packet, at these offsets in its two headers, and changes both checksums by the
// difference (RFC 1624): one that was wrong stays wrong.
func readdress(b []byte, addr int, to [4]byte, port int, n uint16) {
	t := b[ipHeader:]
	word := func(p []byte) uint32 { return uint32(binary.BigEndian.Uint16(p)) }
	diff := (0xffff ^ word(b[addr:])) + (0xffff ^ word(b[addr+2:])) + word(to[:]) + word(to[2:])
	fix := func(sum []byte, diff uint32) {
		diff += 0xffff ^ word(sum)
		for diff > 0xffff {
			diff = diff>>16 + diff&0xffff
		}
		binary.BigEndian.PutUint16(sum, ^uint16(diff))
	}
	fix(b[10:], diff)
	fix(t[16:], diff+(0xffff^word(t[port:]))+uint32(n))
	copy(b[addr:addr+4], to[:])
	binary.BigEndian.PutUint16(t[port:], n)
}
