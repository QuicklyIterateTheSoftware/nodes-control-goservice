package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

type (
	wanting    = control.WantedService
	definition = control.ServiceDefinition
)

func TestAServiceFromItsBeginningToItsEnd(t *testing.T) {
	w := newWorld(t)
	release := w.d.HoldTasks("dev-one")
	w.ask(of(one, 1, "app:1"))
	w.until("it is on its way", func() bool {
		r := w.report(one)
		return r.State == control.StateUpdating && r.Generation == 1 && r.Result != nil && r.Result.Outcome == control.OutcomePending
	})
	release()
	if r := w.gets(one, control.OutcomeHealthy, 1); r.Kept || r.At == nil {
		t.Errorf("%+v", r)
	}
	r := w.report(one)
	if r.State != control.StateRunning || r.Name != "dev-one" || text(r.Consumer) != "test" || r.Replicas != 1 || r.Running != 1 || len(r.Tasks) != 1 || r.InspectHash == nil || r.Image != "app:1" {
		t.Errorf("%s", w.show())
	}
	s := w.service("dev-one")
	if s.Labels[labelID] != one || s.Labels[labelGeneration] != "1" || s.Labels[labelConsumer] != "test" || s.Labels["app"] != "dev-one" {
		t.Errorf("%v", s.Labels)
	}
	if strings.Contains(string(engine.ServiceDocument(s.Spec).TaskTemplate()), control.OwnLabels) {
		t.Error("the tasks have our labels: the runner would take their containers for its own")
	}
	w.settled(one)
	w.unchanged("a settled one", func() { w.later(5 * time.Minute); w.rests() })

	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
	if r := w.gets(one, control.OutcomeHealthy, 2); r.Kept || w.service("dev-one").Image != "app:2" || w.d.TasksStarted("dev-one") != 2 || r.ImageDigest == nil {
		t.Errorf("%+v", r)
	}
	w.settled(one)

	w.next(one, control.OperationRestart, nil)
	w.gets(one, control.OutcomeHealthy, 3)
	if n := w.d.TasksStarted("dev-one"); n != 3 {
		t.Errorf("%d tasks after a restart", n)
	}
	w.settled(one)

	w.next(one, control.OperationScale, func(s *wanting, _ *definition) { n := 3; s.Replicas = &n })
	w.gets(one, control.OutcomeHealthy, 4)
	if n := w.d.TasksStarted("dev-one"); n != 5 || w.report(one).Running != 3 {
		t.Errorf("%d tasks after scaling up", n)
	}
	w.settled(one)
	w.next(one, control.OperationScale, func(s *wanting, _ *definition) { n := 0; s.Replicas = &n })
	w.gets(one, control.OutcomeHealthy, 5)
	w.until("it is stopped", func() bool { return w.report(one).State == control.StateStopped })
	if n := w.d.TasksStarted("dev-one"); n != 5 {
		t.Errorf("%d tasks after scaling down", n)
	}
	w.settled(one)

	w.change(one, func(s *wanting, _ *definition) { s.Wanted = control.WantedEnded })
	w.carriedOut()
	if w.there("dev-one") || w.report(one).ID != "" {
		t.Error("it is still there")
	}
}

// A version that does not work is tried once: not after a restart of the agent, not without its notes, and not by the next manager, which has none either.
func TestABrokenVersionIsTriedOnce(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	w.later(time.Minute) // the old task has run for long
	w.d.Break("app:2", "starting", "cannot open the store")
	hold := w.d.HoldRollback("dev-one")
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
	w.until("it is rolling back", func() bool { r := w.report(one); return r.State == control.StateRollingBack && r.Generation == 2 })
	hold()
	r := w.gets(one, control.OutcomeRolledBack, 2)
	if text(r.Reason) != control.ReasonUnhealthy || !strings.Contains(text(r.Problem), "task") || len(r.FailedTasks) != 1 ||
		!strings.Contains(text(r.FailedTasks[0].Log), "cannot open the store") || r.FailedTasks[0].ExitCode == nil {
		t.Errorf("%s", w.show())
	}
	if s := w.report(one); s.State != control.StateRunning || s.Image != "app:1" {
		t.Errorf("%s", w.show())
	}
	started := w.d.TasksStarted("dev-one")
	w.unchanged("the same list", func() { w.tell(); w.later(5 * time.Minute); w.rests() })
	w.unchanged("another start, before the control service has the result", func() {
		w.stop()
		w.start()
		w.gets(one, control.OutcomeRolledBack, 2)
	})
	w.unchanged("another start without the notes: the list says that it had begun", func() {
		w.stop()
		w.loseNotes()
		w.want[one] = func() wanting { s := w.want[one]; s.Begun = true; return s }()
		w.start()
		w.gets(one, control.OutcomeRolledBack, 2)
	})
	w.settled(one)
	w.unchanged("another start without the notes, settled", func() {
		w.stop()
		w.loseNotes()
		w.start()
		w.until("it is reported", func() bool { return w.report(one).Generation == 2 })
		w.later(5 * time.Minute)
	})
	if n := w.d.TasksStarted("dev-one"); n != started {
		t.Errorf("%d tasks more", n-started)
	}
	// Another request is another try.
	w.d.Mend("app:2")
	w.next(one, control.OperationDeploy, nil)
	w.gets(one, control.OutcomeHealthy, 3)
}

// pausesItsRollback deploys a version that fails, and has Swarm pause the rollback, as the first task of the old one fails too.
func (w *world) pausesItsRollback(fail func()) {
	w.t.Helper()
	first := of(one, 1, "app:1")
	first.Definition.Update.Order = "stop-first" // else the old task runs on
	w.runs(first)
	w.d.Break("app:2", "cannot open the store")
	back := w.d.HoldRollback("dev-one")
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
	w.until("it is rolling back", func() bool { return w.report(one).State == control.StateRollingBack })
	fail()
	back()
	w.until("the rollback is paused", func() bool { return w.service("dev-one").Update == "rollback_paused" })
}

func (w *world) pending(when string) {
	w.t.Helper()
	w.rests2()
	if r := w.report(one).Result; r == nil || r.Outcome != control.OutcomePending {
		w.t.Fatalf("%s: %s", when, w.show())
	}
}

// As seen with a real Docker: updating, rollback_started, two tasks of the old version rejected, of which the first one makes it rollback_paused for good, and then a third one that is healthy.
func TestAPausedRollbackWhoseOldVersionComesBack(t *testing.T) {
	w := newWorld(t)
	var release func()
	w.pausesItsRollback(func() {
		w.d.Reject("app:1", 2, "context canceled")
		release = w.d.HoldTasks("dev-one")
	})
	w.halt()
	w.until("the third one is starting", func() bool {
		var states []string
		for _, task := range w.d.Tasks("dev-one") {
			if task.Image == "app:1" {
				states = append(states, task.State)
			}
		}
		return slices.Equal(states, []string{"shutdown", "rejected", "rejected", "starting"})
	})
	w.pending("while it starts")
	running := func() (id string) {
		w.until("one runs", func() bool {
			for _, task := range w.d.Tasks("dev-one") {
				if task.State == "running" && task.Desired == "running" {
					id = task.ID
				}
			}
			return id != ""
		})
		return id
	}
	release()
	first := running()
	w.pending("it only runs since now")
	w.later(4 * time.Second)
	w.d.ExitTask(first, 1)
	w.until("it has ended", func() bool { return w.d.TasksStarted("dev-one") == 6 })
	running()
	w.later(2 * time.Second)
	w.pending("another one began again")
	w.later(4 * time.Second)
	r := w.gets(one, control.OutcomeRolledBack, 2)
	if text(r.Reason) != control.ReasonUnhealthy || !strings.Contains(text(r.Problem), "update rolled back") || len(r.FailedTasks) != 1 || !strings.Contains(text(r.FailedTasks[0].Log), "cannot open the store") {
		t.Errorf("%s", w.show())
	}
	if s := w.report(one); s.State != control.StateRunning || s.Image != "app:1" || w.service("dev-one").Update != "rollback_paused" {
		t.Errorf("%s", w.show())
	}
	w.settled(one)
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:1b" })
	w.gets(one, control.OutcomeHealthy, 3)
}

func TestAPausedRollbackWhoseOldVersionStaysDown(t *testing.T) {
	w := newWorld(t)
	w.pausesItsRollback(func() { w.d.Break("app:1", "no") })
	w.pending("it is tried again")
	w.later(181 * time.Second)
	w.until("it gets the time once more", func() bool { return w.l.notes.get(one).Longer })
	w.pending("in that time")
	w.later(181 * time.Second)
	if r := w.gets(one, control.OutcomeFailed, 2); text(r.Reason) != control.ReasonUnhealthy || !strings.Contains(text(r.Problem), "the old version did not come back either: rollback paused") {
		t.Errorf("%s", w.show())
	}
	w.settled(one)
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:1b" })
	w.gets(one, control.OutcomeHealthy, 3)
}

// oldTasks are the states of the tasks of app:1 that Swarm wants.
func (w *world) oldTasks() (states []string) {
	for _, task := range w.d.Tasks("dev-one") {
		if task.Image == "app:1" && (task.Desired == "running" || task.Desired == "ready") {
			states = append(states, task.State)
		}
	}
	return states
}

// rollsBackHastily deploys a version that fails over some tasks of app:1. Swarm says that its rollback is completed, and the new task of the old version does not run before release is called.
// Before Swarm goes on with the rollback, it does what a test adds.
func (w *world) rollsBackHastily(replicas int, meanwhile ...func()) (release func()) {
	w.t.Helper()
	first := of(one, 1, "app:1")
	first.Definition.Update.Order = "stop-first"
	first.Replicas, first.Definition.Replicas = &replicas, replicas
	w.runs(first)
	w.later(time.Minute) // the old tasks have run for long
	w.d.Break("app:2", "cannot open the store")
	release = w.d.HastyRollback("dev-one")
	back := w.d.HoldRollback("dev-one")
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
	w.until("it is rolling back", func() bool { return w.l.notes.get(one).Message != "" })
	for _, do := range meanwhile {
		do()
	}
	back()
	w.until("the rollback is completed", func() bool { return w.service("dev-one").Update == "rollback_completed" })
	return release
}

// Swarm completes its rollback also while the old version is only starting.
func TestACompletedRollbackWhoseOldVersionIsStarting(t *testing.T) {
	for _, replicas := range []int{1, 3} {
		t.Run(fmt.Sprint(replicas), func(t *testing.T) {
			w := newWorld(t)
			release := w.rollsBackHastily(replicas)
			w.halt()
			w.until("the old version is starting", func() bool {
				states := w.oldTasks()
				return len(states) == replicas && slices.Contains(states, "starting")
			})
			w.pending("while it starts")
			release()
			w.until("all run", func() bool { return w.report(one).Running == replicas })
			w.pending("one only runs since now")
			w.later(6 * time.Second)
			r := w.gets(one, control.OutcomeRolledBack, 2)
			if text(r.Reason) != control.ReasonUnhealthy || !strings.Contains(text(r.Problem), "update rolled back") || strings.Contains(text(r.Problem), "old version") || len(r.FailedTasks) != 1 ||
				!strings.Contains(text(r.FailedTasks[0].Log), "cannot open the store") {
				t.Errorf("%s", w.show())
			}
		})
	}
}

// And it says so when the old version never runs again.
func TestACompletedRollbackWhoseOldVersionStaysDown(t *testing.T) {
	for name, c := range map[string]struct{ fails, says string }{
		"it fails":            {"app:1", "is rejected: no"},
		"it only ever starts": {"", "is starting: "},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			tasks := 3
			w.rollsBackHastily(1, func() {
				if c.fails != "" {
					w.d.Reject(c.fails, 1, "no")
					tasks++
				}
			})
			w.until("its last task is starting", func() bool {
				all := w.d.Tasks("dev-one")
				return len(all) == tasks && all[tasks-1].State == "starting"
			})
			w.pending("it is tried")
			w.later(181 * time.Second)
			w.until("it gets the time once more", func() bool { return w.l.notes.get(one).Longer })
			w.pending("in that time")
			w.later(181 * time.Second)
			r := w.gets(one, control.OutcomeFailed, 2)
			problem := text(r.Problem)
			if text(r.Reason) != control.ReasonUnhealthy || !strings.HasPrefix(problem, "update rolled back") || !strings.Contains(problem, "; the old version did not come back either; task ") ||
				!strings.Contains(problem, c.says) || strings.Contains(problem, "rollback completed") {
				t.Errorf("%s", w.show())
			}
			if len(r.FailedTasks) != 1 || !strings.Contains(text(r.FailedTasks[0].Log), "cannot open the store") || strings.Contains(problem, r.FailedTasks[0].ID+" is") {
				t.Errorf("the failed tasks are those of the new version: %s", w.show())
			}
		})
	}
}

// There is nothing to wait for when the old version ran all the time.
func TestACompletedRollbackWithoutANewTask(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1")) // start-first
	w.later(time.Minute)
	w.halt() // the result comes without the monitoring time
	w.d.Break("app:2")
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
	w.gets(one, control.OutcomeRolledBack, 2)
	if n := w.d.TasksStarted("dev-one"); n != 2 {
		t.Errorf("%d tasks", n)
	}
}

// monitorSeconds may be longer than all the time of the request: an old version that runs gets it all the same, but once only.
func TestARollbackThatIsWatchedForLong(t *testing.T) {
	for name, ends := range map[string]bool{"it runs on": false, "it ends once more": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.runs(of(one, 1, "app:1")) // start-first
			w.halt()
			w.d.Break("app:2")
			w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image, d.Update.MonitorSeconds = "app:2", 600 })
			w.until("the rollback is completed", func() bool { return w.service("dev-one").Update == "rollback_completed" })
			w.pending("it runs since now")
			w.later(181 * time.Second)
			w.until("it gets the time once more", func() bool { return w.l.notes.get(one).Longer })
			w.later(181 * time.Second)
			w.pending("it runs, but not for long enough")
			if !ends {
				w.later(240 * time.Second)
				w.gets(one, control.OutcomeRolledBack, 2)
				return
			}
			w.stop() // else it could see that none runs, which is the end too
			w.d.ExitTask(w.d.Tasks("dev-one")[0].ID, 1)
			w.until("another one runs", func() bool {
				all := w.d.Tasks("dev-one")
				return len(all) == 3 && all[2].State == "running"
			})
			w.later(590 * time.Second)
			w.start()
			w.until("it is looked at", func() bool { return w.report(one).ID != "" })
			w.pending("the new one runs, and there is time left")
			w.later(9 * time.Second)
			if r := w.gets(one, control.OutcomeFailed, 2); !strings.Contains(text(r.Problem), "the old version did not come back either") {
				t.Errorf("%s", w.show())
			}
		})
	}
}

// With stop-first Swarm watches the old version's new task for all of monitorSeconds before it says that the rollback is completed.
func TestARollbackThatSwarmWatchesForLong(t *testing.T) {
	for name, completes := range map[string]bool{"Swarm completes it": true, "Swarm never does": false} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			first := of(one, 1, "app:1")
			first.Definition.Update.Order = "stop-first"
			w.runs(first)
			w.halt()
			w.d.Break("app:2")
			release := w.d.HoldMonitor("dev-one")
			defer release()
			w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image, d.Update.MonitorSeconds = "app:2", 600 })
			w.until("the old version runs again", func() bool {
				return w.service("dev-one").Update == "rollback_started" && slices.Equal(w.oldTasks(), []string{"running"})
			})
			w.pending("it runs since now")
			w.later(181 * time.Second)
			w.until("it gets the time once more", func() bool { return w.l.notes.get(one).Longer })
			w.later(181 * time.Second)
			w.pending("Swarm watches it")
			w.later(607 * time.Second) // 2 s before the end
			w.pending("Swarm may take a moment to say so")
			if completes {
				release()
				w.gets(one, control.OutcomeRolledBack, 2)
				return
			}
			w.later(3 * time.Second)
			if r := w.gets(one, control.OutcomeFailed, 2); text(r.Reason) != control.ReasonTimeout {
				t.Errorf("%s", w.show())
			}
		})
	}
}

// An old version that does not run gets no more time, however long monitorSeconds is.
func TestARollbackThatIsWatchedForLongAndStaysDown(t *testing.T) {
	for state, reason := range map[string]string{"rollback_completed": control.ReasonUnhealthy, "rollback_started": control.ReasonTimeout} {
		t.Run(state, func(t *testing.T) {
			w := newWorld(t)
			first := of(one, 1, "app:1")
			first.Definition.Update.Order = "stop-first"
			w.runs(first)
			w.halt()
			w.d.Break("app:2")
			back := w.d.HoldRollback("dev-one")
			w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image, d.Update.MonitorSeconds = "app:2", 600 })
			w.until("it is rolling back", func() bool { return w.l.notes.get(one).Message != "" })
			if state == "rollback_completed" {
				defer w.d.HastyRollback("dev-one")()
			} else {
				defer w.d.HoldTasks("dev-one")()
			}
			back()
			w.until("the old version is starting", func() bool {
				return w.service("dev-one").Update == state && slices.Equal(w.oldTasks(), []string{"starting"})
			})
			w.later(181 * time.Second)
			w.until("it gets the time once more", func() bool { return w.l.notes.get(one).Longer })
			w.later(179 * time.Second)
			w.pending("in that time")
			w.later(2 * time.Second)
			if r := w.gets(one, control.OutcomeFailed, 2); text(r.Reason) != reason {
				t.Errorf("%s", w.show())
			}
		})
	}
}

// The task is still there at the result, and its log cannot be read any more.
func TestTheLogOfAFailedTaskIsKept(t *testing.T) {
	w := newWorld(t)
	release := w.rollsBackHastily(1)
	w.halt()
	w.pending("while it starts") // and the log was read
	tasks := w.d.Tasks("dev-one")
	bad := tasks[slices.IndexFunc(tasks, func(task enginetest.Task) bool { return task.Image == "app:2" })]
	w.d.Fail("GET", "/tasks/"+bad.ID+"/logs", http.StatusInternalServerError, "its node is away")
	release()
	w.until("the old version runs", func() bool { return slices.Equal(w.oldTasks(), []string{"running"}) })
	w.later(6 * time.Second)
	r := w.gets(one, control.OutcomeRolledBack, 2)
	if len(r.FailedTasks) != 1 || r.FailedTasks[0].ID != bad.ID || !strings.Contains(text(r.FailedTasks[0].Log), "cannot open the store") {
		t.Errorf("%s", w.show())
	}
	if !strings.Contains(w.log.String(), "the log of a task that failed cannot be read") {
		t.Error("it was not read again")
	}
}

// Swarm keeps five tasks of a slot. An old version that fails again and again pushes out the one that the result is about.
func TestTheFailedTaskIsKeptWhenSwarmForgetsIt(t *testing.T) {
	w := newWorld(t)
	release := w.rollsBackHastily(1)
	w.d.Break("app:1", "no")
	release()
	w.until("Swarm has forgotten the new version", func() bool {
		return !slices.ContainsFunc(w.d.Tasks("dev-one"), func(task enginetest.Task) bool { return task.Image == "app:2" })
	})
	w.later(181 * time.Second)
	w.until("it gets the time once more", func() bool { return w.l.notes.get(one).Longer })
	w.later(181 * time.Second)
	r := w.gets(one, control.OutcomeFailed, 2)
	if len(r.FailedTasks) != 1 || !strings.Contains(text(r.FailedTasks[0].Log), "cannot open the store") || r.FailedTasks[0].ExitCode == nil {
		t.Errorf("%s", w.show())
	}
}

func TestAServiceThatIsRemovedAfterItsRollback(t *testing.T) {
	w := newWorld(t)
	defer w.rollsBackHastily(1)()
	w.pending("while it starts")
	w.d.RemoveService("dev-one")
	if r := w.gets(one, control.OutcomeFailed, 2); text(r.Reason) != control.ReasonNotFound {
		t.Errorf("%s", w.show())
	}
}

func TestANewServiceThatNeverGetsHealthy(t *testing.T) {
	w := newWorld(t)
	w.d.Break("app:1", "no")
	w.ask(of(one, 1, "app:1"))
	w.until("tasks fail", func() bool { return w.d.TasksStarted("dev-one") > 3 })
	if r := w.report(one).Result; r == nil || r.Outcome != control.OutcomePending {
		t.Fatalf("%s", w.show())
	}
	w.later(181 * time.Second)
	r := w.gets(one, control.OutcomeFailed, 1)
	if text(r.Reason) != control.ReasonTimeout || len(r.FailedTasks) == 0 || len(r.FailedTasks) > control.MaxFailedTasks || !w.there("dev-one") {
		t.Errorf("%s", w.show())
	}
	w.settled(one)
	w.d.RemoveService("dev-one")
	w.unchanged("a bad one does not come back", func() { w.until("it is gone", func() bool { return w.report(one).State == control.StateGone }) })
}

func TestTheTimeOfAnUpdate(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	// Swarm only watches it any more.
	release := w.d.HoldMonitor("dev-one")
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
	w.until("the new task runs", func() bool { r := w.report(one); return r.Running == 1 && r.Tasks[0].Image == "app:2" })
	w.later(181 * time.Second)
	w.until("it gets more time", func() bool { return w.l.notes.get(one).Watched })
	if r := w.report(one).Result; r.Outcome != control.OutcomePending {
		t.Fatalf("%s", w.show())
	}
	release()
	w.gets(one, control.OutcomeHealthy, 2)
	w.settled(one)
	// A rollback gets the time once more.
	w.d.Break("app:1b")
	release = w.d.HoldRollback("dev-one")
	defer release()
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:1b" })
	w.until("it is rolling back", func() bool { return w.report(one).State == control.StateRollingBack })
	w.later(181 * time.Second)
	w.until("it gets more time", func() bool { return w.l.notes.get(one).Longer })
	if r := w.report(one).Result; r.Outcome != control.OutcomePending {
		t.Fatalf("%s", w.show())
	}
	w.later(181 * time.Second)
	if r := w.gets(one, control.OutcomeFailed, 3); text(r.Reason) != control.ReasonTimeout {
		t.Errorf("%s", w.show())
	}
}

// rests2 gives what must not happen the time to happen.
func (w *world) rests2() { time.Sleep(40 * time.Millisecond) }

// The time of further replicas is that of their health checks.
func TestTheTimeOfReplicas(t *testing.T) {
	s := of(one, 1, "app:1")
	three := 3
	s.Replicas = &three
	if got := within(&s); got != 360*time.Second {
		t.Error(got)
	}
	s.Definition.Health = &control.ServiceHealth{IntervalSeconds: 3, Retries: 4, StartPeriodSeconds: 60}
	if got := within(&s); got != 324*time.Second {
		t.Error(got)
	}
}

func TestVolatile(t *testing.T) {
	w := newWorld(t)
	first := of(one, 1, "app:1")
	first.Definition.Environment["VERSION"] = "1"
	first.Definition.ContainerLabels = map[string]string{"deployment": "a"}
	first.Definition.Volatile = control.ServiceVolatile{Environment: []string{"VERSION"}, ContainerLabels: []string{"deployment"}}
	w.runs(first)
	template := string(engine.ServiceDocument(w.service("dev-one").Spec).TaskTemplate())
	// Another name of the same content, and nothing else that counts.
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) {
		d.Image, d.Environment["VERSION"], d.ContainerLabels["deployment"], d.Labels["app"] = "app:1b", "2", "b", "new"
	})
	if r := w.gets(one, control.OutcomeHealthy, 2); !r.Kept || w.d.TasksStarted("dev-one") != 1 {
		t.Errorf("%d tasks, %+v", w.d.TasksStarted("dev-one"), r)
	}
	s := w.service("dev-one")
	if s.Labels["app"] != "new" || s.Labels[labelGeneration] != "2" || string(engine.ServiceDocument(s.Spec).TaskTemplate()) != template {
		t.Errorf("%s", s.Spec)
	}
	w.settled(one)
	// Another number of tasks starts only the new one.
	w.next(one, control.OperationDeploy, func(s *wanting, d *definition) { n := 2; s.Replicas = &n; d.Environment["VERSION"] = "2b" })
	if r := w.gets(one, control.OutcomeHealthy, 3); !r.Kept || w.d.TasksStarted("dev-one") != 2 || w.report(one).Running != 2 {
		t.Errorf("%d tasks, %+v", w.d.TasksStarted("dev-one"), r)
	}
	w.settled(one)
	w.next(one, control.OperationScale, func(s *wanting, _ *definition) { n := 1; s.Replicas = &n })
	w.gets(one, control.OutcomeHealthy, 4)
	w.settled(one)
	// Another variable counts.
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Environment["LOG_LEVEL"] = "debug" })
	if r := w.gets(one, control.OutcomeHealthy, 5); r.Kept || w.d.TasksStarted("dev-one") != 3 {
		t.Errorf("%d tasks, %+v", w.d.TasksStarted("dev-one"), r)
	}
	w.settled(one)
	// So does another content under the same name, which Swarm does not see.
	w.d.Publish("app:1b", enginetest.Image{HealthCheck: true, Content: "three"})
	w.next(one, control.OperationDeploy, nil)
	if r := w.gets(one, control.OutcomeHealthy, 6); r.Kept || w.d.TasksStarted("dev-one") != 4 {
		t.Errorf("%d tasks, %+v", w.d.TasksStarted("dev-one"), r)
	}
	w.settled(one)
	// One whose task does not run is not kept.
	w.next(one, control.OperationScale, func(s *wanting, _ *definition) { n := 0; s.Replicas = &n })
	w.gets(one, control.OutcomeHealthy, 7)
	w.settled(one)
	w.next(one, control.OperationDeploy, func(s *wanting, d *definition) { n := 1; s.Replicas = &n; d.Environment["VERSION"] = "3" })
	if r := w.gets(one, control.OutcomeHealthy, 8); r.Kept {
		t.Errorf("%+v", r)
	}
}

func TestTakeoverAndHandback(t *testing.T) {
	w := newWorld(t)
	w.foreign("dev-one", map[string]string{labelApplication: "env:one", "app": "x"}, nil)
	w.foreign("dev-other", map[string]string{labelApplication: "env:other"}, nil)
	before := w.service("dev-one")
	take := wanting{ID: one, Generation: 1, Operation: control.OperationTakeover, Wanted: control.WantedRunning, Consumer: "test", Application: "env:one"}
	w.ask(take)
	if r := w.gets(one, control.OutcomeHealthy, 1); r.Kept {
		t.Errorf("%+v", r)
	}
	now := w.service("dev-one")
	if now.ID != before.ID || w.d.TasksStarted("dev-one") != 1 || now.Labels[labelID] != one || now.Labels["app"] != "x" ||
		string(engine.ServiceDocument(now.Spec).TaskTemplate()) != string(engine.ServiceDocument(before.Spec).TaskTemplate()) {
		t.Errorf("%s", now.Spec)
	}
	if r := w.whole(); w.report(one).Name != "dev-one" || w.report(one).Replicas != 1 || len(r.Swarm.Unmanaged) != 1 || r.Swarm.Unmanaged[0].Name != "dev-other" {
		w.until("only the other one is unmanaged", func() bool { r := w.whole(); return r.Swarm != nil && len(r.Swarm.Unmanaged) == 1 })
	}
	w.quiet("hush-hush")
	w.change(one, func(s *wanting, _ *definition) {
		n := 1
		s.Settled, s.Begun, s.Name, s.Replicas = true, true, "dev-one", &n
	})

	// The document has no variable to read, as nobody said which are secret.
	doc, _, err := w.l.InspectService(t.Context(), one)
	if err != nil || strings.Contains(string(doc), "hush") || !strings.Contains(string(doc), "PASSWORD=***") {
		t.Errorf("%v %s", err, doc)
	}

	w.change(one, func(s *wanting, _ *definition) { s.Wanted = control.WantedReleased })
	w.carriedOut()
	now = w.service("dev-one")
	for name := range now.Labels {
		if strings.HasPrefix(name, control.OwnLabels) {
			t.Errorf("it still has %s", name)
		}
	}
	if w.d.TasksStarted("dev-one") != 1 || w.report(one).ID != "" {
		t.Error("handing it back did something")
	}
	if other := w.service("dev-other"); len(other.Labels) != 1 || w.d.TasksStarted("dev-other") != 1 {
		t.Errorf("the other one was touched: %v", other.Labels)
	}
}

func TestATakeoverThatFails(t *testing.T) {
	w := newWorld(t)
	take := wanting{ID: one, Generation: 1, Operation: control.OperationTakeover, Wanted: control.WantedRunning, Consumer: "test", Application: "env:one"}
	w.ask(take)
	if r := w.gets(one, control.OutcomeFailed, 1); text(r.Reason) != control.ReasonNotFound {
		t.Errorf("%+v", r)
	}
	// While somebody updates it, it waits.
	w.foreign("dev-two", map[string]string{labelApplication: "env:two"}, nil)
	release := w.d.HoldTasks("dev-two")
	c := engine.New(w.d.Socket)
	live, _ := c.Service(t.Context(), "dev-two")
	doc, _ := live.Spec.WithForceUpdate(1)
	if _, err := c.UpdateService(t.Context(), live.ID, live.Version, doc, nil); err != nil {
		t.Fatal(err)
	}
	w.until("it is updated", func() bool { return w.service("dev-two").Update == "updating" })
	take.ID, take.Application = two, "env:two"
	w.ask(take)
	w.until("it waits", func() bool { return strings.Contains(text(w.report(two).Problem), "being updated") })
	release()
	w.gets(two, control.OutcomeHealthy, 1)
	if n := w.d.TasksStarted("dev-two"); n != 2 {
		t.Errorf("%d tasks", n)
	}
}

// Nothing without our label is touched, whatever the list says.
func TestForeignServices(t *testing.T) {
	w := newWorld(t)
	w.foreign("dev-one", nil, nil)
	w.foreign("dev-two", map[string]string{labelID: "99999999-0000-4000-8000-000000000001"}, nil)
	w.unchanged("names that others have", func() {
		w.ask(of(one, 1, "app:2"))
		if r := w.gets(one, control.OutcomeFailed, 1); text(r.Reason) != control.ReasonRefused || !strings.Contains(text(r.Problem), "take it over") {
			t.Errorf("%+v", r)
		}
		w.ask(of(two, 1, "app:2"))
		if r := w.gets(two, control.OutcomeFailed, 1); text(r.Reason) != control.ReasonRefused {
			t.Errorf("%+v", r)
		}
	})
	w.unchanged("their end", func() {
		for _, id := range []string{one, two} {
			s := w.want[id]
			s.Wanted = control.WantedEnded
			w.want[id] = s
		}
		w.removals = []control.Removal{{Kind: control.RemoveService, ID: "99999999-0000-4000-8000-000000000002"}}
		w.tell()
		w.carriedOut()
	})
	// An orphan is reported, and runs on: also with an empty list, as after a lost database.
	w.unchanged("no list has them", func() {
		w.want, w.removals = map[string]wanting{}, nil
		w.tell()
		w.until("the orphan is reported", func() bool { return w.report("99999999-0000-4000-8000-000000000001").State == control.StateRunning })
	})
	w.removals = []control.Removal{{Kind: control.RemoveService, ID: "99999999-0000-4000-8000-000000000001"}}
	w.tell()
	w.carriedOut()
	if w.there("dev-two") || !w.there("dev-one") {
		t.Error("the removal took the wrong one")
	}
}

// Of several managers only the one that the control service spoke to a moment ago does something.
func TestAManagerWithoutContact(t *testing.T) {
	w := newWorld(t)
	w.d.SetNode(enginetest.SwarmNode{ID: second, Role: "manager"})
	w.want[one] = of(one, 1, "app:1")
	w.revision++
	w.unchanged("no contact yet", func() {
		w.l.Take(w.list())
		w.until("it waits", func() bool { return strings.Contains(text(w.report(one).Problem), "other managers") })
	})
	if r := w.report(one); r.Generation != 0 || r.Result != nil {
		t.Errorf("it says that it had begun: %s", w.show())
	}
	w.contact()
	w.later(3 * time.Minute)
	w.unchanged("an old contact", func() { w.rests() })
	w.contact()
	w.later(20 * time.Second)
	w.gets(one, control.OutcomeHealthy, 1)
	w.settled(one)
	w.later(10 * time.Minute)
	w.unchanged("what is gone does not come back either", func() {
		w.d.RemoveService("dev-one")
		w.until("it is gone", func() bool { return w.report(one).State == control.StateGone })
		w.later(2 * time.Minute)
	})
	// The only one of its swarm needs nobody.
	w.d.SetNode(enginetest.SwarmNode{ID: second, Role: "worker"})
	w.later(2 * time.Minute)
	w.until("it is back", func() bool { return w.report(one).State == control.StateRunning })
}

// The agent ended after it had noted that it sends, and before Docker heard it. Or right after.
func TestACrashBetweenTheNoteAndTheUpdate(t *testing.T) {
	for name, heard := range map[string]bool{"Docker never got it": false, "Docker got it": true} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.runs(of(one, 1, "app:1"))
			w.stop()
			live, err := w.l.docker.Service(t.Context(), "dev-one")
			if err != nil {
				t.Fatal(err)
			}
			n := w.l.notes.get(one)
			n = n.lasting()
			n.Generation, n.Operation, n.Begun, n.Within = 2, control.OperationDeploy, w.Now().UTC(), 3*time.Minute
			n.Sending, n.Before = true, before{Service: live.ID, Version: live.Version}
			if err := w.l.notes.put(one, n); err != nil {
				t.Fatal(err)
			}
			if heard {
				w.d.Break("app:2")
				s := of(one, 2, "app:2")
				doc, _ := engine.ServiceSpec{Name: "dev-one", Image: "app:2", Labels: w.l.stamped(&situation{id: one, want: &s}, nil), Replicas: 1,
					Update: &engine.UpdateConfig{Parallelism: 1, FailureAction: engine.OnFailureRollback}}.Document()
				if _, err := w.l.docker.UpdateService(t.Context(), live.ID, live.Version, doc, nil); err != nil {
					t.Fatal(err)
				}
				w.until("it is rolled back", func() bool { return w.service("dev-one").Update == "rollback_completed" })
			}
			started := w.d.TasksStarted("dev-one")
			w.want[one] = of(one, 2, "app:2")
			w.revision++
			w.start()
			if heard {
				w.unchanged("it was tried", func() { w.gets(one, control.OutcomeRolledBack, 2) })
				return
			}
			w.gets(one, control.OutcomeHealthy, 2)
			if n := w.d.TasksStarted("dev-one") - started; n != 1 {
				t.Errorf("%d tasks", n)
			}
		})
	}
}

// What has begun is finished before a newer one.
func TestOneAfterTheOther(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	release := w.d.HoldTasks("dev-one")
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
	w.until("it is updated", func() bool { return w.service("dev-one").Update == "updating" })
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:1b" })
	w.rests2()
	if s := w.service("dev-one"); s.Labels[labelGeneration] != "2" || w.report(one).Generation != 2 {
		t.Errorf("it was overtaken: %s", w.show())
	}
	// Another one does not wait for it.
	w.ask(of(two, 1, "app:1"))
	w.gets(two, control.OutcomeHealthy, 1)
	release()
	w.gets(one, control.OutcomeHealthy, 3)
	if n := w.d.TasksStarted("dev-one"); n != 3 {
		t.Errorf("%d tasks", n)
	}
}

func TestAServiceThatIsGone(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	w.d.RemoveService("dev-one")
	w.until("it is back", func() bool { return w.there("dev-one") && w.report(one).State == control.StateRunning })
	if r := w.report(one); r.Result != nil || r.Generation != 1 {
		t.Errorf("%s", w.show())
	}
	// Without the registry the image of before does.
	w.d.FailPull("app:1", "unauthorized: authentication required")
	w.d.RemoveService("dev-one")
	w.until("it is back again", func() bool { return w.there("dev-one") && w.report(one).State == control.StateRunning })
	// Restart and scale do not make one that nobody knows to be good.
	w.next(one, control.OperationRestart, nil)
	w.gets(one, control.OutcomeHealthy, 2)
	w.change(one, func(s *wanting, _ *definition) { s.Settled = true })
	w.d.RemoveService("dev-one")
	w.until("it is gone", func() bool { return w.report(one).State == control.StateGone })
	w.next(one, control.OperationScale, nil)
	if r := w.gets(one, control.OutcomeFailed, 3); text(r.Reason) != control.ReasonNotFound {
		t.Errorf("%+v", r)
	}
}

func TestFailuresBeforeDocker(t *testing.T) {
	hush := "sealed-value"
	for name, c := range map[string]struct {
		do     func(w *world, s *wanting)
		reason string
		says   string
	}{
		"no such image":     {func(_ *world, s *wanting) { s.Definition.Image = "none:1" }, control.ReasonImageMissing, "none:1"},
		"a wrong login":     {func(w *world, _ *wanting) { w.d.FailPull("app:1", "unauthorized: authentication required") }, control.ReasonRegistryRefused, "unauthorized"},
		"no network":        {func(w *world, _ *wanting) { w.d.FailPull("app:1", "dial tcp: i/o timeout") }, control.ReasonPullFailed, "i/o timeout"},
		"a missing network": {func(_ *world, s *wanting) { s.Definition.Networks = []control.ServiceNetwork{{Name: "none-net"}} }, control.ReasonNotFound, "none-net"},
		"a key of before":   {func(w *world, _ *wanting) { w.openErr = containers.ErrOtherKey }, control.ReasonSecretsLost, "another key"},
		"nothing sealed":    {func(_ *world, s *wanting) { s.SecretNames = []string{"TOKEN"} }, control.ReasonSecretsLost, "not sealed"},
		"no content": {func(_ *world, s *wanting) {
			s.Definition.SecretFiles = []control.ServiceSecretFile{{Secret: "tls", Path: "x"}}
		}, control.ReasonSecretsLost, "tls"},
		"a name with a dot": {func(_ *world, s *wanting) { s.Name, s.Definition.Name = "dev.one", "dev.one" }, control.ReasonRefused, "name must be valid"},
		"a secret in an error": {func(w *world, _ *wanting) {
			w.secrets[one] = containers.ServiceSecrets{Secrets: containers.Secrets{Values: map[string]string{"TOKEN": hush}}}
			w.d.Fail("POST", "/services/create", http.StatusBadRequest, "bad variable TOKEN="+hush)
		}, control.ReasonRefused, "***"},
		"data on two nodes": {func(w *world, s *wanting) {
			w.d.SetNode(enginetest.SwarmNode{ID: second})
			w.rests()
			s.Definition.Volumes, s.DataNodes = []control.ServiceVolume{{Name: "data", Path: "/data"}}, []string{second, enginetest.LocalNode}
		}, control.ReasonRefused, "`node`"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			s := of(one, 1, "app:1")
			c.do(w, &s)
			w.ask(s)
			if r := w.gets(one, control.OutcomeFailed, 1); text(r.Reason) != c.reason || !strings.Contains(text(r.Problem), c.says) {
				t.Errorf("%s: %s", text(r.Reason), text(r.Problem))
			}
			if s, ok := w.d.Service(s.Name); ok {
				t.Errorf("there is a service: %s", s.Spec)
			}
			w.quiet(hush)
			if name == "no network" && !slices.Equal(w.waited(), pullPauses) {
				t.Errorf("it waited %v", w.waited())
			}
		})
	}
}

// Docker does not show a network of a swarm at once after it has made it.
func TestANetworkThatDockerShowsLate(t *testing.T) {
	for _, c := range []struct {
		looks   int
		outcome string
	}{{3, control.OutcomeHealthy}, {1000, control.OutcomeFailed}} {
		w := newWorld(t)
		w.d.ShowNetworksLate(c.looks)
		s := of(one, 1, "app:1")
		s.Definition.Networks = []control.ServiceNetwork{{Name: "new-net", Create: &control.ServiceNetworkCreate{Subnet: "172.16.32.0/24"}}}
		w.ask(s)
		if r := w.gets(one, c.outcome, 1); c.outcome == control.OutcomeFailed && text(r.Reason) != control.ReasonNotFound {
			t.Errorf("%d: %+v", c.looks, r)
		}
	}
}

// waited are the pauses between pulls.
func (w *world) waited() []time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(w.pauses), func(d time.Duration) bool { return !slices.Contains(pullPauses, d) })
}

// Nothing counts as gone while Docker or its swarm does not answer.
func TestTheSwarmIsAway(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	started := w.d.TasksStarted("dev-one")
	for name, c := range map[string]struct{ away, back func() }{
		"the swarm": {func() { w.d.SetSwarmAway(true) }, func() { w.d.SetSwarmAway(false) }},
		"Docker":    {func() { w.d.Crash() }, func() { w.d.Up() }},
	} {
		w.unchanged(name, func() {
			c.away()
			w.l.ask(2, true)
			w.until("the report has no swarm", func() bool { return w.whole().Swarm == nil })
			w.removals = []control.Removal{{Kind: control.RemoveService, ID: two}}
			w.tell()
			w.later(3 * time.Minute)
			w.rests2()
			if w.whole().Swarm != nil {
				t.Error("there is a swarm in the report")
			}
			c.back()
			w.later(time.Minute)
			w.until(name+" is back", func() bool { return w.report(one).State == control.StateRunning })
			w.carriedOut()
		})
	}
	if n := w.d.TasksStarted("dev-one"); n > started+1 { // the crash of Docker ended one
		t.Errorf("%d tasks more", n-started)
	}
}

func TestThisNodeIsNoManager(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	w.d.SetSwarm("worker")
	w.unchanged("a worker", func() {
		w.l.ask(2, true)
		w.until("it says so", func() bool { r := w.whole(); return r.Swarm == nil && r.Docker.Swarm == "worker" })
		w.next(one, control.OperationDeploy, nil)
	})
	if r := w.whole(); r.Docker.SwarmNodeID == nil || len(r.TaskContainers) != 1 || r.TaskContainers[0].State != "running" || r.TaskContainers[0].Health != "healthy" {
		t.Errorf("%s", w.show())
	}
	w.d.SetSwarm("none")
	w.l.ask(2, true)
	w.until("it is in none", func() bool { r := w.whole(); return r.Docker.Swarm == "none" })
	if r := w.whole(); r.Docker.SwarmNodeID != nil || r.VolumeNames == nil || len(r.VolumeNames) != 0 || r.ContainerNetworks == nil || len(r.ContainerNetworks) != 0 {
		t.Errorf("%s", w.show())
	}
}

func TestContainerNetworks(t *testing.T) {
	w := newWorld(t)
	c := engine.New(w.d.Socket)
	w.d.Load("app:1", enginetest.Image{})
	// Create overlay networks while manager, then switch this node to worker.
	netID, err := c.CreateNetwork(t.Context(), engine.NetworkSpec{Name: "manual-overlay", Driver: "overlay", Attachable: true})
	if err != nil {
		t.Fatal(err)
	}
	stoppedNetID, err := c.CreateNetwork(t.Context(), engine.NetworkSpec{Name: "stopped-overlay", Driver: "overlay", Attachable: true})
	if err != nil {
		t.Fatal(err)
	}
	w.d.SetSwarm("worker")
	w.l.ask(2, true)
	w.until("worker looked with empty non-nil containerNetworks", func() bool {
		r := w.whole()
		return r.Docker.Swarm == "worker" && r.ContainerNetworks != nil && len(r.ContainerNetworks) == 0
	})

	// Built-in modes are excluded; custom networks of created and stopped containers are reported, woken by Docker events.
	for _, mode := range []string{"bridge", "host", "none", "default"} {
		if _, _, err := c.Create(t.Context(), engine.Spec{Name: "builtin-" + mode, Image: "app:1", NetworkMode: mode}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := c.Create(t.Context(), engine.Spec{Name: "shared-ns", Image: "app:1", NetworkMode: "container:other"}); err != nil {
		t.Fatal(err)
	}
	createdID, _, err := c.Create(t.Context(), engine.Spec{Name: "never-started", Image: "app:1", NetworkMode: "manual-overlay"})
	if err != nil {
		t.Fatal(err)
	}
	stoppedID, _, err := c.Create(t.Context(), engine.Spec{Name: "ran-and-stopped", Image: "app:1", NetworkMode: "stopped-overlay"})
	if err != nil {
		t.Fatal(err)
	}

	// Event-driven wakeup on create without manual ask(2, true).
	w.until("both custom networks are reported on worker after create", func() bool {
		nets := w.whole().ContainerNetworks
		return slices.Contains(nets, "manual-overlay") && slices.Contains(nets, "stopped-overlay")
	})
	nets := w.whole().ContainerNetworks
	for _, excluded := range []string{"", "bridge", "host", "none", "default", "container:other"} {
		if slices.Contains(nets, excluded) {
			t.Errorf("excluded network %q reported in %q", excluded, nets)
		}
	}
	if slices.Contains(nets, netID) || slices.Contains(nets, stoppedNetID) {
		t.Errorf("expected no network IDs before start in %q (netID=%q stoppedNetID=%q)", nets, netID, stoppedNetID)
	}

	// Starting and stopping ran-and-stopped wakes the worker on start and populates its network ID.
	if _, err := c.Start(t.Context(), stoppedID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Stop(t.Context(), stoppedID, time.Second); err != nil {
		t.Fatal(err)
	}
	w.until("stopped network ID is reported on worker after start", func() bool {
		return slices.Contains(w.whole().ContainerNetworks, stoppedNetID)
	})
	nets = w.whole().ContainerNetworks
	for _, excluded := range []string{"", "bridge", "host", "none", "default", "container:other"} {
		if slices.Contains(nets, excluded) {
			t.Errorf("excluded network %q reported in %q", excluded, nets)
		}
	}
	if !slices.Contains(nets, "manual-overlay") || !slices.Contains(nets, "stopped-overlay") {
		t.Errorf("expected custom network names in %q", nets)
	}

	// Destroying both containers wakes the worker and clears ContainerNetworks back to non-nil empty [].
	if err := c.Remove(t.Context(), createdID, engine.Removal{}); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(t.Context(), stoppedID, engine.Removal{}); err != nil {
		t.Fatal(err)
	}
	w.until("containerNetworks cleared after destroy", func() bool {
		r := w.whole()
		return r.ContainerNetworks != nil && len(r.ContainerNetworks) == 0
	})
}

func TestTheReport(t *testing.T) {
	w := newWorld(t)
	c := engine.New(w.d.Socket)
	for _, name := range []string{"data", strings.Repeat("ab", 32)} {
		if _, err := c.CreateVolume(t.Context(), name, nil); err != nil {
			t.Fatal(err)
		}
	}
	w.runs(of(one, 1, "app:1"))
	// One of the other loop, which says that it is a task.
	if _, _, err := c.Create(t.Context(), engine.Spec{Name: "nodes-x", Image: "app:1", Labels: map[string]string{labelID: two, engine.LabelTaskID: "x"}}); err != nil {
		t.Fatal(err)
	}
	task := w.d.Tasks("dev-one")[0]
	w.d.ExitTask(task.ID, 3)
	w.until("the end of a container is reported", func() bool {
		r := w.whole()
		i := slices.IndexFunc(r.TaskContainers, func(c control.TaskContainer) bool { return c.Task == task.ID })
		return i >= 0 && r.TaskContainers[i].ExitCode != nil && *r.TaskContainers[i].ExitCode == 3
	})
	w.l.ask(2, true)
	w.until("the volume is there", func() bool { return slices.Equal(w.whole().VolumeNames, []string{"data"}) })
	w.until("the next task is there", func() bool { return len(w.whole().TaskContainers) == 2 })
	r := w.whole()
	if slices.ContainsFunc(r.TaskContainers, func(c control.TaskContainer) bool { return c.Task == "x" }) {
		t.Errorf("%s", w.show())
	}
	s := r.Swarm
	if s.ID != enginetest.SwarmID || s.Managers != 1 || len(s.Nodes) != 1 || s.Nodes[0].State != "ready" || !slices.Equal(s.UpstreamDNS, []string{"192.0.2.53"}) {
		t.Errorf("%s", w.show())
	}
	w.until("the task that failed is shown", func() bool { return len(w.report(one).Tasks) == 2 })
}

// A pull can last. What runs is reported all the same, and an end does not wait for it.
func TestALongPull(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	release := w.d.HoldPull("app:2")
	defer release()
	w.ask(of(two, 1, "app:2"))
	w.until("it pulls", func() bool {
		r := w.report(two)
		return r.State == control.StatePulling && r.Generation == 1 && r.Result.Outcome == control.OutcomePending && w.report(one).State == control.StateRunning
	})
	w.change(two, func(s *wanting, _ *definition) { s.Wanted = control.WantedEnded })
	w.carriedOut()
	if w.there("dev-two") {
		t.Error("it was made")
	}
}

// Docker does not take the first try, as somebody changed the service meanwhile. The answer to the second gets lost.
func TestAnUpdateOutOfSequence(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	w.d.Fail("POST", "/services/", http.StatusInternalServerError, "rpc error: code = Unknown desc = update out of sequence")
	w.d.Fail("POST", "/services/", http.StatusServiceUnavailable, "no leader")
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
	w.until("it waits for the swarm", func() bool {
		return strings.Contains(text(w.report(one).Problem), "does not answer") && len(w.writes()) == 3
	})
	w.later(time.Minute)
	w.gets(one, control.OutcomeHealthy, 2)
	if n := w.d.TasksStarted("dev-one"); n != 2 {
		t.Errorf("%d tasks", n)
	}
}

// A generation of Docker that is newer than the list, as after a restored backup, is left alone.
func TestANewerGeneration(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 5, "app:1"))
	w.unchanged("a list of before", func() {
		w.ask(of(one, 3, "app:2"))
		w.until("it says so", func() bool {
			r := w.report(one)
			return r.Generation == 5 && strings.Contains(text(r.Problem), "newer")
		})
	})
	s := of(one, 6, "app:2")
	s.Definition.Swarm = "another"
	w.unchanged("a definition for another swarm", func() {
		w.ask(s)
		w.until("it says so", func() bool { return strings.Contains(text(w.report(one).Problem), "for the swarm another") })
	})
}

// Notes that are damaged are lost, and ones that cannot be read stop everything.
func TestTheNotes(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	next := w.l.notes.get(one)
	next.Unlisted = w.Now().Add(-notesKept - time.Hour)
	if err := w.l.notes.put(two, next); err != nil {
		t.Fatal(err)
	}
	w.rests()
	if n := w.l.notes.get(two); n.Generation != 0 {
		t.Error("an old note is kept")
	}
	raw, _ := json.Marshal(w.l.notes.get(one))
	if strings.Contains(string(raw), "info") {
		t.Errorf("%s", raw)
	}
	if err := errors.Join(w.l.notes.put(one, note{Leaving: []string{"x"}})); err != nil || !slices.Equal(w.l.notes.leaving(), []string{one}) {
		t.Error(err)
	}
}

// Another manager began it, and this one has the work now: it says what becomes of it, and begins nothing.
func TestWhatAnotherManagerBegan(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	w.later(time.Minute) // the old task has run for long
	w.d.Break("app:2", "no good")
	tasks, back := w.d.HoldTasks("dev-one"), w.d.HoldRollback("dev-one")
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
	w.until("it is updated", func() bool { return w.service("dev-one").Update == "updating" })
	other := func() {
		w.stop()
		w.loseNotes()
		s := w.want[one]
		s.Begun = true
		w.want[one] = s
		w.start()
	}
	w.unchanged("the next managers", func() {
		other()
		w.until("it is adopted", func() bool {
			r := w.report(one)
			return r.State == control.StateUpdating && r.Generation == 2 && r.Result != nil
		})
		tasks()
		w.until("it is rolling back", func() bool { return w.report(one).State == control.StateRollingBack })
		other()
		w.until("it is adopted again", func() bool {
			r := w.report(one)
			return r.State == control.StateRollingBack && r.Generation == 2 && r.Result != nil && r.Result.Outcome == control.OutcomePending
		})
		back()
		r := w.gets(one, control.OutcomeRolledBack, 2)
		if len(r.FailedTasks) != 1 || !strings.Contains(text(r.FailedTasks[0].Log), "no good") {
			t.Errorf("%+v", r)
		}
	})
}

// Notes that nobody can read are no reason to try something twice, and damaged ones are lost.
func TestNotesThatCannotBeRead(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	w.stop()
	file := filepath.Join(w.dir, "services.state")
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(file)
	_ = os.Symlink("elsewhere", file) // which is never followed
	w.start()
	w.unchanged("no notes", func() {
		w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
		w.until("the log says so", func() bool { return strings.Contains(w.log.String(), "cannot be read: nothing is done") })
		if w.whole().Swarm != nil {
			t.Error("it reports services, and knows nothing of what was begun")
		}
	})
	_ = os.Remove(file)
	_ = os.Mkdir(file, 0o700)
	w.unchanged("no notes can be written", func() {
		w.later(time.Minute)
		w.until("it says so", func() bool { return strings.Contains(text(w.report(one).Problem), "cannot be noted") })
	})
	w.stop()
	_ = os.Remove(file)
	_ = os.WriteFile(file, raw[:len(raw)/2], 0o600)
	w.start()
	w.later(time.Minute)
	w.gets(one, control.OutcomeHealthy, 2)
	if _, err := os.Stat(file + ".damaged"); err != nil {
		t.Error(err)
	}
}

// An end does not wait for the verdict on what is under way.
func TestTheEndOfWhatIsUnderWay(t *testing.T) {
	w := newWorld(t)
	defer w.d.HoldTasks("dev-one")()
	w.ask(of(one, 1, "app:1"))
	w.until("it is there", func() bool { return w.there("dev-one") })
	w.change(one, func(s *wanting, _ *definition) { s.Wanted = control.WantedEnded })
	w.carriedOut()
	if w.there("dev-one") {
		t.Error("it is still there")
	}
}

// Docker may write the template of a task in another way than that of its service. When Swarm says that it is done, that is no reason to call a good version a bad one.
func TestWhatSwarmSaysIsDone(t *testing.T) {
	earlier, now := time.Now().Add(-time.Hour), time.Now()
	task := engine.Task{ID: "t1", State: engine.TaskRunning, DesiredState: "running", Spec: []byte(`{"ContainerSpec":{"Image":"written otherwise"}}`)}
	starting := task
	starting.State = "starting"
	update := func(state string, at time.Time) *engine.UpdateStatus {
		return &engine.UpdateStatus{State: state, StartedAt: at}
	}
	updated := note{Operation: control.OperationDeploy, Before: before{Service: "s", Started: earlier}}
	created := note{Operation: control.OperationDeploy}
	adopted := note{Operation: control.OperationDeploy, Adopted: true}
	for name, c := range map[string]struct {
		note     note
		update   *engine.UpdateStatus
		tasks    []engine.Task
		replicas uint64
		done     bool
	}{
		"updated":                        {updated, update(engine.UpdateCompleted, now), []engine.Task{task}, 1, true},
		"the update of before":           {updated, update(engine.UpdateCompleted, earlier), []engine.Task{task}, 1, false},
		"no update yet":                  {updated, nil, []engine.Task{task}, 1, false},
		"still at it":                    {updated, update(engine.UpdateUpdating, now), []engine.Task{task}, 1, false},
		"rolled back":                    {updated, update(engine.UpdateRollbackCompleted, now), []engine.Task{task}, 1, false},
		"one is starting":                {updated, update(engine.UpdateCompleted, now), []engine.Task{task, starting}, 1, false},
		"too few":                        {updated, update(engine.UpdateCompleted, now), []engine.Task{task}, 2, false},
		"new":                            {created, nil, []engine.Task{task}, 1, true},
		"new and starting":               {created, nil, []engine.Task{starting}, 1, false},
		"nobody knows whether it is new": {adopted, nil, []engine.Task{task}, 1, false},
	} {
		s := &situation{note: c.note, tasks: c.tasks, live: &engine.Service{Replicated: true, Replicas: c.replicas, Update: c.update}}
		if got := (&Loop{}).done(s); got != c.done {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// The same holds for a rollback that Swarm has completed. When it says anything else, only the templates tell the versions apart.
func TestWhatSwarmSaysCameBack(t *testing.T) {
	now := time.Now()
	task := engine.Task{ID: "t1", State: engine.TaskRunning, DesiredState: "running", At: now.Add(-time.Minute), Spec: []byte(`{"ContainerSpec":{"Image":"written otherwise"}}`)}
	starting, young, ended := task, task, task
	starting.State, young.At = "starting", now.Add(-time.Second)
	ended.State, ended.DesiredState = engine.TaskFailed, "shutdown"
	for name, c := range map[string]struct {
		update   string
		tasks    []engine.Task
		replicas uint64
		came     bool
	}{
		"completed":            {engine.UpdateRollbackCompleted, []engine.Task{ended, task}, 1, true},
		"one is starting":      {engine.UpdateRollbackCompleted, []engine.Task{task, starting}, 1, false},
		"one runs since now":   {engine.UpdateRollbackCompleted, []engine.Task{task, young}, 2, false},
		"too few":              {engine.UpdateRollbackCompleted, []engine.Task{task}, 2, false},
		"no task yet":          {engine.UpdateRollbackCompleted, []engine.Task{ended}, 1, false},
		"none is wanted":       {engine.UpdateRollbackCompleted, []engine.Task{ended}, 0, true},
		"paused":               {engine.UpdateRollbackPaused, []engine.Task{task}, 1, false},
		"Swarm says nothing":   {"", []engine.Task{task}, 1, false},
		"nothing, none wanted": {"", nil, 0, true},
	} {
		s := &situation{note: note{Monitor: 5 * time.Second}, tasks: c.tasks, live: &engine.Service{Replicated: true, Replicas: c.replicas, Spec: engine.ServiceDocument(`{"TaskTemplate":{"ContainerSpec":{"Image":"app:1"}}}`)}}
		if c.update != "" {
			s.live.Update = &engine.UpdateStatus{State: c.update}
		}
		if got := (&Loop{}).cameBack(s, now); got != c.came {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// A node that has just become a manager says so at once, not after the next minute.
func TestALookIsAskedFor(t *testing.T) {
	w := silence(t)
	w.d.SetSwarm("none")
	w.start()
	w.until("it is in no swarm", func() bool { return w.whole().Docker.Swarm == "none" })
	w.d.SetSwarm("manager")
	w.l.Look()
	w.until("it is a manager", func() bool { return w.whole().Docker.Swarm == "manager" })
}

// Each task reports the deployment from its container label, even when two deployments share the same image.
func TestTaskReportsDeployment(t *testing.T) {
	w := newWorld(t)

	// Without the deployment label, Deployment is nil.
	w.runs(of(one, 1, "app:1"))
	r := w.report(one)
	if len(r.Tasks) != 1 || r.Tasks[0].Deployment != nil {
		t.Fatalf("expected nil deployment when label is absent, got %+v", r.Tasks)
	}

	// Empty deployment label also reports nil.
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) {
		d.ContainerLabels = map[string]string{labelDeployment: ""}
	})
	w.gets(one, control.OutcomeHealthy, 2)
	w.settled(one)
	r = w.report(one)
	if len(r.Tasks) != 1 || r.Tasks[0].Deployment != nil {
		t.Fatalf("expected nil deployment when label is empty, got %+v", r.Tasks)
	}

	// Deployment 1 with app:1.
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) {
		d.Image = "app:1"
		d.Update.Order = engine.StartFirst
		d.ContainerLabels = map[string]string{labelDeployment: "dep-1"}
	})
	w.gets(one, control.OutcomeHealthy, 3)
	w.settled(one)
	r = w.report(one)
	if len(r.Tasks) != 1 || text(r.Tasks[0].Deployment) != "dep-1" || r.Tasks[0].Image != "app:1" {
		t.Fatalf("expected dep-1 on app:1, got %+v", r.Tasks)
	}

	// Deployment 2 with the SAME image app:1, held during start-first update so both tasks appear simultaneously.
	release := w.d.HoldTasks("dev-one")
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) {
		d.Image = "app:1"
		d.Update.Order = engine.StartFirst
		d.ContainerLabels = map[string]string{labelDeployment: "dep-2"}
	})
	w.until("both deployments reported on the same image", func() bool {
		tasks := w.report(one).Tasks
		if len(tasks) < 2 {
			return false
		}
		var saw1, saw2 bool
		for _, task := range tasks {
			if task.Image != "app:1" {
				return false
			}
			switch text(task.Deployment) {
			case "dep-1":
				saw1 = true
			case "dep-2":
				saw2 = true
			}
		}
		return saw1 && saw2
	})
	release()
	w.gets(one, control.OutcomeHealthy, 4)
	w.settled(one)
	r = w.report(one)
	if len(r.Tasks) != 1 || text(r.Tasks[0].Deployment) != "dep-2" || r.Tasks[0].Image != "app:1" {
		t.Fatalf("expected dep-2 after update, got %+v", r.Tasks)
	}
}
