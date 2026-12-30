package nodes

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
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
	id, swarm, name, owner string
	tasks                  map[string]int64 // by node
	bytes                  map[string]int64 // by node, all tasks there together. 0 without a limit
}

// size is a number of tasks with the memory limit of each, 0 for none. A request is always compared with both together.
type size struct {
	tasks int32
	bytes int64
}

func (s size) holds(asked size) bool {
	return asked.tasks <= s.tasks && (s.bytes == 0 && asked.bytes == 0 || asked.bytes > 0 && asked.bytes <= s.bytes)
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
	out = serviceLoad{id: r.ID, swarm: r.SwarmID, name: deref(r.Name), owner: deref(r.Owner), tasks: map[string]int64{}, bytes: map[string]int64{}}
	byMachine, found, err := located(r.Tasks)
	if err != nil {
		return out, err
	}
	here, runsOn := map[string]int64{}, []string{}
	for machine, tasks := range byMachine {
		node := p.nodeOf(r.SwarmID, machine)
		if runsOn = append(runsOn, node); node != "" {
			here[node] += tasks
		}
	}
	// add counts what one version takes. Of two, that counts on a node which takes more there: until there is a result, Swarm may put the one before back.
	add := func(v size, most int64) {
		tasks := map[string]int64{}
		for node, has := range here {
			tasks[node] = min(has, most)
		}
		if !r.IsGlobal && int64(v.tasks) > found && r.Wanted == apigen.ServiceWantedRunning.String() {
			nodes := p.candidates(r.SwarmID, r.HasData, runsOn, r.Node, p.data[r.ID])
			for _, node := range nodes {
				if node != "" {
					tasks[node] = max(tasks[node], spread(v.tasks, len(nodes)))
				}
			}
		}
		for node, n := range tasks {
			if n > 0 {
				out.tasks[node], out.bytes[node] = max(out.tasks[node], n), max(out.bytes[node], n*v.bytes)
			}
		}
	}
	runs, most := running(r), int64(math.MaxInt64)
	if isPending(r) && !r.SpecHealthy && r.RanReplicas != nil {
		most = int64(runs.tasks) // the others are of the new version already
	}
	add(runs, most)
	if isPending(r) {
		tasks := tasksOf(r)
		add(size{tasks, limitOf(r)}, int64(tasks))
	}
	return out, nil
}

func isPending(r store.ListServiceLoadsRow) bool {
	return r.Outcome != nil && *r.Outcome == apigen.ServiceOutcomePending.String()
}

func inSwarm(r store.ListServiceLoadsRow) bool {
	return r.State != nil && *r.State != apigen.ReportedServiceStateGone.String()
}

// ran is false for one that nobody ever saw healthy.
func ran(r store.ListServiceLoadsRow) bool { return r.SpecHealthy || r.HasBefore || r.Taken }

// limitOf is the memory limit that a task gets when it is started now: a restart or a scale after a definition that failed starts what Docker has.
func limitOf(r store.ListServiceLoadsRow) int64 {
	defined := int64(r.MemoryMb) * mib
	switch {
	case r.SpecHealthy && r.DockerFresh:
		return max(defined, or(r.DockerMemoryBytes, 0)) // somebody may have given it more with Docker
	case r.SpecHealthy, isPending(r) && r.Defines:
		return defined
	}
	return limitBefore(r)
}

// limitBefore is the one of the version that ran before a definition that is not healthy.
func limitBefore(r store.ListServiceLoadsRow) int64 {
	switch {
	case !isPending(r) && inSwarm(r) && r.DockerFresh && r.DockerMemoryBytes != nil:
		return *r.DockerMemoryBytes // it failed or was rolled back: Docker says what is there
	case r.RanMemoryBytes != nil:
		return *r.RanMemoryBytes
	case r.DockerMemoryBytes != nil:
		return *r.DockerMemoryBytes
	}
	return int64(r.MemoryMb) * mib
}

// tasksOf is how many tasks a service is to have. After a definition that failed there are as many as before it, and a restart leaves that as it is.
func tasksOf(r store.ListServiceLoadsRow) int32 {
	switch {
	case !r.Defined, r.SpecHealthy, r.Operation == apigen.ServiceOperationScale.String(), isPending(r) && r.Defines:
		return or(r.Replicas, 0)
	case inSwarm(r):
		return or(r.DockerReplicas, 0)
	}
	return or(r.RanReplicas, or(r.Replicas, 0))
}

// running is what is there of a service, without what is only requested. One that is missing though it ran keeps its place, as it is made again.
func running(r store.ListServiceLoadsRow) size {
	bytes := limitBefore(r)
	if r.SpecHealthy {
		bytes = limitOf(r)
	}
	switch {
	case isPending(r) && !r.SpecHealthy && r.RanReplicas != nil:
		return size{*r.RanReplicas, bytes} // Docker has the number of the new version
	case !isPending(r) && (r.SpecHealthy || !inSwarm(r) && ran(r)):
		return size{tasksOf(r), bytes}
	case !inSwarm(r):
		return size{0, bytes}
	}
	return size{or(r.DockerReplicas, 0), bytes}
}

// hasNoLimit reports whether a service has none now. A definition that failed is not the present one: what ran before is.
func hasNoLimit(r store.ListServiceLoadsRow) bool {
	switch {
	case r.SpecHealthy, isPending(r) && r.Defines:
		return r.MemoryMb == 0
	}
	return limitBefore(r) == 0
}

// had are the sizes that a service may always have again: what it runs with, what was accepted last, also when that failed, and what it ran healthy with before.
// noLimit: it has no memory limit and never ran with one, so that its first one may be any.
func (w *work) had(ctx context.Context, r store.ListServiceLoadsRow) (out []size, noLimit bool, _ error) {
	if r.Wanted != apigen.ServiceWantedRunning.String() || !inSwarm(r) && !isPending(r) && !ran(r) {
		return nil, hasNoLimit(r), nil
	}
	defined := int64(r.MemoryMb) * mib
	if r.Defined {
		out = append(out, size{or(r.AskedReplicas, 0), defined})
	}
	if r.SpecHealthy {
		out = append(out, size{or(r.Replicas, 0), defined})
	}
	if !isPending(r) {
		out = append(out, running(r))
	}
	before, err := w.ListWhatRan(ctx, r.ID)
	noLimit = hasNoLimit(r)
	for _, v := range before {
		out = append(out, size{v.Replicas, v.MemoryBytes})
		noLimit = noLimit && v.MemoryBytes == 0
	}
	return out, noLimit, err
}

// ofServices is what the swarm services of a service take on a node, without one of them, and how many of them have no limit.
func (s allotments) ofServices(node, service, without string) (sum int64, unlimited int32) {
	for _, l := range s.swarm {
		if l.owner != service || l.id == without || l.tasks[node] == 0 {
			continue
		}
		sum += l.bytes[node]
		if l.bytes[node] == 0 {
			unlimited++
		}
	}
	return sum, unlimited
}

// askedService is a request for a swarm service, as far as its memory goes.
type askedService struct {
	id, owner, swarm, name string // no id: one that is not there yet
	size                   size
	asIs                   bool // the limit is the one that it has
	hasData                bool
	node                   *string // its machine in the swarm
	volumes                []string
	replaces               []string // the names of services of the swarm that go before it comes
}

// askedOf is the request that a definition is.
func askedOf(id, owner, swarm string, d apigen.ServiceDefinition) askedService {
	return askedService{id: id, owner: owner, swarm: swarm, name: d.Name, size: size{d.Replicas, int64(or(d.MemoryMb, 0)) * mib}, asIs: false, hasData: len(d.Volumes)+len(d.Binds)+len(d.Directories) > 0,
		node: d.Node, volumes: volumesOf(d), replaces: nil}
}

// serviceRoom is why the allotments refuse a request for a swarm service, nil when they do not. It is only asked for more than the service has or had before, and never for a core service, so
// that nothing that runs is held up.
func (n *Nodes) serviceRoom(ctx context.Context, w *work, r askedService) (*Refusal, error) {
	if r.owner == "" || r.size.tasks == 0 || n.Core.has(r.owner, r.name) {
		return nil, nil
	}
	rooms, err := w.ListRooms(ctx)
	if err != nil || !slices.ContainsFunc(rooms, func(room store.ListRoomsRow) bool { return room.AllotmentsApply }) {
		return nil, err
	}
	s, err := readPercents(ctx, w.Queries, n.now())
	if err != nil {
		return nil, err
	}
	rows, err := w.ListServiceLoads(ctx)
	if err != nil {
		return nil, err
	}
	places, err := readPlaces(ctx, w.Queries)
	if err != nil {
		return nil, err
	}
	now, may, noLimit, known := serviceLoad{}, []size(nil), false, false
	for _, row := range rows {
		l, err := places.load(row)
		if err != nil {
			return nil, err
		}
		if l.id != r.id {
			if l.swarm != r.swarm || !slices.Contains(r.replaces, l.name) {
				s.swarm = append(s.swarm, l)
			}
			continue
		}
		if now, known = l, true; r.asIs {
			r.size.bytes = limitOf(row)
		}
		if may, noLimit, err = w.had(ctx, row); err != nil {
			return nil, err
		}
	}
	if !known && r.id != "" {
		if may, noLimit, err = w.orphanHas(ctx, r.id); err != nil {
			return nil, err
		}
	}
	if slices.ContainsFunc(may, func(had size) bool { return had.holds(r.size) || noLimit && r.size.tasks <= had.tasks }) {
		return nil, nil
	}
	all, err := w.ListLoads(ctx)
	if err != nil {
		return nil, err
	}
	var runsOn []string
	for node := range now.tasks {
		runsOn = append(runsOn, node)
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
			tasks := max(min(now.tasks[node], int64(r.size.tasks)), spread(r.size.tasks, len(nodes)))
			if no := s.refuse(room, all, r, tasks, now.bytes[node]); no != nil {
				return no, nil
			}
		}
	}
	return nil, nil
}

// orphanHas is what a service that is unknown here has in Docker: it runs already, so it may be requested again as it is. While its limit is not known it counts as one without.
func (w *work) orphanHas(ctx context.Context, id string) (may []size, noLimit bool, _ error) {
	left, err := w.leftOf(ctx, id)
	if err != nil || left == nil || !there(*left) {
		return nil, false, err
	}
	bytes, err := w.GetReportedMemory(ctx, store.GetReportedMemoryParams{SwarmID: left.SwarmID, ID: id})
	return []size{{left.Replicas, or(bytes, 0)}}, or(bytes, 0) == 0, err
}

// refuse says why so many tasks of a service cannot be on a node, nil when they can. has is what it takes there now.
func (s allotments) refuse(room store.ListRoomsRow, all loads, r askedService, tasks, has int64) *Refusal {
	bytes := r.size.bytes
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
	asked := askedService{id: s.ID, owner: deref(s.Owner), swarm: s.SwarmID, name: deref(s.Name), size: size{tasks, 0}, asIs: true, hasData: false, node: nil, volumes: s.VolumeNames, replaces: nil}
	d, err := definitionOf(s)
	if err != nil {
		return nil, err
	}
	if d != nil {
		asked.hasData, asked.node = len(d.Volumes)+len(d.Binds)+len(d.Directories) > 0, d.Node
	}
	return n.serviceRoom(ctx, w, asked)
}
