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

const listVersion = 1

// peerList is the network as a joined node sees it. keys are those it joined with.
func (n *Nodes) peerList(ctx context.Context, q *store.Queries, id string, keys Keys) (apigen.PeerList, error) {
	var none apigen.PeerList
	all, err := q.ListNodes(ctx)
	if err != nil {
		return none, err
	}
	joined := slices.DeleteFunc(all, func(node store.Node) bool { return isPublicEndpoint(node) || node.Address == nil })
	slices.SortFunc(joined, byAddress)
	at := slices.IndexFunc(joined, func(node store.Node) bool { return node.ID == id && keysOf(node) == keys })
	if at < 0 {
		return none, ErrAgentRefused // removed, or replaced by another machine
	}
	network, err := q.GetNetwork(ctx)
	if err != nil {
		return none, err
	}
	addresses, err := publicAddresses(ctx, q)
	if err != nil {
		return none, err
	}
	ports, err := q.ListAllowedPorts(ctx)
	if err != nil {
		return none, err
	}
	own, err := portsOf(slices.DeleteFunc(ports, func(p store.AllowedPort) bool { return p.NodeID != id }))
	if err != nil {
		return none, err
	}
	if bs, err := q.GetBackupStore(ctx); err == nil && bs.NodeID == id {
		own = withBackupPort(own, true)
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return none, err
	}
	directs, err := directPeers(ctx, q, id, joined)
	if err != nil {
		return none, err
	}
	tests, err := readSituation(ctx, q)
	if err != nil {
		return none, err
	}
	test := tests.peerTests(id)
	self := joined[at]
	role, endpoints := n.endpoints(self, addresses)
	out := apigen.PeerList{
		Version: listVersion, Revision: network.Revision, Peers: []apigen.Peer{},
		Network: apigen.Network{Cidr: n.Network.CIDR.String(), Mtu: n.Network.MTU},
		Self: apigen.PeerSelf{ID: self.ID, Name: self.Name, Address: self.Address.String(), PublicKey: *self.PublicKey,
			Role: role, Endpoints: endpoints, AllowedPorts: own, MemoryLimitMb: self.MemoryLimitMb},
	}
	if self.Proxy {
		out.Self.Proxy = &self.Proxy
	}
	for _, node := range slices.Delete(joined, at, at+1) {
		role, endpoints := n.endpoints(node, addresses)
		out.Peers = append(out.Peers, apigen.Peer{ID: node.ID, Name: node.Name, Address: node.Address.String(),
			PublicKey: *node.PublicKey, Role: role, Endpoints: endpoints, Direct: directs[node.ID], Test: test[node.ID], Revision: node.Revision})
	}
	if err := addDevices(ctx, q, &out); err != nil {
		return none, err
	}
	return out, addShares(ctx, q, &out, n.now())
}

// endpoints are where a gateway is dialled. Another node has none.
func (n *Nodes) endpoints(node store.Node, addresses []store.PublicAddress) (apigen.PeerRole, []apigen.Endpoint) {
	role, out := apigen.PeerRoleNode, []apigen.Endpoint{}
	for _, a := range addresses {
		if a.NodeID != node.ID || a.Port == nil {
			continue
		}
		endpoint := apigen.Endpoint{Kind: apigen.EndpointKindPublic, Address: a.Address.String(), Port: *a.Port}
		if node.Name != nil {
			endpoint.Host = "public." + *node.Name + "." + Project + "." + n.Domain
		}
		role, out = apigen.PeerRoleGateway, append(out, endpoint)
	}
	return role, out
}

// Tagged is a peer list and the tag of its content.
type Tagged struct {
	List apigen.PeerList
	Tag  string
}

// Peers is the peer list for an agent. It waits up to wait for one with another tag than known, and is
// nil when there is none.
func (n *Nodes) Peers(ctx context.Context, agent Agent, known string, wait time.Duration) (*Tagged, error) {
	if err := n.contact(ctx, agent); err != nil {
		return nil, err
	}
	timer := time.NewTimer(min(wait, MaxWait))
	defer timer.Stop()
	for {
		changed, stopping := n.changes.wait()
		var list apigen.PeerList
		err := n.read(ctx, func(q *store.Queries) (err error) {
			list, err = n.peerList(ctx, q, agent.id, agent.keys)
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

// contact notes that an agent was here.
func (n *Nodes) contact(ctx context.Context, agent Agent) error {
	now := n.now()
	if agent.lastContact != nil && now.Sub(*agent.lastContact) < contactEvery {
		return nil
	}
	return store.New(n.Pool).SetLastContact(ctx, store.SetLastContactParams{ID: agent.id, Now: now, Before: now.Add(-contactEvery)})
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

// Watch wakes the waiting reads, those of the peer lists and those of the wanted lists by themselves, and the live streams, after a write of
// another task, which runs beside this one during a deployment. When ctx ends it answers them all, so that they do not hold
// up the shutdown.
func (n *Nodes) Watch(ctx context.Context, every time.Duration) {
	defer n.changes.stop()
	defer n.workload.stop()
	last, lastWorkload, lastWrite := int64(-1), int64(-1), int64(-1)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		q := store.New(n.Pool)
		network, err := q.GetNetwork(ctx)
		var workload store.GetWorkloadRow
		if err == nil {
			workload, err = q.GetWorkload(ctx)
		}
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
		if workload.Revision != lastWorkload {
			lastWorkload = workload.Revision
			n.workload.tell()
		}
		if workload.Writes != lastWrite {
			lastWrite = workload.Writes
			n.tellLive()
		}
	}
}
