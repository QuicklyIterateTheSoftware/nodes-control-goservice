package services

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

// These tests are of nodes-92: what is shown of a service when something else is true.

// somebody updates a service behind the back of the agent, as `docker service update` does: its labels stay.
func (w *world) somebody(name string, do func(doc engine.ServiceDocument) (engine.ServiceDocument, error)) {
	w.t.Helper()
	c := engine.New(w.d.Socket)
	for try := 0; ; try++ {
		live, err := c.Service(w.t.Context(), name)
		if err != nil {
			w.t.Fatal(err)
		}
		doc, err := do(live.Spec)
		if err != nil {
			w.t.Fatal(err)
		}
		if _, err = c.UpdateService(w.t.Context(), live.ID, live.Version, doc, nil); err == nil {
			return
		} else if !engine.IsOutOfSequence(err) || try > 20 {
			w.t.Fatal(err)
		}
	}
}

func (w *world) somebodysImage(name, image string) {
	w.t.Helper()
	w.somebody(name, func(doc engine.ServiceDocument) (engine.ServiceDocument, error) {
		return engine.ServiceDocument(strings.Replace(string(doc), `"Image":"`+doc.Image()+`"`, `"Image":"`+image+`"`, 1)), nil
	})
}

func (w *world) takenOver() {
	w.t.Helper()
	w.ask(wanting{ID: one, Generation: 1, Operation: control.OperationTakeover, Wanted: control.WantedRunning, Consumer: "test", Application: "env:one"})
	w.gets(one, control.OutcomeHealthy, 1)
	w.change(one, func(s *wanting, _ *definition) {
		n := 1
		s.Settled, s.Begun, s.Name, s.Replicas = true, true, "dev-one", &n
	})
	w.rests()
}

func (w *world) saysImage(image string) {
	w.t.Helper()
	w.until("it says that Docker has "+image, func() bool {
		return strings.Contains(text(w.report(one).Problem), "Docker has the image "+image)
	})
}

func TestAnImageOfSomebodyElseIsSeen(t *testing.T) {
	t.Run("after a definition", func(t *testing.T) {
		w := newWorld(t)
		w.runs(of(one, 1, "app:1"))
		w.rests()
		if p := w.report(one).Problem; p != nil {
			t.Fatalf("nobody has changed it: %s", *p)
		}
		w.unchangedBut(1, func() { w.somebodysImage("dev-one", "app:2"); w.saysImage("app:2") })
		if p := text(w.report(one).Problem); !strings.Contains(p, "app:1") {
			t.Errorf("it does not say what it should be: %s", p)
		}
		w.unchangedBut(0, func() {
			w.stop()
			w.start()
			w.saysImage("app:2")
			w.stop()
			w.loseNotes()
			w.start()
			w.saysImage("app:2")
		})
		// A restart is of what runs, and does not make it the image of the definition.
		w.next(one, control.OperationRestart, nil)
		w.gets(one, control.OutcomeHealthy, 2)
		w.settled(one)
		w.saysImage("app:2")
		w.next(one, control.OperationDeploy, nil)
		w.gets(one, control.OutcomeHealthy, 3)
		w.settled(one)
		w.rests()
		if r := w.report(one); r.Problem != nil || r.Image != "app:1" {
			t.Errorf("the definition is there again: %s", w.show())
		}
	})
	t.Run("after a takeover", func(t *testing.T) {
		w := newWorld(t)
		w.foreign("dev-one", map[string]string{labelApplication: "env:one"}, nil)
		w.takenOver()
		if p := w.report(one).Problem; p != nil {
			t.Fatalf("nobody has changed it: %s", *p)
		}
		w.somebodysImage("dev-one", "app:2")
		w.saysImage("app:2")
	})
	t.Run("another name of the same image is none", func(t *testing.T) {
		w := newWorld(t)
		w.runs(of(one, 1, "app:1"))
		w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:1b" })
		if r := w.gets(one, control.OutcomeHealthy, 2); !r.Kept {
			t.Fatalf("%+v", r)
		}
		w.settled(one)
		w.rests()
		if p := w.report(one).Problem; p != nil {
			t.Errorf("%s", *p)
		}
		w.stop()
		w.loseNotes()
		w.start()
		w.until("it is reported", func() bool { return w.report(one).ID != "" })
		w.rests()
		if p := w.report(one).Problem; p != nil {
			t.Errorf("without the notes: %s", *p)
		}
	})
	t.Run("after a rollback", func(t *testing.T) {
		w := newWorld(t)
		w.runs(of(one, 1, "app:1"))
		w.later(time.Minute) // the old task has run for long
		w.d.Break("app:2")
		w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
		w.gets(one, control.OutcomeRolledBack, 2)
		w.settled(one)
		w.rests()
		if p := w.report(one).Problem; p != nil {
			t.Fatalf("Swarm has put app:1 back, which the result says: %s", *p)
		}
		w.somebodysImage("dev-one", "app:1b")
		w.saysImage("app:1b")
	})
	t.Run("while the version is new", func(t *testing.T) {
		w := newWorld(t)
		w.runs(of(one, 1, "app:1"))
		release := w.d.HoldTasks("dev-one")
		w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
		w.until("it is updated", func() bool {
			return w.service("dev-one").Update == engine.UpdateUpdating && w.report(one).State == control.StateUpdating
		})
		w.somebodysImage("dev-one", "app:1b")
		release()
		if r := w.gets(one, control.OutcomeFailed, 2); text(r.Reason) != control.ReasonRefused || !strings.Contains(text(r.Problem), "Docker has the image app:1b") {
			t.Errorf("%+v", r)
		}
	})
}

// unchangedBut fails when the agent itself changes something. others are the changes that somebody else makes meanwhile.
func (w *world) unchangedBut(others int, do func()) {
	w.t.Helper()
	before := len(w.writes())
	do()
	w.rests()
	if now := w.writes(); len(now) != before+others {
		w.t.Errorf("the agent has changed something: %q", now[before:])
	}
}

func hostPort(d *definition) {
	d.Ports = []control.ServicePort{{Target: 8443, Published: 443, Protocol: "tcp", Mode: "host"}}
}

func TestAHostPortWithStartFirst(t *testing.T) {
	const warning = "the port 443 of the machine"
	w := newWorld(t)
	w.rests()
	for name, c := range map[string]struct {
		do   func(s *wanting, d *definition)
		more []enginetest.SwarmNode
		want bool
	}{
		"on the only node":          {func(_ *wanting, d *definition) { hostPort(d) }, nil, true},
		"with stop-first":           {func(_ *wanting, d *definition) { hostPort(d); d.Update.Order = "stop-first" }, nil, false},
		"on all nodes of the swarm": {func(_ *wanting, d *definition) { hostPort(d); d.Ports[0].Mode = "ingress" }, nil, false},
		"on one that Swarm chooses": {func(_ *wanting, d *definition) { hostPort(d); d.Ports[0].Published = 0 }, nil, false},
		"with nothing to replace":   {func(s *wanting, d *definition) { hostPort(d); n := 0; s.Replicas = &n }, nil, false},
		"with another node":         {func(_ *wanting, d *definition) { hostPort(d) }, []enginetest.SwarmNode{{ID: second}}, false},
		"as many replicas as nodes": {func(s *wanting, d *definition) { hostPort(d); n := 2; s.Replicas = &n }, []enginetest.SwarmNode{{ID: second}}, true},
		"the other node is drained": {func(_ *wanting, d *definition) { hostPort(d) }, []enginetest.SwarmNode{{ID: second, Availability: "drain"}}, true},
		"its data is on one of the two": {func(_ *wanting, d *definition) {
			hostPort(d)
			d.Volumes = []control.ServiceVolume{{Name: "data", Path: "/data"}}
		}, []enginetest.SwarmNode{{ID: second}}, true},
	} {
		w.d.SetNode(enginetest.SwarmNode{ID: second, Availability: "drain"})
		for _, n := range c.more {
			w.d.SetNode(n)
		}
		w.l.ask(2, true)
		w.rests()
		s := of(one, 1, "app:1")
		c.do(&s, s.Definition)
		if got := strings.Join(w.compares(s).Problems, "\n"); strings.Contains(got, warning) != c.want {
			t.Errorf("%s: %q", name, got)
		}
	}
	// It is said of a service that is there too.
	w.d.SetNode(enginetest.SwarmNode{ID: second, Availability: "drain"})
	s := of(one, 1, "app:1")
	hostPort(s.Definition)
	w.runs(s)
	if got := w.compares(w.want[one]); !strings.Contains(strings.Join(got.Problems, "\n"), warning) || got.ReplacesTasks {
		t.Errorf("%+v", got)
	}
}

func TestAHandbackThatWaitsSaysWhy(t *testing.T) {
	w := newWorld(t)
	s := of(one, 1, "app:1")
	hostPort(s.Definition)
	w.runs(s)
	// The new task waits for the port that the old one has.
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
	w.until("it is updated", func() bool { return w.report(one).State == control.StateUpdating })
	w.change(one, func(s *wanting, _ *definition) { s.Wanted = control.WantedReleased })
	says := func(when string) {
		t.Helper()
		w.until(when+", it says why", func() bool {
			p := text(w.report(one).Problem)
			return strings.Contains(p, "handed back") && strings.Contains(p, "host-mode port already in use")
		})
	}
	says("while the version has time")
	w.later(400e9)
	w.until("the version is decided", func() bool { r := w.report(one).Result; return r != nil && r.Outcome == control.OutcomeFailed })
	says("after that")
	if w.service("dev-one").Labels[labelID] == "" {
		t.Fatal("it was handed back in the middle of an update")
	}
	// As the message says.
	w.somebodysImage("dev-one", "app:1")
	w.carriedOut()
	if w.service("dev-one").Labels[labelID] != "" {
		t.Error("it still has the label")
	}
}

func TestATakeoverThatWaitsShowsTheService(t *testing.T) {
	w := newWorld(t)
	w.foreign("dev-one", map[string]string{labelApplication: "env:one"}, nil)
	release := w.d.HoldTasks("dev-one")
	w.somebody("dev-one", func(doc engine.ServiceDocument) (engine.ServiceDocument, error) { return doc.WithForceUpdate(1) })
	w.until("it is updated", func() bool { return w.service("dev-one").Update == engine.UpdateUpdating })
	states := map[string]bool{}
	w.ask(wanting{ID: one, Generation: 1, Operation: control.OperationTakeover, Wanted: control.WantedRunning, Consumer: "test", Application: "env:one"})
	w.until("it waits", func() bool {
		r := w.report(one)
		states[r.State] = true
		return strings.Contains(text(r.Problem), "being updated")
	})
	for range 50 {
		states[w.report(one).State] = true
		time.Sleep(time.Millisecond)
		if len(states) > 2 {
			break
		}
	}
	r := w.report(one)
	if states[control.StateGone] || r.State != control.StateUpdating || r.Name != "dev-one" || r.Image != "app:1" || r.Replicas != 1 || r.InspectHash != nil {
		t.Errorf("states %v, %s", states, w.show())
	}
	release()
	w.gets(one, control.OutcomeHealthy, 1)
	// One that is not there is still gone.
	w.ask(wanting{ID: two, Generation: 1, Operation: control.OperationTakeover, Wanted: control.WantedRunning, Consumer: "test", Application: "env:two"})
	w.gets(two, control.OutcomeFailed, 1)
	if r := w.report(two); r.State != control.StateGone {
		t.Errorf("%+v", r)
	}
}
