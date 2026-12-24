// Package nodes is the network: its nodes with their keys, addresses and names, the join tokens, and
// what the gateway, the agents and qits-dns read of it. docs/contract.md says what they rely on.
package nodes

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
	"qits.wohlben.eu/nodes-control-goservice/internal/system"
	"qits.wohlben.eu/qits-integrations-golib/db"
)

// Project is the slug of the project whose names the nodes have.
const Project = "nodes"

// Network is the address range of the nodes.
type Network struct {
	CIDR  netip.Prefix
	Relay netip.Addr // the gateway
	MTU   int32
}

// Default is the network of the platform.
var Default = Network{CIDR: netip.MustParsePrefix("100.97.0.0/24"), Relay: netip.MustParseAddr("100.97.0.1"), MTU: 1380}

// free is the lowest address no node has.
func (n Network) free(taken map[netip.Addr]bool) (netip.Addr, bool) {
	for a := n.CIDR.Masked().Addr().Next(); n.CIDR.Contains(a); a = a.Next() {
		if a != n.Relay && !taken[a] && n.CIDR.Contains(a.Next()) { // the last one is the broadcast address
			return a, true
		}
	}
	return netip.Addr{}, false
}

// Refusal is a call that cannot be done as it was asked. Its code is part of the API.
type Refusal struct{ Code, Message string }

func (e *Refusal) Error() string { return e.Message }

// The refusals.
var (
	ErrUnknownNode    = &Refusal{"unknown-node", "no such node: its target is not known"}
	ErrUnknownKey     = &Refusal{"unknown-node", "no joined node has this key"}
	ErrUnknownGateway = &Refusal{"unknown-gateway", "no gateway has reported its key"}
	ErrTokenRefused   = &Refusal{"token-refused", "the join token does not work: make a new one"}
	ErrKeyInUse       = &Refusal{"key-in-use", "another node or the gateway has this public key: make a new key"}
	ErrAnotherKey     = &Refusal{"another-key", "another gateway key is stored, and every node knows that one"}
	ErrNotReady       = &Refusal{"not-ready", "the gateway has not reported its key, or its public address is not recorded"}
	ErrNetworkFull    = &Refusal{"network-full", "the network has no free address"}
	ErrSystem         = &Refusal{"system-unavailable", "the target is not known here, and qits-system cannot be asked now"}
	ErrRelayElsewhere = &Refusal{"relay-elsewhere", "another node has the public address of the relay: remove it there first"}
	ErrTooManyPublic  = &Refusal{"too-many-public-names", fmt.Sprintf("%d nodes have public addresses already, which is the limit", maxPublicNodes)}
)

// Invalid is input that has the wrong form.
func Invalid(format string, args ...any) *Refusal {
	return &Refusal{"invalid-request", fmt.Sprintf(format, args...)}
}

// Targets are the targets of qits-system.
type Targets interface {
	Targets(ctx context.Context) ([]system.Target, error)
	Exists(ctx context.Context, id string) (bool, error)
}

// Nodes is the network's state, in the database.
type Nodes struct {
	Pool    *db.Pool
	Targets Targets
	Network Network
	// Domain is the platform's domain, for the full names of endpoints.
	Domain string
	Now    func() time.Time
	Random io.Reader
	Log    *slog.Logger

	changes changes
	syncing sync.Mutex
	pokes   chan struct{}
}

// New makes n ready for use.
func New(n *Nodes) *Nodes {
	n.changes.next = make(chan struct{})
	n.pokes = make(chan struct{}, 1)
	return n
}

// tx is one write. The network's row is locked, so there is no other.
type tx struct {
	*store.Queries
	network  store.Network
	revision int64 // 0 before change
}

// change is the revision of this write.
func (t *tx) change(ctx context.Context) (int64, error) {
	if t.revision != 0 {
		return t.revision, nil
	}
	var err error
	t.revision, err = t.BumpRevision(ctx)
	return t.revision, err
}

// changeRelay says that the relay's entry of the peer lists is another one now.
func (t *tx) changeRelay(ctx context.Context) error {
	revision, err := t.change(ctx)
	if err != nil {
		return err
	}
	return t.SetRelayRevision(ctx, revision)
}

func (n *Nodes) write(ctx context.Context, do func(*tx) error) error {
	dbtx, err := n.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer dbtx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // after a commit there is nothing to roll back
	t := &tx{Queries: store.New(dbtx)}
	if t.network, err = t.LockNetwork(ctx); err != nil {
		return err
	}
	if err := do(t); err != nil {
		return err
	}
	if err := dbtx.Commit(ctx); err != nil {
		return err
	}
	if t.revision != 0 {
		n.changes.tell()
	}
	return nil
}

// read gives do one consistent view.
func (n *Nodes) read(ctx context.Context, do func(*store.Queries) error) error {
	dbtx, err := n.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer dbtx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // it only read
	return do(store.New(dbtx))
}

// find is the node of a target, by the target's name or id.
func find(ctx context.Context, q *store.Queries, target string) (store.Node, error) {
	var node store.Node
	var err error
	if id, no := uuid.Parse(target); no == nil {
		node, err = q.GetNode(ctx, id.String())
	} else {
		node, err = q.GetNodeByTargetName(ctx, target)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return node, ErrUnknownNode
	}
	return node, err
}

// details are what belongs to the nodes, by node id.
type details struct {
	addresses map[string][]store.PublicAddress
	ports     map[string][]store.AllowedPort
	tokens    map[string]store.ListJoinTokensRow
}

func readDetails(ctx context.Context, q *store.Queries) (details, error) {
	d := details{map[string][]store.PublicAddress{}, map[string][]store.AllowedPort{}, map[string]store.ListJoinTokensRow{}}
	addresses, err := q.ListPublicAddresses(ctx)
	if err != nil {
		return d, err
	}
	for _, a := range addresses {
		d.addresses[a.NodeID] = append(d.addresses[a.NodeID], a)
	}
	ports, err := q.ListAllowedPorts(ctx)
	if err != nil {
		return d, err
	}
	for _, p := range ports {
		d.ports[p.NodeID] = append(d.ports[p.NodeID], p)
	}
	tokens, err := q.ListJoinTokens(ctx)
	for _, t := range tokens {
		d.tokens[t.NodeID] = t
	}
	return d, err
}

// List is every node.
func (n *Nodes) List(ctx context.Context) ([]apigen.Node, error) {
	out := []apigen.Node{}
	err := n.read(ctx, func(q *store.Queries) error {
		nodes, err := q.ListNodes(ctx)
		if err != nil {
			return err
		}
		d, err := readDetails(ctx, q)
		if err != nil {
			return err
		}
		for _, node := range nodes {
			v, err := n.view(node, d)
			if err != nil {
				return err
			}
			out = append(out, v)
		}
		return nil
	})
	return out, err
}

// Get is one node.
func (n *Nodes) Get(ctx context.Context, target string) (out apigen.Node, err error) {
	err = n.read(ctx, func(q *store.Queries) error {
		node, err := find(ctx, q, target)
		if err != nil {
			return err
		}
		out, err = n.viewOf(ctx, q, node.ID)
		return err
	})
	return out, err
}

func (n *Nodes) viewOf(ctx context.Context, q *store.Queries, id string) (apigen.Node, error) {
	node, err := q.GetNode(ctx, id)
	if err != nil {
		return apigen.Node{}, err
	}
	d, err := readDetails(ctx, q)
	if err != nil {
		return apigen.Node{}, err
	}
	return n.view(node, d)
}

func (n *Nodes) view(node store.Node, d details) (apigen.Node, error) {
	out := apigen.Node{
		ID: node.ID, Target: node.TargetName, Name: node.Name, NameProblem: nil,
		Address: nil, PublicKey: node.PublicKey, JoinedAt: node.JoinedAt, LastContactAt: node.LastContactAt,
		JoinTokenExpiresAt: nil, PublicAddresses: []apigen.PublicAddress{}, AllowedPorts: []apigen.AllowedPort{},
		MemoryLimitMb: node.MemoryLimitMb,
	}
	if node.NameProblem != nil {
		problem, err := apigen.ParseNameProblem(*node.NameProblem)
		if err != nil {
			return out, err
		}
		out.NameProblem = &problem
	}
	if node.Address != nil {
		address := node.Address.String()
		out.Address = &address
	}
	if t, ok := d.tokens[node.ID]; ok && t.UsedAt == nil && n.Now().Before(t.ExpiresAt) {
		out.JoinTokenExpiresAt = &t.ExpiresAt
	}
	for _, a := range d.addresses[node.ID] {
		protocol, err := apigen.ParseProtocol(a.Protocol)
		if err != nil {
			return out, err
		}
		purpose, err := apigen.ParsePurpose(a.Purpose)
		if err != nil {
			return out, err
		}
		out.PublicAddresses = append(out.PublicAddresses, apigen.PublicAddress{Address: a.Address.String(), Protocol: protocol, Port: a.Port, Purpose: purpose})
	}
	var err error
	out.AllowedPorts, err = portsOf(d.ports[node.ID])
	return out, err
}

func portsOf(ports []store.AllowedPort) ([]apigen.AllowedPort, error) {
	out := []apigen.AllowedPort{}
	for _, p := range ports {
		protocol, err := apigen.ParseProtocol(p.Protocol)
		if err != nil {
			return out, err
		}
		out = append(out, apigen.AllowedPort{Protocol: protocol, Port: p.Port})
	}
	return out, nil
}

// changeNode is a write that ends with the node as it is then.
func (n *Nodes) changeNode(ctx context.Context, target string, do func(*tx, store.Node) error) (out apigen.Node, err error) {
	err = n.write(ctx, func(t *tx) error {
		node, err := find(ctx, t.Queries, target)
		if err != nil {
			return err
		}
		if err := do(t, node); err != nil {
			return err
		}
		out, err = n.viewOf(ctx, t.Queries, node.ID)
		return err
	})
	return out, err
}

// Remove takes a node out of the network. Its public addresses stay: they are the machine's.
func (n *Nodes) Remove(ctx context.Context, target, by string) (apigen.Node, error) {
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		if err := t.DeleteJoinToken(ctx, node.ID); err != nil {
			return err
		}
		if err := t.DeleteAllowedPorts(ctx, node.ID); err != nil {
			return err
		}
		if node.Address != nil {
			if _, err := t.change(ctx); err != nil {
				return err
			}
			n.Log.InfoContext(ctx, "a node is removed", "node", node.ID, "target", node.TargetName, "address", node.Address, "by", by)
		}
		return t.LeaveNode(ctx, node.ID)
	})
}

const (
	maxAllowedPorts    = 64
	maxPublicAddresses = 8
	// maxNames is qits-dns's limit for one name source. An answer beyond it would freeze every name.
	maxNames = 300
	// maxPublicNodes keeps the names of a full network below it: 253 nodes and these.
	maxPublicNodes = maxNames - 253
)

// PutAllowedPorts replaces what the other nodes may open on a node.
func (n *Nodes) PutAllowedPorts(ctx context.Context, target string, ports []apigen.AllowedPort, by string) (apigen.Node, error) {
	if len(ports) > maxAllowedPorts {
		return apigen.Node{}, Invalid("%d ports, more than %d", len(ports), maxAllowedPorts)
	}
	seen := map[apigen.AllowedPort]bool{}
	for _, p := range ports {
		if err := validPort(p.Protocol, p.Port); err != nil {
			return apigen.Node{}, err
		}
		if seen[p] {
			return apigen.Node{}, Invalid("%d/%s is listed twice", p.Port, p.Protocol)
		}
		seen[p] = true
	}
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		if _, err := t.change(ctx); err != nil {
			return err
		}
		if err := t.DeleteAllowedPorts(ctx, node.ID); err != nil {
			return err
		}
		for _, p := range ports {
			if err := t.InsertAllowedPort(ctx, store.InsertAllowedPortParams{NodeID: node.ID, Protocol: p.Protocol.String(), Port: p.Port}); err != nil {
				return err
			}
		}
		n.Log.InfoContext(ctx, "the allowed ports of a node are replaced", "node", node.ID, "target", node.TargetName, "ports", len(ports), "by", by)
		return nil
	})
}

// The memory of an agent, in MiB.
const (
	minMemory = 64
	maxMemory = 4096
)

func validMemory(mb int32) error {
	if mb < minMemory || mb > maxMemory {
		return Invalid("memoryLimitMb is %d, not %d to %d", mb, minMemory, maxMemory)
	}
	return nil
}

// PutMemoryLimit says how much memory a node's agent may use.
func (n *Nodes) PutMemoryLimit(ctx context.Context, target string, mb int32, by string) (apigen.Node, error) {
	if err := validMemory(mb); err != nil {
		return apigen.Node{}, err
	}
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		if _, err := t.change(ctx); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "the memory limit of a node is set", "node", node.ID, "target", node.TargetName, "mb", mb, "by", by)
		return t.SetMemoryLimit(ctx, store.SetMemoryLimitParams{ID: node.ID, MemoryLimitMb: mb})
	})
}

func validPort(protocol apigen.Protocol, port int32) error {
	if protocol == (apigen.Protocol{}) {
		return Invalid("a protocol is missing: tcp or udp")
	}
	if port < 1 || port > 65535 {
		return Invalid("%d is no port", port)
	}
	return nil
}

var shared = netip.MustParsePrefix("100.64.0.0/10")

// publicAddress reads an address that the internet can reach.
func publicAddress(raw string) (netip.Addr, error) {
	a, err := netip.ParseAddr(raw)
	if err != nil || a.Zone() != "" || a.Is4In6() {
		return a, Invalid("%.80q is no address", raw)
	}
	if !a.IsGlobalUnicast() || a.IsPrivate() || shared.Contains(a) {
		return a, Invalid("%s is no public address", a)
	}
	return a, nil
}

// PutPublicAddresses replaces the recorded public addresses of a node.
func (n *Nodes) PutPublicAddresses(ctx context.Context, target string, addresses []apigen.PublicAddress, by string) (apigen.Node, error) {
	if len(addresses) > maxPublicAddresses {
		return apigen.Node{}, Invalid("%d addresses, more than %d", len(addresses), maxPublicAddresses)
	}
	rows := make([]store.InsertPublicAddressParams, 0, len(addresses))
	relay := false
	for _, a := range addresses {
		address, err := publicAddress(a.Address)
		if err != nil {
			return apigen.Node{}, err
		}
		if err := validPort(a.Protocol, a.Port); err != nil {
			return apigen.Node{}, err
		}
		switch a.Purpose {
		case apigen.PurposeRelay:
			if a.Protocol != apigen.ProtocolUdp {
				return apigen.Node{}, Invalid("the relay is reached with udp")
			}
			relay = true
		case apigen.Purpose{}:
			return apigen.Node{}, Invalid("a purpose is missing: relay or ingress")
		}
		row := store.InsertPublicAddressParams{Address: address, Protocol: a.Protocol.String(), Port: a.Port, Purpose: a.Purpose.String()}
		if slices.ContainsFunc(rows, func(r store.InsertPublicAddressParams) bool {
			return r.Address == row.Address && r.Protocol == row.Protocol && r.Port == row.Port
		}) {
			return apigen.Node{}, Invalid("%s port %d/%s is listed twice", address, a.Port, a.Protocol)
		}
		rows = append(rows, row)
	}
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		before, err := t.ListPublicAddresses(ctx)
		if err != nil {
			return err
		}
		others, hadRelay := map[string]bool{}, false
		for _, a := range before {
			isRelay := a.Purpose == apigen.PurposeRelay.String()
			if a.NodeID == node.ID {
				hadRelay = hadRelay || isRelay
				continue
			}
			if others[a.NodeID] = true; relay && isRelay {
				return ErrRelayElsewhere
			}
		}
		if len(rows) > 0 && len(others) >= maxPublicNodes {
			return ErrTooManyPublic
		}
		if relay || hadRelay {
			if err := t.changeRelay(ctx); err != nil {
				return err
			}
		}
		if err := t.DeletePublicAddresses(ctx, node.ID); err != nil {
			return err
		}
		for _, row := range rows {
			row.NodeID = node.ID
			if err := t.InsertPublicAddress(ctx, row); err != nil {
				return err
			}
		}
		n.Log.InfoContext(ctx, "the public addresses of a node are replaced", "node", node.ID, "target", node.TargetName, "addresses", len(rows), "by", by)
		return nil
	})
}

// validKey reports whether key is a WireGuard public key as wg prints it.
func validKey(key string) bool {
	raw, err := base64.StdEncoding.Strict().DecodeString(key)
	return err == nil && len(raw) == 32 && len(key) == 44
}

var errKey = Invalid("publicKey is no WireGuard public key: 44 characters of base64")

// Gateway is the stored key of the gateway.
func (n *Nodes) Gateway(ctx context.Context) (apigen.GatewayIdentity, error) {
	network, err := store.New(n.Pool).GetNetwork(ctx)
	if err != nil {
		return apigen.GatewayIdentity{}, err
	}
	if network.RelayKey == nil {
		return apigen.GatewayIdentity{}, ErrUnknownGateway
	}
	return apigen.GatewayIdentity{PublicKey: *network.RelayKey, ReportedAt: *network.RelayReportedAt}, nil
}

// ReportGateway stores the gateway's key. A second key is refused: every node knows the first.
func (n *Nodes) ReportGateway(ctx context.Context, key string) (apigen.GatewayIdentity, error) {
	if !validKey(key) {
		return apigen.GatewayIdentity{}, errKey
	}
	now := n.now()
	err := n.write(ctx, func(t *tx) error {
		if t.network.RelayKey != nil && *t.network.RelayKey != key {
			return ErrAnotherKey
		}
		if t.network.RelayKey == nil {
			if _, err := t.GetNodeByKey(ctx, key); err == nil {
				return ErrKeyInUse
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err := t.changeRelay(ctx); err != nil {
				return err
			}
			n.Log.InfoContext(ctx, "the gateway reported its key", "publicKey", key)
		}
		return t.SetRelayKey(ctx, store.SetRelayKeyParams{RelayKey: &key, RelayReportedAt: &now})
	})
	return apigen.GatewayIdentity{PublicKey: key, ReportedAt: now}, err
}

// ForgetGateway drops the gateway's key, so that it can report another one.
func (n *Nodes) ForgetGateway(ctx context.Context, by string) error {
	return n.write(ctx, func(t *tx) error {
		if t.network.RelayKey == nil {
			return nil
		}
		if err := t.changeRelay(ctx); err != nil {
			return err
		}
		n.Log.WarnContext(ctx, "the gateway's key is forgotten: every node has to join again", "publicKey", *t.network.RelayKey, "by", by)
		return t.SetRelayKey(ctx, store.SetRelayKeyParams{RelayKey: nil, RelayReportedAt: nil})
	})
}

// Names is what qits-dns reads: every name of the nodes, relative to the project's domain.
func (n *Nodes) Names(ctx context.Context) ([]apigen.Name, error) {
	out := []apigen.Name{}
	err := n.read(ctx, func(q *store.Queries) error {
		nodes, err := q.ListNodes(ctx)
		if err != nil {
			return err
		}
		recorded, err := q.ListPublicAddresses(ctx)
		if err != nil {
			return err
		}
		public := map[string][]string{}
		for _, a := range recorded { // sorted by purpose, so an address can come twice
			if text := a.Address.String(); !slices.Contains(public[a.NodeID], text) {
				public[a.NodeID] = append(public[a.NodeID], text)
			}
		}
		for _, node := range nodes {
			if node.Name == nil {
				continue
			}
			if node.Address != nil {
				out = append(out, apigen.Name{Name: *node.Name, Exposure: apigen.NameExposurePrivate,
					Target: apigen.NameTarget{Addresses: []string{node.Address.String()}}})
			}
			if len(public[node.ID]) > 0 {
				out = append(out, apigen.Name{Name: "public." + *node.Name, Exposure: apigen.NameExposurePublic,
					Target: apigen.NameTarget{Addresses: public[node.ID]}})
			}
		}
		return nil
	})
	return out, err
}

func (n *Nodes) now() time.Time { return n.Now().UTC().Truncate(time.Microsecond) }

func byAddress(a, b store.Node) int { return a.Address.Compare(*b.Address) }

func orNone(s *string) string { return cmp.Or(deref(s), "none") }

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
