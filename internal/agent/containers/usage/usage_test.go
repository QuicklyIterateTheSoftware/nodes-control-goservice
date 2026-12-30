package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
	"qits.wohlben.eu/qits-integrations-golib/cgroupmem"
)

const mib = 1 << 20

// world is a machine with a Docker, the files of its kernel, and a clock that stands until it is moved.
type world struct {
	t   *testing.T
	d   *enginetest.Engine
	cli *engine.Client
	o   Options
	l   *Loop
	dir string
	log bytes.Buffer
	now time.Time
}

func (w *world) Log() *slog.Logger { return slog.New(slog.NewTextHandler(&w.log, nil)) }
func (w *world) Now() time.Time    { return w.now }
func (w *world) StateDir() string  { return w.dir }

func newWorld(t *testing.T) *world {
	w := &world{t: t, dir: filepath.Join(t.TempDir(), "state"), now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)}
	w.d = enginetest.New(t, enginetest.WithClock(w.Now))
	w.d.Load("registry.example.org/qits/app:7", enginetest.Image{})
	w.cli = engine.New(w.d.Socket)
	top := t.TempDir()
	w.o = Options{Docker: w.cli, Cgroup: filepath.Join(top, "cgroup"), Proc: filepath.Join(top, "proc"), Sys: filepath.Join(top, "sys")}
	w.write(filepath.Join(w.o.Cgroup, "cgroup.controllers"), "memory\n")
	w.write(filepath.Join(w.o.Proc, "stat"), "cpu  100 20 30 5000 700 6 4 0 0 0\ncpu0 1 1 1 1 1 1 1 1 1 1\ncpu1 1 1 1 1 1 1 1 1 1 1\n")
	w.write(filepath.Join(w.o.Proc, "meminfo"), "MemTotal:       8000 kB\nMemFree: 1 kB\nMemAvailable:   3000 kB\n")
	w.write(filepath.Join(w.o.Proc, "diskstats"), "8 0 sda 1 0 10 0 1 0 20 0 0 0 0\n8 1 sda1 1 0 10 0 1 0 20 0 0 0 0\n")
	for _, disk := range []string{"block/sda", "dev/block/8:0", "dev/block/8:16"} {
		w.write(filepath.Join(w.o.Sys, disk, "device/model"), "x")
	}
	w.restart()
	return w
}

// restart is one of the agent.
func (w *world) restart() { w.l = newLoop(w, w.o); w.l.disk = true }

func (w *world) write(path, text string) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// run makes a container and starts it.
func (w *world) run(name string, labels map[string]string, env ...string) string {
	w.t.Helper()
	id, _, err := w.cli.Create(w.t.Context(), engine.Spec{Name: name, Image: "registry.example.org/qits/app:7", Labels: labels, Env: env})
	if err == nil {
		_, err = w.cli.Start(w.t.Context(), id)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *world) cgroup(id string) string { return filepath.Join(w.o.Cgroup, "docker", id) }

// uses writes the files of a running container.
func (w *world) uses(id string, anon, cache, peak, kills int64) {
	w.t.Helper()
	for name, text := range map[string]string{
		"memory.current": fmt.Sprintln(anon + cache), "memory.peak": fmt.Sprintln(peak), "memory.max": fmt.Sprintln(512 * mib),
		"memory.stat":   fmt.Sprintf("anon %d\nfile %d\nactive_file %d\ninactive_file %d\nactive_anon 7\n", anon, cache, cache/4, cache/2),
		"memory.events": fmt.Sprintf("low 0\nhigh 0\nmax %d\noom %d\noom_kill %d\noom_group_kill 0\n", 10+kills, kills, kills),
		"cpu.stat":      "usage_usec 2500000\nuser_usec 1\nsystem_usec 1\n",
		"io.stat":       "8:0 rbytes=100 wbytes=200 rios=1 wios=1\n8:16 rbytes=1 wbytes=2 rios=1 wios=1\n",
	} {
		w.write(filepath.Join(w.cgroup(id), name), text)
	}
}

func (w *world) ends(id string) { _ = os.RemoveAll(w.cgroup(id)) }

// report is what the loop sends now, by the names of the containers.
func (w *world) report(arrives bool) map[string]control.ContainerUsage {
	w.t.Helper()
	u, arrived := w.l.Report()
	arrived(arrives)
	out := map[string]control.ContainerUsage{}
	if u != nil {
		for _, c := range u.Containers {
			out[c.Name] = c
		}
	}
	return out
}

func is(t *testing.T, what string, got, want any) {
	t.Helper()
	a, _ := json.Marshal(got)
	b, _ := json.Marshal(want)
	if !bytes.Equal(a, b) {
		t.Errorf("%s: %s, not %s", what, a, b)
	}
}

// Every container is measured, whoever made it, and names what it belongs to as far as Docker knows.
func TestEveryContainerIsMeasuredAndNamed(t *testing.T) {
	w := newWorld(t)
	app := w.run("app.1", map[string]string{labelApplication: "shop", engine.LabelServiceName: "dev-shop"},
		"SECRET=hidden", "OTEL_RESOURCE_ATTRIBUTES=service.version=6,deployment.environment.name=dev,service.instance.id=i1")
	mine := w.run("nodes-1", map[string]string{labelContainer: "c1", labelConsumer: "qits-workspaces"})
	mirror := w.run("mirror", map[string]string{"qits.nodes.mirror": "mirror"})
	foreign := w.run("somebodys", nil)
	for _, id := range []string{app, mine, mirror, foreign} {
		w.uses(id, 100*mib, 40*mib, 180*mib, 0)
	}
	w.l.look(t.Context())
	w.l.read(t.Context())
	u, _ := w.l.Report()
	raw, _ := json.Marshal(u)
	if strings.Contains(string(raw), "hidden") || strings.Contains(string(raw), "SECRET") {
		t.Errorf("the environment left the machine: %s", raw)
	}
	by := map[string]control.ContainerUsage{}
	for _, c := range u.Containers {
		by[c.Name] = c
	}
	is(t, "containers", len(by), 4)
	a := by["app.1"]
	is(t, "the deployment", []any{a.Application, a.Service, a.Version, a.Environment, a.Instance, a.Container}, []any{"shop", "dev-shop", "6", "dev", "i1", nil})
	is(t, "one of the control service", []any{by["nodes-1"].Container, by["nodes-1"].Consumer, by["nodes-1"].Application}, []any{"c1", "qits-workspaces", nil})
	is(t, "the node's own", by["mirror"].Part, "mirror")
	f := by["somebodys"]
	is(t, "a foreign one", []any{f.Application, f.Service, f.Container, f.Consumer, f.Part, f.Version}, []any{nil, nil, nil, nil, nil, nil})
	is(t, "its cpu and disk", []any{f.CPUMs, f.Disk}, []any{2500, control.DiskUse{ReadBytes: 101, WriteBytes: 202}})
	is(t, "the machine", u.Node, control.MachineUsage{At: w.now, Cores: new(2), CPUMs: new(int64(1600)), MemoryBytes: new(int64(8000 << 10)), UsedBytes: new(int64(5000 << 10)),
		ReadBytes: new(int64(5120)), WriteBytes: new(int64(10240))})
	is(t, "one moment", u.Node.At.Equal(f.At), true)
}

// The figures are those of qits-system, which reads the same files with cgroupmem.
func TestTheFiguresAreThoseOfQitsSystem(t *testing.T) {
	w := newWorld(t)
	id := w.run("app", nil)
	w.uses(id, 100*mib, 40*mib, 180*mib, 3)
	w.l.look(t.Context())
	w.l.read(t.Context())
	m, s := w.report(true)["app"].Memory, cgroupmem.Read(w.cgroup(id))
	is(t, "figures", []any{m.CurrentBytes, m.PeakBytes, m.LimitBytes, m.AnonBytes, m.FileBytes, m.LimitHits, m.OutEvents, m.Kills},
		[]any{s.Current, s.Peak, s.Max, s.Anon, s.File, s.Events["max"], s.Events["oom"], s.Events["oom_kill"]})
	is(t, "in use, as the releases count it", m.InUseBytes, 110*mib)
}

// A peak between two reports is not lost, also when a report does not arrive.
func TestTheHighestSinceTheLastReport(t *testing.T) {
	w := newWorld(t)
	id := w.run("app", nil)
	at := func(anon int64) {
		w.uses(id, anon*mib, 0, 1, 0)
		w.now = w.now.Add(5 * time.Second)
		w.l.read(t.Context())
	}
	w.uses(id, 1, 0, 1, 0)
	w.l.look(t.Context())
	at(10)
	w.report(true)
	at(90)
	at(20)
	is(t, "within the minute", len(w.report(true)), 0)
	w.now = w.now.Add(time.Minute)
	c := w.report(false)["app"]
	is(t, "newest and highest", []any{c.Memory.AnonBytes, c.Memory.HighestAnonBytes, c.Memory.HighestInUseBytes}, []any{20 * mib, 90 * mib, 90 * mib})
	at(30)
	w.now = w.now.Add(time.Minute)
	is(t, "after a report that did not arrive", w.report(true)["app"].Memory.HighestAnonBytes, 90*mib)
	at(40)
	w.now = w.now.Add(time.Minute)
	is(t, "after one that did", w.report(true)["app"].Memory.HighestAnonBytes, 40*mib)
}

// While somebody looks each reading is sent, marked as live. The report of each minute is as it would have been without that.
func TestEachReadingWhileSomebodyLooks(t *testing.T) {
	w := newWorld(t)
	id := w.run("app", nil)
	at := func(anon int64) *control.ContainersUsage {
		w.uses(id, anon*mib, 0, 1, 0)
		w.now = w.now.Add(5 * time.Second)
		w.l.read(t.Context())
		select {
		case <-w.l.Due():
		default:
			return nil
		}
		u, arrived := w.l.Report()
		arrived(true)
		return u
	}
	w.uses(id, 1, 0, 1, 0)
	w.l.look(t.Context())
	if u := at(10); u == nil || u.Live {
		t.Fatalf("the first report: %+v", u)
	}
	if u := at(90); u != nil {
		t.Fatalf("nobody looks: %+v", u)
	}
	w.l.Watch(w.now.Add(12 * time.Second))
	select {
	case <-w.l.Due(): // at once
	default:
		t.Error("whoever comes waits")
	}
	for _, anon := range []int64{20, 30} {
		u := at(anon)
		if u == nil || !u.Live || u.Node == nil || len(u.Containers) != 1 {
			t.Fatalf("a reading: %+v", u)
		}
		is(t, "the newest, and the highest of the minute", []any{u.Containers[0].Memory.AnonBytes, u.Containers[0].Memory.HighestAnonBytes}, []any{anon * mib, 90 * mib})
	}
	if u := at(40); u != nil {
		t.Errorf("nobody looks any more: %+v", u)
	}
	for range 7 {
		at(5)
	}
	w.l.Watch(w.now.Add(time.Hour))
	<-w.l.Due()
	u := at(6)
	if u == nil || u.Live {
		t.Fatalf("the minute: %+v", u)
	}
	is(t, "its highest", u.Containers[0].Memory.HighestAnonBytes, 90*mib)

	// What ended goes on to everybody, also while somebody looks.
	w.ends(id)
	if _, err := w.cli.Stop(t.Context(), id, 0); err != nil {
		t.Fatal(err)
	}
	w.l.inspect(t.Context(), id)
	if u, _ := w.l.Report(); u == nil || u.Live || len(u.Containers) != 1 || u.Containers[0].EndedAt == nil {
		t.Errorf("the end: %+v", u)
	}
	if u, _ := w.l.Report(); u == nil || !u.Live {
		t.Errorf("and then: %+v", u)
	}
}

// The end of a container leaves at once, with its last reading, once, and a kill counts once also when it could not be read.
func TestTheClosingRecord(t *testing.T) {
	w := newWorld(t)
	killed, done := w.run("killed", nil), w.run("done", nil)
	w.uses(killed, 500*mib, 0, 512*mib, 0)
	w.uses(done, 5*mib, 0, 6*mib, 0)
	w.l.look(t.Context())
	w.l.read(t.Context())
	w.report(true)
	select {
	case <-w.l.Due():
	default:
	}
	w.now = w.now.Add(3 * time.Second)
	w.d.OutOfMemory("killed")
	w.ends(killed)
	w.d.Exit("done", 4)
	w.ends(done)
	w.l.read(t.Context()) // the files are gone
	select {
	case <-w.l.Due():
	default:
		t.Fatal("nobody is told of the end")
	}
	got := w.report(false)
	is(t, "ended", len(got), 2)
	got = w.report(true)
	k, d := got["killed"], got["done"]
	is(t, "the kill, after a report that did not arrive", []any{k.Memory.Kills, k.Memory.AnonBytes, k.Memory.PeakBytes, k.EndedAt}, []any{1, 500 * mib, 512 * mib, w.now})
	is(t, "the other", []any{d.Memory.Kills, d.ExitCode, d.EndedAt}, []any{0, 4, w.now})
	w.l.inspect(t.Context(), killed) // Docker's own word of the end comes after that of the files
	is(t, "told again", len(w.report(true)), 0)
	for range 2 { // and again after a restart of the agent, which sees the killed one lie there
		w.l.look(t.Context())
		w.l.read(t.Context())
		is(t, "again", len(w.report(true)), 0)
		w.restart()
	}
}

// A container that starts again keeps the count of its kills, over a restart of the agent too.
func TestCountersGoOnOverARestart(t *testing.T) {
	w := newWorld(t)
	id := w.run("app", nil)
	w.uses(id, 10*mib, 0, 300*mib, 2)
	w.l.look(t.Context())
	w.l.read(t.Context())
	w.d.OutOfMemory("app")
	w.ends(id)
	w.l.inspect(t.Context(), id)
	is(t, "the first run", w.report(true)["app"].Memory.Kills, 2)

	w.restart()
	w.now = w.now.Add(2 * time.Minute)
	if _, err := w.cli.Start(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	w.uses(id, 20*mib, 0, 30*mib, 1)
	w.l.look(t.Context())
	w.l.read(t.Context())
	c := w.report(true)["app"]
	is(t, "the second run", []any{c.Memory.Kills, c.Memory.PeakBytes, c.EndedAt}, []any{3, 30 * mib, nil})
}

// A kill while the agent did not run is told of once.
func TestAKillWhileTheAgentWasAway(t *testing.T) {
	w := newWorld(t)
	w.run("app", nil)
	w.d.OutOfMemory("app")
	w.now = w.now.Add(time.Hour)
	w.l.look(t.Context())
	c := w.report(true)["app"]
	is(t, "the kill", []any{c.Memory.Kills, c.Memory.AnonBytes}, []any{1, nil})
	w.restart()
	w.l.look(t.Context())
	is(t, "again", len(w.report(true)), 0)
}

// What the kernel does not count is not known, and not 0.
func TestDiskUseOnZFSIsNotKnown(t *testing.T) {
	w := newWorld(t)
	w.uses(w.run("app", nil), mib, 0, mib, 0)
	w.l.disk = false
	w.l.look(t.Context())
	w.l.read(t.Context())
	u, _ := w.l.Report()
	raw, _ := json.Marshal(u)
	for _, want := range []string{`"disk":null`, `"readBytes":null,"writeBytes":null`, `"cpuMs":2500`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("no %s in %s", want, raw)
		}
	}
}

// Docker is asked for its list once a minute, and never by a reading.
func TestReadingAsksDockerNothing(t *testing.T) {
	w := newWorld(t)
	w.uses(w.run("app", nil), mib, 0, mib, 0)
	w.l.look(t.Context())
	before := len(w.d.Calls())
	for range 12 {
		w.now = w.now.Add(5 * time.Second)
		w.l.read(t.Context())
		w.report(true)
	}
	is(t, "calls of Docker in a minute of readings", len(w.d.Calls())-before, 0)
	w.d.Exit("app", 0)
	w.l.look(t.Context())
	before = len(w.d.Calls())
	w.l.look(t.Context())
	is(t, "calls for a stopped container that is known", len(w.d.Calls())-before, 1)
}

// The loop itself: an event brings a container that starts between two looks.
func TestTheLoopHearsOfAStart(t *testing.T) {
	w := newWorld(t)
	w.o.Read = 5 * time.Millisecond
	w.restart()
	ctx, stop := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() { defer close(ended); _ = w.l.Run(ctx) }()
	defer func() { stop(); <-ended }()
	for until := time.Now().Add(20 * time.Second); ; {
		if strings.Contains(strings.Join(w.d.Calls(), "\n"), "/events") {
			break
		}
		if time.Now().After(until) {
			t.Fatal("no events are asked for")
		}
		time.Sleep(5 * time.Millisecond)
	}
	w.d.WaitListening(1)
	id, _, err := w.cli.Create(t.Context(), engine.Spec{Name: "late", Image: "registry.example.org/qits/app:7"})
	if err != nil {
		t.Fatal(err)
	}
	// As with the real Docker, its cgroup is there before anybody hears of the start. The clock of this test stands, so no later look would find it.
	w.uses(id, mib, 0, mib, 0)
	if _, err := w.cli.Start(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	for until := time.Now().Add(20 * time.Second); ; {
		w.l.mu.Lock()
		k := w.l.known[id]
		read := k != nil && !k.last.at.IsZero() && k.last.disk != nil // where the test runs is no ZFS
		w.l.mu.Unlock()
		if read {
			return
		}
		if time.Now().After(until) {
			t.Fatal("the container is not measured")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// BenchmarkRead is what a reading of 100 containers costs.
func BenchmarkRead(b *testing.B) {
	dir := os.Getenv("USAGE_BENCH_CGROUP") // a real cgroup, such as /sys/fs/cgroup in a container
	if dir == "" {
		b.Skip("USAGE_BENCH_CGROUP is not set")
	}
	l := &Loop{disk: true, known: map[string]*container{}, due: make(chan struct{}, 1), host: &world{now: time.Now()}, reported: time.Now()}
	for i := range 100 {
		l.known[fmt.Sprint(i)] = &container{dir: dir}
	}
	for b.Loop() {
		l.read(context.Background())
	}
}

// The kernel counts what goes through LVM, dm-crypt or md twice: for that device and for the disk below it.
func TestDiskUseIsThatOfWholeDisks(t *testing.T) {
	w := newWorld(t)
	for name, c := range map[string]struct {
		stat string
		want *control.DiskUse
	}{
		"dm on a disk":         {"253:0 rbytes=100 wbytes=200 rios=1 wios=1\n8:0 rbytes=100 wbytes=200 rios=1 wios=1 dbytes=7\n", &control.DiskUse{ReadBytes: 100, WriteBytes: 200}},
		"two disks":            {"8:0 rbytes=1 wbytes=2\n8:16 rbytes=3 wbytes=4\n", &control.DiskUse{ReadBytes: 4, WriteBytes: 6}},
		"nothing yet":          {"", &control.DiskUse{}},
		"a disk without any":   {"8:0 \n", &control.DiskUse{}},
		"only md, with parity": {"9:0 rbytes=5 wbytes=6\n", nil},
	} {
		if got := diskUse(c.stat, w.o.Sys); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, not %+v", name, got, c.want)
		}
	}
}

func TestPSIAndManagedSeries(t *testing.T) {
	w := newWorld(t)
	w.write(filepath.Join(w.o.Proc, "pressure", "cpu"), "some avg10=0.10 avg60=0.05 avg300=0.01 total=12000\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n")
	w.write(filepath.Join(w.o.Proc, "pressure", "io"), "some avg10=0.00 avg60=0.00 avg300=0.00 total=34000\n")
	w.write(filepath.Join(w.o.Proc, "pressure", "memory"), "some avg10=0.00 avg60=0.00 avg300=0.00 total=56000\n")

	managedUUID := "0c000000-0000-4000-8000-000000000099"
	managed := w.run("managed", map[string]string{labelContainer: managedUUID, labelConsumer: "qits-release"})
	unmanaged := w.run("unmanaged", nil)

	w.uses(managed, 10*mib, 4*mib, 20*mib, 0)
	w.uses(unmanaged, 5*mib, 2*mib, 10*mib, 0)
	w.write(filepath.Join(w.cgroup(managed), "cpu.pressure"), "some avg10=0.00 avg60=0.00 avg300=0.00 total=7000\n")
	w.write(filepath.Join(w.cgroup(managed), "io.pressure"), "some avg10=0.00 avg60=0.00 avg300=0.00 total=8000\n")
	w.write(filepath.Join(w.cgroup(managed), "memory.pressure"), "some avg10=0.00 avg60=0.00 avg300=0.00 total=9000\n")

	w.l.look(t.Context())
	w.l.read(t.Context())
	t0 := w.now
	// First report is a full minute report (reported is zero); ack it.
	u, arrived := w.l.Report()
	if u == nil || len(u.Series) != 1 {
		t.Fatalf("expected 1 managed series on initial report, got %+v", u)
	}
	s := u.Series[0]
	if s.Container != managedUUID || !s.DiskMeasured || s.EndedAt != nil || len(s.Points) != 1 {
		t.Fatalf("unexpected series: %+v", s)
	}
	p := s.Points[0]
	if !p.At.Equal(t0) || p.WaitCPUMs == nil || *p.WaitCPUMs != 7 || p.WaitDiskMs == nil || *p.WaitDiskMs != 8 || p.WaitMemoryMs == nil || *p.WaitMemoryMs != 9 {
		t.Errorf("container PSI mismatch: %+v", p)
	}
	if p.NodeWaitCPUMs == nil || *p.NodeWaitCPUMs != 12 || p.NodeWaitDiskMs == nil || *p.NodeWaitDiskMs != 34 || p.NodeWaitMemoryMs == nil || *p.NodeWaitMemoryMs != 56 {
		t.Errorf("node PSI mismatch: %+v", p)
	}
	if p.ReadBytes == nil || *p.ReadBytes != 101 || p.WriteBytes == nil || *p.WriteBytes != 202 {
		t.Errorf("container disk mismatch: %+v", p)
	}
	if p.NodeReadBytes == nil || *p.NodeReadBytes != 5120 || p.NodeWriteBytes == nil || *p.NodeWriteBytes != 10240 {
		t.Errorf("node disk mismatch: %+v", p)
	}
	// Fail delivery once and verify series points are restored on retry.
	arrived(false)
	w.now = w.now.Add(5 * time.Second)
	w.l.read(t.Context())
	w.now = w.now.Add(15 * time.Second)
	w.l.read(t.Context())
	u, arrived = w.l.Report()
	if u == nil || u.Node != nil || len(u.Containers) != 0 || len(u.Series) != 1 || len(u.Series[0].Points) != 3 {
		t.Fatalf("expected 3 buffered points in series-only flush, got %+v", u)
	}
	arrived(true)

	// Container exits: closing series is flushed immediately with EndedAt and node reading at exit.
	w.now = w.now.Add(5 * time.Second)
	exitAt := w.now
	w.ends(managed)
	_, _ = w.cli.Stop(t.Context(), managed, 0)
	w.l.read(t.Context())
	u, arrived = w.l.Report()
	if u == nil || len(u.Series) != 1 {
		t.Fatalf("expected closing series on exit, got %+v", u)
	}
	if u.Series[0].EndedAt == nil || !u.Series[0].EndedAt.Equal(exitAt) {
		t.Errorf("endedAt = %v, want %v", u.Series[0].EndedAt, exitAt)
	}
	if len(u.Series[0].Points) == 0 || u.Series[0].Points[len(u.Series[0].Points)-1].NodeWaitCPUMs == nil {
		t.Errorf("closing series missing node reading at exit: %+v", u.Series[0].Points)
	}
	arrived(true)
}

func TestZFSSeriesOmitsDisk(t *testing.T) {
	w := newWorld(t)
	w.l.disk = false
	managedUUID := "0c000000-0000-4000-8000-000000000098"
	id := w.run("zfs-managed", map[string]string{labelContainer: managedUUID})
	w.uses(id, 10*mib, 4*mib, 20*mib, 0)
	w.l.look(t.Context())
	w.l.read(t.Context())
	u, arrived := w.l.Report()
	arrived(true)
	if u == nil || len(u.Series) != 1 || u.Series[0].DiskMeasured {
		t.Fatalf("expected DiskMeasured=false on ZFS, got %+v", u)
	}
	p := u.Series[0].Points[0]
	if p.ReadBytes != nil || p.WriteBytes != nil || p.NodeReadBytes != nil || p.NodeWriteBytes != nil {
		t.Errorf("expected nil disk fields on ZFS, got %+v", p)
	}
}
