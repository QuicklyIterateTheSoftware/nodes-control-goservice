package runner

import (
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

func (w *world) hasDocker() bool {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	return w.r.engine != nil
}

// asks lets the loop look so many times, one after the other, and returns when all have ended.
func (w *world) asks(how bool, times int) {
	w.t.Helper()
	for range times + 1 { // a look begins when the one before has ended
		w.r.ask(how)
		w.until("the look begins", func() bool { w.r.mu.Lock(); defer w.r.mu.Unlock(); return w.r.asked == 0 })
	}
}

// allSawIt waits until nobody will ask for a look any more, while Docker is away.
func (w *world) allSawIt() {
	w.t.Helper()
	w.until("the workers and the events saw the outage", func() bool {
		w.r.mu.Lock()
		defer w.r.mu.Unlock()
		busy := w.r.asked > 0 || w.r.listening
		for _, it := range w.r.items {
			busy = busy || it.busy
		}
		return !busy
	})
}

// One outage is one, however many saw it and asked for a look: the next one by the clock is not put off.
func TestAskedLooksDoNotPutOffTheNextOne(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	w.rests()
	w.d.Shutdown()
	w.asks(true, 8)
	w.allSawIt()
	w.d.Up()
	w.later(time.Second)
	w.until("Docker is seen again", w.hasDocker)
}

// The other side of it: by the clock the looks get rarer, up to one a minute. Those that are asked for in between come at once, and
// leave the time of the next one as it is.
func TestLooksByTheClockGetRarer(t *testing.T) {
	w := newWorld(t)
	w.rests()
	w.d.Shutdown()
	w.asks(true, 1)
	w.allSawIt()
	state := func() (int, time.Time) {
		w.r.mu.Lock()
		defer w.r.mu.Unlock()
		return w.r.looks.Failures, w.r.looks.Next
	}
	for _, wait := range []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, 32 * time.Second, lookEvery, lookEvery} {
		before, next := state()
		w.asks(true, 3)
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
