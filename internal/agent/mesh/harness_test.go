package mesh

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/tun"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// world is a network of nodes, and the control service in a few lines: it knows what all lists are made from.
type world struct {
	heard   func(line string) // gets the log of each mesh; nil for nobody
	t       testing.TB
	net     *agenttest.Internet
	limit   int64
	memory  *Memory // instead of the limit
	nodes   []*node
	directs []direct
	lists   int64
}

type direct struct {
	caller, callee *node
	at             string // with the port
}

type node struct {
	control.Node
	private []byte
	ports   []control.Port
	machine *agenttest.Machine // nil: a UDP socket on the loopback address
	port    int
	host    *agenttest.Host
	mesh    *Mesh
	removed bool
	test    []control.Test // of others, by hand
	shares  []control.Share
	uses    []netip.Prefix
	relay   string // the path of its socket
	devices []control.Device
	clients []Client
	tun     tun.Device // instead of the host's
}

func newWorld(t testing.TB, delay time.Duration) *world {
	return &world{t: t, net: agenttest.New(delay), limit: 128 << 20}
}

func (w *world) add(n byte, name, lan, wan string, gateway bool) *node {
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		w.t.Fatal(err)
	}
	a := &node{private: key.Bytes(), port: 27812}
	a.Node = control.Node{
		ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", n), Name: name, Addr: netip.AddrFrom4([4]byte{100, 97, 0, n}),
		Key: base64.StdEncoding.EncodeToString(key.PublicKey().Bytes()),
	}
	nat := false
	if wan == "nat" {
		nat, wan = true, fmt.Sprintf("198.51.100.%d", n)
	}
	a.machine = w.net.Machine(name, lan, wan, nat)
	if gateway {
		a.Gateway = true
		a.Endpoints = []control.Endpoint{{AddrPort: netip.MustParseAddrPort(wan + ":27812")}}
	}
	a.host = agenttest.NewHost(w.t, a.Addr)
	w.nodes = append(w.nodes, a)
	return a
}

func (w *world) list(a *node) *control.List {
	w.lists++
	l := &control.List{
		Revision: w.lists, Network: netip.MustParsePrefix("100.97.0.0/24"), MTU: MaxMTU,
		Self: control.Self{Node: a.Node, Ports: a.ports, MemoryMb: int(w.limit >> 20)},
	}
	l.Self.Shares, l.Self.Devices = a.shares, a.devices
	for _, u := range a.uses {
		l.Self.Uses = append(l.Self.Uses, control.Use{Subnet: u, ID: u.String(), On: true, Time: time.Minute})
	}
	for _, b := range w.nodes {
		if b == a || b.removed {
			continue
		}
		p := control.Peer{Node: b.Node, Shares: b.shares}
		for _, d := range w.directs {
			if d.caller == a && d.callee == b || d.caller == b && d.callee == a {
				p.Direct = &control.Direct{Caller: d.caller.ID, At: netip.MustParseAddrPort(d.at)}
			}
		}
		l.Peers = append(l.Peers, p)
	}
	return l
}

func (w *world) start(nodes ...*node) {
	w.t.Helper()
	if len(nodes) == 0 {
		nodes = w.nodes
	}
	for _, a := range nodes {
		memory, err := Divide(w.limit)
		if err != nil {
			w.t.Fatal(err)
		}
		if w.memory != nil {
			memory = *w.memory
		}
		var bind conn.Bind
		if a.machine != nil {
			bind = a.machine
		}
		var kernel tun.Device = a.host.TUN.Plug()
		if a.tun != nil {
			kernel = a.tun
		}
		a.mesh, err = Start(Options{
			PrivateKey: a.private, Port: a.port, Memory: memory, TUN: kernel, Bind: bind, Now: time.Now, Relay: a.relay, Clients: a.clients,
			Log: slog.New(slog.NewTextHandler(logTo{w.t, w.heard}, nil)).With("on", a.Name),
		}, w.list(a))
		if err != nil {
			w.t.Fatal(err)
		}
		m := a.mesh
		w.t.Cleanup(m.Close)
	}
}

func (w *world) log() *slog.Logger { return slog.New(slog.NewTextHandler(logTo{w.t, nil}, nil)) }

type logTo struct {
	t     testing.TB
	heard func(line string) // nil for nobody
}

func (l logTo) Write(b []byte) (int, error) {
	if l.heard != nil {
		l.heard(string(b))
	}
	if testing.Verbose() {
		l.t.Log(time.Now().Format("05.000 ") + string(b[slices.Index(b, 'l'):len(b)-1]))
	}
	return len(b), nil
}

// apply gives all nodes their new lists.
func (w *world) apply() {
	w.t.Helper()
	for _, a := range w.nodes {
		if a.mesh != nil && !a.removed {
			if err := a.mesh.Apply(w.list(a)); err != nil {
				w.t.Fatal(err)
			}
		}
	}
}

// way is the path from a to b as a reports it.
func (a *node) way(b *node) string {
	for _, p := range a.mesh.Paths() {
		if p.Peer == b.ID {
			for g := range a.mesh.peers {
				if q := a.mesh.peers[g].Load(); q != nil && q.ID == p.Gateway {
					return p.Way + " " + q.Name
				}
			}
			return p.Way
		}
	}
	return "unknown"
}

func eventually(t testing.TB, what string, within time.Duration, ok func() bool) time.Duration {
	t.Helper()
	start := time.Now()
	for !ok() {
		if time.Since(start) > within {
			t.Fatalf("not within %s: %s", within, what)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return time.Since(start)
}

// both waits until a and b use the way to each other.
func both(t testing.TB, a, b *node, way string, within time.Duration) time.Duration {
	t.Helper()
	took := eventually(t, fmt.Sprintf("%s and %s by %s", a.Name, b.Name, way), within, func() bool { return a.way(b) == way && b.way(a) == way })
	return took
}

// onLoopback adds a node with a real socket.
func (w *world) onLoopback(n byte, name string, gateway bool) *node {
	a := w.add(n, name, "", "", false)
	a.machine, a.port = nil, agenttest.FreePort(w.t)
	if gateway {
		a.Gateway = true
		a.Endpoints = []control.Endpoint{{AddrPort: a.at()}}
	}
	return a
}

func (a *node) at() netip.AddrPort {
	return netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(a.port))
}

// home is two gateways, and two nodes at one place that have a direct connection. a calls b.
func home(t testing.TB, delay time.Duration) (w *world, a, b, g1, g2 *node) {
	w = newWorld(t, delay)
	g1 = w.add(1, "g1", "", "203.0.113.1", true)
	g2 = w.add(2, "g2", "", "203.0.113.2", true)
	a = w.add(3, "a", "192.168.1.3", "nat", false)
	b = w.add(4, "b", "192.168.1.4", "nat", false)
	w.directs = []direct{{a, b, "192.168.1.4:27812"}}
	return
}
