package nodes

import (
	"context"
	"encoding/base64"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// ErrUnknownSwarm is of a swarm that no manager has reported.
var ErrUnknownSwarm = refusal("unknown-swarm", "no such swarm: name it by its id in Docker, or by a node that is a manager in it")

// managerRole is Docker's word.
const managerRole = "manager"

// findSwarm finds a swarm by its id, or by the target of a node that is a manager in it.
func findSwarm(ctx context.Context, q *store.Queries, name string) (none store.Swarm, _ error) {
	s, err := q.GetSwarm(ctx, name)
	if err == nil || !errors.Is(err, pgx.ErrNoRows) {
		return s, err
	}
	node, err := find(ctx, q, name)
	if errors.Is(err, ErrUnknownNode) {
		return none, ErrUnknownSwarm
	}
	if err != nil {
		return none, err
	}
	managers, err := q.ListManagers(ctx, nil)
	if err != nil {
		return none, err
	}
	for _, m := range managers {
		if m.NodeID == node.ID {
			return q.GetSwarm(ctx, m.SwarmID)
		}
	}
	return none, ErrUnknownSwarm
}

// swarmOf is the swarm that a node is in, nil for none.
func swarmOf(ctx context.Context, q *store.Queries, node string) (*store.Swarm, error) {
	s, err := q.GetSwarmOf(ctx, node)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &s, err
}

// actsFor is the swarm whose services a node carries out, "" for none. A node that has left its swarm acts for nobody, even
// when there was no other to take its place.
func actsFor(ctx context.Context, q *store.Queries, node string) (string, error) {
	s, err := swarmOf(ctx, q, node)
	if err != nil || s == nil || deref(s.ActingNode) != node {
		return "", err
	}
	return s.ID, nil
}

func fresh(at *time.Time, now time.Time) bool { return at != nil && now.Sub(*at) <= dockerFresh }

// keepsActing is for how long the manager that acts for a swarm stays the one without a call. Its agent stops changing anything
// 2 minutes after the last list that it got, and that can come 50 s after the call for it. Only then may another one begin.
const keepsActing = 4 * time.Minute

// canAct reports whether a manager can carry out what is wanted. silent is how long it may be that it called.
func canAct(m store.ListManagersRow, now time.Time, silent time.Duration) bool {
	return m.LastCallAt != nil && now.Sub(*m.LastCallAt) <= silent && m.DockerVersion != nil && m.Swarm == apigen.DockerSwarmManager.String()
}

// whoActs is the manager that acts for a swarm from now on. Two must never do the same work, and one that has begun should
// finish it. So it stays the same as long as it can act, and also when nobody else can.
func whoActs(acting *string, managers []store.ListManagersRow, now time.Time) *string {
	for _, m := range managers {
		if m.NodeID == deref(acting) && canAct(m, now, keepsActing) {
			return acting
		}
	}
	for _, m := range managers { // the lowest id first
		if m.SwarmAnswers && canAct(m, now, dockerFresh) {
			return &m.NodeID
		}
	}
	return acting
}

// switchDue reports whether another manager has to act for the swarm of a node.
func (n *Nodes) switchDue(ctx context.Context, q *store.Queries, node string) (bool, error) {
	s, err := swarmOf(ctx, q, node)
	if err != nil || s == nil {
		return false, err
	}
	managers, err := q.ListManagers(ctx, &s.ID)
	return !same(whoActs(s.ActingNode, managers, n.now()), s.ActingNode), err
}

func (n *Nodes) decideFor(ctx context.Context, w *work, node string) error {
	s, err := swarmOf(ctx, w.Queries, node)
	if err != nil || s == nil {
		return err
	}
	return n.decideActing(ctx, w, s)
}

// decideActing has the right manager act for a swarm. s has it then.
func (n *Nodes) decideActing(ctx context.Context, w *work, s *store.Swarm) error {
	managers, err := w.ListManagers(ctx, &s.ID)
	if err != nil {
		return err
	}
	acting := whoActs(s.ActingNode, managers, n.now())
	if same(acting, s.ActingNode) {
		return nil
	}
	n.Log.InfoContext(ctx, "another manager acts for a swarm", "swarm", s.ID, "node", *acting, "before", orNone(s.ActingNode))
	revision, err := w.change(ctx, *acting)
	if err != nil {
		return err
	}
	if s.ActingNode != nil {
		if _, err := w.change(ctx, *s.ActingNode); err != nil { // it gets no services any more
			return err
		}
		now, err := swarmOf(ctx, w.Queries, *s.ActingNode)
		if err != nil {
			return err
		}
		if now == nil || now.ID == s.ID { // else what it has to remove is of the swarm that it is in now
			if err := w.MoveServiceRemovals(ctx, store.MoveServiceRemovalsParams{NewNode: *acting, OldNode: *s.ActingNode, Revision: revision}); err != nil {
				return err
			}
		}
	}
	// What was to go is confirmed only by a list that the new one was given.
	if err := w.TouchEndedServices(ctx, store.TouchEndedServicesParams{SwarmID: s.ID, ChangedRevision: revision}); err != nil {
		return err
	}
	// What it said of the services so far was left out, so the next report counts also when nothing in it is new.
	if err := w.ForgetReport(ctx, *acting); err != nil {
		return err
	}
	s.ActingNode = acting
	return w.SetActingNode(ctx, store.SetActingNodeParams{ID: s.ID, ActingNode: acting})
}

// tendSwarms decides who acts for each swarm without anybody asking, and forgets the swarms that no node is in any more.
func (n *Nodes) tendSwarms(ctx context.Context, w *work) error {
	swarms, err := w.ListSwarms(ctx)
	if err != nil {
		return err
	}
	for _, s := range swarms {
		if err := n.decideActing(ctx, w, &s); err != nil {
			return err
		}
		abandoned, err := w.IsAbandoned(ctx, s.ID)
		if err != nil {
			return err
		}
		if !abandoned {
			continue
		}
		// Nobody can confirm an end any more. A service that is still wanted stays, for its consumer to give up.
		if _, err := w.DeleteEndedServices(ctx, s.ID); err != nil {
			return err
		}
		gone, err := w.DeleteUnusedSwarm(ctx, s.ID)
		if err != nil {
			return err
		}
		if gone > 0 {
			n.Log.InfoContext(ctx, "a swarm is forgotten: no node is in it any more", "swarm", s.ID)
		}
	}
	return nil
}

// dataNodes are the machines that have all volumes of a service, by service.
func dataNodes(ctx context.Context, q *store.Queries) (byService, byManager map[string][]string, err error) {
	rows, err := q.ListDataNodes(ctx)
	byService, byManager = map[string][]string{}, map[string][]string{}
	for _, r := range rows {
		byService[r.ServiceID] = append(byService[r.ServiceID], r.Node)
		if r.ActingNode != nil {
			byManager[*r.ActingNode] = append(byManager[*r.ActingNode], r.ServiceID+" "+r.Node)
		}
	}
	return byService, byManager, err
}

// wantedServices are the services of the swarm that a node acts for, as its agent gets them.
func wantedServices(ctx context.Context, q *store.Queries, swarm, node string) ([]apigen.WantedService, error) {
	out := []apigen.WantedService{}
	if swarm == "" {
		return out, nil
	}
	services, err := q.ListServicesOf(ctx, swarm)
	if err != nil || len(services) == 0 {
		return out, err
	}
	results, err := q.ListPresentResults(ctx, nil)
	if err != nil {
		return nil, err
	}
	settled := map[string]bool{}
	for _, r := range results {
		settled[r.ServiceID] = r.Outcome != apigen.ServiceOutcomePending.String()
	}
	data, _, err := dataNodes(ctx, q)
	if err != nil {
		return nil, err
	}
	secrets, err := q.ListServiceSecretsOf(ctx, node)
	if err != nil {
		return nil, err
	}
	boxes := map[string]store.ServiceSecret{}
	for _, s := range secrets {
		boxes[s.ServiceID] = s
	}
	versions, err := q.ListServiceVersions(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, s := range services {
		v, err := wantedService(s)
		if err != nil {
			return nil, err
		}
		v.Settled, v.DataNodes = settled[s.ID], list(data[s.ID])
		if v.KeepSecrets, err = secretsBefore(versions, s.ID); err != nil {
			return nil, err
		}
		if box, ok := boxes[s.ID]; ok {
			text := base64.StdEncoding.EncodeToString(box.Sealed)
			v.Sealed, v.SealedFor = &text, &box.SealedFor
		}
		out = append(out, v)
	}
	return out, nil
}

// wantedService is a service without what comes from other tables.
func wantedService(s store.Service) (none apigen.WantedService, _ error) {
	operation, err := apigen.ParseServiceOperation(s.Operation)
	if err != nil {
		return none, err
	}
	wanted, err := apigen.ParseServiceWanted(s.Wanted)
	if err != nil {
		return none, err
	}
	definition, err := definitionOf(s)
	return apigen.WantedService{ID: s.ID, Generation: s.Generation, Operation: operation, Wanted: wanted, Consumer: s.Consumer, Name: s.Name,
		Application: s.Application, Replicas: s.Replicas, Settled: false, Begun: s.Begun, Recreate: s.SpecHealthy, DataNodes: []string{},
		Definition: definition, SecretNames: s.SecretNames, Sealed: nil, SealedFor: nil}, err
}

// swarmAway reports whether no manager of a swarm has called for a minute, and when the last one did.
func swarmAway(managers []store.ListManagersRow, swarm string, now time.Time) (away bool, last *time.Time) {
	away = true
	for _, m := range managers {
		if m.SwarmID != swarm {
			continue
		}
		away = away && !fresh(m.LastCallAt, now)
		if m.LastCallAt != nil && (last == nil || m.LastCallAt.After(*last)) {
			last = m.LastCallAt
		}
	}
	return away, last
}

func swarmNodeView(id, hostname, role, state, availability string, node *apigen.NodeRef) apigen.SwarmNode {
	return apigen.SwarmNode{ID: id, Hostname: hostname, Role: role, State: state, Availability: availability, Node: node}
}

// swarmNodes are the machines of one swarm, or of all with nil. A machine that two nodes claim to be, as after another join
// of the same one, is the first.
func swarmNodes(ctx context.Context, q *store.Queries, swarm *string) ([]store.ListSwarmNodesRow, error) {
	rows, err := q.ListSwarmNodes(ctx, swarm)
	return slices.CompactFunc(rows, func(a, b store.ListSwarmNodesRow) bool { return a.SwarmID == b.SwarmID && a.ID == b.ID }), err
}

func refOf(row store.ListSwarmNodesRow) *apigen.NodeRef {
	if row.NodeID == nil || row.TargetName == nil {
		return nil
	}
	return &apigen.NodeRef{ID: *row.NodeID, Target: *row.TargetName}
}

// Swarms are the swarms that the nodes are in.
func (n *Nodes) Swarms(ctx context.Context) ([]apigen.Swarm, error) {
	out := []apigen.Swarm{}
	err := n.read(ctx, func(q *store.Queries) error {
		swarms, err := q.ListSwarms(ctx)
		if err != nil {
			return err
		}
		refs, err := references(ctx, q)
		if err != nil {
			return err
		}
		machines, err := swarmNodes(ctx, q, nil)
		if err != nil {
			return err
		}
		managers, err := q.ListManagers(ctx, nil)
		if err != nil {
			return err
		}
		unmanaged, err := q.ListUnmanagedServices(ctx, nil)
		if err != nil {
			return err
		}
		agents, err := q.ListDockerAgents(ctx)
		if err != nil {
			return err
		}
		for _, s := range swarms {
			v := apigen.Swarm{ID: s.ID, ActingManager: nil, Away: false, Managers: s.Managers, Nodes: []apigen.SwarmNode{}, UpstreamDns: []string{},
				Unmanaged: []apigen.UnmanagedService{}, Abilities: []string{}}
			v.Away, _ = swarmAway(managers, s.ID, n.now())
			if s.ActingNode != nil {
				ref := refs[*s.ActingNode]
				v.ActingManager = &ref
				if i := slices.IndexFunc(agents, func(a store.DockerAgent) bool { return a.NodeID == *s.ActingNode }); i >= 0 {
					v.UpstreamDns, v.Abilities = agents[i].UpstreamDns, agents[i].ServiceAbilities
				}
			}
			for _, m := range machines {
				if m.SwarmID == s.ID {
					v.Nodes = append(v.Nodes, swarmNodeView(m.ID, m.Hostname, m.Role, m.State, m.Availability, refOf(m)))
				}
			}
			for _, u := range unmanaged {
				if u.SwarmID == s.ID {
					v.Unmanaged = append(v.Unmanaged, apigen.UnmanagedService{Name: u.Name, Application: u.Application, Image: u.Image})
				}
			}
			out = append(out, v)
		}
		return nil
	})
	return out, err
}

// SwarmVolumeNodes are the machines of a swarm that have a volume of this name.
func (n *Nodes) SwarmVolumeNodes(ctx context.Context, swarm, volume string) ([]apigen.SwarmNode, error) {
	if volume == "" {
		return nil, Invalid("name is missing: that of the volume in Docker")
	}
	out := []apigen.SwarmNode{}
	err := n.read(ctx, func(q *store.Queries) error {
		s, err := findSwarm(ctx, q, swarm)
		if err != nil {
			return err
		}
		machines, err := swarmNodes(ctx, q, &s.ID)
		if err != nil {
			return err
		}
		have, err := q.ListNodesWithVolume(ctx, store.ListNodesWithVolumeParams{SwarmID: s.ID, Name: volume})
		for _, m := range machines {
			if slices.ContainsFunc(have, func(h store.SwarmNode) bool { return h.ID == m.ID }) {
				out = append(out, swarmNodeView(m.ID, m.Hostname, m.Role, m.State, m.Availability, refOf(m)))
			}
		}
		return err
	})
	return out, err
}

// lostService is one that a swarm has with a label of ours, and that nobody has requested.
type lostService struct {
	store.ReportedService
	node string
}

func lostServices(ctx context.Context, q *store.Queries) ([]lostService, error) {
	services, err := q.ListServices(ctx, nil)
	if err != nil {
		return nil, err
	}
	swarms, err := q.ListSwarms(ctx)
	if err != nil {
		return nil, err
	}
	acting := map[string]string{}
	for _, s := range swarms {
		acting[s.ID] = deref(s.ActingNode)
	}
	reported, err := q.ListReportedServices(ctx, nil)
	var out []lostService
	for _, r := range reported {
		known := slices.ContainsFunc(services, func(s store.Service) bool { return s.ID == r.ID && s.SwarmID == r.SwarmID })
		if !known && there(r) && acting[r.SwarmID] != "" {
			out = append(out, lostService{r, acting[r.SwarmID]})
		}
	}
	return out, err
}
