package services

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

const (
	node   = "00000000-0000-4000-8000-000000000001"
	one    = "11111111-0000-4000-8000-000000000001"
	two    = "11111111-0000-4000-8000-000000000002"
	second = "zsecondnode00000000000000"
)

// world is a manager with a Docker, the loop, and a clock that the test moves on.
type world struct {
	t       *testing.T
	d       *enginetest.Engine
	l       *Loop
	dir     string
	srvRoot string
	fchown  func(fd, uid, gid int) error
	log     syncBuffer

	mu      sync.Mutex
	ahead   time.Duration
	stands  time.Time // zero while the clock goes
	listed  time.Time
	secrets map[string]containers.ServiceSecrets
	openErr error
	pauses  []time.Duration
	servers []string
	hook    func() // in each look at the swarm, after its last question to Docker

	revision int64
	want     map[string]control.WantedService
	removals []control.Removal
	end      func()
	seen     bytes.Buffer  // all that was ever reported
	patience time.Duration // of until, a minute when it is 0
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

// The world is the Host.
func (w *world) Log() *slog.Logger { return slog.New(slog.NewTextHandler(&w.log, nil)) }
func (w *world) StateDir() string  { return w.dir }
func (w *world) Changed()          {}
func (w *world) Now() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stands.IsZero() {
		return w.stands.Add(w.ahead)
	}
	return time.Now().Add(w.ahead)
}
func (w *world) Listed() time.Time { w.mu.Lock(); defer w.mu.Unlock(); return w.listed }
func (w *world) OpenService(c *control.WantedService) (containers.ServiceSecrets, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.secrets[c.ID], w.openErr
}

// silence begins a world whose loop does not run yet.
func silence(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, dir: filepath.Join(t.TempDir(), "state"), secrets: map[string]containers.ServiceSecrets{}, want: map[string]control.WantedService{},
		servers: []string{"192.0.2.53"}, end: func() {}}
	w.d = enginetest.New(t, enginetest.WithClock(w.Now))
	w.d.SetSwarm("manager")
	w.d.Publish("app:1", enginetest.Image{HealthCheck: true, Content: "one"})
	w.d.Publish("app:2", enginetest.Image{HealthCheck: true, Content: "two"})
	w.d.Publish("app:1b", enginetest.Image{HealthCheck: true, Content: "one"})
	t.Cleanup(func() { w.stop() })
	return w
}

func newWorld(t *testing.T) *world {
	t.Helper()
	w := silence(t)
	w.start()
	return w
}

// start starts the loop, with the list of before.
func (w *world) start() {
	w.t.Helper()
	l := newLoop(w, Options{Docker: engine.New(w.d.Socket), Tick: 2 * time.Millisecond, Poll: 3 * time.Millisecond,
		DaemonStart: w.d.StartedAt,
		SrvRoot:     w.srvRoot,
		Fchown:      w.fchown,
		Servers: func() []string {
			w.mu.Lock()
			hook, servers := w.hook, slices.Clone(w.servers)
			w.mu.Unlock()
			if hook != nil {
				hook()
			}
			return servers
		},
		Socket: func() (int, bool) { return 998, true },
		Sleep: func(ctx context.Context, d time.Duration) bool {
			w.mu.Lock()
			w.pauses = append(w.pauses, d)
			w.mu.Unlock()
			select {
			case <-ctx.Done():
				return false
			case <-time.After(2 * time.Millisecond):
				return true
			}
		}})
	w.l = l
	if w.revision > 0 {
		l.Take(w.list())
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { defer close(ended); _ = l.Run(ctx) }()
	var once sync.Once
	w.end = func() {
		once.Do(func() {
			cancel()
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				buf := make([]byte, 1<<20)
				w.t.Errorf("the loop does not end\n%s", buf[:runtime.Stack(buf, true)])
			}
		})
	}
}

// stop ends the loop as a restart of the agent does.
func (w *world) stop() { w.end() }

// loseNotes is for an agent whose disk is new.
func (w *world) loseNotes() {
	w.t.Helper()
	if err := os.Remove(filepath.Join(w.dir, "services.state")); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) list() *control.WantedList {
	l := &control.WantedList{Version: 1, Revision: w.revision, Network: control.ContainerNetwork{ID: node}, Removals: slices.Clone(w.removals)}
	for _, id := range slices.Sorted(maps.Keys(w.want)) {
		l.Services = append(l.Services, w.want[id])
	}
	return l
}

// tell gives the loop a new list, from a control service that answers.
func (w *world) tell() {
	w.revision++
	w.contact()
	w.l.Take(w.list())
}

func (w *world) contact() { now := w.Now(); w.mu.Lock(); w.listed = now; w.mu.Unlock() }

// of is a deployment of an image.
func of(id string, generation int64, image string) control.WantedService {
	name := map[string]string{one: "dev-one", two: "dev-two"}[id]
	replicas := 1
	d := &control.ServiceDefinition{Consumer: "test", Swarm: enginetest.SwarmID, Name: name, Replicas: 1, Image: image, Init: true, Labels: map[string]string{"app": name},
		Environment: map[string]string{"LOG_LEVEL": "info"}, Update: control.ServiceUpdate{Order: "start-first", MonitorSeconds: 5}, StopGraceSeconds: 10, TimeoutSeconds: 180}
	return control.WantedService{ID: id, Generation: generation, Operation: control.OperationDeploy, Wanted: control.WantedRunning, Consumer: "test", Name: name, Replicas: &replicas,
		DataNodes: []string{}, SecretNames: []string{}, Definition: d}
}

func (w *world) ask(s control.WantedService) { w.t.Helper(); w.want[s.ID] = s; w.tell() }

// change changes the request of a service, whose own definition stays as it is.
func (w *world) change(id string, do func(s *control.WantedService, d *control.ServiceDefinition)) {
	w.t.Helper()
	s := w.want[id]
	if s.Definition != nil {
		raw, _ := json.Marshal(s.Definition)
		s.Definition = &control.ServiceDefinition{}
		if err := json.Unmarshal(raw, s.Definition); err != nil {
			w.t.Fatal(err)
		}
	}
	do(&s, s.Definition)
	w.ask(s)
}

// next is another generation, of which nobody has heard.
func (w *world) next(id, operation string, do func(s *control.WantedService, d *control.ServiceDefinition)) {
	w.t.Helper()
	w.change(id, func(s *control.WantedService, d *control.ServiceDefinition) {
		s.Generation, s.Operation, s.Settled, s.Begun, s.Recreate = s.Generation+1, operation, false, false, false
		if do != nil {
			do(s, d)
		}
	})
}

// settled is the list after the control service has the result.
func (w *world) settled(id string) {
	w.t.Helper()
	healthy := w.report(id).Result != nil && w.report(id).Result.Outcome == control.OutcomeHealthy
	w.change(id, func(s *control.WantedService, _ *control.ServiceDefinition) {
		s.Settled, s.Begun, s.Recreate = true, true, healthy
	})
	w.until("the result is not reported any more", func() bool { r := w.report(id); return r.ID != "" && r.Result == nil })
}

// halt stops the clock: from now on only later moves it, however long the test takes.
func (w *world) halt() { w.mu.Lock(); w.stands = time.Now(); w.mu.Unlock() }

// later moves the clock. One that stands still moves only while no worker is busy: a step that is under way would judge what it has read by the new time, or begin a pause by it that never ends.
func (w *world) later(d time.Duration) {
	w.t.Helper()
	w.mu.Lock()
	stands := !w.stands.IsZero()
	w.mu.Unlock()
	if !stands {
		w.move(d)
		return
	}
	w.until("no worker is busy", func() bool {
		w.l.mu.Lock() // no worker begins before the clock has moved
		defer w.l.mu.Unlock()
		for _, it := range w.l.items {
			if it.busy {
				return false
			}
		}
		w.move(d)
		return true
	})
}

func (w *world) move(d time.Duration) { w.mu.Lock(); w.ahead += d; w.mu.Unlock() }

// until waits until something is so.
func (w *world) until(what string, is func() bool) {
	w.t.Helper()
	// Long, for a machine that is busy: it ends only a test that hangs.
	for end := time.Now().Add(cmp.Or(w.patience, time.Minute)); time.Now().Before(end); time.Sleep(cmp.Or(w.patience/600, time.Millisecond)) {
		if is() {
			return
		}
	}
	calls := w.d.Calls()
	w.t.Fatalf("not so: %s\nreport: %s\ncalls: %q\nlog: %s", what, w.show(), calls[max(0, len(calls)-30):], w.log.String())
}

func (w *world) whole() control.ContainersReport {
	r := control.ContainersReport{Docker: &control.Docker{}}
	w.l.Add(&r)
	raw, _ := json.Marshal(r)
	w.seen.Write(raw)
	return r
}

func (w *world) show() string { raw, _ := json.MarshalIndent(w.whole(), "", " "); return string(raw) }

// report is the service as it is reported; its zero value when it is not.
func (w *world) report(id string) control.ReportedService {
	r := w.whole()
	if r.Swarm != nil {
		for _, s := range r.Swarm.Services {
			if s.ID == id {
				return s
			}
		}
	}
	return control.ReportedService{}
}

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// gets waits for the result of a generation.
func (w *world) gets(id, outcome string, generation int64) control.ServiceResult {
	w.t.Helper()
	w.until(fmt.Sprintf("%s in generation %d is %s", id, generation, outcome), func() bool {
		r := w.report(id).Result
		return r != nil && r.Generation == generation && r.Outcome != control.OutcomePending
	})
	s := w.report(id)
	if s.Result.Outcome != outcome || s.Generation != generation {
		w.t.Fatalf("not %s: %s\nlog: %s", outcome, w.show(), w.log.String())
	}
	return *s.Result
}

// runs deploys a service, and waits until the control service has the result.
func (w *world) runs(s control.WantedService) {
	w.t.Helper()
	w.ask(s)
	w.gets(s.ID, control.OutcomeHealthy, s.Generation)
	w.settled(s.ID)
}

// rests waits until nothing happens any more, after a look at everything.
func (w *world) rests() {
	w.t.Helper()
	w.l.ask(2, true)
	calls, since := -1, time.Now()
	w.until("nothing more happens", func() bool {
		w.l.mu.Lock()
		busy := w.l.asked > 0 || w.l.sweeping
		for _, it := range w.l.items {
			busy = busy || it.busy
		}
		w.l.mu.Unlock()
		if n := len(w.d.Calls()); busy || n != calls {
			calls, since = n, time.Now()
		}
		return time.Since(since) > 20*time.Millisecond
	})
}

func (w *world) applied() int64 {
	if r := w.whole(); r.Swarm != nil {
		return r.Swarm.Revision
	}
	return -1
}

func (w *world) carriedOut() {
	w.t.Helper()
	w.until("the list is carried out", func() bool { return w.applied() == w.revision })
}

func (w *world) service(name string) enginetest.Service {
	w.t.Helper()
	s, ok := w.d.Service(name)
	if !ok {
		w.t.Fatalf("there is no service %s", name)
	}
	return s
}

func (w *world) there(name string) bool { _, ok := w.d.Service(name); return ok }

// writes are the calls that change something in the swarm.
func (w *world) writes() (calls []string) {
	for _, c := range w.d.Calls() {
		for _, what := range []string{"POST /services", "DELETE /services", "POST /secrets", "DELETE /secrets", "POST /networks", "DELETE /networks"} {
			if strings.HasPrefix(c, what) {
				calls = append(calls, c)
			}
		}
	}
	return calls
}

func (w *world) unchanged(what string, do func()) {
	w.t.Helper()
	before := len(w.writes())
	do()
	w.rests()
	if now := w.writes(); len(now) != before {
		w.t.Errorf("%s: %q", what, now[before:])
	}
}

// quiet fails the test when a value is in the log, the notes or anything that was ever reported.
func (w *world) quiet(values ...string) {
	w.t.Helper()
	w.whole()
	notes, _ := os.ReadFile(filepath.Join(w.dir, "services.state"))
	for _, v := range values {
		for name, text := range map[string]string{"log": w.log.String(), "notes": string(notes), "report": w.seen.String()} {
			if i := strings.Index(text, v); i >= 0 {
				w.t.Errorf("%q is in the %s: %s", v, name, text[max(0, i-100):min(len(text), i+100)])
			}
		}
	}
}

// foreign starts a service as somebody else does.
func (w *world) foreign(name string, labels map[string]string, do func(*engine.ServiceSpec)) string {
	w.t.Helper()
	yes := true
	spec := engine.ServiceSpec{Name: name, Image: "app:1", Labels: labels, Replicas: 1, Env: []string{"PASSWORD=hush-hush"}, Init: &yes}
	if do != nil {
		do(&spec)
	}
	doc, err := spec.Document()
	if err != nil {
		w.t.Fatal(err)
	}
	id, _, err := engine.New(w.d.Socket).CreateService(w.t.Context(), doc, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	w.d.WaitService(name)
	return id
}
