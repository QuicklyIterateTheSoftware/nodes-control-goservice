// Package services is the loop that makes the services of a Docker swarm look like the wanted list of the control service, on the one manager that the list is for.
//
// Each service has a worker of its own (worker.go). It looks at Docker, does one step (act.go, deploy.go), and looks again, until there is nothing to do. What it has begun is noted
// on disk (notes.go), so that a version is tried once, whatever becomes of the agent. Whether a version is a good one is decided by what Swarm says (judge.go). Around the workers, the
// look (look.go) reads the facts of the swarm, and is the only one that can say that something is not there any more.
//
// The label with the ID alone decides what is this network's. Nothing else is ever touched, but for the one service that a takeover names.
package services

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/redact"
)

const (
	lookEvery = containers.LookEvery
	// pollEvery is how often a service is looked at while something is under way.
	pollEvery = 2 * time.Second
	// tryAgain is the pause after something that Docker did not do and that says nothing of the version.
	tryAgain = 10 * time.Second
	// makeAgain is the pause after a service that is gone could not be made again.
	makeAgain = time.Minute
	// contactWithin is how old the last word of the control service may be when there are other managers, which could have been given the work.
	contactWithin = 2 * time.Minute

	pullsAtOnce = 3
	readsAtOnce = 4
)

// Host is what the loop has of the process around it: containers.Process.
type Host interface {
	Log() *slog.Logger
	Now() time.Time
	StateDir() string
	Changed()
	OpenService(w *control.WantedService) (containers.ServiceSecrets, error)
	Listed() time.Time
}

// Options are for tests: the zero value is the real thing.
type Options struct {
	Docker *engine.Client
	// Servers are the DNS servers of the machine.
	Servers func() []string
	// Socket is the group of Docker's socket, and whether that is there.
	Socket func() (group int, ok bool)
	// DaemonStart is when the Docker daemon that runs now started, zero when that is not known.
	DaemonStart func() time.Time
	// Sleep waits, and reports whether ctx goes on.
	Sleep func(ctx context.Context, d time.Duration) bool
	// Tick is how often the loop looks at the clock, and Poll takes the place of pollEvery.
	Tick, Poll time.Duration
	// SrvRoot overrides /srv for service directories in tests.
	SrvRoot string
	// Fchown overrides unix.Fchown for service directories in tests.
	Fchown func(fd, uid, gid int) error
}

// New makes the loop for containers.Join.
func New(o Options) func(*containers.Process) containers.Services {
	return func(p *containers.Process) containers.Services { return newLoop(p, o) }
}

// Loop is the loop.
type Loop struct {
	o      Options
	host   Host
	log    *slog.Logger
	docker *engine.Client
	wake   chan struct{}
	listen chan struct{} // follow the events now
	slots  chan struct{} // of the pulls
	reads  chan struct{} // of the questions to Docker about one service
	wg     sync.WaitGroup
	first  chan struct{} // closed when the first look is over, whatever it found
	over   sync.Once     // closes first

	mu       sync.Mutex // the rest. Nobody holds it while Docker or the disk works.
	ctx      context.Context
	notes    *notes // nil until they are read
	list     *control.WantedList
	wanted   map[string]*control.WantedService
	removals map[string]bool // of services, by the ID
	items    map[string]*item

	facts     facts
	ended     map[string]endedContainer // containers of tasks that have ended, by the ID: those never change
	applied   int64
	listening bool
	asked     int // for a look: 1 only at the containers of the tasks, 2 a whole one
	looks     containers.Looks
	sweep     bool // secrets may have become unused
	sweeping  bool

	networks map[string]string // the names by the IDs, which never change
	tooLarge map[string]uint64 // the version of each service whose live facts are too large, by the ID: that is in the log
}

// item is a service by the ID of its label, whether it is there or not.
type item struct {
	busy, dirty, forced bool // it has a worker; which has to look again; because of the list
	tried               bool // a worker looked at it
	failing             bool
	daemon              time.Time // of failing: the Docker daemon that it was tried with, zero after a fault of the agent
	again               time.Time // when to look, zero for no time of its own
	stop                context.CancelFunc
	stopFor             int64 // the generation whose pull that stops

	shown   *control.ReportedService
	docker  string   // the ID of the service that shown is about
	trouble string   // why it does not go on, for people
	uses    []string // the secrets that it is about to be sent with: they are not removed
	missing int      // how often something that the definition names was gone when the service was sent

	left   []control.FailedTask // of the version that Swarm rolled back: it forgets a task after some more of the same slot
	leftOf int64                // the generation of left

	hide  *redact.Redactor
	hides hides // what hide was made of

	hash   string // of the inspect document
	hashOf hides
}

type hides struct {
	want       *control.WantedService
	docker     string
	version    uint64
	generation int64
	tasks      int
}

func newLoop(h Host, o Options) *Loop {
	if o.Docker == nil {
		o.Docker = &engine.Client{}
	}
	if o.Servers == nil {
		o.Servers = servers("/etc/resolv.conf", "/run/systemd/resolve/resolv.conf")
	}
	if o.Socket == nil {
		o.Socket = groupOf(dockerSocket)
	}
	if o.DaemonStart == nil {
		o.DaemonStart = engine.DaemonStart()
	}
	if o.Sleep == nil {
		o.Sleep = agent.Wait
	}
	o.Tick, o.Poll = cmp.Or(o.Tick, time.Second), cmp.Or(o.Poll, pollEvery)
	return &Loop{o: o, host: h, log: h.Log(), docker: o.Docker, wake: make(chan struct{}, 1), listen: make(chan struct{}, 1), slots: make(chan struct{}, pullsAtOnce),
		first: make(chan struct{}), reads: make(chan struct{}, readsAtOnce), items: map[string]*item{}, sweep: true, ended: map[string]endedContainer{}, networks: map[string]string{}, tooLarge: map[string]uint64{}}
}

// Run is of containers.Services.
func (l *Loop) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	l.mu.Lock()
	l.ctx, l.listening = ctx, false
	l.mu.Unlock()
	defer func() {
		cancel()
		l.mu.Lock() // no worker begins after this
		l.mu.Unlock()
		l.wg.Wait()
	}()
	l.spawn(func() { l.follow(ctx) })
	tick := time.NewTicker(l.o.Tick)
	defer tick.Stop()
	l.ask(2, true)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-l.wake:
		case <-tick.C:
		}
		l.guard("the look at the swarm", func() { l.turn(ctx) })
	}
}

// ready reads the notes. Without them nothing can be done, as a version could be tried twice: the containers run on, and the control service hears that nothing is known of the swarm.
func (l *Loop) ready() bool {
	l.mu.Lock()
	have := l.notes != nil
	l.mu.Unlock()
	if have {
		return true
	}
	n, err := loadNotes(l.host.StateDir(), l.log)
	if err != nil {
		l.log.Error("the notes about the services cannot be read: nothing is done with services", "error", err)
		return false
	}
	l.mu.Lock()
	l.notes = n
	l.mu.Unlock()
	return true
}

// turn does what is due.
func (l *Loop) turn(ctx context.Context) {
	now := l.host.Now()
	l.mu.Lock()
	asked := l.asked
	if l.looks.Begin(now, asked == 2) {
		asked = 2
	}
	l.asked = 0
	if l.facts.manager && l.notes != nil {
		for id, it := range l.items {
			if !it.again.IsZero() && !now.Before(it.again) {
				l.kick(id, true)
			}
		}
	}
	l.mu.Unlock()
	if asked > 0 {
		defer l.over.Do(func() { close(l.first) }) // also after a fault, or nobody would get an answer
		readable := l.ready()
		l.look(ctx, asked == 2, readable)
	}
}

// looked waits until the first look is over, or ctx: before that nothing is known of the swarm, and a question would hear that it does not answer. The lock is not held.
func (l *Loop) looked(ctx context.Context) {
	select {
	case <-l.first:
	case <-ctx.Done():
	}
}

// Look is of containers.Services.
func (l *Loop) Look() { l.ask(2, true) }

// ask asks for a look, at once or with the next tick. It never waits.
func (l *Loop) ask(how int, atOnce bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.askNow(how, atOnce)
}

func (l *Loop) askNow(how int, atOnce bool) {
	l.asked = max(l.asked, how)
	if !atOnce {
		return
	}
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// spawn runs something beside the loop, unless that has ended.
func (l *Loop) spawn(do func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctx != nil && l.ctx.Err() == nil {
		l.wg.Go(do)
	}
}

// guard keeps a fault of this program where it is, and reports whether there was one.
func (l *Loop) guard(what string, do func()) (fault bool) {
	defer func() {
		if p := recover(); p != nil {
			// Not the value itself: nobody knows what is in it.
			l.log.Error("a fault of the agent", "in", what, "kind", fmt.Sprintf("%T", p), "stack", string(debug.Stack()))
			fault = true
		}
	}()
	do()
	return false
}

// Take is of containers.Services.
func (l *Loop) Take(list *control.WantedList) {
	wanted, removals := map[string]*control.WantedService{}, map[string]bool{}
	for i := range list.Services {
		wanted[list.Services[i].ID] = &list.Services[i]
	}
	for _, m := range list.Removals {
		if m.Kind == control.RemoveService {
			removals[m.ID] = true
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	before := l.list
	changed := map[string]bool{}
	for id, w := range wanted {
		if was := l.wanted[id]; reflect.DeepEqual(was, w) {
			wanted[id] = was // a worker sees by it that nothing has changed
		} else {
			changed[id] = true
		}
	}
	for id := range l.wanted {
		if wanted[id] == nil {
			changed[id] = true
		}
	}
	same := before != nil && len(changed) == 0 && reflect.DeepEqual(l.removals, removals)
	for id := range removals {
		if !l.removals[id] {
			changed[id] = true
		}
	}
	if before != nil && before.Network.ID != list.Network.ID || list.Revision < l.applied {
		l.applied = 0 // of another node, or of a database that was set back
	}
	l.list, l.wanted, l.removals = list, wanted, removals
	if same && l.applied == before.Revision {
		l.applied = list.Revision
		return
	}
	for id := range changed {
		if it := l.items[id]; it != nil && it.stop != nil && !isGeneration(wanted[id], it.stopFor) {
			it.stop()
		}
		if l.facts.manager && l.facts.swarm != "" && l.notes != nil {
			l.kick(id, true)
		}
	}
	if len(changed) > 0 || l.applied != list.Revision {
		l.askNow(2, true)
	}
}

// isGeneration says that a service is to run, in this generation or a later one: what has begun is finished before a later one.
func isGeneration(w *control.WantedService, generation int64) bool {
	return w != nil && w.Wanted == control.WantedRunning && w.Generation >= generation
}

// Add is of containers.Services.
func (l *Loop) Add(r *control.ContainersReport) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := &l.facts
	if !f.looked {
		return false
	}
	r.VolumeNames, r.ContainerNetworks, r.TaskContainers = slices.Clone(f.volumes), slices.Clone(f.containerNetworks), slices.Clone(f.containers)
	if r.Docker != nil {
		d := *r.Docker
		d.Swarm, d.SwarmNodeID = f.role, nil
		if f.node != "" {
			node := f.node
			d.SwarmNodeID = &node
		}
		r.Docker = &d
	}
	if !f.manager || f.swarm == "" || l.list == nil || !l.allTried() {
		return true
	}
	s := &control.ReportedSwarm{ID: f.swarm, Managers: f.managers, Nodes: slices.Clone(f.nodes), UpstreamDNS: slices.Clone(f.servers), Revision: l.applied, Unmanaged: slices.Clone(f.unmanaged),
		Services: []control.ReportedService{}}
	for _, it := range l.items {
		if it.shown == nil {
			continue
		}
		one := *it.shown
		if it.trouble != "" {
			trouble := it.trouble
			one.Problem = &trouble
		}
		s.Services = append(s.Services, one)
	}
	slices.SortFunc(s.Services, func(a, b control.ReportedService) int { return strings.Compare(a.ID, b.ID) })
	r.Swarm = s
	return true
}

// allTried says that nothing which is in the swarm, or in the list, was not looked at yet: else it would seem to be gone. The lock is held.
func (l *Loop) allTried() bool {
	for id := range l.wanted {
		if it := l.items[id]; it == nil && l.wanted[id].Wanted == control.WantedRunning {
			return false
		}
	}
	for _, it := range l.items {
		if !it.tried {
			return false
		}
	}
	return true
}

var errGone = errors.New("the service is not there")

// InspectService is of containers.Services.
func (l *Loop) InspectService(ctx context.Context, id string) ([]byte, string, error) {
	l.mu.Lock()
	docker, w := "", l.wanted[id]
	if it := l.items[id]; it != nil {
		docker = it.docker
	}
	l.mu.Unlock()
	if docker == "" {
		return nil, "", errGone
	}
	s, err := l.docker.Service(ctx, docker)
	if err != nil {
		return nil, "", err
	}
	if s.Labels[labelID] != id {
		return nil, "", errGone
	}
	raw, hash, err := document(&s, w, l.sealedValues(w))
	if err != nil {
		return nil, "", err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if it := l.items[id]; it != nil && it.docker == docker && it.shown != nil {
		shown := *it.shown // the old one was given away
		shown.InspectHash = &hash
		it.shown = &shown
	}
	return raw, hash, nil
}
