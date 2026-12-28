package subnets

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

const (
	first  = "55555555-0000-4000-8000-000000000001"
	second = "55555555-0000-4000-8000-000000000002"
	home   = "eth0 0030A8C0 00000000 0001 0 00F0FFFF" // 192.168.48.0/20
)

// world is a node with a Docker, the loop, and a clock that the test moves on. It is the Host.
type world struct {
	t      *testing.T
	d      *enginetest.Engine
	l      *Loop
	dir    string // of the state
	routes string
	log    syncBuffer
	// timeout is that of each call of Docker, 0 for the real ones.
	timeout time.Duration

	mu      sync.Mutex
	ahead   time.Duration
	listed  time.Time
	changes int
	swarmed int
	end     func()
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func (w *world) Log() *slog.Logger { return slog.New(slog.NewTextHandler(&w.log, nil)) }
func (w *world) StateDir() string  { return w.dir }
func (w *world) Changed()          { w.mu.Lock(); w.changes++; w.mu.Unlock() }
func (w *world) Now() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return time.Now().Add(w.ahead)
}
func (w *world) Listed() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.listed }

func (w *world) later(d time.Duration) { w.mu.Lock(); w.ahead += d; w.mu.Unlock() }
func (w *world) count(n *int) int      { w.mu.Lock(); defer w.mu.Unlock(); return *n }

// silence is a world whose loop does not run yet.
func silence(t *testing.T) *world {
	t.Helper()
	top := t.TempDir()
	w := &world{t: t, d: enginetest.New(t), dir: filepath.Join(top, "state"), routes: filepath.Join(top, "route"), end: func() {}}
	w.route(home)
	t.Cleanup(func() { w.end() })
	return w
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := silence(t)
	w.start()
	return w
}

func (w *world) route(rows ...string) {
	w.t.Helper()
	if err := os.WriteFile(w.routes+"x", []byte(table(rows...)), 0o600); err != nil {
		w.t.Fatal(err)
	}
	if err := os.Rename(w.routes+"x", w.routes); err != nil {
		w.t.Fatal(err)
	}
}

// start starts the agent; nobody has said anything to it in this run.
func (w *world) start() {
	w.t.Helper()
	w.mu.Lock()
	w.listed = time.Time{}
	w.mu.Unlock()
	l := newLoop(w, func() { w.mu.Lock(); w.swarmed++; w.mu.Unlock() }, Options{Docker: &engine.Client{Socket: w.d.Socket, Timeout: w.timeout}, Routes: w.routes, Tick: 2 * time.Millisecond})
	w.l = l
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { defer close(ended); _ = l.Run(ctx) }()
	w.end = sync.OnceFunc(func() {
		cancel()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			w.t.Error("the loop does not end")
		}
	})
}

func (w *world) restart() { w.t.Helper(); w.end(); w.start() }

// saved gives the list of the last run.
func (w *world) saved(id string) { w.l.Take(listWith(id)) }

func (w *world) contact() { now := w.Now(); w.mu.Lock(); w.listed = now; w.mu.Unlock() }

// want is the control service that says it now, in the order of the process.
func (w *world) want(id string) { w.saved(id); w.contact() }

func listWith(id string) *control.WantedList {
	return &control.WantedList{Version: 1, NewSwarm: &control.WantedSwarm{ID: id, Subnet: "172.16.0.0/20", NetworkSize: 24}}
}

func (w *world) report() control.ReportedSubnets {
	var r control.ContainersReport
	w.l.Add(&r)
	return *r.Subnets
}

func (w *world) until(what string, is func(r control.ReportedSubnets) bool) control.ReportedSubnets {
	w.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if r := w.report(); is(r) {
			return r
		}
	}
	raw, _ := json.Marshal(w.report())
	w.t.Fatalf("not so: %s\nreport: %s\nlog: %s", what, raw, w.log.String())
	return control.ReportedSubnets{}
}

// ended waits for the result of a new swarm.
func (w *world) ended(id, state string) (problem string) {
	w.t.Helper()
	r := w.until(id+" is "+state, func(r control.ReportedSubnets) bool {
		return r.NewSwarm != nil && r.NewSwarm.ID == id && r.NewSwarm.State != control.SwarmRunning
	})
	if p := r.NewSwarm.Problem; p != nil {
		problem = *p
	}
	if r.NewSwarm.State != state || (problem == "") != (state == control.SwarmDone) || strings.Contains(problem, "\n") || len([]rune(problem)) > control.MaxSwarmProblem {
		w.t.Fatalf("%s is %s: %q", id, r.NewSwarm.State, problem)
	}
	return problem
}

func (w *world) inits(want int) {
	w.t.Helper()
	if got := w.d.Inits(); len(got) != want {
		w.t.Errorf("%d inits, not %d: %s", len(got), want, got)
	}
}

// quiet lets the loop turn some times, and look at Docker again.
func (w *world) quiet() {
	w.t.Helper()
	for range 2 {
		before := w.infos()
		w.later(lookEvery)
		for end := time.Now().Add(5 * time.Second); w.infos() == before && time.Now().Before(end); time.Sleep(time.Millisecond) {
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// looks waits for some more looks, without another time: there are only some while a swarm is open.
func (w *world) looks() {
	w.t.Helper()
	for before, end := w.infos(), time.Now().Add(5*time.Second); w.infos() < before+3; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			w.t.Fatal("nobody looks")
		}
	}
}

func (w *world) infos() (n int) {
	for _, c := range w.d.Calls() {
		if c == "GET /info" {
			n++
		}
	}
	return n
}

func read(r control.ReportedSubnets) bool { return r.Networks != nil }

func TestTheReport(t *testing.T) {
	w := silence(t)
	w.l = newLoop(w, func() {}, Options{Docker: engine.New(w.d.Socket), Routes: w.routes})
	if raw, _ := json.Marshal(w.report()); string(raw) != `{"swarmState":null,"swarmRange":null,"networks":null,"localNetworks":null,"newSwarm":null}` {
		t.Errorf("before the first look: %s", raw)
	}
	c := engine.New(w.d.Socket)
	if _, err := c.CreateNetwork(t.Context(), engine.NetworkSpec{Name: "shop", Subnet: "172.20.0.0/16"}); err != nil {
		t.Fatal(err)
	}
	w.route(home, "shop 000014AC 00000000 0001 0 0000FFFF")
	w.start()
	r := w.until("the first look", read)
	raw, _ := json.Marshal(r)
	if want := `{"swarmState":"inactive","swarmRange":null,"networks":[{"name":"bridge","driver":"bridge","scope":"local","subnets":["172.17.0.0/16"]},{"name":"host","driver":"host","scope":"local","subnets":[]},` +
		`{"name":"none","driver":"null","scope":"local","subnets":[]},{"name":"shop","driver":"bridge","scope":"local","subnets":["172.20.0.0/16"]}],"localNetworks":[{"interface":"eth0","subnet":"192.168.48.0/20"}],"newSwarm":null}`; string(raw) != want {
		t.Errorf("%s", raw)
	}
	before := w.count(&w.changes)
	w.quiet()
	if now := w.count(&w.changes); now != before {
		t.Errorf("nothing is new, and it is said %d times", now-before)
	}

	// Docker has given its networks as they came: also of a swarm, with its range.
	w.d.SetPool(24)
	w.d.SetSwarm("manager")
	w.later(lookEvery)
	r = w.until("the range", func(r control.ReportedSubnets) bool { return r.SwarmRange != nil })
	if *r.SwarmState != "active" || !reflect.DeepEqual(*r.SwarmRange, control.ReportedRange{Subnets: []string{"10.0.0.0/8"}, NetworkSize: 24}) {
		t.Errorf("%+v", r)
	}
	if !slices.ContainsFunc(r.Networks, func(n control.ReportedNetwork) bool {
		return n.Name == "ingress" && n.Driver == "overlay" && n.Scope == "swarm" && slices.Equal(n.Subnets, []string{"10.0.1.0/24"})
	}) {
		t.Errorf("%+v", r.Networks)
	}
	w.d.SetSwarmAway(true)
	w.later(lookEvery)
	r = w.until("the swarm is away", func(r control.ReportedSubnets) bool { return r.Networks == nil })
	if r.SwarmRange != nil || *r.SwarmState != "active" || len(r.LocalNetworks) != 1 {
		t.Errorf("Docker leaves the networks of the swarm out: %+v", r)
	}
	w.d.SetSwarmAway(false)
	w.d.SetSwarm("worker")
	w.later(lookEvery)
	if r = w.until("a worker", read); r.SwarmRange != nil || *r.SwarmState != "active" {
		t.Errorf("%+v", r)
	}

	// A Docker that was there and is away. Its bridge is no network of the machine all the same.
	w.d.Shutdown()
	w.later(lookEvery)
	r = w.until("Docker is away", func(r control.ReportedSubnets) bool { return r.SwarmState == nil })
	if r.Networks != nil || len(r.LocalNetworks) != 1 {
		t.Errorf("%+v", r)
	}
	w.d.Up()
	_ = os.Remove(w.routes)
	w.later(lookEvery)
	if r = w.until("Docker is back", read); r.LocalNetworks != nil {
		t.Errorf("no routes: %+v", r)
	}
	if n := strings.Count(w.log.String(), "not all subnets"); n != 3 {
		t.Errorf("logged %d times: %s", n, w.log.String())
	}
}

func TestNoDocker(t *testing.T) {
	w := silence(t)
	w.d.Shutdown()
	w.start()
	r := w.until("the look", read)
	if len(r.Networks) != 0 || r.SwarmState != nil || len(r.LocalNetworks) != 1 {
		t.Errorf("%+v", r)
	}
	w.want(first)
	if p := w.ended(first, control.SwarmFailed); !strings.Contains(p, "no Docker") {
		t.Error(p)
	}
	w.inits(0)

	// A socket on which nobody answers is no machine without a Docker.
	if err := os.WriteFile(w.d.Socket, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w.later(lookEvery)
	w.until("nobody answers", func(r control.ReportedSubnets) bool { return r.Networks == nil && r.SwarmState == nil })
	_ = os.Remove(w.d.Socket)
}

func TestWhatDoesNotFitIsNotKnown(t *testing.T) {
	of := func(n int, subnets ...string) (all []engine.Network) {
		one := engine.Network{Name: strings.Repeat("n", 300), Driver: "bridge"}
		for _, s := range subnets {
			one.IPAM.Config = append(one.IPAM.Config, struct{ Subnet, Gateway string }{Subnet: s})
		}
		return slices.Repeat([]engine.Network{one}, n)
	}
	got, err := reported(of(1, "10.1.2.3/24", "fd00::/64", "", "10.1.2.0/24"))
	if err != nil || !slices.Equal(got[0].Subnets, []string{"10.1.2.0/24", "fd00::/64"}) || len([]rune(got[0].Name)) != 255 {
		t.Errorf("%+v %v", got, err)
	}
	var many []string
	for i := range control.MaxNetworkSubnets + 1 {
		many = append(many, fmt.Sprintf("10.1.%d.0/24", i))
	}
	for name, all := range map[string][]engine.Network{"networks": of(control.MaxNetworks + 1), "subnets": of(1, many...), "a subnet": of(1, "x")} {
		if got, err := reported(all); err == nil || got != nil {
			t.Errorf("%s: %d", name, len(got))
		}
	}
}
