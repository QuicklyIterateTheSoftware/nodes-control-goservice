// Package firewall decides which packets of other nodes reach this machine: pings, answers to what the machine
// itself began, and new connections to the allowed ports. Nothing else.
//
// It stands before the tunnel device. So the kernel, and with it Docker's rules for published ports, never sees a
// packet that is not allowed, and no firewall table of the machine is needed or touched.
package firewall

import (
	"encoding/binary"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

const (
	icmp = 1
	tcp  = 6
	udp  = 17

	// answered is how long after the last packet to a peer its UDP answers are let in.
	answered = 3 * time.Minute
	// maxFlows bounds the memory of UDP.
	maxFlows = 16 << 10
)

// Firewall filters the packets of one machine. Its zero value lets in pings and answers only.
type Firewall struct {
	ports atomic.Pointer[map[control.Port]bool]

	mu    sync.Mutex
	flows map[flow]time.Time // UDP that this machine sent, and when last

	dropped atomic.Uint64
}

// flow is a UDP conversation as this machine sees it.
type flow struct {
	peer          [4]byte
	local, remote uint16
}

// Allow replaces the ports that other nodes may open.
func (f *Firewall) Allow(ports []control.Port) {
	set := make(map[control.Port]bool, len(ports))
	for _, p := range ports {
		set[p] = true
	}
	f.ports.Store(&set)
}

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
func (f *Firewall) Out(p []byte, now time.Time) bool {
	t, first := transport(p)
	switch {
	case t == nil:
		return false
	case p[9] == icmp || p[9] == tcp || p[9] == udp && !first:
		return true
	case p[9] != udp || len(t) < 8:
		return false
	}
	k := flow{[4]byte(p[16:20]), binary.BigEndian.Uint16(t), binary.BigEndian.Uint16(t[2:])}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.flows == nil {
		f.flows = map[flow]time.Time{}
	}
	if _, known := f.flows[k]; !known && len(f.flows) >= maxFlows {
		f.makeRoom(now)
	}
	f.flows[k] = now
	return true
}

func (f *Firewall) makeRoom(now time.Time) {
	for k, last := range f.flows {
		if now.Sub(last) > answered {
			delete(f.flows, k)
		}
	}
	for k := range f.flows { // any, when all are in use
		if len(f.flows) < maxFlows*3/4 {
			return
		}
		delete(f.flows, k)
	}
}

// In reports whether a packet of another node may reach this machine.
func (f *Firewall) In(p []byte, now time.Time) bool {
	if f.in(p, now) {
		return true
	}
	f.dropped.Add(1)
	return false
}

func (f *Firewall) in(p []byte, now time.Time) bool {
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
		case 0, 3, 8, 11: // echo reply, unreachable, echo, time exceeded. No redirects.
			return true
		}
		return false
	case tcp:
		if len(t) < 20 {
			return false
		}
		// Without a SYN there is no new connection: the kernel answers a stray packet with a reset at most. So
		// connections need no memory here, and go on after a restart of the agent.
		const syn, ack = 0x02, 0x10
		if t[13]&(syn|ack) != syn {
			return true
		}
		return f.allowed(control.Port{TCP: true, Port: binary.BigEndian.Uint16(t[2:])})
	case udp:
		if len(t) < 8 {
			return false
		}
		local := binary.BigEndian.Uint16(t[2:])
		if f.allowed(control.Port{Port: local}) {
			return true
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		last, known := f.flows[flow{[4]byte(p[12:16]), local, binary.BigEndian.Uint16(t)}]
		return known && now.Sub(last) <= answered
	}
	return false
}

func (f *Firewall) allowed(p control.Port) bool {
	ports := f.ports.Load()
	return ports != nil && (*ports)[p]
}
