package containers

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// Services handles the services of the swarm that this node is a manager of, beside a Loop for the containers. It is called as a Loop is.
type Services interface {
	Run(ctx context.Context) error
	Take(l *control.WantedList)
	// Add puts what is known of the swarm into a report that has the rest already, and is false while nobody has looked. It never waits.
	Add(r *control.ContainersReport) bool
	// Look asks for a look at the swarm soon: the node may have another role. It never waits.
	Look()
	ServiceInspector
	ServiceComparer
}

// Subnets reads which ranges of addresses are in use on this node, and makes it a swarm when that is wanted. It is called as a Loop is.
type Subnets interface {
	Run(ctx context.Context) error
	Take(l *control.WantedList)
	// Add puts what is known into a report, also before the first look. It never waits, and no report waits for it.
	Add(r *control.ContainersReport)
}

// Relays keeps the relay of the network that this node shares. It is called as a Loop is.
type Relays interface {
	Run(ctx context.Context) error
	Take(l *control.WantedList)
	// Line is how it does, for people; "" when nothing is shared. It never waits.
	Line() string
}

// Cleanup finds what nobody has used for some time, and removes it when that is wanted. It is called as a Loop is.
type Cleanup interface {
	Run(ctx context.Context) error
	Take(l *control.WantedList)
	// Add puts what was found and removed into a report, also before the first look. It never waits, and no report waits for it.
	Add(r *control.ContainersReport)
}

// Mirrors runs the mirror of the node for git, packages and images when that is wanted of the agent, and says how it does. It is called as a Loop is.
type Mirrors interface {
	Run(ctx context.Context) error
	Take(l *control.WantedList)
	// Add puts how the mirror does into a report, nothing before the first look. It never waits, and no report waits for it.
	Add(r *control.ContainersReport)
}

// ServiceInspector gives the inspect documents of services, as Loop.Inspect does for containers, with at most control.MaxServiceInspect bytes.
type ServiceInspector interface {
	InspectService(ctx context.Context, id string) (document []byte, hash string, err error)
}

// ServiceComparer says what a definition of a service would change, and changes nothing. What goes wrong is a Problem of the answer, and ctx ends when nobody waits any more.
type ServiceComparer interface {
	Compare(ctx context.Context, q control.ServiceQuestion) control.ServiceComparison
}

const (
	// servicesFirst is how long the first report waits for the look at the swarm. Without one it says that nothing is known of the swarm.
	servicesFirst = time.Minute
	// partAgain is the pause after a part beside the containers ended, which it should not.
	partAgain = 10 * time.Second
)

// Join makes one Loop of the one for the containers, the one for the services, the one for the subnets, the one for the relay, the one for the cleanup and the one for the mirror: each gets every list, and there is one report. What goes wrong with one does not touch the
// others, and only an end of the containers' loop ends the process.
func Join(containers func(*Process) (Loop, error), services func(*Process) Services, subnets func(p *Process, swarmed func()) Subnets, relays func(*Process) Relays, cleanup func(*Process) Cleanup, mirror func(*Process) Mirrors) func(*Process) (Loop, error) {
	return func(p *Process) (Loop, error) {
		l, err := containers(p)
		if err != nil {
			return nil, err
		}
		s := services(p)
		return &joint{Loop: l, services: s, subnets: subnets(p, s.Look), relays: relays(p), cleanup: cleanup(p), mirror: mirror(p), log: p.Log(), now: p.Now, changed: p.Changed}, nil
	}
}

type joint struct {
	Loop     // for the containers
	services Services
	subnets  Subnets
	relays   Relays
	cleanup  Cleanup
	mirror   Mirrors
	log      *slog.Logger
	now      func() time.Time
	changed  func()

	mu    sync.Mutex
	begun time.Time
}

func (j *joint) Run(ctx context.Context) error {
	j.mu.Lock()
	j.begun = j.now()
	j.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	wg.Go(func() { j.keep(ctx, "the loop for the services", j.services.Run) })
	wg.Go(func() { j.keep(ctx, "the loop for the subnets", j.subnets.Run) })
	wg.Go(func() { j.keep(ctx, "the loop for the relay", j.relays.Run) })
	wg.Go(func() { j.keep(ctx, "the loop for the cleanup", j.cleanup.Run) })
	wg.Go(func() { j.keep(ctx, "the loop for the mirror", j.mirror.Run) })
	wg.Go(func() {
		if agent.Wait(ctx, servicesFirst) {
			j.changed() // a report that waited for the services goes without them
		}
	})
	return j.Loop.Run(ctx)
}

// keep runs a part until ctx ends, and begins it again when it ended before.
func (j *joint) keep(ctx context.Context, what string, run func(context.Context) error) {
	for {
		err := j.guard(ctx, what, run)
		if ctx.Err() != nil {
			return
		}
		j.log.Error(what+" ended, and begins again", "error", err)
		if !agent.Wait(ctx, partAgain) {
			return
		}
	}
}

// guard keeps a fault of a part from the containers.
func (j *joint) guard(ctx context.Context, what string, run func(context.Context) error) (err error) {
	defer func() {
		if p := recover(); p != nil { // not the value itself: nobody knows what is in it
			err = fmt.Errorf("a fault of the agent: %T", p)
			j.log.Error("a fault of the agent", "in", what, "kind", fmt.Sprintf("%T", p), "stack", string(debug.Stack()))
		}
	}()
	return run(ctx)
}

func (j *joint) Take(l *control.WantedList) {
	j.Loop.Take(l)
	j.services.Take(l)
	j.subnets.Take(l)
	j.relays.Take(l)
	j.cleanup.Take(l)
	j.mirror.Take(l)
}

// Relay is for the status of the process.
func (j *joint) Relay() string { return j.relays.Line() }

func (j *joint) Report() (control.ContainersReport, bool) {
	r, ok := j.Loop.Report()
	j.subnets.Add(&r)
	j.cleanup.Add(&r)
	j.mirror.Add(&r)
	if !j.services.Add(&r) {
		j.mu.Lock()
		waits := j.begun.IsZero() || j.now().Sub(j.begun) < servicesFirst
		j.mu.Unlock()
		// Without a Docker the report says nothing of the swarm anyway. With one, a report without the swarm would say that this node is in none.
		ok = ok && (r.Docker == nil || !waits)
	}
	return r, ok
}

func (j *joint) Compare(ctx context.Context, q control.ServiceQuestion) control.ServiceComparison {
	return j.services.Compare(ctx, q)
}

func (j *joint) InspectService(ctx context.Context, id string) ([]byte, string, error) {
	return j.services.InspectService(ctx, id)
}
