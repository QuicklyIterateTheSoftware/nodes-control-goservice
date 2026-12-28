package runner

import (
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

const testMiB = 1 << 20

func (w *world) memoryIs(what string, used, own int64) {
	w.t.Helper()
	w.until(what, func() bool {
		r, _ := w.r.Report()
		return r.Memory != nil && *r.Memory == control.MachineMemory{UsedBytes: used * testMiB, OwnBytes: own * testMiB}
	})
}

func TestTheMemoryOfTheMachine(t *testing.T) {
	w := newWorld(t)
	if r, _ := w.r.Report(); r.Memory != nil {
		t.Errorf("nobody knows it, and still: %+v", r.Memory)
	}
	w.uses(func() int64 { return 900 * testMiB })
	w.later(measureEvery)
	w.memoryIs("measured without containers", 900, 0)

	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	w.d.SetMemory(named(one), 300*testMiB, 100*testMiB)
	w.later(measureEvery)
	w.memoryIs("the container without its cache", 900, 200)

	// While the machine takes or gives back a lot, it is measured again, up to three times, and the steadiest counts.
	var calls atomic.Int64
	w.uses(func() int64 { return []int64{1000, 3000, 2000, 2000}[min(calls.Add(1)-1, 3)] * testMiB })
	w.later(measureEvery)
	w.memoryIs("the steady one", 2000, 200)

	// The last one counts for a while when nothing can be measured.
	w.uses(nil)
	w.later(measureEvery)
	w.memoryIs("the last one", 2000, 200)
	w.later(machineFor)
	w.until("nothing is known any more", func() bool { r, _ := w.r.Report(); return r.Memory == nil })
}

// A container that is in no list has no limit that the control service counts, so it is of the rest.
func TestTheMemoryOfAContainerInNoList(t *testing.T) {
	w := newWorld(t)
	w.uses(func() int64 { return 900 * testMiB })
	w.ask(wanted(one, 1))
	w.reaches(one, control.StateRunning, 1)
	w.d.SetMemory(named(one), 200*testMiB, 0)
	w.later(measureEvery)
	w.memoryIs("in the list", 900, 200)
	delete(w.want, one)
	w.tell()
	w.later(measureEvery)
	w.memoryIs("in no list", 900, 0)
}

func TestWhatIsWorthAReportAtOnce(t *testing.T) {
	of := func(used, own int64) control.MachineMemory {
		return control.MachineMemory{UsedBytes: used * testMiB, OwnBytes: own * testMiB}
	}
	for _, c := range []struct {
		a, b control.MachineMemory
		want bool
	}{
		{of(1000, 0), of(1255, 0), false}, {of(1000, 0), of(1256, 0), true}, {of(1256, 0), of(1000, 0), true}, {of(1000, 100), of(5000, 4100), false},
	} {
		if moved(c.a, c.b) != c.want {
			t.Errorf("%+v to %+v: not %t", c.a, c.b, c.want)
		}
	}
	if machineFor < 4*measureEvery || measureEvery > 30*time.Second {
		t.Error("a measurement is forgotten too soon, or comes too late")
	}
}
