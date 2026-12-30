// Package enginetest is a Docker for tests: the calls of the Engine API that package engine makes, over a unix socket, with containers,
// volumes, networks and images in memory. It refuses what the real one refuses, with its statuses and words, as moby's source at v29.1.0 has them.
//
// It can be a manager of a swarm (SetSwarm), with services, tasks, nodes and secrets, as swarmkit in that source has them. The swarm works by itself, a step each few
// milliseconds, and replaces, starts again and rolls back tasks. What it does not do: it only knows replicated services; it waits neither for the delay of a restart nor for
// the time of monitoring, nor counts MaxAttempts; an old container ends at once; volumes and images are the same on all nodes, and no path of a machine is missing; and a network whose
// subnet overlaps another one's works.
//
// It is stricter in one thing: a field in a request that it does not know is a 400, where Docker ignores it without a word.
package enginetest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Engine is one Docker with its machine. Its methods are the hooks of the tests; all are safe for concurrent use. A container is named to
// them by its ID or name, and one that is not there fails the test.
type Engine struct {
	// Socket is where it listens.
	Socket string

	t   testing.TB
	now func() time.Time

	mu          sync.Mutex
	server      *http.Server
	served      chan struct{}
	epoch       int // rises at each end of the daemon: what it had begun is void
	started     time.Time
	gate        chan struct{} // closed while it answers
	restarts    time.Duration
	version     string
	api         apiVersion
	least       apiVersion
	swarmID     string
	local       string // the ID of this node in it
	swarm       string
	cluster     *swarm
	state       string // of a node whose part in a swarm does not work, else ""
	stateError  string
	addresses   []string
	inits       []json.RawMessage
	faults      []InitFault
	security    []string
	noSwapLimit bool
	devices     map[string]bool
	paths       map[string]fs.FileMode // see SetPath
	srvRoot     string                 // see WithSrvRoot
	replaced    map[string]int         // see ReplaceDirectory
	containers  map[string]*container
	volumes     map[string]*volume
	networks    map[string]*network
	unseen      int               // see ShowNetworksLate
	images      map[string]*image // by "repository:tag" and "repository@digest"
	nameless    map[*image]bool   // those on the machine that have lost their names
	registry    map[string]*image
	pulls       map[string]*pullRule
	logins      map[string]Login
	failures    []*failure
	meanwhile   []*meanwhile
	calls       []string
	events      []event
	listeners   map[*listener]bool
	execs       map[string]*execInstance
	execOrder   []string
	attaches    map[string]*attachInstance
	onExec      ExecHandler
	onExecRun   ExecHandler
	onAttach    AttachHandler
	resizes     []ResizeRecord
}

// Option changes an Engine before it listens.
type Option func(*Engine)

// WithClock gives it another clock. Waiting (a restart, a slow stop) goes by the real one.
func WithClock(now func() time.Time) Option { return func(e *Engine) { e.now = now } }

// WithSwarmIDs gives its swarm another ID than SwarmID, and its node another one than LocalNode: for a test with several machines.
func WithSwarmIDs(swarm, node string) Option {
	return func(e *Engine) { e.swarmID, e.local, e.cluster.nodes[0].ID = swarm, node, node }
}

// WithRestartDelay is how long a container waits before its restart policy starts it again; Docker begins with 100 ms, this with 10.
func WithRestartDelay(d time.Duration) Option { return func(e *Engine) { e.restarts = d } }

// WithVersion makes it another Docker: "25.0.0", "1.44".
func WithVersion(version, api string) Option {
	return func(e *Engine) { e.setVersion(version, api) }
}

// WithSrvRoot maps /srv/... bind mounts to dir on the host filesystem when checking whether a bind source exists.
func WithSrvRoot(dir string) Option { return func(e *Engine) { e.srvRoot = dir } }

// New starts one, which ends with the test. It is Docker 29.1.0 with API 1.52, without a swarm, and with /dev/kvm, /dev/fuse and /dev/net/tun. Its machine has two addresses, as every
// one in this network.
func New(t testing.TB, options ...Option) *Engine {
	t.Helper()
	// Not t.TempDir: it has the test's name in it, and a socket's path may have 107 bytes.
	dir, err := os.MkdirTemp("", "dkr")
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{Socket: filepath.Join(dir, "docker.sock"), t: t, now: time.Now, restarts: 10 * time.Millisecond, gate: make(chan struct{}),
		swarm: "none", swarmID: SwarmID, local: LocalNode, cluster: newSwarm(), addresses: []string{"192.0.2.1 on eth0", "100.97.0.2 on nodes0"}, security: []string{"name=apparmor", "name=seccomp,profile=builtin", "name=cgroupns"},
		devices: map[string]bool{"/dev/kvm": true, "/dev/fuse": true, "/dev/net/tun": true}, paths: map[string]fs.FileMode{"/srv": fs.ModeDir},
		replaced: map[string]int{}, containers: map[string]*container{}, volumes: map[string]*volume{}, networks: map[string]*network{}, images: map[string]*image{},
		nameless: map[*image]bool{}, registry: map[string]*image{}, pulls: map[string]*pullRule{}, logins: map[string]Login{}, listeners: map[*listener]bool{},
		execs: map[string]*execInstance{}, attaches: map[string]*attachInstance{}}
	close(e.gate)
	e.setVersion("29.1.0", "1.52")
	for _, o := range options {
		o(e)
	}
	for _, name := range []string{"bridge", "host", "none"} {
		driver := name
		if name == "none" {
			driver = "null"
		}
		n := &network{ID: newID(), Name: name, Driver: driver, Options: map[string]string{}, Labels: map[string]string{}, Scope: "local"}
		if name == "bridge" {
			n.IPAM = plan("172.17.0.0/16")
		}
		e.networks[n.ID] = n
	}
	e.Up()
	t.Cleanup(func() {
		e.Resume()
		e.down(false)
		_ = os.RemoveAll(dir)
	})
	return e
}

func newID() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (e *Engine) setVersion(version, api string) {
	v, ok := parseVersion(api)
	if !ok {
		e.t.Fatalf("%q is not a version of the API", api)
	}
	e.version, e.api, e.least = version, v, apiVersion{1, 24}
	if major, _, _ := strings.Cut(version, "."); major == "29" {
		e.least = apiVersion{1, 44}
	}
}

// SetVersion is another Docker from the next call on, as after an update; see Restart.
func (e *Engine) SetVersion(version, api string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.setVersion(version, api)
}

// SetSwarm makes the node none, manager or worker. The first manager makes the swarm; it stays as it is while the role is another one.
func (e *Engine) SetSwarm(role string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.swarm = role
	if role == "manager" {
		e.swarmNetworks()
		e.kick()
	}
}

// NoSwapLimit makes the machine one whose kernel cannot limit swap.
func (e *Engine) NoSwapLimit() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.noSwapLimit = true
}

// SetAppArmor says whether the machine has it, as it does at first.
func (e *Engine) SetAppArmor(on bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.security = []string{"name=seccomp,profile=builtin", "name=cgroupns"}
	if on {
		e.security = append([]string{"name=apparmor"}, e.security...)
	}
}

// SetDevices are those that the machine has from now on.
func (e *Engine) SetDevices(paths ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.devices = map[string]bool{}
	for _, p := range paths {
		e.devices[p] = true
	}
}

// StartedAt is when the daemon started, as the time of /run/docker.pid tells it.
func (e *Engine) StartedAt() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.started
}

// Calls are all calls so far, like "POST /containers/create": without the version and the query.
func (e *Engine) Calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}

// Hang keeps the socket open and answers nothing any more, until Resume. The containers go on.
func (e *Engine) Hang() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.answers() {
		e.gate = make(chan struct{})
	}
}

// Resume answers again, also the calls that waited.
func (e *Engine) Resume() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.answers() {
		close(e.gate)
	}
}

func (e *Engine) answers() bool {
	select {
	case <-e.gate:
		return true
	default:
		return false
	}
}

// pass waits while it hangs; false when the caller is gone.
func (e *Engine) pass(ctx context.Context) bool {
	e.mu.Lock()
	gate := e.gate
	e.mu.Unlock()
	select {
	case <-gate:
		return true
	case <-ctx.Done():
		return false
	}
}

// Shutdown ends the daemon in order, as systemctl stop or a shutdown of the machine does: it stops all containers, and the socket goes away.
func (e *Engine) Shutdown() { e.down(true) }

// Crash ends the machine at once. That the containers ended is found out by the next Up.
func (e *Engine) Crash() { e.down(false) }

func (e *Engine) down(orderly bool) {
	e.mu.Lock()
	server, served := e.server, e.served
	if server == nil {
		e.mu.Unlock()
		return
	}
	e.server = nil
	e.epoch++
	e.cluster.pending = false
	if orderly {
		for _, c := range e.containers {
			if c.state.Running {
				// Not by hand: its restart policy still counts.
				e.end(c, 143, false)
			}
		}
	}
	e.mu.Unlock()
	_ = server.Close()
	<-served
	_ = os.Remove(e.Socket)
}

// Up starts the daemon after Shutdown or Crash. Containers that it left running have exited now, with 255 and at a time AFTER the daemon's start.
// Those whose restart policy says so are started: with always also one that was stopped by hand, with on-failure one with an exit code.
func (e *Engine) Up() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.server != nil {
		return
	}
	at := e.now().UTC()
	if !at.After(e.started) {
		at = e.started.Add(time.Millisecond)
	}
	for _, c := range e.containers {
		if !at.After(c.state.FinishedAt) {
			at = c.state.FinishedAt.Add(time.Millisecond)
		}
	}
	e.started = at
	for _, c := range e.containers {
		if c.state.Running {
			c.stopped(255, at.Add(time.Millisecond))
		}
	}
	for _, c := range e.containers {
		if c.startedBefore && c.wantsRestart() {
			c.restartCount = 0
			if err := e.run(c); err != nil {
				c.failed(err)
			}
		}
	}
	l, err := net.Listen("unix", e.Socket)
	if err != nil {
		e.t.Errorf("the fake Docker cannot listen: %v", err)
		return
	}
	server, served := &http.Server{Handler: http.HandlerFunc(e.serve)}, make(chan struct{})
	e.server, e.served = server, served
	e.kick()
	go func() {
		defer close(served)
		_ = server.Serve(l)
	}()
}

// Reboot is a crash of the machine and its next start.
func (e *Engine) Reboot() {
	e.Crash()
	e.Up()
}

// Restart is systemctl restart docker, without live-restore.
func (e *Engine) Restart() {
	e.Shutdown()
	e.Up()
}

type failure struct {
	method, path string
	status       int
	message      string
}

// Fail refuses the next call with this method whose path (without the version) begins with path.
func (e *Engine) Fail(method, path string, status int, message string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.failures = append(e.failures, &failure{method, path, status, message})
}

type meanwhile struct {
	method, path string
	do           func()
}

// Meanwhile does something when the next call with this method and this beginning of its path arrives, before it is answered: what somebody else does at that moment.
func (e *Engine) Meanwhile(method, path string, do func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.meanwhile = append(e.meanwhile, &meanwhile{method, path, do})
}
