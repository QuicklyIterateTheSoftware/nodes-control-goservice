// Package agent is the program on each node: it joins the machine to the network, keeps its tunnels as the peer list
// says, and reports how that goes. The tunnels never depend on the control service: they start from the saved list,
// and stay whatever the service answers.
package agent

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math/big"
	random "math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"runtime/debug"
	"sync"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/tun"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/machine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/mesh"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	// DefaultPort is the UDP port that a node takes when it is free. A gateway has the recorded one.
	DefaultPort = 27812

	firstPause   = 5 * time.Second
	longestPause = time.Minute
	together     = 5 * time.Second // changes within it are one report
	repeated     = 10 * time.Minute
	look         = 30 * time.Second // how often the machine's addresses are read
	// publicPause is between two questions at the public address, where no call waits for a change.
	publicPause = 45 * time.Second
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
	// PublicPause and PrivateAgain are how often an agent at the public address asks, and tries the private one.
	PublicPause, PrivateAgain time.Duration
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
	// URL is the address of the control service in use.
	URL         string            `json:"url,omitempty"`
	LastContact time.Time         `json:"lastContact"`
	Paths       []control.Path    `json:"paths"`
	Names       map[string]string `json:"names"`
	Counts      mesh.Counts       `json:"counts"`
	WrittenAt   time.Time         `json:"writtenAt"`
}

// StatusFile is its file.
func StatusFile(dir string) string { return filepath.Join(dir, "status.json") }

type agent struct {
	o      Options
	client *control.Client
	list   *control.List
	mesh   *mesh.Mesh
	poke   chan struct{} // report soon

	mu     sync.Mutex // the state and the status, with their files
	state  *State
	status Status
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
	if o.PublicPause == 0 {
		o.PublicPause = publicPause
	}
	state, err := Load(o.StateDir)
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNotJoined
	}
	if err != nil {
		return err
	}
	a := &agent{o: o, state: state, poke: make(chan struct{}, 1)}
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

	if o.HTTP == nil {
		o.HTTP = HTTPClient(state.known(), func(host string, now []netip.Addr) {
			a.save(func(s *State) { *s.addressesOf(host) = now })
		})
	}
	a.client = &control.Client{
		Base: state.URL, PrivateAgain: o.PrivateAgain, Audience: state.audience(), HTTP: o.HTTP, Now: o.Now, ID: a.list.Self.ID, Key: ed25519.NewKeyFromSeed(state.Signing),
		Learned: func(key ed25519.PublicKey) {
			a.save(func(s *State) { s.ServiceKey = key })
			o.Log.Info("the control service's key is another one than was known here", "key", base64.RawURLEncoding.EncodeToString(key))
		},
	}
	a.client.Trust(state.ServiceKey)
	o.Log.Info("start", "version", o.Version, "node", a.list.Self.String(), "address", a.list.Self.Addr.String(), "peers", len(a.list.Peers), "memoryMiB", limit>>20)

	lists := make(chan *control.List)
	var wg sync.WaitGroup
	ctx, stop := context.WithCancel(ctx)
	defer wg.Wait()
	defer stop()
	for first := true; ; first = false {
		if err := a.connect(memory); err != nil {
			return err
		}
		if first {
			wg.Go(func() { a.follow(ctx, lists) })
			wg.Go(func() { a.report(ctx) })
		}
		err := a.serve(ctx, lists)
		a.mu.Lock()
		m := a.mesh
		a.mesh = nil
		a.mu.Unlock()
		m.Close()
		if !errors.Is(err, mesh.ErrOther) {
			return err
		}
	}
}

// connect starts the tunnels as the list says.
func (a *agent) connect(memory mesh.Memory) error {
	l := a.list
	a.mu.Lock()
	port, results := a.state.Port, a.state.Results
	a.mu.Unlock()
	dev, err := a.o.Tunnel(l.Self.Addr, l.Network, min(l.MTU, mesh.MaxMTU))
	if err != nil {
		return err
	}
	o := mesh.Options{
		PrivateKey: a.state.WireGuard, Port: a.port(l), Memory: memory, TUN: dev, Log: a.o.Log, Results: results, Bind: a.o.Bind(),
		Now: func() time.Time { return a.o.Now().Add(a.client.Skew()) },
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
	port := a.port(a.list)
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
			a.writeStatus()
		case <-ticks.C:
			a.writeStatus()
		case l := <-lists:
			before := a.list
			a.list = l
			if l.Self.MemoryMb != before.Self.MemoryMb {
				a.o.Log.Info("the memory limit is another", "from", before.Self.MemoryMb, "to", l.Self.MemoryMb)
				return ErrRestart
			}
			if a.port(l) != port || l.MTU != before.MTU {
				return mesh.ErrOther
			}
			if err := a.mesh.Apply(l); err != nil {
				return err
			}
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
	a.mu.Lock()
	defer a.mu.Unlock()
	s := &a.status
	s.Version, s.WrittenAt = a.o.Version, a.o.Now().UTC()
	if a.mesh != nil {
		s.Paths, s.Counts = a.mesh.Paths(), a.mesh.Counts()
	}
	if l, err := a.state.list(); err == nil {
		s.Node, s.Address, s.Gateway, s.Names = l.Self.String(), l.Self.Addr.String(), l.Self.Gateway, map[string]string{l.Self.ID: l.Self.String()}
		for _, p := range l.Peers {
			s.Names[p.ID] = p.String()
		}
	}
	raw, err := json.Marshal(s)
	if err == nil && a.o.RuntimeDir != "" {
		err = statefile.Write(StatusFile(a.o.RuntimeDir), raw)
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
// new.
func (a *agent) called(err error, pause *time.Duration) time.Duration {
	refused := control.Is(err, http.StatusUnauthorized, control.AgentRefused)
	a.mu.Lock()
	before := a.status.Service
	a.status.URL = a.client.Way()
	a.status.Refused = refused
	switch {
	case err == nil:
		a.status.Service, a.status.LastContact = "ok", a.o.Now().UTC()
	case refused:
		a.status.Service = "refused: this machine is not in the network any more, or another one has joined in its place. Join again with a new token. The tunnels stay until then."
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
	a.writeStatus()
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
	for ctx.Err() == nil {
		asked := time.Now()
		raw, next, err := a.client.Peers(ctx, etag, control.MaxWait)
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
		if d := a.called(err, &pause); d > 0 {
			if !wait(ctx, d) {
				return
			}
			continue
		}
		if l == nil { // unchanged. A service that does not wait is not asked all the time.
			if control.Public(a.client.Way()) {
				if !wait(ctx, a.o.PublicPause+random.N(a.o.PublicPause/4)) {
					return
				}
				continue
			}
			if time.Since(asked) < control.MaxWait-firstPause && !wait(ctx, firstPause) {
				return
			}
			continue
		}
		etag = next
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
	return control.Report{
		AgentVersion: a.o.Version, Port: a.mesh.Port(), WSL2NAT: a.o.WSL2NAT(), Addresses: a.o.Addresses(network),
		Paths: a.mesh.Paths(), Tests: a.mesh.Results(),
	}, true
}
