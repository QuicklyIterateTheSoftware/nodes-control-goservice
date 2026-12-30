package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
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
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/statefile"
)

const (
	node = "00000000-0000-4000-8000-000000000001"
	one  = "11111111-0000-4000-8000-000000000001"
	two  = "11111111-0000-4000-8000-000000000002"
	vol  = "22222222-0000-4000-8000-000000000001"
	vol2 = "22222222-0000-4000-8000-000000000002"
)

// world is a machine with a Docker, the loop, and a clock that the test moves on.
type world struct {
	t   *testing.T
	d   *enginetest.Engine
	r   *Runner
	dir string
	log syncBuffer

	mu      sync.Mutex
	ahead   time.Duration
	secrets map[string]containers.Secrets
	openErr error
	device  func(string) (int, bool)
	lookErr error             // of every lookup of a path
	looked  func(path string) // after each lookup of a path
	pauses  []time.Duration
	daemon  func() time.Time
	timeout time.Duration
	memory  func() int64 // what is in use on the machine
	room    int64        // on the disk of Docker, negative when nobody can measure it
	srvRoot string
	fchown  func(fd, uid, gid int) error

	revision int64
	want     map[string]control.WantedContainer
	removals []control.Removal
	end      func()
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
	return time.Now().Add(w.ahead)
}
func (w *world) Open(c *control.WantedContainer) (containers.Secrets, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.secrets[c.ID], w.openErr
}

func (w *world) lstat(path string) (fs.FileInfo, error) {
	w.mu.Lock()
	err := w.lookErr
	w.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if w.looked != nil {
		defer w.looked(path)
	}
	return w.d.Lstat(path)
}

// silence begins a world whose loop does not run yet.
func silence(t *testing.T, options ...enginetest.Option) *world {
	t.Helper()
	w := &world{t: t, dir: filepath.Join(t.TempDir(), "state"), secrets: map[string]containers.Secrets{}, want: map[string]control.WantedContainer{},
		device: func(string) (int, bool) { return 104, true }, room: 100 << 30, end: func() {}}
	w.d = enginetest.New(t, append([]enginetest.Option{enginetest.WithClock(w.Now)}, options...)...)
	w.d.Load("app:1", enginetest.Image{})
	w.d.Publish("app:2", enginetest.Image{})
	w.daemon = w.d.StartedAt
	t.Cleanup(func() { w.stop() })
	return w
}

func newWorld(t *testing.T, options ...enginetest.Option) *world {
	t.Helper()
	w := silence(t, options...)
	w.start()
	return w
}

// start starts the loop, with the list of before.
func (w *world) start() {
	w.t.Helper()
	docker := engine.New(w.d.Socket)
	docker.Timeout = w.timeout
	r, err := newRunner(w, Options{Docker: docker, Tick: 2 * time.Millisecond, Memory: w.machine,
		DaemonStart: func() time.Time { w.mu.Lock(); f := w.daemon; w.mu.Unlock(); return f() },
		Lstat:       w.lstat,
		Free:        w.free,
		Device:      func(p string) (int, bool) { w.mu.Lock(); f := w.device; w.mu.Unlock(); return f(p) },
		Write:       writeWithoutSync,
		SrvRoot:     w.srvRoot,
		Fchown:      w.fchown,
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
	if err != nil {
		w.t.Fatal(err)
	}
	w.r = r
	if w.revision > 0 {
		r.Take(w.list())
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { defer close(ended); _ = r.Run(ctx) }()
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

// writeWithoutSync replaces path via a temporary file and rename without fsync(2),
// keeping runner tests independent of host disk flush latency while preserving blocked-path failures.
func writeWithoutSync(path string, parts ...[]byte) (err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + statefile.TempSuffix
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	for _, p := range parts {
		if _, err = f.Write(p); err != nil {
			return err
		}
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// stop ends the loop as a restart of the agent does.
func (w *world) stop() { w.end() }

func (w *world) list() *control.WantedList {
	l := &control.WantedList{Version: 1, Revision: w.revision, Network: control.ContainerNetwork{ID: node, Name: "nodes-containers"}, Removals: slices.Clone(w.removals)}
	for _, id := range slices.Sorted(maps.Keys(w.want)) {
		l.Containers = append(l.Containers, w.want[id])
	}
	return l
}

// tell gives the loop a new list.
func (w *world) tell() {
	w.revision++
	w.r.Take(w.list())
}

func wanted(id string, generation int64) control.WantedContainer {
	ten := 10
	return control.WantedContainer{ID: id, Generation: generation, Wanted: control.WantedRunning, Consumer: "test", MemoryMb: 64, SecretNames: []string{},
		Spec: control.ContainerSpec{Image: "app:1", Restart: control.RestartPolicy{Policy: "no"}, StopTimeoutSeconds: &ten}}
}

func (w *world) ask(c control.WantedContainer) { w.t.Helper(); w.want[c.ID] = c; w.tell() }

// change changes the request of a container.
func (w *world) change(id string, do func(*control.WantedContainer)) {
	c := w.want[id]
	do(&c)
	w.ask(c)
}

// free is Options.Free.
func (w *world) free(string) (int64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.room < 0 {
		return 0, fs.ErrNotExist
	}
	return w.room, nil
}

// machine is Options.Memory.
func (w *world) machine() (int64, error) {
	w.mu.Lock()
	f := w.memory
	w.mu.Unlock()
	if f == nil {
		return 0, errors.New("nobody knows")
	}
	return f(), nil
}

func (w *world) uses(f func() int64) { w.mu.Lock(); w.memory = f; w.mu.Unlock() }

func (w *world) later(d time.Duration) { w.mu.Lock(); w.ahead += d; w.mu.Unlock() }

// until waits until something is so.
func (w *world) until(what string, is func() bool) {
	w.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if is() {
			return
		}
	}
	r, ok := w.r.Report()
	w.t.Fatalf("not so: %s\nreport %t: %s\ncalls: %q\nlog: %s", what, ok, show(r), last(w.d.Calls(), 30), w.log.String())
}

func last(s []string, n int) []string { return s[max(0, len(s)-n):] }

func show(r control.ContainersReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "revision %d, docker %v", r.Revision, r.Docker)
	for _, c := range r.Containers {
		fmt.Fprintf(&b, "\n  %s generation %d %s", c.ID, c.Generation, c.State)
		if c.Problem != nil {
			b.WriteString(": " + *c.Problem)
		}
	}
	for _, v := range r.Volumes {
		fmt.Fprintf(&b, "\n  %+v", v)
	}
	return b.String()
}

// report is the container as it is reported; its zero value when it is not.
func (w *world) report(id string) control.ReportedContainer {
	r, ok := w.r.Report()
	if !ok {
		return control.ReportedContainer{}
	}
	for _, c := range r.Containers {
		if c.ID == id {
			return c
		}
	}
	return control.ReportedContainer{}
}

func problem(c control.ReportedContainer) string {
	if c.Problem == nil {
		return ""
	}
	return *c.Problem
}

func (w *world) reaches(id, state string, generation int64) {
	w.t.Helper()
	w.until(fmt.Sprintf("%s is %s in generation %d", id, state, generation), func() bool {
		c := w.report(id)
		return c.State == state && c.Generation == generation
	})
}

// rests waits until nothing happens any more, after a look at everything.
func (w *world) rests() {
	w.t.Helper()
	w.r.ask(true)
	calls, since := -1, time.Now()
	w.until("nothing more happens", func() bool {
		w.r.mu.Lock()
		busy := w.r.asked > 0 || w.r.looking || w.r.clearing
		for _, it := range w.r.items {
			busy = busy || it.busy
		}
		w.r.mu.Unlock()
		if n := len(w.d.Calls()); busy || n != calls {
			calls, since = n, time.Now()
		}
		return time.Since(since) > 15*time.Millisecond
	})
}

func (w *world) applied() int64 { r, _ := w.r.Report(); return r.Revision }

// carriedOut waits until the last list is.
func (w *world) carriedOut() {
	w.t.Helper()
	w.until("the list is carried out", func() bool { return w.applied() == w.revision })
}

func (w *world) container(id string) enginetest.Container {
	w.t.Helper()
	c, ok := w.d.Container("nodes-" + id)
	if !ok {
		w.t.Fatalf("there is no container for %s", id)
	}
	return c
}

func (w *world) there(id string) bool { _, ok := w.d.Container("nodes-" + id); return ok }

// count is how often a call was made whose text begins so.
func (w *world) count(call string) (n int) {
	for _, c := range w.d.Calls() {
		if strings.HasPrefix(c, call) && !(call == "POST /containers/" && strings.HasSuffix(c, "/create")) {
			n++
		}
	}
	return n
}

func (w *world) starts() (n int) {
	for _, c := range w.d.Calls() {
		if strings.HasPrefix(c, "POST /containers/") && strings.HasSuffix(c, "/start") {
			n++
		}
	}
	return n
}

// quiet fails the test when a value is in the log, the notes or the report.
func (w *world) quiet(values ...string) {
	w.t.Helper()
	r, _ := w.r.Report()
	w.r.notes.mu.Lock()
	notes := fmt.Sprintf("%+v", w.r.notes.of)
	w.r.notes.mu.Unlock()
	for _, v := range values {
		for name, text := range map[string]string{"log": w.log.String(), "notes": notes, "report": show(r)} {
			if strings.Contains(text, v) {
				w.t.Errorf("%q is in the %s: %s", v, name, text)
			}
		}
	}
}

// raw makes a container behind the back of the loop.
func (w *world) raw(name string, labels map[string]string, run bool) string {
	w.t.Helper()
	c := engine.New(w.d.Socket)
	id, _, err := c.Create(w.t.Context(), engine.Spec{Name: name, Image: "app:1", Labels: labels})
	if err == nil && run {
		_, err = c.Start(w.t.Context(), id)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}
