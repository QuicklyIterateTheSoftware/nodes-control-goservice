// Package relays runs the relay of the network that this node shares (nodes-15): a container in that network, which gets the packets of the other nodes from
// the agent on a socket. The loop makes it, gives it the addresses of the services, and brings back the last one that worked when a new one does not.
//
// All traffic of the other nodes to this swarm goes through it. So whatever cannot be read changes nothing.
package relays

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

const (
	labelRelay = "qits.nodes.relay" // its value is the key of what the container was made as

	lookEvery = 10 * time.Second
	lookSoon  = time.Second // while something is under way
	// prove is how long a new relay may take until a connection through it has reached a service.
	prove = 30 * time.Second
	// lately is how long ago a relay that works may have worked last. It tests itself every 30 s.
	lately = 90 * time.Second
	// stopTimeout is how long a relay has to reset its connections on SIGTERM before Docker kills it.
	stopTimeout = 5 * time.Second

	memory = 512 << 20
)

var keys = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Host is what the loop has of the process around it: containers.Process.
type Host interface {
	Log() *slog.Logger
	Now() time.Time
	StateDir() string
	AgentStateDir() string
	Listed() time.Time
}

// Options are for tests: the zero value is the real thing.
type Options struct {
	Docker *engine.Client
	// Program gives the program of the relay.
	Program func() ([]byte, error)
	// Tick is how often the loop looks at the clock.
	Tick time.Duration
}

// New makes the loop for containers.Join.
func New(o Options) func(*containers.Process) containers.Relays {
	return func(p *containers.Process) containers.Relays { return newLoop(p, o) }
}

// Loop is the loop.
type Loop struct {
	o      Options
	host   Host
	log    *slog.Logger
	docker *engine.Client
	dir    string
	wake   chan struct{}

	mu     sync.Mutex // the next two
	wanted *control.SharedNetwork
	line   string

	// The rest is only Run's.
	nextLook time.Time
	notes    *notes // nil until they are read
	proving  proving
}

func newLoop(h Host, o Options) *Loop {
	if o.Docker == nil {
		o.Docker = &engine.Client{}
	}
	if o.Program == nil {
		o.Program = sync.OnceValues(embeddedProgram)
	}
	o.Tick = cmp.Or(o.Tick, time.Second)
	return &Loop{o: o, host: h, log: h.Log(), docker: o.Docker, dir: filepath.Join(h.StateDir(), "relay"), wake: make(chan struct{}, 1)}
}

// Run is of containers.Relays.
func (l *Loop) Run(ctx context.Context) error {
	tick := time.NewTicker(l.o.Tick)
	defer tick.Stop()
	l.nextLook, l.proving = time.Time{}, proving{}
	for {
		if !l.host.Now().Before(l.nextLook) {
			l.look(ctx)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-l.wake:
			l.nextLook = time.Time{}
		case <-tick.C:
		}
	}
}

// Take is of containers.Relays.
func (l *Loop) Take(list *control.WantedList) {
	var now *control.SharedNetwork
	if len(list.Shares) > 0 {
		now = &list.Shares[0]
	}
	l.mu.Lock()
	l.wanted = now
	l.mu.Unlock()
	select {
	case l.wake <- struct{}{}:
	default:
	}
}

// Line is of containers.Relays.
func (l *Loop) Line() string { l.mu.Lock(); defer l.mu.Unlock(); return l.line }

func (l *Loop) look(ctx context.Context) {
	l.mu.Lock()
	wanted := l.wanted
	l.mu.Unlock()
	l.nextLook = l.host.Now().Add(lookEvery)
	line, err := "", error(nil)
	if wanted == nil {
		err = l.without(ctx)
	} else {
		line, err = l.with(ctx, wanted)
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		line = err.Error()
	}
	l.mu.Lock()
	news := l.line != line
	l.line = line
	l.mu.Unlock()
	if news && err != nil {
		l.log.Warn("the relay of the shared network", "problem", line)
	}
}

func (l *Loop) mine(ctx context.Context) ([]engine.Container, error) {
	return l.docker.Containers(ctx, labelRelay)
}

// without takes the relay away once the control service has said, in this run, that nothing is shared. The saved list alone does not say it.
func (l *Loop) without(ctx context.Context) error {
	if l.host.Listed().IsZero() {
		return nil
	}
	if _, err := os.Stat(l.dir); err != nil { // there was never one: a node without a Docker is not asked
		return nil
	}
	all, err := l.mine(ctx)
	if err != nil {
		return err
	}
	for _, c := range all {
		if err := l.remove(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

func (l *Loop) remove(ctx context.Context, c engine.Container) error {
	l.log.Info("a relay is removed", "container", c.ID, "of", c.Labels[labelRelay])
	if c.State == engine.StateRunning || c.State == engine.StateRestarting || c.State == engine.StatePaused {
		if _, err := l.docker.Stop(ctx, c.ID, stopTimeout); err != nil && !engine.IsNoContainer(err) {
			if ctx.Err() != nil {
				return err
			}
			l.log.Warn("a relay could not be stopped before removal", "container", c.ID, "error", err)
		}
	}
	if err := l.docker.Remove(ctx, c.ID, engine.Removal{Force: true}); err != nil && !engine.IsNoContainer(err) {
		return err
	}
	if key := c.Labels[labelRelay]; keys.MatchString(key) {
		_ = os.RemoveAll(l.statusDir(key))
	}
	return nil
}

// with sees to the relay of a network. The line is for people.
func (l *Loop) with(ctx context.Context, w *control.SharedNetwork) (line string, err error) {
	if l.notes == nil {
		if l.notes, err = loadNotes(l.dir); err != nil {
			return "", err
		}
	}
	n, err := l.docker.Network(ctx, w.Network)
	switch {
	case err != nil:
		return "", err
	case n.Scope != "swarm" || !slices.Contains(n.Subnets(), w.Subnet):
		return "", fmt.Errorf("%s is no network of the swarm with the subnet %s", w.Network, w.Subnet)
	case !n.Attachable:
		return "", fmt.Errorf("%s takes no containers: it was made without --attachable", w.Network)
	}
	services, err := l.writeShare(ctx, w, n)
	if err != nil {
		return "", err
	}
	places, socket, err := l.places()
	if err != nil {
		return "", err
	}
	want, err := l.want()
	if err != nil {
		return "", err
	}
	all, err := l.mine(ctx)
	if err != nil {
		return "", err
	}
	now, key := l.host.Now(), want.key(n.ID, places)
	var c *engine.Container
	var others []engine.Container
	for i := range all {
		if c == nil && all[i].Labels[labelRelay] == key {
			c = &all[i]
		} else {
			others = append(others, all[i])
		}
	}
	if c == nil {
		// Until this is there, the old one works.
		if c, err = l.make(ctx, w, n, want, key); err != nil {
			return "", err
		}
	}
	for _, other := range others {
		if err := l.remove(ctx, other); err != nil {
			return "", err
		}
	}
	if c.State == engine.StateCreated || c.State == engine.StateExited {
		// Docker gives up where the network of the swarm is not there yet, as after a restart of the machine.
		l.nextLook = now.Add(lookSoon)
		if _, err := l.docker.Start(ctx, c.ID); err != nil {
			// One that Docker cannot start has as long as one that reaches nothing.
			_, wrong := l.judge(ctx, want, *c, wire.Status{}, socket, services, now)
			return "", errors.Join(err, wrong)
		}
		return "it begins", nil
	}
	return l.judge(ctx, want, *c, l.status(key), socket, services, now)
}

// want is what the relay is to be made as: that of this agent, unless it did not work here and another one did.
func (l *Loop) want() (*made, error) {
	program, err := l.o.Program()
	if err != nil {
		if l.notes.Good != nil {
			return l.notes.Good, nil
		}
		return nil, err
	}
	own := &made{Program: hash(program), Spec: l.spec()}
	if l.notes.Bad == own.id() && l.notes.Good != nil {
		return l.notes.Good, nil
	}
	return own, nil
}

func (l *Loop) shareDir() string { return filepath.Join(l.dir, "share") }

// statusDir is of one container only, so that nobody takes what another one said for its own.
func (l *Loop) statusDir(key string) string { return filepath.Join(l.dir, "status", short(key)) }

// writeShare gives the relay the network with the addresses of its services, and says how many there are. A reading that fails or is empty leaves the
// addresses of before: it is more likely that Docker is wrong than that a swarm has no service any more.
func (l *Loop) writeShare(ctx context.Context, w *control.SharedNetwork, n engine.Network) (int, error) {
	path := filepath.Join(l.shareDir(), wire.ShareFile)
	var before wire.Share
	if raw, err := statefile.Read(path, wire.MaxShare); err == nil {
		before, _ = wire.ParseShare(raw)
	}
	now := wire.Share{Subnet: w.Subnet, Ports: w.Ports, CheckPorts: w.CheckPorts, DNS: w.DNS, Services: []netip.Addr{}}
	all, failed := l.docker.Services(ctx)
	for _, s := range all {
		for _, v := range s.VirtualIPs {
			if at := v.Addr.Addr(); v.NetworkID == n.ID && w.Subnet.Contains(at) {
				now.Services = append(now.Services, at)
			}
		}
	}
	slices.SortFunc(now.Services, netip.Addr.Compare)
	now.Services = slices.Compact(now.Services)
	if len(now.Services) == 0 && before.Subnet == now.Subnet {
		now.Services = before.Services
	}
	if failed != nil && ctx.Err() == nil {
		l.log.Warn("the services of the shared network cannot be read, the last ones count", "error", failed)
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	was, _ := json.Marshal(before)
	is, err := json.Marshal(now)
	if err != nil || string(was) == string(is) {
		return len(now.Services), err
	}
	l.log.Info("the services of the shared network", "network", w.Network, "services", len(now.Services), "before", len(before.Services))
	return len(now.Services), statefile.Write(path, is)
}

func (l *Loop) status(key string) wire.Status {
	if !keys.MatchString(key) {
		return wire.Status{}
	}
	raw, err := statefile.Read(filepath.Join(l.statusDir(key), wire.StatusFile), wire.MaxStatus)
	if err != nil {
		return wire.Status{}
	}
	s, _ := wire.ParseStatus(raw)
	return s
}

// places are which directories the container has mounted: after one was made anew, it still has the old one. socket is that of the agent now, "" for none.
func (l *Loop) places() (dirs []string, socket string, err error) {
	at := agent.RelaySocket(l.host.AgentStateDir())
	for _, dir := range []string{filepath.Dir(at), l.shareDir()} {
		which, err := identity(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", errors.New("it waits for the agent of the network, which makes the socket")
		}
		if err != nil {
			return nil, "", err
		}
		dirs = append(dirs, which)
	}
	socket, _ = identity(at)
	return dirs, socket, nil
}

// identity tells a file from another one at the same path. The number alone does not: the next file may get that of the last one.
func identity(path string) (string, error) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_INO|unix.STATX_BTIME, &st); err != nil {
		return "", &os.PathError{Op: "statx", Path: path, Err: err}
	}
	return fmt.Sprintf("%d.%d.%d", st.Ino, st.Btime.Sec, st.Btime.Nsec), nil
}
