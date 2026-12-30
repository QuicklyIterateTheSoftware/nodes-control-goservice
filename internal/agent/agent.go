// Package agent is the program on each node: it joins the machine to the network, keeps its tunnels as the peer list
// says, and reports how that goes. The tunnels never depend on the control service: they start from the saved list,
// and stay whatever the service answers.
package agent

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/tun"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/machine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/mesh"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/resources"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/uses"
)

const (
	// DefaultPort is the UDP port that a node takes when it is free. A gateway has the recorded one.
	DefaultPort = 27812

	firstPause   = 5 * time.Second
	longestPause = time.Minute
	together     = 5 * time.Second // changes within it are one report
	repeated     = 10 * time.Minute
	look         = 30 * time.Second // how often the machine's addresses are read
)

// Options are what an Agent runs with. The last ones are for tests; nil is the real thing.
type Options struct {
	// StateDir has the keys and the list; RuntimeDir the status for `nodes-agent status`.
	StateDir, RuntimeDir string
	Version              string
	Log                  *slog.Logger

	Now    func() time.Time
	HTTP   *http.Client
	Tunnel func(addr netip.Addr, network netip.Prefix, mtu int) (tun.Device, error)
	Bind   func() conn.Bind
	Limit  func(bytes int64)
	// Addresses and WSL2NAT are what this machine says of itself.
	WSL2NAT   func() bool
	Addresses func(network netip.Prefix) []control.ReportedAddress
	Outside   Outside
	Measure   Measure
	// Routes changes the routes of the machine with the address, and Through dials into its tunnel whatever they say.
	Routes  func(addr netip.Addr) uses.Machine
	Through func(ctx context.Context, network, address string) (net.Conn, error)
	Pace    uses.Pace
	// Proxy listens for the programs of this machine.
	Proxy func() (net.Listener, error)
	// Notify tells systemd to end the agent unless it says the same again soon, or to watch it no more, and says whether systemd was told.
	Notify func(watch bool) bool
	Alive  time.Duration
}

// Measure is how the agent measures its machine. The zero value reads this one: memory and processors every 5 s, the
// file systems every 60 s, and sends what it has every 15 s.
type Measure struct {
	Reader              *resources.Reader
	Often, Seldom, Send time.Duration
}

func (m Measure) withDefaults() Measure {
	if m.Reader == nil {
		m.Reader = &resources.Reader{}
	}
	if m.Often <= 0 {
		m.Often = 5 * time.Second
	}
	if m.Seldom <= 0 {
		m.Seldom = time.Minute
	}
	if m.Send <= 0 {
		m.Send = 15 * time.Second
	}
	return m
}

// ErrRestart says that the agent has to start again, for example with another memory limit.
var ErrRestart = errors.New("the agent starts again")

// Status is what `nodes-agent status` shows. It has no secrets.
type Status struct {
	Version string `json:"version"`
	Node    string `json:"node"`
	Address string `json:"address"`
	Gateway bool   `json:"gateway"`
	// Service is how the last call went: ok, or what is wrong.
	Service string `json:"service"`
	Refused bool   `json:"refused"`
	// Via is the node through which the control service is reached, empty for its own address.
	Via string `json:"via,omitempty"`
	// Passes is "yes" when other nodes reach the control service through this one, or why they do not.
	Passes      string            `json:"passes"`
	LastContact time.Time         `json:"lastContact"`
	Paths       []control.Path    `json:"paths"`
	Names       map[string]string `json:"names"`
	Counts      mesh.Counts       `json:"counts"`
	// Resources are what was last measured of the machine, nil before anything was. Its unmeasurable mount points are
	// Hidden, which another mount covers here, and those whose measuring failed.
	Resources  *control.Resources `json:"resources,omitempty"`
	Hidden     []string           `json:"hidden,omitempty"`
	MeasuredAt time.Time          `json:"measuredAt,omitzero"` // memory and processors; the file systems are up to a minute older
	// Shares are the networks that this node shares, and Uses those that it uses.
	Shares []control.ReportedShare `json:"shares,omitempty"`
	Uses   []control.ReportedUse   `json:"uses,omitempty"`
	// Devices is nil on every node but the entrance.
	Devices   *DevicesStatus `json:"devices,omitempty"`
	Proxy     *ProxyStatus   `json:"proxy,omitempty"` // nil while it is off
	WrittenAt time.Time      `json:"writtenAt"`
}

// StatusFile is its file.
func StatusFile(dir string) string { return filepath.Join(dir, "status.json") }

type agent struct {
	o      Options
	client *control.Client
	list   *control.List
	line   *line
	mesh   *mesh.Mesh
	uses   *uses.Uses
	poke   chan struct{}                               // report soon
	found  chan struct{}                               // another node can be reached, after there was none
	works  atomic.Pointer[func() (works, routed bool)] // for live, which must wait for no lock that is held while a file is written; nil without a mesh
	routes chan struct{}                               // routes to a shared network are about to be made

	statusMu  sync.Mutex // serializes status.json writes without holding mu across file I/O (lock order: statusMu before mu)
	mu        sync.Mutex // the state and the status, with their files, and what was measured
	state     *State
	status    Status
	measured  measured
	clients   []mesh.Client // the devices as they were last written down
	heard     time.Time     // when the control service last said that the list is right
	keptHeard time.Time     // the same, as it was last written down
	shut      int           // the devices that are kept out since it says nothing
	again     chan struct{} // it said something
	proxy     *ProxyStatus  // nil while it is off
	endProxy  func()        // the same; only the goroutine of Run has it
	closed    string        // why nobody can come to control.ForwardPort
}

// Run runs the node until ctx ends, or something needs a new start.
func Run(ctx context.Context, o Options) error {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Tunnel == nil {
		o.Tunnel = machine.Tunnel
	}
	if o.Bind == nil {
		o.Bind = func() conn.Bind { return nil }
	}
	if o.Limit == nil {
		o.Limit = func(bytes int64) { debug.SetMemoryLimit(bytes) }
	}
	if o.WSL2NAT == nil {
		o.WSL2NAT = machine.WSL2NAT
	}
	if o.Addresses == nil {
		o.Addresses = machine.Addresses
	}
	if o.Routes == nil {
		o.Routes = func(addr netip.Addr) uses.Machine { return machine.Routes{Addr: addr} }
	}
	if o.Proxy == nil {
		o.Proxy = func() (net.Listener, error) { return net.Listen("tcp4", ProxyAddress) }
	}
	if o.Through == nil {
		o.Through = machine.DialTunnel
	}
	if o.Notify == nil {
		o.Notify = service.Notify
	}
	if o.Alive <= 0 {
		o.Alive = 10 * time.Second // a third of service.Watchdog
	}
	state, err := Load(o.StateDir)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotJoined
	}
	if err != nil {
		return err
	}
	a := &agent{o: o, state: state, poke: make(chan struct{}, 1), found: make(chan struct{}, 1), routes: make(chan struct{}, 1), again: make(chan struct{}, 1)}
	if a.list, err = state.list(); err != nil {
		return err
	}
	limit := int64(a.list.Self.MemoryMb) << 20
	if own := machine.MemoryLimit(); own > 0 && own < limit {
		limit = own
	}
	memory, err := mesh.Divide(limit)
	if err != nil {
		return err
	}
	o.Limit(memory.Soft)
	if a.clients, a.heard, err = loadDevices(o.StateDir); err != nil {
		o.Log.Warn("the devices are not called, and come back a little later", "error", err)
	}

	a.line = newLine(o.Outside, state.Addresses, func(now []netip.Addr) { a.save(func(s *State) { s.Addresses = now }) })
	a.line.through = a.reached
	if o.HTTP == nil {
		o.HTTP = a.line.client()
	}
	a.client = &control.Client{
		Base: state.URL, Audience: state.audience(), HTTP: o.HTTP, Now: o.Now, ID: a.list.Self.ID, Key: ed25519.NewKeyFromSeed(state.Signing),
	}
	o.Log.Info("start", "version", o.Version, "node", a.list.Self.String(), "address", a.list.Self.Addr.String(), "peers", len(a.list.Peers), "memoryMiB", limit>>20)

	lists := make(chan *control.List)
	var wg sync.WaitGroup
	ctx, stop := context.WithCancel(ctx)
	defer wg.Wait()
	defer stop()
	defer func() { a.proxied(ctx, false) }()
	for first := true; ; first = false {
		if err := a.connect(memory); err != nil {
			return err
		}
		if first {
			wg.Go(func() { a.follow(ctx, lists) })
			wg.Go(func() { a.report(ctx) })
			measure := o.Measure.withDefaults()
			wg.Go(func() { a.measure(ctx, measure) })
			wg.Go(func() { a.sendMeasured(ctx, measure.Send) })
		}
		closeUp := a.pass(ctx)
		a.use()
		if first { // before that nothing works yet
			wg.Go(func() { a.live(ctx) })
		}
		a.proxied(ctx, a.list.Self.Proxy)
		err := a.serve(ctx, lists)
		closeUp()
		a.works.Store(nil)
		a.uses.Close()
		a.keepDevices(true)
		a.mu.Lock()
		m := a.mesh
		a.mesh, a.uses = nil, nil
		a.mu.Unlock()
		m.Close()
		if !errors.Is(err, mesh.ErrOther) {
			return err
		}
	}
}

// connect starts the tunnels as the list says.
func (a *agent) connect(memory mesh.Memory) error {
	l, _ := a.lets()
	a.mu.Lock()
	port, results := a.state.Port, a.state.Results
	a.mu.Unlock()
	dev, err := a.o.Tunnel(l.Self.Addr, l.Network, min(l.MTU, mesh.MaxMTU))
	if err != nil {
		return err
	}
	o := mesh.Options{
		PrivateKey: a.state.WireGuard, Port: a.port(l), Memory: memory, TUN: dev, Log: a.o.Log, Results: results, Bind: a.o.Bind(),
		Now: func() time.Time { return a.o.Now().Add(a.client.Skew()) }, Relay: RelaySocket(a.o.StateDir), Clients: a.clients,
	}
	m, err := mesh.Start(o, l)
	if err != nil {
		return err
	}
	if !l.Self.Gateway && port != m.Port() {
		a.save(func(s *State) { s.Port = m.Port() })
	}
	a.mu.Lock()
	a.mesh = m
	a.mu.Unlock()
	a.soon()
	return nil
}

// pass keeps control.ForwardPort open to the other nodes until the returned function is called. While something else on
// this machine has the port, it is closed to them, and tried again.
func (a *agent) pass(ctx context.Context) (closeUp func()) {
	m, at := a.mesh, netip.AddrPortFrom(a.list.Self.Addr, control.ForwardPort)
	f := &forward{idle: forwardIdle, member: a.member, straight: func(ctx context.Context) (net.Conn, error) {
		c, _, err := a.line.straight(ctx, address(a.client.Base), notForOthers)
		return c, err
	}}
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	running.Go(func() {
		for {
			ln, err := a.line.Listen(at)
			why := ""
			if err != nil {
				why = err.Error()
			}
			a.mu.Lock()
			news := a.closed != why
			a.closed = why
			a.mu.Unlock()
			if err == nil {
				m.Pass(true)
				f.serve(ctx, ln)
				m.Pass(false)
			} else if news {
				a.o.Log.Warn("other nodes cannot reach the control service through this one", "error", err)
			}
			if !wait(ctx, look) {
				return
			}
		}
	})
	return func() { cancel(); running.Wait() }
}

// address is the host and port of base.
func address(base string) string {
	u, _ := url.Parse(base) // of a state that was read
	return net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), "443"))
}

// member reports whether addr is another node's.
func (a *agent) member(addr netip.Addr) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	l, err := a.state.list()
	return err == nil && slices.ContainsFunc(l.Peers, func(p control.Peer) bool { return p.Addr == addr })
}

// reached are the nodes that this one has a path to, gateways first.
func (a *agent) reached() (nodes []netip.Addr) {
	a.mu.Lock()
	defer a.mu.Unlock()
	l, err := a.state.list()
	if err != nil || a.mesh == nil {
		return nil
	}
	up := map[string]bool{}
	for _, p := range a.mesh.Paths() {
		up[p.Peer] = p.Way != "none"
	}
	for _, gateway := range []bool{true, false} {
		for _, p := range l.Peers {
			if p.Gateway == gateway && up[p.ID] {
				nodes = append(nodes, p.Addr)
			}
		}
	}
	return nodes
}

// port is the recorded one of a gateway. Another node keeps its first one.
func (a *agent) port(l *control.List) int {
	if l.Self.Gateway && len(l.Self.Endpoints) > 0 {
		return int(l.Self.Endpoints[0].Port())
	}
	a.mu.Lock()
	kept := a.state.Port
	a.mu.Unlock()
	if kept != 0 {
		return kept
	}
	if a.o.Bind() != nil {
		return DefaultPort
	}
	for port := DefaultPort; ; {
		c, err := net.ListenUDP("udp", &net.UDPAddr{Port: port})
		if err == nil {
			_ = c.Close()
			return port
		}
		n, err := rand.Int(rand.Reader, big.NewInt(16000))
		if err != nil {
			return 0
		}
		port = 49152 + int(n.Int64())
	}
}

// serve applies lists until something ends.
func (a *agent) serve(ctx context.Context, lists <-chan *control.List) error {
	port, some := a.port(a.list), false
	ticks := time.NewTicker(look)
	defer ticks.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-a.mesh.Done():
			return errors.New("the tunnel device is gone")
		case <-a.mesh.Changes():
			a.save(func(s *State) { s.Results = a.mesh.Results() })
			a.soon()
			before := some
			if some = len(a.reached()) > 0; some && !before {
				select {
				case a.found <- struct{}{}:
				default:
				}
			}
			a.writeStatus()
		case <-ticks.C:
			if err := a.lookAtDevices(); err != nil {
				return err
			}
			a.keepDevices(false)
			a.writeStatus()
		case <-a.again:
			if err := a.lookAtDevices(); err != nil {
				return err
			}
			a.writeStatus()
		case l := <-lists:
			before := a.list
			a.list = l
			a.hears()
			if l.Self.MemoryMb != before.Self.MemoryMb {
				a.o.Log.Info("the memory limit is another", "from", before.Self.MemoryMb, "to", l.Self.MemoryMb)
				return ErrRestart
			}
			if a.port(l) != port || l.MTU != before.MTU {
				return mesh.ErrOther
			}
			l, _ = a.lets()
			if err := a.mesh.Apply(l); err != nil {
				return err
			}
			a.uses.Apply(l)
			a.proxied(ctx, l.Self.Proxy)
			a.keepDevices(false)
			a.o.Log.Info("new list", "revision", l.Revision, "peers", len(l.Peers), "gateway", l.Self.Gateway)
			a.writeStatus()
		}
	}
}

// save changes the state and writes it when it is another. A full disk is no reason to stop the tunnels.
func (a *agent) save(change func(*State)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	before, _ := json.Marshal(a.state)
	change(a.state)
	if after, _ := json.Marshal(a.state); string(after) == string(before) {
		return
	}
	if err := a.state.Save(a.o.StateDir); err != nil {
		a.o.Log.Error("the state cannot be saved; after a restart the last one counts", "error", err)
	}
}

func (a *agent) writeStatus() {
	a.statusMu.Lock()
	defer a.statusMu.Unlock()

	a.mu.Lock()
	s, via := &a.status, a.line.by()
	s.Via = ""
	s.Version, s.WrittenAt = a.o.Version, a.o.Now().UTC()
	s.Resources, s.Hidden, s.MeasuredAt = nil, nil, time.Time{}
	if r, ok := a.measured.resources(); ok {
		s.Resources, s.MeasuredAt = &r, a.measured.at
		if a.measured.storage != nil {
			s.Hidden = a.measured.storage.Hidden
		}
	}
	if a.mesh != nil {
		s.Paths, s.Counts, s.Devices = a.mesh.Paths(), a.mesh.Counts(), a.devicesStatus()
	}
	s.Shares, s.Uses, s.Proxy = a.shares(), a.used(), a.proxy
	if l, err := a.state.list(); err == nil {
		s.Node, s.Address, s.Gateway, s.Names = l.Self.String(), l.Self.Addr.String(), l.Self.Gateway, map[string]string{l.Self.ID: l.Self.String()}
		for _, p := range l.Peers {
			s.Names[p.ID] = p.String()
			if p.Addr == via {
				s.Via = p.String()
			}
		}
	}
	switch {
	case a.closed != "":
		s.Passes = "no: " + a.closed
	case s.Service != "ok":
		s.Passes = "no: this node does not reach the control service"
	case via.IsValid():
		s.Passes = "no: this node reaches the control service only through another one"
	default:
		s.Passes = "yes"
	}
	raw, err := json.Marshal(s)
	a.mu.Unlock()

	if err == nil && a.o.RuntimeDir != "" {
		err = statefile.WriteRuntime(StatusFile(a.o.RuntimeDir), raw)
	}
	if err != nil {
		a.o.Log.Warn("the status cannot be written", "error", err)
	}
}

func (a *agent) soon() {
	select {
	case a.poke <- struct{}{}:
	default:
	}
}

// called notes how a question for the list went, and says how long to wait before the next one. It logs only what is
// new. When incoming is true, a new list is about to be applied by serve (which writes status), so writeStatus is
// skipped unless Service or Refused changed.
func (a *agent) called(err error, pause *time.Duration, incoming bool) time.Duration {
	refused := control.Is(err, http.StatusUnauthorized, control.AgentRefused)
	alone := len(a.reached()) == 0
	a.mu.Lock()
	before, beforeRefused := a.status.Service, a.status.Refused
	a.status.Refused = refused
	switch {
	case err == nil:
		a.status.Service, a.status.LastContact = "ok", a.o.Now().UTC()
	case refused:
		a.status.Service = "refused: this machine is not in the network any more, or another one has joined in its place. Join again with a new token. The tunnels stay until then."
	case alone && len(a.status.Names) > 1 && !errors.As(err, new(*control.Refusal)):
		a.status.Service = "no answer, and no other node is reached. If this stays so, the network has changed while this machine was away: join again with a new token. The tunnels stay until then. (" + err.Error() + ")"
	default:
		a.status.Service = "no answer: " + err.Error()
	}
	now := a.status.Service
	a.mu.Unlock()
	if now != before {
		switch {
		case refused:
			a.o.Log.Error("THE CONTROL SERVICE REFUSES THIS NODE: join again with a new token (nodes-agent join). The tunnels stay as they are, and changes of the network do not arrive here", "error", err)
		case err != nil:
			a.o.Log.Warn("the control service does not answer; the tunnels go on with the last list", "error", err)
		case before != "":
			a.o.Log.Info("the control service answers again")
		}
	}
	if !incoming || now != before || refused != beforeRefused {
		a.writeStatus()
	}
	return pauseAfter(err, pause)
}

// pauseAfter doubles the pause with each failure.
func pauseAfter(err error, pause *time.Duration) time.Duration {
	if err == nil {
		*pause = 0
		return 0
	}
	if control.Is(err, http.StatusUnauthorized, control.AgentRefused) {
		*pause = 0
		return longestPause
	}
	*pause = min(max(*pause*2, firstPause), longestPause)
	var r *control.Refusal
	if errors.As(err, &r) && r.RetryAfter > 0 {
		return r.RetryAfter
	}
	return *pause
}

func wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// follow asks for the list for ever, and hands on each new one after it is saved.
func (a *agent) follow(ctx context.Context, lists chan<- *control.List) {
	a.mu.Lock()
	etag := a.state.ETag
	a.mu.Unlock()
	key, _, _ := a.state.publicKeys()
	pause := time.Duration(0)
	patience := time.Duration(0) // the first question of a run, and the first after a failure, does not wait: the status says at once that the service answers
	for ctx.Err() == nil {
		asked := time.Now()
		raw, next, err := a.client.Peers(ctx, etag, patience)
		if ctx.Err() != nil {
			return
		}
		var l *control.List
		if err == nil && raw != nil {
			l, err = control.ParseList(raw, key)
			if err == nil && l.Self.ID != a.client.ID {
				err = errors.New("the list is for another node")
			}
		}
		if patience = control.MaxWait; err != nil {
			patience = 0
		}
		if d := a.called(err, &pause, err == nil && l != nil); d > 0 {
			var refusal *control.Refusal
			found := a.found
			if errors.As(err, &refusal) {
				found = nil // the service was reached
			}
			select {
			case <-found: // perhaps through that node
				pause = 0
			case <-time.After(d):
			case <-ctx.Done():
			}
			continue
		}
		if l == nil { // unchanged. A service that does not wait is not asked all the time.
			a.hears() // not for a new list: the old one has no say any more
			if time.Since(asked) < control.MaxWait-firstPause && !wait(ctx, firstPause) {
				return
			}
			continue
		}
		etag = next
		// Saved before it is applied: a list can end the program, which begins again with the saved one.
		a.save(func(s *State) { s.List, s.ETag = raw, next })
		select {
		case lists <- l:
		case <-ctx.Done():
			return
		}
	}
}

// report says how things are: after the start, after each change, and now and then.
func (a *agent) report(ctx context.Context) {
	var bad string // the one that was refused as wrong
	pause := time.Duration(0)
	last, addresses := time.Time{}, ""
	ticks := time.NewTicker(look)
	defer ticks.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.poke:
			if !wait(ctx, together) {
				return
			}
			select { // what came meanwhile is in this one
			case <-a.poke:
			default:
			}
		case <-ticks.C:
			if fmt.Sprint(a.o.Addresses(a.network())) == addresses && time.Since(last) < repeated {
				continue
			}
		}
		for ctx.Err() == nil {
			r, ok := a.current()
			if !ok {
				break
			}
			addresses = fmt.Sprint(r.Addresses)
			content, _ := json.Marshal(r)
			if string(content) == bad {
				break
			}
			err := a.client.Report(ctx, r)
			var refusal *control.Refusal
			if errors.As(err, &refusal) && refusal.Status == http.StatusBadRequest {
				a.o.Log.Error("the control service does not take the report", "error", err)
				bad, last = string(content), time.Now()
				break
			}
			if ctx.Err() != nil {
				return
			}
			if err != nil && pause == 0 {
				a.o.Log.Warn("the report did not arrive; the newest one is sent later", "error", err)
			}
			if d := pauseAfter(err, &pause); d > 0 {
				if !wait(ctx, d) {
					return
				}
				continue // with what is true by then
			}
			bad, last = "", time.Now()
			break
		}
	}
}

func (a *agent) network() netip.Prefix {
	a.mu.Lock()
	defer a.mu.Unlock()
	if l, err := a.state.list(); err == nil {
		return l.Network
	}
	return netip.Prefix{}
}

func (a *agent) current() (control.Report, bool) {
	network := a.network()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.mesh == nil {
		return control.Report{}, false
	}
	var proxy *control.ReportedProxy
	if a.proxy != nil {
		proxy = &control.ReportedProxy{}
		if why := a.proxy.Problem; why != "" {
			proxy.Problem = &why
		}
	}
	return control.Report{
		AgentVersion: a.o.Version, Port: a.mesh.Port(), WSL2NAT: a.o.WSL2NAT(), Addresses: a.o.Addresses(network),
		Paths: a.mesh.Paths(), Tests: a.mesh.Results(), Shares: a.shares(), Uses: a.used(), Devices: a.seenDevices(), Proxy: proxy,
	}, true
}
