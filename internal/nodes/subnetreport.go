package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	maxNetworks       = 1000
	maxNetworkSubnets = 32
	maxLocalNetworks  = 256
	maxRangeSubnets   = 16
)

// Docker's words for the state of Swarm on a machine that is in none, and on one that works in one.
const (
	swarmInactive = "inactive"
	swarmActive   = "active"
)

// prefix reads a subnet that an agent reports, without the bits of a host.
func prefix(raw string) (string, error) {
	p, err := netip.ParsePrefix(raw)
	if err != nil {
		return "", Invalid("%.80q is no subnet", raw)
	}
	return p.Masked().String(), nil
}

func cleanPrefixes(list []string) (err error) {
	for i := range list {
		if list[i], err = prefix(list[i]); err != nil {
			return err
		}
	}
	return nil
}

// cleanSubnets checks what a report says of the subnets, as cleanReport does with the rest.
func cleanSubnets(s *apigen.ReportedSubnets) error {
	if s == nil {
		return nil
	}
	s.SwarmState = oneLine(s.SwarmState, maxSwarmWord)
	if r := s.SwarmRange; r != nil {
		if len(r.Subnets) == 0 || len(r.Subnets) > maxRangeSubnets || r.NetworkSize < 1 || r.NetworkSize > 32 {
			return Invalid("swarmRange has %d subnets and the networkSize %d, not 1 to %d and 1 to 32", len(r.Subnets), r.NetworkSize, maxRangeSubnets)
		}
		if err := cleanPrefixes(r.Subnets); err != nil {
			return err
		}
	}
	if len(s.Networks) > maxNetworks || len(s.LocalNetworks) > maxLocalNetworks {
		return Invalid("more than %d networks or %d localNetworks", maxNetworks, maxLocalNetworks)
	}
	for i := range s.Networks {
		n := &s.Networks[i]
		n.Name, n.Driver, n.Scope = shortened(n.Name, 255), shortened(n.Driver, 64), shortened(n.Scope, 32)
		if n.Name == "" || len(n.Subnets) > maxNetworkSubnets {
			return Invalid("a Docker network has no name, or more than %d subnets", maxNetworkSubnets)
		}
		n.Subnets = list(n.Subnets)
		if err := cleanPrefixes(n.Subnets); err != nil {
			return err
		}
	}
	for i := range s.LocalNetworks {
		l := &s.LocalNetworks[i]
		l.Interface = shortened(l.Interface, 64)
		if l.Interface == "" {
			return Invalid("a local network has no interface")
		}
		var err error
		if l.Subnet, err = prefix(l.Subnet); err != nil {
			return err
		}
	}
	if s.NewSwarm != nil {
		if s.NewSwarm.State.IsZero() {
			return Invalid("newSwarm has no state")
		}
		s.NewSwarm.Problem = oneLine(s.NewSwarm.Problem, maxContainerProblem)
	}
	return nil
}

// everything reports whether a report has all that is needed to know what a machine uses.
func everything(r apigen.AgentContainerReport) bool {
	s := r.Subnets
	if s.Networks == nil || s.LocalNetworks == nil {
		return false
	}
	if s.SwarmState == nil {
		return r.Docker == nil && len(s.Networks) == 0 // a machine without Docker
	}
	return *s.SwarmState != swarmActive || s.SwarmRange != nil || r.Docker != nil && r.Docker.Swarm == apigen.DockerSwarmWorker
}

// takeSubnets takes over what a report says of the subnets, also while Docker is silent. What could not be read stays as it was
// last known. was is the row from before this report.
func (n *Nodes) takeSubnets(ctx context.Context, w *work, was store.DockerAgent, r apigen.AgentContainerReport) error {
	node, s := was.NodeID, r.Subnets
	tell := func(nodes ...string) error {
		for _, id := range nodes {
			if err := w.PutUntold(ctx, store.PutUntoldParams{NodeID: id, Change: string(changeReport), Hurry: false}); err != nil {
				return err
			}
		}
		return nil
	}
	if s == nil { // an agent from before, as after a way back: what another one said is not true for ever
		if gone, err := w.DeleteNodeSubnets(ctx, node); err != nil || gone == 0 {
			return err
		}
		return tell(node)
	}
	before, err := w.GetNodeSubnets(ctx, node)
	known := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	to := store.PutNodeSubnetsParams{NodeID: node, SwarmState: s.SwarmState, Networks: before.Networks, LocalNetworks: before.LocalNetworks, Complete: everything(r)}
	if !to.Complete {
		if s.SwarmState == nil {
			to.SwarmState = before.SwarmState
		}
		if to.CompleteAt = before.CompleteAt; before.Complete {
			to.CompleteAt = was.ReportedAt
		}
	}
	oldNetworks, oldLocal, err := subnetsOf(before)
	if err != nil {
		return err
	}
	changed := !known || before.Complete != to.Complete || !same(before.SwarmState, to.SwarmState)
	if s.Networks != nil && (before.Networks == nil || !reflect.DeepEqual(oldNetworks, s.Networks)) {
		changed = true
		if to.Networks, err = json.Marshal(s.Networks); err != nil {
			return err
		}
	}
	if s.LocalNetworks != nil && (before.LocalNetworks == nil || !reflect.DeepEqual(oldLocal, s.LocalNetworks)) {
		changed = true
		if to.LocalNetworks, err = json.Marshal(s.LocalNetworks); err != nil {
			return err
		}
	}
	if changed {
		if err := w.PutNodeSubnets(ctx, to); err != nil {
			return err
		}
		if err := tell(node); err != nil {
			return err
		}
	}
	if s.SwarmRange != nil && r.Docker != nil && r.Docker.Swarm == apigen.DockerSwarmManager && r.Swarm != nil {
		set, err := w.SetSwarmRange(ctx, store.SetSwarmRangeParams{ID: r.Swarm.ID, Subnets: s.SwarmRange.Subnets, NetworkSize: s.SwarmRange.NetworkSize})
		if err != nil {
			return err
		}
		if set > 0 { // every node of the swarm shows it
			machines, err := w.ListSwarmNodes(ctx, &r.Swarm.ID)
			if err != nil {
				return err
			}
			for _, m := range machines {
				if m.NodeID != nil {
					if err := tell(*m.NodeID); err != nil {
						return err
					}
				}
			}
		}
	}
	if s.NewSwarm == nil {
		return nil
	}
	return n.takeSwitch(ctx, w, node, *s.NewSwarm)
}

// subnetsOf are the lists of a row, empty where nothing is known.
func subnetsOf(row store.NodeSubnet) (networks []apigen.DockerNetwork, local []apigen.LocalNetwork, err error) {
	networks, local = []apigen.DockerNetwork{}, []apigen.LocalNetwork{}
	if row.Networks != nil {
		err = json.Unmarshal(row.Networks, &networks)
	}
	if err == nil && row.LocalNetworks != nil {
		err = json.Unmarshal(row.LocalNetworks, &local)
	}
	return networks, local, err
}

// How long a switch may take. The agent waits for its list all the time, tries a request only in the first 2 minutes, and
// needs seconds.
const (
	takenUpWithin = 3 * time.Minute
	doneWithin    = 10 * time.Minute
)

// open reports whether a switch has not ended.
func open(s store.SwarmSwitch) bool {
	return s.State == apigen.SwarmSwitchStateRequested.String() || s.State == apigen.SwarmSwitchStateRunning.String()
}

// takeSwitch moves the last switch of a node on. The agent knows better than whoever ended it here for taking too long. What it
// says of another one is old.
func (n *Nodes) takeSwitch(ctx context.Context, w *work, node string, said apigen.ReportedNewSwarm) error {
	row, err := w.GetSwarmSwitch(ctx, node)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && row.ID != said.ID {
		return nil
	}
	if err != nil {
		return err
	}
	failed := apigen.SwarmSwitchStateFailed.String()
	switch said.State {
	case apigen.NewSwarmStateRunning:
		if row.State != apigen.SwarmSwitchStateRequested.String() {
			return nil
		}
		if err := w.SetSwarmSwitchRunning(ctx, store.SetSwarmSwitchRunningParams{NodeID: node, Now: n.now()}); err != nil {
			return err
		}
		return tellSwitch(ctx, w, node)
	case apigen.NewSwarmStateDone:
		if open(row) || row.State == failed {
			return n.endSwitch(ctx, w, row, apigen.SwarmSwitchStateDone, "")
		}
	case apigen.NewSwarmStateFailed:
		problem := deref(said.Problem)
		if problem == "" {
			problem = "the agent of the node gave no reason"
		}
		if open(row) || row.State == failed && deref(row.Problem) != problem {
			return n.endSwitch(ctx, w, row, apigen.SwarmSwitchStateFailed, problem)
		}
	}
	return nil
}

// tellSwitch tells of the progress of a switch. Somebody waits for it, and there are at most three for each request.
func tellSwitch(ctx context.Context, w *work, node string) error {
	return w.PutUntold(ctx, store.PutUntoldParams{NodeID: node, Change: string(changeReport), Hurry: true})
}

func (n *Nodes) endSwitch(ctx context.Context, w *work, row store.SwarmSwitch, state apigen.SwarmSwitchState, problem string) error {
	if err := w.EndSwarmSwitch(ctx, store.EndSwarmSwitchParams{NodeID: row.NodeID, State: state.String(), Problem: orNil(problem), Now: n.now()}); err != nil {
		return err
	}
	n.Log.InfoContext(ctx, "the switch of a node to a swarm of its own has ended", "node", row.NodeID, "switch", row.ID, "subnet", row.Subnet, "state", state,
		"problem", problem, "by", row.RequestedBy)
	if open(row) { // it leaves the wanted list
		if _, err := w.change(ctx, row.NodeID); err != nil {
			return err
		}
	}
	return tellSwitch(ctx, w, row.NodeID)
}

// tendSwitches ends the switches that nobody will end any more.
func (n *Nodes) tendSwitches(ctx context.Context, w *work) error {
	rows, err := w.ListSwarmSwitches(ctx)
	if err != nil {
		return err
	}
	now := n.now()
	for _, row := range rows {
		problem := ""
		switch {
		case row.State == apigen.SwarmSwitchStateRequested.String() && now.Sub(row.RequestedAt) > takenUpWithin:
			problem = "the agent of the node did not take it up"
		case row.State == apigen.SwarmSwitchStateRunning.String() && now.Sub(*row.RunningAt) > doneWithin:
			problem = "the agent of the node began, and did not say how it ended"
		default:
			continue
		}
		if err := n.endSwitch(ctx, w, row, apigen.SwarmSwitchStateFailed, problem); err != nil {
			return err
		}
	}
	return nil
}
