package runner

import (
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// The agent is restarted while Docker has not carried the change out.
// The agent is restarted while Docker has not carried a change out: Docker shows the new limit already, and nobody has confirmed it.
func TestALimitAfterARestart(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.limitTo(one, 6000, 2)
	w.until("6000", func() bool { m, c := w.inForce(one); return m == 6000 && c == 2 })
	release := w.d.HoldUpdate(named(one))
	defer release()
	w.limitTo(one, 128, 3)
	w.until("the update arrives", func() bool { return w.container(one).Config.HostConfig.Memory == 128<<20 })
	updates := w.updates()
	w.stop()
	w.start()
	w.until("it is sent again", func() bool { return w.updates() == updates+1 })
	w.until("the container is told", func() bool { return w.report(one).State == control.StateRunning })
	for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if m, c := w.inForce(one); m != 0 || c != 0 {
			t.Fatalf("%d MiB of change %d are said to be in force, and Docker has not answered", m, c)
		}
	}
	release()
	w.until("it is in force", func() bool { m, c := w.inForce(one); return m == 128 && c == 3 })

	// Without a change under way it is sent once, and then known.
	updates = w.updates()
	w.stop()
	w.start()
	w.until("it is known again", func() bool { m, c := w.inForce(one); return m == 128 && c == 3 })
	w.rests()
	if n := w.updates() - updates; n != 1 {
		t.Errorf("%d updates after a restart, not 1", n)
	}
}

// What Docker starts has the limit that it was made with, and nothing has to be sent.
func TestTheLimitOfAStart(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.limitTo(one, 512, 4)
	w.until("it is known", func() bool { m, c := w.inForce(one); return m == 512 && c == 4 })
	if n := w.updates(); n > 1 { // one when it ran already
		t.Errorf("%d updates", n)
	}
	w.ask(func() control.WantedContainer { c := wanted(two, 1); c.MemoryChange = 1; return c }())
	w.until("the other one", func() bool { m, c := w.inForce(two); return m == 64 && c == 1 })
	w.rests()
	for _, c := range w.d.Calls() {
		if c == "POST /containers/"+w.container(two).ID+"/update" {
			t.Error("a limit is sent that nobody changed")
		}
	}
}
