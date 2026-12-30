package control

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"time"
)

const (
	// maxList is the largest peer list that is read.
	maxList = 1 << 20
	// DefaultMemoryMb is the memory of an agent whose list does not say it.
	DefaultMemoryMb = 128
	maxPeers        = 253
	maxRevision     = 1<<53 - 1
)

// Network is that of the nodes. A list with another one is refused: it would take the traffic for that network.
var Network = netip.MustParsePrefix("100.97.0.0/24")

// ForwardPort is the TCP port, at a node's address in Network, where its agent passes calls on to the control service.
const ForwardPort = 27813

// Inside are all addresses that exist inside the tunnels only: those of the nodes, and those that a gateway passes on.
// A tunnel's own datagrams never come from there or go there: they would run in a circle.
func Inside(a netip.Addr) bool {
	a = a.Unmap()
	return Network.Contains(a) || gateways.Contains(a)
}

var gateways = netip.MustParsePrefix("100.98.0.0/16")

// Dialable reports whether an address from outside, of a list or of a name, may be sent to: not this machine itself,
// not many at once, and nothing inside the tunnels.
func Dialable(a netip.Addr) bool {
	return a.Zone() == "" && !a.Is4In6() && a.IsGlobalUnicast() && !Inside(a)
}

// What these can hold goes to terminals and logs.
var (
	idForm   = regexp.MustCompile(`^[0-9A-Za-z._-]{1,64}$`)
	nameForm = regexp.MustCompile(`^[0-9A-Za-z]([0-9A-Za-z-]{0,61}[0-9A-Za-z])?$`)
	hostForm = regexp.MustCompile(`^[0-9A-Za-z._-]{1,253}$`)
)

// List is the peer list (section 3 of the contract), checked: every field here can be used as it is.
type List struct {
	Revision int64
	// Network is Network.
	Network netip.Prefix
	MTU     int
	Self    Self
	Peers   []Peer
}

// Self is this node.
type Self struct {
	Node
	// Ports are what other nodes may open here.
	Ports []Port
	// MemoryMb is the memory that the agent may use, in MiB.
	MemoryMb int
	// Proxy switches on the one for the programs of this machine.
	Proxy bool
	// Shares are the networks of Docker that this node shares, and Uses those that it is to use, of others or its own.
	Shares []Share
	Uses   []Use
	// Devices are those that come in here. Only the entrance has any.
	Devices []Device
}

// Share is a network of Docker whose services other nodes may reach. No two in a list overlap.
type Share struct {
	Network string // its name; only of an own one
	Subnet  netip.Prefix
	// Check is a service in it that its node has reached, not valid while there is none.
	Check netip.AddrPort
	// Users are the addresses of the nodes that may get in; only of an own one. Nil is every node: a service of before does not say it,
	// and going back to one must not cut everybody off.
	Users []netip.Addr
	// RestrictedPorts are TCP ports of an own share that only named nodes may reach.
	RestrictedPorts []RestrictedPort
	// Uploads limits what the nodes behind one internet address send into it together; only of an own one.
	Uploads UploadLimit
}

// RestrictedPort is a TCP port of an own share that only named nodes may reach.
type RestrictedPort struct {
	Port  uint16
	Nodes []netip.Addr
}

// UploadLimit is a rate; its zero value is none.
type UploadLimit struct {
	Mbit int
	// Until is when it ends by itself; zero is not.
	Until time.Time
}

// Use says that this node is to use a share.
type Use struct {
	Subnet netip.Prefix
	// ID is that of its trial, also once it is On.
	ID string
	On bool
	// Time is how long the trial takes.
	Time time.Duration
}

// Node is what is known of every node.
type Node struct {
	ID   string
	Name string // empty when it has none
	Addr netip.Addr
	// Key is its WireGuard public key, base64.
	Key       string
	Gateway   bool
	Endpoints []Endpoint
}

// N is the last number of its address.
func (n Node) N() byte { return n.Addr.As4()[3] }

// String names it for people.
func (n Node) String() string {
	if n.Name != "" {
		return n.Name
	}
	return n.ID
}

// Endpoint is where every node can dial a gateway.
type Endpoint struct {
	netip.AddrPort
	Host string // a name for the same; may be empty
}

// Peer is another node.
type Peer struct {
	Node
	Direct *Direct
	Test   *Test
	Shares []Share
}

// Direct is a direct connection that somebody defined.
type Direct struct {
	Caller string // the id of the node that dials
	At     netip.AddrPort
}

// Test asks to find out whether a peer answers.
type Test struct {
	Addrs []netip.Addr
	Port  uint16
}

// Port is one that other nodes may open.
type Port struct {
	TCP  bool // else UDP
	Port uint16
}

type wireNode struct {
	ID        string            `json:"id"`
	Name      *string           `json:"name"`
	Address   string            `json:"address"`
	PublicKey string            `json:"publicKey"`
	Role      string            `json:"role"`
	Endpoints *[]wireEndpoint   `json:"endpoints"`
	Ports     *[]map[string]any `json:"allowedPorts"`
	MemoryMb  *int              `json:"memoryLimitMb"`
	Proxy     bool              `json:"proxy"`
	Direct    *struct {
		Caller  string `json:"caller"`
		Address string `json:"address"`
		Port    int    `json:"port"`
	} `json:"direct"`
	Test *struct {
		Addresses []string `json:"addresses"`
		Port      int      `json:"port"`
	} `json:"test"`
	// Read one by one: a wrong one closes itself, and not the network.
	Shares []json.RawMessage `json:"shares"`
	Uses   []json.RawMessage `json:"uses"`
	// Only of self.
	Devices []json.RawMessage `json:"devices"`
}

type wireEndpoint struct {
	Kind    string `json:"kind"`
	Address string `json:"address"`
	Port    int    `json:"port"`
	Host    string `json:"host"`
}

// ParseList reads the list of the node with the WireGuard public key. It refuses a list as a whole when it is of
// another version, lacks a field or breaks a limit.
func ParseList(raw []byte, key string) (*List, error) {
	l, err := parseList(raw, key)
	if err != nil {
		return nil, fmt.Errorf("the peer list cannot be used: %w", err)
	}
	return l, nil
}

func parseList(raw []byte, key string) (*List, error) {
	if len(raw) > maxList {
		return nil, fmt.Errorf("it has more than %d bytes", maxList)
	}
	var doc struct {
		Version  int    `json:"version"`
		Revision *int64 `json:"revision"`
		Network  *struct {
			CIDR string `json:"cidr"`
			MTU  int    `json:"mtu"`
		} `json:"network"`
		Self  *wireNode   `json:"self"`
		Peers *[]wireNode `json:"peers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if doc.Version != 1 {
		return nil, fmt.Errorf("its version is %d, not 1", doc.Version)
	}
	if doc.Revision == nil || doc.Network == nil || doc.Self == nil || doc.Peers == nil {
		return nil, errors.New("its revision, network, self or peers is missing")
	}
	l := &List{Revision: *doc.Revision, MTU: doc.Network.MTU}
	var err error
	if l.Revision < 0 || l.Revision > maxRevision {
		return nil, fmt.Errorf("its revision is %d", l.Revision)
	}
	if l.Network, err = netip.ParsePrefix(doc.Network.CIDR); err != nil || l.Network != Network {
		return nil, fmt.Errorf("its network is %.80q, not %s", doc.Network.CIDR, Network)
	}
	if l.MTU < 1280 || l.MTU > 1500 {
		return nil, fmt.Errorf("its MTU is %d", l.MTU)
	}
	if doc.Self.PublicKey != key {
		return nil, errors.New("it is for a node with another key")
	}
	if l.Self.Node, err = doc.Self.node(l.Network); err != nil {
		return nil, err
	}
	if doc.Self.Ports == nil || len(*doc.Self.Ports) > 64 {
		return nil, errors.New("its allowed ports are missing or too many")
	}
	for _, p := range *doc.Self.Ports {
		if port, ok := allowedPort(p); ok {
			l.Self.Ports = append(l.Self.Ports, port)
		}
	}
	l.Self.Proxy = doc.Self.Proxy
	l.Self.MemoryMb = DefaultMemoryMb
	if m := doc.Self.MemoryMb; m != nil {
		if *m < 64 || *m > 4096 {
			return nil, fmt.Errorf("its memory limit is %d MiB", *m)
		}
		l.Self.MemoryMb = *m
	}
	if len(*doc.Peers) > maxPeers {
		return nil, fmt.Errorf("it has %d peers", len(*doc.Peers))
	}
	seen := map[any]bool{l.Self.ID: true, l.Self.Addr: true, "key " + key: true}
	for _, w := range *doc.Peers {
		if w.Role != "node" && w.Role != "gateway" && w.Role != "" { // a later kind
			continue
		}
		p, err := w.peer(l)
		if err != nil {
			return nil, err
		}
		if seen[p.ID] || seen[p.Addr] || seen["key "+p.Key] {
			return nil, fmt.Errorf("the id, address or key of %s is in it twice", p)
		}
		seen[p.ID], seen[p.Addr], seen["key "+p.Key] = true, true, true
		l.Peers = append(l.Peers, p)
	}
	l.share(*doc.Self, *doc.Peers)
	l.Self.Devices = readDevices(doc.Self.Devices, seen)
	return l, nil
}

func (w wireNode) node(network netip.Prefix) (Node, error) {
	n := Node{ID: w.ID, Key: w.PublicKey, Gateway: w.Role == "gateway"}
	if w.Name != nil {
		n.Name = *w.Name
	}
	if !idForm.MatchString(w.ID) || n.Name != "" && !nameForm.MatchString(n.Name) {
		return n, fmt.Errorf("a node has the id %.80q and the name %.80q", w.ID, n.Name)
	}
	if w.Role != "node" && w.Role != "gateway" {
		return n, fmt.Errorf("%s has the role %.80q", n, w.Role)
	}
	var err error
	if n.Addr, err = netip.ParseAddr(w.Address); err != nil || !network.Contains(n.Addr) || n.N() == 0 || n.N() == 255 {
		return n, fmt.Errorf("%s has the address %.80q", n, w.Address)
	}
	if key, err := base64.StdEncoding.Strict().DecodeString(w.PublicKey); err != nil || len(key) != 32 || len(w.PublicKey) != 44 {
		return n, fmt.Errorf("%s has no WireGuard key", n)
	}
	if w.Endpoints == nil || len(*w.Endpoints) > 8 {
		return n, fmt.Errorf("the endpoints of %s are missing or too many", n)
	}
	for _, e := range *w.Endpoints {
		if e.Kind != "public" {
			continue
		}
		at, err := addrPort(e.Address, e.Port)
		if err != nil || e.Host != "" && !hostForm.MatchString(e.Host) {
			return n, fmt.Errorf("%s has an endpoint that is none: %.80q port %d, %.80q", n, e.Address, e.Port, e.Host)
		}
		n.Endpoints = append(n.Endpoints, Endpoint{at, e.Host})
	}
	return n, nil
}

func (w wireNode) peer(l *List) (p Peer, err error) {
	if p.Node, err = w.node(l.Network); err != nil {
		return p, err
	}
	if d := w.Direct; d != nil {
		at, err := addrPort(d.Address, d.Port)
		if err != nil || d.Caller != l.Self.ID && d.Caller != p.ID {
			return p, fmt.Errorf("the direct connection with %s cannot be: %.80q calls at %.80q", p, d.Caller, d.Address)
		}
		p.Direct = &Direct{d.Caller, at}
	}
	if t := w.Test; t != nil {
		if len(t.Addresses) == 0 || len(t.Addresses) > 8 {
			return p, fmt.Errorf("a test of %s has %d addresses", p, len(t.Addresses))
		}
		p.Test = &Test{}
		for _, a := range t.Addresses {
			at, err := addrPort(a, t.Port)
			if err != nil {
				return p, fmt.Errorf("a test of %s has the address %.80q", p, a)
			}
			if !slices.Contains(p.Test.Addrs, at.Addr()) {
				p.Test.Addrs = append(p.Test.Addrs, at.Addr())
			}
			p.Test.Port = at.Port()
		}
	}
	return p, nil
}

func addrPort(address string, port int) (netip.AddrPort, error) {
	a, err := netip.ParseAddr(address)
	if err != nil {
		return netip.AddrPort{}, err
	}
	if !Dialable(a) || port < 1 || port > 65535 {
		return netip.AddrPort{}, fmt.Errorf("%s port %d cannot be dialled", a, port)
	}
	return netip.AddrPortFrom(a, uint16(port)), nil
}

// allowedPort reads an entry of allowedPorts. One with a field or a value that is not known stays closed: a later
// field may narrow it.
func allowedPort(e map[string]any) (Port, bool) {
	port, ok := e["port"].(float64)
	protocol, _ := e["protocol"].(string)
	if !ok || len(e) != 2 || port != float64(int(port)) || port < 1 || port > 65535 || protocol != "tcp" && protocol != "udp" {
		return Port{}, false
	}
	return Port{protocol == "tcp", uint16(port)}, true
}
