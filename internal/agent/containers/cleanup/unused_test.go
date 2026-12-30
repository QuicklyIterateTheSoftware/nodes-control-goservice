package cleanup

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// The tests of what a review of nodes-109 found.

// after lets some time pass and makes one turn.
func (w *world) after(d time.Duration) {
	w.t.Helper()
	w.now = w.now.Add(d)
	w.listed = w.now
	w.l.turn(w.t.Context())
}

// withDue gives a world in which own+"a:1.0.1" and "a:1.0.2" are due for a run, and "x:9.0.0" is the newest of its repository.
func withDue(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	for _, name := range []string{"a:1.0.1", "a:1.0.2", "a:1.0.3", "x:9.0.0"} {
		w.load(own + name)
	}
	w.watch(30 * time.Minute)
	return w
}

// A removal is the first to see it, long after the last look: the next look must not count the time before that.
func TestARunLeavesAnImageThatWasJustPulled(t *testing.T) {
	w := withDue(t)
	w.asks(runID, true)
	w.after(time.Second)
	w.load(own + "x:1.0.1")
	w.after(9*time.Minute + 50*time.Second)
	w.after(3 * time.Second)
	w.ran(control.RunDone)
	w.now = w.now.Add(8 * time.Second) // more than 10 minutes after the last look
	w.asks(anotherID, true)
	w.run(30 * time.Second)
	if r := w.ran(control.RunDone); len(r.Things) != 0 {
		t.Errorf("%q", of(r).names())
	}
	w.has(own+"x:1.0.1", true)

	w.watch(runTime) // and it does go once it was seen for that long
	w.asks("22222222-0000-4000-8000-000000000003", true)
	w.run(30 * time.Second)
	w.has(own+"x:1.0.1", false)
}

// As above, with an image whose container goes just before a removal.
func TestARunLeavesTheImageOfAContainerThatHasJustEnded(t *testing.T) {
	w := newWorld(t)
	for _, name := range []string{"a:1.0.1", "a:1.0.2", "a:1.0.3", "x:1.0.1", "x:9.0.0"} {
		w.load(own + name)
	}
	box := w.runs("box", own+"x:1.0.1", nil)
	w.watch(30 * time.Minute)
	w.asks(runID, true)
	w.after(time.Second)
	if err := w.c.Remove(t.Context(), box, engine.Removal{Force: true}); err != nil {
		t.Fatal(err)
	}
	w.after(9*time.Minute + 50*time.Second)
	w.after(3 * time.Second)
	w.ran(control.RunDone)
	w.now = w.now.Add(8 * time.Second) // more than 10 minutes after the last look
	w.asks(anotherID, true)
	w.run(30 * time.Second)
	if r := w.ran(control.RunDone); len(r.Things) != 0 {
		t.Errorf("%q", of(r).names())
	}
	w.has(own+"x:1.0.1", true)
}

// Docker can take long to answer. What came while it did is not older than its answer.
func TestALongLookCountsFromItsEnd(t *testing.T) {
	w := newWorld(t)
	w.load(own + "x:9.0.0")
	w.d.Meanwhile("GET", "/images/json", func() {
		w.now = w.now.Add(5 * time.Minute)
		w.load(own + "x:1.0.1")
	})
	w.run(0)
	w.after(lookEvery - 5*time.Minute)
	for _, f := range w.report().Found {
		if f.UnusedForSeconds > 300 {
			t.Errorf("%+v", f)
		}
	}
}

// An agent from before could count 20 minutes too much, and its file does not say of what.
func TestTheNotesOfTheVersionBeforeCountLess(t *testing.T) {
	w := newWorld(t)
	long, short, fresh := w.load(own+"x:1.0.1"), w.load(own+"x:1.0.2"), w.load(own+"x:1.0.3")
	w.load(own + "x:9.0.0")
	raw, err := json.Marshal(map[string]any{"version": 1, "lookedAt": w.now.Add(-9 * time.Minute), "ours": map[string]bool{long: true, short: true, fresh: true},
		"unused": map[string]int64{"image " + long: 1800, "image " + short: 1200, "image " + fresh: 0}, "found": []any{}, "others": nil, "removals": []any{}})
	if err == nil {
		err = os.WriteFile(notesFile(w.dir), raw, 0o600)
	}
	if err != nil {
		t.Fatal(err)
	}
	w.start()
	w.run(0)
	if n := w.l.notes.Unused; n["image "+long] != 600+540 || n["image "+short] != 0 || n["image "+fresh] != 0 {
		t.Errorf("%v", n)
	}
	w.start() // only once
	if n := w.l.notes.Unused; n["image "+long] != 600+540 {
		t.Errorf("%v", n)
	}
}

// The control service wants a service with this image, and Swarm does not have it yet: neither a run nor the regular clean-up may take it.
func TestTheImageOfAWantedServiceStays(t *testing.T) {
	for _, swarm := range []string{"manager", ""} {
		w := newWorld(t)
		for _, v := range []string{"1.0.1", "1.0.5", "1.0.9"} {
			w.load(own + "web:" + v)
		}
		if swarm != "" {
			w.d.SetSwarm(swarm)
		}
		zero := 0
		services := func(wanted string) {
			l := *w.list
			l.Services = []control.WantedService{{ID: runID, Wanted: wanted, Replicas: &zero, Definition: &control.ServiceDefinition{Image: own + "web:1.0.1"}}, {ID: anotherID, Wanted: control.WantedRunning}}
			w.list = &l
			w.l.Take(w.list)
		}
		services(control.WantedRunning)
		w.watch(30 * time.Minute)
		w.asks(anotherID, true)
		w.run(time.Minute)
		if r := w.ran(control.RunDone); !slices.Equal(of(r).names(), []string{own + "web:1.0.5"}) {
			t.Errorf("%q", of(r).names())
		}
		w.watch(2 * limit)
		w.run(time.Minute)
		w.has(own+"web:1.0.1", true)
		if s := w.state(own + "web:1.0.1"); s != control.CleanupInUse {
			t.Error(s)
		}
		services(control.WantedEnded)
		w.watch(2 * limit)
		w.run(time.Minute)
		w.has(own+"web:1.0.1", false)
	}
}

// Somebody asks because the disk is full. The space that was kept is enough for the notes, and then the images make some.
func TestARunOnAFullDisk(t *testing.T) {
	w := withDue(t)
	kept := func() bool { _, err := os.Stat(reserveFile(w.dir)); return err == nil }
	if i, err := os.Stat(reserveFile(w.dir)); err != nil || i.Size() != reserveBytes {
		t.Fatal(i, err)
	}
	w.space = func(path string) bool { return !kept() } // whatever takes the space, also the file itself
	w.watch(lookEvery)
	if !kept() || len(w.deletes()) != 0 {
		t.Fatalf("a regular look has used it, %q", w.deletes())
	}
	w.asks(runID, true)
	w.d.Meanwhile("DELETE", "/images/", func() {
		if raw, _ := os.ReadFile(notesFile(w.dir)); !strings.Contains(string(raw), runID) || kept() {
			t.Error("the run is not noted")
		}
	})
	w.run(0)
	w.ran(control.RunRunning)
	w.space = nil // the first image is gone
	w.run(time.Minute)
	if r := w.ran(control.RunDone); r.Removed != 2 || !kept() {
		t.Errorf("%+v, and space is kept again: %t", r, kept())
	}

	// Somebody else was faster.
	w.load(own + "a:1.0.1")
	w.watch(20 * time.Minute)
	w.space = func(string) bool { return false }
	w.asks(anotherID, true)
	w.run(time.Minute)
	if r := w.ran(control.RunStopped); len(w.deletes()) != 2 || !strings.Contains(*r.Problem, "completely full") {
		t.Errorf("%+v %q", r, w.deletes())
	}
}

// Without its notes the agent does not know which runs it has done. The first list that the control service confirms names those that it could repeat.
func TestARunIsNotRepeatedWithoutNotes(t *testing.T) {
	for name, spoil := range map[string]func(file string) error{
		"lost":    os.Remove,
		"damaged": func(file string) error { return os.WriteFile(file, []byte("{"), 0o600) },
		"of an agent from before": func(file string) error {
			raw, err := os.ReadFile(file)
			var all map[string]any
			if err == nil {
				err = json.Unmarshal(raw, &all)
			}
			delete(all, "run")
			delete(all, "runs")
			delete(all, "exact")
			if raw, _ = json.Marshal(all); err == nil {
				err = os.WriteFile(file, raw, 0o600)
			}
			return err
		},
	} {
		w := withDue(t)
		w.watch(time.Hour)
		w.asks(runID, true)
		w.run(0)
		if len(w.deletes()) != 1 {
			t.Fatalf("%s: %q", name, w.deletes())
		}
		if err := spoil(notesFile(w.dir)); err != nil {
			t.Fatal(err)
		}
		// It looks by the saved list before it hears the control service, and starts once more.
		w.silent, w.listed = true, time.Time{}
		w.start()
		w.run(time.Minute)
		w.start()
		w.silent = false
		w.run(time.Minute)
		if r := w.ran(control.RunStopped); len(w.deletes()) != 1 || !strings.Contains(*r.Problem, "ask again") {
			t.Errorf("%s: %+v %q", name, r, w.deletes())
		}
		w.start()
		w.run(time.Minute)
		if len(w.deletes()) != 1 {
			t.Errorf("%s: %q", name, w.deletes())
		}
		w.asks(anotherID, true) // a new one is done
		w.run(time.Minute)
		w.ran(control.RunDone)
	}
}

// A new agent has no notes either. A run that comes after its first list is a new one.
func TestANewAgentDoesItsFirstRun(t *testing.T) {
	w := newWorld(t)
	w.run(0)
	w.asks(runID, false)
	w.run(0)
	w.ran(control.RunDone)
}
