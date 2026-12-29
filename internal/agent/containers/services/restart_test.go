package services

import (
	"net/http"
	"testing"
	"time"
)

func (w *world) count(call string) (n int) {
	for _, c := range w.d.Calls() {
		if c == call {
			n++
		}
	}
	return n
}

// pausesUntil waits until the worker of a service waits for its next try, and tells when that is.
func (w *world) pausesUntil(id string) (again time.Time) {
	w.t.Helper()
	w.until("the worker pauses", func() bool {
		w.l.mu.Lock()
		defer w.l.mu.Unlock()
		it := w.l.items[id]
		again = it.again
		return it.failing && !it.busy
	})
	return again
}

// whileAsked lets the worker of a service look, and does something while Docker has its question about the tasks, which no look
// asks. The worker has to be idle before: one that is busy would take the kick for a change of the list, and not pause.
func (w *world) whileAsked(id string, do func()) {
	w.t.Helper()
	w.until("the worker is idle", func() bool {
		w.l.mu.Lock()
		defer w.l.mu.Unlock()
		if w.l.items[id].busy {
			return false
		}
		w.d.Meanwhile("GET", "/tasks", do)
		w.l.kick(id, true)
		return true
	})
}

// The look has all its answers when Docker is started anew. So the outage is seen by nobody but the worker, whose call breaks off.
// That does not wait for the end of its pause.
func TestADaemonRestartThatOnlyAWorkerSees(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	w.rests()

	held, release := make(chan bool, 100), make(chan bool)
	w.mu.Lock()
	w.hook = func() { held <- true; <-release }
	w.mu.Unlock()
	w.l.ask(2, true)
	<-held
	w.whileAsked(one, w.d.Restart)
	again := w.pausesUntil(one)
	close(release)

	// Not only no problem: while Docker is away, nothing is told of the service at all.
	w.until("it is looked at again", func() bool { r := w.report(one); return r.ID == one && text(r.Problem) == "" })
	if !w.Now().Before(again) {
		t.Error("it waited for the end of the pause")
	}
}

// The other side of it: while the same daemon runs, a look that finds the swarm well ends no pause. Else a Docker that breaks off
// each call about one service would be asked without end.
func TestAPauseWithTheSameDaemon(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	w.rests()
	looks := func() int { return w.count("GET /nodes") } // each whole look asks for them once

	before := looks()
	w.whileAsked(one, func() { panic(http.ErrAbortHandler) })
	w.pausesUntil(one)
	asked := w.count("GET /tasks")
	w.until("the worker lets the loop look whether Docker is there", func() bool { return looks() > before })
	for range 3 { // when the last one begins, two whole ones have ended
		before = looks()
		w.l.ask(2, true)
		w.until("another look", func() bool { return looks() > before })
	}
	w.rests()
	if n := w.count("GET /tasks"); n != asked {
		t.Errorf("Docker was asked %d times during the pause", n-asked)
	}
	if text(w.report(one).Problem) != "it cannot be looked at: Docker does not answer" {
		t.Error(w.show())
	}

	w.later(tryAgain)
	w.until("it is looked at after the pause", func() bool {
		r := w.report(one)
		return w.count("GET /tasks") > asked && r.ID == one && text(r.Problem) == ""
	})
}
