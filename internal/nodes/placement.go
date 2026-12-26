package nodes

import (
	"cmp"
	"context"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	mib = 1 << 20
	// dockerFresh is how long after a call of its second process a node counts as there. It calls at least every 30 s.
	dockerFresh = time.Minute
	// maxWantedBytes bounds the requests of one node together. Its agent refuses a wanted list of more than 4 MiB.
	maxWantedBytes = 3 << 20
)

// loads are all containers with what decides how much memory they take.
type loads []store.ListLoadsRow

// busy reports whether a container is there or on its way there, in a state that an agent reports.
func busy(state string) bool {
	switch state {
	case "pulling", "starting", "running", "restarting", "stopping":
		return true
	}
	return false
}

// takes reports whether a container takes memory. It does from the answer on until its node says that it has ended, so
// that nobody else gets the memory in between.
func takes(l store.ListLoadsRow) bool {
	if l.State != nil && busy(*l.State) {
		return true // of an older generation too: it is there until the new one replaces it
	}
	return l.Wanted == apigen.ContainerWantedRunning.String() && (l.State == nil || *l.ReportedGeneration != l.Generation)
}

// rest is what a container that takes memory may still take: up to its limit. What it uses is no longer available anyway.
func rest(limitMb int32, used *int64) int64 {
	free := int64(limitMb) * mib
	if used != nil {
		free -= *used
	}
	return max(free, 0)
}

// reserved is what the containers of a node may still take, without one of them.
func (l loads) reserved(node, without string) (sum int64) {
	for _, c := range l {
		if c.NodeID == node && c.ID != without && takes(c) {
			sum += rest(c.MemoryMb, c.MemoryUsedBytes)
		}
	}
	return sum
}

func (l loads) of(id string) store.ListLoadsRow {
	return l[slices.IndexFunc(l, func(c store.ListLoadsRow) bool { return c.ID == id })]
}

// isAway reports whether nothing can be known of a node's containers now.
func isAway(room store.ListRoomsRow, now time.Time) bool {
	return !room.Joined || room.LastCallAt == nil || now.Sub(*room.LastCallAt) > dockerFresh ||
		room.ReceivedAt == nil || now.Sub(*room.ReceivedAt) > resourcesFresh
}

// needs is what a request asks of its node beside memory.
type needs struct{ kvm, directories bool }

func needsOf(r apigen.ContainerRequest) needs {
	return needs{kvm: slices.Contains(r.Devices, apigen.ContainerDeviceDevKvm), directories: len(r.Directories) > 0}
}

const (
	noKVM = "it has no /dev/kvm"
	// Such an agent would run the container without the mount.
	noDirectories = "its agent is from before directories and needs an update"
)

// unfit is why a node cannot take a container, "" when it can.
func unfit(room store.ListRoomsRow, need needs, now time.Time) string {
	switch {
	case !room.Joined:
		return "it has not joined"
	case isAway(room, now):
		return "it is away: its agent has not called for a minute"
	case room.DockerVersion == nil:
		return "it has no Docker that answers"
	case room.SealingKey == nil:
		return "its agent has no key for secrets"
	case need.kvm && !*room.Kvm:
		return noKVM
	case need.directories && !is(room.Directories):
		return noDirectories
	}
	return ""
}

func noSpace(memoryMb int32, most int64) error {
	return refusal("no-space", "no space available: %d MiB were asked for, and the most that a fitting node has free is %d MiB", memoryMb, max(most, 0)/mib)
}

func nodeUnfit(name, why string) error {
	return refusal("node-unfit", "the node %s cannot take it: %s", name, why)
}

func (w *work) situation(ctx context.Context) ([]store.ListRoomsRow, loads, error) {
	rooms, err := w.ListRooms(ctx)
	if err != nil {
		return nil, nil, err
	}
	all, err := w.ListLoads(ctx)
	return rooms, all, err
}

// place is the node for a new container: the named one, or the one with the most free memory, the lowest id first. size is
// how many bytes the request adds to the wanted list, and used what the container has already on its node: it may run there
// while the database does not know it.
func (w *work) place(ctx context.Context, r apigen.ContainerRequest, named string, size int, used int64, now time.Time) (none store.ListRoomsRow, _ error) {
	rooms, all, err := w.situation(ctx)
	if err != nil {
		return none, err
	}
	free := func(room store.ListRoomsRow) int64 {
		return *room.MemoryAvailableBytes + used - all.reserved(room.ID, "")
	}
	if named != "" {
		room := roomOf(rooms, named)
		if why := unfit(room, needsOf(r), now); why != "" {
			return none, nodeUnfit(room.TargetName, why)
		}
		rooms = []store.ListRoomsRow{room}
	} else {
		rooms = slices.DeleteFunc(rooms, func(room store.ListRoomsRow) bool { return unfit(room, needsOf(r), now) != "" })
		slices.SortStableFunc(rooms, func(a, b store.ListRoomsRow) int { return cmp.Compare(free(b), free(a)) })
	}
	if len(rooms) == 0 {
		return none, noSpace(r.MemoryMb, 0)
	}
	if most := free(rooms[0]); most < int64(r.MemoryMb)*mib {
		return none, noSpace(r.MemoryMb, most)
	}
	for _, room := range rooms {
		if free(room) < int64(r.MemoryMb)*mib {
			break
		}
		full, err := w.listFull(ctx, room.ID, "", size)
		if err != nil {
			return none, err
		}
		if !full {
			return room, nil
		}
	}
	return none, errListFull
}

var errListFull = refusal("no-space", "no space available: the requests on the node are together larger than its agent reads")

// listFull reports whether size more bytes are too many for the wanted list of a node.
func (w *work) listFull(ctx context.Context, node, without string, size int) (bool, error) {
	if without == "" {
		without = "00000000-0000-0000-0000-000000000000"
	}
	sum, err := w.SumWanted(ctx, store.SumWantedParams{NodeID: node, Without: without})
	return sum+int64(size) > maxWantedBytes, err
}

// stays checks that the node of a container can give it so much memory, and what else it needs. Nothing is asked of the node when
// the container has as much already: then a change waits for a node that is away. Only its agent has to know directories in any case.
func (w *work) stays(ctx context.Context, c store.Container, memoryMb int32, need needs, now time.Time) (room store.ListRoomsRow, _ error) {
	rooms, all, err := w.situation(ctx)
	if err != nil {
		return room, err
	}
	room = roomOf(rooms, c.NodeID)
	own := all.of(c.ID)
	if need.kvm && room.Kvm != nil && !*room.Kvm && !isAway(room, now) {
		return room, nodeUnfit(room.TargetName, noKVM)
	}
	if need.directories && !is(room.Directories) {
		return room, nodeUnfit(room.TargetName, noDirectories)
	}
	if takes(own) && memoryMb <= c.MemoryMb {
		return room, nil
	}
	if why := unfit(room, need, now); why != "" {
		return room, nodeUnfit(room.TargetName, why)
	}
	free := *room.MemoryAvailableBytes - all.reserved(c.NodeID, c.ID)
	asked := int64(memoryMb) * mib
	if takes(own) {
		asked = rest(memoryMb, own.MemoryUsedBytes)
		if own.MemoryUsedBytes != nil {
			free += *own.MemoryUsedBytes // for people: what it has already counts as free for it
			asked += *own.MemoryUsedBytes
		}
	}
	if free < asked {
		return room, noSpace(memoryMb, free)
	}
	return room, nil
}

func roomOf(rooms []store.ListRoomsRow, id string) store.ListRoomsRow {
	return rooms[slices.IndexFunc(rooms, func(room store.ListRoomsRow) bool { return room.ID == id })]
}
