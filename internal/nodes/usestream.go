package nodes

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/qits-integrations-golib/live"
)

const (
	// OwnerNode is a whole machine, by its name. Only the live stream has it beside the kinds of an Owner.
	OwnerNode = "node"
	// useRefused is the kind of the frame for what a caller may not see.
	useRefused = "refused"

	// MaxUseSubjects bounds what one connection of GET /nodes/api/use/live can ask for, and maxUseStreams the connections.
	MaxUseSubjects = 200
	maxUseStreams  = 256
	// MaxUseStreamsPerCaller bounds those of one person or service: a tab has one.
	MaxUseStreamsPerCaller = 16
	// betweenLists is the shortest time between two lists of one connection: each takes the lock that the reports of the agents need.
	betweenLists = 200 * time.Millisecond

	// watchFor is how long the agents go on reporting every 5 s without another word, and watchAgain how much of it is left when it is said again. So
	// the wanted lists change about once a minute while somebody looks.
	watchFor   = 2 * time.Minute
	watchAgain = time.Minute
	// useFreshFor is how old a node's last report may be, as at qits-observability: what is older is no use of now.
	useFreshFor = 5 * time.Minute
)

// useStream tells the open connections of GET /nodes/api/use/live what containers and nodes use, as the agents report it (nodes-153).
//
// It is in memory only. While two versions of this service run, a connection of one hears of the reports that the other gets nothing. That lasts until the
// old one ends, and with it its connections and the waiting calls of the agents. After a start the first watcher brings a report of each node at once.
type useStream struct {
	n        *Nodes
	hub      atomic.Pointer[live.Hub]
	watchers atomic.Int64 // connections that have asked for something

	mu    sync.Mutex
	until time.Time           // until when the agents report every 5 s
	nodes map[string]*nodeUse // by the id of the node
	rev   int64               // of the last report; each row has that of the report that changed it

	open    int            // connections, from their handshake on
	callers map[string]int // and those of each caller
}

type nodeUse struct {
	name       string
	heard      time.Time // when its last report of all containers came
	machine    *apigen.LiveNodeUse
	containers map[string]*containerUse // by Docker's id
}

type containerUse struct {
	owner Owner
	since time.Time // the start of this run
	row   apigen.LiveUseContainer
}

func newUseStream(n *Nodes) *useStream {
	return &useStream{n: n, nodes: map[string]*nodeUse{}, callers: map[string]int{}}
}

// start opens the stream until ctx ends.
func (s *useStream) start(ctx context.Context) {
	s.hub.Store(live.NewHub(ctx, live.Options{MaxStreams: maxUseStreams, Log: s.n.Log, Look: func(context.Context, time.Time) error {
		if s.watchers.Load() > 0 {
			s.watch()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.publish(s.sweep())
		return nil
	}}))
}

// watch has the agents report every 5 s for a while.
func (s *useStream) watch() {
	now := s.n.now()
	s.mu.Lock()
	again := s.until.Sub(now) < watchAgain
	if again {
		s.until = now.Add(watchFor).UTC().Truncate(time.Second)
	}
	s.mu.Unlock()
	if again {
		s.n.workload.tell()
	}
}

// watched is until when somebody looks, nil for nobody.
func (s *useStream) watched(now time.Time) *time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !now.Before(s.until) {
		return nil
	}
	until := s.until
	return &until
}

// take keeps a report and tells who looks at something in it. It waits for nobody. all says that it has every container of the node; else it has only some
// that ended.
func (s *useStream) take(u UsageOf, all bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := map[Owner]bool{}
	node := s.nodes[u.NodeID]
	if node == nil {
		node = &nodeUse{containers: map[string]*containerUse{}}
		s.nodes[u.NodeID] = node
	}
	if node.name != u.Node { // new, or renamed
		for _, c := range node.containers {
			c.row.Node, changed[c.owner] = u.Node, true
		}
		changed[Owner{OwnerNode, node.name}] = true
		node.name = u.Node
		if node.machine != nil {
			node.machine.Name = u.Node
		}
	}
	runs := map[string]bool{}
	for i, c := range u.Containers {
		had := node.containers[c.ID]
		if c.EndedAt != nil {
			if had != nil && !had.since.After(c.StartedAt) { // not a run after this one
				delete(node.containers, c.ID)
				changed[had.owner] = true
			}
			continue
		}
		runs[c.ID] = true
		if had != nil && had.row.SeenAt.After(c.At) {
			continue // a report that was overtaken
		}
		now := &containerUse{owner: u.Owners[i], since: c.StartedAt, row: apigen.LiveUseContainer{ID: c.ID, Name: c.Name, Node: u.Node, Version: c.Version, SeenAt: c.At, Use: figuresOf(c)}}
		if had != nil {
			if had.since.Equal(now.since) {
				now.row.Use.CpuCores = cores(had.row.Use.CpuSeconds, now.row.Use.CpuSeconds, had.row.SeenAt, c.At, had.row.Use.CpuCores)
			}
			changed[had.owner] = true
		}
		node.containers[c.ID] = now
		changed[now.owner] = true
	}
	if all {
		node.heard = s.n.now()
		for id, c := range node.containers {
			if !runs[id] {
				delete(node.containers, id)
				changed[c.owner] = true
			}
		}
	}
	if m := u.Machine; m != nil && (node.machine == nil || !node.machine.SeenAt.After(m.At)) {
		row := &apigen.LiveNodeUse{Name: u.Node, SeenAt: m.At, Cores: nil, CpuCores: nil, CpuSeconds: seconds(m.CpuMs), MemoryBytes: m.MemoryBytes, UsedBytes: m.UsedBytes, DiskReadBytes: m.ReadBytes, DiskWriteBytes: m.WriteBytes}
		if m.Cores != nil {
			n := int64(*m.Cores)
			row.Cores = &n
		}
		if had := node.machine; had != nil {
			row.CpuCores = cores(had.CpuSeconds, row.CpuSeconds, had.SeenAt, m.At, had.CpuCores)
		}
		node.machine = row
		changed[Owner{OwnerNode, u.Node}] = true
	}
	s.publish(changed)
}

// sweep forgets nodes that were not heard of for a while, and answers whose rows that changes.
func (s *useStream) sweep() map[Owner]bool {
	changed, now := map[Owner]bool{}, s.n.now()
	for id, node := range s.nodes {
		if now.Sub(node.heard) <= useFreshFor {
			continue
		}
		for _, c := range node.containers {
			changed[c.owner] = true
		}
		changed[Owner{OwnerNode, node.name}] = true
		delete(s.nodes, id)
	}
	return changed
}

// publish tells the open connections the rows of these.
func (s *useStream) publish(changed map[Owner]bool) {
	hub := s.hub.Load()
	if len(changed) == 0 || hub == nil {
		return
	}
	s.rev++
	if hub.Open() > 0 {
		hub.Publish(s.frames(changed, true)...)
	}
}

// frames are the rows of these, and with gone also an end for each that has none.
func (s *useStream) frames(of map[Owner]bool, gone bool) (out []live.Frame) {
	has, machines := map[Owner][]apigen.LiveUseContainer{}, map[Owner]bool{}
	for _, node := range s.nodes {
		if o := (Owner{OwnerNode, node.name}); of[o] && node.machine != nil {
			out = append(out, live.Frame{Kind: OwnerNode, ID: node.name, Row: *node.machine, Rev: s.rev})
			machines[o] = true
		}
		for _, c := range node.containers {
			if of[c.owner] {
				has[c.owner] = append(has[c.owner], c.row)
			}
		}
	}
	for owner := range of {
		list := has[owner]
		switch {
		case len(list) > 0:
			out = append(out, live.Frame{Kind: owner.Kind, ID: owner.ID, Row: rowOf(owner, list), Rev: s.rev})
		case gone && !machines[owner]:
			out = append(out, live.Frame{Kind: owner.Kind, ID: owner.ID, Gone: true, Rev: s.rev})
		}
	}
	return out
}

func rowOf(owner Owner, list []apigen.LiveUseContainer) apigen.LiveUse {
	slices.SortFunc(list, func(a, b apigen.LiveUseContainer) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	versions, perVersion := []apigen.LiveUseVersion{}, map[string][]apigen.LiveUseContainer{}
	if owner.Kind == OwnerDeployment {
		for _, c := range list {
			perVersion[deref(c.Version)] = append(perVersion[deref(c.Version)], c)
		}
	}
	for _, version := range slices.Sorted(maps.Keys(perVersion)) {
		versions = append(versions, apigen.LiveUseVersion{Version: orNil(version), Use: sumUse(perVersion[version])})
	}
	return apigen.LiveUse{Kind: owner.Kind, ID: owner.ID, Use: sumUse(list), Versions: versions, Containers: list}
}

// useKinds are the kinds that can be asked for.
var useKinds = []string{OwnerDeployment, OwnerWorkspace, OwnerRelease, OwnerOther, OwnerUnknown, OwnerNode}

// UseLive serves socket with what its client asks for, until that leaves or until, the expiry of its token. may says whether the caller may see a kind. An
// error that is a *Refusal is about a list that cannot be read.
func (n *Nodes) UseLive(ctx context.Context, socket live.Socket, may func(kind string) bool, until time.Time) error {
	s := n.use
	hub := s.hub.Load()
	if hub == nil {
		return live.ErrClosed
	}
	watching, last := false, time.Time{}
	defer func() {
		if watching {
			s.watchers.Add(-1)
		}
	}()
	return hub.ServeSocket(ctx, socket, live.SocketOptions{Until: until, Subscribe: func(ctx context.Context, message []byte) (live.Subscription, error) {
		select { // of those that come meanwhile the hub keeps the newest
		case <-time.After(betweenLists - time.Since(last)):
		case <-ctx.Done():
			return live.Subscription{}, ctx.Err()
		}
		last = time.Now()
		wanted, refused, list, err := useSubjects(message, may)
		if err != nil {
			return live.Subscription{}, err
		}
		if watches := len(wanted) > 0; watches != watching {
			if watching = watches; watches {
				s.watchers.Add(1)
			} else {
				s.watchers.Add(-1)
			}
		}
		if watching {
			s.watch()
		}
		return live.Subscription{
			List: list,
			Sees: func(f live.Frame) bool { return f.Kind == useRefused || wanted[Owner{f.Kind, f.ID}] },
			State: func(context.Context) ([]live.Frame, error) {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.publish(s.sweep())
				return append(s.frames(wanted, false), refused...), nil
			},
		}, nil
	}})
}

// OpenUse counts a connection of caller from its handshake on, before it has asked for anything, until left is called. The hub counts only those that have.
func (n *Nodes) OpenUse(caller string) (left func(), err error) {
	s := n.use
	if hub := s.hub.Load(); hub == nil {
		return nil, live.ErrClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.open >= maxUseStreams:
		return nil, live.ErrTooMany
	case s.callers[caller] >= MaxUseStreamsPerCaller:
		return nil, fmt.Errorf("%w: %d of one caller", live.ErrTooMany, MaxUseStreamsPerCaller)
	}
	s.open++
	s.callers[caller]++
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.open--
		if s.callers[caller]--; s.callers[caller] == 0 {
			delete(s.callers, caller)
		}
	}), nil
}

// useSubjects reads the message of a client: what it gets, the frames of what it does not, and the number of the list.
func useSubjects(message []byte, may func(kind string) bool) (map[Owner]bool, []live.Frame, int64, error) {
	var asked struct {
		Subscribe *[]struct{ Kind, ID string } `json:"subscribe"`
		List      int64                        `json:"list"`
	}
	if err := json.Unmarshal(message, &asked); err != nil || asked.Subscribe == nil {
		return nil, nil, 0, Invalid(`send {"subscribe":[{"kind":"...","id":"..."}]}`)
	}
	if len(*asked.Subscribe) > MaxUseSubjects {
		return nil, nil, 0, Invalid("%d subjects, more than %d", len(*asked.Subscribe), MaxUseSubjects)
	}
	wanted, refused := map[Owner]bool{}, []live.Frame{}
	for _, one := range *asked.Subscribe {
		switch {
		case one.Kind == "" || one.ID == "" || len(one.Kind) > 50 || len(one.ID) > 600:
			return nil, nil, 0, Invalid("a subject has a kind and an id")
		case slices.Contains(useKinds, one.Kind) && may(one.Kind):
			wanted[Owner(one)] = true
		default:
			refused = append(refused, live.Frame{Kind: useRefused, ID: one.Kind + "/" + one.ID, Row: map[string]string{"kind": one.Kind, "id": one.ID}})
		}
	}
	return wanted, refused, asked.List, nil
}

func seconds(ms *int64) *float64 {
	if ms == nil {
		return nil
	}
	s := float64(*ms) / 1000
	return &s
}

// cores is the average between two readings of one run, and last when the same reading came again.
func cores(before, now *float64, from, to time.Time, last *float64) *float64 {
	switch {
	case to.Equal(from):
		return last
	case before == nil || now == nil || *now < *before || !to.After(from):
		return nil
	}
	used := (*now - *before) / to.Sub(from).Seconds()
	return &used
}

func figuresOf(c apigen.AgentContainerUsage) apigen.LiveUseFigures {
	m := c.Memory
	f := apigen.LiveUseFigures{Running: 1, UsageBytes: m.CurrentBytes, WorkingSetBytes: m.AnonBytes, InUseBytes: m.InUseBytes, LimitBytes: m.LimitBytes, PeakBytes: m.PeakBytes,
		WorkingSetPeakBytes: m.HighestAnonBytes, InUsePeakBytes: m.HighestInUseBytes, OomKills: m.Kills, LimitHits: m.LimitHits, OomEvents: m.OutOfMemoryEvents,
		CpuCores: nil, CpuSeconds: seconds(c.CpuMs), DiskReadBytes: nil, DiskWriteBytes: nil}
	if c.Disk != nil {
		f.DiskReadBytes, f.DiskWriteBytes = &c.Disk.ReadBytes, &c.Disk.WriteBytes
	}
	return f
}

// sumUse adds up as qits-observability does: a sum with a part that is not known is not known, as a smaller number would look like the whole. Only the
// processors of a container that was read once are left out, and a peak is the highest of one container.
func sumUse(list []apigen.LiveUseContainer) (sum apigen.LiveUseFigures) {
	for i, c := range list {
		u := c.Use
		sum.Running++
		if i == 0 {
			sum.UsageBytes, sum.WorkingSetBytes, sum.InUseBytes, sum.LimitBytes, sum.CpuSeconds = u.UsageBytes, u.WorkingSetBytes, u.InUseBytes, u.LimitBytes, u.CpuSeconds
			sum.DiskReadBytes, sum.DiskWriteBytes, sum.CpuCores = u.DiskReadBytes, u.DiskWriteBytes, u.CpuCores
		} else {
			sum.UsageBytes, sum.WorkingSetBytes, sum.InUseBytes = plus(sum.UsageBytes, u.UsageBytes), plus(sum.WorkingSetBytes, u.WorkingSetBytes), plus(sum.InUseBytes, u.InUseBytes)
			sum.LimitBytes, sum.CpuSeconds = plus(sum.LimitBytes, u.LimitBytes), plus(sum.CpuSeconds, u.CpuSeconds)
			sum.DiskReadBytes, sum.DiskWriteBytes = plus(sum.DiskReadBytes, u.DiskReadBytes), plus(sum.DiskWriteBytes, u.DiskWriteBytes)
			if both := plus(sum.CpuCores, u.CpuCores); both != nil {
				sum.CpuCores = both
			} else {
				sum.CpuCores = cmp.Or(sum.CpuCores, u.CpuCores)
			}
		}
		sum.PeakBytes, sum.WorkingSetPeakBytes, sum.InUsePeakBytes = higher(sum.PeakBytes, u.PeakBytes), higher(sum.WorkingSetPeakBytes, u.WorkingSetPeakBytes), higher(sum.InUsePeakBytes, u.InUsePeakBytes)
		sum.OomKills, sum.LimitHits, sum.OomEvents = sum.OomKills+u.OomKills, sum.LimitHits+u.LimitHits, sum.OomEvents+u.OomEvents
	}
	return sum
}

func plus[N int64 | float64](a, b *N) *N {
	if a == nil || b == nil {
		return nil
	}
	sum := *a + *b
	return &sum
}

func higher(a, b *int64) *int64 {
	if a == nil || b != nil && *b > *a {
		return b
	}
	return a
}
