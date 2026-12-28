package services

import (
	"testing"
	"time"
)

func (w *world) hasSwarm() bool {
	w.l.mu.Lock()
	defer w.l.mu.Unlock()
	return w.l.facts.swarm != ""
}

// asks lets the loop look so many times, one after the other, and returns when all have ended.
func (w *world) asks(how, times int) {
	w.t.Helper()
	for range times + 1 { // a look begins when the one before has ended
		w.l.ask(how, true)
		w.until("the look begins", func() bool { w.l.mu.Lock(); defer w.l.mu.Unlock(); return w.l.asked == 0 })
	}
}

// allSawIt waits until nobody will ask for a look any more, while Docker is away.
func (w *world) allSawIt() {
	w.t.Helper()
	w.until("the workers and the events saw the outage", func() bool {
		w.l.mu.Lock()
		defer w.l.mu.Unlock()
		busy := w.l.asked > 0 || w.l.listening
		for _, it := range w.l.items {
			busy = busy || it.busy
		}
		return !busy
	})
}

// One outage is one, however many saw it and asked for a look: the next one by the clock is not put off.
func TestAskedLooksDoNotPutOffTheNextOne(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	w.rests()
	w.d.Shutdown()
	w.asks(2, 8)
	w.allSawIt()
	w.d.Up()
	w.later(time.Second)
	w.until("the swarm is seen again", w.hasSwarm)
}

// The other side of it: by the clock the looks get rarer, up to one a minute. Those that are asked for in between come at once, and
// leave the time of the next one as it is.
func TestLooksByTheClockGetRarer(t *testing.T) {
	w := newWorld(t)
	w.rests()
	w.d.Shutdown()
	w.asks(2, 1)
	w.allSawIt()
	state := func() (int, time.Time) {
		w.l.mu.Lock()
		defer w.l.mu.Unlock()
		return w.l.looks.Failures, w.l.looks.Next
	}
	for _, wait := range []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, lookEvery, lookEvery} {
		before, next := state()
		w.asks(2, 3)
		if _, now := state(); !now.Equal(next) && w.Now().Before(next) {
			t.Fatalf("before the wait of %s: looks that were asked for moved the next one by %s", wait, now.Sub(next))
		}
		w.later(next.Sub(w.Now()))
		w.until("the look by the clock has failed", func() bool { n, _ := state(); return n > before })
		if _, after := state(); after.Sub(next) < wait {
			t.Fatalf("the next look comes %s after this one, want %s", after.Sub(next), wait)
		}
	}
}

// A look at the containers of the tasks only, as after an event of one, says nothing of the swarm. So it does not put off the look that does.
func TestAShortLookWhileTheSwarmIsAway(t *testing.T) {
	w := newWorld(t)
	w.rests()
	w.d.SetSwarmAway(true)
	w.l.ask(2, true)
	w.until("the swarm is away", func() bool { return !w.hasSwarm() })
	w.d.SetSwarmAway(false)
	w.asks(1, 2)
	w.later(time.Second)
	w.until("the swarm is seen again", w.hasSwarm)
}

// Short looks while Docker is well do not put off the whole look by the clock.
func TestShortLooksDoNotPutOffWholeLooks(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	w.rests()

	next := func() time.Time {
		w.l.mu.Lock()
		defer w.l.mu.Unlock()
		return w.l.looks.Next
	}
	before := next()
	w.later(30 * time.Second)
	w.asks(1, 2)
	if after := next(); !after.Equal(before) {
		t.Fatalf("short looks moved the next whole look by %s", after.Sub(before))
	}

	wholeBefore := w.count("GET /nodes")
	for range 20 { // 10 minutes in 30 s steps, with a short look each step
		w.later(30 * time.Second)
		w.asks(1, 1)
	}
	w.until("whole looks came by the clock", func() bool { return w.count("GET /nodes")-wholeBefore >= 10 })
}

// After a first outage is over, a second one begins at a second again rather than carrying on the old backoff.
func TestASecondOutageIsSeenInASecond(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	w.rests()
	state := func() (int, time.Time) {
		w.l.mu.Lock()
		defer w.l.mu.Unlock()
		return w.l.looks.Failures, w.l.looks.Next
	}

	// First outage: back off through two clock-driven failures (Failures >= 3).
	w.d.Shutdown()
	w.asks(2, 1)
	w.allSawIt()
	for range 2 {
		before, next := state()
		w.later(next.Sub(w.Now()))
		w.until("the look by the clock has failed", func() bool { n, _ := state(); return n > before })
	}
	if n, _ := state(); n < 3 {
		t.Fatalf("expected at least 3 failures before recovery, got %d", n)
	}

	// Recover on the due look and let the loop settle.
	_, next := state()
	w.d.Up()
	w.later(next.Sub(w.Now()))
	w.until("the swarm is seen again", w.hasSwarm)
	w.rests()

	// Second outage must schedule the next look in a second and recover within it.
	w.d.Shutdown()
	w.asks(2, 1)
	w.allSawIt()
	if _, next := state(); next.Sub(w.Now()) > time.Second {
		t.Fatalf("after a second outage the next look is in %s, want at most 1s", next.Sub(w.Now()))
	}
	w.d.Up()
	w.later(time.Second)
	w.until("the swarm is seen again after the second outage", w.hasSwarm)
}
