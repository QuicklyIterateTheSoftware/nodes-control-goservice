// Package endtoend is a test of the two sides of the containers and swarm services together (docs/contract.md, sections 14 to 19): the control
// service with its database, and on each node the second process of the agent with a Docker of enginetest. A test does what a
// consumer does, over HTTP, and looks at the answers and at Docker.
package endtoend

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/cleanup"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/managed"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/mirror"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/relays"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/runner"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/services"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/subnets"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/terminals"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	containersPath = "/nodes/api/containers"
	mebi           = 1 << 20

	// token, password and content are the secrets of every request here. They may be in Docker, and nowhere else.
	token    = "hush-hush-token"
	password = "hush-hush-password"
	content  = "hush-hush-content" // of a secret file
)

// Ids that a consumer chose.
const (
	one   = "0c000000-0000-4000-8000-000000000001"
	two   = "0c000000-0000-4000-8000-000000000002"
	three = "0c000000-0000-4000-8000-000000000003"
	four  = "0c000000-0000-4000-8000-000000000004"
	five  = "0c000000-0000-4000-8000-000000000005"
)

// world is the control service, with the rate limits of the real one, and its nodes. All have one clock, which runs and which
// a test can move on.
type world struct {
	*testkit.Env
	t       *testing.T
	started time.Time
	nodes   []*node
	answers buffer // all that a consumer was told
}

// worlds bounds how many tests of this package have a world at once, on any machine. Each world has a database of about
// 9 MB, all packages share one test Postgres, and pgtest stops that at 300 MB: 24 CPUs had too many (nodes-35).
var worlds = make(chan struct{}, 6)

func newWorld(t *testing.T, nodes ...string) *world {
	t.Helper()
	t.Parallel()
	worlds <- struct{}{}
	t.Cleanup(func() { <-worlds }) // the first registered runs last, when the database is gone
	w := &world{Env: testkit.StartLimited(t, server.NewLimits()), t: t, started: time.Now()}
	w.Clock.Set(w.started)
	w.Nodes.Now, w.Nodes.Random = w.now, rand.Reader
	w.Sync(t, nodes...)
	t.Cleanup(w.quiet) // when everything has ended
	return w
}

func (w *world) now() time.Time { return w.Clock.Now().Add(time.Since(w.started)) }

// redeploy puts a service with other settings in the place of the one that runs, as a new deployment does. The database stays.
func (w *world) redeploy(set func(*nodes.Nodes)) {
	w.t.Helper()
	was := w.Nodes
	next := &nodes.Nodes{Pool: was.Pool, Network: was.Network, Domain: was.Domain, Now: was.Now, Random: was.Random, Log: was.Log,
		Announce: was.Announce, Changed: was.Changed, EndKey: was.EndKey,
		MirrorVersion: was.MirrorVersion, MirrorClients: was.MirrorClients}
	set(next)
	w.Nodes = nodes.New(next)
	w.URL = w.Serve(w.t, w.Nodes, server.NewLimits())
	w.t.Cleanup(func() { // before the service ends, which waits for the calls that wait for a change
		for _, n := range w.nodes {
			n.stop()
			n.line.cut()
		}
	})
	for _, n := range w.nodes {
		n.line.cut()
		n.line.mend(strings.TrimPrefix(w.URL, "http://"))
	}
}

// later moves the clock on. The first process of each agent goes on measuring.
func (w *world) later(d time.Duration) {
	w.t.Helper()
	w.Clock.Add(d)
	for _, n := range w.nodes {
		n.measure()
	}
}

// until waits until something is so.
func (w *world) until(what string, is func() bool) {
	w.t.Helper()
	for end := time.Now().Add(25 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if is() {
			return
		}
	}
	_, _, all := w.Call(w.t, "qits:agent", "GET", containersPath, nil)
	_, _, deployed := w.Call(w.t, "qits:agent", "GET", servicesPath, nil)
	_, _, ranges := w.Call(w.t, "qits:agent", "GET", subnetsPath, nil)
	w.t.Errorf("not so: %s\ncontainers: %s\nservices: %s\nsubnets: %s", what, all, deployed, ranges)
	for _, n := range w.nodes {
		calls := n.d.Calls()
		w.t.Logf("%s: %+v\ncalls: %q\nlog: %s", n.name, n.d.Containers(), calls[max(0, len(calls)-30):], n.log.String())
	}
	w.t.FailNow()
}

// quiet fails the test when a secret is where it must not be: in an answer, a log, or on the line in readable form.
func (w *world) quiet() {
	w.t.Helper()
	places := map[string]string{"the answers": w.answers.String(), "the log of the service": w.Log.String()}
	for _, n := range w.nodes {
		places["the log of "+n.name] = n.log.String()
		places["what "+n.name+" sent and got"] = n.line.said.String()
	}
	for place, text := range places {
		if text == "" {
			w.t.Errorf("there is nothing in %s: this check checks nothing", place)
		}
		for _, secret := range []string{token, password, content} {
			if strings.Contains(text, secret) {
				w.t.Errorf("%s: a secret is in it", place)
			}
		}
	}
}

// container is one as a consumer sees it.
type container struct {
	ID, Wanted, State     string
	LastState, Problem    *string
	Node                  struct{ ID, Target string }
	MemoryMb              int64
	Generation            int64
	SecretNames           []string
	StartedAt, FinishedAt *time.Time
	ReportedAt            *time.Time
	ExitCode              *int
	Pull                  *struct{ Layers int }
	Volumes               []struct {
		ID, Name, DockerName string
		Mounted              bool
	}
	Inspect *struct {
		ID     string `json:"Id"`
		Config struct{ Env []string }
		Mounts []struct{ Name, Destination string }

		HostConfig struct{ Memory int64 }
	}
}

type orphan struct {
	Kind, ID, Name, State string
	Node                  struct{ Target string }
	DeleteAt              *time.Time
}

// ask is a call of a consumer that has to be answered with status. out can be nil.
func (w *world) ask(status int, method, path string, body, out any) {
	w.t.Helper()
	got, _, raw := w.Call(w.t, testkit.Admin, method, path, body)
	_, _ = w.answers.Write(raw)
	if got != status {
		w.t.Fatalf("%s %s: %d %s, want %d", method, path, got, raw, status)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			w.t.Fatal(err)
		}
	}
}

// refused is a call of a consumer that is refused.
func (w *world) refused(status int, code, method, path string, body any) {
	w.t.Helper()
	var problem struct{ Code string }
	if w.ask(status, method, path, body, &problem); problem.Code != code {
		w.t.Errorf("%s %s: %s, want %s", method, path, problem.Code, code)
	}
}

func (w *world) put(status int, id string, body map[string]any) (c container) {
	w.t.Helper()
	w.ask(status, "PUT", containersPath+"/"+id, body, &c)
	return c
}

func (w *world) post(id, what string) (c container) {
	w.t.Helper()
	w.ask(200, "POST", containersPath+"/"+id+"/"+what, nil, &c)
	return c
}

func (w *world) view(id string) (c container) {
	w.t.Helper()
	w.ask(200, "GET", containersPath+"/"+id, nil, &c)
	return c
}

// unknown reports whether nobody knows the container any more.
func (w *world) unknown(id string) bool {
	w.t.Helper()
	status, _, _ := w.Call(w.t, "qits:agent", "GET", containersPath+"/"+id, nil)
	return status == 404
}

func (w *world) orphans() (all []orphan) {
	w.t.Helper()
	w.ask(200, "GET", "/nodes/api/orphans", nil, &all)
	return all
}

// reaches waits until the service shows a container so, and gives it.
func (w *world) reaches(id, state string, generation int64) (c container) {
	w.t.Helper()
	w.until(id+" is "+state, func() bool {
		c = w.view(id)
		return c.State == state && c.Generation == generation
	})
	return c
}

func (w *world) cleanUp() {
	w.t.Helper()
	if err := w.Nodes.CleanUp(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}
}

// request is one for the image. more replaces its fields.
func request(image string, memoryMb int, more ...map[string]any) map[string]any {
	out := map[string]any{"consumer": "tests", "image": image, "memoryMb": memoryMb}
	for _, m := range more {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

var (
	withSecrets = map[string]any{"environment": map[string]any{"LEVEL": "info"}, "secrets": map[string]any{"TOKEN": token},
		"registryLogin": map[string]any{"username": "somebody", "password": password}}
)

// seedLegacyVolume inserts a pre-existing legacy Docker volume in PostgreSQL and the fake Docker engine so end-to-end
// tests can cover orphan cleanup and removal of legacy volumes while PUT /nodes/api/containers refuses new volumes.
func (w *world) seedLegacyVolume(n *node, containerID, volumeID, name, path string) string {
	w.t.Helper()
	dockerName := "nodes-" + containerID + "-" + name
	var nodeID string
	if err := w.Pool.QueryRow(w.t.Context(), `SELECT node_id FROM container WHERE id = $1`, containerID).Scan(&nodeID); err != nil {
		w.t.Fatal(err)
	}
	if _, err := engine.New(n.d.Socket).CreateVolume(w.t.Context(), dockerName, map[string]string{
		"qits.nodes.id": volumeID, "qits.nodes.name": name, "qits.nodes.consumer": "tests",
	}); err != nil {
		w.t.Fatal(err)
	}
	tx, err := w.Pool.Begin(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(w.t.Context())) //nolint:errcheck
	if _, err := tx.Exec(w.t.Context(), `UPDATE workload SET revision = revision + 1`); err != nil {
		w.t.Fatal(err)
	}
	if _, err := tx.Exec(w.t.Context(), `UPDATE docker_agent SET wanted_revision = (SELECT revision FROM workload) WHERE node_id = $1`, nodeID); err != nil {
		w.t.Fatal(err)
	}
	if _, err := tx.Exec(w.t.Context(), `INSERT INTO container_volume (id, node_id, container_id, name, docker_name, consumer, changed_revision)
		VALUES ($1, $2, $3, $4, $5, 'tests', (SELECT revision FROM workload))`,
		volumeID, nodeID, containerID, name, dockerName); err != nil {
		w.t.Fatal(err)
	}
	if _, err := tx.Exec(w.t.Context(), `UPDATE container SET spec = jsonb_set(spec, '{volumes}',
		COALESCE(spec->'volumes', '[]'::jsonb) || jsonb_build_array(jsonb_build_object('name', $2::text, 'path', $3::text)))
		WHERE id = $1`, containerID, name, path); err != nil {
		w.t.Fatal(err)
	}
	if err := tx.Commit(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}
	w.Nodes.WakeWorkload()
	w.until("legacy volume "+volumeID+" is reported", func() bool {
		var reported bool
		err := w.Pool.QueryRow(w.t.Context(), `SELECT EXISTS (SELECT 1 FROM reported_volume WHERE node_id = $1 AND id = $2)`, nodeID, volumeID).Scan(&reported)
		return err == nil && reported
	})
	return dockerName
}

func policy(name string) map[string]any {
	return map[string]any{"restart": map[string]any{"policy": name}}
}

// node is a machine that has joined, with its Docker. The first process of its agent is only its state and its measuring.
type node struct {
	w    *world
	name string
	dir  string
	// local is the network that the machine is in, another one for each.
	local string
	d     *enginetest.Engine
	line  *line
	log   buffer
	// first makes the calls of the first process.
	first *control.Client
	end   func()

	mu   sync.Mutex
	free int64 // MiB
}

// nodeDir makes a directory for a node's files in /dev/shm so statefile fsyncs stay on tmpfs, falling back to t.TempDir.
func nodeDir(t *testing.T) string {
	t.Helper()
	if dir, err := os.MkdirTemp("/dev/shm", "nodes-e2e-*"); err == nil {
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return dir
	}
	return t.TempDir()
}

// join makes the machine of a target a node with so much free memory, and starts the second process there. prepare changes its Docker before that.
func (w *world) join(target string, freeMb int64, prepare ...func(*enginetest.Engine)) *node {
	w.t.Helper()
	own := len(w.nodes) + 1
	dir := nodeDir(w.t)
	srvRoot := filepath.Join(dir, "srv")
	if err := os.MkdirAll(srvRoot, 0o755); err != nil {
		w.t.Fatal(err)
	}
	ids := enginetest.WithSwarmIDs(fmt.Sprintf("%s%d", enginetest.SwarmID[:24], own), fmt.Sprintf("%s%d", enginetest.LocalNode[:24], own))
	n := &node{w: w, name: target, dir: dir, local: fmt.Sprintf("192.168.%d.0/24", own), free: freeMb, d: enginetest.New(w.t, enginetest.WithClock(w.now), ids, enginetest.WithSrvRoot(srvRoot)),
		line: newLine(w.t, strings.TrimPrefix(w.URL, "http://"))}
	// Without a gateway is the network of the machine, 192.168.<own>.0/24; the numbers are little-endian.
	if err := os.WriteFile(n.path("route"), fmt.Appendf(nil, "Iface\tDestination\tGateway \tFlags\tRefCnt\tUse\tMetric\tMask\t\tMTU\tWindow\tIRTT\n"+
		"eth0\t00000000\t01%02XA8C0\t0003\t0\t0\t0\t00000000\t0\t0\t0\neth0\t00%02XA8C0\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0\n", own, own), 0o600); err != nil {
		w.t.Fatal(err)
	}
	for _, do := range prepare {
		do(n.d)
	}
	w.nodes = append(w.nodes, n)
	if _, err := agent.Join(w.t.Context(), agent.Joining{StateDir: n.path("agent"), ControlFile: agent.ControlFile(n.path("etc")), URL: "https://nodes." + testkit.Domain, Token: w.Token(w.t, target), HTTP: n.line.client()}); err != nil {
		w.t.Fatal(err)
	}
	id, err := agent.LoadIdentity(n.path("agent"), agent.ControlFile(n.path("etc")))
	if err != nil {
		w.t.Fatal(err)
	}
	n.first = id.Client(agent.Calling{Now: w.now, HTTP: n.line.client()})
	n.has(freeMb)
	ctx, cancel := context.WithCancel(context.Background())
	var measuring sync.WaitGroup
	measuring.Go(func() {
		for agent.Wait(ctx, 15*time.Second) {
			n.measure()
		}
	})
	w.t.Cleanup(func() { cancel(); measuring.Wait(); n.stop() })
	n.start()
	w.until(target+" takes containers", func() bool { return w.reported(target) })
	return n
}

// reported reports whether the service has a report of a node.
func (w *world) reported(target string) (ready bool) {
	err := w.Pool.QueryRow(w.t.Context(), "SELECT docker_version IS NOT NULL FROM docker_agent JOIN node ON id = node_id WHERE target_name = $1", target).Scan(&ready)
	return err == nil && ready
}

func (n *node) path(name string) string { return filepath.Join(n.dir, name) }

// has changes the free memory.
func (n *node) has(freeMb int64) {
	n.w.t.Helper()
	n.mu.Lock()
	n.free = freeMb
	n.mu.Unlock()
	if err := n.measure(); err != nil {
		n.w.t.Fatal(err)
	}
}

// measure sends the resources, as the first process does every 15 s. It is an error while the service is away.
func (n *node) measure() error {
	n.mu.Lock()
	free := n.free
	n.mu.Unlock()
	return n.first.Resources(context.Background(), control.Resources{Memory: control.Memory{TotalBytes: (free + 2048) * mebi, AvailableBytes: (free + 2048) * mebi}, CPU: control.CPU{Cores: 4}})
}

// start starts the second process, as systemd does.
func (n *node) start() {
	n.w.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	client := n.line.client()
	go func() {
		ended <- containers.Run(ctx, containers.Options{StateDir: n.path("own"), RuntimeDir: n.path("run"), AgentStateDir: n.path("agent"), AgentRuntimeDir: n.path("agent-run"),
			ControlFile: agent.ControlFile(n.path("etc")), Version: testkit.AgentVersion, Log: slog.New(slog.NewTextHandler(&n.log, nil)), Now: n.w.now, HTTP: client,
			Loop: containers.Join(runner.New(runner.Options{Docker: engine.New(n.d.Socket), DaemonStart: n.d.StartedAt, Lstat: n.d.Lstat, Memory: func() (int64, error) { return 0, nil }, Tick: 5 * time.Millisecond}),
				services.New(services.Options{Docker: engine.New(n.d.Socket), DaemonStart: n.d.StartedAt, Servers: func() []string { return []string{"192.0.2.53"} },
					Socket: func() (int, bool) { return 998, true }, Tick: 5 * time.Millisecond, Poll: 10 * time.Millisecond}),
				subnets.New(subnets.Options{Docker: engine.New(n.d.Socket), Routes: n.path("route"), Tick: 5 * time.Millisecond}),
				relays.New(relays.Options{Docker: engine.New(n.d.Socket), Tick: 5 * time.Millisecond}),
				cleanup.New(cleanup.Options{Docker: engine.New(n.d.Socket), Tick: 5 * time.Millisecond}),
				mirror.New(mirror.Options{Docker: engine.New(n.d.Socket), Tick: 5 * time.Millisecond, Poll: 5 * time.Millisecond, Ready: n.mirrorReady, SrvRoot: n.path("srv"), Fchown: func(int, int, int) error { return nil }}),
				managed.New(managed.Options{Docker: engine.New(n.d.Socket), Tick: 5 * time.Millisecond, Pause: 10 * time.Millisecond}),
				terminals.New(terminals.Options{Docker: engine.New(n.d.Socket)}), nil)})
	}()
	n.end = func() {
		cancel()
		select {
		case err := <-ended:
			if err != nil {
				n.w.t.Errorf("the process on %s: %v", n.name, err)
			}
		case <-time.After(10 * time.Second):
			n.w.t.Errorf("the process on %s does not end", n.name)
		}
	}
}

// stop ends the second process and waits for that.
func (n *node) stop() {
	n.w.t.Helper()
	if n.end != nil {
		n.end()
		n.end = nil
	}
}

func (n *node) status() containers.Status {
	st, err := containers.ReadStatus(n.path("run"))
	if err != nil {
		return containers.Status{}
	}
	return *st
}

// of is the only container for an id in Docker, and its zero value when there is none.
func (n *node) of(id string) enginetest.Container {
	n.w.t.Helper()
	var found []enginetest.Container
	for _, c := range n.d.Containers() {
		if c.Config.Labels["qits.nodes.id"] == id {
			found = append(found, c)
		}
	}
	if len(found) > 1 {
		n.w.t.Fatalf("there are %d containers for %s", len(found), id)
	}
	if found == nil {
		return enginetest.Container{}
	}
	return found[0]
}

// volume is one of Docker with its size, which a test sets to know it again; false when there is none.
func (n *node) volume(name string) (engine.VolumeSize, bool) {
	n.w.t.Helper()
	all, err := engine.New(n.d.Socket).VolumeSizes(n.w.t.Context())
	if err != nil {
		n.w.t.Fatal(err)
	}
	i := slices.IndexFunc(all, func(v engine.VolumeSize) bool { return v.Name == name })
	if i < 0 {
		return engine.VolumeSize{}, false
	}
	return all[i], true
}

// foreign makes and starts a container that no agent made.
func (n *node) foreign(name string, labels map[string]string) (id string) {
	n.w.t.Helper()
	c := engine.New(n.d.Socket)
	n.d.Load("foreign:1", enginetest.Image{})
	id, _, err := c.Create(n.w.t.Context(), engine.Spec{Name: name, Image: "foreign:1", Labels: labels})
	if err == nil {
		_, err = c.Start(n.w.t.Context(), id)
	}
	if err != nil {
		n.w.t.Fatal(err)
	}
	return id
}

// writes are the calls to Docker since the first so many that change something, in the order of their texts.
func (n *node) writes(since int) (out []string) {
	for _, c := range n.d.Calls()[since:] {
		if !strings.HasPrefix(c, "GET ") {
			out = append(out, c)
		}
	}
	slices.Sort(out)
	return out
}

// same fails the test when a container is not the same one in the same run as before.
func (n *node) same(before enginetest.Container) {
	n.w.t.Helper()
	now := n.of(before.Config.Labels["qits.nodes.id"])
	if now.ID != before.ID || !now.State.StartedAt.Equal(before.State.StartedAt) || now.State.Status != before.State.Status || now.RestartCount != before.RestartCount {
		n.w.t.Errorf("it was %s %+v and is %s %+v", before.ID, before.State, now.ID, now.State)
	}
}

// line is what stands between a node and the service. It can be cut, and keeps what went over it.
type line struct {
	l    net.Listener
	said buffer
	wg   sync.WaitGroup

	mu    sync.Mutex
	to    string
	isCut bool
	conns map[net.Conn]bool
}

func newLine(t *testing.T, to string) *line {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &line{to: to, l: l, conns: map[net.Conn]bool{}}
	p.wg.Go(func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			p.wg.Go(func() { p.pass(c) })
		}
	})
	t.Cleanup(func() { _ = l.Close(); p.cut(); p.wg.Wait() })
	return p
}

func (p *line) pass(c net.Conn) {
	defer c.Close()
	p.mu.Lock()
	to := p.to
	p.mu.Unlock()
	s, err := net.Dial("tcp", to)
	if err != nil {
		return
	}
	defer s.Close()
	p.mu.Lock()
	if p.isCut || p.to != to {
		p.mu.Unlock()
		return
	}
	p.conns[c], p.conns[s] = true, true
	p.mu.Unlock()
	defer func() { p.mu.Lock(); delete(p.conns, c); delete(p.conns, s); p.mu.Unlock() }()
	var both sync.WaitGroup
	one := func(to, from net.Conn) {
		_, _ = io.Copy(io.MultiWriter(to, &p.said), from)
		_, _ = to.Close(), from.Close()
	}
	both.Go(func() { one(s, c) })
	both.Go(func() { one(c, s) })
	both.Wait()
}

// cut breaks everything that is open, also a call that waits, and lets nothing through until mend.
func (p *line) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.isCut = true
	for c := range p.conns {
		_ = c.Close()
	}
}

// mend lets everything through again, to another service when one is given.
func (p *line) mend(to ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.isCut = false
	if len(to) > 0 {
		p.to = to[0]
	}
}

// client reaches the service over the line, whatever the host in the URL. TLS is left out: the tests of the agent have it.
func (p *line) client() *http.Client {
	return &http.Client{Transport: &http.Transport{DialTLSContext: func(ctx context.Context, _, address string) (net.Conn, error) {
		if address != "nodes."+testkit.Domain+":443" {
			return nil, errors.New("this is not the control service: " + address)
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp", p.l.Addr().String())
	}}}
}

type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}
