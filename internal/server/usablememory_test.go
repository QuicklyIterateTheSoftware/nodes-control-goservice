package server_test

import (
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const usablePath = "/nodes/api/nodes/alpha/usable-memory"

type forContainers struct{ UsableBytes, LimitsBytes, OthersBytes, FreeBytes int64 }

// memoryOf is how the memory of a node is given to containers, in MiB.
func memoryOf(t *testing.T, e *testkit.Env, name string) *forContainers {
	t.Helper()
	var list []struct {
		Target          string
		ContainerMemory *forContainers
	}
	e.Must(t, "qits:agent", "GET", "/nodes/api/resources", nil, &list)
	for _, n := range list {
		if m := n.ContainerMemory; n.Target == name && m != nil {
			return &forContainers{m.UsableBytes / mebi, m.LimitsBytes / mebi, m.OthersBytes / mebi, m.FreeBytes / mebi}
		}
	}
	return nil
}

// machineMemory is what an agent measures of its machine and of the containers of its list at one moment.
func machineMemory(used, own int) map[string]any {
	return map[string]any{"usedBytes": int64(used) * mebi, "ownBytes": int64(own) * mebi}
}

func TestTheUsableMemoryOfANode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	if m := memoryOf(t, e, "alpha"); m != nil {
		t.Errorf("before anything was measured: %+v", m)
	}
	alpha := withDocker(t, e, 1, "alpha", 6000)
	shows := func(want forContainers) {
		t.Helper()
		if got := memoryOf(t, e, "alpha"); got == nil || *got != want {
			t.Errorf("%+v, want %+v", got, want)
		}
	}
	type settings struct{ UsableMemoryMb *int }
	set := func(mb int) {
		t.Helper()
		var n settings
		e.Must(t, testkit.Admin, "PUT", usablePath, map[string]any{"usableMemoryMb": mb}, &n)
		if n.UsableMemoryMb == nil || *n.UsableMemoryMb != mb {
			t.Errorf("%+v after %d", n, mb)
		}
	}

	shows(forContainers{6000, 0, 0, 6000}) // of 8048: the machine keeps 2 GiB
	refusedContainer(t, e, "no-space", cid(1), request(6001, nil))
	put(t, e, cid(1), request(1000, nil))

	set(3000)
	shows(forContainers{3000, 1000, 0, 2000})
	for _, body := range []map[string]any{request(2001, nil), request(2001, map[string]any{"node": "alpha"})} {
		says := refusedContainer(t, e, "no-space", cid(2), body)
		for _, want := range []string{"2001 MiB", "2000 MiB", "The setting for the usable memory of the node alpha is the reason", "3000 MiB of the 8048 MiB"} {
			if !strings.Contains(says, want) {
				t.Errorf("%q lacks %q", says, want)
			}
		}
	}
	// Without the setting there would be no room either.
	if says := refusedContainer(t, e, "no-space", cid(2), request(5001, nil)); strings.Contains(says, "setting") {
		t.Errorf("%q", says)
	}
	put(t, e, cid(2), request(2000, nil))

	// More memory, and a start.
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", nil), reported(cid(2), 1, "exited", nil)}
	alpha.report(t)
	put(t, e, cid(3), request(1500, nil))
	e.Refused(t, 409, "no-space", testkit.Admin, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": 1501})
	e.Refused(t, 409, "no-space", testkit.Admin, "POST", containersPath+"/"+cid(2)+"/start", nil)

	// Less than what is given away: nothing stops, what is there may go on, and nothing new comes.
	set(100)
	shows(forContainers{100, 2500, 0, 0})
	if c := view(t, e, cid(1)); c.State != "running" || c.Wanted != "running" {
		t.Errorf("%+v", c)
	}
	put(t, e, cid(1), request(1000, map[string]any{"image": "another"}))
	e.Must(t, testkit.Admin, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": 900}, nil)
	refusedContainer(t, e, "no-space", cid(4), request(16, nil))
	set(1)
	shows(forContainers{1, 2400, 0, 0})

	// All of the machine, more than it has, and no setting.
	set(8048)
	shows(forContainers{8048, 2400, 0, 5648})
	set(8049)
	shows(forContainers{6000, 2400, 0, 3600})
	set(4000)
	var n settings
	e.Must(t, testkit.Admin, "DELETE", usablePath, nil, &n)
	if n.UsableMemoryMb != nil {
		t.Errorf("%+v", n)
	}
	shows(forContainers{6000, 2400, 0, 3600})

	for _, wrong := range []string{`{}`, `{"usableMemoryMb":-1}`, `{"usableMemoryMb":0}`, `{"usableMemoryMb":16777217}`, `{"usableMemoryMb":null}`} {
		e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", usablePath, wrong)
	}
	e.Refused(t, 404, "unknown-node", testkit.Admin, "PUT", "/nodes/api/nodes/nowhere/usable-memory", `{"usableMemoryMb":1}`)
	e.Refused(t, 404, "unknown-node", testkit.Admin, "DELETE", "/nodes/api/nodes/nowhere/usable-memory", nil)
	for _, method := range []string{"PUT", "DELETE"} {
		if status, _, _ := e.Call(t, "qits:agent", method, usablePath, `{"usableMemoryMb":1}`); status != 403 {
			t.Errorf("%s by an agent: %d", method, status)
		}
	}
}

// What the containers use never counts beside their limits, however old the last measurement is.
func TestNothingIsCountedTwice(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 6000)
	alpha.memory = machineMemory(500, 0)
	alpha.report(t)
	free := func(when string, want int64) {
		t.Helper()
		if m := memoryOf(t, e, "alpha"); m.FreeBytes != want {
			t.Errorf("%s: %+v, want %d free", when, m, want)
		}
	}
	free("only the machine", 5500)
	put(t, e, cid(1), request(3000, nil))
	free("requested", 2500)
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", nil)}
	alpha.report(t)
	alpha.measures(t, 6000, 3300) // it has grown, and nobody has measured it with the rest yet
	free("grown", 2500)
	alpha.containers = []any{reported(cid(1), 1, "running", map[string]any{"memoryUsedBytes": 2900 * mebi})}
	alpha.memory = machineMemory(3300, 2800)
	alpha.report(t)
	free("measured", 2500)

	// What it gives back is free with the answer, before anything was measured.
	e.Must(t, testkit.Admin, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": 1000}, nil)
	put(t, e, cid(2), request(4500, nil))
	e.Must(t, testkit.Admin, "DELETE", containersPath+"/"+cid(2), nil, nil)
	free("given back", 4500)

	// The rest of the machine counts with what it uses.
	alpha.memory = machineMemory(3300, 800)
	alpha.report(t)
	free("the rest has grown", 2500)
	alpha.containers = []any{reported(cid(1), 1, "exited", nil)}
	alpha.report(t)
	free("ended, and not measured since", 3500)

	// An agent of before, as after a new join of another machine: from the other values.
	alpha.memory = nil
	alpha.containers = []any{reported(cid(1), 1, "running", map[string]any{"memoryUsedBytes": 700 * mebi})}
	alpha.report(t)
	alpha.measures(t, 6000, 1500)
	free("an agent of before", 4200) // 6000 less 1000 less 800

	alpha.memory = map[string]any{"usedBytes": -1, "ownBytes": 0}
	e.Refused(t, 400, "invalid-request", "", "PUT", wantedPath, alpha.body(), alpha.headers(t)...)
}

func TestResourcesContainerMemoryConsumers(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta", "gamma")
	alpha := withDocker(t, e, 1, "alpha", 10000) // 10000 MiB usable
	withDocker(t, e, 3, "gamma", 4000)           // measured, no containers
	// beta is unmeasured -> containerMemory must be null

	allot(t, e, "alpha", "dev-qits-release", 40) // 4000 MiB allotted on alpha

	// 1) qits-release (allotted owner "dev-qits-release"): 2 taking containers
	//    c1 (2000 MiB running, 800 MiB used) + c2 (1000 MiB not started yet -> 0 used)
	e.Must(t, "dev-qits-release", "PUT", containersPath+"/"+cid(1),
		request(2000, map[string]any{"consumer": "qits-release", "node": "alpha"}), nil)
	e.Must(t, "dev-qits-release", "PUT", containersPath+"/"+cid(2),
		request(1000, map[string]any{"consumer": "qits-release", "node": "alpha"}), nil)

	// 2) qits-workspaces (unallotted owner "qits-workspaces"): 1 running (1500 MiB, 600 MiB used) + 1 exited (excluded)
	e.Must(t, "qits-workspaces", "PUT", containersPath+"/"+cid(3),
		request(1500, map[string]any{"consumer": "qits-workspaces", "node": "alpha"}), nil)
	e.Must(t, "qits-workspaces", "PUT", containersPath+"/"+cid(4),
		request(500, map[string]any{"consumer": "qits-workspaces", "node": "alpha"}), nil)

	// 3) mixed-consumer: one allotted owner + one admin (owner=nil) -> allottedBytes must be null
	e.Must(t, "dev-qits-release", "PUT", containersPath+"/"+cid(5),
		request(500, map[string]any{"consumer": "mixed-consumer", "node": "alpha"}), nil)
	e.Must(t, testkit.Admin, "PUT", containersPath+"/"+cid(6),
		request(500, map[string]any{"consumer": "mixed-consumer", "node": "alpha"}), nil)

	// 4) alpha-tie: 1000 MiB total, ties mixed-consumer -> alpha-tie must sort before mixed-consumer
	e.Must(t, testkit.Admin, "PUT", containersPath+"/"+cid(7),
		request(1000, map[string]any{"consumer": "alpha-tie", "node": "alpha"}), nil)

	alpha.take(t)
	alpha.containers = []any{
		reported(cid(1), 1, "running", map[string]any{"consumer": "qits-release", "memoryUsedBytes": int64(800) * mebi, "limitMb": 2000, "limitChange": 1}),
		reported(cid(3), 1, "running", map[string]any{"consumer": "qits-workspaces", "memoryUsedBytes": int64(600) * mebi, "limitMb": 1500, "limitChange": 1}),
		reported(cid(4), 1, "exited", map[string]any{"consumer": "qits-workspaces", "memoryUsedBytes": int64(200) * mebi}),
		reported(cid(5), 1, "running", map[string]any{"consumer": "mixed-consumer", "memoryUsedBytes": int64(150) * mebi, "limitMb": 500, "limitChange": 1}),
		reported(cid(6), 1, "running", map[string]any{"consumer": "mixed-consumer", "memoryUsedBytes": int64(250) * mebi, "limitMb": 500, "limitChange": 1}),
		reported(cid(7), 1, "running", map[string]any{"consumer": "alpha-tie", "memoryUsedBytes": int64(300) * mebi, "limitMb": 1000, "limitChange": 1}),
	}
	// Host + Swarm usage = 2500 - 2100 = 400 MiB (stays exclusively in othersBytes)
	alpha.memory = machineMemory(2500, 2100)
	alpha.report(t)

	// Shrink c1 from 2000 -> 1200 MiB without agent confirming the lower limit: held 2000 MiB still counts!
	e.Must(t, "dev-qits-release", "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": 1200}, nil)

	type consumerView struct {
		Consumer      string `json:"consumer"`
		LimitsBytes   int64  `json:"limitsBytes"`
		UsedBytes     int64  `json:"usedBytes"`
		AllottedBytes *int64 `json:"allottedBytes"`
	}
	type containerMemView struct {
		UsableBytes int64          `json:"usableBytes"`
		LimitsBytes int64          `json:"limitsBytes"`
		OthersBytes int64          `json:"othersBytes"`
		FreeBytes   int64          `json:"freeBytes"`
		Consumers   []consumerView `json:"consumers"`
	}
	type resView struct {
		Target          string            `json:"target"`
		ContainerMemory *containerMemView `json:"containerMemory"`
	}

	status, _, raw := e.Call(t, "qits:agent", "GET", "/nodes/api/resources", nil)
	if status != 200 {
		t.Fatalf("GET /nodes/api/resources: %d %s", status, raw)
	}
	var list []resView
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	byTarget := map[string]resView{}
	for _, item := range list {
		byTarget[item.Target] = item
	}

	// Unmeasured node -> containerMemory is null.
	if byTarget["beta"].ContainerMemory != nil {
		t.Errorf("beta containerMemory = %+v, want nil", byTarget["beta"].ContainerMemory)
	}

	// Container-free node -> consumers is [] (never null).
	gamma := byTarget["gamma"].ContainerMemory
	if gamma == nil || gamma.Consumers == nil || len(gamma.Consumers) != 0 || gamma.LimitsBytes != 0 {
		t.Errorf("gamma containerMemory = %+v, want empty consumers", gamma)
	}
	if !strings.Contains(string(raw), `"consumers":[]`) {
		t.Errorf("expected raw JSON to contain empty consumers array []: %s", raw)
	}

	// Alpha: exact reconciliation, usedBytes, allottedBytes, held shrinking limit, deterministic order.
	a := byTarget["alpha"].ContainerMemory
	if a == nil {
		t.Fatal("alpha containerMemory is nil")
	}
	wantAllotted := a.UsableBytes * 40 / 100
	want := []consumerView{
		{Consumer: "qits-release", LimitsBytes: 3000 * mebi, UsedBytes: 800 * mebi, AllottedBytes: &wantAllotted},
		{Consumer: "qits-workspaces", LimitsBytes: 1500 * mebi, UsedBytes: 600 * mebi, AllottedBytes: nil},
		{Consumer: "alpha-tie", LimitsBytes: 1000 * mebi, UsedBytes: 300 * mebi, AllottedBytes: nil},
		{Consumer: "mixed-consumer", LimitsBytes: 1000 * mebi, UsedBytes: 400 * mebi, AllottedBytes: nil},
	}
	if len(a.Consumers) != len(want) {
		t.Fatalf("alpha consumers = %+v, want %+v", a.Consumers, want)
	}
	var sumLimits int64
	for i, w := range want {
		got := a.Consumers[i]
		sumLimits += got.LimitsBytes
		if got.Consumer != w.Consumer || got.LimitsBytes != w.LimitsBytes || got.UsedBytes != w.UsedBytes {
			t.Errorf("alpha consumer[%d] = %+v, want %+v", i, got, w)
		}
		if (got.AllottedBytes == nil) != (w.AllottedBytes == nil) ||
			(got.AllottedBytes != nil && *got.AllottedBytes != *w.AllottedBytes) {
			t.Errorf("alpha consumer[%d] (%s) allottedBytes = %v, want %v", i, got.Consumer, got.AllottedBytes, w.AllottedBytes)
		}
	}
	if sumLimits != a.LimitsBytes {
		t.Errorf("sum(consumers[].limitsBytes) = %d != limitsBytes = %d", sumLimits, a.LimitsBytes)
	}
	if a.OthersBytes != 400*mebi {
		t.Errorf("othersBytes = %d, want %d", a.OthersBytes, 400*mebi)
	}
	if a.LimitsBytes+a.OthersBytes+a.FreeBytes != a.UsableBytes {
		t.Errorf("limits(%d) + others(%d) + free(%d) != usable(%d)", a.LimitsBytes, a.OthersBytes, a.FreeBytes, a.UsableBytes)
	}

	// Start a maintenance window that stops containers on alpha -> maintenance-stopped containers keep limitsBytes and report 0 usedBytes.
	e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/alpha/maintenance",
		map[string]any{"until": "1h", "reason": "upgrade", "containers": "stop"}, nil)
	alpha.take(t)
	alpha.containers = []any{
		reported(cid(1), 1, "stopped", map[string]any{"consumer": "qits-release"}),
		reported(cid(3), 1, "stopped", map[string]any{"consumer": "qits-workspaces"}),
		reported(cid(5), 1, "stopped", map[string]any{"consumer": "mixed-consumer"}),
		reported(cid(6), 1, "stopped", map[string]any{"consumer": "mixed-consumer"}),
		reported(cid(7), 1, "stopped", map[string]any{"consumer": "alpha-tie"}),
	}
	alpha.memory = machineMemory(400, 0)
	alpha.report(t)

	var afterMaint []resView
	e.Must(t, "qits:agent", "GET", "/nodes/api/resources", nil, &afterMaint)
	for _, item := range afterMaint {
		if item.Target != "alpha" {
			continue
		}
		var sum int64
		for _, c := range item.ContainerMemory.Consumers {
			sum += c.LimitsBytes
			if c.UsedBytes != 0 {
				t.Errorf("after maintenance stop, consumer %s usedBytes = %d, want 0", c.Consumer, c.UsedBytes)
			}
		}
		if sum != item.ContainerMemory.LimitsBytes || sum == 0 {
			t.Errorf("after maintenance stop, sum=%d limitsBytes=%d", sum, item.ContainerMemory.LimitsBytes)
		}
	}
}
