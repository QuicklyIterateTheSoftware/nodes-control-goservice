// Package uses switches the use of shared networks on and off: it adds the routes to them, tests them, and takes them away. A mistake here
// cuts the machine off, so a use begins with a trial that ends by itself, and is kept only when the control service says so once more.
//
// Two routes, one for each half of the subnet, win over the one route that the old VPN has for the whole of it, and leave it in its
// place. When they go, that one has the packets again; without it they go where the machine sends whatever it knows no route for.
package uses

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// Machine is what is asked and changed of the machine.
type Machine interface {
	// Obstacle says why the machine must not have routes to a subnet: it uses a part of it itself.
	Obstacle(subnet netip.Prefix) error
	// Add makes the routes into the tunnel, also when they are there. Remove takes them away, also when they are not.
	Add(subnet netip.Prefix) error
	Remove(subnet netip.Prefix) error
	// Reserve is the interface of another route that covers the whole subnet, "" for none.
	Reserve(subnet netip.Prefix) string
	// Connect opens a TCP connection and closes it: as every program does and out of the tunnel (Routed), into the tunnel whatever the routes
	// say (Tunnel), or by the interface of that name.
	Connect(ctx context.Context, by string, at netip.AddrPort) error
}

// The ways of Machine.Connect that are no interface.
const (
	Routed = ""
	Tunnel = "the tunnel"
)

// Pace is how fast things go. The zero value is the real thing.
type Pace struct {
	Look  time.Duration // between two looks at what has changed
	Prove time.Duration // for a trial until its connection has to stand
	Ask   time.Duration // between two questions whether a trial is confirmed
	Check time.Duration // between two tests of a use
	Again time.Duration // from a failed test of a use to the next one
	Hold  time.Duration // from one change of the routes to the next; doubles
	Most  time.Duration // what Hold grows to
	Late  time.Duration // how long after its time a route is a sign that the agent hangs
}

func (p Pace) withDefaults() Pace {
	for at, d := range map[*time.Duration]time.Duration{
		&p.Look: time.Second, &p.Prove: 20 * time.Second, &p.Ask: 5 * time.Second, &p.Check: 30 * time.Second, &p.Again: 5 * time.Second, &p.Hold: time.Minute, &p.Most: 15 * time.Minute, &p.Late: 10 * time.Second,
	} {
		if *at <= 0 {
			*at = d
		}
	}
	return p
}

const (
	// connecting is the time for one connection.
	connecting = 5 * time.Second
	// failures in a row, and another way is looked for; proofs in a row, and this one is taken again.
	failures = 3
	proofs   = 3
	// cleared is how many good tests in a row take back what a failed one has said: on a line that loses some, each change is a report.
	cleared = 2
	// calm is how long the routes have to stay for the waiting to begin anew.
	calm = time.Hour
)

// Options are what Start needs. None may be nil.
type Options struct {
	// Dir has File.
	Dir     string
	Machine Machine
	Log     *slog.Logger
	Now     func() time.Time
	Pace    Pace
	// Reaches reports whether there is a path to a node, or to the relay here when it is this one.
	Reaches func(node netip.Addr) bool
	// Check is a service in the network that this node itself shares; not valid for none.
	Check func() netip.AddrPort
	// Inside reports whether the control service has its address in a subnet.
	Inside func(ctx context.Context, subnet netip.Prefix) (bool, error)
	// Ask gets a new list from the control service: for one inside of the subnet by the new routes and in no other way.
	Ask func(ctx context.Context, inside bool) (*control.List, error)
	// Changed is called when Report is another.
	Changed func()
	// Open lets the devices of people into a network while the node with this key shares it, and "" closes it: it is open only for a use that is
	// on, and while its routes are there. It is called with no lock but must not wait for one that somebody in Apply can have.
	Open func(subnet netip.Prefix, key string)
	// Routes is called right before routes are made, when Routed says so already.
	Routes func()
}

// Uses are those of this node.
type Uses struct {
	o   Options
	ctx context.Context
	end context.CancelFunc
	all sync.WaitGroup

	mu    sync.Mutex // also while the file is written
	list  *control.List
	kept  map[string]kept
	said  map[string]said // by id
	runs  map[netip.Prefix]*run
	fresh bool

	times sync.Mutex                 // only until, so that Overdue and Routed never wait for a disk
	until map[netip.Prefix]time.Time // when the routes have to be gone; zero for a use that is on
}

// due sets when the routes have to be gone. The network is closed to devices with that, until somebody opens it.
func (u *Uses) due(subnet netip.Prefix, until time.Time) {
	u.times.Lock()
	u.until[subnet] = until
	u.times.Unlock()
	u.o.Open(subnet, "")
}

type said struct{ state, problem string }

// run is a use at work.
type run struct {
	id   string
	stop context.CancelFunc
	done chan struct{}
}

// Start goes on with what the file says. l is the list from the disk: it begins and confirms nothing.
func Start(o Options, l *control.List) *Uses {
	o.Pace = o.Pace.withDefaults()
	u := &Uses{o: o, said: map[string]said{}, runs: map[netip.Prefix]*run{}, until: map[netip.Prefix]time.Time{}}
	u.ctx, u.end = context.WithCancel(context.Background())
	var err error
	if u.kept, err = load(o.Dir); err != nil {
		o.Log.Error("what became of the trials cannot be read: no shared network is used until another trial", "error", err)
	}
	u.Apply(l)
	u.fresh = true
	return u
}

// Close takes all routes away, and waits for it.
func (u *Uses) Close() {
	u.end()
	u.all.Wait()
}

// Apply takes over a list: a new one of the control service, but for the one of Start.
func (u *Uses) Apply(l *control.List) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.list = l
	if u.fresh {
		u.forget(l)
	}
	before := map[netip.Prefix]*run{}
	for subnet, r := range u.runs {
		if !slices.ContainsFunc(l.Self.Uses, func(w control.Use) bool { return w.Subnet == subnet && w.ID == r.id }) {
			r.stop()
			before[subnet] = r
			delete(u.runs, subnet)
		}
	}
	for _, w := range l.Self.Uses {
		if u.runs[w.Subnet] != nil {
			continue
		}
		k, known := u.kept[w.ID]
		switch {
		case !known && (w.On || !u.fresh):
			u.ends(w.ID, w.Subnet, control.UseExpired, "no trial has passed on this machine since it knows of it")
			continue
		case known && k.State == trial:
			u.ends(w.ID, w.Subnet, control.UseExpired, "the agent started again during the trial")
			continue
		case known && k.Unlisted && !w.On:
			u.said[w.ID] = said{control.UseExpired, "its trial is over: it was on before"}
			continue
		case known && k.State != control.UseOn:
			u.said[w.ID] = said{k.State, k.Problem}
			continue
		}
		ctx, stop := context.WithCancel(u.ctx)
		r := &run{w.ID, stop, make(chan struct{})}
		u.runs[w.Subnet] = r
		u.said[w.ID] = said{state: control.UseWaiting}
		last, fresh := before[w.Subnet], u.fresh
		u.all.Go(func() {
			defer close(r.done)
			defer stop()
			if last != nil {
				<-last.done // with its routes
			}
			routed, on := false, known
			switch {
			case !known:
				on = u.try(ctx, w, &routed)
			case k.Unlisted:
				on = u.again(ctx, w, k.Key, fresh)
			}
			if on {
				u.keep(ctx, w, &routed)
			}
			if routed {
				u.remove(w.Subnet)
			}
		})
	}
}

// forget writes down that the control service does not list a use any more. A trial has ended with that. It has u.mu.
func (u *Uses) forget(l *control.List) {
	news := false
	for id, k := range u.kept {
		if k.inUse() && !slices.ContainsFunc(l.Self.Uses, func(w control.Use) bool { return w.ID == id }) {
			if k.At = u.o.Now().UTC(); k.State == control.UseOn {
				k.Unlisted = true
			} else {
				k.State, k.Problem = control.UseStopped, "the control service has switched it off during the trial"
			}
			u.kept[id] = k
			delete(u.said, id)
			news = true
		}
	}
	if !news {
		return
	}
	if err := save(u.o.Dir, u.kept); err != nil {
		u.o.Log.Error("the end of a use cannot be saved", "error", err)
	}
}

// again takes up a use that was on before it left the list. It returns false when ctx has ended. The list from the disk may be older than the
// end, so with that one the service is asked.
func (u *Uses) again(ctx context.Context, w control.Use, key string, listed bool) bool {
	for {
		if !listed {
			l, err := u.o.Ask(ctx, false)
			listed = err == nil && slices.ContainsFunc(l.Self.Uses, func(now control.Use) bool { return now.ID == w.ID && now.Subnet == w.Subnet && now.On })
		}
		if listed {
			err := u.note(ctx, w.ID, kept{Subnet: w.Subnet, State: control.UseOn, Key: key})
			if err == nil {
				return true
			}
			u.says(w.ID, control.UseWaiting, err.Error())
		}
		if !wait(ctx, u.o.Pace.Check) {
			return false
		}
	}
}

// ends writes down how a use ended. It has u.mu.
func (u *Uses) ends(id string, subnet netip.Prefix, state, problem string) {
	u.kept[id] = kept{Subnet: subnet, State: state, Problem: problem, At: u.o.Now().UTC()}
	u.said[id] = said{state, problem}
	if err := save(u.o.Dir, u.kept); err != nil {
		u.o.Log.Error("the end of a use cannot be saved", "subnet", subnet.String(), "error", err)
	}
}

// note writes a use down before a route changes. When that fails, the route must not change. ctx is that of its run: when it is over, the end
// may be in the file already.
func (u *Uses) note(ctx context.Context, id string, k kept) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	before, had := u.kept[id]
	k.At = u.o.Now().UTC()
	u.kept[id] = k
	err := save(u.o.Dir, u.kept)
	if err != nil {
		if delete(u.kept, id); had {
			u.kept[id] = before
		}
		return fmt.Errorf("it cannot be saved: %w", err)
	}
	return nil
}

func (u *Uses) says(id, state, problem string) {
	u.mu.Lock()
	news := u.said[id] != said{state, problem}
	u.said[id] = said{state, problem}
	u.mu.Unlock()
	if news {
		u.o.Log.Info("the use of a shared network", "id", id, "state", state, "problem", problem)
		u.o.Changed()
	}
}

// Report is how each use of the list does.
func (u *Uses) Report() (out []control.ReportedUse) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, w := range u.list.Self.Uses {
		s := u.said[w.ID]
		r := control.ReportedUse{Subnet: w.Subnet.String(), ID: w.ID, State: s.state}
		if s.problem != "" {
			r.Problem = &s.problem
		}
		out = append(out, r)
	}
	return out
}

// Overdue reports whether routes are there that had to be gone some time ago: then only the end of the process, and of the tunnel device
// with it, takes them away.
func (u *Uses) Overdue() bool {
	u.times.Lock()
	defer u.times.Unlock()
	for _, until := range u.until {
		if !until.IsZero() && time.Since(until) > u.o.Pace.Late {
			return true
		}
	}
	return false
}

// Routed reports whether there are routes to a shared network, or may be.
func (u *Uses) Routed() bool {
	u.times.Lock()
	defer u.times.Unlock()
	return len(u.until) > 0
}

// add makes the routes, which have to be gone at until unless it is zero.
func (u *Uses) add(subnet netip.Prefix, until time.Time) error {
	if err := u.o.Machine.Obstacle(subnet); err != nil {
		return err
	}
	u.mu.Lock()
	err := u.crossing(subnet)
	u.mu.Unlock()
	if err != nil {
		return err
	}
	u.due(subnet, until)
	u.o.Routes()
	if err := u.o.Machine.Add(subnet); err != nil {
		u.remove(subnet) // the first half may be there
		return fmt.Errorf("the routes cannot be made: %w", err)
	}
	u.o.Log.Info("routes to a shared network", "subnet", subnet.String())
	return nil
}

func (u *Uses) remove(subnet netip.Prefix) {
	u.due(subnet, time.Now())
	if err := u.o.Machine.Remove(subnet); err != nil {
		u.o.Log.Error("the routes to a shared network cannot be taken away: the agent has to end", "subnet", subnet.String(), "error", err)
		return
	}
	u.times.Lock()
	delete(u.until, subnet)
	u.times.Unlock()
	u.o.Log.Info("the routes to a shared network are gone", "subnet", subnet.String())
}

// crossing refuses a subnet with an address in it at which a tunnel is called: the tunnel would run in itself. It has u.mu.
func (u *Uses) crossing(subnet netip.Prefix) error {
	for _, p := range u.list.Peers {
		for _, e := range p.Endpoints {
			if subnet.Contains(e.Addr()) {
				return fmt.Errorf("the gateway %s is called at %s", p, e.AddrPort)
			}
		}
		if p.Direct != nil && subnet.Contains(p.Direct.At.Addr()) {
			return fmt.Errorf("the direct connection with %s goes to %s", p, p.Direct.At)
		}
	}
	return nil
}

// sharer is the node that shares a subnet by the last list, and a service there; nil when nobody does any more.
func (u *Uses) sharer(subnet netip.Prefix) (*control.Node, netip.AddrPort) {
	u.mu.Lock()
	defer u.mu.Unlock()
	node, share := u.list.Sharer(subnet)
	if node == nil {
		return nil, netip.AddrPort{}
	}
	if node.ID == u.list.Self.ID {
		return node, u.o.Check()
	}
	return node, share.Check
}

func (u *Uses) connect(ctx context.Context, by string, at netip.AddrPort) error {
	ctx, cancel := context.WithTimeout(ctx, connecting)
	defer cancel()
	return u.o.Machine.Connect(ctx, by, at)
}

// try is a trial. It returns true once it is confirmed, with the routes in place. Else the routes are gone, or go when ctx has ended.
func (u *Uses) try(ctx context.Context, w control.Use, routed *bool) bool {
	began := time.Now()
	ends := began.Add(w.Time)
	during, cancel := context.WithDeadline(ctx, ends)
	defer cancel()
	// A machine that sleeps stops the clock of the program, and its own goes on.
	over := func() bool { return during.Err() != nil || time.Now().Round(0).Sub(began.Round(0)) >= w.Time }
	fail := func(state, problem string) bool {
		if *routed {
			u.remove(w.Subnet)
			*routed = false
		}
		if ctx.Err() != nil {
			return false // nobody asks for it any more, or the agent ends. The file says that it began
		}
		u.mu.Lock()
		u.ends(w.ID, w.Subnet, state, problem)
		u.mu.Unlock()
		u.o.Log.Warn("a trial of a shared network has ended", "subnet", w.Subnet.String(), "state", state, "problem", problem)
		u.o.Changed()
		return false
	}
	const late = "nobody has confirmed it in time"

	var key string
	for {
		node, check := u.sharer(w.Subnet)
		if node == nil {
			return fail(control.UseFailed, "no node shares it")
		}
		key = node.Key
		if !check.IsValid() {
			return fail(control.UseFailed, "the node that shares it has reached no service in it yet, so nothing can be tested")
		}
		if u.o.Reaches(node.Addr) {
			break
		}
		u.says(w.ID, control.UseWaiting, "no way to "+node.String())
		if !wait(during, u.o.Pace.Look) || over() {
			return fail(control.UseExpired, "there was no way to "+node.String())
		}
	}
	inside, err := u.o.Inside(during, w.Subnet)
	if err != nil {
		return fail(control.UseFailed, "the address of the control service is not known: "+err.Error())
	}
	if err := u.note(ctx, w.ID, kept{Subnet: w.Subnet, State: trial, Key: key}); err != nil {
		return fail(control.UseFailed, err.Error())
	}
	if err := u.add(w.Subnet, ends); err != nil {
		return fail(control.UseFailed, err.Error())
	}
	*routed = true
	u.says(w.ID, control.UseTesting, "")

	same := func() (check netip.AddrPort, ok bool) {
		node, check := u.sharer(w.Subnet)
		return check, node != nil && node.Key == key
	}
	proving, done := context.WithTimeout(during, u.o.Pace.Prove)
	defer done()
	var why error
	for {
		check, ok := same()
		if !ok {
			return fail(control.UseFailed, "another machine shares it now")
		}
		err := u.connect(proving, Routed, check)
		if err != nil {
			err = fmt.Errorf("no connection to %s over the new way: %w", check, err)
		} else if inside {
			if _, err = u.o.Ask(proving, true); err != nil {
				err = fmt.Errorf("the control service does not answer over the new way: %w", err)
			}
		}
		if err == nil {
			break
		}
		// The last try may only say that the time was over, and the one before what is wrong.
		if why == nil || proving.Err() == nil {
			why = err
		}
		if !wait(proving, u.o.Pace.Look) {
			return fail(control.UseFailed, why.Error())
		}
	}
	done()
	u.says(w.ID, control.UsePassed, "")
	for wait(during, u.o.Pace.Ask) && !over() {
		if _, ok := same(); !ok {
			return fail(control.UseFailed, "another machine shares it now")
		}
		// Only what the service answers now counts, and over the very way that is on trial.
		l, err := u.o.Ask(during, inside)
		if err != nil || !slices.ContainsFunc(l.Self.Uses, func(now control.Use) bool { return now.ID == w.ID && now.Subnet == w.Subnet && now.On }) {
			continue
		}
		if over() {
			break
		}
		if err := u.note(ctx, w.ID, kept{Subnet: w.Subnet, State: control.UseOn, Key: key}); err != nil {
			return fail(control.UseFailed, err.Error())
		}
		u.due(w.Subnet, time.Time{})
		u.o.Open(w.Subnet, key)
		u.says(w.ID, control.UseOn, "")
		return true
	}
	return fail(control.UseExpired, late)
}

// keep holds a use that is on. Its routes are taken away only when another way works and this one does not: else a service that is down
// would be a reason to break the way to all others.
func (u *Uses) keep(ctx context.Context, w control.Use, routed *bool) {
	p := u.o.Pace
	var (
		good, bad, lost int
		withdrawn, said bool      // said: that the way does not work
		failing         time.Time // since when tests fail, zero while they do not
		changed         = time.Now()
		hold            = p.Hold
		next            time.Time // of a test
	)
	if *routed {
		next = changed.Add(p.Check)
	}
	due := func() bool {
		if time.Now().Before(next) {
			return false
		}
		next = time.Now().Add(p.Check)
		return true
	}
	add := func() bool {
		if err := u.add(w.Subnet, time.Time{}); err != nil {
			u.says(w.ID, control.UseWaiting, err.Error())
			return false
		}
		u.o.Open(w.Subnet, u.key(w.ID))
		*routed, withdrawn, said, good, bad, lost, changed = true, false, false, 0, 0, 0, time.Now()
		next = changed.Add(p.Check)
		u.says(w.ID, control.UseOn, "")
		return true
	}
	take := func() {
		u.remove(w.Subnet)
		*routed, good, bad, lost, changed = false, 0, 0, 0, time.Now()
	}
	for first := true; first || wait(ctx, p.Look); first = false {
		node, check := u.sharer(w.Subnet)
		if node == nil {
			continue // the list that says so ends this use, too
		}
		if key := u.key(w.ID); key != node.Key { // tried with another machine
			if *routed {
				take()
			}
			withdrawn = false
			u.says(w.ID, control.UseWaiting, "another machine shares it now, and no service was reached there yet")
			if !check.IsValid() || !due() {
				continue
			}
			if u.connect(ctx, Tunnel, check) != nil {
				good = 0
				continue
			}
			if good++; good < proofs {
				continue
			}
			if err := u.note(ctx, w.ID, kept{Subnet: w.Subnet, State: control.UseOn, Key: node.Key}); err != nil {
				u.says(w.ID, control.UseWaiting, err.Error())
				continue
			}
			add()
			continue
		}
		if !*routed && !withdrawn { // after a start: nobody is asked first
			if !u.o.Reaches(node.Addr) {
				u.says(w.ID, control.UseWaiting, "no way to "+node.String())
			} else if due() {
				add()
			}
			continue
		}
		if !check.IsValid() || !due() {
			continue
		}
		if withdrawn {
			if u.connect(ctx, Tunnel, check) == nil {
				good++
			} else {
				good = 0
			}
			if u.reserve(ctx, w.Subnet, check) {
				lost = 0
			} else {
				lost++
			}
			// Without the other way there is no reason to stay away.
			if good >= proofs && time.Since(changed) >= hold || lost >= failures {
				hold = min(hold*2, p.Most)
				if !add() {
					withdrawn = true
				}
			}
			continue
		}
		began := time.Now()
		err := u.connect(ctx, Routed, check)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			bad, failing = 0, time.Time{}
			if time.Since(changed) >= calm {
				hold = p.Hold
			}
			if good++; said && good < cleared {
				continue
			}
			said = false
			u.says(w.ID, control.UseOn, "")
			continue
		}
		if bad == 0 {
			failing = began
		}
		good, said = 0, true
		// Said at once, and tested again soon, or an outage of a minute is over before anybody hears of it. The routes stay as long as
		// before: to change them ends every connection.
		if bad++; bad < failures || time.Since(failing) < 2*p.Check {
			u.says(w.ID, control.UseOn, err.Error())
			next = time.Now().Add(p.Again)
			continue
		}
		if u.reserve(ctx, w.Subnet, check) {
			take()
			withdrawn = true
			u.says(w.ID, control.UseWithdrawn, err.Error())
			continue
		}
		u.says(w.ID, control.UseOn, err.Error())
		if err := u.o.Machine.Add(w.Subnet); err != nil { // perhaps somebody took them away
			u.o.Log.Warn("the routes to a shared network cannot be made again", "error", err)
		}
	}
}

// reserve reports whether another route of the machine leads to the services.
func (u *Uses) reserve(ctx context.Context, subnet netip.Prefix, check netip.AddrPort) bool {
	by := u.o.Machine.Reserve(subnet)
	return by != "" && u.connect(ctx, by, check) == nil
}

func (u *Uses) key(id string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.kept[id].Key
}

// ErrOtherWay is of a connection that did not go into the tunnel.
var ErrOtherWay = errors.New("programs reach it by another way than the nodes' network: another route wins")

func wait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
