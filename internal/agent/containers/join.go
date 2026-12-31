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
	ServiceLogger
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

// Managed collects the platform-owned Docker images, volumes, configs and secrets on this node.
type Managed interface {
	Run(ctx context.Context) error
	Take(l *control.WantedList)
	// Add puts the last collected inventory into a report. It never waits, and no report waits for it.
	Add(r *control.ContainersReport)
}

// BackupStore runs the embedded :443 mTLS backup store container on the configured backup host.
type BackupStore interface {
	Run(ctx context.Context) error
	Take(l *control.WantedList)
	// Add puts the live backup store state into a report. It never waits, and no report waits for it.
	Add(r *control.ContainersReport)
}

// Usage measures what all containers of the machine use. It is called as a Loop is, and its reports are calls of their own (nodes-146).
type Usage interface {
	Run(ctx context.Context) error
	// Due tells when there is something to send.
	Due() <-chan struct{}
	// Report is what to send now, nil for nothing. arrived is called with whether it did, before the next Report.
	Report() (u *control.ContainersUsage, arrived func(bool))
	// Watch says until when somebody looks at the figures, by this machine's clock. A time that has passed: nobody does.
	Watch(until time.Time)
}

// UsageLoop is optionally implemented by a Loop that measures. Its Usage is nil when it does not.
type UsageLoop interface{ Usage() Usage }

// Terminals executes interactive terminal sessions (EXEC and GLANCES) over outbound agent streams.
type Terminals interface {
	BootSweep(ctx context.Context)
	Serve(ctx context.Context, client *control.Client, openLogin func(sealed, sealedFor *string) (*Login, error), w control.WantedTerminal)
}

// TerminalServer is optionally implemented by a Loop to handle wanted terminals.
type TerminalServer interface {
	ServeTerminal(ctx context.Context, client *control.Client, openLogin func(sealed, sealedFor *string) (*Login, error), w control.WantedTerminal)
}

// ServiceInspector gives the inspect documents of services, as Loop.Inspect does for containers, with at most control.MaxServiceInspect bytes.
type ServiceInspector interface {
	InspectService(ctx context.Context, id string) (document []byte, hash string, err error)
}

// ServiceComparer says what a definition of a service would change, and changes nothing. What goes wrong is a Problem of the answer, and ctx ends when nobody waits any more.
type ServiceComparer interface {
	Compare(ctx context.Context, q control.ServiceQuestion) control.ServiceComparison
}

// ServiceLogger reads the end of the log of a swarm service. What goes wrong is a Problem of the answer, and ctx ends when nobody waits any more.
type ServiceLogger interface {
	ServiceLogs(ctx context.Context, q control.ServiceLogQuestion) control.ServiceLogAnswer
}

const (
	// servicesFirst is how long the first report waits for the look at the swarm. Without one it says that nothing is known of the swarm.
	servicesFirst = time.Minute
	// partAgain is the pause after a part beside the containers ended, which it should not.
	partAgain = 10 * time.Second
)

// Join makes one Loop of the one for the containers, the one for the services, the one for the subnets, the one for the relay, the one for the cleanup, the one for the mirror, the one for managed inventory, the terminal runner, the one that measures what containers use, and the backup store.
func Join(containers func(*Process) (Loop, error), services func(*Process) Services, subnets func(p *Process, swarmed func()) Subnets, relays func(*Process) Relays, cleanup func(*Process) Cleanup, mirror func(*Process) Mirrors, managed func(*Process) Managed, terminals func(*Process) Terminals, usage func(*Process) Usage, backupStore ...func(*Process) BackupStore) func(*Process) (Loop, error) {
	return func(p *Process) (Loop, error) {
		l, err := containers(p)
		if err != nil {
			return nil, err
		}
		s := services(p)
		var m Managed
		if managed != nil {
			m = managed(p)
		}
		var tm Terminals
		if terminals != nil {
			tm = terminals(p)
		}
		var u Usage
		if usage != nil {
			u = usage(p)
		}
		var bs BackupStore
		if len(backupStore) > 0 && backupStore[0] != nil {
			bs = backupStore[0](p)
		}
		return &joint{Loop: l, services: s, subnets: subnets(p, s.Look), relays: relays(p), cleanup: cleanup(p), mirror: mirror(p), managed: m, terminals: tm, usage: u, backupStore: bs, log: p.Log(), now: p.Now, changed: p.Changed}, nil
	}
}

type joint struct {
	Loop        // for the containers
	services    Services
	subnets     Subnets
	relays      Relays
	cleanup     Cleanup
	mirror      Mirrors
	managed     Managed
	terminals   Terminals
	usage       Usage
	backupStore BackupStore
	log         *slog.Logger
	now         func() time.Time
	changed     func()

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
	if j.terminals != nil {
		wg.Go(func() {
			_ = j.guard(ctx, "the terminal boot sweep", func(ctx context.Context) error {
				j.terminals.BootSweep(ctx)
				return nil
			})
		})
	}
	wg.Go(func() { j.keep(ctx, "the loop for the services", j.services.Run) })
	wg.Go(func() { j.keep(ctx, "the loop for the subnets", j.subnets.Run) })
	wg.Go(func() { j.keep(ctx, "the loop for the relay", j.relays.Run) })
	wg.Go(func() { j.keep(ctx, "the loop for the cleanup", j.cleanup.Run) })
	wg.Go(func() { j.keep(ctx, "the loop for the mirror", j.mirror.Run) })
	if j.managed != nil {
		wg.Go(func() { j.keep(ctx, "the loop for the managed inventory", j.managed.Run) })
	}
	if j.usage != nil {
		wg.Go(func() { j.keep(ctx, "the loop that measures the containers", j.usage.Run) })
	}
	if j.backupStore != nil {
		wg.Go(func() { j.keep(ctx, "the loop for the backup store", j.backupStore.Run) })
	}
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
	if j.managed != nil {
		j.managed.Take(l)
	}
	if j.backupStore != nil {
		j.backupStore.Take(l)
	}
}

// Usage is for the calls about what containers use.
func (j *joint) Usage() Usage { return j.usage }

// Relay is for the status of the process.
func (j *joint) Relay() string { return j.relays.Line() }

func (j *joint) Report() (control.ContainersReport, bool) {
	r, ok := j.Loop.Report()
	j.subnets.Add(&r)
	j.cleanup.Add(&r)
	j.mirror.Add(&r)
	if j.managed != nil {
		j.managed.Add(&r)
	}
	if j.backupStore != nil {
		j.backupStore.Add(&r)
	}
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

func (j *joint) ServiceLogs(ctx context.Context, q control.ServiceLogQuestion) control.ServiceLogAnswer {
	return j.services.ServiceLogs(ctx, q)
}

func (j *joint) InspectService(ctx context.Context, id string) ([]byte, string, error) {
	return j.services.InspectService(ctx, id)
}

func (j *joint) ServeTerminal(ctx context.Context, client *control.Client, openLogin func(sealed, sealedFor *string) (*Login, error), w control.WantedTerminal) {
	if j.terminals != nil {
		j.terminals.Serve(ctx, client, openLogin, w)
	}
}
