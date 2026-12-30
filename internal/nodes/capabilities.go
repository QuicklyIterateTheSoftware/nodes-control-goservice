package nodes

import (
	"context"
	"maps"
	"slices"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// publicAddresses are where the nodes can be dialled from the internet: what an admin recorded, and of a node without a
// record what its agent reports. All that asks for public addresses reads them here.
func publicAddresses(ctx context.Context, q *store.Queries) ([]store.PublicAddress, error) {
	recorded, err := q.ListPublicAddresses(ctx)
	if err != nil {
		return nil, err
	}
	nodes, err := q.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	reported, err := q.ListReportedAddresses(ctx)
	if err != nil {
		return nil, err
	}
	return withDetected(recorded, nodes, reported), nil
}

// withDetected adds the gateways that nobody recorded. Their port is the one they report. An agent that learns that it is a
// gateway listens on the port of its entry, which is the one it has, so the two cannot chase each other.
//
// There are at most maxGateways, the recorded ones first, then by the address in the network, so that it is always the same
// ones. One beyond that is an ordinary node.
func withDetected(recorded []store.PublicAddress, nodes []store.Node, reported []store.ReportedAddress) []store.PublicAddress {
	gateways := map[string]bool{}
	for _, a := range recorded {
		gateways[a.NodeID] = true
	}
	joined := slices.DeleteFunc(slices.Clone(nodes), func(node store.Node) bool { return isPublicEndpoint(node) || node.Address == nil || node.ListenPort == nil })
	slices.SortFunc(joined, byAddress)
	out := slices.Clone(recorded)
	for _, node := range joined {
		if gateways[node.ID] || len(gateways) >= maxGateways {
			continue
		}
		found := dialable(node, reported)
		for _, a := range found[:min(len(found), maxPublicAddresses)] {
			gateways[node.ID] = true
			port := *node.ListenPort
			out = append(out, store.PublicAddress{NodeID: node.ID, Address: a.Address, Port: &port})
		}
	}
	return out
}

// dialable are the public IPv4 addresses that a node reports. A public IPv6 one does not count: home routers mostly let
// nobody in there. A WSL2 behind its host's NAT cannot be called at all.
func dialable(node store.Node, reported []store.ReportedAddress) (out []store.ReportedAddress) {
	if node.Wsl2Nat {
		return nil
	}
	for _, a := range reported {
		if a.NodeID == node.ID && a.Kind == apigen.AddressKindPublic.String() && a.Address.Is4() {
			out = append(out, a)
		}
	}
	return out
}

func capabilities(node store.Node, d details) (apigen.NodeCapabilities, error) {
	if isPublicEndpoint(node) {
		return apigen.NodeCapabilities{Gateway: false, Docker: false, DockerSwarm: apigen.DockerSwarmNone, DockerReportedAt: nil, Kvm: false, Architecture: ""}, nil
	}
	out := apigen.NodeCapabilities{Gateway: len(dialable(node, d.reported[node.ID])) > 0, Docker: false, DockerSwarm: apigen.DockerSwarmNone, DockerReportedAt: nil, Kvm: false, Architecture: ""}
	docker, ok := d.docker[node.ID]
	if !ok {
		return out, nil
	}
	swarm, err := apigen.ParseDockerSwarm(docker.Swarm)
	if err != nil {
		return out, err
	}
	out.Docker, out.DockerSwarm, out.DockerReportedAt = docker.DockerVersion != nil, swarm, docker.ReportedAt
	out.Kvm = docker.Kvm
	if docker.Architecture != nil {
		out.Architecture = *docker.Architecture
	}
	return out, nil
}

func samePublicAddress(a, b store.PublicAddress) bool {
	return a.NodeID == b.NodeID && a.Address == b.Address && same(a.Port, b.Port)
}

// touchGateways gives each node whose public addresses are others than before the revision of this write. A report alone can
// do that, and it can also push another node over the limit or let it in.
func (t *tx) touchGateways(ctx context.Context, before, after []store.PublicAddress) error {
	was, is := byNode(before), byNode(after)
	nodes := map[string]bool{}
	for _, side := range []map[string][]store.PublicAddress{was, is} {
		for id := range side {
			if !slices.EqualFunc(was[id], is[id], samePublicAddress) {
				nodes[id] = true
			}
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	return t.touch(ctx, slices.Sorted(maps.Keys(nodes))...)
}

func byNode(addresses []store.PublicAddress) map[string][]store.PublicAddress {
	out := map[string][]store.PublicAddress{}
	for _, a := range addresses {
		out[a.NodeID] = append(out[a.NodeID], a)
	}
	return out
}
