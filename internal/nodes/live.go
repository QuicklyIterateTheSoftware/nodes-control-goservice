package nodes

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"reflect"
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
	liveService   = "service"
	// liveGap is the shortest time between two reads of the containers after commits, and serviceGap of the services.
	liveGap    = 50 * time.Millisecond
	serviceGap = 200 * time.Millisecond
	// liveReadTimeout bounds such a read.
	liveReadTimeout = 30 * time.Second
)

// liveStream tells the open streams of GET /nodes/api/live what changes in the containers and in the free memory of the nodes
// (nodes-68), and in the swarm services (nodes-73).
//
// Each of the two is read by itself, so that nothing about the services holds up what is said of the containers.
type liveStream struct {
	n     *Nodes
	hub   *live.Hub
	reads atomic.Int64

	containers, services *liveRows
	changes              *changesStream

	// taken is what the swarm services take of the nodes, for the rows of these: the read of the services leaves it here, so that the containers never wait for that one.
	taking sync.Mutex
	taken  []serviceLoad
	taker  int64 // the read that it is of, 0 for none yet
}

func (l *liveStream) loads() []serviceLoad {
	l.taking.Lock()
	defer l.taking.Unlock()
	return l.taken
}

// takes keeps what a read of the services found. Something new wakes the containers.
func (l *liveStream) takes(rev int64, loads []serviceLoad) {
	l.taking.Lock()
	defer l.taking.Unlock()
	if rev < l.taker {
		return
	}
	news := !reflect.DeepEqual(l.taken, loads)
	if l.taken, l.taker = loads, rev; !news {
		return
	}
	select {
	case l.containers.changed <- struct{}{}:
	default:
	}
}

// liveRows is one of them. A commit only wakes run, which reads everything and publishes it; the hub sends a connection only
// what is new to it. No row has a column that grows with each change, so Rev counts the reads: each takes its number before it
// reads. A frame of an earlier read may hold a newer row than one of a later read only when a commit came in between, and that
// commit makes another read: by tellLive, and for one of another task by Watch. The looks of the hub see what comes with time
// alone, as a node that is away, and what a task from before nodes-68 writes.
type liveRows struct {
	l       *liveStream
	kind    string // of the rows that can be gone
	gap     time.Duration
	frames  func(ctx context.Context, rev int64) ([]live.Frame, error)
	changed chan struct{} // holds one: something was committed since the last read began

	mu    sync.Mutex          // held for a whole read, so that the published reads are in order
	known map[string]struct{} // the rows of kind that were there when last read, to see that one is gone
}

// StartLive opens the live stream until ctx ends, which ends every open stream at once.
func (n *Nodes) StartLive(ctx context.Context) {
	l := &liveStream{n: n, changes: newChangesStream(ctx, n)}
	rows := func(kind string, gap time.Duration, frames func(context.Context, int64) ([]live.Frame, error)) *liveRows {
		return &liveRows{l: l, kind: kind, gap: gap, frames: frames, changed: make(chan struct{}, 1), known: map[string]struct{}{}}
	}
	l.containers, l.services = rows(liveContainer, liveGap, n.containerFrames), rows(liveService, serviceGap, n.serviceFrames)
	l.hub = live.NewHub(ctx, live.Options{Log: n.Log, Look: func(ctx context.Context, _ time.Time) error {
		return errors.Join(l.services.read(ctx), l.containers.read(ctx))
	}})
	n.use.start(ctx)
	n.live.Store(l)
	go l.containers.run(ctx)
	go l.services.run(ctx)
}

// tellLive says that a commit may have changed what the live stream has. It reads nothing and waits for nobody.
func (n *Nodes) tellLive() {
	l := n.live.Load()
	if l == nil || l.hub.Open() == 0 {
		return // whoever connects from now on reads what was committed
	}
	for _, rows := range []*liveRows{l.containers, l.services} {
		select {
		case rows.changed <- struct{}{}:
		default:
		}
	}
}

// ServeLive answers r with the containers and the swarm services of a service, or all with "", and the free memory of every
// node, and then with each change, until the caller leaves or until, the expiry of its token. An error means that nothing is
// written yet.
func (n *Nodes) ServeLive(w http.ResponseWriter, r *http.Request, service string, until time.Time) error {
	l := n.live.Load()
	if l == nil {
		return live.ErrClosed
	}
	return l.hub.Serve(w, r, live.Subscription{
		Until: until,
		Sees:  func(f live.Frame) bool { return f.Kind == liveNode || service == "" || f.Scope == service },
		State: func(ctx context.Context) ([]live.Frame, error) {
			services, err := l.services.state(ctx) // first: the rows of the nodes have what it finds
			if err != nil {
				return nil, err
			}
			containers, err := l.containers.state(ctx)
			return append(containers, services...), err
		},
	})
}

// state is everything as it is now, for one connection.
func (r *liveRows) state(ctx context.Context) ([]live.Frame, error) {
	frames, err := r.frames(ctx, r.l.reads.Add(1))
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range frames {
		if f.Kind == r.kind {
			r.known[f.ID] = struct{}{}
		}
	}
	return frames, nil
}

func (r *liveRows) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.changed:
		}
		one, cancel := context.WithTimeout(ctx, liveReadTimeout)
		err := r.read(one)
		cancel()
		if err != nil && ctx.Err() == nil {
			r.l.n.Log.WarnContext(ctx, "the live streams get this change with the next look", "of", r.kind, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.gap):
		}
	}
}

// read publishes everything as it is now, and which rows are gone.
func (r *liveRows) read(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rev := r.l.reads.Add(1)
	frames, err := r.frames(ctx, rev)
	if err != nil {
		return err
	}
	there := map[string]struct{}{}
	for _, f := range frames {
		if f.Kind == r.kind {
			there[f.ID] = struct{}{}
		}
	}
	for id := range r.known {
		if _, ok := there[id]; !ok {
			frames = append(frames, live.Frame{Kind: r.kind, ID: id, Gone: true, Rev: rev})
		}
	}
	r.known = there
	r.l.hub.Publish(frames...)
	return nil
}

// serviceFrames reads every swarm service, as the read with the number rev.
func (n *Nodes) serviceFrames(ctx context.Context, rev int64) (out []live.Frame, _ error) {
	var loads []serviceLoad
	err := n.read(ctx, func(q *store.Queries) error {
		d, err := readServices(ctx, q, nil)
		if err != nil {
			return err
		}
		if loads, err = readServiceLoads(ctx, q); err != nil {
			return err
		}
		for _, s := range d.services {
			v, err := n.viewService(s, d)
			if err != nil {
				return err
			}
			out = append(out, live.Frame{Kind: liveService, ID: s.ID, Row: liveServiceView(v), Rev: rev, Scope: deref(s.Owner)})
		}
		return nil
	})
	if err == nil {
		n.live.Load().takes(rev, loads)
	}
	return out, err
}

// liveServiceView has nothing that changes with each report, such as its time, and no log.
func liveServiceView(s apigen.Service) apigen.LiveService {
	withoutLogs(s.Result)
	return apigen.LiveService{ID: s.ID, Consumer: s.Consumer, Swarm: s.Swarm, Name: s.Name, Application: s.Application, Generation: s.Generation, Wanted: s.Wanted, State: s.State,
		LastState: s.LastState, StateSince: s.StateSince, Problem: s.Problem, Image: s.Image, Replicas: s.Replicas, Running: s.Running, Result: s.Result}
}

// containerFrames reads every container and node, as the read with the number rev.
func (n *Nodes) containerFrames(ctx context.Context, rev int64) (out []live.Frame, _ error) {
	err := n.read(ctx, func(q *store.Queries) error {
		d, err := readContainersOf(ctx, q, nil)
		if err != nil {
			return err
		}
		all, err := q.ListLoads(ctx)
		if err != nil {
			return err
		}
		for _, c := range d.containers {
			v, err := n.viewContainer(c, d)
			if err != nil {
				return err
			}
			owner := c.RequestedBy // of a task from before nodes-68, or a person
			if c.Owner != nil {
				owner = *c.Owner
			}
			out = append(out, live.Frame{Kind: liveContainer, ID: c.ID, Row: liveView(v), Rev: rev, Scope: owner})
		}
		now := n.now()
		shared, err := readPercents(ctx, q, now)
		if err != nil {
			return err
		}
		shared.swarm = n.live.Load().loads()
		rooms := slices.SortedFunc(maps.Values(d.rooms), func(a, b store.ListRoomsRow) int { return cmp.Compare(a.ID, b.ID) })
		if err := maintain(ctx, q, rooms, now); err != nil {
			return err
		}
		for _, room := range rooms {
			out = append(out, live.Frame{Kind: liveNode, ID: room.ID, Rev: rev,
				Row: apigen.LiveNode{ID: room.ID, Target: room.TargetName, FreeMemoryMb: freeMemory(room, all, now),
					AllotmentsApply: room.AllotmentsApply, Services: shared.services(room, all, now), Maintenance: maintenanceOf(room), Health: healthOf(room.Health, room.HealthSince)}})
		}
		return nil
	})
	return out, err
}

// freeMemory is what place would find free on a node for a new container, in MiB, or nil when the node takes none. The room is one that
// maintain has seen.
func freeMemory(room store.ListRoomsRow, all loads, now time.Time) *int64 {
	if inMaintenance(room) || unwell(room) != "" || unfit(room, needs{}, now) != "" {
		return nil
	}
	free := max(all.free(room, ""), 0) / mib
	return &free
}

func liveView(c apigen.Container) apigen.LiveContainer {
	return apigen.LiveContainer{ID: c.ID, Consumer: c.Consumer, Reference: c.Reference, Node: c.Node, Generation: c.Generation, Wanted: c.Wanted,
		State: c.State, LastState: c.LastState, StateSince: c.StateSince, StartedAt: c.StartedAt, FinishedAt: c.FinishedAt, ExitCode: c.ExitCode,
		OutOfMemory: c.OutOfMemory, Health: c.Health, Problem: c.Problem, PullFailed: c.PullFailed, ImageDigest: c.ImageDigest,
		MemoryMb: c.MemoryMb, MemoryChange: c.MemoryChange, MemoryInForce: c.MemoryInForce, MemoryWaits: c.MemoryWaits,
		StoppedByMaintenance: c.StoppedByMaintenance}
}
