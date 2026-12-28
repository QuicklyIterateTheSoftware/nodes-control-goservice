package mesh

import (
	"context"
	"encoding/binary"
	"net/netip"
	"slices"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

const (
	// tick is the time between two probes of a path while the pair has traffic.
	tick = 500 * time.Millisecond
	// calm: without traffic for so long, only every slow-th tick has a probe.
	calm = 30 * time.Second
	slow = 10
	// misses in a row and a path is dead, proofs in a row and it works again.
	misses = 3
	proofs = 10
	// onlySmall long questions lost, with answers to the short ones between, and a way is left to any that works.
	onlySmall = 2
	// trickle is how many packets a tick still go over the only way when no answers come. A full line loses questions or brings answers
	// too late, and still carries a part of the rest: enough for calls and for what TCP tries again, about 1 Mbit/s. Not everything: whoever
	// fills the line would keep it full.
	trickle = 50
	// recall is after how many ticks a dead path is called again, at the next address.
	recall = 10
	// patient is how long the one that is to be called waits before it calls itself: two calls at once delay each
	// other by 5 s or more.
	patient = 2 * time.Second
	// spoke is how long after a question of the peer this side asks on a path that only the peer can call.
	spoke = 15 * time.Second
	// better is how often a defined address is asked while another one of the same peer is in use.
	better = 20 * tick
)

// peer is another node: one key at one address.
type peer struct {
	control.Peer
	id    string // these three never change
	key   string
	addr  [4]byte
	share share
	relay share                  // its part of share for the shared network, leaving room for probes
	ways  atomic.Pointer[[]*way] // in their order
	now   atomic.Pointer[way]    // where its packets go
	// traffic is when the last packet of a program went either way, in Unix nanoseconds.
	traffic atomic.Int64

	since  time.Time // guarded by Mesh.mu, like all of a way that is not atomic
	way    string
	trying bool // the defined address is asked just now
}

func (p *peer) at(gate byte) *way {
	for _, w := range *p.ways.Load() {
		if w.t.gate == gate {
			return w
		}
	}
	return nil
}

// way is one path to a peer.
type way struct {
	t *tunnel

	calls  bool      // this side makes the first handshake
	second bool      // but the other one goes first
	from   time.Time // before it, this side waits for the other's call
	places []place   // where the outside path can be dialled
	place  int
	direct netip.AddrPort // the defined direct address, when this side calls there

	alive        bool
	missed, good int
	long         bool // the last question was as long as a packet can be
	small        int  // how many long ones in a row were lost while short ones had answers
	asking       bool // a question is out
	asked        time.Time
	dead         int // ticks since it is dead

	up     atomic.Bool  // the last answers came: packets may go here
	few    atomic.Int32 // how many may until the next tick when it is not up
	number atomic.Uint32
	heard  atomic.Bool  // an answer came
	spoken atomic.Int64 // when the peer's last question came, in Unix nanoseconds
}

// place is an address to dial, or a name for one.
type place struct {
	at   netip.AddrPort
	host string
}

// shortProbe is a probe without padding, as an IPv4 packet.
const shortProbe = ipHeader + 5

// takes reports whether a packet may go over the way now.
func (w *way) takes() bool {
	return w.up.Load() || w.few.Load() > 0 && w.few.Add(-1) >= 0
}

// ask sends a question over the way. While the way has not proved itself, every second one is as long as a packet can
// be: a line that loses those never gets its answers in a row, and is used only when nothing else answers at all.
func (m *Mesh) ask(p *peer, w *way) {
	number, n := w.number.Add(1), shortProbe
	if w.long = !w.alive && number%2 == 0; w.long {
		n = MaxMTU
	}
	m.probe(p, w, &m.probes, 'q', number, n)
}

// probe sends a question or an answer of n bytes in all.
func (m *Mesh) probe(p *peer, w *way, of *share, kind byte, number uint32, n int) {
	q := m.pool.get(of, n)
	if q != nil {
		header(q.b[:], n, protocolProbe, m.addr, p.addr)
		clear(q.b[shortProbe:n])
		q.b[ipHeader] = kind
		binary.BigEndian.PutUint32(q.b[ipHeader+1:], number)
	}
	w.t.put(q, true)
}

// probed takes a probe that came from p through t.
func (m *Mesh) probed(p *peer, t *tunnel, b []byte) {
	w := p.at(t.gate)
	if w == nil || len(b) < shortProbe || len(b) > MaxMTU {
		return
	}
	number := binary.BigEndian.Uint32(b[ipHeader+1:])
	switch b[ipHeader] {
	case 'q':
		w.spoken.Store(time.Now().UnixNano())
		m.probe(p, w, &p.share, 'a', number, len(b))
	case 'a':
		if w.number.Load()-number < misses {
			w.heard.Store(true)
			w.up.Store(true)
		}
	}
}

// step is one tick for a peer.
func (m *Mesh) step(p *peer, count int, now time.Time) {
	calmed := now.Sub(time.Unix(0, p.traffic.Load())) > calm
	if calmed && (count+int(p.addr[3]))%slow != 0 {
		return
	}
	for _, w := range *p.ways.Load() {
		if w.asking {
			if w.heard.Swap(false) {
				w.missed, w.good = 0, w.good+1
				if w.long {
					w.small = 0
				}
			} else {
				if w.missed, w.good = w.missed+1, 0; w.missed >= misses {
					w.small = 0
				} else if w.long && w.missed == 1 {
					w.small++
				}
			}
		} else {
			w.missed, w.good = misses, 0
		}
		if w.missed >= misses {
			w.alive = false
		} else if w.good >= proofs {
			w.alive = true
		}
		w.up.Store(w.missed < misses)
		few := int32(0)
		if w.missed >= misses && w.t.session(p.key) { // without a session they would wait for one
			few = trickle
		}
		w.few.Store(few)
	}
	m.choose(p, now)
	for _, w := range *p.ways.Load() {
		if w.missed < misses {
			w.dead = 0
		} else if w.calls && !now.Before(w.from) {
			if w.dead > 0 && now.Sub(w.asked) >= recall*tick {
				w.asked = now
				m.nextPlace(p, w)
				w.t.call(p.key)
			} else if w.dead == 0 {
				if w.asked = now; w.second {
					w.asked = now.Add(patient)
				}
			}
			w.dead++
		}
		spoken := now.Sub(time.Unix(0, w.spoken.Load())) < spoke
		if w.asking = w.calls && !now.Before(w.from) || spoken; w.asking {
			m.ask(p, w)
		}
	}
}

// choose picks the first way that works. When the one in use is dead, one answer is enough for another.
func (m *Mesh) choose(p *peer, now time.Time) {
	ways, current := *p.ways.Load(), p.now.Load()
	lost := current == nil || !current.alive && current.missed >= misses
	want := current
	for _, w := range ways {
		if w.alive || lost && w.good > 0 || w == current && !lost && w.small < onlySmall {
			want = w
			break
		}
	}
	if want != current {
		p.now.Store(want)
	}
	if kind := m.kind(p, want); kind != p.way {
		m.o.Log.Info("path", "node", p.String(), "address", p.Addr.String(), "from", p.way, "to", kind)
		p.way, p.since = kind, now
		m.changed()
	}
}

// kind says for people and for the choice of a report which way w is.
func (m *Mesh) kind(p *peer, w *way) string {
	switch {
	case w == nil || !w.alive && w.missed >= misses:
		return "none"
	case w.t.gate == 0:
		return "outside"
	}
	return "gateway " + m.nameOf(w.t.gate)
}

func (m *Mesh) nameOf(n byte) string {
	if p := m.peers[n].Load(); p != nil {
		return p.String()
	}
	return ""
}

// nextPlace dials a dead peer at its next address; also when there is only one, because WireGuard may have left it for
// another that a datagram came from.
func (m *Mesh) nextPlace(p *peer, w *way) {
	w.place = (w.place + 1) % len(w.places)
	next := w.places[w.place]
	if next.host == "" {
		w.t.setEndpoint(p.key, next.at)
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		defer cancel()
		found, err := m.o.Resolve(ctx, next.host)
		i := slices.IndexFunc(found, func(a netip.Addr) bool { return control.Dialable(a.Unmap()) })
		if err != nil || i < 0 {
			return
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		a := found[i].Unmap()
		if m.peers[p.addr[3]].Load() == p && w.missed >= misses && w.places[w.place] == next {
			w.t.setEndpoint(p.key, netip.AddrPortFrom(a, next.at.Port()))
		}
	}()
}

// tryDirect asks the defined address of a gateway, whose public address is in use meanwhile, and goes back to it
// when it answers. For all other nodes the direct path is probed all the time.
func (m *Mesh) tryDirect() {
	var inUse map[string]netip.AddrPort
	for i := range m.peers {
		p := m.peers[i].Load()
		if p == nil {
			continue
		}
		w := p.at(0)
		if w == nil || !w.direct.IsValid() || len(w.places) < 2 && w.calls && w.places[0].at == w.direct && !m.gateway {
			continue
		}
		if inUse == nil {
			inUse = m.outside.endpoints()
		}
		if inUse[p.key] == w.direct || p.trying {
			continue
		}
		p.trying = true
		direct := w.direct
		go func() {
			answered := m.questions.ask(m.ctx, p, direct, 1) > 0
			m.mu.Lock()
			defer m.mu.Unlock()
			p.trying = false
			if answered && m.peers[p.addr[3]].Load() == p && p.at(0) == w && w.direct == direct {
				w.t.setEndpoint(p.key, direct)
				m.ask(p, w)
				m.changed()
			}
		}()
	}
}
