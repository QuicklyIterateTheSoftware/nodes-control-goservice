package server_test

import (
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// Until a lower limit is in force the larger one counts, whatever happens to the agent meanwhile, and nobody else gets the memory.
func TestTheLargerLimitCountsUntilItIsGone(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	put(t, e, cid(1), request(6000, nil))
	set := func(mb int) {
		t.Helper()
		e.Must(t, testkit.Admin, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": mb}, nil)
	}
	says := func(state string, more map[string]any) {
		t.Helper()
		alpha.containers = []any{reported(cid(1), 1, state, more)}
		alpha.report(t)
	}
	free := func(when string, want int64) {
		t.Helper()
		if m := memoryOf(t, e, "alpha"); m.FreeBytes != want {
			t.Errorf("%s: %d MiB are free, want %d", when, m.FreeBytes, want)
		}
	}
	known := func(when string, mb int) {
		t.Helper()
		var c struct{ MemoryInForce *inForce }
		e.Must(t, "qits:agent", "GET", containersPath+"/"+cid(1), nil, &c)
		if c.MemoryInForce == nil && mb != 0 || c.MemoryInForce != nil && c.MemoryInForce.MemoryMb != mb {
			t.Errorf("%s: %+v is in force, want %d", when, c.MemoryInForce, mb)
		}
	}
	alpha.take(t)
	says("running", limited(6000, 1))
	set(128) // 2
	free("asked", 2000)
	refusedContainer(t, e, "no-space", cid(2), request(3000, nil))
	known("asked", 6000)
	says("running", nil) // the agent has started anew
	free("not known", 2000)
	known("not known", 0)
	says("running", map[string]any{"limitMb": 6000}) // and has looked
	free("of an unknown change", 2000)
	known("of an unknown change", 6000)
	says("running", limited(128, 2))
	free("in force", 7872)

	// A raise whose end nobody has heard of yet, and at once down again: the node may have carried it out.
	set(7000) // 3
	set(100)  // 4
	free("up and down", 1000)
	says("running", limited(128, 2)) // which is from before both
	free("a report of before", 1000)
	known("a report of before", 0)
	says("running", limited(7000, 3))
	free("the raise was carried out", 1000)
	known("the raise was carried out", 7000)
	says("running", limited(100, 4))
	free("down", 7900)

	// More while a lower limit waits: what it has already is never refused, however little is free.
	set(7900) // 5
	says("running", limited(7900, 5))
	set(100)
	alpha.memory = machineMemory(3000, 0)
	alpha.report(t)
	set(7900)
	set(100)

	// A new container in its place, with less: the old one runs on during the pull.
	says("running", limited(7900, 7))
	alpha.memory = nil
	alpha.report(t)
	put(t, e, cid(1), request(200, map[string]any{"image": "another"}))
	free("another generation", 100)
	alpha.containers = []any{reported(cid(1), 2, "pulling", nil)}
	alpha.report(t)
	free("its image is pulled", 100)
	alpha.containers = []any{reported(cid(1), 2, "running", limited(200, 9))}
	alpha.report(t)
	free("it runs", 7800)

	set(100)
	alpha.containers = []any{reported(cid(1), 2, "exited", nil)}
	alpha.report(t)
	free("its end", 8000)
}
