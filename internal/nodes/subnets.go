package nodes

import (
	"cmp"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
)

// The networks of the platform's VPNs: this one, that of its devices, and the one before it, which machines still are in.
const (
	devicesVPN = "devices"
	oldVPN     = "qits-network-access"
	oldVPNCIDR = "100.96.0.0/24"
)

// Docker's word for a network that all machines of a swarm have.
const swarmScope = "swarm"

// subnetMap is all that is known of the subnets, as plain values.
type subnetMap struct {
	nodes    []subnetNode
	swarms   []swarmRange
	opening  []newSwarm
	settings []netip.Prefix // of all nodes
	vpns     []vpn
}

type subnetNode struct {
	ref      apigen.NodeRef
	swarm    string // the id of the one that it is in, "" for none that is known
	networks []apigen.DockerNetwork
	local    []apigen.LocalNetwork
}

type swarmRange struct {
	id      string
	subnets []netip.Prefix
}

// newSwarm is a node that is being switched to a swarm with this range.
type newSwarm struct {
	node   string
	subnet netip.Prefix
}

type vpn struct {
	name   string
	subnet netip.Prefix
}

// span is a range that the networks of a swarm get their subnets from, or are to get.
type span struct {
	kind    apigen.SubnetKind
	swarm   string // of a swarm: its id
	node    string // else: the node that is to have it
	subnets []netip.Prefix
	nodes   []apigen.NodeRef
}

func (s span) use(subnet netip.Prefix) apigen.SubnetUse {
	return apigen.SubnetUse{Kind: s.kind, Subnet: subnet.String(), Name: orNil(s.swarm), Nodes: append([]apigen.NodeRef{}, s.nodes...)}
}

// used is a subnet that no swarm hands out: a Docker network, a local network or a VPN.
type used struct {
	apigen.SubnetUse
	subnet netip.Prefix
	swarm  string // the one that the nodes of a Docker network are in
	shared bool   // a Docker network of the scope swarm
}

func byTarget(a, b apigen.NodeRef) int {
	return cmp.Or(cmp.Compare(a.Target, b.Target), cmp.Compare(a.ID, b.ID))
}

func (m subnetMap) ref(node string) []apigen.NodeRef {
	for _, n := range m.nodes {
		if n.ref.ID == node {
			return []apigen.NodeRef{n.ref}
		}
	}
	return nil
}

// spans are the ranges of the swarms, by id, and then of the switches, by node.
func (m subnetMap) spans() (out []span) {
	for _, s := range m.swarms {
		v := span{kind: apigen.SubnetKindSwarm, swarm: s.id, subnets: s.subnets}
		for _, n := range m.nodes {
			if n.swarm == s.id {
				v.nodes = append(v.nodes, n.ref)
			}
		}
		slices.SortFunc(v.nodes, byTarget)
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b span) int { return cmp.Compare(a.swarm, b.swarm) })
	first := len(out)
	for _, s := range m.opening {
		out = append(out, span{kind: apigen.SubnetKindNewSwarm, node: s.node, subnets: []netip.Prefix{s.subnet}, nodes: m.ref(s.node)})
	}
	slices.SortFunc(out[first:], func(a, b span) int { return slices.CompareFunc(a.nodes, b.nodes, byTarget) })
	return out
}

func inside(inner netip.Prefix, outer []netip.Prefix) bool {
	return slices.ContainsFunc(outer, func(o netip.Prefix) bool { return o.Overlaps(inner) && o.Bits() <= inner.Bits() })
}

// used are the subnets that no swarm hands out, in the order of the answer. A network of a swarm that lies in the range of that
// swarm is left out: whatever overlaps with it overlaps with the range.
func (m subnetMap) used() (out []used) {
	ranges := map[string][]netip.Prefix{}
	for _, s := range m.swarms {
		ranges[s.id] = s.subnets
	}
	add := func(kind apigen.SubnetKind, name string, subnet netip.Prefix, swarm string, shared bool, nodes ...apigen.NodeRef) {
		if shared && swarm != "" { // each node of the swarm reports it
			for i, u := range out {
				if u.shared && u.swarm == swarm && *u.Name == name && u.subnet == subnet {
					if !slices.Contains(u.Nodes, nodes[0]) {
						out[i].Nodes = append(u.Nodes, nodes[0])
						slices.SortFunc(out[i].Nodes, byTarget)
					}
					return
				}
			}
		}
		out = append(out, used{SubnetUse: apigen.SubnetUse{Kind: kind, Subnet: subnet.String(), Name: &name, Nodes: append([]apigen.NodeRef{}, nodes...)},
			subnet: subnet, swarm: swarm, shared: shared})
	}
	for _, n := range m.nodes {
		for _, network := range n.networks {
			for _, text := range network.Subnets {
				subnet, err := netip.ParsePrefix(text)
				shared := network.Scope == swarmScope
				if err == nil && !(shared && inside(subnet, ranges[n.swarm])) {
					add(apigen.SubnetKindNetwork, network.Name, subnet, n.swarm, shared, n.ref)
				}
			}
		}
	}
	for _, n := range m.nodes {
		for _, l := range n.local {
			if subnet, err := netip.ParsePrefix(l.Subnet); err == nil {
				add(apigen.SubnetKindLocalNetwork, l.Interface, subnet, "", false, n.ref)
			}
		}
	}
	for _, v := range m.vpns {
		add(apigen.SubnetKindVpn, v.name, v.subnet, "", false)
	}
	kinds := []apigen.SubnetKind{apigen.SubnetKindNetwork, apigen.SubnetKindLocalNetwork, apigen.SubnetKindVpn}
	slices.SortStableFunc(out, func(a, b used) int {
		return cmp.Or(cmp.Compare(slices.Index(kinds, a.Kind), slices.Index(kinds, b.Kind)), slices.CompareFunc(a.Nodes, b.Nodes, byTarget),
			cmp.Compare(*a.Name, *b.Name), a.subnet.Compare(b.subnet))
	})
	return out
}

// against are the conflicts of a with other ranges of swarms and with what is used. Networks of single nodes have no conflict
// among themselves: they never leave their machine, and docker0 is the same on each.
func (s span) against(others []span, all []used) (out []apigen.SubnetConflict) {
	for _, mine := range s.subnets {
		for _, o := range others {
			for _, theirs := range o.subnets {
				if mine.Overlaps(theirs) {
					out = append(out, apigen.SubnetConflict{First: s.use(mine), Second: o.use(theirs)})
				}
			}
		}
		for _, u := range all {
			switch {
			case !mine.Overlaps(u.subnet):
			case u.Kind == apigen.SubnetKindNetwork && s.swarm != "" && u.swarm == s.swarm: // it is in there itself
			case s.kind == apigen.SubnetKindNewSwarm && u.shared && u.Nodes[0].ID == s.node && inside(u.subnet, s.subnets):
				// The switch made it: the node was in no swarm before.
			default:
				out = append(out, apigen.SubnetConflict{First: s.use(mine), Second: u.SubnetUse})
			}
		}
	}
	return out
}

// conflicts are all of the swarms and of the switches that have not ended.
func (m subnetMap) conflicts() []apigen.SubnetConflict {
	out, spans, all := []apigen.SubnetConflict{}, m.spans(), m.used()
	for i, s := range spans {
		out = append(out, s.against(spans[i+1:], all)...)
	}
	return out
}

// conflictsOf are those that a swarm of the node with this subnet would have. The node is in none.
func (m subnetMap) conflictsOf(node string, subnet netip.Prefix) []apigen.SubnetConflict {
	others := slices.DeleteFunc(m.spans(), func(s span) bool { return s.node == node })
	setting := span{kind: apigen.SubnetKindSetting, node: node, subnets: []netip.Prefix{subnet}, nodes: m.ref(node)}
	return append([]apigen.SubnetConflict{}, setting.against(others, m.used())...)
}

// The suggested subnet is a /20 of this range. It is private, and outside of 10.0.0.0/8, which the platform's swarm has, and of
// the VPNs. The local networks that Docker makes by itself begin at 172.17.0.0/16, and home routers mostly use 192.168.0.0/16.
// Each /20 has 16 networks of /24, and there are 16 of them, for 16 nodes.
var suggestedRange = netip.MustParsePrefix("172.16.0.0/16")

const (
	suggestedBits      = 20
	defaultNetworkSize = 24
)

// suggested is the first subnet for a new swarm that overlaps with nothing that is known, nil without one.
func (m subnetMap) suggested() *apigen.SwarmSubnet {
	taken := slices.Clone(m.settings)
	for _, s := range m.spans() {
		taken = append(taken, s.subnets...)
	}
	for _, u := range m.used() {
		taken = append(taken, u.subnet)
	}
	base := suggestedRange.Addr().As4()
	for i := range 1 << (suggestedBits - suggestedRange.Bits()) {
		base[2] = byte(i << (24 - suggestedBits))
		p := netip.PrefixFrom(netip.AddrFrom4(base), suggestedBits)
		if !slices.ContainsFunc(taken, p.Overlaps) {
			return &apigen.SwarmSubnet{Subnet: p.String(), NetworkSize: defaultNetworkSize}
		}
	}
	return nil
}

// some is a list for people, cut after a few.
func some(all []string, separator string) string {
	const few = 5
	if len(all) <= few {
		return strings.Join(all, separator)
	}
	return fmt.Sprintf("%s%sand %d more", strings.Join(all[:few], separator), separator, len(all)-few)
}

func describe(u apigen.SubnetUse) string {
	var targets []string
	for _, n := range u.Nodes {
		targets = append(targets, n.Target)
	}
	nodes := some(targets, ", ")
	switch u.Kind {
	case apigen.SubnetKindSwarm:
		return fmt.Sprintf("%s, the range of the swarm of %s", u.Subnet, nodes)
	case apigen.SubnetKindNewSwarm:
		return fmt.Sprintf("%s, with which %s is being switched to a swarm", u.Subnet, nodes)
	case apigen.SubnetKindSetting:
		return fmt.Sprintf("%s, which is set for %s", u.Subnet, nodes)
	case apigen.SubnetKindNetwork:
		return fmt.Sprintf("%s, the Docker network %s of %s", u.Subnet, deref(u.Name), nodes)
	case apigen.SubnetKindLocalNetwork:
		return fmt.Sprintf("%s, the local network of %s at %s", u.Subnet, nodes, deref(u.Name))
	case apigen.SubnetKindShare:
		return fmt.Sprintf("%s, the shared network %s of %s", u.Subnet, deref(u.Name), nodes)
	}
	return fmt.Sprintf("%s, the VPN %s", u.Subnet, deref(u.Name))
}

func conflictRefusal(all []apigen.SubnetConflict) *Refusal {
	var with []string
	for _, c := range all {
		with = append(with, describe(c.Second))
	}
	r := refusal("subnet-conflict", "%s, conflicts with %s", describe(all[0].First), some(with, "; "))
	r.Conflicts = all
	return r
}
