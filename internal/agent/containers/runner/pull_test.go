package runner

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

const pullCall = "POST /images/create"

func of(id string, generation int64, image string) control.WantedContainer {
	c := wanted(id, generation)
	c.Spec.Image = image
	return c
}

// The old one runs until the new image is there.
func TestThePullOfANewGeneration(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	release := w.d.HoldPull("app:2")
	w.ask(of(one, 2, "app:2"))
	w.until("the progress is told", func() bool {
		r := w.report(one)
		return r.State == control.StatePulling && r.Generation == 2 && r.Pull != nil && r.Pull.Layers == 2 && r.Pull.BytesDone == 1_500_000
	})
	if !w.container(one).State.Running {
		t.Error("the old one does not run")
	}
	// Nobody else is held up.
	w.ask(wanted(two, 1))
	w.reaches(two, control.StateRunning, 1)
	w.change(two, func(c *control.WantedContainer) { c.Wanted = control.WantedStopped })
	w.reaches(two, control.StateStopped, 1)
	release()
	w.reaches(one, control.StateRunning, 2)
	if r := w.report(one); r.Pull != nil || len(w.d.Containers()) != 2 {
		t.Errorf("%+v", r)
	}
}

func TestAPullIsNotWantedAnyMore(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*control.WantedContainer)
		state  string
		pulls  int
	}{
		"stop":             {func(c *control.WantedContainer) { c.Wanted = control.WantedStopped }, control.StateStopped, 1},
		"end":              {func(c *control.WantedContainer) { c.Wanted = control.WantedEnded }, "", 1},
		"another image":    {func(c *control.WantedContainer) { c.Generation, c.Spec.Image = 3, "app:3" }, control.StateRunning, 2},
		"an image of here": {func(c *control.WantedContainer) { c.Generation, c.Spec.Image = 3, "app:1" }, control.StateRunning, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.d.Publish("app:3", enginetest.Image{})
			w.ask(wanted(one, 1))
			w.reaches(one, control.StateRunning, 1)
			w.d.HoldPull("app:2") // for ever
			w.ask(of(one, 2, "app:2"))
			w.reaches(one, control.StatePulling, 2)
			w.until("the pull runs", func() bool { return w.count(pullCall) == 1 })
			w.change(one, c.change)
			w.until("it does what is wanted", func() bool { return w.report(one).State == c.state })
			w.carriedOut()
			w.rests()
			if n := w.count(pullCall); n != c.pulls {
				t.Errorf("%d pulls", n)
			}
			if n := w.r.notes.get(one); n.Failed != 0 {
				t.Errorf("%+v", n)
			}
		})
	}
	// With the same image the pull goes on, for what is newest; and a change of the memory does not end it.
	w := newWorld(t)
	release := w.d.HoldPull("app:2")
	w.ask(of(one, 1, "app:2"))
	w.until("the pull runs", func() bool { return w.count(pullCall) == 1 })
	w.change(one, func(c *control.WantedContainer) { c.MemoryMb = 128 })
	w.change(one, func(c *control.WantedContainer) { c.Generation = 2 })
	release()
	w.reaches(one, control.StateRunning, 2)
	if w.count(pullCall) != 1 || w.count("POST /containers/create") != 1 || w.container(one).Config.HostConfig.Memory != 128<<20 {
		t.Error("it began anew")
	}
}

func TestPullsAtOnce(t *testing.T) {
	w := newWorld(t)
	id := func(i int) string { return fmt.Sprintf("33333333-0000-4000-8000-%012d", i) }
	var release []func()
	for i := range 5 {
		image := fmt.Sprintf("big:%d", i)
		w.d.Publish(image, enginetest.Image{})
		release = append(release, w.d.HoldPull(image))
		w.want[id(i)] = of(id(i), 1, image)
		w.want[id(10+i)] = of(id(10+i), 1, "big:0") // the same image
	}
	w.tell()
	for i := range 5 {
		w.reaches(id(i), control.StatePulling, 1)
		w.reaches(id(10+i), control.StatePulling, 1)
	}
	w.until("three run", func() bool { return w.count(pullCall) == pullsAtOnce })
	w.rests2()
	if n := w.count(pullCall); n != pullsAtOnce {
		t.Errorf("%d pulls at once", n)
	}
	// One of those that wait for the same image leaves: the others go on.
	w.change(id(10), func(c *control.WantedContainer) { c.Wanted = control.WantedEnded })
	for _, r := range release {
		r()
	}
	for i := range 5 {
		w.reaches(id(i), control.StateRunning, 1)
		if i > 0 {
			w.reaches(id(10+i), control.StateRunning, 1)
		}
	}
	if n := w.count(pullCall); n != 5 {
		t.Errorf("%d pulls of 5 images", n)
	}
}

// rests2 gives what must not happen the time to happen.
func (w *world) rests2() { time.Sleep(20 * time.Millisecond) }

func TestThePullFails(t *testing.T) {
	for message, tries := range map[string]int{
		"dial tcp: lookup registry.example: no such host": 3, "received unexpected HTTP status: 503 Service Unavailable": 3,
		"manifest unknown": 1, "unauthorized: authentication required": 1, "no space left on device": 1,
	} {
		t.Run(message, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.ask(wanted(one, 1))
			w.reaches(one, control.StateRunning, 1)
			w.d.FailPull("app:2", message)
			w.ask(of(one, 2, "app:2"))
			w.reaches(one, control.StateFailed, 2)
			w.until("nothing runs any more", func() bool { return !w.container(one).State.Running })
			w.later(2 * lookEvery)
			w.rests()
			if n := w.count(pullCall); n != tries || !strings.Contains(problem(w.report(one)), message) {
				t.Errorf("%d tries: %s", n, problem(w.report(one)))
			}
			w.d.FailPull("app:2", "")
			w.ask(of(one, 3, "app:2"))
			w.reaches(one, control.StateRunning, 3)
			if len(w.d.Containers()) != 1 {
				t.Error("the old one is left")
			}
		})
	}
	// The network comes back between the tries.
	w := newWorld(t)
	w.d.FailPull("app:2", "read: connection reset by peer")
	w.ask(of(one, 1, "app:2"))
	w.until("the first try", func() bool { return w.count(pullCall) >= 1 })
	w.d.FailPull("app:2", "")
	w.reaches(one, control.StateRunning, 1)
}

// A login is only for the container that has it.
func TestLogins(t *testing.T) {
	w := newWorld(t)
	w.d.Publish("private:1", enginetest.Image{Login: &enginetest.Login{Username: "somebody", Password: "hush-hush"}})
	w.secrets[one] = containers.Secrets{Login: &containers.Login{Username: "somebody", Password: "wrong-one"}}
	w.secrets[two] = containers.Secrets{Login: &containers.Login{Username: "somebody", Password: "hush-hush"}}
	w.want[one], w.want[two] = of(one, 1, "private:1"), of(two, 1, "private:1")
	w.tell()
	w.reaches(two, control.StateRunning, 1)
	// One failed, or was late enough to find the image.
	w.until("both are done", func() bool {
		s := w.report(one).State
		return s == control.StateFailed || s == control.StateRunning
	})
	w.quiet("hush-hush", "wrong-one")
}
