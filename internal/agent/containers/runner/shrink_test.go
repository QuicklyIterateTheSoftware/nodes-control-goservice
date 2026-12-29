package runner

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// large is a world with a container of 6000 MiB of change 1, which uses so many MiB, and has so much file cache in that.
func large(t *testing.T, usage, cache int64) *world {
	t.Helper()
	w := newWorld(t)
	c := wanted(one, 1)
	c.MemoryMb, c.MemoryChange = 6000, 1
	w.ask(c)
	w.limitIs(6000, 1)
	w.d.SetMemory(named(one), usage*testMiB, cache*testMiB)
	w.rests()
	return w
}

func (w *world) limitIs(mb, change int64) {
	w.t.Helper()
	w.until("the limit in force", func() bool { m, c := w.inForce(one); return m == mb && c == change })
}

// waits waits until the container says why its limit is still the larger one.
func (w *world) waits(why string) {
	w.t.Helper()
	w.until("it says why: "+why, func() bool {
		return strings.Contains(problem(w.report(one)), "its memory limit goes down to") && strings.Contains(problem(w.report(one)), why)
	})
}

func (w *world) runsOn() {
	w.t.Helper()
	if c := w.container(one); !c.State.Running || c.State.OOMKilled {
		w.t.Fatalf("something was killed: %+v", c.State)
	}
}

func (w *world) looks() int { return w.count("GET /containers/" + w.container(one).ID + "/stats") }

func TestALimitGoesDownOnlyWhenItFits(t *testing.T) {
	w := large(t, 1000, 100)
	w.limitTo(one, 128, 2)
	w.waits("900 MiB are in use that cannot be taken back, and 32 MiB more have to stay free")
	w.rests()
	w.runsOn()
	if mb, change := w.inForce(one); mb != 6000 || change != 1 || w.updates() != 0 {
		t.Errorf("%d MiB of change %d, %d updates", mb, change, w.updates())
	}

	// It looks again after a few seconds, then every 15 s, and not more often, whatever Docker tells of the container.
	looks := w.looks()
	w.later(shrinkSoon)
	w.until("the second look", func() bool { return w.looks() == looks+1 })
	w.rests()
	w.later(shrinkSoon)
	w.rests()
	if n := w.looks(); n != looks+1 {
		t.Errorf("%d looks more", n-looks)
	}
	// One byte too much still.
	w.d.SetMemory(named(one), 196*testMiB+1, 100*testMiB)
	w.later(shrinkEvery)
	w.waits("97 MiB are in use")
	w.d.SetMemory(named(one), 196*testMiB, 100*testMiB)
	w.later(shrinkEvery)
	w.limitIs(128, 2)
	w.rests()
	w.runsOn()
	if p := problem(w.report(one)); p != "" || w.updates() != 1 {
		t.Errorf("%q, %d updates", p, w.updates())
	}
}

// The kernel can take back a page of a file only once that is on disk.
func TestFilesThatAreNotOnDisk(t *testing.T) {
	w := large(t, 1000, 950)
	w.d.SetUnwritten(named(one), 700*testMiB)
	w.limitTo(one, 128, 2)
	w.waits("700 MiB of its files have to be written to disk before")
	w.d.SetUnwritten(named(one), 0)
	w.later(shrinkSoon)
	w.limitIs(128, 2)
	w.runsOn()
}

// A wish for more ends the wait, and the look too: neither is waited for.
func TestAWishForMoreDoesNotWait(t *testing.T) {
	w := large(t, 1000, 0)
	w.limitTo(one, 128, 2)
	w.waits("1000 MiB")
	w.rests()
	looks := w.looks()
	at := time.Now()
	w.limitTo(one, 7000, 3)
	w.limitIs(7000, 3)
	t.Logf("more than before, while a lower limit waits: %v", time.Since(at))
	if w.looks() != looks || problem(w.report(one)) != "" {
		t.Errorf("%d looks for more memory, %q", w.looks()-looks, problem(w.report(one)))
	}

	release := w.d.HoldStats(named(one))
	defer release()
	w.limitTo(one, 128, 4)
	w.until("it looks", func() bool { return w.looks() == looks+1 })
	at = time.Now()
	w.limitTo(one, 7000, 5) // the limit that it still has
	w.limitIs(7000, 5)
	took := time.Since(at)
	t.Logf("back to the limit of before, during a look that hangs: %v", took)
	if took > lookDeadline/4 {
		t.Errorf("it took %v", took)
	}
	if w.updates() != 1 {
		t.Errorf("%d updates", w.updates())
	}
	w.runsOn()

	// The next lower limit is looked at at once, not at the end of a pause of before.
	w.d.SetMemory(named(one), 50*testMiB, 0)
	w.limitTo(one, 128, 6)
	w.limitIs(128, 6)
}

// While one container waits, or its look hangs, the others go on.
func TestAWaitHoldsNobodyElseUp(t *testing.T) {
	w := large(t, 1000, 0)
	c := wanted(two, 1)
	c.MemoryChange = 1
	w.ask(c)
	w.reaches(two, control.StateRunning, 1)
	w.rests()
	defer w.d.HoldStats(named(one))()
	w.limitTo(one, 128, 2)
	w.until("it looks", func() bool { return w.looks() > 0 && w.updates() == 0 })
	at := time.Now()
	w.limitTo(two, 3000, 2)
	w.until("the other one", func() bool { m, n := w.inForce(two); return m == 3000 && n == 2 })
	if took := time.Since(at); took > lookDeadline/4 {
		t.Errorf("it took %v", took)
	}
}

// What cannot be read is no yes.
func TestALookThatFails(t *testing.T) {
	w := large(t, 50, 0)
	w.d.Fail("GET", "/containers/"+w.container(one).ID+"/stats", 500, "no figures today")
	w.limitTo(one, 128, 2)
	w.waits("what it uses cannot be read: no figures today")
	if w.updates() != 0 {
		t.Error("the limit was set")
	}
	w.later(shrinkSoon)
	w.limitIs(128, 2)
}

// The agent is restarted while a limit waits: it says the larger one again, and goes on waiting.
func TestARestartWhileALimitWaits(t *testing.T) {
	w := large(t, 1000, 0)
	w.limitTo(one, 128, 2)
	w.waits("1000 MiB")
	w.stop()
	w.start()
	w.waits("1000 MiB")
	w.limitIs(6000, 0) // nobody knows of which change
	w.runsOn()
	w.d.SetMemory(named(one), 90*testMiB, 0)
	w.later(shrinkSoon)
	w.limitIs(128, 2)
	w.runsOn()

	// The limit that is in force already is confirmed, however full the container is.
	w.d.SetMemory(named(one), 127*testMiB, 0)
	w.stop()
	w.start()
	w.limitIs(128, 2)
	w.runsOn()
}

// The agent is restarted while Docker lowers a limit, and then more is wanted: nobody knows which limit there is, and it is not waited for.
func TestMoreAfterALostAnswer(t *testing.T) {
	w := large(t, 1000, 0)
	w.d.SetMemory(named(one), 50*testMiB, 0)
	release := w.d.HoldUpdate(named(one))
	w.limitTo(one, 128, 2)
	w.until("the update arrives", func() bool { return w.container(one).Config.HostConfig.Memory == 128*testMiB })
	w.stop()
	release()
	w.d.SetMemory(named(one), 120*testMiB, 0)
	w.d.Fail("GET", "/containers/"+w.container(one).ID+"/stats", 500, "no figures today")
	w.change(one, func(c *control.WantedContainer) { c.MemoryMb, c.MemoryChange = 6000, 3 })
	w.start()
	w.limitIs(6000, 3)
	w.runsOn()
}
