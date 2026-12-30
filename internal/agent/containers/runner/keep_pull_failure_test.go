package runner

import (
	"errors"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

func keepOf(id string, generation int64, image string) control.WantedContainer {
	c := of(id, generation, image)
	c.Spec.KeepOnPullFailure = true
	return c
}

func detail(id, dockerID string, gen int64, status string, memMb int64) engine.Details {
	return engine.Details{
		ID:         dockerID,
		Name:       containerName(id),
		Labels:     map[string]string{labelID: id, labelGeneration: itoa64(gen)},
		State:      engine.State{Status: status, Running: status == engine.StateRunning || status == engine.StateRestarting},
		Memory:     memMb << 20,
		MemorySwap: memMb << 20,
	}
}

func itoa64(n int64) string {
	return string(rune('0' + n))
}

// TestDecideKeepOnPullFailure covers every row of the decide.go:running() state table for failed generations.
func TestDecideKeepOnPullFailure(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	baseWant := func(keep bool, memMb int64) *control.WantedContainer {
		w := keepOf(one, 2, "app:2")
		w.Spec.KeepOnPullFailure = keep
		w.MemoryMb = memMb
		return &w
	}

	t.Run("keep=true, pullFailed=true, old running and limited", func(t *testing.T) {
		old := detail(one, "old-1", 1, engine.StateRunning, 64)
		p := decide(situation{
			want:  baseWant(true, 64),
			there: []engine.Details{old},
			note:  note{Made: 1, Failed: 2, Reason: "manifest unknown", PullFailed: true},
			now:   now,
			held:  held{container: "old-1", most: 64 << 20, sure: true},
		})
		if p.act != rest || p.state != control.StateRunning || p.generation != 2 || !p.pullFailed || p.problem != "manifest unknown" || p.shown == nil || p.shown.ID != "old-1" {
			t.Fatalf("unexpected plan: %+v", p)
		}
	})

	t.Run("keep=true, pullFailed=true, old restarting", func(t *testing.T) {
		old := detail(one, "old-1", 1, engine.StateRestarting, 64)
		p := decide(situation{
			want:  baseWant(true, 64),
			there: []engine.Details{old},
			note:  note{Made: 1, Failed: 2, Reason: "manifest unknown", PullFailed: true},
			now:   now,
			held:  held{container: "old-1", most: 64 << 20, sure: true},
		})
		if p.act != rest || p.state != control.StateRestarting || p.generation != 2 || !p.pullFailed || p.problem != "manifest unknown" {
			t.Fatalf("unexpected plan: %+v", p)
		}
	})

	t.Run("keep=true, pullFailed=true, extra old container cleaned up", func(t *testing.T) {
		oldRun := detail(one, "old-2", 1, engine.StateRunning, 64)
		oldStop := detail(one, "old-1", 0, engine.StateExited, 64)
		p := decide(situation{
			want:  baseWant(true, 64),
			there: []engine.Details{oldRun, oldStop},
			note:  note{Made: 1, Failed: 2, Reason: "manifest unknown", PullFailed: true},
			now:   now,
			held:  held{container: "old-2", most: 64 << 20, sure: true},
		})
		if p.act != removeThem || len(p.on) != 1 || p.on[0].ID != "old-1" || !p.pullFailed || p.state != control.StateRunning {
			t.Fatalf("unexpected plan: %+v", p)
		}
	})

	t.Run("keep=true, pullFailed=true, memory mismatch schedules resizeIt", func(t *testing.T) {
		old := detail(one, "old-1", 1, engine.StateRunning, 64)
		p := decide(situation{
			want:  baseWant(true, 128),
			there: []engine.Details{old},
			note:  note{Made: 1, Failed: 2, Reason: "manifest unknown", PullFailed: true},
			now:   now,
			held:  held{container: "old-1", most: 64 << 20, sure: true},
		})
		if p.act != resizeIt || len(p.on) != 1 || p.on[0].ID != "old-1" || !p.pullFailed || p.problem != "manifest unknown" {
			t.Fatalf("unexpected plan: %+v", p)
		}
	})

	t.Run("keep=true, pullFailed=true, resize refused waits while keeping pull reason", func(t *testing.T) {
		old := detail(one, "old-1", 1, engine.StateRunning, 128)
		p := decide(situation{
			want:    baseWant(true, 64),
			there:   []engine.Details{old},
			note:    note{Made: 1, Failed: 2, Reason: "manifest unknown", PullFailed: true},
			now:     now,
			held:    held{container: "old-1", most: 128 << 20, sure: true},
			refused: refusal{container: "old-1", bytes: 64 << 20, until: now.Add(time.Minute), text: "memory refused"},
		})
		if p.act != rest || p.again != time.Minute || !p.pullFailed || p.problem != "manifest unknown" {
			t.Fatalf("unexpected plan: %+v", p)
		}
	})

	t.Run("keep=true, pullFailed=true, no running old container reports failed", func(t *testing.T) {
		old := detail(one, "old-1", 1, engine.StateExited, 64)
		old.Mounts = []engine.MountPoint{{Type: "volume", Name: "vol-leaving"}}
		p := decide(situation{
			want:    baseWant(true, 64),
			there:   []engine.Details{old},
			note:    note{Made: 1, Failed: 2, Reason: "manifest unknown", PullFailed: true},
			now:     now,
			leaving: map[string]bool{"vol-leaving": true},
		})
		if p.act != removeThem || p.state != control.StateFailed || p.pullFailed || p.problem != "manifest unknown" || p.shown != nil {
			t.Fatalf("unexpected plan: %+v", p)
		}
	})

	t.Run("keep=false, pullFailed=true stops old running container", func(t *testing.T) {
		old := detail(one, "old-1", 1, engine.StateRunning, 64)
		p := decide(situation{
			want:  baseWant(false, 64),
			there: []engine.Details{old},
			note:  note{Made: 1, Failed: 2, Reason: "manifest unknown", PullFailed: true},
			now:   now,
		})
		if p.act != stopThem || p.state != control.StateFailed || p.pullFailed || p.problem != "manifest unknown" {
			t.Fatalf("unexpected plan: %+v", p)
		}
	})

	t.Run("keep=true, pullFailed=false stops old running container", func(t *testing.T) {
		old := detail(one, "old-1", 1, engine.StateRunning, 64)
		p := decide(situation{
			want:  baseWant(true, 64),
			there: []engine.Details{old},
			note:  note{Made: 1, Failed: 2, Reason: "cannot open secrets", PullFailed: false},
			now:   now,
		})
		if p.act != stopThem || p.state != control.StateFailed || p.pullFailed || p.problem != "cannot open secrets" {
			t.Fatalf("unexpected plan: %+v", p)
		}
	})
}

func TestKeepOnPullFailureLifecycle(t *testing.T) {
	w := newWorld(t)
	w.ask(keepOf(one, 1, "app:1"))
	w.reaches(one, control.StateRunning, 1)
	oldID := w.container(one).ID

	// Generation 2 fails to pull: gen 1 stays running, report shows gen 2 running with pullFailed=true and problem.
	w.d.FailPull("app:2", "manifest unknown")
	w.ask(keepOf(one, 2, "app:2"))
	w.until("kept running with pullFailed", func() bool {
		r := w.report(one)
		return r.Generation == 2 && r.State == control.StateRunning && r.PullFailed && strings.Contains(problem(r), "manifest unknown")
	})
	w.rests()
	if cur := w.container(one); cur.ID != oldID || !cur.State.Running {
		t.Fatalf("old container was stopped or replaced: %+v", cur)
	}
	if n := w.r.notes.get(one); n.Failed != 2 || !n.PullFailed {
		t.Fatalf("note not recorded: %+v", n)
	}

	// Memory resize while kept running updates Docker and reports LimitMb/LimitChange.
	w.change(one, func(c *control.WantedContainer) {
		c.MemoryMb = 128
		c.MemoryChange = 2
	})
	w.until("resized kept container", func() bool {
		r := w.report(one)
		return r.PullFailed && r.LimitMb != nil && *r.LimitMb == 128 && r.LimitChange != nil && *r.LimitChange == 2
	})
	if got := w.container(one).Config.HostConfig.Memory; got != 128<<20 {
		t.Fatalf("docker memory = %d, want %d", got, 128<<20)
	}

	// Agent restart preserves pullFailed state and keeps old container running without re-pulling gen 2.
	pullsBefore := w.count(pullCall)
	w.stop()
	w.start()
	w.tell()
	w.until("restored kept running with pullFailed", func() bool {
		r := w.report(one)
		return r.Generation == 2 && r.State == control.StateRunning && r.PullFailed &&
			strings.Contains(problem(r), "manifest unknown") && r.LimitMb != nil && *r.LimitMb == 128
	})
	w.rests()
	if w.count(pullCall) != pullsBefore {
		t.Errorf("re-pulled after restart: before=%d after=%d", pullsBefore, w.count(pullCall))
	}
	if cur := w.container(one); cur.ID != oldID || !cur.State.Running {
		t.Fatalf("old container changed across restart: %+v", cur)
	}

	// Generation 3 succeeds: replaces old container cleanly and clears pullFailed and problem.
	w.d.FailPull("app:2", "")
	w.ask(keepOf(one, 3, "app:2"))
	w.until("gen 3 running without pullFailed", func() bool {
		r := w.report(one)
		return r.Generation == 3 && r.State == control.StateRunning && !r.PullFailed && r.Problem == nil
	})
	if cur := w.container(one); cur.ID == oldID || !cur.State.Running {
		t.Fatalf("expected new container for gen 3, got %+v", cur)
	}
}

func TestKeepOnPullFailureOldContainerExits(t *testing.T) {
	w := newWorld(t)
	w.ask(keepOf(one, 1, "app:1"))
	w.reaches(one, control.StateRunning, 1)

	w.d.FailPull("app:2", "manifest unknown")
	w.ask(keepOf(one, 2, "app:2"))
	w.until("kept running with pullFailed", func() bool {
		r := w.report(one)
		return r.Generation == 2 && r.State == control.StateRunning && r.PullFailed
	})

	// Old container exits: transitions to state=failed, pullFailed=false, problem preserved.
	w.d.Exit(named(one), 1)
	w.until("transitioned to failed", func() bool {
		r := w.report(one)
		return r.Generation == 2 && r.State == control.StateFailed && !r.PullFailed && strings.Contains(problem(r), "manifest unknown")
	})
}

func TestKeepOnPullFailureNonPullFailureStopsOld(t *testing.T) {
	w := newWorld(t)
	w.ask(keepOf(one, 1, "app:1"))
	w.reaches(one, control.StateRunning, 1)

	w.mu.Lock()
	w.openErr = errors.New("cannot open secrets")
	w.mu.Unlock()
	w.ask(keepOf(one, 2, "app:2"))
	w.reaches(one, control.StateFailed, 2)
	w.until("old container stopped", func() bool { return !w.container(one).State.Running })
	if r := w.report(one); r.PullFailed {
		t.Errorf("expected pullFailed=false on secrets failure, got %+v", r)
	}
}

func TestKeepOnPullFailureStopAfterPullFailure(t *testing.T) {
	w := newWorld(t)
	w.ask(keepOf(one, 1, "app:1"))
	w.reaches(one, control.StateRunning, 1)

	w.d.FailPull("app:2", "manifest unknown")
	w.ask(keepOf(one, 2, "app:2"))
	w.until("kept running with pullFailed", func() bool {
		r := w.report(one)
		return r.Generation == 2 && r.State == control.StateRunning && r.PullFailed
	})

	w.change(one, func(c *control.WantedContainer) { c.Wanted = control.WantedStopped })
	w.until("stopped", func() bool {
		r := w.report(one)
		return r.State == control.StateStopped && !r.PullFailed
	})
	if w.container(one).State.Running {
		t.Error("old container still running after stop")
	}
}
