// Package cleanup finds what nobody on this node has used for some time: images of the platform, stopped containers of this agent that no list has, and networks that an agent
// made for the services of the swarm that this node acts for. It reports them, and removes them when the control service wants that.
//
// Only time counts in which the agent watched: after a week in which the machine was off nothing is due. Nothing is forced, and nothing is decided when anything could not be read. It has no code
// that removes a volume, a network of this machine or the cache of the builds, and it never says the name of an image that is not the platform's.
package cleanup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	lookEvery = 10 * time.Minute
	// mostCounted is the most that one look adds to a counter: the rest of the time nobody watched.
	mostCounted = 20 * time.Minute
	// between is the pause after a removal.
	between = 10 * time.Second
	// confirmedWithin is how old the word of the control service may be for the removal of a container or a network.
	confirmedWithin = 5 * time.Minute
)

// Host is what the loop has of the process around it: containers.Process.
type Host interface {
	Log() *slog.Logger
	Now() time.Time
	StateDir() string
	Changed()
	Listed() time.Time
}

// Options are for tests: the zero value is the real thing.
type Options struct {
	Docker *engine.Client
	// Tick is how often the loop looks at the clock.
	Tick time.Duration
	// Write is statefile.Write, which waits for the disk.
	Write func(path string, parts ...[]byte) error
}

// New makes the loop for containers.Join.
func New(o Options) func(*containers.Process) containers.Cleanup {
	return func(p *containers.Process) containers.Cleanup { return newLoop(p, o) }
}

// Loop is the loop.
type Loop struct {
	host   Host
	log    *slog.Logger
	docker *engine.Client
	tick   time.Duration
	save   func(path string, parts ...[]byte) error

	mu    sync.Mutex // the next two. Nobody holds it while Docker or the disk works.
	list  *control.WantedList
	shown control.ReportedCleanup

	// The rest is only Run's.
	notes       notes
	read        bool      // the notes were
	last        time.Time // the last complete look, by a clock that nobody sets while the agent runs
	nextLook    time.Time
	queue       []string // the keys of what is due, for removal one by one
	nextRemoval time.Time
	trouble     string   // that was logged
	runQueue    []string // the keys of what the run still has to remove
	runFor      int64    // its time, in seconds
}

func newLoop(h Host, o Options) *Loop {
	if o.Docker == nil {
		o.Docker = &engine.Client{}
	}
	if o.Write == nil {
		o.Write = statefile.Write
	}
	l := &Loop{host: h, log: h.Log(), docker: o.Docker, tick: cmp.Or(o.Tick, time.Second), save: o.Write, notes: emptyNotes()}
	_ = l.ready() // so that the first report has them. It is tried again.
	l.show()
	return l
}

// Run is of containers.Cleanup.
func (l *Loop) Run(ctx context.Context) error {
	tick := time.NewTicker(l.tick)
	defer tick.Stop()
	l.nextLook, l.queue = time.Time{}, nil
	l.interrupted() // after a fault this begins again
	for {
		l.turn(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
	}
}

// Take is of containers.Cleanup.
func (l *Loop) Take(list *control.WantedList) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.list = list
}

// Add is of containers.Cleanup.
func (l *Loop) Add(r *control.ContainersReport) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.shown
	if !l.withNetworks() {
		// A control service from before them may refuse the whole report because of one, also of one that was removed long ago.
		s.Found = slices.DeleteFunc(slices.Clone(s.Found), func(f control.FoundThing) bool { return f.Kind == control.CleanupNetwork })
		s.Removals = slices.DeleteFunc(slices.Clone(s.Removals), func(r control.CleanupRemoval) bool { return r.Kind == control.CleanupNetwork })
	}
	if s.Run != nil && (l.list == nil || l.list.Cleanup == nil || l.list.Cleanup.Run == nil || l.list.Cleanup.Run.ID != s.Run.ID) {
		s.Run = nil // only a control service that names it knows what that is
	}
	r.Cleanup = &s
}

// withNetworks says whether the list lets this node look for networks. The lock is held.
func (l *Loop) withNetworks() bool {
	return l.list != nil && l.list.Cleanup != nil && l.list.Cleanup.Networks != nil
}

// show makes the notes what is reported.
func (l *Loop) show() {
	r := l.notes.report()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.shown = r
}

// wanted is the list, nil when nothing is to be cleaned.
func (l *Loop) wanted() *control.WantedList {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.list == nil || l.list.Cleanup == nil {
		return nil
	}
	return l.list
}

// turn does what is due.
func (l *Loop) turn(ctx context.Context) {
	l.tendRun(ctx)
	list := l.wanted()
	if list == nil {
		l.queue = nil
		return
	}
	if !list.Cleanup.Remove {
		l.queue = nil
	}
	now := l.host.Now()
	switch {
	case !now.Before(l.nextLook):
		l.nextLook = now.Add(lookEvery)
		_, err := l.look(ctx)
		l.say(ctx, err)
	case l.running(): // nothing else goes meanwhile
		l.goOn(ctx, now)
	case len(l.queue) > 0 && !now.Before(l.nextRemoval):
		if err := l.next(ctx); err != nil {
			l.queue = nil // until the next look
			l.say(ctx, err)
		}
	}
}

// say logs a trouble once.
func (l *Loop) say(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	now := ""
	if err != nil {
		now = err.Error()
	}
	if now != "" && now != l.trouble {
		l.log.Warn("the cleanup cannot look at everything, and removes nothing until it can", "error", now)
	}
	l.trouble = now
}

// ready reads the notes when that has not been done.
func (l *Loop) ready() error {
	if l.read {
		return nil
	}
	n, err := loadNotes(l.host.StateDir())
	if errors.Is(err, errDamaged) {
		l.log.Error("the notes of the cleanup are not used: everything begins to count anew", "file", notesFile(l.host.StateDir()), "error", err)
	} else if err != nil {
		return fmt.Errorf("the notes cannot be read: %w", err)
	}
	l.notes, l.read, l.last = n, true, n.LookedAt
	l.interrupted()
	return nil
}

func (l *Loop) write() error {
	if err := l.notes.write(l.host.StateDir(), l.save); err != nil {
		return fmt.Errorf("the notes cannot be written: %w", err)
	}
	return nil
}

// view asks Docker for everything. The images and the networks come first: what begins to use one later is seen.
func (l *Loop) view(ctx context.Context) (v view, err error) {
	info, err := l.docker.Info(ctx)
	if err != nil {
		return v, err
	}
	if state := info.Swarm.LocalNodeState; state != "" && state != "inactive" && state != "active" {
		return v, fmt.Errorf("the swarm of this node is %q, so nobody knows what its services need", state)
	}
	if v.images, err = l.docker.Images(ctx); err != nil {
		return v, err
	}
	if info.SwarmRole() == "manager" {
		l.mu.Lock()
		networks := l.withNetworks()
		l.mu.Unlock()
		if networks && info.Swarm.Cluster.ID != "" {
			all, err := l.docker.Networks(ctx)
			if err != nil {
				return v, err
			}
			v.swarm, v.networks, v.attached = info.Swarm.Cluster.ID, made(all, info.Swarm.Cluster.ID), map[string]bool{}
		}
		services, err := l.docker.Services(ctx)
		if err != nil {
			return v, err
		}
		for _, s := range services {
			v.services = append(v.services, s.Image)
			v.before = append(v.before, s.PreviousSpec.Image())
			if v.attached == nil {
				continue
			}
			for _, id := range slices.Concat(s.Spec.NetworkIDs(), s.PreviousSpec.NetworkIDs()) {
				v.attached[id] = true
			}
			for _, a := range s.VirtualIPs {
				v.attached[a.NetworkID] = true
			}
		}
	}
	v.containers, err = l.docker.Containers(ctx)
	return v, err
}

// confirmed says whether the control service itself has said just now what is wanted.
func (l *Loop) confirmed() bool {
	at := l.host.Listed()
	age := l.host.Now().Sub(at)
	return !at.IsZero() && age >= 0 && age < confirmedWithin
}

// look counts, and finds what is due. What it has seen is nil when nothing is to be cleaned any more, and after an error.
func (l *Loop) look(ctx context.Context) (*view, error) {
	l.queue = nil
	if err := l.ready(); err != nil {
		return nil, err
	}
	at := l.host.Now()
	v, err := l.view(ctx)
	if err != nil {
		return nil, err
	}
	seen := l.host.Now() // what is new began at any time until now, so the next look counts from here
	list, confirmed := l.wanted(), l.confirmed()
	if list == nil {
		return nil, nil
	}
	passed := time.Duration(0)
	if !l.last.IsZero() {
		passed = min(max(at.Sub(l.last), 0), mostCounted)
	}
	n := &l.notes
	n.counters = n.after(v, list, int64(passed/time.Second), confirmed)
	things := judge(v, list, n.counters)
	for i := range things {
		if t := &things[i]; t.Kind == control.CleanupContainer {
			t.SizeBytes = l.written(ctx, t.ID)
			t.OwnBytes = t.SizeBytes
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	l.last, n.LookedAt = seen, seen
	n.Found, n.Others, n.Removals = found(things), others(v.images, n.Ours, list.Cleanup.RegistryPrefix), young(n.Removals, at)
	err = l.write()
	l.show()
	l.host.Changed() // else the service hears of it only with the next regular report
	if err != nil {
		return nil, err
	}
	l.reserve()
	if list.Cleanup.Remove {
		l.queue = l.order(things, confirmed, list.Cleanup.KeepNetworks)
	}
	return &v, nil
}

// written is what a container has written, nil when that is not known.
func (l *Loop) written(ctx context.Context, id string) *int64 {
	bytes, err := l.docker.WrittenBytes(ctx, id)
	if err != nil {
		return nil
	}
	return known(bytes)
}

// order gives the keys of what is due: containers first, as their images are free then, and what has failed before last, the longest ago first.
func (l *Loop) order(things []thing, confirmed, keepNetworks bool) (keys []string) {
	due := slices.DeleteFunc(slices.Clone(things), func(t thing) bool { return !removable(t, confirmed, keepNetworks) })
	tried := func(t thing) time.Time {
		r, _ := l.notes.failed(t)
		return r.At
	}
	slices.SortStableFunc(due, func(a, b thing) int {
		return cmp.Or(tried(a).Compare(tried(b)), strings.Compare(a.Kind, b.Kind), strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	for _, t := range due {
		keys = append(keys, t.key())
	}
	return keys
}

func removable(t thing, confirmed, keepNetworks bool) bool {
	if t.State != control.CleanupDue {
		return false
	}
	switch t.Kind {
	case control.CleanupImage:
		return true
	case control.CleanupNetwork:
		return confirmed && !keepNetworks
	default:
		return confirmed
	}
}

// next looks at the first of the queue once more, and removes it when it is still due. An error is not one of the thing: nothing more is removed then.
func (l *Loop) next(ctx context.Context) error {
	k := l.queue[0]
	l.queue = l.queue[1:]
	return l.remove(ctx, k, false)
}

// remove is next for one thing, also for one of the run, which has its own time.
func (l *Loop) remove(ctx context.Context, k string, ofRun bool) error {
	v, err := l.view(ctx)
	if err != nil {
		return err
	}
	list, confirmed := l.wanted(), l.confirmed()
	pause := between
	switch {
	case ofRun:
		if l.stops(list) != "" {
			return nil // tendRun ends it
		}
		list, pause = within(list, l.runFor), betweenInRun
	case list == nil || !list.Cleanup.Remove:
		l.queue = nil
		return nil
	}
	l.notes.counters = l.notes.between(v, list, confirmed) // what is used by now begins anew
	things := judge(v, list, l.notes.counters)
	i := slices.IndexFunc(things, func(t thing) bool { return t.key() == k })
	if i < 0 || !removable(things[i], confirmed, list.Cleanup.KeepNetworks) || ofRun && things[i].Kind == control.CleanupNetwork {
		return nil
	}
	t := things[i]
	defer func() { l.nextRemoval = l.host.Now().Add(pause) }()
	var gone bool
	switch t.Kind {
	case control.CleanupImage:
		gone, err = l.removeImage(ctx, t.image)
	case control.CleanupNetwork:
		gone, err = l.removeNetwork(ctx, t.ID)
	default:
		t.OwnBytes = l.written(ctx, t.ID)
		gone, err = l.removeContainer(ctx, t.ID)
	}
	if err != nil && ctx.Err() != nil {
		return ctx.Err() // it is tried again after the next start
	}
	switch {
	case err != nil:
		problem := cut(strings.Join(strings.Fields(engine.Words(err)), " "), control.MaxCleanupProblem)
		if before, again := l.notes.failed(t); !again || *before.Problem != problem {
			l.log.Warn("something unused cannot be removed; it is tried again", "kind", t.Kind, "name", t.Name, "error", problem)
		}
		l.notes.Removals = l.notes.with(t, l.host.Now(), nil, &problem)
		if ofRun {
			l.count(false, nil)
		}
	case !gone: // somebody else has done it
		return nil
	default:
		l.log.Info("something unused was removed", "kind", t.Kind, "name", t.Name)
		l.notes.Removals = l.notes.with(t, l.host.Now(), t.OwnBytes, nil)
		if ofRun {
			l.count(true, t.OwnBytes)
		}
		l.notes.Found = slices.DeleteFunc(slices.Clone(l.notes.Found), func(f control.FoundThing) bool { return f.Kind == t.Kind && f.ID == t.ID })
		delete(l.notes.Unused, k)
		delete(l.notes.Ours, t.ID)
	}
	err = l.write()
	l.show()
	l.host.Changed()
	return err
}

// removeContainer leaves its volumes, also those without a name. gone is false when somebody else has removed it.
func (l *Loop) removeContainer(ctx context.Context, id string) (gone bool, err error) {
	err = l.docker.Remove(ctx, id, engine.Removal{})
	switch {
	case err == nil:
		return true, nil
	case engine.IsNotFound(err), engine.IsRemovalInProgress(err):
		return false, nil
	}
	if _, now := l.docker.Inspect(ctx, id); engine.IsNotFound(now) { // the answer was lost, not the removal
		return true, nil
	}
	return false, err
}

// removeNetwork leaves it to Docker to refuse one that something has begun to use since the last look. gone is false when somebody else has removed it.
func (l *Loop) removeNetwork(ctx context.Context, id string) (gone bool, err error) {
	err = l.docker.RemoveSwarmNetwork(ctx, id)
	switch {
	case err == nil:
		return true, nil
	case engine.IsNotFound(err):
		return false, nil
	}
	if _, now := l.docker.Network(ctx, id); engine.IsNotFound(now) {
		if _, now = l.docker.SwarmNodes(ctx); now == nil { // the swarm answers, so it is gone: the answer was lost, not the removal
			return true, nil
		}
	}
	return false, err
}

// removeImage takes the names away one by one: the image goes with the last. By its ID Docker refuses one with several names. gone is false when somebody else has removed it.
func (l *Loop) removeImage(ctx context.Context, i engine.ListedImage) (gone bool, err error) {
	did := false
	remove := func(names ...string) error {
		for _, name := range names {
			err := l.docker.RemoveImage(ctx, name)
			if err != nil && !engine.IsNotFound(err) {
				return err
			}
			did = did || err == nil
		}
		return nil
	}
	switch {
	case len(i.RepoTags) > 0:
		err = remove(i.RepoTags...)
	case len(i.RepoDigests) > 0:
		err = remove(i.RepoDigests...)
	default:
		err = remove(i.ID)
	}
	now, there := l.docker.Image(ctx, i.ID)
	if err == nil && there == nil && len(i.RepoTags) > 0 && len(now.RepoTags) == 0 {
		// The digests of a repository of which it had no tag are left.
		left := slices.DeleteFunc(slices.Clone(now.RepoDigests), func(d string) bool { return !slices.Contains(i.RepoDigests, d) })
		if err = remove(left...); len(left) > 0 {
			_, there = l.docker.Image(ctx, i.ID)
		}
	}
	switch {
	case engine.IsNotFound(there):
		return did || err != nil, nil
	case err != nil:
		return false, err
	case there != nil:
		return false, there
	}
	return false, errors.New("Docker has taken its names away, and still has the image: another one was built on it, or it has got a new name")
}
