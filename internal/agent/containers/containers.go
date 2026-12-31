// Package containers is the second process on each node, `nodes-agent docker`: it runs the containers that the control
// service has given to this node. The tunnels do not need it, and it needs of them only their state, for the key that signs
// the calls.
//
// This file and its neighbours are the process around a Loop: what it is told, and how its reports leave. The Loop is what
// handles containers.
package containers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	lookAtState   = 5 * time.Second // how often it is seen whether the VPN agent's state is another
	lookAtProgram = time.Minute
	repeated      = 30 * time.Second
	writeStatus   = 30 * time.Second

	// The most reports a second, and at once. What changes meanwhile is one report. It leaves most of the service's limit for
	// the calls of a node (internal/server/limits.go) to the lists, the inspect documents and the logs.
	reportsPerSecond, reportsAtOnce = 5, 10
)

// Loop handles the containers. The process calls it from several goroutines at once, and only Run may take long.
type Loop interface {
	// Run works until ctx ends, and returns soon then: the process waits for it. If it ends before, so does the process, with its error, and systemd starts it again.
	Run(ctx context.Context) error
	// Take hands over a new wanted list, which is complete, and which nobody changes any more. It must not wait. The first
	// one can be that of the last run, and can come before Run. Without one nothing is known of what is wanted. When the
	// machine has become another node, an empty one comes, of revision 0: what it had before is left alone then, as
	// everything that a list does not have. The questions about logs in it are not for the loop: they come as Logs.
	Take(l *control.WantedList)
	// Report is how things are now, or false while the loop has not looked at Docker yet. It is asked right before each
	// sending, and for the status: it must give what is in memory, not wait, and never change
	// what it gave. The version of the agent, the sealing
	// key and that it can mount directories are filled in by the process.
	Report() (r control.ContainersReport, ok bool)
	// Inspect is the inspect document of a container, blanked, and its hash as in the report. It has at most
	// control.MaxInspect bytes.
	Inspect(ctx context.Context, id string) (document []byte, hash string, err error)
	// Logs reads a page of logs. What goes wrong is its Problem. As JSON it has at most control.MaxLogAnswer bytes. Up to
	// four are asked for at once, and ctx ends when nobody waits any more.
	Logs(ctx context.Context, q control.LogQuestion) control.LogAnswer
}

// Process is what the Loop has of the process around it.
type Process struct {
	o    Options
	key  *sealing
	loop Loop
	poke chan struct{} // report soon

	// node, etag and revision belong to the list that the loop has. Only the goroutine that calls the service uses them.
	node, etag string
	revision   int64

	mu      sync.Mutex // the rest
	service string
	contact time.Time
	listed  time.Time
	wanted  map[string]bool // the ids of what should run
	// services are the ids of the swarm services that should run.
	services map[string]bool
}

// Log is where the process logs.
func (p *Process) Log() *slog.Logger { return p.o.Log }

// Now is this machine's clock.
func (p *Process) Now() time.Time { return p.o.Now() }

// StateDir is the process's own. The names that end with .key, .list and .addresses in it are taken.
func (p *Process) StateDir() string { return p.o.StateDir }

// AgentStateDir is that of the VPN agent, which is only read.
func (p *Process) AgentStateDir() string { return p.o.AgentStateDir }

// Changed says that Report has something new. The report leaves at once, or a fraction of a second later
// when there were many, with everything that is new by then.
// It never waits.
func (p *Process) Changed() {
	select {
	case p.poke <- struct{}{}:
	default:
	}
}

// Open gives the secrets of a wanted container, empty ones when it has none. The error is for people and shows nothing of
// them; it is ErrOtherKey when only a new request helps.
func (p *Process) Open(c *control.WantedContainer) (Secrets, error) { return p.key.open(c) }

// OpenService gives the secrets of a wanted service, as Open does. Without a box for this node they are empty.
func (p *Process) OpenService(w *control.WantedService) (ServiceSecrets, error) {
	return p.key.openService(w)
}

// OpenLogin unseals a registry login sealed for this node (nil when sealed is nil).
func (p *Process) OpenLogin(sealed, sealedFor *string) (*Login, error) {
	return p.key.openLogin(sealed, sealedFor)
}

// OpenBackupStoreKey unseals the backup store leaf private key PEM sealed for this node.
func (p *Process) OpenBackupStoreKey(sealed, sealedFor *string) (string, error) {
	return p.key.openBackupStoreKey(sealed, sealedFor)
}

// Listed is when the control service last said what is wanted, or that nothing has changed: the loop has that list. It is zero before the first time since the start.
func (p *Process) Listed() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.listed
}

// Options are what the process runs with. The last ones are for tests; nil or empty is the real thing.
type Options struct {
	// StateDir and RuntimeDir are its own: the key for secrets, the last list and what the Loop keeps, and the status.
	StateDir, RuntimeDir string
	// AgentStateDir and AgentRuntimeDir are those of the VPN agent, which are only read.
	AgentStateDir, AgentRuntimeDir string
	// ControlFile is the root-only file with the control service's address and audience.
	ControlFile string
	Version     string
	Log         *slog.Logger

	// Loop makes the loop; nil makes one that knows no Docker.
	Loop func(p *Process) (Loop, error)

	Now     func() time.Time
	HTTP    *http.Client
	Outside agent.Outside
	// Program is the file of this program. When another one is in its place, the process ends, so that systemd starts that.
	Program string
}

// Run runs the process until ctx ends or the program is another one, which are no errors.
func Run(ctx context.Context, o Options) error {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Loop == nil {
		o.Loop = func(p *Process) (Loop, error) { return &noDocker{changed: p.Changed}, nil }
	}
	started, err := program(&o)
	if err != nil {
		return err
	}
	p := &Process{o: o, poke: make(chan struct{}, 1), wanted: map[string]bool{}}
	if p.key, err = loadSealing(o.StateDir, o.Log); err != nil {
		return err
	}
	if p.loop, err = o.Loop(p); err != nil {
		return err
	}

	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	ended := make(chan error, 1)
	wg.Go(func() { ended <- p.loop.Run(ctx) })
	wg.Go(func() { p.serve(ctx) })
	look, tell := time.NewTicker(lookAtProgram), time.NewTicker(writeStatus)
	defer look.Stop()
	defer tell.Stop()
	p.writeStatus()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-ended:
			if ctx.Err() != nil {
				return nil
			}
			return cmp.Or(err, errors.New("the loop for the containers ended"))
		case <-tell.C:
			p.writeStatus()
		case <-look.C:
			if now, err := os.Stat(o.Program); err == nil && !os.SameFile(started, now) {
				o.Log.Info("another version of the program was installed: this one ends, so that systemd starts that")
				return nil
			}
		}
	}
}

// program is the file that runs. By default it is asked of the process itself: another one may be in its place since it
// started.
func program(o *Options) (os.FileInfo, error) {
	if o.Program != "" {
		return os.Stat(o.Program)
	}
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	o.Program = path
	return os.Stat("/proc/self/exe")
}

// serve calls the control service as the node that this machine is, and begins anew when that changes.
func (p *Process) serve(ctx context.Context) {
	type stamp struct {
		size int64
		at   time.Time
		file os.FileInfo
	}
	same := func(a, b stamp) bool {
		return a.size == b.size && a.at.Equal(b.at) && (a.file == nil) == (b.file == nil) && (a.file == nil || os.SameFile(a.file, b.file))
	}
	stampOf := func(path string) stamp {
		if f, err := os.Lstat(path); err == nil {
			return stamp{f.Size(), f.ModTime(), f}
		}
		return stamp{}
	}
	var seenState, seenControl stamp
	var is *agent.Identity
	stop := func() {}
	defer func() { stop() }()
	trouble := ""
	for first := true; ; {
		nowState, nowControl := stampOf(agent.File(p.o.AgentStateDir)), stampOf(p.o.ControlFile)
		if first || !same(seenState, nowState) || !same(seenControl, nowControl) {
			id, err := agent.LoadIdentity(p.o.AgentStateDir, p.o.ControlFile)
			what := ""
			switch {
			case err == nil && is.Same(id):
			case err == nil:
				stop()
				is, stop = id, p.begin(ctx, id)
			case errors.Is(err, agent.ErrNotJoined):
				stop()
				is, stop = nil, func() {}
				what = agent.ErrNotJoined.Error()
				p.says(what)
			default: // what was goes on, and the file is read again
				what = "the state of the agent cannot be read: " + err.Error()
				if is == nil {
					p.says(what)
				}
			}
			if what != "" && what != trouble {
				p.o.Log.Warn("waiting for the agent of the network", "error", err)
			}
			trouble = what
			if err == nil || errors.Is(err, agent.ErrNotJoined) {
				seenState, seenControl, first = nowState, stampOf(p.o.ControlFile), false
			}
		}
		if !agent.Wait(ctx, lookAtState) {
			return
		}
	}
}

// begin starts the calls of a node. The function that it returns ends them.
func (p *Process) begin(ctx context.Context, id *agent.Identity) (stop func()) {
	p.o.Log.Info("the node of this machine", "node", cmp.Or(id.Name, id.ID))
	file := filepath.Join(p.o.StateDir, "service.addresses")
	var known []netip.Addr
	if raw, err := statefile.Read(file, 64<<10); err == nil {
		_ = json.Unmarshal(raw, &known)
	}
	for _, a := range id.Addresses {
		if !slices.Contains(known, a) {
			known = append(known, a)
		}
	}
	c := id.Client(agent.Calling{
		Now: p.o.Now, HTTP: p.o.HTTP, Outside: p.o.Outside, Addresses: known,
		Keep: func(now []netip.Addr) {
			raw, err := json.Marshal(now)
			if err == nil {
				err = statefile.Write(file, raw)
			}
			if err != nil {
				p.o.Log.Warn("the addresses of the control service cannot be saved", "error", err)
			}
		},
		Through: func() []netip.Addr { return agent.Reached(p.o.AgentStateDir, p.o.AgentRuntimeDir, p.o.Now()) },
	})
	if p.node != id.ID {
		p.become(id.ID)
	}
	ctx, cancel := context.WithCancel(ctx)
	s := &session{p: p, c: c, inspect: make(chan control.Inspects, 1), answering: make(chan struct{}, 4)}
	s.wg.Go(func() { s.follow(ctx) })
	s.wg.Go(func() { s.report(ctx) })
	s.wg.Go(func() { s.sendInspects(ctx) })
	if l, ok := p.loop.(UsageLoop); ok && l.Usage() != nil {
		s.wg.Go(func() { s.sendUsage(ctx, l.Usage()) })
	}
	return func() { cancel(); s.wg.Wait(); c.HTTP.CloseIdleConnections() }
}

// become starts with the last list of a node, if there is one.
func (p *Process) become(node string) {
	before := p.node
	p.node, p.etag = node, ""
	p.mu.Lock()
	p.listed = time.Time{} // that was said to another node
	p.mu.Unlock()
	l, etag, err := loadWanted(p.o.StateDir, node)
	switch {
	case err == nil:
		p.etag = etag
		p.take(l)
		return
	case !errors.Is(err, os.ErrNotExist):
		p.o.Log.Warn("the last list of containers is not used", "error", err)
	}
	if before != "" {
		p.take(&control.WantedList{Version: 1, Network: control.ContainerNetwork{ID: node, Name: "nodes-containers"}})
	}
}

func (p *Process) take(l *control.WantedList) {
	p.loop.Take(l)
	p.revision = l.Revision
	wanted := map[string]bool{}
	for _, c := range l.Containers {
		if c.Wanted == control.WantedRunning {
			wanted[c.ID] = true
		}
	}
	services := map[string]bool{}
	for _, s := range l.Services {
		if s.Wanted == control.WantedRunning && (s.Replicas == nil || *s.Replicas > 0) {
			services[s.ID] = true
		}
	}
	p.mu.Lock()
	p.wanted, p.services = wanted, services
	p.mu.Unlock()
	p.writeStatus()
}

// says notes how it goes with the control service.
func (p *Process) says(service string) {
	p.mu.Lock()
	p.service = service
	p.mu.Unlock()
	p.writeStatus()
}

// reached notes an answer that was good.
func (p *Process) reached() {
	p.mu.Lock()
	p.contact = p.o.Now().UTC()
	p.mu.Unlock()
}

// upToDate notes that the loop has the newest list.
func (p *Process) upToDate() {
	p.mu.Lock()
	p.listed = p.o.Now().UTC()
	p.mu.Unlock()
}

func (p *Process) writeStatus() {
	r, _ := p.loop.Report()
	p.mu.Lock()
	defer p.mu.Unlock() // the file has one writer at a time, too
	st := Status{Version: p.o.Version, WrittenAt: p.o.Now().UTC(), Wanted: len(p.wanted), Service: p.service, LastContact: p.contact, Cleanup: cleanupStatus(r.Cleanup)}
	if r.Docker != nil {
		st.Docker, st.Swarm = r.Docker.Version, r.Docker.Swarm
	}
	if r.Subnets != nil && r.Subnets.SwarmRange != nil {
		st.SwarmRange = fmt.Sprintf("%s, a /%d for each network", strings.Join(r.Subnets.SwarmRange.Subnets, ", "), r.Subnets.SwarmRange.NetworkSize)
	}
	for _, c := range r.Containers {
		if c.State == control.StateRunning && p.wanted[c.ID] {
			st.Running++
		}
	}
	if j, ok := p.loop.(interface{ Relay() string }); ok {
		st.Relay = j.Relay()
	}
	st.Services = len(p.services)
	if r.Swarm != nil {
		st.ServicesRunning = new(int)
		for _, s := range r.Swarm.Services {
			if p.services[s.ID] && s.Running > 0 && s.Running >= s.Replicas {
				*st.ServicesRunning++
			}
		}
	}
	raw, err := json.Marshal(st)
	if err == nil {
		err = statefile.WriteRuntime(StatusFile(p.o.RuntimeDir), raw)
	}
	if err != nil {
		p.o.Log.Warn("the status cannot be written", "error", err)
	}
}

// noDocker is the loop of a machine whose Docker nobody asks.
type noDocker struct{ changed func() }

func (n *noDocker) Run(ctx context.Context) error {
	n.changed()
	<-ctx.Done()
	return nil
}
func (*noDocker) Take(*control.WantedList)                 {}
func (*noDocker) Report() (control.ContainersReport, bool) { return control.ContainersReport{}, true }
func (*noDocker) Inspect(context.Context, string) ([]byte, string, error) {
	return nil, "", errors.New("there is no Docker")
}
func (*noDocker) Logs(context.Context, control.LogQuestion) control.LogAnswer {
	problem := "the agent of this node knows no Docker"
	return control.LogAnswer{Problem: &problem}
}
