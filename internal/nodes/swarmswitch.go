package nodes

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	// maxNetworkSize still leaves room for a few containers in a network.
	maxNetworkSize = 29
	// settling is for how long after a switch the node counts as in a swarm without a report that says so.
	settling = 2 * time.Minute
)

// The ranges for private use.
var private = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16"), shared}

// subnetFacts are what decides about the subnets and the switches, at one moment.
type subnetFacts struct {
	now      time.Time
	nodes    []store.Node
	docker   map[string]store.DockerAgent
	reported map[string]store.NodeSubnet
	swarms   map[string]apigen.NodeSwarm // by node
	switches map[string]store.SwarmSwitch
	platform []string // the nodes that are the platform's own machine
	all      subnetMap
}

func (n *Nodes) readSubnets(ctx context.Context, q *store.Queries) (*subnetFacts, error) {
	f := &subnetFacts{now: n.now(), docker: map[string]store.DockerAgent{}, reported: map[string]store.NodeSubnet{}, swarms: map[string]apigen.NodeSwarm{},
		switches: map[string]store.SwarmSwitch{}, all: subnetMap{vpns: []vpn{{Project, n.Network.CIDR}, {oldVPN, netip.MustParsePrefix(oldVPNCIDR)}, {devicesVPN, deviceCIDR}}}}
	var err error
	if f.nodes, err = q.ListNodes(ctx); err != nil {
		return nil, err
	}
	f.nodes = slices.DeleteFunc(f.nodes, isPublicEndpoint)
	agents, err := q.ListDockerAgents(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range agents {
		f.docker[a.NodeID] = a
	}
	reported, err := q.ListNodeSubnets(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range reported {
		f.reported[r.NodeID] = r
	}
	switches, err := q.ListSwarmSwitches(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range switches {
		f.switches[s.NodeID] = s
	}
	if f.platform, err = q.ListPlatformHosts(ctx); err != nil {
		return nil, err
	}
	if err := f.readSwarms(ctx, q); err != nil {
		return nil, err
	}
	for _, node := range f.nodes {
		v := subnetNode{ref: apigen.NodeRef{ID: node.ID, Target: node.TargetName}, swarm: f.swarms[node.ID].ID}
		if v.networks, v.local, err = subnetsOf(f.reported[node.ID]); err != nil {
			return nil, err
		}
		f.all.nodes = append(f.all.nodes, v)
		if node.SwarmSubnet != nil {
			f.all.settings = append(f.all.settings, *node.SwarmSubnet)
		}
		// Until the swarm of a switch shows itself with its range, the switch stands for it.
		if s, ok := f.switches[node.ID]; ok && (open(s) || f.settles(node.ID)) && f.swarms[node.ID].Subnets == nil {
			f.all.opening = append(f.all.opening, newSwarm{node.ID, s.Subnet})
		}
	}
	return f, nil
}

// readSwarms reads the swarms that some node is in. One without any is only kept for its services: its last node here was
// removed or joined again, and says it anew if it still is in it.
func (f *subnetFacts) readSwarms(ctx context.Context, q *store.Queries) error {
	swarms, err := q.ListSwarms(ctx)
	if err != nil {
		return err
	}
	machines, err := q.ListSwarmNodes(ctx, nil)
	if err != nil {
		return err
	}
	for _, s := range swarms {
		used := false
		for _, m := range machines {
			if m.SwarmID != s.ID || m.NodeID == nil {
				continue
			}
			if _, ok := f.swarms[*m.NodeID]; ok {
				continue
			}
			role := apigen.SwarmRoleWorker
			if m.Role == managerRole {
				role = apigen.SwarmRoleManager
			}
			f.swarms[*m.NodeID] = apigen.NodeSwarm{ID: s.ID, Role: role, Subnets: s.Subnets, NetworkSize: s.NetworkSize}
			used = true
		}
		if !used || s.Subnets == nil {
			continue
		}
		r := swarmRange{id: s.ID}
		for _, text := range s.Subnets {
			p, err := netip.ParsePrefix(text)
			if err != nil {
				return err
			}
			r.subnets = append(r.subnets, p)
		}
		f.all.swarms = append(f.all.swarms, r)
	}
	return nil
}

// settles reports whether the agent has switched the node, and has not had the time to report its swarm.
func (f *subnetFacts) settles(node string) bool {
	s, ok := f.switches[node]
	docker := f.docker[node]
	if !ok || s.State != apigen.SwarmSwitchStateDone.String() || docker.LastCallAt == nil { // another machine may come now
		return false
	}
	return f.now.Sub(*s.EndedAt) < settling || docker.ReportedAt == nil || !docker.ReportedAt.After(*s.EndedAt)
}

// inSwarm says why a node counts as in a swarm, "" when it is in none. What was last known counts while Docker is silent.
func (f *subnetFacts) inSwarm(node string) string {
	docker := f.docker[node]
	role := docker.Swarm
	if docker.DockerVersion == nil {
		role = deref(docker.SwarmBefore)
	}
	state := deref(f.reported[node].SwarmState)
	switch s, ok := f.swarms[node]; {
	case ok:
		return fmt.Sprintf("it is a %s of the swarm %s", s.Role, s.ID)
	case role != "" && role != apigen.DockerSwarmNone.String():
		return "it is a " + role + " of a swarm"
	case docker.SwarmNodeID != nil:
		return "it is in a swarm"
	case state != "" && state != swarmInactive:
		return "the state of Swarm there is " + state
	case f.settles(node):
		return "it has just been switched to one"
	}
	return ""
}

func (f *subnetFacts) state(node string) apigen.NodeSubnetsState {
	row, ok := f.reported[node]
	switch {
	case !ok:
		return apigen.NodeSubnetsStateMissing
	case row.Complete && saysNow(f.docker[node], f.now):
		return apigen.NodeSubnetsStateCurrent
	}
	return apigen.NodeSubnetsStateOutOfDate
}

// doubt says why it is not known which subnets a node uses now, "" when it is.
func (f *subnetFacts) doubt(node string) string {
	docker, row := f.docker[node], f.reported[node]
	switch state := f.state(node); {
	case state == apigen.NodeSubnetsStateMissing && docker.ReportHash != nil:
		return "its agent is from before this and does not report them"
	case state == apigen.NodeSubnetsStateMissing:
		return "it has not reported them since it joined"
	case !fresh(docker.LastCallAt, f.now):
		return "its agent has not called since " + docker.LastCallAt.UTC().Format(time.RFC3339)
	case !fresh(docker.ReportedAt, f.now):
		if docker.ReportedAt == nil {
			return "its agent has not reported since it joined"
		}
		return "its agent has not reported since " + docker.ReportedAt.UTC().Format(time.RFC3339)
	case state != apigen.NodeSubnetsStateCurrent && docker.DockerVersion == nil:
		return "its Docker does not answer"
	case state != apigen.NodeSubnetsStateCurrent:
		return "its agent could not read all of them"
	}
	// Its swarm has a range that nobody here knows: no manager of it is a node, or it does not work now.
	if s := deref(row.SwarmState); s != "" && s != swarmInactive && f.swarms[node].Subnets == nil {
		return "the state of Swarm there is " + s + ", and the range of its swarm is not known"
	}
	return ""
}

func (f *subnetFacts) view(node store.Node) (apigen.NodeSubnets, error) {
	row := f.reported[node.ID]
	out := apigen.NodeSubnets{Node: apigen.NodeRef{ID: node.ID, Target: node.TargetName}, State: f.state(node.ID), ReportedAt: row.CompleteAt,
		SwarmState: row.SwarmState, Swarm: nil, Networks: nil, LocalNetworks: nil, Setting: nil, SettingConflicts: []apigen.SubnetConflict{}, Switch: nil}
	if row.Complete {
		out.ReportedAt = f.docker[node.ID].ReportedAt
	}
	if s, ok := f.swarms[node.ID]; ok {
		out.Swarm = &s
	}
	var err error
	if out.Networks, out.LocalNetworks, err = subnetsOf(row); err != nil {
		return out, err
	}
	if node.SwarmSubnet != nil {
		out.Setting = &apigen.SwarmSubnet{Subnet: node.SwarmSubnet.String(), NetworkSize: *node.SwarmNetworkSize}
		if f.inSwarm(node.ID) == "" {
			out.SettingConflicts = f.all.conflictsOf(node.ID, *node.SwarmSubnet)
		}
	}
	if s, ok := f.switches[node.ID]; ok {
		state, err := apigen.ParseSwarmSwitchState(s.State)
		if err != nil {
			return out, err
		}
		out.Switch = &apigen.SwarmSwitch{ID: s.ID, Subnet: s.Subnet.String(), NetworkSize: s.NetworkSize, State: state, Problem: s.Problem,
			RequestedAt: s.RequestedAt, RequestedBy: s.RequestedBy, EndedAt: s.EndedAt}
	}
	return out, nil
}

// Subnets are those of every node, in the order of List, with all conflicts.
func (n *Nodes) Subnets(ctx context.Context) (apigen.SubnetOverview, error) {
	out := apigen.SubnetOverview{Nodes: []apigen.NodeSubnets{}, Conflicts: nil, Suggested: nil}
	err := n.read(ctx, func(q *store.Queries) error {
		f, err := n.readSubnets(ctx, q)
		if err != nil {
			return err
		}
		for _, node := range f.nodes {
			v, err := f.view(node)
			if err != nil {
				return err
			}
			out.Nodes = append(out.Nodes, v)
		}
		out.Conflicts, out.Suggested = f.all.conflicts(), f.all.suggested()
		return nil
	})
	return out, err
}

// changeSubnets is a write about the swarm of a node, which ends with the node's subnets as they are then. It has both locks: no
// other such write and no report of any node comes in between.
func (n *Nodes) changeSubnets(ctx context.Context, target string, do func(*tx, store.Node, *subnetFacts) error) (out apigen.NodeSubnets, err error) {
	err = n.write(ctx, func(t *tx) error {
		if err := t.lockWorkload(ctx); err != nil {
			return err
		}
		node, err := find(ctx, t.Queries, target)
		if err != nil {
			return err
		}
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		f, err := n.readSubnets(ctx, t.Queries)
		if err != nil {
			return err
		}
		if err := do(t, node, f); err != nil {
			return err
		}
		if f, err = n.readSubnets(ctx, t.Queries); err != nil {
			return err
		}
		if node, err = t.GetNode(ctx, node.ID); err != nil {
			return err
		}
		out, err = f.view(node)
		return err
	})
	return out, err
}

// swarmSubnet checks what somebody sets for a swarm.
func swarmSubnet(raw string, size *int32) (p netip.Prefix, networkSize int32, _ error) {
	p, err := netip.ParsePrefix(raw)
	switch {
	case err != nil || !p.Addr().Is4() || p.String() != raw:
		return p, 0, Invalid("%.80q is no IPv4 subnet such as 172.16.0.0/20", raw)
	case p != p.Masked():
		return p, 0, Invalid("%s has bits of a host: the subnet is %s", p, p.Masked())
	case !inside(p, private):
		return p, 0, Invalid("%s is not for private use: it has to be in 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16 or 100.64.0.0/10", p)
	}
	networkSize = defaultNetworkSize
	if size != nil {
		networkSize = *size
	}
	if networkSize <= int32(p.Bits()) || networkSize > maxNetworkSize {
		return p, 0, Invalid("networkSize is %d, not between %d and %d: each network of the swarm gets a part of %s", networkSize, p.Bits()+1, maxNetworkSize, p)
	}
	return p, networkSize, nil
}

func (f *subnetFacts) refuseInSwarm(node store.Node) error {
	if why := f.inSwarm(node.ID); why != "" {
		return refusal("in-swarm", "%s is in a swarm already, whose subnet cannot be changed: %s", node.TargetName, why)
	}
	return nil
}

func (f *subnetFacts) refuseRunning(node store.Node) error {
	if s, ok := f.switches[node.ID]; ok && open(s) {
		return refusal("switch-running", "%s is being switched to a swarm with %s since %s", node.TargetName, s.Subnet, s.RequestedAt.UTC().Format(time.RFC3339))
	}
	return nil
}

// PutSwarmSubnet says which subnet a swarm of a node is to have. One that conflicts is stored too, and the answer shows it.
func (n *Nodes) PutSwarmSubnet(ctx context.Context, target, raw string, size *int32, by string) (none apigen.NodeSubnets, _ error) {
	subnet, networkSize, err := swarmSubnet(raw, size)
	if err != nil {
		return none, err
	}
	return n.changeSubnets(ctx, target, func(t *tx, node store.Node, f *subnetFacts) error {
		if err := f.refuseInSwarm(node); err != nil {
			return err
		}
		if err := f.refuseRunning(node); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "the subnet for a swarm of a node is set", "node", node.ID, "target", node.TargetName, "subnet", subnet, "networkSize", networkSize, "by", by)
		if err := t.SetSwarmSubnet(ctx, store.SetSwarmSubnetParams{ID: node.ID, Subnet: subnet, NetworkSize: networkSize}); err != nil {
			return err
		}
		return t.tell(ctx, changeSettings, node.ID)
	})
}

// maySwitch refuses a switch that is not safe. When in doubt it refuses.
func (f *subnetFacts) maySwitch(node store.Node) error {
	docker := f.docker[node.ID]
	if slices.Contains(f.platform, node.ID) {
		return refusal("platform-host", "%s is the platform's own machine, which keeps its swarm", node.TargetName)
	}
	if err := f.refuseInSwarm(node); err != nil {
		return err
	}
	if err := f.refuseRunning(node); err != nil {
		return err
	}
	switch {
	case node.SwarmSubnet == nil:
		return refusal("no-subnet", "no subnet is set for a swarm of %s: set one first", node.TargetName)
	case node.Address == nil:
		return refusal("node-away", "%s has not joined the network", node.TargetName)
	case !fresh(docker.LastCallAt, f.now):
		return refusal("node-away", "the agent of %s does not call now: %s", node.TargetName, sinceWhen(docker.LastCallAt))
	case docker.DockerVersion == nil:
		return refusal("no-docker", "%s has no Docker that answers", node.TargetName)
	}
	var unknown []string
	for _, other := range f.nodes {
		if other.Address == nil {
			continue
		}
		if why := f.doubt(other.ID); why != "" {
			unknown = append(unknown, other.TargetName+" ("+why+")")
		}
	}
	if unknown != nil {
		return refusal("subnets-unknown", "it is not known whether the subnet is free, as the present subnets of these nodes are not known: %s. A node that is gone for good can be removed",
			some(unknown, ", "))
	}
	if conflicts := f.all.conflictsOf(node.ID, *node.SwarmSubnet); len(conflicts) > 0 {
		return conflictRefusal(conflicts)
	}
	return nil
}

func sinceWhen(last *time.Time) string {
	if last == nil {
		return "it has not since the node joined"
	}
	return "the last time was " + last.UTC().Format(time.RFC3339)
}

// SwitchToSwarm requests that a node becomes the only manager of a new swarm with the subnet that is set for it. The agent gets it
// with its wanted list. The request counts as the range of a swarm at once, so of two at the same moment the second is refused.
func (n *Nodes) SwitchToSwarm(ctx context.Context, target, by string) (apigen.NodeSubnets, error) {
	return n.changeSubnets(ctx, target, func(t *tx, node store.Node, f *subnetFacts) error {
		if err := f.maySwitch(node); err != nil {
			return err
		}
		id, err := n.newID()
		if err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a node is to be switched to a swarm of its own", "node", node.ID, "target", node.TargetName, "switch", id, "subnet", node.SwarmSubnet,
			"networkSize", *node.SwarmNetworkSize, "by", by)
		if err := t.PutSwarmSwitch(ctx, store.PutSwarmSwitchParams{NodeID: node.ID, ID: id, Subnet: *node.SwarmSubnet, NetworkSize: *node.SwarmNetworkSize,
			RequestedAt: f.now, RequestedBy: by}); err != nil {
			return err
		}
		t.workload = true // its agent waits for the list
		if _, err := (&work{Queries: t.Queries}).change(ctx, node.ID); err != nil {
			return err
		}
		return t.tell(ctx, changeSettings, node.ID)
	})
}

// wantedSwarm is the switch of a node that has not ended, as its agent gets it.
func wantedSwarm(ctx context.Context, q *store.Queries, node string) (*apigen.NewSwarm, error) {
	rows, err := q.ListOpenSwitchesOf(ctx, node)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &apigen.NewSwarm{ID: rows[0].ID, Subnet: rows[0].Subnet.String(), NetworkSize: rows[0].NetworkSize}, nil
}
