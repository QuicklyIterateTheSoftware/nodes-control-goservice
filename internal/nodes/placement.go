package nodes

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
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
	if l.StartsAgain {
		return true // a maintenance has stopped it, and nobody gets its memory before that ends
	}
	return l.Wanted == apigen.ContainerWantedRunning.String() && (l.State == nil || *l.ReportedGeneration != l.Generation)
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
type needs struct {
	kvm, directories bool
	abilities        []string
	memoryOnly       bool // of a container as it is: no maintenance is against that
	asker
}

// The abilities of an agent that a request can need. One without them would run the container, and leave out what it does not know.
const (
	abilityTmpfs              = "tmpfs"
	abilitySwap               = "swap"
	abilitySandbox            = "process-sandbox"
	abilityKeepOnPullFailure  = "keep-on-pull-failure"
	abilityManagedDirectories = "managed-directories"
)

func needsOf(r apigen.ContainerRequest) needs {
	need := needs{kvm: slices.Contains(r.Devices, apigen.ContainerDeviceDevKvm), directories: len(r.Directories) > 0}
	if len(r.Tmpfs) > 0 {
		need.abilities = append(need.abilities, abilityTmpfs)
	}
	if r.SwapMb != nil && *r.SwapMb > 0 {
		need.abilities = append(need.abilities, abilitySwap)
	}
	if is(r.ProcessSandbox) {
		need.abilities = append(need.abilities, abilitySandbox)
	}
	if is(r.KeepOnPullFailure) {
		need.abilities = append(need.abilities, abilityKeepOnPullFailure)
	}
	if slices.ContainsFunc(r.Directories, func(d apigen.ContainerDirectory) bool { return d.Name != "" || is(d.Cache) }) {
		need.abilities = append(need.abilities, abilityManagedDirectories)
	}
	return need
}

// tooOld is why the agent of a node cannot make a container as it was asked for, "" when it can.
func tooOld(room store.ListRoomsRow, need needs) string {
	if need.directories && !is(room.Directories) {
		return noDirectories
	}
	missing := slices.DeleteFunc(slices.Clone(need.abilities), func(a string) bool { return slices.Contains(room.Abilities, a) })
	if len(missing) > 0 {
		return "its agent does not know " + strings.Join(missing, ", ") + " yet and needs an update"
	}
	return ""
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
	}
	return tooOld(room, need)
}

// lacks is what a node has not that a container needs, as far as that is known, "" for nothing. Free memory does not help then.
func lacks(room store.ListRoomsRow, need needs) string {
	if need.kvm && room.DockerVersion != nil && !*room.Kvm { // without Docker's answer it is not known
		return noKVM
	}
	if room.SealingKey == nil { // its agent has never reported
		return ""
	}
	return tooOld(room, need)
}

// takers are the nodes whose memory a refused request can wait for: the zero value is all of them.
type takers struct {
	node  string   // the only one, or the first to wait for: who does not know nodes yet waits for this one, and not for any
	nodes []string // each, when there are several and not all
}

// takersOf are the takers of a request that names no node. fit are those that could take it now but for the memory, the best first.
func takersOf(rooms, fit []store.ListRoomsRow, need needs, asked int64) takers {
	able := slices.DeleteFunc(slices.Clone(rooms), func(room store.ListRoomsRow) bool { return lacks(room, need) != "" })
	if len(able) == len(rooms) {
		return takers{}
	}
	rank := func(room store.ListRoomsRow) int {
		at := slices.IndexFunc(fit, func(f store.ListRoomsRow) bool { return f.ID == room.ID })
		if at < 0 {
			at = len(rooms) // it is away
		}
		if room.MemoryTotalBytes == nil || usable(*room.MemoryTotalBytes, room.UsableMemoryMb) < asked {
			at += 2 * len(rooms) // it never has so much
		}
		return at
	}
	slices.SortStableFunc(able, func(a, b store.ListRoomsRow) int { return cmp.Compare(rank(a), rank(b)) })
	out := takers{node: able[0].ID}
	if len(able) > 1 {
		for _, room := range able {
			out.nodes = append(out.nodes, room.ID)
		}
	}
	return out
}

// noSpace refuses for want of memory. why is what setBelow says, "" when no setting is the reason.
// has is what the container has on its node already, in bytes.
func noSpace(memoryMb int32, most, has int64, by takers, why string) error {
	needed := max(int64(memoryMb)-has/mib, 1) // to be compared with LiveNode.FreeMemoryMb, which counts nothing as free that somebody has
	return &Refusal{Code: codeNoSpace, Message: spaceMessage(memoryMb, most, why), Node: by.node, Nodes: by.nodes, FreeMemoryNeededMb: &needed}
}

const codeNoSpace = "no-space"

func spaceMessage(memoryMb int32, most int64, why string) string {
	return fmt.Sprintf("no space available: %d MiB were asked for, and the most that a fitting node has free is %d MiB%s", memoryMb, max(most, 0)/mib, why)
}

func nodeUnfit(name, why string) error {
	return refusal("node-unfit", "the node %s cannot take it: %s", name, why)
}

func (w *work) situation(ctx context.Context, now time.Time) ([]store.ListRoomsRow, loads, error) {
	rooms, err := w.ListRooms(ctx)
	if err != nil {
		return nil, nil, err
	}
	if err := maintain(ctx, w.Queries, rooms, now); err != nil {
		return nil, nil, err
	}
	all, err := w.ListLoads(ctx)
	return rooms, all, err
}

// place is the node for a new container: the named one, or the one with the most free memory, the lowest id first. size is
// how many bytes the request adds to the wanted list, and used what the container has already on its node: it may run there
// while the database does not know it.
func (w *work) place(ctx context.Context, r apigen.ContainerRequest, who asker, named string, size int, used int64, now time.Time) (none store.ListRoomsRow, _ error) {
	rooms, all, err := w.situation(ctx, now)
	if err != nil {
		return none, err
	}
	known, need := rooms, needsOf(r)
	free := func(room store.ListRoomsRow) int64 {
		return all.free(room, "") + min(used, all.others(room))
	}
	asked, by := int64(r.MemoryMb)*mib, takers{node: named}
	candidates := known
	if named != "" {
		room := roomOf(rooms, named)
		if waitsFor(room, need) { // whatever else there is now, it can be waited for
			return none, w.maintained(ctx, noSpace(r.MemoryMb, 0, 0, by, ""), heldBack([]store.ListRoomsRow{room}, need, asked), who, now)
		}
		if why := cmp.Or(unfit(room, need, now), unwell(room)); why != "" {
			return none, nodeUnfit(room.TargetName, why)
		}
		rooms = []store.ListRoomsRow{room}
		candidates = rooms
	} else {
		if len(known) > 0 && !slices.ContainsFunc(known, func(room store.ListRoomsRow) bool { return lacks(room, need) == "" }) {
			return none, nodeUnfit(known[0].TargetName, lacks(known[0], need)+", and no other node can take it either")
		}
		rooms = slices.DeleteFunc(slices.Clone(known), func(room store.ListRoomsRow) bool {
			return inMaintenance(room) || unwell(room) != "" || unfit(room, needs{kvm: need.kvm, directories: need.directories}, now) != ""
		})
		able := slices.DeleteFunc(slices.Clone(rooms), func(room store.ListRoomsRow) bool { return tooOld(room, need) != "" })
		waits := slices.ContainsFunc(known, func(room store.ListRoomsRow) bool { return waitsFor(room, need) })
		waits = waits || slices.ContainsFunc(known, func(room store.ListRoomsRow) bool { return unwell(room) != "" && lacks(room, need) == "" })
		if len(rooms) > 0 && len(able) == 0 && !waits { // to wait for memory would not help
			return none, nodeUnfit(rooms[0].TargetName, tooOld(rooms[0], need)+", as do those of all other nodes that could take it")
		}
		rooms = able
		slices.SortStableFunc(rooms, func(a, b store.ListRoomsRow) int { return cmp.Compare(free(b), free(a)) })
		by = takersOf(known, rooms, need, asked)
	}
	refuse := func(err error) error {
		return w.maintained(ctx, withUnwell(err, candidates, need, now), heldBack(candidates, need, asked), who, now)
	}
	if len(rooms) == 0 {
		return none, refuse(noSpace(r.MemoryMb, 0, 0, by, ""))
	}
	var short error
	if most := free(rooms[0]); most < asked {
		why := ""
		for _, room := range rooms { // the first that would have had room without its setting
			if why == "" {
				why = setBelow(room, free(room), asked)
			}
		}
		short = noSpace(r.MemoryMb, most, min(used, all.others(rooms[0])), by, why)
	}
	if rooms, err = w.share(ctx, rooms, all, who, free, r.MemoryMb, by, short, now); err != nil {
		return none, refuse(err)
	}
	if slices.ContainsFunc(known, func(room store.ListRoomsRow) bool { return inMaintenance(room) && room.MemoryTurns }) { // it need not wait for that node any more
		if err := w.EndMemoryTurns(ctx, store.EndMemoryTurnsParams{ContainerID: who.container, Until: now.Add(-turnFor)}); err != nil {
			return none, err
		}
	}
	for _, room := range rooms {
		if free(room) < asked {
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

// errListFull has the code of the same refusal for services, and not that of the memory: whoever gets that waits for memory.
var errListFull = refusal("too-large", "the requests for containers on the node are together larger than its agent reads: make this one smaller, or give containers up there")

// listFull reports whether size more bytes are too many for the wanted list of a node.
func (w *work) listFull(ctx context.Context, node, without string, size int) (bool, error) {
	if without == "" {
		without = "00000000-0000-0000-0000-000000000000"
	}
	sum, err := w.SumWanted(ctx, store.SumWantedParams{NodeID: node, Without: without})
	return sum+int64(size) > maxWantedBytes, err
}

// stays checks that the node of a container can give it so much memory, and what else it needs. Nothing is asked of the node when
// the container has as much already: then a change waits for a node that is away. Only its agent has to know what the request has in any case.
func (w *work) stays(ctx context.Context, c store.Container, memoryMb int32, need needs, now time.Time) (room store.ListRoomsRow, _ error) {
	rooms, all, err := w.situation(ctx, now)
	if err != nil {
		return room, err
	}
	room = roomOf(rooms, c.NodeID)
	own := all.of(c.ID)
	if need.kvm && room.Kvm != nil && !*room.Kvm && !isAway(room, now) {
		return room, nodeUnfit(room.TargetName, noKVM)
	}
	if why := tooOld(room, need); why != "" {
		return room, nodeUnfit(room.TargetName, why)
	}
	anew, err := need.anew(room, c, takes(own))
	if err != nil {
		return room, err
	}
	enough := takes(own) && int64(memoryMb)*mib <= counted(own) && !anew
	if inMaintenance(room) && !need.memoryOnly && !(enough && onItsWay(own)) {
		if !room.Joined {
			return room, nodeUnfit(room.TargetName, unfit(room, need, now))
		}
		has := all.limits(room.ID, "") - all.limits(room.ID, c.ID)
		return room, w.maintained(ctx, noSpace(memoryMb, 0, has, takers{node: room.ID}, ""), heldBack([]store.ListRoomsRow{room}, need, int64(memoryMb)*mib), need.asker, now)
	}
	// What runs would end for one that cannot come. With a silent Docker nothing ends, and the change waits as it does for a node that is away.
	if why := unwell(room); why != "" && !need.memoryOnly && room.DockerVersion != nil {
		return room, nodeUnfit(room.TargetName, why)
	}
	if enough {
		return room, nil
	}
	if why := unfit(room, need, now); why != "" {
		return room, nodeUnfit(room.TargetName, why)
	}
	free, asked := all.free(room, c.ID), int64(memoryMb)*mib // what it has already counts as free for it
	var short error
	if free < asked {
		short = noSpace(memoryMb, free, free-all.free(room, ""), takers{node: room.ID}, setBelow(room, free, asked))
	}
	_, err = w.share(ctx, []store.ListRoomsRow{room}, all, need.asker, func(store.ListRoomsRow) int64 { return free }, memoryMb, takers{node: room.ID}, short, now)
	return room, err
}

func roomOf(rooms []store.ListRoomsRow, id string) store.ListRoomsRow {
	return rooms[slices.IndexFunc(rooms, func(room store.ListRoomsRow) bool { return room.ID == id })]
}
