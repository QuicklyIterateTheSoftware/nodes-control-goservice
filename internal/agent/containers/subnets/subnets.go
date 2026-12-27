// Package subnets reads which ranges of addresses are in use on this node: those of Docker's networks and of its swarm, and those of the networks that the machine is in. And it makes the node the
// manager of a new swarm when the control service wants that (switch.go), once for each id, and never when anything is in doubt.
//
// It leaves no swarm, forces none, and changes no network that is there.
package subnets

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/netip"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

const (
	lookEvery = 30 * time.Second
	routes    = "/proc/net/route"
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
	// Routes is the file with the routes of the machine.
	Routes string
	// Tick is how often the loop looks at the clock.
	Tick time.Duration
}

// New makes the loop for containers.Join.
func New(o Options) func(*containers.Process, func()) containers.Subnets {
	return func(p *containers.Process, swarmed func()) containers.Subnets { return newLoop(p, swarmed, o) }
}

// Loop is the loop.
type Loop struct {
	o       Options
	host    Host
	log     *slog.Logger
	docker  *engine.Client
	swarmed func() // the node has perhaps another role
	wake    chan struct{}

	mu     sync.Mutex // the next three. Nobody holds it while Docker or the disk works.
	wanted *control.WantedSwarm
	shown  control.ReportedSubnets // without NewSwarm
	made   *control.ReportedNewSwarm

	// The rest is only Run's.
	nextLook time.Time
	answered bool                  // Docker did, since the start
	bridges  map[netip.Prefix]bool // the subnets of Docker's networks on this machine, as last read
	trouble  string                // that was logged
	notes    *notes                // nil until they are read
	noNotes  bool                  // that was logged
	notNow   time.Time             // the notes could not be written: no new swarm before this
	try      try
}

func newLoop(h Host, swarmed func(), o Options) *Loop {
	if o.Docker == nil {
		o.Docker = &engine.Client{}
	}
	o.Routes, o.Tick = cmp.Or(o.Routes, routes), cmp.Or(o.Tick, time.Second)
	return &Loop{o: o, host: h, log: h.Log(), docker: o.Docker, swarmed: swarmed, wake: make(chan struct{}, 1)}
}

// Run is of containers.Subnets.
func (l *Loop) Run(ctx context.Context) error {
	tick := time.NewTicker(l.o.Tick)
	defer tick.Stop()
	l.nextLook, l.try = time.Time{}, try{}
	for {
		l.turn(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-l.wake:
		case <-tick.C:
		}
	}
}

// turn does what is due.
func (l *Loop) turn(ctx context.Context) {
	l.ready()
	if l.notes != nil {
		if n, ok := l.notes.open(); ok {
			l.conclude(ctx, n)
			return
		}
		if w := l.due(); w != nil {
			l.make(ctx, w)
			return
		}
	}
	if !l.host.Now().Before(l.nextLook) {
		l.look(ctx)
	}
}

// Take is of containers.Subnets.
func (l *Loop) Take(list *control.WantedList) {
	l.mu.Lock()
	defer l.mu.Unlock()
	before := l.wanted
	l.wanted = list.NewSwarm
	if l.wanted != nil && (before == nil || before.ID != l.wanted.ID) {
		select {
		case l.wake <- struct{}{}:
		default:
		}
	}
}

// Add is of containers.Subnets.
func (l *Loop) Add(r *control.ContainersReport) {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.shown
	s.NewSwarm = l.made
	r.Subnets = &s
}

// view is what a look found.
type view struct {
	// info is nil when Docker did not answer, with the reason in err.
	info *engine.Info
	err  error
	// networksErr and localErr say why the networks of the report are nil.
	networksErr, localErr error
	networks              []engine.Network
	report                control.ReportedSubnets
}

var errNoDocker = errors.New("there is no Docker on this machine")

// look asks Docker and the machine, and reports what is new.
func (l *Loop) look(ctx context.Context) view {
	l.nextLook = l.host.Now().Add(lookEvery)
	var v view
	info, err := l.docker.Info(ctx)
	switch {
	case err == nil:
		l.answered, v.info = true, &info
		l.readNetworks(ctx, &v)
	case !l.answered && l.noSocket(): // one that was there is only away
		v.err, v.networksErr, v.report.Networks = errNoDocker, errNoDocker, []control.ReportedNetwork{}
	default:
		v.err, v.networksErr = err, err
	}
	raw, err := os.ReadFile(l.o.Routes)
	if err == nil {
		v.report.LocalNetworks, err = localNetworks(string(raw), l.bridges)
	}
	v.localErr = err
	if ctx.Err() != nil {
		return v
	}

	trouble := ""
	if err := cmp.Or(v.networksErr, v.localErr); err != nil && !errors.Is(err, errNoDocker) {
		trouble = err.Error()
	}
	if trouble != "" && trouble != l.trouble {
		l.log.Warn("not all subnets of this node can be read", "error", trouble)
	}
	l.trouble = trouble
	if l.show(v.report) {
		l.host.Changed()
	}
	return v
}

func (l *Loop) show(now control.ReportedSubnets) (changed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	changed = !reflect.DeepEqual(l.shown, now)
	l.shown = now
	return changed
}

func (l *Loop) noSocket() bool {
	_, err := os.Stat(cmp.Or(l.docker.Socket, engine.DefaultSocket))
	return errors.Is(err, fs.ErrNotExist)
}

// readNetworks fills in what Docker says, after its info.
func (l *Loop) readNetworks(ctx context.Context, v *view) {
	if state := v.info.Swarm.LocalNodeState; slices.Contains([]string{"inactive", "pending", "active", "error", "locked"}, state) {
		v.report.SwarmState = &state
	}
	r, known := v.info.SwarmRange()
	if known && len(r.Pools) <= control.MaxRangeSubnets {
		v.report.SwarmRange = &control.ReportedRange{Subnets: texts(r.Pools), NetworkSize: r.Size}
	}
	if v.networks, v.networksErr = l.docker.Networks(ctx); v.networksErr != nil {
		return
	}
	bridges := map[netip.Prefix]bool{}
	for _, n := range v.networks {
		// A macvlan has the subnet of the machine's own network: that one is to be seen.
		if n.Scope == "local" && n.Driver != "macvlan" && n.Driver != "ipvlan" {
			for _, p := range n.Subnets() {
				bridges[p.Masked()] = true
			}
		}
	}
	l.bridges = bridges
	if v.info.SwarmRole() == "manager" && v.info.Swarm.Cluster.ID == "" {
		v.networksErr = errors.New("the swarm does not answer, and Docker leaves its networks out then")
		return
	}
	v.report.Networks, v.networksErr = reported(v.networks)
}

// reported gives the networks sorted. What does not fit into a report is an error: a part would look like all.
func reported(all []engine.Network) ([]control.ReportedNetwork, error) {
	if len(all) > control.MaxNetworks {
		return nil, fmt.Errorf("Docker has %d networks, which is more than can be reported", len(all))
	}
	out := []control.ReportedNetwork{}
	for _, n := range all {
		subnets := n.Subnets()
		for _, c := range n.IPAM.Config {
			if _, err := netip.ParsePrefix(c.Subnet); c.Subnet != "" && err != nil {
				return nil, fmt.Errorf("the network %.80q has the subnet %.80q", n.Name, c.Subnet)
			}
		}
		if len(subnets) > control.MaxNetworkSubnets {
			return nil, fmt.Errorf("the network %.80q has %d subnets, which is more than can be reported", n.Name, len(subnets))
		}
		out = append(out, control.ReportedNetwork{Name: cut(n.Name, 255), Driver: cut(n.Driver, 64), Scope: cut(n.Scope, 32), Subnets: texts(subnets)})
	}
	slices.SortFunc(out, func(a, b control.ReportedNetwork) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.Driver, b.Driver), strings.Compare(a.Scope, b.Scope), slices.Compare(a.Subnets, b.Subnets))
	})
	return out, nil
}

// texts are never nil, sorted, and each only once.
func texts(all []netip.Prefix) []string {
	masked := []netip.Prefix{}
	for _, p := range all {
		masked = append(masked, p.Masked())
	}
	slices.SortFunc(masked, netip.Prefix.Compare)
	out := []string{}
	for _, p := range slices.Compact(masked) {
		out = append(out, p.String())
	}
	return out
}

// cut leaves at most so many characters.
func cut(text string, most int) string {
	all := []rune(text)
	if len(all) <= most {
		return text
	}
	return string(all[:most-1]) + "…"
}
