package runner

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

// ran is a world in which a container of this policy has run for an hour.
func ran(t *testing.T, policy string) *world {
	t.Helper()
	w := newWorld(t)
	c := wanted(one, 1)
	c.Spec.Restart.Policy = policy
	w.ask(c)
	w.reaches(one, control.StateRunning, 1)
	w.rests()
	w.later(time.Hour)
	return w
}

// goesDown are the ways in which a machine or its Docker ends and comes back.
var goesDown = map[string]func(w *world){
	// The unit of the agent ends before Docker does, so it sees nothing of it.
	"clean reboot":   func(w *world) { w.stop(); w.d.Shutdown(); w.later(time.Minute); w.d.Up(); w.start() },
	"power loss":     func(w *world) { w.d.Crash(); w.stop(); w.later(time.Minute); w.d.Up(); w.start() },
	"daemon restart": func(w *world) { w.d.Shutdown(); w.later(5 * time.Second); w.d.Up() },
	"daemon crash":   func(w *world) { w.d.Reboot() },
}

func TestTheMachineGoesDown(t *testing.T) {
	for how, down := range goesDown {
		for _, policy := range []string{"no", "on-failure", "unless-stopped", "always"} {
			t.Run(how+"/"+policy, func(t *testing.T) {
				t.Parallel()
				w := ran(t, policy)
				before := w.container(one)
				for range 2 {
					down(w)
					w.later(lookEvery)
					w.rests()
					w.reaches(one, control.StateRunning, 1)
				}
				if now := w.container(one); now.ID != before.ID || !now.State.StartedAt.After(before.State.StartedAt) {
					t.Errorf("%+v", now)
				}
				if w.count("POST /containers/create") != 1 {
					t.Error("it was made again")
				}
			})
		}
	}
}

// What ended by itself before stays ended. Docker's own policies are not in this: always starts it again.
func TestItEndedBefore(t *testing.T) {
	for how, down := range goesDown {
		for _, code := range []int{0, 3, 255} {
			t.Run(how, func(t *testing.T) {
				t.Parallel()
				w := ran(t, "no")
				w.d.Exit(named(one), code)
				w.reaches(one, control.StateExited, 1)
				if r := w.report(one); *r.ExitCode != code || r.FinishedAt == nil || r.StartedAt == nil {
					t.Errorf("%+v", r)
				}
				w.later(ownAfter)
				w.until("it is noted", func() bool { return w.r.notes.get(one).Exit.Container != "" })
				starts := w.starts()
				down(w)
				w.later(lookEvery)
				w.rests()
				w.reaches(one, control.StateExited, 1)
				if w.starts() != starts {
					t.Error("it was started again")
				}
			})
		}
	}
}

// Shortly before, nobody can tell: that counts as the machine, once.
func TestItEndedJustBefore(t *testing.T) {
	w := ran(t, "no")
	w.d.Exit(named(one), 0)
	w.reaches(one, control.StateExited, 1)
	w.later(10 * time.Second)
	w.rests()
	starts := w.starts()
	w.d.Restart()
	w.later(lookEvery)
	w.until("it is started again", func() bool { return w.starts() == starts+1 })
	w.reaches(one, control.StateRunning, 1)
	// Now it ends at once each time, and is not started for ever.
	w.d.Exit(named(one), 1)
	w.reaches(one, control.StateExited, 1)
	for range 3 {
		w.later(20 * time.Second)
		w.rests()
	}
	if w.starts() != starts+1 || w.report(one).State != control.StateExited {
		t.Errorf("%d starts", w.starts()-starts)
	}
}

// A clock that was set back must not lead to a start after each end.
func TestTheClockWasSetBack(t *testing.T) {
	w := ran(t, "no")
	w.mu.Lock()
	future := time.Now().Add(1000 * time.Hour)
	w.daemon = func() time.Time { return future }
	w.mu.Unlock()
	w.rests()
	w.d.Exit(named(one), 0) // it runs under this daemon, as with live-restore: its own end
	w.reaches(one, control.StateExited, 1)
	w.stop()
	w.start() // and now nobody knows that
	starts := w.starts()
	w.until("it is started", func() bool { return w.starts() == starts+1 })
	w.reaches(one, control.StateRunning, 1)
	w.rests()
	w.stop()
	w.d.Exit(named(one), 0)
	w.start()
	w.reaches(one, control.StateExited, 1)
	w.rests()
	if w.starts() != starts+1 {
		t.Error("round and round")
	}
}

func TestStoppedStaysStopped(t *testing.T) {
	for how, down := range goesDown {
		t.Run(how, func(t *testing.T) {
			t.Parallel()
			w := ran(t, "always")
			w.change(one, func(c *control.WantedContainer) { c.Wanted = control.WantedStopped })
			w.reaches(one, control.StateStopped, 1)
			w.rests()
			first := w.container(one).State.StartedAt
			down(w)
			w.until("Docker has started it by itself", func() bool { return w.container(one).State.StartedAt.After(first) })
			w.later(lookEvery)
			w.until("it is stopped again", func() bool { return !w.container(one).State.Running })
			w.reaches(one, control.StateStopped, 1)
		})
	}
}

// Docker carries out the restart policy, and the loop does not come between.
func TestThePolicyOfDocker(t *testing.T) {
	w := newWorld(t, enginetest.WithRestartDelay(30*time.Millisecond))
	c := wanted(one, 1)
	c.Spec.Restart = control.RestartPolicy{Policy: "on-failure", MaximumRetries: 1}
	w.ask(c)
	w.reaches(one, control.StateRunning, 1)
	starts := w.starts()
	w.d.Exit(named(one), 1)
	w.reaches(one, control.StateRestarting, 1)
	w.reaches(one, control.StateRunning, 1)
	w.d.Exit(named(one), 1)
	w.reaches(one, control.StateExited, 1)
	if w.starts() != starts {
		t.Error("the loop started it")
	}
}

func TestOutOfMemoryAndHealth(t *testing.T) {
	w := newWorld(t)
	w.d.Load("health:1", enginetest.Image{HealthCheck: true})
	c := wanted(one, 1)
	c.Spec.Image = "health:1"
	w.ask(c)
	w.until("the check begins", func() bool { return w.report(one).Health == "starting" })
	w.d.SetHealth(named(one), "healthy")
	w.until("it is healthy", func() bool { return w.report(one).Health == "healthy" })
	w.d.OutOfMemory(named(one))
	w.reaches(one, control.StateExited, 1)
	if r := w.report(one); !r.OutOfMemory || *r.ExitCode != 137 || r.Health != "none" || r.MemoryUsedBytes != nil {
		t.Errorf("%+v", r)
	}
}

// The first report after a boot must not tell of ends that the loop is about to undo.
func TestTheFirstReport(t *testing.T) {
	w := ran(t, "no")
	w.stop()
	w.d.Reboot()
	w.start()
	var states []string
	w.until("it runs", func() bool {
		r, ok := w.r.Report()
		if ok {
			if len(r.Containers) != 1 {
				t.Fatalf("a report without the container: %s", show(r))
			}
			states = append(states, r.Containers[0].State)
		}
		return ok && r.Containers[0].State == control.StateRunning
	})
	for _, s := range states {
		if s != control.StateStarting && s != control.StateRunning {
			t.Errorf("it was reported as %s", s)
		}
	}
}

// A list that arrives while a pre-list worker is still inspecting a stopped container must not let that stale worker
// mark the container tried or report it as exited, whether the worker finishes before or after the list settles.
func TestTakeDuringPreListInspect(t *testing.T) {
	setup := func(t *testing.T) (*world, *control.WantedList, string) {
		t.Helper()
		w := ran(t, "no")
		w.ask(wanted(two, 1))
		w.reaches(two, control.StateRunning, 1)
		w.change(two, func(c *control.WantedContainer) { c.Wanted = control.WantedStopped })
		w.reaches(two, control.StateStopped, 1)
		w.rests()
		w.stop()
		list := w.list()
		w.revision = 0 // start without a list, as when the agent connects to the service afterwards
		return w, list, "/containers/" + w.container(two).ID + "/json"
	}

	assertFirstReport := func(t *testing.T, w *world) {
		t.Helper()
		var got control.ContainersReport
		w.until("the first report after Take arrives", func() bool {
			r, ok := w.r.Report()
			if !ok {
				return false
			}
			for _, c := range r.Containers {
				if c.ID == two && c.State == control.StateExited {
					t.Fatalf("stopped container reported as exited: %s", show(r))
				}
			}
			got = r
			return true
		})
		states := map[string]string{}
		for _, c := range got.Containers {
			states[c.ID] = c.State
		}
		if states[one] != control.StateRunning || states[two] != control.StateStopped {
			t.Fatalf("first report after Take: %s", show(got))
		}
	}

	t.Run("before settling", func(t *testing.T) {
		t.Parallel()
		w, list, inspectTwo := setup(t)
		taken := make(chan struct{})
		releaseLook := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseLook) }) }
		t.Cleanup(release)

		w.d.Meanwhile("GET", inspectTwo, func() {
			w.d.Meanwhile("GET", "/volumes", func() { <-releaseLook })
			w.r.Take(list)
			close(taken)
		})
		w.start()
		<-taken

		// Let the pre-list worker finish publish/rests while the list has not settled yet.
		w.until("the pre-list worker finishes", func() bool {
			w.r.mu.Lock()
			defer w.r.mu.Unlock()
			it := w.r.items[two]
			return it == nil || !it.busy
		})
		w.r.mu.Lock()
		settled := w.r.settled
		it := w.r.items[two]
		tried := it != nil && it.tried
		w.r.mu.Unlock()
		if settled {
			t.Fatal("the list settled before the look was released")
		}
		if tried {
			t.Fatal("the pre-list worker marked the container tried after Take")
		}

		// Hold the post-settle inspect of two until one has finished, verifying Report stays not-ok until two settles.
		checked := make(chan struct{})
		var holdStage3 func()
		holdStage3 = func() {
			w.r.mu.Lock()
			s := w.r.settled
			w.r.mu.Unlock()
			if !s {
				w.d.Meanwhile("GET", inspectTwo, holdStage3)
				return
			}
			w.until("one finishes after settling", func() bool {
				w.r.mu.Lock()
				defer w.r.mu.Unlock()
				return w.r.items[one] != nil && w.r.items[one].tried && !w.r.items[one].busy
			})
			if r, ok := w.r.Report(); ok {
				t.Errorf("report became ready before two was inspected after settling: %s", show(r))
			}
			close(checked)
		}
		w.d.Meanwhile("GET", inspectTwo, holdStage3)
		release()
		<-checked
		assertFirstReport(t, w)
	})

	t.Run("after settling", func(t *testing.T) {
		t.Parallel()
		w, list, inspectTwo := setup(t)
		checked := make(chan struct{})
		w.d.Meanwhile("GET", inspectTwo, func() {
			w.r.Take(list)
			w.until("the list settles and one finishes", func() bool {
				w.r.mu.Lock()
				defer w.r.mu.Unlock()
				return w.r.settled && w.r.items[one] != nil && w.r.items[one].tried && !w.r.items[one].busy
			})
			if r, ok := w.r.Report(); ok {
				t.Errorf("report became ready while two was still in pre-list inspect: %s", show(r))
			}
			w.d.Meanwhile("GET", inspectTwo, func() {
				if r, ok := w.r.Report(); ok {
					t.Errorf("stale pre-list publish made report ready: %s", show(r))
				}
				close(checked)
			})
		})
		w.start()
		<-checked
		assertFirstReport(t, w)
	})

	t.Run("failing before settling", func(t *testing.T) {
		t.Parallel()
		w, list, inspectTwo := setup(t)
		taken := make(chan struct{})
		w.d.Meanwhile("GET", inspectTwo, func() {
			w.r.Take(list)
			close(taken)
		})
		w.d.Fail("GET", inspectTwo, 500, "transient")
		w.start()
		<-taken
		assertFirstReport(t, w)
		if p := problem(w.report(two)); p != "" {
			t.Errorf("stale trouble remained: %s", p)
		}
	})

	blockNotes := func(t *testing.T, w *world) func() {
		t.Helper()
		_ = os.Remove(filepath.Join(w.dir, "containers.state"))
		blocked := filepath.Join(w.dir, "containers.state.tmp")
		if err := os.MkdirAll(filepath.Join(blocked, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
		return func() { _ = os.RemoveAll(blocked) }
	}

	assertNoNotesFirstReport := func(t *testing.T, w *world) {
		t.Helper()
		var got control.ContainersReport
		w.until("the first report without notes arrives", func() bool {
			r, ok := w.r.Report()
			if !ok {
				return false
			}
			got = r
			return true
		})
		states := map[string]string{}
		for _, c := range got.Containers {
			states[c.ID] = c.State
		}
		if states[one] != control.StateRunning || states[two] != control.StateExited {
			t.Fatalf("first report without notes: %s", show(got))
		}
	}

	t.Run("before notes fail", func(t *testing.T) {
		t.Parallel()
		w, list, inspectTwo := setup(t)
		unblock := blockNotes(t, w)
		t.Cleanup(unblock)
		taken := make(chan struct{})
		releaseLook := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseLook) }) }
		t.Cleanup(release)

		w.d.Meanwhile("GET", inspectTwo, func() {
			w.d.Meanwhile("GET", "/volumes", func() { <-releaseLook })
			w.r.Take(list)
			close(taken)
		})
		w.start()
		<-taken

		// Let the pre-list worker finish publish/rests in stage 1 (list there, notes not ready).
		w.until("the pre-list worker finishes", func() bool {
			w.r.mu.Lock()
			defer w.r.mu.Unlock()
			it := w.r.items[two]
			return it == nil || !it.busy
		})
		w.r.mu.Lock()
		stage := w.r.stage()
		it := w.r.items[two]
		tried := it != nil && it.tried
		w.r.mu.Unlock()
		if stage != 1 {
			t.Fatalf("stage = %d, want 1", stage)
		}
		if tried {
			t.Fatal("the pre-list worker marked the container tried after Take")
		}

		release()
		assertNoNotesFirstReport(t, w)

		// Once notes can be written again, settling updates two to stopped.
		unblock()
		w.r.ask(false)
		w.reaches(two, control.StateStopped, 1)
	})

	t.Run("after notes fail", func(t *testing.T) {
		t.Parallel()
		w, list, inspectTwo := setup(t)
		unblock := blockNotes(t, w)
		t.Cleanup(unblock)
		checked := make(chan struct{})
		w.d.Meanwhile("GET", inspectTwo, func() {
			w.r.Take(list)
			w.until("notes fail and one finishes", func() bool {
				w.r.mu.Lock()
				defer w.r.mu.Unlock()
				return w.r.noNotes && !w.r.settled && w.r.items[one] != nil && w.r.items[one].tried && !w.r.items[one].busy
			})
			if r, ok := w.r.Report(); ok {
				t.Errorf("report became ready while two was still in pre-list inspect: %s", show(r))
			}
			w.d.Meanwhile("GET", inspectTwo, func() {
				if r, ok := w.r.Report(); ok {
					t.Errorf("stale pre-list publish made report ready: %s", show(r))
				}
				close(checked)
			})
		})
		w.start()
		<-checked
		assertNoNotesFirstReport(t, w)
	})

	t.Run("paused before notes fail", func(t *testing.T) {
		t.Parallel()
		w, list, inspectTwo := setup(t)
		unblock := blockNotes(t, w)
		t.Cleanup(unblock)
		w.d.Fail("GET", inspectTwo, 500, "transient")
		w.start()
		var again time.Time
		w.until("two pauses after a pre-list failure", func() bool {
			w.r.mu.Lock()
			defer w.r.mu.Unlock()
			it := w.r.items[two]
			if it == nil || !it.failing || it.busy {
				return false
			}
			again = it.again
			return true
		})
		w.r.Take(list)
		assertNoNotesFirstReport(t, w)
		if !w.Now().Before(again) {
			t.Error("entering noNotes waited for the end of the pause")
		}
		if p := problem(w.report(two)); p != "" {
			t.Errorf("stale trouble remained: %s", p)
		}
	})
}

// Lists that come during the look for the first one, and change no container, get a look at once: that look was not for them,
// and until there is one for the newest list nothing is reported. One look is enough for all of them.
func TestListsDuringTheFirstLook(t *testing.T) {
	w := newWorld(t)
	w.until("it follows the events", func() bool { w.r.mu.Lock(); defer w.r.mu.Unlock(); return w.r.listening })
	w.rests()
	if _, ok := w.r.Report(); !ok {
		t.Fatal("no report without a list")
	}
	looks := func() int { return w.count("GET /containers/json") }
	before := looks()
	var once sync.Once
	w.mu.Lock()
	w.daemon = func() time.Time { // the look asks for it when it has read the list
		once.Do(func() {
			for range 3 {
				w.tell()
			}
		})
		return w.d.StartedAt()
	}
	w.mu.Unlock()
	w.r.Take(w.list()) // of revision 0: this node never had a container
	w.until("there is a report again", func() bool { r, ok := w.r.Report(); return ok && r.Revision == 3 })
	if n := looks() - before; n != 2 {
		t.Errorf("%d looks", n)
	}

	// From here on such a list needs none.
	w.tell()
	w.rests() // which looks once
	if n := looks() - before; n != 3 || w.applied() != w.revision {
		t.Errorf("%d looks, revision %d of %d", n, w.applied(), w.revision)
	}
}

func TestLostNotes(t *testing.T) {
	for name, content := range map[string]string{"damaged": `{"version":1,"conta`, "another version": `{"version":9,"containers":{}}`, "none": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := ran(t, "no")
			w.ask(wanted(two, 1))
			w.reaches(two, control.StateRunning, 1)
			const three = "11111111-0000-4000-8000-000000000003"
			w.ask(wanted(three, 1))
			w.reaches(three, control.StateRunning, 1)
			w.d.Exit(named(one), 0)
			w.reaches(one, control.StateExited, 1)
			w.d.Vanish(named(three))
			w.reaches(three, control.StateGone, 1)
			w.stop()
			file := filepath.Join(w.dir, "containers.state")
			_ = os.Remove(file)
			if content != "" {
				_ = os.WriteFile(file, []byte(content), 0o600)
			}
			w.later(time.Hour)
			w.d.Reboot() // two ran until then: Docker saw its end only after its start
			starts := w.starts()
			w.start()
			w.reaches(two, control.StateRunning, 1)
			w.reaches(one, control.StateExited, 1)
			w.rests()
			if w.starts() != starts+1 && content != "" {
				t.Errorf("%d starts", w.starts()-starts)
			}
			if content != "" {
				w.reaches(three, control.StateGone, 1)
				if !strings.Contains(problem(w.report(three)), "lost its notes") {
					t.Errorf("%+v", w.report(three))
				}
				if _, err := os.Stat(file + ".damaged"); err != nil {
					t.Error(err)
				}
			}
			// From here on it is as always.
			w.later(time.Hour)
			w.d.Restart()
			w.later(lookEvery)
			w.reaches(two, control.StateRunning, 1)
			w.reaches(one, control.StateExited, 1)
			w.ask(wanted("11111111-0000-4000-8000-000000000004", 1))
			w.reaches("11111111-0000-4000-8000-000000000004", control.StateRunning, 1)
		})
	}
}

// Notes that cannot be written: nothing starts, and it goes on when they can.
func TestNotesThatCannotBeWritten(t *testing.T) {
	w := newWorld(t)
	w.ask(wanted(two, 1))
	w.reaches(two, control.StateRunning, 1)
	w.rests()
	starts := w.starts()
	blocked := filepath.Join(w.dir, "containers.state.tmp")
	_ = os.MkdirAll(filepath.Join(blocked, "x"), 0o700)
	w.ask(wanted(one, 1))
	w.until("it says why it waits", func() bool { return problem(w.report(one)) != "" })
	if w.starts() != starts || w.report(two).State != control.StateRunning {
		t.Error("it was started without a note")
	}
	_ = os.RemoveAll(blocked)
	w.later(tryAgain)
	w.reaches(one, control.StateRunning, 1)
	_ = os.Remove(filepath.Join(w.dir, "containers.state"))
	_ = os.Mkdir(filepath.Join(w.dir, "containers.state"), 0o700)
	w.stop()
}

// The process ends at each point on the way of a container, and the next one goes on without making it twice or losing it.
func TestTheAgentEndsInTheMiddle(t *testing.T) {
	t.Run("after the create, before the note", func(t *testing.T) {
		w := silence(t)
		w.want[one], w.revision = wanted(one, 1), 1
		w.raw(named(one), map[string]string{labelID: one, labelGeneration: "1", labelSecrets: ""}, false)
		w.start()
		w.reaches(one, control.StateRunning, 1)
		if w.count("POST /containers/create") != 1 || w.r.notes.get(one).Made != 1 {
			t.Error("it was made twice, or is not noted")
		}
	})
	t.Run("in a pull", func(t *testing.T) {
		w := newWorld(t)
		release := w.d.HoldPull("app:2")
		c := wanted(one, 1)
		c.Spec.Image = "app:2"
		w.ask(c)
		w.reaches(one, control.StatePulling, 1)
		w.stop()
		if n := w.r.notes.get(one); n.Failed != 0 {
			t.Errorf("%+v", n)
		}
		w.start()
		w.reaches(one, control.StatePulling, 1)
		release()
		w.reaches(one, control.StateRunning, 1)
	})
	t.Run("while the old one stops", func(t *testing.T) {
		w := ran(t, "no")
		w.d.SlowStop(named(one), 200*time.Millisecond)
		w.change(one, func(c *control.WantedContainer) { c.Generation = 2 })
		w.until("it stops", func() bool {
			for _, c := range w.d.Calls() {
				if strings.HasSuffix(c, "/stop") {
					return true
				}
			}
			return false
		})
		w.stop()
		w.start()
		w.reaches(one, control.StateRunning, 2)
		if n := len(w.d.Containers()); n != 1 || w.count("POST /containers/create") != 2 {
			t.Errorf("%d containers", n)
		}
	})
	t.Run("in a removal", func(t *testing.T) {
		w := ran(t, "no")
		release := w.d.HoldRemoval(named(one))
		w.change(one, func(c *control.WantedContainer) { c.Generation = 2 })
		w.until("it is removed", func() bool { return w.container(one).State.Status == engine.StateRemoving })
		w.stop()
		w.start()
		w.until("it waits for that", func() bool { return w.report(one).State == control.StateStarting })
		release()
		w.until("it goes on", func() bool { w.later(time.Second); return w.report(one).State == control.StateRunning })
	})
}

// Docker ends in the middle: that is no failure of the container.
func TestDockerEndsInTheMiddle(t *testing.T) {
	w := newWorld(t)
	w.d.HoldPull("app:2")
	c := wanted(one, 1)
	c.Spec.Image = "app:2"
	w.ask(c)
	w.reaches(one, control.StatePulling, 1)
	w.d.HoldPull("app:2")() // the next pull goes through
	w.d.Restart()
	w.until("it goes on", func() bool { w.later(time.Second); return w.report(one).State == control.StateRunning })

	// An answer with 500 of a daemon that ends right then.
	w.mu.Lock()
	var calls atomic.Int64
	real := w.daemon
	w.daemon = func() time.Time { return real().Add(time.Duration(calls.Add(1)) * time.Nanosecond) }
	w.mu.Unlock()
	r := w.r
	if r.itsFault(t.Context(), &engine.Error{Status: 500, Message: "context canceled"}, real()) {
		t.Error("a failure of a daemon that is gone")
	}
	if !r.itsFault(t.Context(), &engine.Error{Status: 400}, real()) {
		t.Error("a refusal is one of the container")
	}
}

func TestDecideLiveRestore(t *testing.T) {
	daemon := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	c := wanted(one, 1)
	d := engine.Details{ID: "x", Memory: 64 << 20, MemorySwap: 64 << 20, Labels: map[string]string{labelGeneration: "1"},
		State: engine.State{Status: engine.StateExited, StartedAt: daemon.Add(-time.Hour), FinishedAt: daemon.Add(time.Hour)}}
	s := situation{want: &c, there: []engine.Details{d}, daemon: daemon, now: daemon.Add(time.Hour), exitSeen: daemon.Add(time.Hour)}
	if p := decide(s); p.act != startIt {
		t.Errorf("%+v", p)
	}
	s.outlived = true // it went on while Docker was started anew
	if p := decide(s); p.act != rest || p.state != control.StateExited || p.again != ownAfter {
		t.Errorf("%+v", p)
	}
	s.outlived, s.there[0].State.Status = false, engine.StateDead
	if p := decide(s); p.act == startIt {
		t.Error("a dead one is started")
	}
}
