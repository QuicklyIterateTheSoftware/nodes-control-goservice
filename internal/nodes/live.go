package nodes

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
	"qits.wohlben.eu/qits-integrations-golib/live"
)

const (
	// The kinds of the frames of GET /nodes/api/live.
	liveContainer = "container"
	liveNode      = "node"
	// liveGap is the shortest time between two reads after commits.
	liveGap = 50 * time.Millisecond
	// liveReadTimeout bounds such a read.
	liveReadTimeout = 30 * time.Second
)

// liveContainers tells the open streams of GET /nodes/api/live what changes in the containers and in the free memory of the
// nodes (nodes-68).
//
// A commit only wakes run, which reads everything and publishes it; the hub sends a connection only what is new to it. No row
// has a column that grows with each change, so Rev counts the reads: each takes its number before it reads. A frame of an
// earlier read may hold a newer row than one of a later read only when a commit came in between, and that commit makes another
// read: by tellLive, and for one of another task by Watch. The looks of the hub see what comes with time alone, as a node that
// is away, and what a task from before nodes-68 writes.
type liveContainers struct {
	n       *Nodes
	hub     *live.Hub
	changed chan struct{} // holds one: something was committed since the last read began
	reads   atomic.Int64

	mu    sync.Mutex          // held for a whole read, so that the published reads are in order
	known map[string]struct{} // the containers that were there when last read, to see that one is gone
}

// StartLive opens the live stream until ctx ends, which ends every open stream at once.
func (n *Nodes) StartLive(ctx context.Context) {
	l := &liveContainers{n: n, changed: make(chan struct{}, 1), known: map[string]struct{}{}}
	l.hub = live.NewHub(ctx, live.Options{Log: n.Log, Look: func(ctx context.Context, _ time.Time) error { return l.read(ctx) }})
	n.live.Store(l)
	go l.run(ctx)
}

// tellLive says that a commit may have changed what the live stream has. It reads nothing and waits for nobody.
func (n *Nodes) tellLive() {
	l := n.live.Load()
	if l == nil || l.hub.Open() == 0 {
		return // whoever connects from now on reads what was committed
	}
	select {
	case l.changed <- struct{}{}:
	default:
	}
}

// ServeLive answers r with the containers of a service, or all with "", and the free memory of every node, and then with each
// change, until the caller leaves or until, the expiry of its token. An error means that nothing is written yet.
func (n *Nodes) ServeLive(w http.ResponseWriter, r *http.Request, service string, until time.Time) error {
	l := n.live.Load()
	if l == nil {
		return live.ErrClosed
	}
	return l.hub.Serve(w, r, live.Subscription{
		Until: until,
		Sees:  func(f live.Frame) bool { return f.Kind != liveContainer || service == "" || f.Scope == service },
		State: func(ctx context.Context) ([]live.Frame, error) {
			frames, err := l.frames(ctx, l.reads.Add(1))
			if err != nil {
				return nil, err
			}
			l.mu.Lock()
			defer l.mu.Unlock()
			for _, f := range frames {
				if f.Kind == liveContainer {
					l.known[f.ID] = struct{}{}
				}
			}
			return frames, nil
		},
	})
}

func (l *liveContainers) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.changed:
		}
		one, cancel := context.WithTimeout(ctx, liveReadTimeout)
		err := l.read(one)
		cancel()
		if err != nil && ctx.Err() == nil {
			l.n.Log.WarnContext(ctx, "the live streams get this change with the next look", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(liveGap):
		}
	}
}

// read publishes everything as it is now, and which containers are gone.
func (l *liveContainers) read(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	rev := l.reads.Add(1)
	frames, err := l.frames(ctx, rev)
	if err != nil {
		return err
	}
	there := map[string]struct{}{}
	for _, f := range frames {
		if f.Kind == liveContainer {
			there[f.ID] = struct{}{}
		}
	}
	for id := range l.known {
		if _, ok := there[id]; !ok {
			frames = append(frames, live.Frame{Kind: liveContainer, ID: id, Gone: true, Rev: rev})
		}
	}
	l.known = there
	l.hub.Publish(frames...)
	return nil
}

// frames reads everything, as the read with the number rev.
func (l *liveContainers) frames(ctx context.Context, rev int64) (out []live.Frame, _ error) {
	err := l.n.read(ctx, func(q *store.Queries) error {
		d, err := readContainersOf(ctx, q, nil)
		if err != nil {
			return err
		}
		all, err := q.ListLoads(ctx)
		if err != nil {
			return err
		}
		for _, c := range d.containers {
			v, err := l.n.viewContainer(c, d)
			if err != nil {
				return err
			}
			owner := c.RequestedBy // of a task from before nodes-68, or a person
			if c.Owner != nil {
				owner = *c.Owner
			}
			out = append(out, live.Frame{Kind: liveContainer, ID: c.ID, Row: liveView(v), Rev: rev, Scope: owner})
		}
		now := l.n.now()
		shared, err := readAllotments(ctx, q, now)
		if err != nil {
			return err
		}
		for _, id := range slices.Sorted(maps.Keys(d.rooms)) {
			room := d.rooms[id]
			out = append(out, live.Frame{Kind: liveNode, ID: room.ID, Rev: rev,
				Row: apigen.LiveNode{ID: room.ID, Target: room.TargetName, FreeMemoryMb: freeMemory(room, all, now),
					AllotmentsApply: room.AllotmentsApply, Services: shared.services(room, all, now)}})
		}
		return nil
	})
	return out, err
}

// freeMemory is what place would find free on a node for a new container, in MiB, or nil when the node takes none.
func freeMemory(room store.ListRoomsRow, all loads, now time.Time) *int64 {
	if unfit(room, needs{}, now) != "" {
		return nil
	}
	free := max(all.free(room, ""), 0) / mib
	return &free
}

func liveView(c apigen.Container) apigen.LiveContainer {
	return apigen.LiveContainer{ID: c.ID, Consumer: c.Consumer, Reference: c.Reference, Node: c.Node, Generation: c.Generation, Wanted: c.Wanted,
		State: c.State, LastState: c.LastState, StateSince: c.StateSince, StartedAt: c.StartedAt, FinishedAt: c.FinishedAt, ExitCode: c.ExitCode,
		OutOfMemory: c.OutOfMemory, Health: c.Health, Problem: c.Problem, ImageDigest: c.ImageDigest,
		MemoryMb: c.MemoryMb, MemoryChange: c.MemoryChange, MemoryInForce: c.MemoryInForce, MemoryWaits: c.MemoryWaits}
}
