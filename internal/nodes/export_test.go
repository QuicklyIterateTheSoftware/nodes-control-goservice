package nodes

import (
	"net/netip"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// What the tests of the rules reach, which need no database.
var (
	WithDetected = withDetected
	ValidRequest = validRequest
	ValidService = validService
	SwarmSubnet  = swarmSubnet
)

// Limits is what the containers of a node take together.
func Limits(all loads, node string) int64 { return all.limits(node, "") }

// The memory of a node.
var (
	Usable   = usable
	SetBelow = setBelow
)

func Free(all loads, room store.ListRoomsRow, without string) int64 { return all.free(room, without) }

// The subnets, as plain values.
type (
	SubnetNode = subnetNode
	SubnetMap  = subnetMap
	SwarmRange struct {
		ID      string
		Subnets []netip.Prefix
	}
)

// Node is a node in a swarm, or in none with "". Its id is its name.
func Node(name, swarm string, networks []apigen.DockerNetwork, local ...apigen.LocalNetwork) SubnetNode {
	return subnetNode{ref: apigen.NodeRef{ID: name, Target: name}, swarm: swarm, networks: networks, local: local}
}

// Subnets are those of nodes in the network of the platform.
func Subnets(swarms []SwarmRange, all ...SubnetNode) SubnetMap {
	m := subnetMap{nodes: all, vpns: []vpn{{Project, Default.CIDR}, {oldVPN, netip.MustParsePrefix(oldVPNCIDR)}, {devicesVPN, deviceCIDR}}}
	for _, s := range swarms {
		m.swarms = append(m.swarms, swarmRange{s.ID, s.Subnets})
	}
	return m
}

func (m subnetMap) Opening(node, subnet string) SubnetMap {
	m.opening = append(m.opening, newSwarm{node, netip.MustParsePrefix(subnet)})
	return m
}

func (m subnetMap) Setting(subnet string) SubnetMap {
	m.settings = append(m.settings, netip.MustParsePrefix(subnet))
	return m
}

func (m subnetMap) Conflicts() []apigen.SubnetConflict { return m.conflicts() }

func (m subnetMap) ConflictsOf(node string, subnet netip.Prefix) []apigen.SubnetConflict {
	return m.conflictsOf(node, subnet)
}

func (m subnetMap) Suggested() *apigen.SwarmSubnet { return m.suggested() }

// AgentOf is the agent of a node that joined with keys, without a token of its own.
func AgentOf(id string, keys Keys) Agent { return Agent{id: id, keys: keys} }
