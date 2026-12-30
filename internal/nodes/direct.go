package nodes

import (
	"context"
	"net/netip"
	"slices"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// The refusals of direct connections.
var (
	ErrNoDirectConnection = refusal("no-direct-connection", "the two nodes have no direct connection")
	ErrNotReported        = refusal("address-not-reported", "the node to call does not report this address; another one needs an admin role")
	ErrAdminOnly          = refusal("admin-only", "an admin role gave this direct connection an address that was not reported: only such a role may replace or delete it")
)

// Who defines a direct connection: a subject, and whether one of its roles may use an address that the
// callee does not report.
type Who struct {
	Subject    string
	AnyAddress bool
}

// dialled is the port a direct connection uses, or nil while the callee has reported none.
func dialled(d store.DirectConnection, callee store.Node) *int32 {
	if d.Port != nil {
		return d.Port
	}
	return callee.ListenPort
}

// directPeers are the direct connections of the node self, by the id of the other end, as the peer lists
// have them. nodes are the joined ones.
func directPeers(ctx context.Context, q *store.Queries, self string, nodes []store.Node) (map[string]*apigen.DirectPeer, error) {
	directs, err := q.ListDirectConnections(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]*apigen.DirectPeer{}
	for _, d := range directs {
		other := d.CalleeID
		if other == self {
			other = d.CallerID
		} else if d.CallerID != self {
			continue
		}
		at := slices.IndexFunc(nodes, func(node store.Node) bool { return node.ID == d.CalleeID })
		if at < 0 {
			continue
		}
		if port := dialled(d, nodes[at]); port != nil {
			out[other] = &apigen.DirectPeer{Caller: d.CallerID, Address: d.Address.String(), Port: *port}
		}
	}
	return out, nil
}

// DirectConnections are all that are defined.
func (n *Nodes) DirectConnections(ctx context.Context) (out []apigen.DirectConnection, err error) {
	err = n.read(ctx, func(q *store.Queries) error {
		out, err = directConnections(ctx, q)
		return err
	})
	return out, err
}

func directConnections(ctx context.Context, q *store.Queries) ([]apigen.DirectConnection, error) {
	directs, err := q.ListDirectConnections(ctx)
	if err != nil {
		return nil, err
	}
	all, err := q.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	nodes := map[string]store.Node{}
	for _, node := range all {
		nodes[node.ID] = node
	}
	rows, err := q.ListReportedAddresses(ctx)
	if err != nil {
		return nil, err
	}
	type at struct {
		node    string
		address netip.Addr
	}
	reported := map[at]bool{}
	for _, a := range rows {
		reported[at{a.NodeID, a.Address}] = true
	}
	ref := func(id string) apigen.NodeRef { return apigen.NodeRef{ID: id, Target: nodes[id].TargetName} }
	out := []apigen.DirectConnection{}
	for _, d := range directs {
		state := apigen.AddressStateFree
		if reported[at{d.CalleeID, d.Address}] {
			state = apigen.AddressStateReported
		} else if d.WasReported {
			state = apigen.AddressStateNoLongerReported
		}
		out = append(out, apigen.DirectConnection{
			Caller: ref(d.CallerID), Callee: ref(d.CalleeID), Address: d.Address.String(), Port: d.Port,
			DialledPort: dialled(d, nodes[d.CalleeID]), AddressState: state, AdminOnly: !d.WasReported, DefinedBy: d.DefinedBy, DefinedAt: d.DefinedAt,
		})
	}
	return out, nil
}

// pair are two different ordinary nodes.
func pair(ctx context.Context, t *tx, caller, callee string) (from, to store.Node, err error) {
	if from, err = find(ctx, t.Queries, caller); err != nil {
		return from, to, err
	}
	if err = requireOrdinaryNode(from); err != nil {
		return from, to, err
	}
	if to, err = find(ctx, t.Queries, callee); err != nil {
		return from, to, err
	}
	if err = requireOrdinaryNode(to); err != nil {
		return from, to, err
	}
	if from.ID == to.ID {
		err = Invalid("a node has no connection to itself")
	}
	return from, to, err
}

// mayTouch refuses to take away a direct connection that by could not make again.
func (t *tx) mayTouch(ctx context.Context, one, other string, by Who) error {
	directs, err := t.ListDirectConnections(ctx)
	if err != nil || by.AnyAddress {
		return err
	}
	if slices.ContainsFunc(directs, func(d store.DirectConnection) bool {
		return !d.WasReported && call{d.CallerID, d.CalleeID}.pair() == call{one, other}.pair()
	}) {
		return ErrAdminOnly
	}
	return nil
}

// Connect lets caller dial callee at an address, instead of what the pair had before.
func (n *Nodes) Connect(ctx context.Context, caller, callee, address string, port *int32, by Who) (out apigen.DirectConnection, err error) {
	dial, err := n.machineAddress(address)
	if err != nil {
		return out, err
	}
	if port != nil {
		if err := validPort(*port); err != nil {
			return out, err
		}
	}
	err = n.write(ctx, func(t *tx) error {
		from, to, err := pair(ctx, t, caller, callee)
		if err != nil {
			return err
		}
		if err := t.mayTouch(ctx, from.ID, to.ID, by); err != nil {
			return err
		}
		reported, err := t.IsReported(ctx, store.IsReportedParams{NodeID: to.ID, Address: dial})
		if err != nil {
			return err
		}
		if !reported && !by.AnyAddress {
			return ErrNotReported
		}
		out, err = n.connect(ctx, t, store.InsertDirectConnectionParams{
			CallerID: from.ID, CalleeID: to.ID, Address: dial, Port: port, WasReported: reported, DefinedBy: by.Subject, DefinedAt: n.now(),
		})
		return err
	})
	return out, err
}

// connect stores the one direct connection of a pair.
func (n *Nodes) connect(ctx context.Context, t *tx, row store.InsertDirectConnectionParams) (out apigen.DirectConnection, err error) {
	if _, err := t.DeleteDirectConnection(ctx, store.DeleteDirectConnectionParams{One: row.CallerID, Other: row.CalleeID}); err != nil {
		return out, err
	}
	if err := t.InsertDirectConnection(ctx, row); err != nil {
		return out, err
	}
	n.Log.InfoContext(ctx, "a direct connection is defined", "caller", row.CallerID, "callee", row.CalleeID, "address", row.Address,
		"port", row.Port, "reported", row.WasReported, "by", row.DefinedBy)
	if err := t.touch(ctx, row.CallerID, row.CalleeID); err != nil {
		return out, err
	}
	if err := t.tell(ctx, changeConnections, row.CallerID, row.CalleeID); err != nil {
		return out, err
	}
	all, err := directConnections(ctx, t.Queries)
	if err != nil {
		return out, err
	}
	return all[slices.IndexFunc(all, func(d apigen.DirectConnection) bool {
		return d.Caller.ID == row.CallerID && d.Callee.ID == row.CalleeID
	})], nil
}

// Disconnect ends the direct connection of two nodes, whoever of them calls.
func (n *Nodes) Disconnect(ctx context.Context, one, other string, by Who) error {
	return n.write(ctx, func(t *tx) error {
		a, b, err := pair(ctx, t, one, other)
		if err != nil {
			return err
		}
		if err := t.mayTouch(ctx, a.ID, b.ID, by); err != nil {
			return err
		}
		deleted, err := t.DeleteDirectConnection(ctx, store.DeleteDirectConnectionParams{One: a.ID, Other: b.ID})
		if err != nil {
			return err
		}
		if deleted == 0 {
			return ErrNoDirectConnection
		}
		n.Log.InfoContext(ctx, "a direct connection is ended", "one", a.ID, "other", b.ID, "by", by.Subject)
		if err := t.tell(ctx, changeConnections, a.ID, b.ID); err != nil {
			return err
		}
		return t.touch(ctx, a.ID, b.ID)
	})
}
