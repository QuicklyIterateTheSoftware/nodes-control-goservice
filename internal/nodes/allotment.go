package nodes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// turnFor is how long a service that was refused for want of memory keeps its turn without asking again. docs/contract.md
// names it.
const turnFor = 3 * time.Minute

// subjectName is the subject of a service's token.
var subjectName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// asker is for whom memory of a node is asked. The allotments say how much that may be, beside what is free.
type asker struct {
	container string
	service   string // "" for a person, who has no allotment
	job       bool
	grows     bool // the container is a job of the service that takes memory already
}

func askerOf(id, service string, r apigen.ContainerRequest) asker {
	return asker{container: id, service: service, job: is(r.Job)}
}

// anew reports whether what a container has already has to be asked for as if it were new: it becomes another service's, or a
// job becomes permanent. It also finds out whether the container grows.
func (a *asker) anew(room store.ListRoomsRow, c store.Container, taking bool) (bool, error) {
	if !room.AllotmentsApply || !taking {
		return false, nil
	}
	was, err := requestOf(c)
	if err != nil {
		return false, err
	}
	same := a.service == deref(c.Owner)
	a.grows = same && a.job && is(was.Job)
	return !same || is(was.Job) && !a.job, nil
}

// ofService is what the containers of a service on a node take together, without one of them.
func (l loads) ofService(node, service, without string) (sum int64) {
	for _, c := range l {
		if c.NodeID == node && c.ID != without && c.Owner != nil && *c.Owner == service && takes(c) {
			sum += counted(c)
		}
	}
	return sum
}

type nodeService struct{ node, service string }

// allotments are the allotments of all nodes, and whose turn it is.
type allotments struct {
	percent map[nodeService]int32
	turns   []store.MemoryTurn // the ones that still count
	swarm   []serviceLoad      // the swarm services, which count beside the containers
}

func readAllotments(ctx context.Context, q *store.Queries, now time.Time) (allotments, error) {
	out, err := readPercents(ctx, q, now)
	if err != nil {
		return out, err
	}
	out.swarm, err = readServiceLoads(ctx, q)
	return out, err
}

// readPercents leaves out what the swarm services take.
func readPercents(ctx context.Context, q *store.Queries, now time.Time) (out allotments, _ error) {
	rows, err := q.ListAllotments(ctx)
	if err != nil {
		return out, err
	}
	out.percent = make(map[nodeService]int32, len(rows))
	for _, a := range rows {
		out.percent[nodeService{a.NodeID, a.Service}] = a.Percent
	}
	out.turns, err = q.ListMemoryTurns(ctx, now.Add(-turnFor))
	return out, err
}

// used is what a service has of a node, without one of its containers and one of its swarm services. Their ids are chosen by whoever requests them, so one id can be of both.
func (s allotments) used(node string, all loads, service, container, swarmService string) int64 {
	services, _ := s.ofServices(node, service, swarmService)
	return all.ofService(node, service, container) + services
}

// allotted is what a service may use of a node whose memory was measured.
func (s allotments) allotted(room store.ListRoomsRow, service string) (bytes int64, has bool) {
	percent, has := s.percent[nodeService{room.ID, service}]
	return usable(*room.MemoryTotalBytes, room.UsableMemoryMb) * int64(percent) / 100, has
}

func (s allotments) below(room store.ListRoomsRow, all loads, service string) bool {
	allotted, _ := s.allotted(room, service)
	return s.used(room.ID, all, service, "", "") < allotted
}

// waiting is a service whose turn it is on a node, other than this one, or "".
func (s allotments) waiting(room store.ListRoomsRow, all loads, service string) string {
	for _, t := range s.turns {
		if t.NodeID == room.ID && t.Service != service && s.below(room, all, t.Service) {
			return t.Service
		}
	}
	return ""
}

// left is how much the allotments let somebody have on a node, whatever is free there, and for people why it is not more.
func (s allotments) left(room store.ListRoomsRow, all loads, who asker) (int64, string) {
	if !room.AllotmentsApply || who.service == "" || who.job && who.grows {
		return math.MaxInt64, ""
	}
	allotted, has := s.allotted(room, who.service)
	if !has {
		return 0, fmt.Sprintf("The service has no allotment on the node %s", room.TargetName)
	}
	percent := s.percent[nodeService{room.ID, who.service}]
	if !who.job {
		used, others := s.used(room.ID, all, who.service, who.container, ""), "containers"
		if services, _ := s.ofServices(room.ID, who.service, ""); services > 0 {
			others = "containers and services"
		}
		return max(allotted-used, 0), fmt.Sprintf("Its allotment on the node %s is the reason: %d %%, which is %d MiB, and its other %s have %d MiB of it",
			room.TargetName, percent, allotted/mib, others, used/mib)
	}
	if !s.below(room, all, who.service) {
		if other := s.waiting(room, all, who.service); other != "" {
			return 0, fmt.Sprintf("Its allotment on the node %s is the reason: %d %%, which is %d MiB, is used up, and it is the turn of %s, which waits for memory there",
				room.TargetName, percent, allotted/mib, other)
		}
	}
	return math.MaxInt64, ""
}

// share leaves of the fit nodes those that may give somebody so much memory, in their order. short is the refusal when none
// has it free, else nil. Whoever is refused below its allotment, for want of memory alone, has its turn there from then on,
// and whoever gets memory had it. by are the nodes that can take it at all.
func (w *work) share(ctx context.Context, rooms []store.ListRoomsRow, all loads, who asker, free func(store.ListRoomsRow) int64,
	memoryMb int32, by takers, short error, now time.Time) ([]store.ListRoomsRow, error) {
	applies := func(room store.ListRoomsRow) bool { return room.AllotmentsApply }
	turns := slices.ContainsFunc(rooms, func(room store.ListRoomsRow) bool { return room.MemoryTurns })
	switch {
	case who.service == "" || !slices.ContainsFunc(rooms, applies):
		return rooms, short
	case short == nil && who.grows && !turns:
		return rooms, nil // the usual step of a release, which costs nothing more
	}
	s, err := readAllotments(ctx, w.Queries, now)
	if err != nil {
		return nil, err
	}
	asked := int64(memoryMb) * mib
	var open, wait []store.ListRoomsRow
	most, why := int64(0), ""
	for i, room := range rooms {
		left, reason := s.left(room, all, who)
		most = max(most, min(left, free(room)))
		switch {
		case left < asked:
			if i == 0 {
				why = reason
			}
		case free(room) >= asked:
			open = append(open, room)
		case room.AllotmentsApply && s.below(room, all, who.service) && asked <= usable(*room.MemoryTotalBytes, room.UsableMemoryMb):
			wait = append(wait, room)
		}
	}
	if len(open) > 0 {
		if turns {
			err = w.EndMemoryTurns(ctx, store.EndMemoryTurnsParams{ContainerID: who.container, Until: now.Add(-turnFor)})
		}
		return open, err
	}
	for _, room := range wait {
		if err := w.PutMemoryTurn(ctx, store.PutMemoryTurnParams{NodeID: room.ID, ContainerID: who.container, Service: who.service, AskedAt: now}); err != nil {
			return nil, err
		}
		w.keep = true
	}
	if why != "" {
		// No free memory helps, so there is no number of it to wait for. The rows of the service say when to ask again.
		return nil, &Refusal{Code: codeNoSpace, Message: spaceMessage(memoryMb, most, " for "+who.service+". "+why), Node: by.node, Nodes: by.nodes}
	}
	return nil, short
}

// services are the rows of a node: each service with an allotment, a container or a swarm service there, by name.
func (s allotments) services(room store.ListRoomsRow, all loads, now time.Time) []apigen.ServiceMemory {
	names := map[string]bool{}
	for key := range s.percent {
		if key.node == room.ID {
			names[key.service] = true
		}
	}
	for _, c := range all {
		if c.NodeID == room.ID && c.Owner != nil && takes(c) {
			names[*c.Owner] = true
		}
	}
	for _, l := range s.swarm {
		if l.owner != "" && l.tasks[room.ID] > 0 {
			names[l.owner] = true
		}
	}
	out := []apigen.ServiceMemory{}
	for name := range names {
		out = append(out, s.service(room, all, name, now))
	}
	slices.SortFunc(out, func(a, b apigen.ServiceMemory) int { return cmp.Compare(a.Service, b.Service) })
	return out
}

func (s allotments) service(room store.ListRoomsRow, all loads, name string, now time.Time) apigen.ServiceMemory {
	services, unlimited := s.ofServices(room.ID, name, "")
	out := apigen.ServiceMemory{Node: apigen.NodeRef{ID: room.ID, Target: room.TargetName}, Service: name, Applies: room.AllotmentsApply,
		Percent: nil, AllottedMb: nil, UsedMb: s.used(room.ID, all, name, "", "") / mib, ServicesMb: services / mib, ServicesWithoutLimit: unlimited, NewPermanentMb: nil, NewJobMb: nil, Waits: false}
	if percent, has := s.percent[nodeService{room.ID, name}]; has {
		out.Percent = &percent
	}
	if room.MemoryTotalBytes == nil {
		return out
	}
	if allotted, has := s.allotted(room, name); has {
		allotted /= mib
		out.AllottedMb = &allotted
	}
	out.Waits = room.AllotmentsApply && s.below(room, all, name) &&
		slices.ContainsFunc(s.turns, func(t store.MemoryTurn) bool { return t.NodeID == room.ID && t.Service == name })
	if free := freeMemory(room, all, now); free != nil {
		can := func(job bool) *int64 {
			left, _ := s.left(room, all, asker{service: name, job: job})
			mb := min(left/mib, *free)
			return &mb
		}
		out.NewPermanentMb, out.NewJobMb = can(false), can(true)
	}
	return out
}

// Allotments are the rows of all nodes, or of one, and of all services, or of one.
func (n *Nodes) Allotments(ctx context.Context, target, service string) ([]apigen.ServiceMemory, error) {
	out := []apigen.ServiceMemory{}
	err := n.read(ctx, func(q *store.Queries) error {
		only := ""
		if target != "" {
			node, err := find(ctx, q, target)
			if err != nil {
				return err
			}
			only = node.ID
		}
		rooms, all, s, err := readForAllotments(ctx, q, n.now())
		if err != nil {
			return err
		}
		slices.SortStableFunc(rooms, func(a, b store.ListRoomsRow) int { return cmp.Compare(a.TargetName, b.TargetName) })
		for _, room := range rooms {
			if only != "" && room.ID != only {
				continue
			}
			for _, row := range s.services(room, all, n.now()) {
				if service == "" || row.Service == service {
					out = append(out, row)
				}
			}
		}
		return nil
	})
	return out, err
}

func readForAllotments(ctx context.Context, q *store.Queries, now time.Time) (rooms []store.ListRoomsRow, all loads, s allotments, err error) {
	if rooms, err = q.ListRooms(ctx); err != nil {
		return
	}
	if err = maintain(ctx, q, rooms, now); err != nil {
		return
	}
	if all, err = q.ListLoads(ctx); err != nil {
		return
	}
	s, err = readAllotments(ctx, q, now)
	return
}

// PutAllotment says how much memory of a node a service may use, in percent. Nothing that runs is stopped by it.
func (n *Nodes) PutAllotment(ctx context.Context, target, service string, percent int32, by string) (out apigen.ServiceMemory, err error) {
	if !subjectName.MatchString(service) {
		return out, Invalid("the service is not of the form %s", subjectName)
	}
	if percent < 0 || percent > 100 {
		return out, Invalid("percent is %d, not 0 to 100", percent)
	}
	_, err = n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		if err := t.PutAllotment(ctx, store.PutAllotmentParams{NodeID: node.ID, Service: service, Percent: percent}); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "the allotment of a service is set", "node", node.ID, "target", node.TargetName, "service", service, "percent", percent, "by", by)
		rooms, all, s, err := readForAllotments(ctx, t.Queries, n.now())
		if err != nil {
			return err
		}
		out = s.service(roomOf(rooms, node.ID), all, service, n.now())
		return t.tell(ctx, changeSettings, node.ID)
	})
	return out, err
}

// DeleteAllotment takes the allotment of a service on a node back, if it has one.
func (n *Nodes) DeleteAllotment(ctx context.Context, target, service, by string) error {
	_, err := n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		gone, err := t.DeleteAllotment(ctx, store.DeleteAllotmentParams{NodeID: node.ID, Service: service})
		if err != nil || gone == 0 {
			return err
		}
		n.Log.InfoContext(ctx, "the allotment of a service is taken back", "node", node.ID, "target", node.TargetName, "service", service, "by", by)
		return t.tell(ctx, changeSettings, node.ID)
	})
	return err
}

// PutAllotmentsApply says whether the allotments of a node decide anything.
func (n *Nodes) PutAllotmentsApply(ctx context.Context, target string, apply bool, by string) (apigen.Node, error) {
	return n.changeNode(ctx, target, func(t *tx, node store.Node) error {
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		if node.AllotmentsApply == apply {
			return nil
		}
		n.Log.InfoContext(ctx, "the allotments of a node are switched", "node", node.ID, "target", node.TargetName, "apply", apply, "by", by)
		err := errors.Join(t.SetAllotmentsApply(ctx, store.SetAllotmentsApplyParams{ID: node.ID, AllotmentsApply: apply}), t.DeleteMemoryTurnsOf(ctx, node.ID))
		if err != nil {
			return err
		}
		return t.tell(ctx, changeSettings, node.ID)
	})
}
