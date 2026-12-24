// Package agenttest is a network in memory for tests of the agent: machines with addresses, places with a LAN, NAT,
// delay and faults, and the programs on a machine. Nothing of it touches the network of the machine that tests.
package agenttest

import (
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/conn"
)

// Internet connects the machines.
type Internet struct {
	// Delay is that of each packet, one way.
	Delay time.Duration

	mu      sync.Mutex
	at      map[netip.AddrPort]*mapping
	cut     map[[2]string]bool
	limit   map[[2]string]int
	mapped  uint16
	watch   func(from, to string, b []byte)
	nothing atomic.Int64
}

// mapping is an address that packets can be sent to: a socket's own, or one that a NAT opened for it.
type mapping struct {
	to     *Machine
	remote netip.AddrPort // of a NAT: the only one that may answer
	until  time.Time
}

// New returns an empty network.
func New(delay time.Duration) *Internet {
	return &Internet{Delay: delay, at: map[netip.AddrPort]*mapping{}, cut: map[[2]string]bool{}, limit: map[[2]string]int{}, mapped: 40000}
}

// Machine is a machine with one UDP socket.
type Machine struct {
	Name string
	net  *Internet
	lan  netip.Addr // in a /24, which is a place
	wan  netip.Addr
	nat  bool // wan belongs to a router that lets in answers only

	mu     sync.Mutex
	port   uint16
	in     chan datagram
	closed chan struct{}
}

type datagram struct {
	b    []byte
	from netip.AddrPort
	when time.Time
}

// Machine adds one. lan or wan may be empty; with nat, wan is the address of a router.
func (n *Internet) Machine(name, lan, wan string, nat bool) *Machine {
	m := &Machine{Name: name, net: n, nat: nat}
	if lan != "" {
		m.lan = netip.MustParseAddr(lan)
	}
	if wan != "" {
		m.wan = netip.MustParseAddr(wan)
	}
	return m
}

// Cut loses what from sends to to at an address of the LAN ("lan"), or at a public one ("wan"), until it is mended.
func (n *Internet) Cut(from, to, where string, cut bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.cut[[2]string{from + ">" + to, where}] = cut
}

// Limit makes a machine's line at "lan" or "wan" lose, without a word, IPv4 packets of more bytes, in both directions.
func (n *Internet) Limit(name, where string, bytes int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.limit[[2]string{name, where}] = bytes
}

// Watch shows all datagrams.
func (n *Internet) Watch(f func(from, to string, b []byte)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.watch = f
}

// Unreachable is how many datagrams went to an address that is nobody's.
func (n *Internet) Unreachable() int64 { return n.nothing.Load() }

// LoseMappings makes the routers forget everything.
func (n *Internet) LoseMappings() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for at, m := range n.at {
		if m.remote.IsValid() {
			delete(n.at, at)
		}
	}
}

func (m *Machine) send(b []byte, to netip.AddrPort) {
	n := m.net
	n.mu.Lock()
	defer n.mu.Unlock()
	m.mu.Lock()
	port := m.port
	m.mu.Unlock()
	where, from := "wan", netip.AddrPortFrom(m.wan, port)
	if to.Addr().IsPrivate() {
		where, from = "lan", netip.AddrPortFrom(m.lan, port)
		if !m.lan.IsValid() || !netip.PrefixFrom(m.lan, 24).Masked().Contains(to.Addr()) {
			n.nothing.Add(1)
			return
		}
	} else if !m.wan.IsValid() {
		n.nothing.Add(1)
		return
	} else if m.nat {
		found := false
		for at, have := range n.at {
			if have.to == m && have.remote == to && time.Now().Before(have.until) {
				from, found = at, true
				have.until = time.Now().Add(30 * time.Second)
			}
		}
		if !found {
			n.mapped++
			from = netip.AddrPortFrom(m.wan, n.mapped)
			n.at[from] = &mapping{m, to, time.Now().Add(30 * time.Second)}
		}
	}
	there := n.at[to]
	if there == nil || there.remote.IsValid() && (there.remote != from || time.Now().After(there.until)) {
		n.nothing.Add(1)
		return
	}
	if n.cut[[2]string{m.Name + ">" + there.to.Name, where}] {
		return
	}
	for _, name := range []string{m.Name, there.to.Name} {
		if most := n.limit[[2]string{name, where}]; most > 0 && len(b)+28 > most {
			return
		}
	}
	if n.watch != nil {
		n.watch(m.Name, there.to.Name, b)
	}
	select {
	case there.to.in <- datagram{append([]byte(nil), b...), from, time.Now().Add(n.Delay)}:
	default:
	}
}

type endpoint struct{ netip.AddrPort }

func (endpoint) ClearSrc()             {}
func (endpoint) SrcToString() string   { return "" }
func (endpoint) SrcIP() netip.Addr     { return netip.Addr{} }
func (e endpoint) DstToString() string { return e.String() }
func (e endpoint) DstToBytes() []byte  { b, _ := e.MarshalBinary(); return b }
func (e endpoint) DstIP() netip.Addr   { return e.Addr() }

var _ conn.Bind = (*Machine)(nil)

// Open is of conn.Bind.
func (m *Machine) Open(port uint16) ([]conn.ReceiveFunc, uint16, error) {
	if port == 0 {
		port = 27812
	}
	m.net.mu.Lock()
	defer m.net.mu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed != nil {
		return nil, 0, conn.ErrBindAlreadyOpen
	}
	m.port, m.in, m.closed = port, make(chan datagram, 8192), make(chan struct{})
	for _, a := range []netip.Addr{m.lan, m.wan} {
		if a.IsValid() && (a != m.wan || !m.nat) {
			m.net.at[netip.AddrPortFrom(a, port)] = &mapping{to: m}
		}
	}
	in, closed := m.in, m.closed
	return []conn.ReceiveFunc{func(bufs [][]byte, sizes []int, eps []conn.Endpoint) (int, error) {
		var d datagram
		select {
		case d = <-in:
		case <-closed:
			return 0, net.ErrClosed
		}
		for i := 0; ; {
			time.Sleep(time.Until(d.when))
			sizes[i], eps[i] = copy(bufs[i], d.b), endpoint{d.from}
			if i++; i == len(bufs) {
				return i, nil
			}
			select {
			case d = <-in:
			default:
				return i, nil
			}
		}
	}}, port, nil
}

// Close is of conn.Bind.
func (m *Machine) Close() error {
	m.net.mu.Lock()
	defer m.net.mu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed != nil {
		close(m.closed)
		m.closed = nil
		for at, have := range m.net.at {
			if have.to == m {
				delete(m.net.at, at)
			}
		}
	}
	return nil
}

// SetMark is of conn.Bind.
func (*Machine) SetMark(uint32) error { return nil }

// BatchSize is of conn.Bind.
func (*Machine) BatchSize() int { return 16 }

// ParseEndpoint is of conn.Bind.
func (*Machine) ParseEndpoint(s string) (conn.Endpoint, error) {
	at, err := netip.ParseAddrPort(s)
	return endpoint{at}, err
}

// Send is of conn.Bind.
func (m *Machine) Send(bufs [][]byte, to conn.Endpoint) error {
	for _, b := range bufs {
		m.send(b, to.(endpoint).AddrPort)
	}
	return nil
}

var _ testing.TB // test support: no binary links this package
