package runner

import (
	"net/http"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// pausesUntil waits until the worker of a container waits for its next try, and tells when that is.
func (w *world) pausesUntil(id string) (again time.Time) {
	w.t.Helper()
	w.until("the worker pauses", func() bool {
		w.r.mu.Lock()
		defer w.r.mu.Unlock()
		it := w.r.items[id]
		again = it.again
		return it.failing && !it.busy
	})
	return again
}

func (w *world) kick(id string) { w.r.mu.Lock(); defer w.r.mu.Unlock(); w.r.kick(id, true) }

// The look is between two of its calls while Docker is started anew. So it finds only the new daemon, and the outage is seen by
// nobody but the worker, whose call breaks off. That does not wait for the end of its pause.
func TestADaemonRestartThatOnlyAWorkerSees(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	w.rests()
	starts := w.starts()

	held, release := make(chan bool, 100), make(chan bool)
	w.mu.Lock()
	w.device = func(string) (int, bool) { held <- true; <-release; return 104, true }
	w.mu.Unlock()
	w.r.ask(true)
	<-held
	w.d.Meanwhile("GET", "/containers/"+w.container(one).ID+"/json", w.d.Restart)
	w.kick(one)
	again := w.pausesUntil(one)
	close(release)

	w.until("it is started again", func() bool { return w.starts() == starts+1 })
	if !w.Now().Before(again) {
		t.Error("it waited for the end of the pause")
	}
	w.reaches(one, control.StateRunning, 1)
}

// The other side of it: while the same daemon runs, a look that finds Docker well ends no pause. Else a Docker that breaks off
// each call about one container would be asked without end.
func TestAPauseWithTheSameDaemon(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	w.rests()
	inspect := "/containers/" + w.container(one).ID + "/json"
	looks := func() int { return w.count("GET /version") } // each whole look begins with it

	before := looks()
	w.d.Meanwhile("GET", inspect, func() { panic(http.ErrAbortHandler) })
	w.kick(one)
	w.pausesUntil(one)
	asked := w.count("GET " + inspect)
	w.until("the worker lets the loop look whether Docker is there", func() bool { return looks() > before })
	for range 3 { // when the last one begins, two whole ones have ended
		before = looks()
		w.r.ask(true)
		w.until("another look", func() bool { return looks() > before })
	}
	w.rests()
	if n := w.count("GET " + inspect); n != asked {
		t.Errorf("Docker was asked %d times during the pause", n-asked)
	}
	if problem(w.report(one)) != "it cannot be looked at: Docker does not answer" {
		t.Error(show(control.ContainersReport{Containers: []control.ReportedContainer{w.report(one)}}))
	}

	w.later(tryAgain)
	w.until("it is looked at after the pause", func() bool { return w.count("GET "+inspect) > asked && problem(w.report(one)) == "" })
}
