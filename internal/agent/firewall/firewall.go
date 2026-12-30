// Package firewall decides which packets of other nodes reach this machine: pings, answers to what the machine
// itself began, and new connections to the allowed ports and to the agent's own (Pass). Nothing else.
//
// It stands before the tunnel device. So the kernel, and with it Docker's rules for published ports, never sees a
// packet that is not allowed, and no firewall table of the machine is needed or touched.
package firewall

import (
	"encoding/binary"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

const (
	icmp = 1
	tcp  = 6
	udp  = 17

	// answered is how long after the last packet to a peer its UDP answers are let in, and how long an ended TCP
	// connection is known.
	answered = 3 * time.Minute
	// quiet is how long a TCP connection is known without a packet of this machine.
	quiet = 5 * 24 * time.Hour
	// settling is how long after the start parts of unknown TCP connections are let in: those of before the start.
	// The kernel answers one that it does not know either with a reset.
	settling = 10 * time.Minute
	// maxFlows bounds the memory of conversations.
	maxFlows = 16 << 10

	fin, syn, rst, ack = 0x01, 0x02, 0x04, 0x10
)

// Firewall filters the packets of one machine. Its zero value lets in pings and answers only.
type Firewall struct {
	// Began is when the agent started.
	Began time.Time

	ports   atomic.Pointer[map[control.Port]bool]
	passing atomic.Bool

	mu    sync.Mutex
	flows map[flow]known // what this machine sent to ports of others, but not from an allowed port of its own

	dropped atomic.Uint64
}

// flow is a conversation as this machine sees it.
type flow struct {
	tcp           bool
	peer          [4]byte
	local, remote uint16
}

type known struct {
	until time.Time
	ended bool // of TCP
}

// Allow replaces the ports that other nodes may open.
func (f *Firewall) Allow(ports []control.Port) {
	set := make(map[control.Port]bool, len(ports))
	for _, p := range ports {
		set[p] = true
	}
	f.ports.Store(&set)
}

// Pass lets other nodes in at control.ForwardPort, or not: only while the agent itself listens there.
func (f *Firewall) Pass(on bool) { f.passing.Store(on) }

// Forget ends the conversations with a peer: another machine may get its address.
func (f *Firewall) Forget(peer [4]byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k := range f.flows {
		if k.peer == peer {
			delete(f.flows, k)
		}
	}
}

// ForgetNetwork ends the conversations with a shared network.
func (f *Firewall) ForgetNetwork(subnet netip.Prefix) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k := range f.flows {
		if subnet.Contains(netip.AddrFrom4(k.peer)) {
			delete(f.flows, k)
		}
	}
}

// ForgetTCP ends one TCP conversation.
func (f *Firewall) ForgetTCP(peer [4]byte, local, remote uint16) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.flows, flow{true, peer, local, remote})
}

// Knows reports whether this machine has a TCP conversation with a peer.
func (f *Firewall) Knows(peer [4]byte, local, remote uint16, now time.Time) bool {
	return f.knows(flow{true, peer, local, remote}, now)
}

// Dropped is how many packets were not let in.
func (f *Firewall) Dropped() uint64 { return f.dropped.Load() }

// transport is the part after the IPv4 header, or nil when the packet is not one that this package can judge:
// p must be a whole IPv4 packet. first is false for the later fragments of a packet.
func transport(p []byte) (payload []byte, first bool) {
	header := int(p[0]&0x0f) * 4
	if header < 20 || header > len(p) {
		return nil, false
	}
	return p[header:], binary.BigEndian.Uint16(p[6:])&0x1fff == 0
}

// Out reports whether a packet of this machine may leave, and remembers what its answer will look like.
func (f *Firewall) Out(p []byte, now time.Time) bool { return f.out(p, now, false) }

// OutToShare is Out for a packet to a shared network. It is noted also from an allowed port: that one is open to nodes, and
// not to what is in a shared network.
func (f *Firewall) OutToShare(p []byte, now time.Time) bool { return f.out(p, now, true) }

func (f *Firewall) out(p []byte, now time.Time, share bool) bool {
	t, first := transport(p)
	switch {
	case t == nil:
		return false
	case p[9] == icmp || (p[9] == tcp || p[9] == udp) && !first:
		return true
	case p[9] == udp && len(t) >= 8:
	case p[9] == tcp && len(t) >= 20:
	default:
		return false
	}
	k := flow{p[9] == tcp, [4]byte(p[16:20]), binary.BigEndian.Uint16(t), binary.BigEndian.Uint16(t[2:])}
	if !share && f.allowed(control.Port{TCP: k.tcp, Port: k.local}) {
		return true // its packets are let in anyway
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.flows == nil {
		f.flows = map[flow]known{}
	}
	c, had := f.flows[k]
	if !had && k.tcp && t[13]&rst != 0 {
		return true // mostly the kernel's answer to a stray packet: others could fill the memory with those
	}
	if !had && len(f.flows) >= maxFlows {
		f.makeRoom(now)
	}
	if k.tcp {
		c.ended = t[13]&(fin|rst) != 0 || c.ended && t[13]&syn == 0
	}
	if c.until = now.Add(answered); k.tcp && !c.ended {
		c.until = now.Add(quiet)
	}
	f.flows[k] = c
	return true
}

// makeRoom forgets what is over, or else the quarter that has been quiet for the longest time.
func (f *Firewall) makeRoom(now time.Time) {
	type old struct {
		flow
		used time.Time
	}
	all := make([]old, 0, len(f.flows))
	for k, c := range f.flows {
		if now.After(c.until) {
			delete(f.flows, k)
			continue
		}
		used := c.until.Add(-answered)
		if k.tcp && !c.ended {
			used = c.until.Add(-quiet)
		}
		all = append(all, old{k, used})
	}
	if len(all) < maxFlows*3/4 {
		return
	}
	slices.SortFunc(all, func(a, b old) int { return a.used.Compare(b.used) })
	for _, o := range all[:maxFlows/4] {
		delete(f.flows, o.flow)
	}
}

// In reports whether a packet of another node may reach this machine.
func (f *Firewall) In(p []byte, now time.Time) bool { return f.judge(p, now, node) }

// InFromShare is In for a packet from the shared network of another node: only answers.
func (f *Firewall) InFromShare(p []byte, now time.Time) bool { return f.judge(p, now, share) }

// InFromRelay is In for a packet from the network that this node shares: only answers to what is known. Nothing in there can open a
// connection to the machine, nor try one from before the start.
func (f *Firewall) InFromRelay(p []byte, now time.Time) bool { return f.judge(p, now, relay) }

type sender int

const (
	node sender = iota
	share
	relay
)

func (f *Firewall) judge(p []byte, now time.Time, from sender) bool {
	if f.in(p, now, from) {
		return true
	}
	f.dropped.Add(1)
	return false
}

func (f *Firewall) in(p []byte, now time.Time, from sender) bool {
	t, first := transport(p)
	if t == nil {
		return false
	}
	if !first {
		// Without its first fragment, which is judged below, a packet is never put together. One that would lie
		// over the first fragment's header is refused, as it could change it.
		return int(binary.BigEndian.Uint16(p[6:])&0x1fff)*8 >= 64
	}
	switch p[9] {
	case icmp:
		if len(t) < 8 {
			return false
		}
		switch t[0] {
		case 0: // echo reply. No redirects.
			return true
		case 8: // echo
			return from == node
		case 3, 11: // unreachable, time exceeded: only about a packet from here to the sender
			about := t[8:]
			return len(about) >= 20 && about[0]>>4 == 4 && [4]byte(about[12:16]) == [4]byte(p[16:20]) && [4]byte(about[16:20]) == [4]byte(p[12:16])
		}
		return false
	case tcp:
		if len(t) < 20 {
			return false
		}
		local := binary.BigEndian.Uint16(t[2:])
		if from == node && f.allowed(control.Port{TCP: true, Port: local}) {
			return true
		}
		if t[13]&(syn|ack) == syn {
			return false
		}
		return f.knows(flow{true, [4]byte(p[12:16]), local, binary.BigEndian.Uint16(t)}, now) ||
			from != relay && t[13]&syn == 0 && now.Sub(f.Began) <= settling
	case udp:
		if len(t) < 8 {
			return false
		}
		local := binary.BigEndian.Uint16(t[2:])
		return from == node && f.allowed(control.Port{Port: local}) || f.knows(flow{false, [4]byte(p[12:16]), local, binary.BigEndian.Uint16(t)}, now)
	}
	return false
}

func (f *Firewall) knows(k flow, now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, known := f.flows[k]
	return known && !now.After(c.until)
}

func (f *Firewall) allowed(p control.Port) bool {
	if p.TCP && p.Port == control.ForwardPort && f.passing.Load() {
		return true
	}
	ports := f.ports.Load()
	return ports != nil && (*ports)[p]
}
