// Package mesh connects this machine with the other nodes: over a direct connection where one works, else through a
// gateway.
//
// Each path has a WireGuard tunnel of its own from end to end, and all of them are in this process. A packet from
// the kernel goes into the tunnel of the path that works now, so a change of the path is no more than another choice
// for the next packet. A packet from any path is taken when WireGuard ties it to the node it says it is from, and
// when the firewall lets it in.
//
// A gateway passes on the encrypted packets between two nodes, inside this process: they never reach the kernel, so
// nothing else can be reached through it, and no forwarding has to be switched on.
//
// The rules that both ends of a path follow are in docs/contract.md.
package mesh

import (
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/tun"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/firewall"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/wireguard/device"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/wireguard/udp"
)

// Options are what a Mesh is started with.
type Options struct {
	// PrivateKey is this machine's WireGuard key, 32 raw bytes, and Port its UDP port.
	PrivateKey []byte
	Port       int
	Memory     Memory
	// TUN is the machine's end: what the kernel sends to the network comes out of it. The Mesh closes it.
	TUN tun.Device
	Log *slog.Logger
	// Now is the time for questions to other agents, as the control service has it.
	Now func() time.Time
	// Results are those of earlier tests.
	Results []control.TestResult
	// Bind is the UDP socket; nil is that of internal/agent/wireguard/udp.
	Bind conn.Bind
	// Resolve looks up a gateway's name.
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	// Relay is the path of the socket for the relay of the network that this node shares; "" shares nothing.
	Relay string
	// Clients is what an earlier Mesh knew of the devices.
	Clients []Client
}

// Mesh is this machine's part of the network.
type Mesh struct {
	o       Options
	ctx     context.Context
	stop    context.CancelFunc
	wg      sync.WaitGroup
	buffers *device.Buffers
	pool    *packets
	// The shares are parts of the packet buffers: nobody's flood takes those of another.
	mine   share // the packets of this machine
	others share // those of all other nodes together
	probes share // the questions of this machine
	// A part of others, so that nothing is left out of the sum: all devices together leave two thirds of it to the nodes.
	devices share

	addr      [4]byte
	n         byte // the last number of addr
	id        string
	network   netip.Prefix
	key       string
	outside   *tunnel
	via       [256]atomic.Pointer[tunnel]
	peers     [256]atomic.Pointer[peer]
	clients   [256]atomic.Pointer[client]
	forwards  atomic.Bool
	firewall  firewall.Firewall
	questions *questions
	shares    atomic.Pointer[[]shared]
	passing   passing
	exit      atomic.Pointer[exit]
	noExit    string              // why there is none, guarded by mu
	uploads   control.UploadLimit // of the own share, guarded by mu
	told      told                // the relay of it, guarded by mu

	mu      sync.Mutex // changes
	gateway bool
	events  chan struct{}

	busy, refused, forwarded, sent, received atomic.Uint64
	life                                     life
}

// Counts are totals since the start.
type Counts struct {
	Sent      uint64 `json:"sent"`      // packets of this machine
	Received  uint64 `json:"received"`  // packets for this machine
	Forwarded uint64 `json:"forwarded"` // encrypted packets passed on, as a gateway
	Blocked   uint64 `json:"blocked"`   // packets for this machine that the firewall refused
	Refused   uint64 `json:"refused"`   // packets that have no business here
	Busy      uint64 `json:"busy"`      // packets lost because too many waited
}

// Counts returns them.
func (m *Mesh) Counts() Counts {
	return Counts{m.sent.Load(), m.received.Load(), m.forwarded.Load(), m.firewall.Dropped(), m.refused.Load(), m.busy.Load()}
}

// Start brings the tunnels up for the list.
func Start(o Options, l *control.List) (*Mesh, error) {
	private, err := ecdh.X25519().NewPrivateKey(o.PrivateKey)
	if err != nil {
		return nil, err
	}
	if o.Resolve == nil {
		o.Resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	m := &Mesh{
		o: o, buffers: device.NewBuffers(o.Memory.receive, o.Memory.send), pool: newPackets(o.Memory.waiting),
		mine:   share{most: int32(o.Memory.waiting / 2)},
		others: share{most: int32(o.Memory.waiting * 3 / 8)},
		probes: share{most: int32(o.Memory.waiting / 8)},
		addr:   l.Self.Addr.As4(), n: l.Self.N(), id: l.Self.ID, network: l.Network,
		key: base64.StdEncoding.EncodeToString(private.PublicKey().Bytes()), events: make(chan struct{}, 1),
	}
	m.devices = share{most: int32(o.Memory.waiting / 8), of: &m.others}
	m.ctx, m.stop = context.WithCancel(context.Background())
	m.questions = newQuestions(m, private, o.Results)
	bind := o.Bind
	if bind == nil {
		bind = udp.New()
	}
	outside := &socket{bind, m.questions}
	m.questions.bind = outside
	m.firewall.Began = time.Now()
	m.life.watched.Store(time.Now().UnixNano())
	if m.outside, err = m.newTunnel(0, outside, o.Port); err != nil {
		_ = o.TUN.Close()
		return nil, fmt.Errorf("UDP port %d: %w", o.Port, err)
	}
	if err := m.Apply(l); err != nil {
		m.Close()
		return nil, err
	}
	m.wg.Go(m.fromKernel)
	m.wg.Go(func() { // the device waits until somebody takes its events
		for {
			select {
			case <-m.ctx.Done():
				return
			case _, more := <-m.o.TUN.Events():
				if !more {
					return
				}
			}
		}
	})
	m.wg.Go(m.watch)
	return m, nil
}

// Port is the UDP port.
func (m *Mesh) Port() int { return m.outside.port() }

// Pass opens control.ForwardPort for the other nodes, or closes it.
func (m *Mesh) Pass(on bool) { m.firewall.Pass(on) }

// Done is closed when the tunnel device is gone, for example because somebody deleted it.
func (m *Mesh) Done() <-chan struct{} { return m.ctx.Done() }

// Changes tells that Paths or Results may have changed.
func (m *Mesh) Changes() <-chan struct{} { return m.events }

func (m *Mesh) changed() {
	select {
	case m.events <- struct{}{}:
	default:
	}
}

// Close ends all tunnels, and with them the tunnel device.
func (m *Mesh) Close() {
	m.stop()
	_ = m.o.TUN.Close()
	m.wg.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.via {
		if t := m.via[i].Swap(nil); t != nil {
			t.close()
		}
	}
	m.outside.close()
	m.closeExit()
}

// fromKernel sends what programs on this machine have for other nodes.
func (m *Mesh) fromKernel() {
	defer m.stop()
	const offset = 16
	bufs, sizes := make([][]byte, m.o.TUN.BatchSize()), make([]int, m.o.TUN.BatchSize())
	for i := range bufs {
		bufs[i] = make([]byte, offset+2048)
	}
	for {
		m.life.departing.Store(0)
		n, err := m.o.TUN.Read(bufs, sizes, offset)
		if err != nil && !errors.Is(err, tun.ErrTooManySegments) {
			if m.ctx.Err() == nil {
				m.o.Log.Error("the tunnel device is gone", "error", err)
			}
			return
		}
		now := time.Now()
		m.life.departing.Store(now.UnixNano())
		for i := range n {
			m.depart(bufs[i][offset:offset+sizes[i]], now)
		}
	}
}

func (m *Mesh) depart(b []byte, now time.Time) {
	if !whole(b) || len(b) > MaxMTU {
		m.refused.Add(1) // IPv6
		return
	}
	if s := m.shared([4]byte(b[16:20])); s != nil {
		m.departToShare(s, b, now)
		return
	}
	p := m.peers[b[19]].Load()
	// Another source is a packet of another network that the machine passes on.
	if [4]byte(b[12:16]) != m.addr || p == nil || p.addr != [4]byte(b[16:20]) || !m.firewall.Out(b, now) {
		m.refused.Add(1)
		return
	}
	m.send(p, b, now, &m.mine)
}

// send gives a packet to the tunnel of a node, in a buffer of the owner's part.
func (m *Mesh) send(p *peer, b []byte, now time.Time, owner *share) {
	p.traffic.Store(now.UnixNano())
	w := p.now.Load()
	if w == nil || !w.takes() {
		m.busy.Add(1)
		return
	}
	q := m.pool.get(owner, len(b))
	if q != nil {
		copy(q.b[:], b)
	}
	w.t.put(q, false)
	m.sent.Add(1)
}

// arrived takes what WireGuard decrypted.
func (m *Mesh) arrived(t *tunnel, bufs [][]byte, offset int) {
	m.life.entered.Add(1)
	defer m.life.left.Add(1)
	in := make([][]byte, 0, len(bufs))
	now := time.Now()
	for _, buf := range bufs {
		b := buf[offset:]
		if !whole(b) {
			m.refused.Add(1)
			continue
		}
		if t.gate == 0 && ofDevices(b[12:15]) { // before all that looks a sender up by its last number
			m.fromDevice(b, now)
			continue
		}
		if [4]byte(b[16:20]) != m.addr {
			if !m.toRelay(b, now) && (t.gate != 0 || !m.pass(b)) {
				m.refused.Add(1)
			}
			continue
		}
		p := m.peers[b[15]].Load()
		if p == nil || p.addr != [4]byte(b[12:16]) {
			// WireGuard ties a shared network to the key of its node.
			if s := m.shared([4]byte(b[12:16])); s == nil || s.own {
				m.refused.Add(1) // removed a moment ago
			} else if m.passBack(s, b, now) { // it is a device's, and never the machine's
				continue
			} else if m.firewall.InFromShare(b, now) {
				if p := m.peers[s.n].Load(); p != nil {
					p.traffic.Store(now.UnixNano())
				}
				in = append(in, buf)
			}
			continue
		}
		if b[9] == protocolProbe {
			m.probed(p, t, b)
			continue
		}
		if m.firewall.In(b, now) {
			p.traffic.Store(now.UnixNano())
			in = append(in, buf)
		}
	}
	if len(in) > 0 {
		m.received.Add(uint64(len(in)))
		_, _ = m.o.TUN.Write(in, offset)
	}
}

// pass takes a packet of a gateway's network: one that came through a gateway for a tunnel of this machine, or, as
// a gateway, one from a joined node to another.
func (m *Mesh) pass(b []byte) bool {
	gate, from, to := b[14], b[15], b[19]
	if [4]byte(b[12:16]) != inner(gate, from) || [4]byte(b[16:20]) != inner(gate, to) {
		return false
	}
	p, message := m.peers[from].Load(), carried(b)
	if p == nil || message == nil || from == to {
		return false
	}
	if gate != m.n {
		// The gateway alone says who sent it, so it counts as the gateway's.
		t, g := m.via[gate].Load(), m.peers[gate].Load()
		if to != m.n || t == nil || g == nil {
			return false
		}
		if q := m.pool.get(&g.share, len(b)); q != nil {
			copy(q.b[:], b)
			t.queueUp(t.in, q)
		} else {
			m.busy.Add(1)
		}
		return true
	}
	there := m.peers[to].Load()
	if !m.forwards.Load() || there == nil {
		return false
	}
	if w := there.at(0); w == nil || !w.takes() {
		m.busy.Add(1)
		return true
	}
	q := m.pool.get(&p.share, len(b))
	if q != nil {
		copy(q.b[:], b)
		m.forwarded.Add(1)
	}
	m.outside.put(q, first(message))
	return true
}

// watch probes the paths.
func (m *Mesh) watch() {
	ticks := time.NewTicker(tick)
	defer ticks.Stop()
	for count := 0; ; count++ {
		select {
		case <-m.ctx.Done():
			return
		case now := <-ticks.C:
			m.mu.Lock()
			m.life.watched.Store(now.UnixNano())
			if count%retryExit == 0 {
				m.keepExit()
			}
			for i := range m.peers {
				if p := m.peers[i].Load(); p != nil {
					m.step(p, count, now)
				}
			}
			if count%int(10*time.Second/tick) == 0 {
				m.sweepPassing(now)
			}
			if count%int(tellUploads/tick) == 0 {
				m.sayUploads()
			}
			if count%int(better/tick) == 0 {
				m.tryDirect()
			}
			m.mu.Unlock()
			if count%2 == 0 {
				m.questions.due(now)
			}
		}
	}
}

// ErrOther says that the list is for another address than the one this Mesh has: it has to be started anew.
var ErrOther = errors.New("this node has another address or network now")

// Apply makes the nodes those of the list. Only what changed is touched: every other tunnel goes on.
func (m *Mesh) Apply(l *control.List) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l.Self.Addr.As4() != m.addr || l.Network != m.network || l.Self.Key != m.key {
		return ErrOther
	}
	m.firewall.Allow(l.Self.Ports)
	m.gateway = l.Self.Gateway
	m.forwards.Store(m.gateway)

	m.dropDevices(l)
	want := map[byte]*control.Peer{}
	for i := range l.Peers {
		want[l.Peers[i].N()] = &l.Peers[i]
	}
	// Whoever is gone, or has another key, goes first: nothing of it may count as its successor's.
	for i := range m.peers {
		p := m.peers[i].Load()
		if w := want[byte(i)]; p == nil || w != nil && w.Key == p.key && w.ID == p.id {
			continue
		}
		m.peers[i].Store(nil)
		m.outside.remove(p.key)
		for g := range m.via {
			if t := m.via[g].Load(); t != nil {
				t.remove(p.key)
			}
		}
		m.firewall.Forget(p.addr)
		m.o.Log.Info("node removed", "node", p.String(), "address", p.Addr.String())
	}

	var gateways []byte
	for n, p := range want {
		if p.Gateway {
			gateways = append(gateways, n)
		}
	}
	slices.Sort(gateways)
	gates := map[byte][]byte{} // the gateways of the pair with each node
	used := map[byte]bool{}
	for n := range want {
		for _, g := range gateways {
			if g != n && len(gates[n]) < maxGateways {
				gates[n] = append(gates[n], g)
				used[g] = true
			}
		}
	}
	for g := range m.via {
		t := m.via[g].Load()
		switch {
		case t != nil && !used[byte(g)]:
			m.via[g].Store(nil)
			for i := range m.peers {
				if p := m.peers[i].Load(); p != nil {
					m.setWays(p, slices.DeleteFunc(slices.Clone(*p.ways.Load()), func(w *way) bool { return w.t == t }))
				}
			}
			t.close()
		case t == nil && used[byte(g)]:
			t, err := m.newTunnel(byte(g), nil, 0)
			if err != nil {
				return err
			}
			m.via[g].Store(t)
		}
	}
	for n, w := range want {
		m.connect(w, gates[n], sharedBy(l, w))
	}
	m.setShares(l)
	m.sweepPassing(time.Now()) // each packet looks itself, and this keeps what ended from coming back with a later list
	m.addDevices(l)
	m.questions.want(l)
	m.changed()
	return nil
}

// connect sets up the paths to a node, and keeps those that are as before.
func (m *Mesh) connect(c *control.Peer, gates []byte, shares string) {
	n, now := c.N(), time.Now()
	p := m.peers[n].Load()
	added := p == nil
	if added {
		p = &peer{Peer: *c, id: c.ID, key: c.Key, addr: c.Addr.As4(), share: share{most: int32(m.o.Memory.waiting / 8), of: &m.others}, since: now, way: "none"}
		p.relay = share{most: int32(m.o.Memory.waiting / 16), of: &p.share}
		p.ways.Store(&[]*way{})
		p.traffic.Store(now.UnixNano()) // probe fast at first
	}
	var ways []*way
	if m.gateway || c.Gateway || c.Direct != nil {
		w := &way{t: m.outside}
		w.dial(m, c)
		w.second = c.Direct == nil && c.Gateway && m.gateway && m.n > n
		ways = append(ways, m.join(p, w, m.outsideAddrs(c)+shares))
	} else {
		m.outside.remove(c.Key)
	}
	for _, g := range gates {
		w := &way{t: m.via[g].Load(), calls: true, second: m.n > n, places: []place{{at: netip.AddrPortFrom(innerAddr(g, n), innerPort)}}}
		ways = append(ways, m.join(p, w, c.Addr.String()+"/32"+shares))
	}
	for g := range m.via {
		if t := m.via[g].Load(); t != nil && !slices.Contains(gates, byte(g)) {
			t.remove(c.Key)
		}
	}
	m.setWays(p, ways)
	if added {
		m.peers[n].Store(p)
		m.o.Log.Info("node added", "node", c.String(), "address", c.Addr.String(), "gateway", c.Gateway, "direct", c.Direct != nil)
		return
	}
	// The rest may have changed. Whoever reads it holds m.mu.
	p.Peer = *c
}

// dial says where the outside path to a node can be called, and whether this side does it. A node calls every
// gateway, also one that calls it over a direct connection: it needs the gateway for its other paths.
func (w *way) dial(m *Mesh, c *control.Peer) {
	if c.Direct != nil && c.Direct.Caller == m.id {
		w.direct = c.Direct.At
		w.places = append(w.places, place{at: c.Direct.At})
	}
	for _, e := range c.Endpoints {
		if e.AddrPort != w.direct {
			w.places = append(w.places, place{at: e.AddrPort})
		}
	}
	for _, e := range c.Endpoints {
		if e.Host != "" && !slices.ContainsFunc(w.places, func(q place) bool { return q.host == e.Host }) {
			w.places = append(w.places, place{e.AddrPort, e.Host})
		}
	}
	w.calls = len(w.places) > 0
}

// outsideAddrs are the addresses that a node may send from in the outside tunnel.
func (m *Mesh) outsideAddrs(c *control.Peer) string {
	addrs := []string{c.Addr.String() + "/32"}
	if c.Gateway {
		addrs = append(addrs, innerAddr(c.N(), 0).String()+"/24") // what it passes on; encrypted by the sender
	}
	if m.gateway {
		addrs = append(addrs, innerAddr(m.n, c.N()).String()+"/32")
	}
	return strings.Join(addrs, " ")
}

// join sets a node in a tunnel, or changes there what is new. A session goes on, whatever changes.
func (m *Mesh) join(p *peer, w *way, addrs string) *way {
	config := "replace_allowed_ips=true\n"
	for a := range strings.FieldsSeq(addrs) {
		config += "allowed_ip=" + a + "\n"
	}
	if w.calls && w.t.gate == 0 { // the probes inside keep the other tunnels up
		config += "persistent_keepalive_interval=25\n"
	} else {
		config += "persistent_keepalive_interval=0\n"
	}
	old, had := w.t.peers[p.key]
	now := fmt.Sprint(config, w.places, w.direct, w.calls)
	before := p.at(w.t.gate)
	if had && before != nil {
		if old == now {
			return before
		}
		// An address that works is kept while it is one of the peer's. The defined one is tried on its own.
		at, known := w.t.endpoints()[p.key]
		keep := known && before.missed < misses && slices.ContainsFunc(w.places, func(q place) bool { return q.at == at })
		if len(w.places) > 0 && !keep {
			config = "endpoint=" + w.places[0].at.String() + "\n" + config
		}
		before.calls, before.second, before.direct, before.places, before.place = w.calls, w.second, w.direct, w.places, 0
		w = before
	} else {
		if len(w.places) > 0 {
			config = "endpoint=" + w.places[0].at.String() + "\n" + config
		}
		if w.second {
			w.from = time.Now().Add(patient)
		}
	}
	w.t.peers[p.key] = now
	w.t.set(p.key, config)
	return w
}

// setWays replaces the ways of a node, and moves its packets off one that is gone.
func (m *Mesh) setWays(p *peer, ways []*way) {
	p.ways.Store(&ways)
	if now := p.now.Load(); now != nil && !slices.Contains(ways, now) {
		p.now.Store(nil)
		m.choose(p, time.Now())
	}
}

// Paths is the way to each node, for a report.
func (m *Mesh) Paths() []control.Path {
	m.mu.Lock()
	defer m.mu.Unlock()
	seen := m.outside.endpoints()
	out := []control.Path{}
	for i := range m.peers {
		p := m.peers[i].Load()
		if p == nil {
			continue
		}
		r := control.Path{Peer: p.ID, Way: control.WayNone, Since: p.since.UTC().Truncate(time.Second)}
		w, outside := p.now.Load(), p.at(0)
		at := seen[p.key]
		if p.way != "none" && w != nil {
			switch {
			case w.t.gate != 0:
				if g := m.peers[w.t.gate].Load(); g != nil {
					r.Way, r.Gateway = control.WayGateway, g.ID
				}
			case p.Direct != nil && (!outside.direct.IsValid() && !slices.ContainsFunc(p.Endpoints, func(e control.Endpoint) bool { return e.AddrPort == at }) || at == outside.direct):
				r.Way = control.WayDirect
			case p.Gateway:
				r.Way, r.Gateway = control.WayGateway, p.ID
			default:
				r.Way, r.Gateway = control.WayGateway, m.id
			}
		}
		if p.Direct != nil && r.Way != control.WayDirect {
			r.Problem = "no answer from " + p.Direct.At.String()
			if outside.small >= onlySmall {
				r.Problem = "only small packets get through to " + p.Direct.At.String()
			} else if p.Direct.Caller != m.id {
				r.Problem = "no call from " + p.String()
			}
		}
		if m.gateway && p.Direct == nil && outside != nil && outside.missed < misses && at.IsValid() {
			r.SeenAt = at.Addr().String()
		}
		out = append(out, r)
	}
	return out
}

// Results are those of the tests that the list asks for.
func (m *Mesh) Results() []control.TestResult { return m.questions.all() }
