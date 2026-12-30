package cleanup

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

const (
	unknownID = "11111111-0000-4000-8000-000000000001"
	// limit is how long something has to be unused in a world.
	limit = 3 * time.Hour
)

// world is a node with a Docker and a loop whose turns the test makes, by a clock that only the test moves. It is the Host.
type world struct {
	t       *testing.T
	d       *enginetest.Engine
	c       *engine.Client
	l       *Loop
	list    *control.WantedList
	dir     string
	log     bytes.Buffer
	now     time.Time
	listed  time.Time
	silent  bool // the control service says nothing any more
	changes int
	// real writes the notes as the agent does. Without it they do not wait for the disk.
	real bool
	full bool // the disk is
	// space says whether there is some for a file. nil: always.
	space func(path string) bool
}

func (w *world) Log() *slog.Logger { return slog.New(slog.NewTextHandler(&w.log, nil)) }
func (w *world) Now() time.Time    { return w.now }
func (w *world) StateDir() string  { return w.dir }
func (w *world) Changed()          { w.changes++ }
func (w *world) Listed() time.Time { return w.listed }

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, d: enginetest.New(t), dir: t.TempDir(), now: time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC), list: listOf()}
	w.list.Cleanup.UnusedForSeconds = int64(limit / time.Second)
	w.c = engine.New(w.d.Socket)
	w.start()
	return w
}

// start is a new start of the agent, with the list of before.
func (w *world) start() {
	o := Options{Docker: engine.New(w.d.Socket)}
	if !w.real {
		o.Write = func(path string, parts ...[]byte) error {
			if w.full {
				return errors.New("the disk is full")
			}
			if w.space != nil && !w.space(path) {
				return &os.PathError{Op: "write", Path: path, Err: syscall.ENOSPC}
			}
			return os.WriteFile(path, bytes.Join(parts, nil), 0o600)
		}
	}
	w.l = newLoop(w, o)
	w.l.Take(w.list)
}

// run lets the time pass in steps of 10 s, with a turn at each.
func (w *world) run(d time.Duration) {
	w.t.Helper()
	for end := w.now.Add(d); ; w.now = w.now.Add(10 * time.Second) {
		if !w.silent {
			w.listed = w.now
		}
		w.l.turn(w.t.Context())
		if !w.now.Before(end) {
			return
		}
	}
}

// watch is as run, with a turn only at each look: for the long times.
func (w *world) watch(d time.Duration) {
	w.t.Helper()
	for end := w.now.Add(d); w.now.Before(end); {
		w.now = w.now.Add(lookEvery)
		if !w.silent {
			w.listed = w.now
		}
		w.l.turn(w.t.Context())
	}
}

// other is the list of the world with another cleanup or other containers.
func (w *world) other(remove bool, all ...control.WantedContainer) *control.WantedList {
	l := listOf(all...)
	l.Cleanup.Remove, l.Cleanup.UnusedForSeconds = remove, w.list.Cleanup.UnusedForSeconds
	return l
}

func (w *world) report() control.ReportedCleanup {
	var r control.ContainersReport
	w.l.Add(&r)
	return *r.Cleanup
}

func (w *world) load(name string, more ...enginetest.Image) string {
	i := enginetest.Image{}
	if len(more) > 0 {
		i = more[0]
	}
	w.d.Load(name, i)
	return w.d.ImageID(name)
}

func (w *world) container(name, image string, labels map[string]string) string {
	w.t.Helper()
	id, _, err := w.c.Create(w.t.Context(), engine.Spec{Name: name, Image: image, Labels: labels})
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *world) runs(name, image string, labels map[string]string) string {
	w.t.Helper()
	id := w.container(name, image, labels)
	if _, err := w.c.Start(w.t.Context(), id); err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *world) deletes() (all []string) {
	for _, c := range w.d.Calls() {
		if strings.HasPrefix(c, "DELETE ") {
			all = append(all, c)
		}
	}
	return all
}

func (w *world) has(name string, want bool) {
	w.t.Helper()
	if got := w.d.ImageID(name) != ""; got != want {
		w.t.Errorf("%s is there: %t\n%s", name, got, w.log.String())
	}
}

func (w *world) state(name string) string {
	for _, f := range w.report().Found {
		if f.Name == name {
			return f.State
		}
	}
	return ""
}

// The first look only begins to count, so the time is over with the look a day after it.
func TestAnImageGoesAfterItsTime(t *testing.T) {
	w := newWorld(t)
	w.load(own+"web:1.0.1", enginetest.Image{Content: "a", Layers: []int64{1000, 200}})
	w.load(own+"web:1.0.2", enginetest.Image{Content: "a", Layers: []int64{1000, 200, 30}})
	w.load(own+"api:1.0.1", enginetest.Image{Layers: []int64{70}})
	w.load(own + "api:1.0.2")
	if r := w.report(); r.LookedAt != nil || r.Found == nil || r.Removals == nil || r.Others != nil {
		t.Errorf("before the first look: %+v", r)
	}
	w.run(0)
	if r := w.report(); r.LookedAt == nil || !r.LookedAt.Equal(w.now) || len(r.Found) != 4 || r.Others == nil {
		t.Errorf("the first look comes at once: %+v", r)
	}
	w.watch(limit - lookEvery)
	w.run(lookEvery - 10*time.Second)
	if len(w.deletes()) != 0 || w.state(own+"web:1.0.1") != control.CleanupWaiting {
		t.Fatalf("before its time: %q", w.deletes())
	}
	w.run(10 * time.Second)
	if w.state(own+"web:1.0.1") != control.CleanupDue || len(w.deletes()) != 0 {
		t.Errorf("%+v", w.report().Found)
	}
	w.now = w.now.Add(time.Second)
	w.l.turn(t.Context())
	first := len(w.deletes())
	w.now = w.now.Add(between - time.Second)
	w.l.turn(t.Context())
	if first != 1 || len(w.deletes()) != 1 {
		t.Errorf("one at a time, with a pause: %q", w.deletes())
	}
	w.run(time.Minute)
	w.has(own+"web:1.0.1", false)
	w.has(own+"api:1.0.1", false)
	w.has(own+"web:1.0.2", true)
	w.has(own+"api:1.0.2", true)
	r := w.report()
	if len(r.Removals) != 2 || r.Removals[1].Name != own+"api:1.0.1" || *r.Removals[1].FreedBytes != 70 || r.Removals[0].Name != own+"web:1.0.1" || *r.Removals[0].FreedBytes != 0 || r.Removals[0].Problem != nil ||
		len(r.Found) != 2 || w.changes != 1+int(limit/lookEvery)+2 || r.Removals[0].At.Nanosecond() != 0 {
		t.Errorf("%+v, %d changes", r, w.changes)
	}

	// The newest stay seven times as long.
	w.watch(6*limit - time.Hour)
	w.run(time.Minute)
	w.has(own+"web:1.0.2", true)
	w.watch(2 * time.Hour)
	w.run(time.Minute)
	w.has(own+"web:1.0.2", false)
	if r := w.report(); len(r.Removals) != 4 || len(r.Found) != 0 || r.Found == nil {
		t.Errorf("%+v", r)
	}
	w.now = w.now.Add(31 * 24 * time.Hour)
	w.run(0)
	if r := w.report(); len(r.Removals) != 0 || r.Others == nil {
		t.Errorf("after 30 days: %+v", r)
	}
}

// Above all.
func TestOnlyAReport(t *testing.T) {
	w := newWorld(t)
	w.list.Cleanup.Remove = false
	w.load(own + "web:1.0.1")
	w.load(own + "web:1.0.2")
	w.load("secret-project:1")
	w.load(registry + "hub/library/postgres:17")
	w.container("old", own+"web:1.0.2", map[string]string{labelID: unknownID})
	w.container("private-thing", "secret-project:1", nil)
	w.d.SetWritten("old", 5)
	w.run(0)
	w.watch(2 * limit)
	w.run(5 * time.Minute)
	if d := w.deletes(); len(d) != 0 {
		t.Fatalf("%q", d)
	}
	r := w.report()
	if w.state(own+"web:1.0.1") != control.CleanupDue || w.state(own+"web:1.0.2") != control.CleanupInUse || w.state("old") != control.CleanupDue || len(r.Removals) != 0 ||
		*r.Others != (control.OtherImages{Mirrored: control.ImageTotal{Count: 1, SizeBytes: 4_000_000}, Foreign: control.ImageTotal{Count: 1, SizeBytes: 4_000_000}}) {
		t.Errorf("%+v", r)
	}
	raw, _ := json.Marshal(r)
	for _, name := range []string{"secret", "private", "postgres", "hub"} {
		if strings.Contains(string(raw)+w.log.String(), name) {
			t.Errorf("%s is in %s\n%s", name, raw, w.log.String())
		}
	}
	for _, f := range r.Found {
		if f.Kind == control.CleanupContainer && (*f.SizeBytes != 5 || *f.OwnBytes != 5) {
			t.Errorf("%+v", f)
		}
	}
}

// When the switch goes off in the middle of a round, no further removal begins: not even the one that looks right now.
func TestTheSwitchGoesOff(t *testing.T) {
	w := newWorld(t)
	for _, name := range []string{"web:1.0.1", "web:1.0.2", "web:1.0.3", "web:1.0.4"} {
		w.load(own + name)
	}
	w.run(0)
	w.watch(limit)
	w.run(0)
	if len(w.deletes()) != 1 {
		t.Fatalf("%q", w.deletes())
	}
	off := w.other(false)
	w.d.Meanwhile("GET", "/images/json", func() { w.l.Take(off) })
	w.run(time.Hour)
	if len(w.deletes()) != 1 {
		t.Errorf("%q", w.deletes())
	}
	if w.state(own+"web:1.0.2") != control.CleanupDue {
		t.Error("it still looks")
	}
}

func TestWithoutACleanupInTheList(t *testing.T) {
	w := newWorld(t)
	w.load(own + "web:1.0.1")
	w.load(own + "web:1.0.2")
	w.run(0)
	w.watch(limit)
	w.list = &control.WantedList{}
	w.l.Take(w.list)
	calls := len(w.d.Calls())
	w.watch(2 * limit)
	if len(w.d.Calls()) != calls || len(w.deletes()) != 0 {
		t.Errorf("%q", w.d.Calls()[calls:])
	}
	if r := w.report(); r.LookedAt == nil || len(r.Found) != 2 {
		t.Errorf("%+v", r)
	}
}

func TestWhatStays(t *testing.T) {
	w := newWorld(t)
	ids := map[string]string{}
	for _, name := range []string{own + "a:1.0.1", own + "a:1.0.2", own + "b:1.0.1", own + "b:1.0.2", own + "c:1.0.1", own + "c:1.0.2", own + "d:1.0.1", own + "d:1.0.2", own + "e:1.0.1", own + "e:1.0.2"} {
		ids[name] = w.load(name)
	}
	w.load("mine:1")
	w.load(registry + "hub/library/postgres:16")
	w.load(registry + "hub/library/postgres:17")
	never := w.load(own + "never:1.0.1")
	w.d.Untag(own + "never:1.0.1")
	w.d.Tag(own+"d:1.0.1", "my-copy:1")
	w.container("a-persons", own+"a:1.0.1", nil)                                                                 // stopped
	w.list.Containers = []control.WantedContainer{wanted(w.imageByDigest(own+"b:1.0.1"), control.WantedStopped)} // not made yet
	w.run(0)
	w.d.Untag(own + "e:1.0.1")
	w.watch(6 * limit)
	w.run(5 * time.Minute)
	for _, name := range []string{own + "a:1.0.1", own + "b:1.0.1", own + "d:1.0.1", "my-copy:1", "mine:1", registry + "hub/library/postgres:16", never, own + "a:1.0.2", own + "c:1.0.2"} {
		w.has(name, true)
	}
	w.has(own+"c:1.0.1", false)
	w.has(ids[own+"e:1.0.1"], false) // it was ours when it had a name
	if len(w.deletes()) != 2 {
		t.Errorf("%q", w.deletes())
	}
	if r := w.report(); !slices.ContainsFunc(r.Removals, func(r control.CleanupRemoval) bool { return r.Name == ids[own+"e:1.0.1"] && r.Problem == nil }) {
		t.Errorf("one without a name has its ID: %+v", r.Removals)
	}
}

// imageByDigest is a name of an image with the wrong tag and the right digest.
func (w *world) imageByDigest(name string) string {
	i, err := w.c.Image(w.t.Context(), name)
	if err != nil {
		w.t.Fatal(err)
	}
	return name + "0@" + i.Digest(name)
}

func TestSeveralNames(t *testing.T) {
	w := newWorld(t)
	one := w.load(own + "web:1.0.1")
	w.d.Tag(own+"web:1.0.1", own+"web:stable")
	w.d.Tag(own+"web:1.0.1", own+"copy:1.0.1")
	two := w.load(own + "job:1.0.1") // only its digests are left, in two repositories
	w.load(own + "job:1.0.1")
	i, err := w.c.Image(t.Context(), two)
	if err != nil || len(i.RepoTags) != 0 || len(i.RepoDigests) != 1 {
		t.Fatalf("%+v %v", i, err)
	}
	w.d.Tag(two, own+"job2@"+i.RepoDigests[0][strings.Index(i.RepoDigests[0], "@")+1:])
	w.load(own + "web:1.0.2")
	w.load(own + "copy:1.0.2")
	w.run(0)
	w.load(own + "job:latest") // else that one is the newest without a version
	w.load(own + "job2:latest")
	w.watch(limit)
	w.run(time.Minute)
	w.has(one, false)
	w.has(two, false)
	if r := w.report(); len(r.Removals) != 2 || r.Removals[0].Problem != nil || r.Removals[1].Problem != nil {
		t.Errorf("%+v", r.Removals)
	}
}

func TestAMachineThatWasOff(t *testing.T) {
	for name, after := range map[string]func(w *world){
		"off for a week":          func(w *world) { w.start() },
		"a clock that jumped":     func(*world) {},
		"back, and forward again": func(w *world) { w.now = w.now.Add(-30 * 24 * time.Hour); w.start() },
	} {
		w := newWorld(t)
		w.load(own + "web:1.0.1")
		w.load(own + "web:1.0.2")
		w.run(0)
		w.watch(time.Hour)
		w.now = w.now.Add(7 * 24 * time.Hour)
		after(w)
		w.run(time.Minute)
		if d := w.deletes(); len(d) != 0 {
			t.Errorf("%s: %q", name, d)
		}
		if seconds := w.report().Found[0].UnusedForSeconds; seconds < hour || seconds > hour+20*60 {
			t.Errorf("%s: it counts %d s", name, seconds)
		}
		w.watch(limit)
		w.run(time.Minute)
		w.has(own+"web:1.0.1", false) // and it goes on
	}
}

func TestSomethingBeginsToUseIt(t *testing.T) {
	for name, use := range map[string]func(w *world){
		"after the look": func(w *world) { w.container("new", own+"web:1.0.1", nil) },
		"after the second look, so that only Docker sees it": func(w *world) {
			w.d.Meanwhile("DELETE", "/images/", func() { w.container("new", own+"web:1.0.1", nil) })
		},
		"it is wanted while Docker answers": func(w *world) {
			w.d.Meanwhile("GET", "/images/json", func() { w.l.Take(w.other(true, wanted(own+"web:1.0.1", control.WantedRunning))) })
		},
	} {
		w := newWorld(t)
		w.load(own + "web:1.0.1")
		w.load(own + "web:1.0.2")
		w.run(0)
		w.watch(limit)
		if w.state(own+"web:1.0.1") != control.CleanupDue {
			t.Fatalf("%s: %+v", name, w.report())
		}
		use(w)
		w.run(time.Minute)
		w.has(own+"web:1.0.1", true)
		w.run(lookEvery)
		if f := w.report(); w.state(own+"web:1.0.1") != control.CleanupInUse {
			t.Errorf("%s: %+v", name, f)
		}
	}
}

func TestDockerRefuses(t *testing.T) {
	w := newWorld(t)
	w.load(own+"web:1.0.1", enginetest.Image{Layers: []int64{70}})
	w.load(own + "web:1.0.2")
	w.run(0)
	w.watch(limit)
	w.d.Fail("DELETE", "/images/", 409, "conflict:\nno")
	w.run(time.Minute)
	first := w.report().Removals
	if len(first) != 1 || first[0].Problem == nil || *first[0].Problem != "conflict: no" || first[0].FreedBytes != nil || len(w.report().Found) != 2 {
		t.Fatalf("%+v", first)
	}
	w.run(8 * time.Minute)
	if len(w.deletes()) != 1 {
		t.Errorf("it is tried again only with the next look: %q", w.deletes())
	}
	w.d.Fail("DELETE", "/images/", 500, "disk")
	w.run(2 * time.Minute)
	again := w.report().Removals
	if len(again) != 1 || again[0].ID != first[0].ID || *again[0].Problem != "disk" || !again[0].At.After(first[0].At) {
		t.Errorf("%+v", again)
	}
	w.start()
	w.run(lookEvery + time.Minute)
	last := w.report().Removals
	if len(last) != 1 || last[0].ID != first[0].ID || last[0].Problem != nil || *last[0].FreedBytes != 70 {
		t.Errorf("%+v", last)
	}
	// The same image is pulled and goes again: that is another removal.
	if err := w.c.Pull(t.Context(), own+"web:1.0.1", nil, nil); err != nil {
		t.Fatal(err)
	}
	w.run(0)
	w.watch(limit + lookEvery)
	w.run(time.Minute)
	if r := w.report().Removals; len(r) != 2 || r[1].ID != first[0].ID || r[0].ID == r[1].ID {
		t.Errorf("%+v", r)
	}
}

// What cannot be removed does not keep the rest waiting.
func TestTheOrder(t *testing.T) {
	w := newWorld(t)
	bad := thing{FoundThing: control.FoundThing{Kind: control.CleanupImage, ID: "1", Name: "a", State: control.CleanupDue}}
	good, box, waits := bad, bad, bad
	good.ID, good.Name = "2", "b"
	box.Kind, box.ID = control.CleanupContainer, "3"
	waits.ID, waits.State = "4", control.CleanupWaiting
	no := "no"
	w.l.notes.Removals = w.l.notes.with(bad, w.now, nil, &no)
	if got := w.l.order([]thing{bad, good, box, waits}, true, false); !slices.Equal(got, []string{"container 3", "image 2", "image 1"}) {
		t.Errorf("%q", got)
	}
	if got := w.l.order([]thing{bad, good, box, waits}, false, false); len(got) != 2 {
		t.Errorf("%q", got)
	}
}

func TestSomebodyElseRemovesIt(t *testing.T) {
	w := newWorld(t)
	w.load(own + "web:1.0.1")
	w.load(own + "web:1.0.2")
	w.run(0)
	w.watch(limit)
	w.d.Meanwhile("DELETE", "/images/", func() { w.d.RemoveImage(own + "web:1.0.1") })
	w.run(time.Minute)
	if r := w.report(); len(r.Removals) != 0 || len(w.deletes()) != 1 {
		t.Errorf("%+v %q", r, w.deletes())
	}
}

func TestDockerDoesNotSayEverything(t *testing.T) {
	for _, path := range []string{"/info", "/images/json", "/containers/json", "/services"} {
		w := newWorld(t)
		w.d.SetSwarm("manager")
		w.load(own + "web:1.0.1")
		w.load(own + "web:1.0.2")
		w.run(0)
		w.watch(limit - lookEvery)
		before := w.report()
		w.d.Fail("GET", path, 500, "no")
		w.watch(lookEvery)
		w.run(5 * time.Minute)
		after := w.report()
		if len(w.deletes()) != 0 || !after.LookedAt.Equal(*before.LookedAt) || after.Found[1].UnusedForSeconds != before.Found[1].UnusedForSeconds {
			t.Errorf("%s: %q %+v", path, w.deletes(), after)
		}
		w.run(5 * time.Minute)                // the next look is good
		w.d.Fail("GET", path, 500, "not now") // and the one before the removal is not
		w.run(5 * time.Minute)
		if len(w.deletes()) != 0 || strings.Count(w.log.String(), "level=WARN") != 2 {
			t.Errorf("%s: %q\n%s", path, w.deletes(), w.log.String())
		}
	}
	w := newWorld(t)
	w.d.SetSwarmState("locked", "")
	w.run(0)
	if w.report().LookedAt != nil {
		t.Error("nobody knows what the services of a locked swarm need")
	}
}

func TestContainers(t *testing.T) {
	w := newWorld(t)
	w.load("app:1", enginetest.Image{Volumes: []string{"/cache"}})
	ours := func(id string) map[string]string { return map[string]string{labelID: id} }
	old, _, err := w.c.Create(t.Context(), engine.Spec{Name: "nodes-old", Image: "app:1", Labels: ours(unknownID), Mounts: []engine.Mount{{Volume: "data", Target: "/data"}}})
	if err != nil {
		t.Fatal(err)
	}
	w.d.SetWritten(old, 123)
	w.runs("nodes-running", "app:1", ours("22222222-0000-4000-8000-000000000001"))
	w.container("nodes-wanted", "app:1", ours("wanted"))
	w.container("a-persons", "app:1", nil)
	w.container("a-task", "app:1", map[string]string{labelID: unknownID, engine.LabelTaskID: "x"})
	w.list.Containers = []control.WantedContainer{wanted("app:1", control.WantedStopped)}
	volumes, _ := w.c.Volumes(t.Context())

	w.run(0)
	w.watch(limit - lookEvery)
	w.silent = true
	w.watch(limit)
	w.run(5 * time.Minute)
	if len(w.deletes()) != 0 || w.state("nodes-old") != control.CleanupWaiting {
		t.Errorf("the list was not confirmed: %q %+v", w.deletes(), w.report().Found)
	}
	w.silent = false
	w.watch(lookEvery)
	if w.state("nodes-old") != control.CleanupDue {
		t.Fatalf("%+v", w.report().Found)
	}
	w.silent, w.listed = true, w.now.Add(-5*time.Minute)
	w.run(time.Minute)
	if len(w.deletes()) != 0 {
		t.Errorf("not confirmed at the removal: %q", w.deletes())
	}
	w.silent = false
	w.run(lookEvery + time.Minute)
	if d := w.deletes(); !slices.Equal(d, []string{"DELETE /containers/" + old}) {
		t.Fatalf("%q", d)
	}
	if after, _ := w.c.Volumes(t.Context()); len(after) != len(volumes) || len(after) < 2 {
		t.Errorf("%d volumes of %d are left", len(after), len(volumes))
	}
	if r := w.report().Removals; len(r) != 1 || r[0].Kind != control.CleanupContainer || r[0].Name != "nodes-old" || *r[0].FreedBytes != 123 {
		t.Errorf("%+v", r)
	}
}

func TestAContainerThatStartsMeanwhile(t *testing.T) {
	w := newWorld(t)
	w.load("app:1")
	id := w.container("nodes-old", "app:1", map[string]string{labelID: unknownID})
	w.run(0)
	w.watch(limit)
	w.d.Meanwhile("DELETE", "/containers/", func() { _, _ = w.c.Start(t.Context(), id) })
	w.run(time.Minute)
	if _, there := w.d.Container(id); !there {
		t.Error("it was removed by force")
	}
	if r := w.report().Removals; len(r) != 1 || r[0].Problem == nil {
		t.Errorf("%+v", r)
	}
}

func TestTheServicesOfASwarm(t *testing.T) {
	w := newWorld(t)
	for _, name := range []string{"web:1.0.1", "web:1.0.2", "web:1.0.3", "web:1.0.4", "job:1.0.1", "job:1.0.2"} {
		w.load(own + name)
	}
	w.d.SetSwarm("manager")
	net, err := w.c.CreateNetwork(t.Context(), engine.NetworkSpec{Name: "net", Driver: "overlay", Subnet: "10.231.0.0/20"})
	if err != nil {
		t.Fatal(err)
	}
	spec := func(image string) engine.ServiceDocument {
		doc, err := engine.ServiceSpec{Name: "web", Image: image, Networks: []engine.ServiceNetwork{{Target: net}}}.Document() // no task: only the swarm knows it
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	id, _, err := w.c.CreateService(t.Context(), spec(own+"web:1.0.1"), nil)
	if err != nil {
		t.Fatal(err)
	}
	w.updates(id, spec(own+"web:1.0.4"))
	if s, err := w.c.Service(t.Context(), id); err != nil || s.PreviousSpec.Image() != own+"web:1.0.1" {
		t.Fatalf("%v %q", err, s.PreviousSpec.Image())
	}
	w.run(0)
	w.watch(10 * limit)
	w.run(time.Minute)
	for name, want := range map[string]string{"web:1.0.1": control.CleanupPrevious, "web:1.0.2": "", "web:1.0.3": control.CleanupPrevious, "web:1.0.4": control.CleanupInUse, "job:1.0.1": "", "job:1.0.2": ""} {
		if got := w.state(own + name); got != want {
			t.Errorf("%s: %q", name, got)
		}
		w.has(own+name, want != "")
	}
}

// A worker does not know the services, but it has the containers of their tasks.
func TestTheTasksOfAWorker(t *testing.T) {
	w := newWorld(t)
	w.d.SetSwarm("worker")
	for _, name := range []string{"web:1.0.1", "web:1.0.2", "web:1.0.3"} {
		w.load(own + name)
	}
	w.runs("web.1.x", own+"web:1.0.3", map[string]string{engine.LabelServiceName: "web"})
	w.run(0)
	w.watch(9 * limit)
	w.run(time.Minute)
	w.has(own+"web:1.0.1", false)
	w.has(own+"web:1.0.2", true)
	if w.state(own+"web:1.0.2") != control.CleanupPrevious {
		t.Errorf("%+v", w.report())
	}
}

func TestTheNotes(t *testing.T) {
	w := newWorld(t)
	w.real = true
	w.start()
	w.load(own + "web:1.0.1")
	w.load(own + "web:1.0.2")
	w.run(0)
	w.watch(limit - lookEvery)
	before := w.report()
	w.start()
	if now := w.report(); now.LookedAt == nil || !now.LookedAt.Equal(*before.LookedAt) || len(now.Found) != 2 || now.Others == nil {
		t.Errorf("right after a restart: %+v", now)
	}
	w.watch(lookEvery)
	w.run(time.Minute)
	w.has(own+"web:1.0.1", false)
	id := w.report().Removals[0].ID
	w.start()
	if r := w.report().Removals; len(r) != 1 || r[0].ID != id {
		t.Errorf("%+v", r)
	}

	for name, content := range map[string]string{"half": `{"version":1,"ours":{`, "newer": `{"version":2,"ours":{},"unused":{}}`, "a number that is none": `{"version":1,"ours":{},"unused":{},"seen":{"x":0}}`, "less than nothing": `{"version":1,"ours":{},"unused":{"x":-1}}`, "nothing": `null`} {
		if err := os.WriteFile(notesFile(w.dir), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		w.log.Reset()
		w.start()
		w.run(lookEvery)
		if f := w.report().Found; len(f) != 1 || f[0].UnusedForSeconds != 600 || strings.Count(w.log.String(), "level=ERROR") != 1 {
			t.Errorf("%s: %+v\n%s", name, f, w.log.String())
		}
	}
}

// The notes as the first release with a cleanup wrote them: without numbers.
func TestTheNotesOfTheFirstRelease(t *testing.T) {
	type released struct {
		Version  int              `json:"version"`
		LookedAt time.Time        `json:"lookedAt,omitzero"`
		Ours     map[string]bool  `json:"ours"`
		Unused   map[string]int64 `json:"unused"`
		Found    []control.FoundThing
		Others   *control.OtherImages
		Removals []removal
	}
	w := newWorld(t)
	old, other := w.load(own+"web:old"), w.load(own+"web:other")
	raw, err := json.Marshal(map[string]any{"version": 1, "lookedAt": w.now.Add(-lookEvery), "ours": map[string]bool{old: true, other: true},
		"unused": map[string]int64{"image " + old: hour, "image " + other: 2 * hour}, "found": []any{}, "others": nil, "removals": []any{}})
	if err == nil {
		err = os.WriteFile(notesFile(w.dir), raw, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	w.start()
	w.run(0)
	seconds := func(name string) int64 {
		for _, f := range w.report().Found {
			if f.Name == name {
				return f.UnusedForSeconds
			}
		}
		return -1
	}
	// 20 minutes less, as that agent could count so much too many.
	if seconds(own+"web:old") != hour-1200+600 || seconds(own+"web:other") != 2*hour-1200+600 || strings.Contains(w.log.String(), "level=ERROR") {
		t.Errorf("%+v\n%s", w.report().Found, w.log.String())
	}
	if n := w.l.notes.Seen; len(n) != 2 || n[old] != 1 || n[other] != 1 {
		t.Errorf("%v", n)
	}
	w.watch(limit)
	if w.state(own+"web:old") != control.CleanupNewest || w.state(own+"web:other") != control.CleanupNewest {
		t.Errorf("they cannot be ordered: %+v", w.report().Found)
	}

	// The numbers survive a restart: what comes now is newer than both.
	w.start()
	last := w.load(own + "web:last")
	w.watch(lookEvery)
	w.start()
	if n := w.l.notes.Seen; len(n) != 3 || n[old] != 1 || n[other] != 1 || n[last] != 2 {
		t.Errorf("%v", n)
	}
	w.watch(lookEvery)
	if w.state(own+"web:last") != control.CleanupNewest || w.state(own+"web:old") == control.CleanupNewest {
		t.Errorf("%+v", w.report().Found)
	}

	// The first release, put back, reads what this one writes.
	raw, err = os.ReadFile(notesFile(w.dir))
	var back released
	if err == nil {
		err = json.Unmarshal(raw, &back)
	}
	if err != nil || back.Version != 1 || !reflect.DeepEqual(back.Ours, w.l.notes.Ours) || !reflect.DeepEqual(back.Unused, w.l.notes.Unused) || len(back.Unused) == 0 {
		t.Errorf("%v %+v", err, back)
	}
}

// A build date says nothing: the older version was built later here.
func TestTheBuildDateDoesNotCount(t *testing.T) {
	w := newWorld(t)
	w.load(own+"web:2026.1227.53917", enginetest.Image{Created: w.now})
	w.load(own + "web:2026.1227.101205")
	w.run(0)
	w.watch(limit)
	w.run(time.Minute)
	w.has(own+"web:2026.1227.53917", false)
	w.has(own+"web:2026.1227.101205", true)
}

func TestNotesThatCannotBeWritten(t *testing.T) {
	w := newWorld(t)
	w.load(own + "web:1.0.1")
	w.load(own + "web:1.0.2")
	w.run(0)
	w.watch(limit - lookEvery)
	w.full = true
	w.watch(time.Hour)
	w.run(5 * time.Minute)
	if len(w.deletes()) != 0 || strings.Count(w.log.String(), "cannot be written") != 1 {
		t.Errorf("%q\n%s", w.deletes(), w.log.String())
	}
	w.full = false
	w.run(lookEvery + time.Minute)
	w.has(own+"web:1.0.1", false)
}

func TestHowManyRemovalsAreKept(t *testing.T) {
	n, now := emptyNotes(), time.Unix(1_800_000_000, 0)
	for i := range control.MaxCleanupRemovals + 10 {
		n.Removals = n.with(thing{FoundThing: control.FoundThing{Kind: control.CleanupImage, ID: id(i), Name: "x"}}, now.Add(time.Duration(i)*time.Second), nil, nil)
	}
	if len(n.Removals) != control.MaxCleanupRemovals || n.Removals[0].Thing != id(control.MaxCleanupRemovals+9) {
		t.Errorf("%d", len(n.Removals))
	}
	if left := young(n.Removals, now.Add(removalsKept+100*time.Second)); len(left) != 110 {
		t.Errorf("%d", len(left))
	}
}

// Nothing in this package can remove what is not an image or a container.
func TestTheCodeHasNoOtherRemoval(t *testing.T) {
	files, _ := os.ReadDir(".")
	for _, f := range files {
		if strings.HasSuffix(f.Name(), "_test.go") || !strings.HasSuffix(f.Name(), ".go") {
			continue
		}
		raw, _ := os.ReadFile(f.Name())
		for _, word := range []string{"RemoveVolume(", "AnonymousVolumes", "Force", "RemoveNetwork(", "prune", "RemoveService("} {
			if strings.Contains(string(raw), word) {
				t.Errorf("%s has %s", f.Name(), word)
			}
		}
	}
}
