package nodes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// MaxWait is the longest a read of a peer list waits for a change.
const MaxWait = 50 * time.Second

// contactEvery bounds how often a node's last contact is written.
const contactEvery = 30 * time.Second

const (
	listVersion = 1
	relayID     = "relay"
)

// relay is the gateway's entry, nil before it reported its key.
func (n *Nodes) relay(ctx context.Context, q *store.Queries) (*apigen.Peer, error) {
	network, err := q.GetNetwork(ctx)
	if err != nil || network.RelayKey == nil {
		return nil, err
	}
	addresses, err := q.ListPublicAddresses(ctx)
	if err != nil {
		return nil, err
	}
	out := &apigen.Peer{
		ID: relayID, Name: nil, Address: n.Network.Relay.String(), PublicKey: *network.RelayKey,
		Role: apigen.PeerRoleRelay, Endpoints: []apigen.Endpoint{}, Revision: network.RelayRevision,
	}
	for _, a := range addresses {
		if a.Purpose != apigen.PurposeRelay.String() {
			continue
		}
		node, err := q.GetNode(ctx, a.NodeID)
		if err != nil {
			return nil, err
		}
		endpoint := apigen.Endpoint{Kind: apigen.EndpointKindPublic, Address: a.Address.String(), Port: a.Port}
		if node.Name != nil {
			endpoint.Host = "public." + *node.Name + "." + Project + "." + n.Domain
		}
		out.Endpoints = append(out.Endpoints, endpoint)
	}
	return out, nil
}

// peerList is the network as the node with key sees it, or the gateway with "".
func (n *Nodes) peerList(ctx context.Context, q *store.Queries, key string) (apigen.PeerList, error) {
	var none apigen.PeerList
	network, err := q.GetNetwork(ctx)
	if err != nil {
		return none, err
	}
	all, err := q.ListNodes(ctx)
	if err != nil {
		return none, err
	}
	joined := slices.DeleteFunc(all, func(node store.Node) bool { return node.Address == nil })
	slices.SortFunc(joined, byAddress)
	out := apigen.PeerList{
		Version: listVersion, Revision: network.Revision, Self: nil, Peers: []apigen.Peer{},
		Network: apigen.Network{Cidr: n.Network.CIDR.String(), RelayAddress: n.Network.Relay.String(), Mtu: n.Network.MTU},
	}
	if key != "" {
		relay, err := n.relay(ctx, q)
		if err != nil {
			return none, err
		}
		if relay != nil {
			out.Peers = append(out.Peers, *relay)
		}
	}
	for _, node := range joined {
		if *node.PublicKey == key {
			ports, err := q.ListAllowedPorts(ctx)
			if err != nil {
				return none, err
			}
			own, err := portsOf(slices.DeleteFunc(ports, func(p store.AllowedPort) bool { return p.NodeID != node.ID }))
			if err != nil {
				return none, err
			}
			out.Self = &apigen.PeerSelf{ID: node.ID, Name: node.Name, Address: node.Address.String(), PublicKey: key, AllowedPorts: own, MemoryLimitMb: node.MemoryLimitMb}
			continue
		}
		out.Peers = append(out.Peers, apigen.Peer{
			ID: node.ID, Name: node.Name, Address: node.Address.String(), PublicKey: *node.PublicKey,
			Role: apigen.PeerRoleNode, Endpoints: []apigen.Endpoint{}, Revision: node.Revision,
		})
	}
	if key != "" && out.Self == nil {
		return none, ErrUnknownKey
	}
	return out, nil
}

// Tagged is a peer list and the tag of its content.
type Tagged struct {
	List apigen.PeerList
	Tag  string
}

// Peers is the peer list of the node with key, or of the gateway with "". It waits up to wait for one
// with another tag than known, and is nil when there is none.
func (n *Nodes) Peers(ctx context.Context, key, known string, wait time.Duration) (*Tagged, error) {
	if key != "" {
		if !validKey(key) {
			return nil, errKey
		}
		if err := n.contact(ctx, key); err != nil {
			return nil, err
		}
	}
	timer := time.NewTimer(min(wait, MaxWait))
	defer timer.Stop()
	for {
		changed, stopping := n.changes.wait()
		var list apigen.PeerList
		err := n.read(ctx, func(q *store.Queries) (err error) {
			list, err = n.peerList(ctx, q, key)
			return err
		})
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(list)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(raw)
		if tag := `"` + hex.EncodeToString(sum[:16]) + `"`; tag != known {
			return &Tagged{list, tag}, nil
		}
		if stopping {
			return nil, nil
		}
		select {
		case <-changed:
		case <-timer.C:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// contact notes that the agent of the node with key was here.
func (n *Nodes) contact(ctx context.Context, key string) error {
	q := store.New(n.Pool)
	node, err := q.GetNodeByKey(ctx, key)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnknownKey
	}
	if err != nil {
		return err
	}
	now := n.now()
	if node.LastContactAt != nil && now.Sub(*node.LastContactAt) < contactEvery {
		return nil
	}
	return q.SetLastContact(ctx, store.SetLastContactParams{ID: node.ID, Now: now, Before: now.Add(-contactEvery)})
}

// changes wakes the waiting reads.
type changes struct {
	mu       sync.Mutex
	next     chan struct{}
	stopping bool
}

func (c *changes) wait() (<-chan struct{}, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.next, c.stopping
}

func (c *changes) tell() {
	c.mu.Lock()
	defer c.mu.Unlock()
	close(c.next)
	c.next = make(chan struct{})
}

func (c *changes) stop() {
	c.mu.Lock()
	c.stopping = true
	c.mu.Unlock()
	c.tell()
}

// Watch wakes the waiting reads after a write of another task, which runs beside this one during a
// deployment. When ctx ends it answers them all, so that they do not hold up the shutdown.
func (n *Nodes) Watch(ctx context.Context, every time.Duration) {
	defer n.changes.stop()
	last := int64(-1)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		network, err := store.New(n.Pool).GetNetwork(ctx)
		if err != nil {
			if ctx.Err() == nil {
				n.Log.WarnContext(ctx, "the revision cannot be read", "error", err)
			}
			continue
		}
		if network.Revision != last {
			last = network.Revision
			n.changes.tell()
		}
	}
}
