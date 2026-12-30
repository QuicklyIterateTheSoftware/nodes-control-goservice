package nodes

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	// platformLabels is what the labels begin with that the live facts of a service may have.
	platformLabels = "qits.platform.deployments."
	maxLive        = 16 << 10 // bytes of JSON, for one service
	// abilityLive is of an agent that reports live facts.
	abilityLive = "live"
)

// cleanLive gives nil, which is not known, for what breaks a rule: a part of it would look like the whole.
func cleanLive(l *apigen.ServiceLive) *apigen.ServiceLive {
	if l == nil || l.Labels == nil || l.Ports == nil || l.Networks == nil || l.Dns == nil || l.Replicas != nil && *l.Replicas < 0 {
		return nil
	}
	for name := range l.Labels {
		if !strings.HasPrefix(name, platformLabels) {
			return nil
		}
	}
	port := func(n int32) bool { return n >= 1 && n <= 65535 }
	if slices.ContainsFunc(l.Ports, func(p apigen.ServiceLivePort) bool {
		return !port(p.Target) || p.Published != nil && !port(*p.Published) || p.Protocol.IsZero() || p.Mode.IsZero()
	}) {
		return nil
	}
	if slices.ContainsFunc(l.Mounts, func(m apigen.ServiceLiveMount) bool {
		return m.Type.IsZero() || len(m.Source) > maxPath || len(m.Target) > maxPath
	}) {
		return nil
	}
	out := *l
	out.UpdatedAt = moment(l.UpdatedAt)
	if raw, err := json.Marshal(out); err != nil || len(raw) > maxLive {
		return nil
	}
	return &out
}

func liveRow(l *apigen.ServiceLive) ([]byte, error) {
	if l == nil {
		return nil, nil
	}
	return json.Marshal(l)
}

func viewLive(row []byte) (out *apigen.ServiceLive, err error) {
	if row == nil {
		return nil, nil
	}
	return out, json.Unmarshal(row, &out)
}

// setLive notes how old the live facts of a swarm are, when it is the acting manager that reports.
func (n *Nodes) setLive(ctx context.Context, q *store.Queries, node string, facts apigen.ReportedSwarm) error {
	var at *time.Time
	if slices.Contains(facts.Abilities, abilityLive) {
		now := n.now()
		at = &now
	}
	return q.SetSwarmLive(ctx, store.SetSwarmLiveParams{ID: facts.ID, LiveAt: at, Node: node})
}

// neededNetworks are the names and IDs of the networks that something here needs in a swarm, so that its agent does not remove them: that of a definition, also of a version before, that of the
// request of a container on any of its machines, that of a share, wherever its node is, and that of any container on another machine of the swarm. keep is true when at least one other machine
// of the swarm cannot be asked, so the acting manager must keep all networks until it can.
func neededNetworks(ctx context.Context, q *store.Queries, swarm, actingNode string, now time.Time) (networks []string, keep bool, err error) {
	out := []string{}
	of := func(d apigen.ServiceDefinition) {
		for _, n := range d.Networks {
			out = append(out, n.Name)
		}
		if d.Dns != nil && d.Dns.Resolver != nil {
			out = append(out, d.Dns.Resolver.Network)
		}
	}
	services, err := q.ListServicesOf(ctx, swarm)
	if err != nil {
		return nil, false, err
	}
	here := map[string]bool{}
	for _, s := range services {
		here[s.ID] = true
		d, err := definitionOf(s)
		if err != nil {
			return nil, false, err
		}
		if d != nil {
			of(*d)
		}
	}
	versions, err := q.ListServiceVersions(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	for _, v := range versions {
		if !here[v.ServiceID] {
			continue
		}
		var d apigen.ServiceDefinition
		if err := json.Unmarshal(v.Spec, &d); err != nil {
			return nil, false, err
		}
		of(d)
	}
	containers, err := q.ListContainersInSwarm(ctx, swarm)
	if err != nil {
		return nil, false, err
	}
	for _, c := range containers {
		r, err := requestOf(c)
		if err != nil {
			return nil, false, err
		}
		if r.Network != "" {
			out = append(out, r.Network)
		}
	}
	shares, err := q.ListShares(ctx)
	if err != nil {
		return nil, false, err
	}
	for _, s := range shares {
		if s.Network != "" {
			out = append(out, s.Network)
		}
	}
	nodes, err := q.ListSwarmNodeNetworks(ctx, swarm)
	if err != nil {
		return nil, false, err
	}
	nodes = slices.CompactFunc(nodes, func(a, b store.ListSwarmNodeNetworksRow) bool { return a.ID == b.ID })
	for _, m := range nodes {
		if m.NodeID != nil && *m.NodeID == actingNode {
			continue
		}
		if m.NodeID == nil || m.DockerVersion == nil || !fresh(m.ReportedAt, now) || m.ContainerNetworks == nil {
			keep = true
			continue
		}
		out = append(out, m.ContainerNetworks...)
	}
	slices.Sort(out)
	return slices.Compact(out), keep, nil
}
