package runner

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

// fails are the checks that fail, as the report has them.
func (w *world) fails() string {
	r, _ := w.r.Report()
	var out []string
	for _, p := range r.Health {
		out = append(out, p.Check)
	}
	return strings.Join(out, " ")
}

func (w *world) isWell(want string) {
	w.t.Helper()
	w.until("the checks that fail are "+want, func() bool { return w.fails() == want })
}

func (w *world) hasRoom(gib int64) {
	w.t.Helper()
	w.mu.Lock()
	w.room = gib << 30
	w.mu.Unlock()
	was := func() time.Time { w.r.mu.Lock(); defer w.r.mu.Unlock(); return w.r.disked }
	before := was()
	w.later(lookEvery + time.Second)
	w.until("the disk is measured", func() bool {
		w.r.mu.Lock()
		defer w.r.mu.Unlock()
		return w.r.disked.After(before) && !w.r.disking
	})
}

// Too little room for Docker's files takes the machine out, and only clearly more brings it back. What runs goes on.
func TestTheDiskIsFull(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	w.isWell("")
	for i, step := range []struct {
		gib  int64
		want string
	}{{6, ""}, {4, "disk"}, {6, "disk"}, {9, ""}, {6, ""}, {1, "disk"}, {-1, ""}} { // nobody can measure it: that is no fault
		w.hasRoom(step.gib)
		if got := w.fails(); got != step.want {
			t.Errorf("step %d, %d GiB: %q, want %q", i, step.gib, got, step.want)
		}
	}
	if c := w.report(one); c.State != control.StateRunning || c.Generation != 1 {
		t.Errorf("the container is %s in generation %d", c.State, c.Generation)
	}
}

// cannotStart asks for a container that Docker refuses to start with this.
func (w *world) cannotStart(n int, image, message string) {
	w.t.Helper()
	id := fmt.Sprintf("11111111-0000-4000-8000-%012d", n)
	w.d.Fail("POST", "/containers/create", 500, message)
	c := wanted(id, 1)
	c.Spec.Image = image
	w.ask(c)
	w.reaches(id, control.StateFailed, 1)
}

const full = "failed to create prepare snapshot dir: no space left on device"

func TestDockerStartsNothing(t *testing.T) {
	begin := func(t *testing.T) *world {
		w := newWorld(t)
		w.d.Load("app:3", enginetest.Image{})
		w.rests()
		return w
	}
	t.Run("until one starts", func(t *testing.T) {
		w := begin(t)
		w.cannotStart(11, "app:1", full)
		w.cannotStart(12, "app:3", full)
		w.isWell("")
		w.cannotStart(13, "app:1", full)
		w.isWell("start")
		if r, _ := w.r.Report(); !strings.Contains(r.Health[0].Problem, "no space left") {
			t.Errorf("the reason is %q", r.Health[0].Problem)
		}
		w.ask(wanted(two, 1)) // it was on its way already
		w.reaches(two, control.StateRunning, 1)
		w.isWell("")
	})
	t.Run("and the next one shows how it is", func(t *testing.T) {
		w := begin(t)
		w.cannotStart(11, "app:1", full)
		w.cannotStart(12, "app:3", full)
		w.cannotStart(13, "app:1", full)
		w.isWell("start")
		w.later(restFor + time.Second)
		w.isWell("")
		w.cannotStart(14, "app:1", full)
		w.isWell("start")
		w.later(restFor + time.Second)
		w.isWell("")
		w.ask(wanted(two, 1))
		w.reaches(two, control.StateRunning, 1)
		w.cannotStart(15, "app:1", full)
		w.isWell("")
	})
	for name, failures := range map[string][2]string{
		"one image":        {"app:1", full},
		"slow":             {"app:3", "context deadline exceeded"},
		"a port is in use": {"app:3", "driver failed programming external connectivity: Bind for 0.0.0.0:80 failed: port is already allocated"},
	} {
		t.Run(name, func(t *testing.T) {
			w := begin(t)
			for n := range 5 {
				image := "app:1"
				if n%2 == 1 {
					image = failures[0]
				}
				w.cannotStart(20+n, image, failures[1])
			}
			w.isWell("")
		})
	}
	t.Run("long ago", func(t *testing.T) {
		w := begin(t)
		w.cannotStart(11, "app:1", full)
		w.cannotStart(12, "app:3", full)
		w.later(restFor + time.Second)
		w.cannotStart(13, "app:1", full)
		w.isWell("")
	})
}

// Under load Docker takes longer than the agent waits. That is no outage, until it takes too long. One that is not there is one at once.
func TestDockerIsSlow(t *testing.T) {
	w := silence(t)
	w.timeout = 50 * time.Millisecond
	w.start()
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	w.rests()
	w.d.Hang()
	w.asks(true, 2)
	if !w.hasDocker() {
		t.Fatal("two answers were late, and Docker counts as away")
	}
	w.d.Resume()
	w.asks(true, 1)
	w.until("it answers again", func() bool { w.r.mu.Lock(); defer w.r.mu.Unlock(); return !w.r.silent })
	w.d.Hang()
	w.later(patience + time.Second)
	w.asks(true, 1)
	w.until("it counts as away", func() bool { return !w.hasDocker() })
	w.d.Resume()
	w.later(lookEvery)
	w.until("it is back", w.hasDocker)
}
