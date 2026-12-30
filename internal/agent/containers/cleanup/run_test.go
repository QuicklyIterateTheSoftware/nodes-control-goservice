package cleanup

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

const (
	runTime   = 10 * time.Minute
	runID     = "22222222-0000-4000-8000-000000000001"
	anotherID = "22222222-0000-4000-8000-000000000002"
)

// asks has the list name a run of 10 minutes.
func (w *world) asks(id string, remove bool) {
	c := *w.list.Cleanup
	c.Run = &control.WantedCleanupRun{ID: id, Remove: remove, UnusedForSeconds: int64(runTime / time.Second)}
	list := *w.list
	list.Cleanup = &c
	w.list = &list
	w.l.Take(w.list)
}

func (w *world) ran(state string) control.ReportedCleanupRun {
	w.t.Helper()
	r := w.report().Run
	if r == nil {
		w.t.Fatalf("no run is reported\n%s", w.log.String())
	}
	if r.State != state {
		w.t.Fatalf("the run is %s (%s), not %s\n%s", r.State, deref(r.Problem), state, w.log.String())
	}
	return *r
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func (r of) names() (out []string) {
	for _, t := range r.Things {
		out = append(out, t.Name)
	}
	return out
}

type of control.ReportedCleanupRun

func TestARunRemovesWhatWasDueAtItsLook(t *testing.T) {
	w := newWorld(t)
	w.load(own+"web:1.0.1", enginetest.Image{Layers: []int64{70}})
	w.load(own+"web:1.0.2", enginetest.Image{Layers: []int64{700}})
	w.load(own + "web:1.0.3")
	old := w.container("nodes-old", own+"web:1.0.3", map[string]string{labelID: unknownID})
	w.d.SetWritten("nodes-old", 5)
	w.watch(20 * time.Minute)
	w.load(own + "api:1.0.1") // it came after the last look
	w.now = w.now.Add(time.Minute)
	w.asks(runID, true)
	w.run(time.Minute)
	r := w.ran(control.RunDone)
	if got := of(r).names(); !slices.Equal(got, []string{"nodes-old", own + "web:1.0.2", own + "web:1.0.1"}) {
		t.Errorf("containers first, then the largest: %q", got)
	}
	if r.Removed != 3 || r.FreedBytes != 775 || r.Failed != 0 || r.Problem != nil || r.LookedAt == nil || *r.Things[1].OwnBytes != 700 || r.Things[1].UnusedForSeconds < 600 {
		t.Errorf("%+v", r)
	}
	if d := w.deletes(); len(d) != 3 || d[0] != "DELETE /containers/"+old {
		t.Errorf("%q", d)
	}
	w.has(own+"web:1.0.3", true) // its time begins now that the container is gone
	w.has(own+"api:1.0.1", true)
	if h := w.report().Removals; len(h) != 3 || h[0].Name != own+"web:1.0.1" {
		t.Errorf("%+v", h)
	}
}

func TestARunLeavesWhatIsInUse(t *testing.T) {
	w := newWorld(t)
	for _, name := range []string{"runs:1.0.1", "stopped:1.0.1", "wanted:1.0.1", "service:1.0.1", "service:1.0.2", "service:1.0.3", "later:1.0.1", "racing:1.0.1"} {
		w.load(own + name)
	}
	w.load(own+"free:1.0.1", enginetest.Image{Layers: []int64{9_000_000}}) // the largest, so it goes first
	w.runs("box-that-runs", own+"runs:1.0.1", nil)
	w.container("other-that-stopped", own+"stopped:1.0.1", nil)
	w.list.Containers = []control.WantedContainer{wanted(own+"wanted:1.0.1", control.WantedStopped)}
	w.d.SetSwarm("manager")
	net, err := w.c.CreateNetwork(t.Context(), engine.NetworkSpec{Name: "net", Driver: "overlay", Subnet: "10.231.0.0/20"})
	if err != nil {
		t.Fatal(err)
	}
	spec := func(image string) engine.ServiceDocument {
		doc, err := engine.ServiceSpec{Name: "s", Image: image, Networks: []engine.ServiceNetwork{{Target: net}}}.Document()
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	if _, _, err := w.c.CreateService(t.Context(), spec(own+"service:1.0.1"), nil); err != nil {
		t.Fatal(err)
	}
	w.updates("s", spec(own+"service:1.0.3")) // 1.0.1 is the one before, and 1.0.2 the newest unused one
	w.watch(2 * time.Hour)                    // the newest of a repository is due after 70 minutes

	w.asks(runID, true)
	w.d.Meanwhile("DELETE", "/images/", func() {
		w.container("new", own+"later:1.0.1", nil)
		// This one comes after everything was read again, so that only Docker sees it.
		w.d.Meanwhile("DELETE", "/images/", func() { w.container("newer", own+"racing:1.0.1", nil) })
	})
	w.run(time.Minute)
	r := w.ran(control.RunDone)
	if got := of(r).names(); !slices.Equal(got, []string{own + "free:1.0.1", own + "later:1.0.1", own + "racing:1.0.1"}) || r.Removed != 1 || r.Failed != 1 {
		t.Errorf("%q: %+v", got, r)
	}
	w.has(own+"free:1.0.1", false)
	for _, name := range []string{"runs:1.0.1", "stopped:1.0.1", "wanted:1.0.1", "service:1.0.1", "service:1.0.2", "service:1.0.3", "later:1.0.1", "racing:1.0.1"} {
		w.has(own+name, true)
	}
}

func TestARunLeavesVolumes(t *testing.T) {
	w := newWorld(t)
	w.load("app:1", enginetest.Image{Volumes: []string{"/cache"}}) // and one without a name
	old, _, err := w.c.Create(t.Context(), engine.Spec{Name: "nodes-old", Image: "app:1", Labels: map[string]string{labelID: unknownID}, Mounts: []engine.Mount{{Volume: "data", Target: "/data"}}})
	if err == nil {
		_, err = w.c.CreateVolume(t.Context(), "nobodys", map[string]string{labelID: unknownID})
	}
	if err != nil {
		t.Fatal(err)
	}
	before := w.d.VolumeNames()
	w.watch(2 * time.Hour)
	w.asks(runID, true)
	w.run(time.Minute)
	if r := w.ran(control.RunDone); r.Removed != 1 || !slices.Equal(w.deletes(), []string{"DELETE /containers/" + old}) {
		t.Errorf("%+v %q", r, w.deletes())
	}
	if after := w.d.VolumeNames(); len(before) != 3 || !slices.Equal(after, before) {
		t.Errorf("%q, and before %q", after, before)
	}
}

func TestARunLeavesForeignImages(t *testing.T) {
	w := newWorld(t)
	w.load("persons:1")
	w.load(registry + "hub/library/postgres:17")
	w.load(own + "copied:1.0.1")
	w.d.Tag(own+"copied:1.0.1", "their-copy:1")
	w.load(own + "ours:1.0.1")
	w.watch(2 * time.Hour)
	w.asks(runID, true)
	w.run(time.Minute)
	if r := w.ran(control.RunDone); r.Removed != 1 || !slices.Equal(of(r).names(), []string{own + "ours:1.0.1"}) {
		t.Errorf("%+v", r)
	}
	for _, name := range []string{"persons:1", registry + "hub/library/postgres:17", own + "copied:1.0.1", "their-copy:1"} {
		w.has(name, true)
	}
}

func TestADryRunRemovesNothing(t *testing.T) {
	w := newWorld(t)
	w.load(own + "web:1.0.1")
	w.load(own + "web:1.0.2")
	w.container("nodes-old", own+"web:1.0.2", map[string]string{labelID: unknownID})
	w.watch(20 * time.Minute)
	w.asks(runID, false)
	w.run(0)
	r := w.ran(control.RunDone) // with the look, as somebody waits
	if len(r.Things) != 2 || r.LookedAt == nil || r.Removed != 0 {
		t.Errorf("%+v", r)
	}
	w.run(time.Hour)
	if d := w.deletes(); len(d) != 0 {
		t.Errorf("%q", d)
	}

	// It works also where the agents only report, and a real one does not.
	c := *w.list.Cleanup
	c.Remove = false
	w.list.Cleanup = &c
	w.asks(anotherID, false)
	w.run(0)
	w.ran(control.RunDone)
	w.asks("22222222-0000-4000-8000-000000000003", true)
	w.run(time.Minute)
	if r := w.ran(control.RunStopped); len(w.deletes()) != 0 || r.Problem == nil {
		t.Errorf("%+v %q", r, w.deletes())
	}
}

func TestARunLeavesNetworks(t *testing.T) {
	w := acting(t)
	w.overlay("unused")
	w.load(own + "web:1.0.1")
	w.watch(2 * time.Hour)
	w.asks(runID, true)
	w.run(time.Minute)
	if r := w.ran(control.RunDone); !slices.Equal(of(r).names(), []string{own + "web:1.0.1"}) || r.Removed != 1 {
		t.Errorf("%+v", r)
	}
	w.are("unused")
}

func TestTheRegularTimeHoldsAfterARun(t *testing.T) {
	w := newWorld(t)
	w.load(own + "web:1.0.1")
	w.load(own + "web:1.0.2")
	w.watch(20 * time.Minute)
	w.asks(runID, true)
	w.run(time.Minute)
	if r := w.ran(control.RunDone); r.Removed != 1 {
		t.Errorf("%+v", r)
	}
	w.load(own + "web:1.0.0")
	w.watch(2 * time.Hour)
	w.has(own+"web:1.0.0", true)
	w.has(own+"web:1.0.2", true)
	if w.state(own+"web:1.0.0") != control.CleanupWaiting || w.state(own+"web:1.0.2") != control.CleanupNewest || len(w.deletes()) != 1 {
		t.Errorf("%+v %q", w.report().Found, w.deletes())
	}
	w.watch(limit)
	w.run(time.Minute)
	w.has(own+"web:1.0.0", false) // and the regular one goes on
}

// While a run goes on, the regular clean-up counts and removes nothing.
func TestTheRegularCleanupWaitsForARun(t *testing.T) {
	w := acting(t)
	for i := range 8 {
		w.load(own + "web:1.0." + string(rune('1'+i)))
	}
	w.run(0)
	w.watch(limit - lookEvery)
	w.overlay("unused")
	w.asks(runID, true)
	w.now = w.now.Add(lookEvery)
	for range 6 { // 12 s
		w.listed = w.now
		w.l.turn(t.Context())
		w.now = w.now.Add(betweenInRun)
	}
	if d := w.deletes(); len(d) != 6 {
		t.Errorf("one each 2 s: %q", d)
	}
	w.ran(control.RunRunning)
	w.l.nextLook = w.now // a regular look in the middle
	w.listed = w.now
	w.l.turn(t.Context())
	if len(w.deletes()) != 6 {
		t.Errorf("%q", w.deletes())
	}
	w.ran(control.RunRunning)
	w.run(time.Minute)
	if r := w.ran(control.RunDone); r.Removed != 8 {
		t.Errorf("%+v", r)
	}
}

func TestARunHappensOnce(t *testing.T) {
	w := newWorld(t)
	for _, name := range []string{"web:1.0.1", "web:1.0.2", "web:1.0.3", "web:1.0.4"} {
		w.load(own + name)
	}
	w.watch(20 * time.Minute)
	w.asks(runID, true)
	w.run(0)
	if r := w.ran(control.RunRunning); r.Removed != 1 || len(r.Things) != 3 {
		t.Fatalf("%+v", r)
	}

	// The agent starts again in the middle: with the saved list, and once the control service has confirmed it.
	w.start()
	if r := w.ran(control.RunStopped); r.Removed != 1 || !strings.Contains(*r.Problem, "started again") {
		t.Errorf("%+v", r)
	}
	w.run(10 * time.Minute)
	if r := w.ran(control.RunStopped); r.Removed != 1 || len(w.deletes()) != 1 {
		t.Errorf("%+v %q", r, w.deletes())
	}

	// Another one is through, and then a control service with an older database names the first one again.
	w.asks(anotherID, true)
	w.run(time.Minute)
	if r := w.ran(control.RunDone); r.Removed != 2 {
		t.Errorf("%+v", r)
	}
	w.load(own + "web:1.0.0")
	w.watch(20 * time.Minute)
	for _, id := range []string{anotherID, runID, anotherID} {
		w.asks(id, true)
		w.run(time.Minute)
		w.start()
		w.run(time.Minute)
	}
	if d := w.deletes(); len(d) != 3 {
		t.Errorf("%q", d)
	}
	w.has(own+"web:1.0.0", true)
}

// The id is on the disk before the first removal: when it cannot be, nothing goes.
func TestARunThatCannotBeNoted(t *testing.T) {
	w := newWorld(t)
	w.load(own + "web:1.0.1")
	w.load(own + "web:1.0.2")
	w.watch(20 * time.Minute)
	w.full = true
	w.asks(runID, true)
	w.run(time.Minute)
	w.full = false
	w.run(time.Minute)
	if r := w.ran(control.RunStopped); len(w.deletes()) != 0 || !strings.Contains(*r.Problem, "cannot be written") {
		t.Errorf("%+v %q", r, w.deletes())
	}
	w.asks(anotherID, true)
	noted := false
	w.d.Meanwhile("DELETE", "/images/", func() {
		raw, _ := os.ReadFile(notesFile(w.dir))
		noted = strings.Contains(string(raw), anotherID)
	})
	w.run(time.Minute)
	if len(w.deletes()) != 1 || !noted {
		t.Errorf("noted before: %t, %q", noted, w.deletes())
	}
}

func TestARunNeedsTheControlService(t *testing.T) {
	begin := func() *world {
		w := newWorld(t)
		for _, name := range []string{"web:1.0.1", "web:1.0.2", "web:1.0.3"} {
			w.load(own + name)
		}
		w.watch(20 * time.Minute)
		return w
	}
	// Only the saved list names it.
	w := begin()
	w.silent, w.listed = true, time.Time{}
	w.asks(runID, true)
	w.run(time.Hour)
	if r := w.report().Run; r != nil || len(w.deletes()) != 0 {
		t.Errorf("%+v %q", r, w.deletes())
	}

	// It falls silent in the middle.
	w = begin()
	w.asks(runID, true)
	w.run(0)
	w.silent = true
	w.now = w.now.Add(confirmedWithin)
	w.run(time.Minute)
	if r := w.ran(control.RunStopped); r.Removed != 1 || len(w.deletes()) != 1 {
		t.Errorf("%+v %q", r, w.deletes())
	}
	w.silent = false
	w.run(time.Minute)
	if w.ran(control.RunStopped); len(w.deletes()) != 1 {
		t.Errorf("it went on: %q", w.deletes())
	}

	// It names it no more, also while Docker answers.
	for _, during := range []bool{false, true} {
		w = begin()
		w.asks(runID, true)
		w.run(0)
		gone := *w.list
		c := *gone.Cleanup
		c.Run, gone.Cleanup = nil, &c
		if during {
			w.d.Meanwhile("GET", "/images/json", func() { w.l.Take(&gone) })
		} else {
			w.l.Take(&gone)
		}
		w.run(time.Hour)
		if w.report().Run != nil || len(w.deletes()) != 1 || w.l.running() {
			t.Errorf("%+v %q", w.report().Run, w.deletes())
		}
	}
}

func TestDockerFailsInARun(t *testing.T) {
	w := newWorld(t)
	for _, name := range []string{"web:1.0.1", "web:1.0.2", "web:1.0.3", "web:1.0.4"} {
		w.load(own + name)
	}
	w.watch(20 * time.Minute)
	w.d.Fail("GET", "/containers/json", 500, "no")
	w.asks(runID, true)
	w.run(time.Minute)
	if r := w.ran(control.RunStopped); len(w.deletes()) != 0 || *r.Problem != "no" || r.LookedAt != nil {
		t.Errorf("%+v %q", r, w.deletes())
	}
	w.asks(anotherID, true)
	w.run(0)
	w.d.Fail("GET", "/images/json", 500, "not now")
	w.run(time.Minute)
	if r := w.ran(control.RunStopped); r.Removed != 1 || len(w.deletes()) != 1 || *r.Problem != "not now" {
		t.Errorf("%+v %q", r, w.deletes())
	}

	// A thing that Docker does not remove is a failure, and the rest goes on.
	w.asks("22222222-0000-4000-8000-000000000003", true)
	w.d.Fail("DELETE", "/images/", 409, "conflict")
	w.run(time.Minute)
	if r := w.ran(control.RunDone); r.Removed != 1 || r.Failed != 1 || len(r.Things) != 2 {
		t.Errorf("%+v", r)
	}
}

// Only a list that names the run gets it in the report: a control service from before knows none.
func TestARunIsReportedToWhoNamesIt(t *testing.T) {
	w := newWorld(t)
	w.run(0)
	w.asks(runID, false)
	w.run(0)
	w.ran(control.RunDone)
	w.asks(anotherID, false)
	if r := w.report().Run; r != nil {
		t.Errorf("%+v", r)
	}
	c := *w.list.Cleanup
	c.Run = nil
	w.l.Take(&control.WantedList{Cleanup: &c})
	if r := w.report().Run; r != nil {
		t.Errorf("%+v", r)
	}
}
