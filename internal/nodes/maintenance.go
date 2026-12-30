package nodes

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// The maintenance windows of the nodes (nodes-19, docs/contract.md section 14.13). While one holds, a node gets no new container and starts no stopped
// one: placement.go asks the clock for that, so nothing has to happen when a window starts or ends. What does happen then is in tend: the running
// containers are stopped, where somebody chose that, and those start again, and it is told. It can be done late or twice, and comes to the same.

const (
	maxMaintenanceSchedules = 32
	maxMaintenanceReason    = 1024
	// maintenanceMargin is how far the clocks of two tasks of this service may be apart: nothing is stopped or started so close to where that would
	// change again, or the two would undo each other's work at the start and the end of a window.
	maintenanceMargin = 5 * time.Second
	// maintenanceReach is how far from now the start and the end of a window by hand may be. A year of five digits could not be answered as JSON.
	maintenanceReach = 10 * 366 * 24 * time.Hour
)

// ErrUnknownSchedule is a recurring window that the node does not have.
var ErrUnknownSchedule = refusal("unknown-schedule", "the node has no such recurring maintenance window")

var errNotHolding = refusal("not-holding", "the recurring maintenance window does not hold now, so there is nothing to end")

var errOtherOccurrence = refusal("other-occurrence", "the occurrence of the recurring maintenance window that started then is over, and another one is on now: nothing was ended")

// readWindows reads the windows of every node that has one.
func readWindows(ctx context.Context, q *store.Queries) (map[string]windows, error) {
	out := map[string]windows{}
	hands, err := q.ListMaintenanceWindows(ctx)
	if err != nil {
		return out, err
	}
	for _, w := range hands {
		out[w.NodeID] = windows{hand: &w}
	}
	return out, readSchedules(ctx, q, out)
}

func readSchedules(ctx context.Context, q *store.Queries, into map[string]windows) error {
	rows, err := q.ListMaintenanceSchedules(ctx)
	for _, row := range rows {
		if r, ok := recurringOf(row); ok {
			of := into[row.NodeID]
			of.schedules = append(of.schedules, r)
			into[row.NodeID] = of
		}
	}
	return err
}

// maintain turns the maintenance columns of rooms, which are the window by hand as it is stored, into the maintenance that holds now: they are nil when
// none does. It reads nothing more unless a node has a recurring window, as each placement comes by here.
func maintain(ctx context.Context, q *store.Queries, rooms []store.ListRoomsRow, now time.Time) error {
	of := map[string]windows{}
	if slices.ContainsFunc(rooms, func(room store.ListRoomsRow) bool { return room.MaintenanceScheduled }) {
		if err := readSchedules(ctx, q, of); err != nil {
			return err
		}
	}
	for i := range rooms {
		room := &rooms[i]
		all := of[room.ID]
		if room.MaintenanceSince != nil {
			all.hand = &store.MaintenanceWindow{StartsAt: *room.MaintenanceSince, EndsAt: room.MaintenanceUntil, Reason: room.MaintenanceReason, Containers: *room.MaintenanceContainers}
		}
		room.MaintenanceSince, room.MaintenanceUntil, room.MaintenanceReason, room.MaintenanceContainers = nil, nil, nil, nil
		if held := all.at(now); held != nil {
			word := containersOf(held.stop).String()
			room.MaintenanceSince, room.MaintenanceUntil, room.MaintenanceReason, room.MaintenanceContainers = &held.from, held.until, held.reason, &word
		}
	}
	return nil
}

// inMaintenance is for a room that maintain has seen.
func inMaintenance(room store.ListRoomsRow) bool { return room.MaintenanceSince != nil }

func containersOf(stop bool) apigen.MaintenanceContainers {
	if stop {
		return apigen.MaintenanceContainersStop
	}
	return apigen.MaintenanceContainersKeep
}

func (s *windowSpan) view() *apigen.Maintenance {
	if s == nil {
		return nil
	}
	return &apigen.Maintenance{Since: s.from, Until: s.until, Reason: s.reason, Containers: containersOf(s.stop)}
}

func maintenanceOf(room store.ListRoomsRow) *apigen.Maintenance {
	if !inMaintenance(room) {
		return nil
	}
	return &apigen.Maintenance{Since: *room.MaintenanceSince, Until: room.MaintenanceUntil, Reason: room.MaintenanceReason, Containers: containersOf(stops(*room.MaintenanceContainers))}
}

// --- a refusal ---

// maintained makes refused, a no-space, say that it is because of the maintenance of these nodes, if there are any. Who has a turn on one of them keeps
// it by asking, as ever: that it cannot be served now is no fault of theirs. Nobody gets a turn by it, as nothing says that memory would be short.
func (w *work) maintained(ctx context.Context, refused error, of []store.ListRoomsRow, who asker, now time.Time) error {
	as, ok := refused.(*Refusal)
	if len(of) == 0 || !ok || as.Code != codeNoSpace {
		return refused
	}
	of = slices.Clone(of)
	slices.SortStableFunc(of, func(a, b store.ListRoomsRow) int { return firstEnd(a.MaintenanceUntil, b.MaintenanceUntil) })
	var ids []string
	turns := false
	for _, room := range of {
		as.Message += ". " + maintenanceWords(room.TargetName, room.MaintenanceUntil, room.MaintenanceReason, now)
		as.Maintenance = append(as.Maintenance, apigen.NodeInMaintenance{Node: apigen.NodeRef{ID: room.ID, Target: room.TargetName}, Until: room.MaintenanceUntil, Reason: room.MaintenanceReason})
		ids = append(ids, room.ID)
		turns = turns || room.MemoryTurns
	}
	if turns {
		kept, err := w.KeepMemoryTurns(ctx, store.KeepMemoryTurnsParams{ContainerID: who.container, Nodes: ids, Now: now, After: now.Add(-turnFor)})
		if err != nil {
			return err
		}
		w.keep = w.keep || kept > 0
	}
	return refused
}

// heldBack are the nodes in maintenance that somebody waits for: those that can take it and ever have so much memory for containers. Whether it is free
// there does not matter: before the end of the maintenance it is no use to anybody.
func heldBack(rooms []store.ListRoomsRow, need needs, asked int64) (out []store.ListRoomsRow) {
	for _, room := range rooms {
		if waitsFor(room, need) && (room.MemoryTotalBytes == nil || usable(*room.MemoryTotalBytes, room.UsableMemoryMb) >= asked) {
			out = append(out, room)
		}
	}
	return out
}

// waitsFor reports whether a node is in maintenance and nothing that is known speaks against it afterwards.
func waitsFor(room store.ListRoomsRow, need needs) bool {
	return inMaintenance(room) && room.Joined && lacks(room, need) == ""
}

// --- what a window does ---

// maintains is a write that changes the windows of a node or carries out what they say. It has the locks of both, in their order.
func (n *Nodes) maintains(ctx context.Context, do func(t *tx, w *work) error) error {
	return n.write(ctx, func(t *tx) error {
		if err := t.lockWorkload(ctx); err != nil {
			return err
		}
		w := &work{Queries: t.Queries}
		if err := do(t, w); err != nil {
			return err
		}
		t.workload = t.workload || w.revision != 0
		return w.NoteWrite(ctx) // for the live streams of another task
	})
}

// changeMaintenance changes the windows of a node, and carries out at once what they say then.
func (n *Nodes) changeMaintenance(ctx context.Context, target, by string, do func(t *tx, node store.Node, of windows, now time.Time) error) (out apigen.NodeMaintenance, err error) {
	err = n.maintains(ctx, func(t *tx, w *work) error {
		node, err := find(ctx, t.Queries, target)
		if err != nil {
			return err
		}
		if err := requireOrdinaryNode(node); err != nil {
			return err
		}
		all, err := readWindows(ctx, t.Queries)
		if err != nil {
			return err
		}
		now := n.now()
		if err := do(t, node, all[node.ID], now); err != nil {
			return err
		}
		if all, err = readWindows(ctx, t.Queries); err != nil {
			return err
		}
		if _, err := n.tend(ctx, t, w, node.ID, all[node.ID], now, by); err != nil {
			return err
		}
		out, err = maintenanceView(ctx, t.Queries, node, now)
		return err
	})
	return out, err
}

// tend carries out what the windows of a node say now. It finds out itself what is to be done, so it does not matter when the last one was, nor whether
// another task was faster. Doing nothing it says so. by is who has just changed the windows, "" when only the time has passed.
func (n *Nodes) tend(ctx context.Context, t *tx, w *work, node string, of windows, now time.Time, by string) (did bool, err error) {
	if of.hand != nil && of.hand.EndsAt != nil && !now.Before(*of.hand.EndsAt) {
		if _, err := w.DeleteMaintenanceWindow(ctx, node); err != nil {
			return false, err
		}
		of.hand, did = nil, true
	}
	held, soon := of.at(now), of.at(now.Add(maintenanceMargin))
	var changed int64
	switch {
	case held != nil && soon != nil:
		if held.stop {
			if err := n.stopForMaintenance(ctx, w, node, now, &did); err != nil {
				return did, err
			}
		}
		if changed, err = w.PutMaintenanceTold(ctx, node); changed > 0 {
			n.Log.InfoContext(ctx, "the maintenance of a node starts", "node", node, "since", held.from, "until", held.until, "containers", containersOf(held.stop).String(), "reason", held.reason)
			err = n.maintenanceStarts(ctx, t, node, of, *held, now)
		}
	case held == nil && soon == nil:
		if err := n.startAfterMaintenance(ctx, w, node, now, &did); err != nil {
			return did, err
		}
		if changed, err = w.DeleteMaintenanceTold(ctx, node); changed > 0 {
			n.Log.InfoContext(ctx, "the maintenance of a node has ended", "node", node)
			err = n.maintenanceEnds(ctx, t, node, now, by)
		}
	}
	if err != nil || changed == 0 {
		return did, err
	}
	return true, t.tell(ctx, changeMaintenance, node)
}

func (n *Nodes) maintenanceStarts(ctx context.Context, t *tx, id string, of windows, held windowSpan, now time.Time) error {
	node, err := t.GetNode(ctx, id)
	if err != nil {
		return err
	}
	var by *string // nobody has started a recurring one
	if of.hand != nil && byHand(*of.hand).holds(now) {
		by = &of.hand.SetBy
	}
	t.happened = true
	return n.happens(ctx, t.Queries, NodeMaintenanceStarted, id, now, maintenanceStarted{nodeNamed{id, node.TargetName}, held.from, held.until, held.reason, containersOf(held.stop), by},
		"%s", maintenanceWords(node.TargetName, held.until, held.reason, now))
}

func (n *Nodes) maintenanceEnds(ctx context.Context, t *tx, id string, now time.Time, by string) error {
	node, err := t.GetNode(ctx, id)
	if err != nil {
		return err
	}
	t.happened = true
	return n.happens(ctx, t.Queries, NodeMaintenanceEnded, id, now, maintenanceEnded{nodeNamed{id, node.TargetName}, now, orNil(by)}, "the maintenance of %s has ended", node.TargetName)
}

// stopForMaintenance stops what runs on a node or is on its way there, and notes it. It leaves what has ended by itself, which would else start again;
// one of which the node says so only later is forgotten then (takeContainers).
func (n *Nodes) stopForMaintenance(ctx context.Context, w *work, node string, now time.Time, did *bool) error {
	all, err := w.ListLoads(ctx)
	if err != nil {
		return err
	}
	for _, c := range all {
		if c.NodeID != node || !onItsWay(c) {
			continue
		}
		revision, err := w.change(ctx, node)
		if err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a container is stopped for the maintenance of its node", "container", c.ID, "node", node)
		if err := w.Queries.StopContainer(ctx, store.StopContainerParams{ID: c.ID, ChangedAt: now, ChangedRevision: revision}); err != nil {
			return err
		}
		if err := w.PutMaintenanceStop(ctx, store.PutMaintenanceStopParams{ContainerID: c.ID, Revision: revision}); err != nil {
			return err
		}
		*did = true
	}
	return nil
}

// startAfterMaintenance starts what the maintenance of a node has stopped and nobody has touched since, also what somebody has removed from the machine
// meanwhile. Nothing is checked, as for what starts again after a reboot: their memory was kept. One that cannot start is failed then, with its problem.
//
// A node that was away all the time never got a list with the stop. There the container still runs, or has ended by itself, so it stays the same one.
func (n *Nodes) startAfterMaintenance(ctx context.Context, w *work, node string, now time.Time, did *bool) error {
	stopped, err := w.ListMaintenanceStops(ctx)
	if err != nil {
		return err
	}
	for _, s := range stopped {
		if s.NodeID != node {
			continue
		}
		c, err := w.GetContainer(ctx, s.ID)
		if err != nil {
			return err
		}
		heard, err := w.heard(ctx, c, s.Revision)
		if err != nil {
			return err
		}
		if heard {
			c.Generation++
		}
		n.Log.InfoContext(ctx, "a container runs again after the maintenance of its node", "container", c.ID, "node", node, "generation", c.Generation, "stopped", heard)
		if err := n.runAgain(ctx, w, c, now); err != nil {
			return err
		}
		*did = true
	}
	return w.DeleteMaintenanceStopsOf(ctx, node)
}

// heard reports whether the node of a container may know of its stop, which had that revision. One with a volume that is to go counts too: it needs a
// new one, which only a new generation gets.
func (w *work) heard(ctx context.Context, c store.Container, revision int64) (bool, error) {
	agent, err := w.GetDockerAgent(ctx, c.NodeID)
	if err != nil || agent.ServedRevision >= revision {
		return true, err
	}
	volumes, err := w.ListContainerVolumes(ctx, &c.ID)
	return slices.ContainsFunc(volumes, func(v store.ContainerVolume) bool { return v.Remove }), err
}

// TendMaintenance does what is due at the start and the end of the windows.
func (n *Nodes) TendMaintenance(ctx context.Context) error {
	q := store.New(n.Pool)
	if known, err := q.IsMaintenanceKnown(ctx); err != nil || !known {
		return err
	}
	due, err := maintenanceDue(ctx, q, n.now())
	if err != nil || len(due) == 0 {
		return err
	}
	return n.maintains(ctx, func(t *tx, w *work) error {
		all, err := readWindows(ctx, t.Queries)
		if err != nil {
			return err
		}
		for _, node := range due { // another task may have done it: then there is nothing left to do
			if _, err := n.tend(ctx, t, w, node, all[node], n.now(), ""); err != nil {
				return err
			}
		}
		return nil
	})
}

// maintenanceDue are the nodes for which tend may have something to do.
func maintenanceDue(ctx context.Context, q *store.Queries, now time.Time) (due []string, _ error) {
	all, err := readWindows(ctx, q)
	if err != nil {
		return nil, err
	}
	told, err := q.ListMaintenanceTold(ctx)
	if err != nil {
		return nil, err
	}
	stopped, err := q.ListMaintenanceStops(ctx)
	if err != nil {
		return nil, err
	}
	nodes := slices.Clone(told)
	for id := range all {
		nodes = append(nodes, id)
	}
	for _, s := range stopped {
		nodes = append(nodes, s.NodeID)
	}
	slices.Sort(nodes)
	var running loads
	for _, id := range slices.Compact(nodes) {
		of := all[id]
		held, soon := of.at(now), of.at(now.Add(maintenanceMargin))
		is := slices.Contains(told, id)
		has := slices.ContainsFunc(stopped, func(s store.ListMaintenanceStopsRow) bool { return s.NodeID == id })
		switch {
		case of.hand != nil && of.hand.EndsAt != nil && !now.Before(*of.hand.EndsAt),
			held != nil && soon != nil && !is,
			held == nil && soon == nil && (is || has):
			due = append(due, id)
		case held != nil && soon != nil && held.stop: // what a task from before this has placed meanwhile
			if running == nil {
				if running, err = q.ListLoads(ctx); err != nil {
					return nil, err
				}
			}
			if slices.ContainsFunc(running, func(l store.ListLoadsRow) bool { return l.NodeID == id && onItsWay(l) }) {
				due = append(due, id)
			}
		}
	}
	return due, nil
}

// KeepMaintenance does TendMaintenance every so often, until ctx ends.
func (n *Nodes) KeepMaintenance(ctx context.Context, every time.Duration) {
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		err := n.TendMaintenance(ctx)
		if err != nil && !failing && ctx.Err() == nil { // once, and not every second while the database is away
			n.Log.WarnContext(ctx, "the maintenance of the nodes cannot be looked after now, and is tried again", "error", err)
		}
		failing = err != nil
	}
}

// --- the calls ---

// Maintenance is what is known of the maintenance of a node.
func (n *Nodes) Maintenance(ctx context.Context, target string) (out apigen.NodeMaintenance, err error) {
	err = n.read(ctx, func(q *store.Queries) error {
		node, err := find(ctx, q, target)
		if err == nil {
			out, err = maintenanceView(ctx, q, node, n.now())
		}
		return err
	})
	return out, err
}

// WindowRequest is a window by hand as somebody asks for it: the texts are times or durations, "" when they are left out.
type WindowRequest struct {
	StartsAt, Until, Reason string
	Stop                    bool
}

// PutMaintenance gives a node its window by hand, in the place of the one that it has.
func (n *Nodes) PutMaintenance(ctx context.Context, target string, r WindowRequest, by string) (apigen.NodeMaintenance, error) {
	reason, err := maintenanceReason(r.Reason)
	if err != nil {
		return apigen.NodeMaintenance{}, err
	}
	return n.changeMaintenance(ctx, target, by, func(t *tx, node store.Node, of windows, now time.Time) error {
		row := store.PutMaintenanceWindowParams{NodeID: node.ID, StartsAt: now, Reason: reason, Containers: containersOf(r.Stop).String(), SetBy: by, SetAt: now}
		if r.StartsAt != "" {
			if row.StartsAt, err = timeOrDuration("startsAt", r.StartsAt, now); err != nil {
				return err
			}
		} else if of.hand != nil && byHand(*of.hand).holds(now) {
			row.StartsAt = of.hand.StartsAt // it is made longer or shorter
		}
		if r.Until != "" {
			from := row.StartsAt
			if from.Before(now) {
				from = now
			}
			until, err := timeOrDuration("until", r.Until, from)
			if err != nil {
				return err
			}
			if !until.After(from) {
				return Invalid("until is %s, which is not after the start of the window and after now", until.Format(time.RFC3339))
			}
			row.EndsAt = &until
		}
		if now.Sub(row.StartsAt) > maintenanceReach || row.StartsAt.Sub(now) > maintenanceReach || row.EndsAt != nil && row.EndsAt.Sub(now) > maintenanceReach {
			return Invalid("the window starts or ends more than ten years from now: leave until out for one that lasts until somebody ends it")
		}
		n.Log.InfoContext(ctx, "the maintenance window of a node is set", "node", node.ID, "target", node.TargetName, "from", row.StartsAt, "until", row.EndsAt,
			"containers", row.Containers, "reason", reason, "by", by)
		if err := t.PutMaintenanceWindow(ctx, row); err != nil {
			return err
		}
		return t.tell(ctx, changeMaintenance, node.ID)
	})
}

// EndMaintenance ends the window by hand of a node, also one that is still to start.
func (n *Nodes) EndMaintenance(ctx context.Context, target, by string) (apigen.NodeMaintenance, error) {
	return n.changeMaintenance(ctx, target, by, func(t *tx, node store.Node, of windows, _ time.Time) error {
		if of.hand == nil {
			return nil
		}
		n.Log.InfoContext(ctx, "the maintenance window of a node is ended", "node", node.ID, "target", node.TargetName, "by", by)
		if _, err := t.DeleteMaintenanceWindow(ctx, node.ID); err != nil {
			return err
		}
		return t.tell(ctx, changeMaintenance, node.ID)
	})
}

// ScheduleRequest is a recurring window as somebody asks for it.
type ScheduleRequest struct {
	Days                     []string
	Start, End, Zone, Reason string
	Stop                     bool
}

// AddMaintenanceSchedule gives a node another recurring window.
func (n *Nodes) AddMaintenanceSchedule(ctx context.Context, target string, r ScheduleRequest, by string) (none apigen.MaintenanceSchedule, _ error) {
	reason, err := maintenanceReason(r.Reason)
	if err != nil {
		return none, err
	}
	days, err := daysOf(r.Days)
	if err != nil {
		return none, err
	}
	start, ok := timeOfDay(r.Start)
	if !ok {
		return none, Invalid("start is a time of the day, HH:MM, and not %.40q", r.Start)
	}
	end, ok := timeOfDay(r.End)
	if !ok {
		return none, Invalid("end is a time of the day, HH:MM, and not %.40q", r.End)
	}
	zone := strings.TrimSpace(r.Zone)
	if _, ok := timeZone(zone); !ok {
		return none, Invalid("zone is the name of a time zone, such as Europe/Berlin, and not %.80q", r.Zone)
	}
	id, err := n.newID()
	if err != nil {
		return none, err
	}
	out, err := n.changeMaintenance(ctx, target, by, func(t *tx, node store.Node, of windows, now time.Time) error {
		if len(of.schedules) >= maxMaintenanceSchedules {
			return Invalid("the node has %d recurring windows already, which is the limit", len(of.schedules))
		}
		n.Log.InfoContext(ctx, "a recurring maintenance window is added to a node", "node", node.ID, "target", node.TargetName, "schedule", id, "days", days,
			"start", clockWords(start), "end", clockWords(end), "zone", zone, "containers", containersOf(r.Stop).String(), "reason", reason, "by", by)
		if err := t.InsertMaintenanceSchedule(ctx, store.InsertMaintenanceScheduleParams{ID: id, NodeID: node.ID, Days: days, StartTime: clockWords(start), EndTime: clockWords(end),
			Zone: zone, Reason: reason, Containers: containersOf(r.Stop).String(), CreatedBy: by, CreatedAt: now}); err != nil {
			return err
		}
		return t.tell(ctx, changeMaintenance, node.ID)
	})
	if err != nil {
		return none, err
	}
	return out.Schedules[slices.IndexFunc(out.Schedules, func(s apigen.MaintenanceSchedule) bool { return s.ID == id })], nil
}

// EndMaintenanceOccurrence ends a recurring window that holds for this time only. For one that was ended already it changes nothing.
// startedAt says which occurrence is meant, "" for the one that holds: a call can come after the next one has started.
func (n *Nodes) EndMaintenanceOccurrence(ctx context.Context, target, schedule, startedAt, by string) (none apigen.NodeMaintenance, _ error) {
	var meant time.Time
	if startedAt != "" {
		var err error
		if meant, err = time.Parse(time.RFC3339, startedAt); err != nil {
			return none, Invalid("startedAt is the startedAt of the recurring window, such as 2026-12-31T22:00:00Z, and not %.40q", startedAt)
		}
	}
	return n.changeMaintenance(ctx, target, by, func(t *tx, node store.Node, of windows, now time.Time) error {
		id, _ := containerID(schedule)
		i := slices.IndexFunc(of.schedules, func(r recurring) bool { return r.ID == id })
		if i < 0 {
			return ErrUnknownSchedule
		}
		r := of.schedules[i]
		if on, ok := r.planned(now); ok && startedAt != "" && !on.from.Equal(meant) {
			return errOtherOccurrence
		}
		if r.ended(now) != nil {
			return nil
		}
		held, ok := r.at(now)
		if !ok {
			return errNotHolding
		}
		n.Log.InfoContext(ctx, "a recurring maintenance window of a node is ended for this time", "node", node.ID, "target", node.TargetName, "schedule", id, "planned", held.until, "by", by)
		// As the database keeps it, or it could be after now.
		if err := t.EndMaintenanceOccurrence(ctx, store.EndMaintenanceOccurrenceParams{ID: id, NodeID: node.ID, At: now.Truncate(time.Microsecond)}); err != nil {
			return err
		}
		return t.tell(ctx, changeMaintenance, node.ID)
	})
}

// RemoveMaintenanceSchedule takes a recurring window from a node.
func (n *Nodes) RemoveMaintenanceSchedule(ctx context.Context, target, schedule, by string) error {
	_, err := n.changeMaintenance(ctx, target, by, func(t *tx, node store.Node, _ windows, _ time.Time) error {
		id, ok := containerID(schedule)
		if !ok {
			return ErrUnknownSchedule
		}
		gone, err := t.DeleteMaintenanceSchedule(ctx, store.DeleteMaintenanceScheduleParams{ID: id, NodeID: node.ID})
		if err != nil {
			return err
		}
		if gone == 0 {
			return ErrUnknownSchedule
		}
		n.Log.InfoContext(ctx, "a recurring maintenance window is removed from a node", "node", node.ID, "target", node.TargetName, "schedule", id, "by", by)
		return t.tell(ctx, changeMaintenance, node.ID)
	})
	return err
}

func maintenanceReason(raw string) (*string, error) {
	text := strings.TrimSpace(raw)
	if utf8.RuneCountInString(text) > maxMaintenanceReason {
		return nil, Invalid("the reason is longer than %d characters", maxMaintenanceReason)
	}
	return oneLine(&text, maxMaintenanceReason), nil
}

func maintenanceView(ctx context.Context, q *store.Queries, node store.Node, now time.Time) (out apigen.NodeMaintenance, _ error) {
	all, err := readWindows(ctx, q)
	if err != nil {
		return out, err
	}
	of := all[node.ID]
	held := of.at(now)
	out = apigen.NodeMaintenance{Node: apigen.NodeRef{ID: node.ID, Target: node.TargetName}, Holds: held != nil, Maintenance: held.view(), NextStartsAt: of.next(now),
		Window: nil, Schedules: []apigen.MaintenanceSchedule{}, Running: []apigen.MaintainedContainer{}, Stopped: []apigen.MaintainedContainer{}}
	if w := of.hand; w != nil && (w.EndsAt == nil || now.Before(*w.EndsAt)) {
		out.Window = &apigen.MaintenanceWindow{StartsAt: w.StartsAt, Until: w.EndsAt, Reason: w.Reason, Containers: containersOf(stops(w.Containers)), SetBy: w.SetBy, SetAt: w.SetAt,
			Holds: byHand(*w).holds(now)}
	}
	for _, r := range of.schedules {
		_, holds := r.at(now)
		v := apigen.MaintenanceSchedule{ID: r.ID, Days: []apigen.Weekday{}, Start: r.StartTime, End: r.EndTime, Zone: r.Zone, Reason: r.Reason, Containers: containersOf(stops(r.Containers)),
			CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt, Holds: holds, StartedAt: r.started(now), EndedAt: r.ended(now), NextStartsAt: r.next(now)}
		for _, d := range r.Days {
			v.Days = append(v.Days, week[d-1])
		}
		out.Schedules = append(out.Schedules, v)
	}
	rows, err := q.ListLoads(ctx)
	if err != nil {
		return out, err
	}
	containers, err := q.ListContainersOf(ctx, node.ID)
	if err != nil {
		return out, err
	}
	for _, c := range containers {
		v := apigen.MaintainedContainer{ID: c.ID, Consumer: c.Consumer, Reference: c.Reference, MemoryMb: c.MemoryMb}
		switch l := loads(rows).of(c.ID); {
		case onItsWay(l):
			out.Running = append(out.Running, v)
		case l.StartsAgain:
			out.Stopped = append(out.Stopped, v)
		}
	}
	return out, nil
}
