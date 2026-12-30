// Package runner is the loop that makes the Docker of a node look like the wanted list of the control service.
//
// Each container has a worker of its own, which looks at Docker, decides on one step (decide.go), does it (act.go), and looks
// again, until there is nothing to do. Workers of different containers run at the same time. Around them, the look (look.go)
// lists everything that has the label now and then, and is the only one that can say that something is not there any more.
//
// The label with the ID alone decides what is this network's. Nothing else is ever touched.
package runner

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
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
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/resources"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	lookEvery    = containers.LookEvery
	measureEvery = 15 * time.Second
	sizesEvery   = 15 * time.Minute
	// ownAfter is how long a daemon has to go on after an exit until that counts as the container's own.
	ownAfter = 30 * time.Second
	// tryAgain is the pause after something that Docker did not do and that is no failure of the container.
	tryAgain = 10 * time.Second
	// memoryAgain is the pause after Docker refused a limit.
	memoryAgain = 5 * time.Minute
	// tellPull is how often the progress of a pull is worth a report.
	tellPull = 2 * time.Second

	pullsAtOnce = 3
	readsAtOnce = 16
)

// Host is what the loop has of the process around it: containers.Process.
type Host interface {
	Log() *slog.Logger
	Now() time.Time
	StateDir() string
	Changed()
	Open(c *control.WantedContainer) (containers.Secrets, error)
}

// Options are for tests: the zero value is the real thing.
type Options struct {
	Docker *engine.Client
	// DaemonStart is when the Docker daemon that runs now started, zero when that is not known.
	DaemonStart func() time.Time
	// Device is the group of a device of the machine, and whether that is there.
	Device func(path string) (group int, ok bool)
	// Lstat looks at a path of the machine without following a link at its end.
	Lstat func(path string) (fs.FileInfo, error)
	// Memory is what is in use on the machine, without the files that Linux only keeps in memory.
	Memory func() (used int64, err error)
	// Free is how many bytes an unprivileged program can still write to the file system of a directory.
	Free func(dir string) (int64, error)
	// Sleep waits, and reports whether ctx goes on.
	Sleep func(ctx context.Context, d time.Duration) bool
	// Tick is how often the loop looks at the clock.
	Tick time.Duration
	// Write is statefile.Write, which waits for the disk.
	Write func(path string, parts ...[]byte) error
	// SrvRoot overrides /srv for managed/cache container directories in tests.
	SrvRoot string
	// Fchown overrides unix.Fchown for managed/cache container directories in tests.
	Fchown func(fd, uid, gid int) error
}

// New makes the loop for containers.Options.
func New(o Options) func(*containers.Process) (containers.Loop, error) {
	return func(p *containers.Process) (containers.Loop, error) { return newRunner(p, o) }
}

// Runner is the loop.
type Runner struct {
	o      Options
	host   Host
	log    *slog.Logger
	docker *engine.Client
	notes  *notes
	wake   chan struct{}
	listen chan struct{} // follow the events now
	slots  chan struct{} // of the pulls
	reads  chan struct{} // of the questions to Docker about one container
	papers chan struct{} // of the inspect documents that are taken apart
	wg     sync.WaitGroup

	mu       sync.Mutex // the rest. Nobody holds it while Docker or the disk works.
	ctx      context.Context
	list     *control.WantedList
	wanted   map[string]*control.WantedContainer
	removals map[control.Removal]bool
	items    map[string]*item
	pulls    map[string]*pull
	locks    map[string]*lock

	engine    *control.Docker
	apparmor  bool
	volumes   []engine.Volume
	sizes     map[string]int64
	applied   int64
	settled   bool      // the notes fit the list: before that nothing is done
	noNotes   bool      // they cannot be written
	seen      bool      // everything there was looked at once
	silent    bool      // Docker did not answer the last time
	untold    bool      // nor before, since the start, and it may still be only slow: no report says so yet
	answered  time.Time // the last good look, or the start
	root      string    // where Docker keeps its files
	health    health
	disked    time.Time // when the disk was last measured
	disking   bool
	everUp    bool
	listening bool
	looking   bool
	asked     int // for a look: 1 a short one, 2 a whole one
	looks     containers.Looks
	measured  time.Time
	sized     time.Time
	machine   *control.MachineMemory // the last good measurement, at machineAt
	machineAt time.Time
	measuring bool
	sizing    bool
	clearing  bool
	told      time.Time
	inUse     map[string]bool // volumes about which it was said
}

// item is a container by the ID of its label, whether it is there or not.
type item struct {
	busy, dirty, forced bool // it has a worker; which has to look again; because of the list
	tried               bool // a worker looked at it
	failing             bool
	daemon              time.Time // of failing: the Docker daemon that it was tried with, zero after a fault of the agent
	again               time.Time // when to look, zero for no time of its own
	listed              *engine.Container

	shown    *control.ReportedContainer
	docker   string   // the ID of the container that shown is about
	mounts   []string // the volumes of all its containers
	running  string   // the ID of the container that is measured
	used     *int64
	trouble  string // why it does not go on, for people
	digest   string
	digestOf string

	stopLook  context.CancelFunc // of mayShrink
	stopPull  context.CancelFunc
	pullOf    string // the image that it waits for
	pull      *pull
	vanished  int // how often the image of a generation was not there after all
	vanishedG int64

	exit     run // the last exit that was seen, and when
	exitSeen time.Time
	outlived run // a run that went on while the daemon started anew at outlivedAt
	survived time.Time
	refused  refusal
	limit    limit // the last one that was seen in force, of a number that is known
	held     held
	sending  int64 // the limit, in bytes, that Docker is told now, 0 for none
}

// held is what is known of the memory limit that the kernel has for a container. Docker's inspect does not tell it: that has a new
// limit before the kernel does. The zero value, as after a start of the agent, is that nothing is known.
type held struct {
	container string
	most      int64 // the largest that it can be, in bytes
	sure      bool  // it is that one: Docker has answered the last change, or the start
}

// known reports whether anything is known of this container.
func (h held) known(d *engine.Details) bool { return h.container == d.ID && h.most > 0 }

// is reports whether the limit that Docker shows is the one that the kernel has.
func (h held) is(d *engine.Details) bool { return h.sure && h.container == d.ID && h.most == d.Memory }

// limit is a memory limit in force.
type limit struct {
	container     string
	bytes, change int64
}

// refusal is of a limit of the memory: Docker did not take it, or it would kill something now.
type refusal struct {
	container string
	bytes     int64
	until     time.Time // when it is tried again
	text      string
	looks     int // how often mayShrink refused it
}

type lock struct {
	mu    sync.Mutex
	users int
}

func newRunner(h Host, o Options) (*Runner, error) {
	if o.Docker == nil {
		o.Docker = &engine.Client{}
	}
	if o.DaemonStart == nil {
		o.DaemonStart = engine.DaemonStart()
	}
	if o.Device == nil {
		o.Device = device
	}
	if o.Lstat == nil {
		o.Lstat = os.Lstat
	}
	if o.Memory == nil {
		o.Memory = func() (int64, error) {
			m, err := (&resources.Reader{}).Memory()
			return m.UsedBytes, err
		}
	}
	if o.Free == nil {
		o.Free = free
	}
	if o.Sleep == nil {
		o.Sleep = agent.Wait
	}
	if o.Write == nil {
		o.Write = statefile.Write
	}
	o.Tick = cmp.Or(o.Tick, time.Second)
	n, err := loadNotes(h.StateDir(), h.Log(), o.Write)
	if err != nil {
		return nil, err
	}
	return &Runner{o: o, host: h, log: h.Log(), docker: o.Docker, notes: n, answered: h.Now(),
		wake: make(chan struct{}, 1), listen: make(chan struct{}, 1), slots: make(chan struct{}, pullsAtOnce),
		reads: make(chan struct{}, readsAtOnce), papers: make(chan struct{}, 1),
		items: map[string]*item{}, pulls: map[string]*pull{}, locks: map[string]*lock{}, inUse: map[string]bool{}}, nil
}

// Run is of containers.Loop.
func (r *Runner) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.ctx = ctx
	r.mu.Unlock()
	defer func() {
		cancel()
		r.mu.Lock() // no worker begins after this
		r.mu.Unlock()
		r.wg.Wait()
	}()
	r.begin(func() { r.follow(ctx) })
	r.ask(true)
	tick := time.NewTicker(r.o.Tick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-r.wake:
		case <-tick.C:
		}
		r.guard("the look at Docker", func() { r.turn(ctx) })
	}
}

// turn does what is due.
func (r *Runner) turn(ctx context.Context) {
	now := r.host.Now()
	r.mu.Lock()
	for id, it := range r.items {
		if !it.again.IsZero() && !now.Before(it.again) {
			r.kick(id, true)
		}
	}
	asked := r.asked
	if r.looks.Begin(now, asked == 2) {
		asked = 2
	}
	r.asked = 0
	if asked > 0 {
		r.looking = true
		defer func() {
			r.mu.Lock()
			r.looking = false
			r.mu.Unlock()
		}()
	}
	r.mu.Unlock()
	if asked > 0 {
		r.look(ctx, asked == 2)
	}
	r.measure(ctx)
}

// ask asks for a look. It never waits.
func (r *Runner) ask(whole bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.askNow(whole)
}

func (r *Runner) askNow(whole bool) {
	r.asked = max(r.asked, 1)
	if whole {
		r.asked = 2
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// begin runs something beside the loop, unless that has ended.
func (r *Runner) begin(do func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.spawn(do)
}

// spawn is begin with the lock held.
func (r *Runner) spawn(do func()) {
	if r.ctx != nil && r.ctx.Err() == nil {
		r.wg.Go(do)
	}
}

// guard keeps a fault of this program where it is, and reports whether there was one.
func (r *Runner) guard(what string, do func()) (fault bool) {
	defer func() {
		if p := recover(); p != nil {
			// Not the value itself: nobody knows what is in it.
			r.log.Error("a fault of the agent", "in", what, "kind", fmt.Sprintf("%T", p), "stack", string(debug.Stack()))
			fault = true
		}
	}()
	do()
	return false
}

// Take is of containers.Loop.
func (r *Runner) Take(l *control.WantedList) {
	wanted, removals := map[string]*control.WantedContainer{}, map[control.Removal]bool{}
	for i := range l.Containers {
		wanted[l.Containers[i].ID] = &l.Containers[i]
	}
	for _, m := range l.Removals {
		removals[m] = true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	before, was := r.list, r.wanted
	changed := map[string]bool{}
	for id, w := range wanted {
		if !reflect.DeepEqual(was[id], w) {
			changed[id] = true
		}
	}
	for id := range was {
		if wanted[id] == nil {
			changed[id] = true
		}
	}
	same := before != nil && before.Network == l.Network && len(changed) == 0 && reflect.DeepEqual(r.removals, removals)
	for m := range removals {
		if m.Kind == control.RemoveContainer && !r.removals[m] {
			changed[m.ID] = true
		}
	}
	if before != nil && before.Network.ID != l.Network.ID || l.Revision < r.applied {
		r.applied = 0 // of another node, or of a database that was set back
	}
	if before == nil { // what was found without a list is told only once it is known what that means
		r.seen = false
		for _, it := range r.items {
			it.tried = false
		}
	}
	r.list, r.wanted, r.removals = l, wanted, removals
	// Before it has settled, 0 is no revision that was carried out, and the look that is under way is not for this list.
	if same && r.settled && r.applied == before.Revision {
		r.applied = l.Revision // a question about logs, most of the time
		return
	}
	for id := range changed {
		if it := r.items[id]; it != nil && it.stopPull != nil && !stillPulls(wanted[id], it.pullOf) {
			it.stopPull()
		}
		if it := r.items[id]; it != nil && it.stopLook != nil {
			it.stopLook()
		}
		// With this list the service goes by what the reports say, and no more by the raise that this one takes back.
		if it := r.items[id]; it != nil && it.sending > it.held.most {
			r.unknownLimit(it)
		}
		if r.settled {
			r.kick(id, true)
		}
	}
	r.askNow(false)
}

func stillPulls(w *control.WantedContainer, image string) bool {
	return w != nil && w.Wanted == control.WantedRunning && w.Spec.Image == image
}

// Report is of containers.Loop.
func (r *Runner) Report() (control.ContainersReport, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := control.ContainersReport{Revision: r.applied, Containers: []control.ReportedContainer{}, Volumes: []control.ReportedVolume{}}
	if r.engine != nil && r.seen {
		d := *r.engine
		out.Docker = &d
	}
	out.Health = r.problems()
	if r.machine != nil && r.host.Now().Sub(r.machineAt) < machineFor {
		m := *r.machine
		out.Memory = &m
	}
	for id, it := range r.items {
		if c, ok := it.report(id); ok {
			out.Containers = append(out.Containers, c)
		}
	}
	slices.SortFunc(out.Containers, func(a, b control.ReportedContainer) int { return strings.Compare(a.ID, b.ID) })
	// The service refuses a report with an ID in it twice.
	had := map[string]bool{}
	for _, v := range r.volumes {
		id := v.Labels[labelID]
		if had[id] {
			continue
		}
		had[id] = true
		one := control.ReportedVolume{ID: id, Name: cmp.Or(v.Labels[labelVolume], v.Name), DockerName: v.Name, Consumer: v.Labels[labelConsumer], Shared: isShared(v.Name)}
		if n, ok := r.sizes[v.Name]; ok && n >= 0 {
			one.SizeBytes = &n
		}
		out.Volumes = append(out.Volumes, one)
	}
	return out, r.seen || r.silent && !r.untold
}

// report is the container as it is told.
func (it *item) report(id string) (c control.ReportedContainer, ok bool) {
	switch {
	case it.shown != nil:
		c = *it.shown
	case it.listed != nil && !it.tried:
		return listedOnly(id, it.listed), true
	default:
		return c, false
	}
	if it.pull != nil {
		c.State = control.StatePulling
		if p := it.pull.now; p.Layers > 0 {
			c.Pull = &control.Pull{Layers: p.Layers, LayersDone: p.LayersDone, Bytes: p.Bytes, BytesDone: p.BytesDone}
		}
	}
	if it.used != nil {
		used := *it.used
		c.MemoryUsedBytes = &used
	}
	if c.Problem == nil && it.trouble != "" {
		trouble := it.trouble
		c.Problem = &trouble
	}
	return c, true
}

// Inspect is of containers.Loop.
func (r *Runner) Inspect(ctx context.Context, id string) ([]byte, string, error) {
	r.mu.Lock()
	docker := ""
	if it := r.items[id]; it != nil {
		docker = it.docker
	}
	r.mu.Unlock()
	if docker == "" {
		return nil, "", fmt.Errorf("there is no container for %s", id)
	}
	d, err := r.docker.Inspect(ctx, docker)
	if err != nil {
		return nil, "", err
	}
	raw, hash, err := r.document(ctx, d)
	if err != nil {
		return nil, "", err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if it := r.items[id]; it != nil && it.docker == docker && it.shown != nil {
		shown := *it.shown // the old one was given away
		shown.InspectHash = &hash
		it.shown = &shown
	}
	return raw, hash, nil
}

// holdName lets only one at a time work on a thing of Docker that has a name.
func (r *Runner) holdName(name string) (release func()) {
	r.mu.Lock()
	l := r.locks[name]
	if l == nil {
		l = &lock{}
		r.locks[name] = l
	}
	l.users++
	r.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		r.mu.Lock()
		defer r.mu.Unlock()
		if l.users--; l.users == 0 {
			delete(r.locks, name)
		}
	}
}
