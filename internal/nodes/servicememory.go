package nodes

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// Swarm services count against the allotment of the service that they are of, as permanent containers do (nodes-75). They count nowhere else: what is free on a node is measured, and their
// tasks are in that already. docs/contract.md, section 16.10, has the rules.

// codeNoLimit is not no-space: no wait helps.
const codeNoLimit = "no-memory-limit"

// CoreServices are the swarm services without which nobody could repair anything. Their memory is never a reason to refuse them.
type CoreServices struct {
	// Owner is the only service whose services count as such: without it anybody could take one of the names, in another swarm.
	Owner string
	Names []string
}

func (c CoreServices) has(owner, name string) bool {
	return owner != "" && owner == c.Owner && slices.Contains(c.Names, name)
}

// serviceLoad is how much memory a swarm service takes on each node.
type serviceLoad struct {
	id, owner string
	bytes     int64            // for one task, 0 without a limit
	tasks     map[string]int64 // by node
	// What a request for it may have without a question: so many tasks with so much memory each. No tasks: it takes none now.
	mayBytes     int64
	mayUnlimited bool
	mayTasks     int32
}

// swarmPlaces is where Swarm may start the tasks of a service.
type swarmPlaces struct {
	machines []store.ListSwarmNodesRow
	acting   map[string]*string  // by swarm
	data     map[string][]string // by service: the machines that have its volumes
}

func readPlaces(ctx context.Context, q *store.Queries) (out swarmPlaces, err error) {
	if out.machines, err = swarmNodes(ctx, q, nil); err != nil {
		return out, err
	}
	if out.data, _, err = dataNodes(ctx, q); err != nil {
		return out, err
	}
	swarms, err := q.ListSwarms(ctx)
	out.acting = map[string]*string{}
	for _, s := range swarms {
		out.acting[s.ID] = s.ActingNode
	}
	return out, err
}

// nodeOf is the node here that a machine of a swarm is, "" for none.
func (p swarmPlaces) nodeOf(swarm, machine string) string {
	for _, m := range p.machines {
		if m.SwarmID == swarm && m.ID == machine {
			return deref(m.NodeID)
		}
	}
	return ""
}

// candidates are the nodes of the machines on which new tasks of a service can start, "" for a machine that is no node here. One with a volume or a bind stays on one machine, and its agent
// chooses that in this order (place in internal/agent/containers/services/deploy.go). Without, Swarm takes any that is there.
func (p swarmPlaces) candidates(swarm string, hasData bool, runsOn []string, node string, data []string) []string {
	if hasData {
		switch {
		case len(runsOn) == 1:
			return runsOn
		case node != "":
			return []string{p.nodeOf(swarm, node)}
		case len(data) == 0:
			return []string{deref(p.acting[swarm])}
		}
		out := []string{}
		for _, machine := range data {
			out = append(out, p.nodeOf(swarm, machine))
		}
		return out
	}
	var there, all []string
	for _, m := range p.machines {
		if m.SwarmID != swarm {
			continue
		}
		all = append(all, deref(m.NodeID))
		if m.State == "ready" && m.Availability == "active" {
			there = append(there, deref(m.NodeID))
		}
	}
	if len(there) == 0 {
		return all // it starts when one of them is back
	}
	return there
}

// spread is how many of the tasks of a service one of its machines gets: Swarm gives the next one to that with the fewest.
func spread(tasks int32, machines int) int64 {
	return (int64(tasks) + int64(machines) - 1) / int64(machines)
}

// located are the tasks that Swarm wants, by machine, and how many different ones that is. While an update starts the new copy first there are two of one task: on one machine they count once.
func located(raw []byte) (byMachine map[string]int64, tasks int64, err error) {
	byMachine = map[string]int64{}
	if raw == nil {
		return byMachine, 0, nil
	}
	var list []apigen.ReportedTask
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, 0, err
	}
	type place struct {
		machine string
		slot    int32
	}
	seen, slots := map[place]bool{}, map[int32]bool{}
	for _, t := range list {
		at := place{deref(t.NodeID), t.Slot}
		if at.machine == "" || t.Wanted != "running" && t.Wanted != "ready" || seen[at] {
			continue
		}
		seen[at], slots[t.Slot] = true, true
		byMachine[at.machine]++
	}
	return byMachine, int64(len(slots)), nil
}

// readServiceLoads are the swarm services here with what they take.
func readServiceLoads(ctx context.Context, q *store.Queries) ([]serviceLoad, error) {
	rows, err := q.ListServiceLoads(ctx)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	places, err := readPlaces(ctx, q)
	if err != nil {
		return nil, err
	}
	out := make([]serviceLoad, 0, len(rows))
	for _, r := range rows {
		l, err := places.load(r)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, nil
}

func (p swarmPlaces) load(r store.ListServiceLoadsRow) (out serviceLoad, _ error) {
	out = serviceLoad{id: r.ID, owner: deref(r.Owner), tasks: map[string]int64{}}
	byMachine, found, err := located(r.Tasks)
	if err != nil {
		return out, err
	}
	for machine, tasks := range byMachine {
		if node := p.nodeOf(r.SwarmID, machine); node != "" {
			out.tasks[node] += tasks
		}
	}
	there := r.State != nil && *r.State != apigen.ReportedServiceStateGone.String()
	pending := r.Outcome != nil && *r.Outcome == apigen.ServiceOutcomePending.String()
	defined, before, docker := int64(r.MemoryMb)*mib, int64(r.BeforeMemoryMb)*mib, int64(or(r.DockerMemoryBytes, 0))

	// Which definition runs is only known once there is a result. Until then the larger one counts, and Swarm may put the one before back.
	tasks := or(r.Replicas, 0)
	switch {
	case r.SpecHealthy:
		out.bytes = max(defined, docker)
		if pending {
			tasks = max(tasks, or(r.DockerReplicas, 0))
		}
	case pending:
		out.bytes, tasks = max(defined, docker, before), max(tasks, or(r.DockerReplicas, 0))
	case there && r.DockerMemoryBytes != nil: // the last definition failed or was rolled back
		out.bytes, tasks = docker, or(r.DockerReplicas, 0)
	default:
		out.bytes = max(defined, before)
	}

	// One that never ran and that Swarm does not have takes nothing. One that is missing though it ran keeps its place: it is made again.
	if ran := r.SpecHealthy || r.HasBefore || r.Taken; r.Wanted != apigen.ServiceWantedRunning.String() || !there && !pending && !ran {
		return out, nil
	}
	out.mayTasks, out.mayBytes, out.mayUnlimited = tasks, out.bytes, out.bytes == 0
	if r.HasBefore && tasks > 0 {
		out.mayTasks, out.mayBytes = max(tasks, or(r.BeforeReplicas, 0)), max(out.bytes, before)
		out.mayUnlimited = out.mayUnlimited || before == 0
	}
	if r.Defined && tasks > 0 { // the last definition was let in once: after it failed, the next try has no more to ask for
		out.mayTasks, out.mayBytes = max(out.mayTasks, or(r.Replicas, 0)), max(out.mayBytes, defined)
		out.mayUnlimited = out.mayUnlimited || defined == 0
	}
	if r.IsGlobal || int64(tasks) <= found {
		return out, nil
	}
	runsOn := make([]string, 0, len(byMachine))
	for machine := range byMachine {
		runsOn = append(runsOn, p.nodeOf(r.SwarmID, machine))
	}
	nodes := p.candidates(r.SwarmID, r.HasData, runsOn, r.Node, p.data[r.ID])
	for _, node := range nodes {
		if node != "" {
			out.tasks[node] = max(out.tasks[node], spread(tasks, len(nodes)))
		}
	}
	return out, nil
}

// ofServices is what the swarm services of a service take on a node, without one of them, and how many of them have no limit.
func (s allotments) ofServices(node, service, without string) (sum int64, unlimited int32) {
	for _, l := range s.swarm {
		if l.owner != service || l.id == without || l.tasks[node] == 0 {
			continue
		}
		sum += l.tasks[node] * l.bytes
		if l.bytes == 0 {
			unlimited++
		}
	}
	return sum, unlimited
}

// askedService is a request for a swarm service, as far as its memory goes.
type askedService struct {
	id, owner, swarm, name string
	bytes                  int64 // for one task, 0 without a limit
	asIs                   bool  // the limit is the one that it has
	tasks                  int32
	hasData                bool
	node                   *string // its machine in the swarm
	volumes                []string
}

// serviceRoom is why the allotments refuse a request for a swarm service, nil when they do not. It is only asked for more than the service has or had before, and never for a core service, so
// that nothing that runs is held up.
func (n *Nodes) serviceRoom(ctx context.Context, w *work, r askedService) (*Refusal, error) {
	if r.owner == "" || r.tasks == 0 || n.Core.has(r.owner, r.name) {
		return nil, nil
	}
	rooms, err := w.ListRooms(ctx)
	if err != nil || !slices.ContainsFunc(rooms, func(room store.ListRoomsRow) bool { return room.AllotmentsApply }) {
		return nil, err
	}
	s, err := readAllotments(ctx, w.Queries, n.now())
	if err != nil {
		return nil, err
	}
	now := serviceLoad{}
	if i := slices.IndexFunc(s.swarm, func(l serviceLoad) bool { return l.id == r.id }); i >= 0 {
		now = s.swarm[i]
	} else if left, err := w.leftOf(ctx, r.id); err != nil || left != nil && there(*left) {
		return nil, err // an orphan that is requested again: it runs already
	}
	if r.tasks <= now.mayTasks && (r.asIs || now.mayUnlimited || r.bytes > 0 && r.bytes <= now.mayBytes) {
		return nil, nil
	}
	if r.asIs {
		r.bytes = now.bytes
	}
	all, err := w.ListLoads(ctx)
	if err != nil {
		return nil, err
	}
	places, err := readPlaces(ctx, w.Queries)
	if err != nil {
		return nil, err
	}
	var runsOn []string
	for node, tasks := range now.tasks {
		if tasks > 0 {
			runsOn = append(runsOn, node)
		}
	}
	data := places.data[r.id]
	if len(r.volumes) > 0 {
		if data, err = w.ListNodesWithVolumes(ctx, store.ListNodesWithVolumesParams{SwarmID: r.swarm, Names: r.volumes}); err != nil {
			return nil, err
		}
	}
	nodes := places.candidates(r.swarm, r.hasData, runsOn, deref(r.node), data)
	for _, node := range nodes {
		if node == "" {
			continue
		}
		if room := roomOf(rooms, node); room.AllotmentsApply {
			tasks := max(min(now.tasks[node], int64(r.tasks)), spread(r.tasks, len(nodes)))
			if no := s.refuse(room, all, r, tasks, now.tasks[node]*now.bytes); no != nil {
				return no, nil
			}
		}
	}
	return nil, nil
}

// refuse says why so many tasks of a service cannot be on a node, nil when they can. has is what it takes there now.
func (s allotments) refuse(room store.ListRoomsRow, all loads, r askedService, tasks, has int64) *Refusal {
	bytes := r.bytes
	if bytes == 0 {
		return &Refusal{Code: codeNoLimit, Node: room.ID, Message: fmt.Sprintf("the service %s has no memory limit, and needs one on the node %s, where the allotments decide what %s gets: set memoryMb",
			r.name, room.TargetName, r.owner)}
	}
	if tasks*bytes <= has {
		return nil
	}
	no := func(most int64, why string) *Refusal {
		return &Refusal{Code: codeNoSpace, Node: room.ID, Message: fmt.Sprintf("no space available: %d MiB were asked for on the node %s, for %d of the tasks of %s, and the most that %s can have there for it is %d MiB. %s",
			tasks*bytes/mib, room.TargetName, tasks, r.name, r.owner, most/mib, why)}
	}
	if _, has := s.percent[nodeService{room.ID, r.owner}]; !has {
		return no(0, "The service has no allotment on that node")
	}
	if room.MemoryTotalBytes == nil {
		return no(0, "The memory of that node was not measured yet, so nobody knows how much its allotment is")
	}
	allotted, _ := s.allotted(room, r.owner)
	used := s.used(room.ID, all, r.owner, "", r.id)
	if used+tasks*bytes <= allotted {
		return nil
	}
	return no(max(allotted-used, 0), fmt.Sprintf("Its allotment there is the reason: %d %%, which is %d MiB, and its other containers and services have %d MiB of it",
		s.percent[nodeService{room.ID, r.owner}], allotted/mib, used/mib))
}

// memoryLimitOf reads the memory limit out of an inspect document, 0 for none and nil when it does not say it.
func memoryLimitOf(document []byte) *int64 {
	var doc struct {
		Spec *struct {
			TaskTemplate *struct {
				Resources struct{ Limits struct{ MemoryBytes int64 } }
			}
		}
	}
	if json.Unmarshal(document, &doc) != nil || doc.Spec == nil || doc.Spec.TaskTemplate == nil || doc.Spec.TaskTemplate.Resources.Limits.MemoryBytes < 0 {
		return nil
	}
	return &doc.Spec.TaskTemplate.Resources.Limits.MemoryBytes
}

// scaleRoom is serviceRoom for another number of tasks of a service as it is.
func (n *Nodes) scaleRoom(ctx context.Context, w *work, s store.Service, tasks int32) (*Refusal, error) {
	asked := askedService{id: s.ID, owner: deref(s.Owner), swarm: s.SwarmID, name: deref(s.Name), bytes: 0, asIs: true, tasks: tasks, hasData: false, node: nil, volumes: s.VolumeNames}
	d, err := definitionOf(s)
	if err != nil {
		return nil, err
	}
	if d != nil {
		asked.hasData, asked.node = len(d.Volumes)+len(d.Binds) > 0, d.Node
	}
	return n.serviceRoom(ctx, w, asked)
}
