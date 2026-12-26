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
	ServiceInspector
}

// ServiceInspector gives the inspect documents of services, as Loop.Inspect does for containers, with at most control.MaxServiceInspect bytes.
type ServiceInspector interface {
	InspectService(ctx context.Context, id string) (document []byte, hash string, err error)
}

const (
	// servicesFirst is how long the first report waits for the look at the swarm. Without one it says that nothing is known of the swarm.
	servicesFirst = time.Minute
	// servicesAgain is the pause after the services' part ended, which it should not.
	servicesAgain = 10 * time.Second
)

// Join makes one Loop of the one for the containers and the one for the services: both get each list, and there is one report. What goes wrong with the services does not
// touch the containers, and the other way round only an end of the containers' loop ends the process.
func Join(containers func(*Process) (Loop, error), services func(*Process) Services) func(*Process) (Loop, error) {
	return func(p *Process) (Loop, error) {
		l, err := containers(p)
		if err != nil {
			return nil, err
		}
		return &both{Loop: l, services: services(p), log: p.Log(), now: p.Now, changed: p.Changed}, nil
	}
}

type both struct {
	Loop     // for the containers
	services Services
	log      *slog.Logger
	now      func() time.Time
	changed  func()

	mu    sync.Mutex
	begun time.Time
}

func (b *both) Run(ctx context.Context) error {
	b.mu.Lock()
	b.begun = b.now()
	b.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	wg.Go(func() {
		for {
			err := b.runServices(ctx)
			if ctx.Err() != nil {
				return
			}
			b.log.Error("the loop for the services ended, and begins again", "error", err)
			if !agent.Wait(ctx, servicesAgain) {
				return
			}
		}
	})
	wg.Go(func() {
		if agent.Wait(ctx, servicesFirst) {
			b.changed() // a report that waited for the services goes without them
		}
	})
	return b.Loop.Run(ctx)
}

// runServices keeps a fault of theirs from the containers.
func (b *both) runServices(ctx context.Context) (err error) {
	defer func() {
		if p := recover(); p != nil { // not the value itself: nobody knows what is in it
			err = fmt.Errorf("a fault of the agent: %T", p)
			b.log.Error("a fault of the agent", "in", "the loop for the services", "kind", fmt.Sprintf("%T", p), "stack", string(debug.Stack()))
		}
	}()
	return b.services.Run(ctx)
}

func (b *both) Take(l *control.WantedList) {
	b.Loop.Take(l)
	b.services.Take(l)
}

func (b *both) Report() (control.ContainersReport, bool) {
	r, ok := b.Loop.Report()
	if !b.services.Add(&r) {
		b.mu.Lock()
		waits := b.begun.IsZero() || b.now().Sub(b.begun) < servicesFirst
		b.mu.Unlock()
		// Without a Docker the report says nothing of the swarm anyway. With one, a report without the swarm would say that this node is in none.
		ok = ok && (r.Docker == nil || !waits)
	}
	return r, ok
}

func (b *both) InspectService(ctx context.Context, id string) ([]byte, string, error) {
	return b.services.InspectService(ctx, id)
}
