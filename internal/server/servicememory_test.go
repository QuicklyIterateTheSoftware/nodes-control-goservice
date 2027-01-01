package server_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const theDeployer = testkit.Deployer

// deployed is a swarm of the machine alpha with 4000 MiB, of which the deployer may use so many percent.
func deployed(t *testing.T, percent int) (*testkit.Env, *machine) {
	t.Helper()
	e, alpha := oneManager(t)
	allot(t, e, "alpha", theDeployer, percent)
	switched(t, e, "alpha", "on")
	return e, alpha
}

func of(name string, mb, replicas int, more map[string]any) map[string]any {
	body := definition("d1", map[string]any{"name": name, "replicas": replicas})
	if mb > 0 {
		body["memoryMb"] = mb
	}
	for key, value := range more {
		body[key] = value
	}
	return body
}

func asked(t *testing.T, e *testkit.Env, caller, method, path string, want int, body any) string {
	t.Helper()
	status, text := ask(t, e, caller, method, servicesPath+"/"+path, body)
	if status != want {
		t.Fatalf("%s %s: %d %s, want %d", method, path, status, text, want)
	}
	return text
}

// tooMuch checks that a request for a service is refused with all of want, and that nothing of it is stored.
func tooMuch(t *testing.T, e *testkit.Env, caller, method, path string, body any, want ...string) {
	t.Helper()
	before := dump(t, e)
	text := asked(t, e, caller, method, path, 409, body)
	for _, w := range append([]string{"no-space: no space available: "}, want...) {
		if !strings.Contains(text, w) {
			t.Errorf("%q lacks %q", text, w)
		}
	}
	if dump(t, e) != before {
		t.Error("a refused request changed something")
	}
}

func hasServices(t *testing.T, e *testkit.Env, node, service string, used, services, unlimited int64) {
	t.Helper()
	var list []struct{ UsedMb, ServicesMb, ServicesWithoutLimit int64 }
	e.Must(t, testkit.Admin, "GET", "/nodes/api/allotments?node="+node+"&service="+service, nil, &list)
	if len(list) == 0 {
		list = append(list, struct{ UsedMb, ServicesMb, ServicesWithoutLimit int64 }{})
	}
	if got := list[0]; got.UsedMb != used || got.ServicesMb != services || got.ServicesWithoutLimit != unlimited {
		t.Helper()
		t.Errorf("%s on %s: %+v, want used %d, services %d, without a limit %d", service, node, got, used, services, unlimited)
	}
}

// onMachine is a task that Swarm wants, on a machine of the swarm.
func onMachine(id string, slot int, machine any) any {
	return map[string]any{"id": id, "slot": slot, "nodeId": machine, "wanted": "running", "state": "running", "since": nil, "error": nil, "exitCode": nil, "image": "example:1", "container": nil}
}

// tasked is a service of a report with these tasks.
func tasked(id, name string, generation int64, state string, outcome any, tasks ...any) map[string]any {
	out := reportedService(id, name, generation, state, outcome)
	n, slots := 0, map[any]bool{}
	for _, t := range tasks {
		if slot := t.(map[string]any)["slot"]; slot == 0 || !slots[slot] {
			n, slots[slot] = n+1, true
		}
	}
	out["tasks"], out["replicas"], out["running"] = append([]any{}, tasks...), n, n
	return out
}

// limitInDocker has the machine report the services with these limits in their inspect documents, in MiB.
func (m *machine) limitInDocker(t *testing.T, limits map[string]int) {
	t.Helper()
	documents := map[string]string{}
	for _, v := range m.swarm.services {
		s := v.(map[string]any)
		mb, ok := limits[s["id"].(string)]
		if !ok {
			continue
		}
		text := fmt.Sprintf(`{"Spec":{"TaskTemplate":{"Resources":{"Limits":{"MemoryBytes":%d}}}}}`, mb<<20)
		if mb == 0 {
			text = `{"Spec":{"TaskTemplate":{}}}`
		}
		sum := sha256.Sum256([]byte(text))
		s["inspectHash"] = hex.EncodeToString(sum[:])
		documents[s["id"].(string)] = text
	}
	m.report(t)
	for id, text := range documents {
		if !slices.Contains(m.swarm.asked, id) {
			continue
		}
		hash := sha256.Sum256([]byte(text))
		m.Must(t, "", "PUT", "/nodes/api/agent/services/"+id+"/inspect", json.RawMessage(text), nil, m.headers(t, "Inspect-Hash", hex.EncodeToString(hash[:]))...)
	}
}

// Criteria 1 and 2.
func TestSwarmServicesCountForTheAllotment(t *testing.T) {
	e, alpha := deployed(t, 50)
	has(e, t, theDeployer, cid(1), request(500, nil)) // with the id of a service: neither hides the other
	asked(t, e, theDeployer, "PUT", cid(1), 201, of("one", 500, 1, nil))
	hasServices(t, e, "alpha", theDeployer, 1000, 500, 0) // from the answer on
	alpha.says(t, tasked(cid(1), "one", 1, "running", "healthy", onMachine("t1", 1, "m1")))
	hasServices(t, e, "alpha", theDeployer, 1000, 500, 0)
	asked(t, e, theDeployer, "PUT", cid(2), 201, of("two", 200, 3, nil))
	hasServices(t, e, "alpha", theDeployer, 1600, 1100, 0)

	tooMuch(t, e, theDeployer, "PUT", cid(3), of("three", 401, 1, nil), "401 MiB were asked for on the node alpha", "the most that "+theDeployer+" can have there for it is 400 MiB",
		"Its allotment there is the reason: 50 %, which is 2000 MiB, and its other containers and services have 1600 MiB of it")
	tooMuch(t, e, theDeployer, "PUT", cid(3), of("three", 201, 2, nil), "402 MiB were asked for", "for 2 of the tasks")
	p := refusedMemory(t, e, theDeployer, "PUT", servicesPath+"/"+cid(3), of("three", 401, 1, nil))
	if p.FreeMemoryNeededMb != nil || p.Node == nil || *p.Node != testkit.ID(1) {
		t.Errorf("%+v", p)
	}
	noRoom(t, e, theDeployer, cid(4), request(401, nil), "its other containers and services have 1600 MiB")
	noRoom(t, e, theDeployer, cid(1), request(901, nil), "have 1100 MiB")
	asked(t, e, theDeployer, "PUT", cid(3), 201, of("three", 400, 1, nil))
	shows(t, e, theDeployer, "50% of alpha: 2000, used 2000, permanent 0, job 3500, applies true, waits false") // what is free counts containers only

	// Another service has an allotment of its own or none, and what a person requests counts for nobody.
	tooMuch(t, e, releases, "PUT", cid(5), of("four", 4, 1, nil), "The service has no allotment on that node")
	asked(t, e, testkit.Admin, "PUT", cid(5), 201, of("four", 9000, 1, nil))
	hasServices(t, e, "alpha", releases, 0, 0, 0)

	// What is removed counts until it is gone.
	asked(t, e, theDeployer, "DELETE", cid(1), 202, nil)
	hasServices(t, e, "alpha", theDeployer, 2000, 1500, 0)
	alpha.says(t)
	hasServices(t, e, "alpha", theDeployer, 1500, 1000, 0)
}

func TestNothingIsRefusedWhileNoAllotmentApplies(t *testing.T) {
	e, _ := deployed(t, 1)
	switched(t, e, "alpha", "off")
	asked(t, e, theDeployer, "PUT", cid(1), 201, of("one", 9000, 2, nil))
	asked(t, e, theDeployer, "PUT", cid(2), 201, of("two", 0, 1, nil))
	asked(t, e, releases, "PUT", cid(3), 201, of("three", 9000, 1, nil))
	shows(t, e, theDeployer, "1% of alpha: 40, used 18000, permanent 4000, job 4000, applies false, waits false")
	hasServices(t, e, "alpha", theDeployer, 18000, 18000, 1)
	var r []struct {
		ContainerMemory struct {
			LimitsBytes, FreeBytes int64
			Consumers              []any
		}
	}
	e.Must(t, testkit.Admin, "GET", "/nodes/api/resources", nil, &r)
	if m := r[0].ContainerMemory; m.LimitsBytes != 0 || m.FreeBytes != 4000*mebi || len(m.Consumers) != 0 {
		t.Errorf("the memory for containers: %+v", m)
	}
	has(e, t, workspaces, cid(4), request(4000, nil))
}

// Criterion 3.
func TestAnUpdateDoesNotCountTwice(t *testing.T) {
	e, alpha := deployed(t, 50)
	asked(t, e, theDeployer, "PUT", cid(1), 201, of("one", 1500, 1, nil))
	alpha.says(t, tasked(cid(1), "one", 1, "running", "healthy", onMachine("t1", 1, "m1")))
	first := map[string]any{"deployment": "d2", "image": "example:2", "update": map[string]any{"order": "start-first"}}
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 1500, 1, first))
	alpha.says(t, tasked(cid(1), "one", 2, "updating", "pending", onMachine("t1", 1, "m1"), onMachine("t2", 1, "m1")))
	hasServices(t, e, "alpha", theDeployer, 1500, 1500, 0)
	alpha.says(t, tasked(cid(1), "one", 2, "running", "healthy", onMachine("t2", 1, "m1")))

	// A lower allotment, or none, holds up no version with as much as before, no restart and no scaling down.
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha/allotments/"+theDeployer, nil, nil)
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 1500, 1, map[string]any{"deployment": "d3"}))
	alpha.says(t, tasked(cid(1), "one", 3, "running", "healthy", onMachine("t3", 1, "m1")))
	asked(t, e, theDeployer, "POST", cid(1)+"/restart", 200, nil)
	alpha.says(t, tasked(cid(1), "one", 4, "running", "healthy", onMachine("t4", 1, "m1")))
	tooMuch(t, e, theDeployer, "PUT", cid(1), of("one", 1501, 1, map[string]any{"deployment": "d5"}), "no allotment")
	allot(t, e, "alpha", theDeployer, 50)
	tooMuch(t, e, testkit.Admin, "PUT", cid(1)+"/replicas", map[string]any{"replicas": 2}, "3000 MiB were asked for", "for 2 of the tasks of one")
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 2000, 1, map[string]any{"deployment": "d5"}))
	hasServices(t, e, "alpha", theDeployer, 2000, 2000, 0)
	text := asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 2000, 1, map[string]any{"deployment": "d5"})) // the same again, whatever is left
	if text != ": " {
		t.Error(text)
	}
	alpha.says(t, tasked(cid(1), "one", 5, "updating", "pending", onMachine("t5", 1, "m1")))
	if text := asked(t, e, theDeployer, "PUT", cid(1), 409, of("one", 3000, 1, map[string]any{"deployment": "d9"})); !strings.HasPrefix(text, "update-running") {
		t.Error(text) // which is to be waited for
	}
}

// Criterion 4.
func TestACoreServiceIsNeverRefusedForMemory(t *testing.T) {
	e, alpha := deployed(t, 0)
	core := func(mb, replicas int, deployment string) map[string]any {
		return of(testkit.CoreService, mb, replicas, map[string]any{"deployment": deployment})
	}
	// The name alone does not do it.
	tooMuch(t, e, releases, "PUT", cid(1), core(100, 1, "d1"), "no allotment")
	tooMuch(t, e, theDeployer, "PUT", cid(1), of("dev-cor", 100, 1, nil), "0 %")
	asked(t, e, theDeployer, "PUT", cid(1), 201, core(100, 1, "d1"))
	alpha.says(t, tasked(cid(1), testkit.CoreService, 1, "running", "healthy", onMachine("t1", 1, "m1")))
	asked(t, e, theDeployer, "PUT", cid(1), 200, core(3000, 1, "d2"))
	hasServices(t, e, "alpha", theDeployer, 3000, 3000, 0)
	alpha.says(t, tasked(cid(1), testkit.CoreService, 2, "running", "healthy", onMachine("t2", 1, "m1")))
	asked(t, e, testkit.Admin, "PUT", cid(1)+"/replicas", 200, map[string]any{"replicas": 3})
	alpha.says(t, tasked(cid(1), testkit.CoreService, 3, "running", "healthy", onMachine("t2", 1, "m1"), onMachine("t3", 2, "m1"), onMachine("t4", 3, "m1")))
	asked(t, e, theDeployer, "PUT", cid(1), 200, core(0, 3, "d3"))
}

// A version that failed is repaired, and the one before is put back, whatever the others have taken meanwhile.
func TestARepairAndARollbackAreNeverRefused(t *testing.T) {
	e, alpha := deployed(t, 50)
	version := func(deployment string, mb, replicas int) map[string]any {
		return of("one", mb, replicas, map[string]any{"deployment": deployment})
	}
	task := onMachine("t1", 1, "m1")
	asked(t, e, theDeployer, "PUT", cid(1), 201, version("d1", 1000, 1))
	alpha.says(t, tasked(cid(1), "one", 1, "running", "healthy", task))
	alpha.limitInDocker(t, map[string]int{cid(1): 1000})

	// With less: until it is healthy the version before can come back, so that one counts.
	asked(t, e, theDeployer, "PUT", cid(1), 200, version("d2", 200, 1))
	hasServices(t, e, "alpha", theDeployer, 1000, 1000, 0)
	alpha.says(t, tasked(cid(1), "one", 2, "running", "rolled-back", task))
	alpha.limitInDocker(t, map[string]int{cid(1): 1000})
	hasServices(t, e, "alpha", theDeployer, 1000, 1000, 0)
	asked(t, e, theDeployer, "PUT", cid(1), 200, version("d3", 1000, 1))
	alpha.says(t, tasked(cid(1), "one", 3, "running", "healthy", task))
	asked(t, e, theDeployer, "PUT", cid(1), 200, version("d4", 200, 1))
	alpha.says(t, tasked(cid(1), "one", 4, "running", "healthy", task))
	alpha.limitInDocker(t, map[string]int{cid(1): 200})
	hasServices(t, e, "alpha", theDeployer, 200, 200, 0)

	// Others take the rest. Both ways back still work, and more than that does not.
	asked(t, e, theDeployer, "PUT", cid(2), 201, of("two", 1800, 1, nil))
	tooMuch(t, e, theDeployer, "PUT", cid(1), version("d5", 1001, 1), "1001 MiB")
	asked(t, e, theDeployer, "PUT", cid(1), 200, version("d5", 1000, 1))
	alpha.says(t, tasked(cid(1), "one", 5, "running", "failed", task), tasked(cid(2), "two", 1, "running", "healthy", onMachine("t9", 1, "m1")))
	alpha.limitInDocker(t, map[string]int{cid(1): 200, cid(2): 1800})
	hasServices(t, e, "alpha", theDeployer, 2000, 2000, 0)
	allot(t, e, "alpha", theDeployer, 0)
	asked(t, e, theDeployer, "POST", cid(1)+"/rollback", 200, map[string]any{"deployment": "back"})

	// The next try of a version that was let in and rolled back asks for no more than that one.
	allot(t, e, "alpha", theDeployer, 100)
	alpha.says(t, tasked(cid(1), "one", 6, "running", "healthy", task), tasked(cid(2), "two", 1, "running", nil, onMachine("t9", 1, "m1")))
	asked(t, e, theDeployer, "PUT", cid(1), 200, version("d6", 1500, 1))
	alpha.says(t, tasked(cid(1), "one", 7, "running", "rolled-back", task), tasked(cid(2), "two", 1, "running", nil, onMachine("t9", 1, "m1")))
	allot(t, e, "alpha", theDeployer, 0)
	tooMuch(t, e, theDeployer, "PUT", cid(1), version("d7", 1501, 1), "1501 MiB")
	asked(t, e, theDeployer, "PUT", cid(1), 200, version("d7", 1500, 1))

	// A service that ran and is missing keeps its place. A new one that never ran has none.
	alpha.says(t, tasked(cid(1), "one", 8, "gone", "failed"), tasked(cid(2), "two", 1, "running", nil, onMachine("t9", 1, "m1")))
	asked(t, e, theDeployer, "PUT", cid(1), 200, version("d8", 200, 1))
	allot(t, e, "alpha", theDeployer, 100)
	asked(t, e, theDeployer, "PUT", cid(3), 201, of("three", 500, 1, nil))
	alpha.says(t, tasked(cid(3), "three", 1, "gone", "failed"), tasked(cid(2), "two", 1, "running", nil, onMachine("t9", 1, "m1")))
	allot(t, e, "alpha", theDeployer, 0)
	tooMuch(t, e, theDeployer, "PUT", cid(3), of("three", 500, 1, map[string]any{"deployment": "d2"}), "0 %")

	// One that was scaled to 0 takes nothing, and comes back as it was, not larger.
	alpha.says(t, tasked(cid(2), "two", 1, "running", nil, onMachine("t9", 1, "m1")))
	asked(t, e, theDeployer, "PUT", cid(2)+"/replicas", 200, map[string]any{"replicas": 0})
	alpha.says(t, tasked(cid(2), "two", 2, "stopped", "healthy"))
	tooMuch(t, e, theDeployer, "PUT", cid(2)+"/replicas", map[string]any{"replicas": 2}, "3600 MiB")
	asked(t, e, theDeployer, "PUT", cid(2)+"/replicas", 200, map[string]any{"replicas": 1})
}

func TestServicesWithoutALimit(t *testing.T) {
	e, alpha := deployed(t, 50)
	if text := asked(t, e, theDeployer, "PUT", cid(1), 409, of("one", 0, 1, nil)); !strings.HasPrefix(text, "no-memory-limit: the service one has no memory limit") {
		t.Error(text)
	}
	switched(t, e, "alpha", "off")
	asked(t, e, theDeployer, "PUT", cid(1), 201, of("one", 0, 1, nil))
	alpha.says(t, tasked(cid(1), "one", 1, "running", "healthy", onMachine("t1", 1, "m1")))
	allot(t, e, "alpha", theDeployer, 10)
	switched(t, e, "alpha", "on")
	hasServices(t, e, "alpha", theDeployer, 0, 0, 1)
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 0, 1, map[string]any{"deployment": "d2"})) // as before
	alpha.says(t, tasked(cid(1), "one", 2, "running", "healthy", onMachine("t1", 1, "m1")))
	if text := asked(t, e, theDeployer, "PUT", cid(1)+"/replicas", 409, map[string]any{"replicas": 2}); !strings.HasPrefix(text, "no-memory-limit") {
		t.Error(text)
	}
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 900, 1, map[string]any{"deployment": "d3"})) // its first limit
	hasServices(t, e, "alpha", theDeployer, 900, 900, 0)
}

// A service of others counts for nobody. Once it is taken over it counts with the limit that Docker has, and is never refused.
func TestAServiceThatIsTakenOver(t *testing.T) {
	e, alpha := deployed(t, 10)
	alpha.swarm.unmanaged = []any{map[string]any{"name": "one", "application": "env:one", "image": "one:1"}}
	alpha.report(t)
	hasServices(t, e, "alpha", theDeployer, 0, 0, 0)
	asked(t, e, theDeployer, "POST", cid(1)+"/takeover", 201, map[string]any{"consumer": "tests", "swarm": "alpha", "application": "env:one"})
	alpha.swarm.unmanaged = []any{}
	alpha.says(t, tasked(cid(1), "one", 1, "running", "healthy", onMachine("t1", 1, "m1"), onMachine("t2", 2, "m1")))
	hasServices(t, e, "alpha", theDeployer, 0, 0, 1) // not known yet
	alpha.limitInDocker(t, map[string]int{cid(1): 700})
	hasServices(t, e, "alpha", theDeployer, 1400, 1400, 0)

	// A document that a task from before nodes-75 took is asked for again.
	e.Exec(t, "UPDATE service_inspect SET memory_bytes = NULL, memory_of = NULL")
	alpha.report(t)
	if !slices.Equal(alpha.swarm.asked, []string{cid(1)}) {
		t.Errorf("asked for %v", alpha.swarm.asked)
	}
	alpha.limitInDocker(t, map[string]int{cid(1): 700})
	if alpha.report(t); len(alpha.swarm.asked) != 0 {
		t.Errorf("asked for %v", alpha.swarm.asked)
	}
	tooMuch(t, e, theDeployer, "PUT", cid(1)+"/replicas", map[string]any{"replicas": 3}, "2100 MiB")
	tooMuch(t, e, theDeployer, "PUT", cid(1), of("one", 701, 2, nil), "1402 MiB")
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 700, 2, nil))
	hasServices(t, e, "alpha", theDeployer, 1400, 1400, 0)
}

// Where the tasks are, and where new ones can come.
func TestTheNodesOfAService(t *testing.T) {
	e, alpha, _ := twoManagers(t) // and m3, which is no node here
	alpha.swarm.nodes = []any{inSwarm("m1", "manager"), inSwarm("m2", "manager")}
	alpha.report(t)
	allot(t, e, "alpha", theDeployer, 50)
	switched(t, e, "alpha", "on")

	// Swarm can take each of the two, so each of them needs the room: it counts on both until Swarm has chosen.
	asked(t, e, theDeployer, "PUT", cid(1), 201, of("one", 1000, 1, nil))
	hasServices(t, e, "alpha", theDeployer, 1000, 1000, 0)
	hasServices(t, e, "beta", theDeployer, 1000, 1000, 0)
	alpha.says(t, tasked(cid(1), "one", 1, "running", "healthy", onMachine("t1", 1, "m2")))
	hasServices(t, e, "alpha", theDeployer, 0, 0, 0)
	hasServices(t, e, "beta", theDeployer, 1000, 1000, 0)
	tooMuch(t, e, theDeployer, "PUT", cid(2), of("two", 2001, 1, nil), "on the node alpha")
	tooMuch(t, e, theDeployer, "PUT", cid(2), of("two", 1001, 4, nil), "2002 MiB", "for 2 of the tasks")
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 1000, 1, map[string]any{"deployment": "d2"})) // which could come to alpha: never refused

	// One pinned to beta with a managed directory stays there, and beta's allotments decide nothing.
	alpha.swarm.abilities = []any{"service-directories"}
	alpha.report(t)
	data := map[string]any{"node": "beta", "project": "qits", "component": "comp", "directories": []any{map[string]any{"name": "data", "path": "/data"}}}
	asked(t, e, theDeployer, "PUT", cid(3), 201, of("three", 3000, 1, data))
	hasServices(t, e, "alpha", theDeployer, 0, 0, 0)
	hasServices(t, e, "beta", theDeployer, 4000, 4000, 0)

	// Nor does a machine that is drained get new tasks.
	alpha.swarm.nodes[0].(map[string]any)["availability"] = "drain"
	alpha.report(t)
	asked(t, e, theDeployer, "PUT", cid(4), 201, of("four", 3000, 1, nil))
	hasServices(t, e, "beta", theDeployer, 7000, 7000, 0)

	// A global service has one on each machine. Tasks of a machine that is away stay where they were last.
	asked(t, e, theDeployer, "POST", cid(5)+"/takeover", 201, map[string]any{"consumer": "tests", "swarm": "alpha", "application": "env:five"})
	five := with(tasked(cid(5), "five", 1, "running", "healthy", onMachine("a", 0, "m1"), onMachine("b", 0, "m2")), liveFacts("x", map[string]any{"replicas": nil}))
	alpha.says(t, five)
	alpha.limitInDocker(t, map[string]int{cid(5): 100})
	hasServices(t, e, "alpha", theDeployer, 100, 100, 0)
	e.Clock.Add(300e9)
	hasServices(t, e, "alpha", theDeployer, 100, 100, 0)
}

func TestAnAllotmentOfANodeWhoseMemoryIsUnknown(t *testing.T) {
	e, _ := deployed(t, 50)
	e.Exec(t, "DELETE FROM node_resources")
	tooMuch(t, e, theDeployer, "PUT", cid(1), of("one", 4, 1, nil), "was not measured yet")
}

// The rows of the live stream have the services too, without a change of any container.
func TestTheLiveStreamHasTheMemoryOfTheServices(t *testing.T) {
	e, alpha := deployed(t, 50)
	s := listen(t, e, e.URL, theDeployer).ready()
	used := func(want string) func(string) bool {
		return func(string) bool {
			rows := s.rows[testkit.ID(1)].Services
			return len(rows) == 1 && rows[0].String() == "50% of alpha: 2000, "+want+", applies true, waits false"
		}
	}
	asked(t, e, theDeployer, "PUT", cid(1), 201, of("one", 100, 1, nil))
	s.until("the service counts", used("used 100, permanent 1900, job 4000"))
	// The services are read more rarely than the containers, so at once after a read these are first and still have the old count: the read of the services has to wake them.
	for mb := 200; mb <= 500; mb += 100 {
		at := time.Now()
		asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", mb, 1, map[string]any{"deployment": fmt.Sprint(mb)}))
		s.until("it counts more", used(fmt.Sprintf("used %d, permanent %d, job 4000", mb, 2000-mb)))
		if d := time.Since(at); d > time.Second {
			t.Errorf("it took %v", d)
		}
	}
	alpha.says(t, tasked(cid(1), "one", 5, "running", "healthy", onMachine("t1", 1, "m1")))
	alpha.limitInDocker(t, map[string]int{cid(1): 700})
	s.until("somebody gave it more with Docker", used("used 700, permanent 1300, job 4000"))
	if again := listen(t, e, e.URL, theDeployer).ready(); again.rows[testkit.ID(1)].Services[0].UsedMb != 700 {
		t.Errorf("%+v", again.rows[testkit.ID(1)])
	}
}

// down is a service that is healthy with this size, and then scaled to 0.
func down(t *testing.T, e *testkit.Env, alpha *machine, mb, replicas int) {
	t.Helper()
	tasks := []any{}
	for i := range replicas {
		tasks = append(tasks, onMachine(fmt.Sprintf("t%d", i), i+1, "m1"))
	}
	asked(t, e, theDeployer, "PUT", cid(1), 201, of("one", mb, replicas, nil))
	alpha.says(t, tasked(cid(1), "one", 1, "running", "healthy", tasks...))
	asked(t, e, theDeployer, "PUT", cid(1)+"/replicas", 200, map[string]any{"replicas": 0})
	alpha.says(t, tasked(cid(1), "one", 2, "stopped", "healthy"))
	hasServices(t, e, "alpha", theDeployer, 0, 0, 0)
}

func TestAServiceComesBackFromZero(t *testing.T) {
	for name, back := range map[string]func(*testing.T, *testkit.Env, *machine){
		"scaled": func(t *testing.T, e *testkit.Env, _ *machine) {
			tooMuch(t, e, theDeployer, "PUT", cid(1)+"/replicas", map[string]any{"replicas": 3}, "1500 MiB")
			asked(t, e, theDeployer, "PUT", cid(1)+"/replicas", 200, map[string]any{"replicas": 2})
		},
		"defined": func(t *testing.T, e *testkit.Env, _ *machine) {
			tooMuch(t, e, theDeployer, "PUT", cid(1), of("one", 501, 2, map[string]any{"deployment": "d2"}), "1002 MiB")
			asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 500, 2, map[string]any{"deployment": "d2"}))
		},
		"scaled, with results from before what ran was kept": func(t *testing.T, e *testkit.Env, _ *machine) {
			e.Exec(t, "UPDATE service_result SET ran_replicas = NULL, ran_memory_bytes = NULL")
			asked(t, e, theDeployer, "PUT", cid(1)+"/replicas", 200, map[string]any{"replicas": 2})
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, alpha := deployed(t, 50)
			down(t, e, alpha, 500, 2)
			asked(t, e, theDeployer, "PUT", cid(2), 201, of("two", 2000, 1, nil)) // others take the room
			allot(t, e, "alpha", theDeployer, 0)
			back(t, e, alpha)
			hasServices(t, e, "alpha", theDeployer, 3000, 3000, 0)
		})
	}
}

// step requests a version and has it get healthy, as one task for each replica.
func step(t *testing.T, e *testkit.Env, alpha *machine, generation int64, want, mb, replicas int) {
	t.Helper()
	asked(t, e, theDeployer, "PUT", cid(1), want, of("one", mb, replicas, map[string]any{"deployment": fmt.Sprint("d", generation)}))
	tasks := []any{}
	for i := range replicas {
		tasks = append(tasks, onMachine(fmt.Sprintf("g%dt%d", generation, i), i+1, "m1"))
	}
	alpha.says(t, tasked(cid(1), "one", generation, "running", "healthy", tasks...))
}

func TestReplicasAndMemoryAreComparedTogether(t *testing.T) {
	e, alpha := deployed(t, 50)
	step(t, e, alpha, 1, 201, 100, 4)
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 1000, 1, map[string]any{"deployment": "d2"}))
	hasServices(t, e, "alpha", theDeployer, 1000, 1000, 0) // not 4 x 1000, while it is pending
	four := of("one", 1000, 4, map[string]any{"deployment": "four"})
	tooMuch(t, e, theDeployer, "PUT", cid(1), four, "4000 MiB")
	alpha.says(t, tasked(cid(1), "one", 2, "running", "healthy", onMachine("t", 1, "m1")))
	hasServices(t, e, "alpha", theDeployer, 1000, 1000, 0)
	tooMuch(t, e, theDeployer, "PUT", cid(1), four, "4000 MiB")
	step(t, e, alpha, 3, 200, 100, 4)
	tooMuch(t, e, theDeployer, "PUT", cid(1), four, "4000 MiB") // both were healthy before

	// It is rolled back, and what is known of Docker is still the document of the version that failed.
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 1000, 1, map[string]any{"deployment": "d4"}))
	alpha.says(t, tasked(cid(1), "one", 4, "updating", "pending", onMachine("t", 1, "m1")))
	alpha.limitInDocker(t, map[string]int{cid(1): 1000})
	alpha.says(t, tasked(cid(1), "one", 4, "running", "rolled-back", onMachine("a", 1, "m1"), onMachine("b", 2, "m1"), onMachine("c", 3, "m1"), onMachine("d", 4, "m1")))
	hasServices(t, e, "alpha", theDeployer, 400, 400, 0)
	tooMuch(t, e, theDeployer, "PUT", cid(1), four, "4000 MiB")
}

func TestNoLimitBeforeIsNoPassForAnySize(t *testing.T) {
	e, alpha := deployed(t, 50)
	switched(t, e, "alpha", "off")
	step(t, e, alpha, 1, 201, 0, 1)
	switched(t, e, "alpha", "on")
	step(t, e, alpha, 2, 200, 100, 1) // its first limit
	tooMuch(t, e, theDeployer, "PUT", cid(1), of("one", 9000, 1, map[string]any{"deployment": "d3"}), "9000 MiB")
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 0, 1, map[string]any{"deployment": "d3"})) // it ran so
}

// A rollback of qits-deployments requests an older version as a new one.
func TestAServiceMayGoBackToWhatRanHealthy(t *testing.T) {
	e, alpha := deployed(t, 100)
	step(t, e, alpha, 1, 201, 1500, 2)
	step(t, e, alpha, 2, 200, 300, 1)
	step(t, e, alpha, 3, 200, 200, 1)
	step(t, e, alpha, 4, 200, 100, 1)
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 3000, 1, map[string]any{"deployment": "bad"}))
	alpha.says(t, tasked(cid(1), "one", 5, "running", "rolled-back", onMachine("t", 1, "m1")))
	step(t, e, alpha, 6, 200, 100, 1)
	allot(t, e, "alpha", theDeployer, 0)
	tooMuch(t, e, theDeployer, "PUT", cid(1), of("one", 1500, 3, map[string]any{"deployment": "d1 again"}), "4500 MiB")
	tooMuch(t, e, theDeployer, "PUT", cid(1), of("one", 3000, 1, map[string]any{"deployment": "bad again"}), "3000 MiB") // it never ran healthy
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 1500, 2, map[string]any{"deployment": "d1 again"}))
}

func TestAnOrphanIsRequestedAgainAsItIs(t *testing.T) {
	e, alpha := deployed(t, 0)
	alpha.says(t, tasked(cid(1), "one", 4, "running", nil, onMachine("t1", 1, "m1"), onMachine("t2", 2, "m1")))
	alpha.limitInDocker(t, map[string]int{cid(1): 700})
	hasServices(t, e, "alpha", theDeployer, 0, 0, 0)
	tooMuch(t, e, theDeployer, "PUT", cid(1), of("one", 701, 2, nil), "1402 MiB")
	tooMuch(t, e, theDeployer, "PUT", cid(1), of("one", 700, 3, nil), "2100 MiB")
	asked(t, e, theDeployer, "PUT", cid(1), 201, of("one", 700, 2, nil))
}

func TestTheCountDuringAnUpdate(t *testing.T) {
	e, alpha := deployed(t, 50)
	ready := onMachine("new", 1, "m1").(map[string]any)
	ready["wanted"], ready["state"] = "ready", "ready"
	step(t, e, alpha, 1, 201, 800, 1)

	// Until there is a result the version before counts, as Swarm may put it back.
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 300, 1, map[string]any{"deployment": "d2"}))
	hasServices(t, e, "alpha", theDeployer, 800, 800, 0)
	alpha.says(t, tasked(cid(1), "one", 2, "updating", "pending", onMachine("old", 1, "m1"), ready)) // the new one first
	hasServices(t, e, "alpha", theDeployer, 800, 800, 0)
	alpha.says(t, tasked(cid(1), "one", 2, "updating", "pending", ready)) // the old one first: it is stopped
	hasServices(t, e, "alpha", theDeployer, 800, 800, 0)
	alpha.says(t, tasked(cid(1), "one", 2, "running", "healthy", onMachine("new", 1, "m1")))
	hasServices(t, e, "alpha", theDeployer, 300, 300, 0)
}

func TestWhereTheTasksOfAServiceAreCounted(t *testing.T) {
	e, alpha, beta := twoManagers(t)
	alpha.swarm.nodes = []any{inSwarm("m1", "manager"), inSwarm("m2", "manager")}
	alpha.report(t)
	beta.report(t)
	bind := map[string]any{"binds": []any{map[string]any{"source": "/etc", "path": "/x"}}}

	// With files of the machine: where the request says, else on the acting manager.
	asked(t, e, theDeployer, "PUT", cid(1), 201, of("one", 100, 1, bind))
	hasServices(t, e, "alpha", theDeployer, 100, 100, 0)
	hasServices(t, e, "beta", theDeployer, 0, 0, 0)
	bind["node"] = "beta"
	asked(t, e, theDeployer, "PUT", cid(2), 201, of("two", 40, 1, bind))
	hasServices(t, e, "alpha", theDeployer, 100, 100, 0)
	hasServices(t, e, "beta", theDeployer, 40, 40, 0)
	alpha.says(t)
	alpha.says(t, tasked(cid(1), "one", 1, "running", "healthy", onMachine("a", 1, "m1")), tasked(cid(2), "two", 1, "running", "healthy", onMachine("b", 1, "m2")))

	// A task that waits to be placed changes nothing for those that have a machine: these are 3 on one and 1 missing, so 2 or 3 of each.
	asked(t, e, theDeployer, "PUT", cid(3), 201, of("three", 10, 4, nil))
	three := tasked(cid(3), "three", 1, "updating", "pending", onMachine("c", 1, "m1"), onMachine("d", 2, "m1"), onMachine("e", 3, "m1"), onMachine("f", 4, nil))
	alpha.says(t, tasked(cid(1), "one", 1, "running", nil, onMachine("a", 1, "m1")), tasked(cid(2), "two", 1, "running", nil, onMachine("b", 1, "m2")), three)
	hasServices(t, e, "alpha", theDeployer, 130, 130, 0)
	hasServices(t, e, "beta", theDeployer, 60, 60, 0)
}

// Whoever removes something before the request asks first. The answer is what the request gets.
func TestTheComparisonSaysWhetherThereIsRoom(t *testing.T) {
	e, alpha := deployed(t, 50)
	go e.Nodes.Watch(t.Context(), 10*time.Millisecond)
	alpha.swarm.abilities = []any{"compare"}
	step(t, e, alpha, 1, 201, 1500, 1)
	nothing := func(serviceQuestion) map[string]any {
		return map[string]any{"found": false, "changes": []any{}, "replacesTasks": false, "problems": []any{}, "problem": nil}
	}
	room := func(caller, query string, body map[string]any, want string) {
		t.Helper()
		before := count(t, e, "service_result")
		c := alpha.asksAs(t, caller, query, body, nothing)
		switch got := c.Room; {
		case got == nil:
			t.Fatal("no answer")
		case want == "" && (!got.Free || got.Code != nil || got.Message != nil || got.Node != nil):
			t.Errorf("%s: %+v %s", query, got, str(got.Message))
		case want != "" && (got.Free || str(got.Code)+": "+str(got.Message) != want || str(got.Node) != testkit.ID(1)):
			t.Errorf("%s: %+v %s, want %s", query, got, str(got.Message), want)
		}
		if count(t, e, "service_result") != before {
			t.Error("something was changed")
		}
	}
	refusal := func(id string, body map[string]any) string {
		t.Helper()
		return asked(t, e, theDeployer, "PUT", id, 409, body)
	}
	two := of("two", 600, 1, nil)
	room(theDeployer, "", two, refusal(cid(2), two))
	room(theDeployer, "?replaces=other", two, refusal(cid(2), two))
	room(theDeployer, "?replaces=other,one", two, "")
	room(theDeployer, "", of("two", 500, 1, nil), "")
	unlimited := of("two", 0, 1, nil)
	room(theDeployer, "?replaces=one", unlimited, refusal(cid(2), unlimited))
	room(testkit.Admin, "", two, "") // it would count for nobody
	room(theDeployer, "", of(testkit.CoreService, 9000, 1, nil), "")
	more := of("one", 2001, 1, map[string]any{"deployment": "d2"})
	room(theDeployer, "", more, refusal(cid(1), more))
	room(testkit.Admin, "", more, refusal(cid(1), more)) // it is of its first service, whoever asks
	allot(t, e, "alpha", theDeployer, 0)
	room(theDeployer, "", of("one", 1500, 1, nil), "") // it has that
	if c := alpha.asksAs(t, theDeployer, "?replaces=one", of("one", 1500, 1, nil), nothing); c.Room == nil || c.Room.Free {
		t.Errorf("one with another id has nothing of the one before: %+v", c.Room)
	}

	// After it is removed, the request gets the answer that was given.
	allot(t, e, "alpha", theDeployer, 50)
	asked(t, e, theDeployer, "DELETE", cid(1), 202, nil)
	alpha.says(t)
	asked(t, e, theDeployer, "PUT", cid(2), 201, two)

	// An orphan of this name is requested again with its id.
	alpha.says(t, tasked(cid(3), "three", 4, "running", nil, onMachine("t3", 1, "m1")), tasked(cid(2), "two", 1, "running", "healthy", onMachine("t2", 1, "m1")))
	alpha.limitInDocker(t, map[string]int{cid(3): 1900})
	room(theDeployer, "", of("three", 1900, 1, nil), "")
	three := of("three", 1901, 1, nil)
	room(theDeployer, "", three, refusal(cid(3), three))
}

// While an update waits for a machine to start its new task, that is `ready`: it has its machine, and counts there.
func TestATaskThatIsReadyCountsOnItsMachine(t *testing.T) {
	e, alpha, _ := twoManagers(t)
	alpha.swarm.nodes = []any{inSwarm("m1", "manager"), inSwarm("m2", "manager")}
	alpha.report(t)
	step(t, e, alpha, 1, 201, 100, 1)
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 100, 1, map[string]any{"deployment": "d2"}))
	ready := onMachine("new", 1, "m2").(map[string]any)
	ready["wanted"], ready["state"] = "ready", "ready"

	alpha.says(t, tasked(cid(1), "one", 2, "updating", "pending", onMachine("old", 1, "m1"), ready)) // start-first
	hasServices(t, e, "alpha", theDeployer, 100, 100, 0)
	hasServices(t, e, "beta", theDeployer, 100, 100, 0)
	old := onMachine("old", 1, "m1").(map[string]any)
	old["wanted"], old["state"] = "shutdown", "shutdown"
	alpha.says(t, tasked(cid(1), "one", 2, "updating", "pending", old, ready)) // stop-first
	hasServices(t, e, "alpha", theDeployer, 0, 0, 0)
	hasServices(t, e, "beta", theDeployer, 100, 100, 0)
}

// A restart after a failed update runs what was there before it, not the number of tasks of the definition that failed.
func TestARestartAfterAFailedUpdate(t *testing.T) {
	e, alpha := deployed(t, 50)
	one := onMachine("t", 1, "m1")
	step(t, e, alpha, 1, 201, 1000, 1)
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 100, 4, map[string]any{"deployment": "d2"}))
	alpha.says(t, tasked(cid(1), "one", 2, "running", "rolled-back", one))
	alpha.limitInDocker(t, map[string]int{cid(1): 1000})
	asked(t, e, theDeployer, "POST", cid(1)+"/restart", 200, nil)
	hasServices(t, e, "alpha", theDeployer, 1000, 1000, 0)
	alpha.says(t, tasked(cid(1), "one", 3, "running", "healthy", one))
	alpha.limitInDocker(t, map[string]int{cid(1): 1000})
	hasServices(t, e, "alpha", theDeployer, 1000, 1000, 0)
	four := of("one", 1000, 4, map[string]any{"deployment": "d4"})
	tooMuch(t, e, theDeployer, "PUT", cid(1), four, "4000 MiB")
	step(t, e, alpha, 4, 200, 100, 1) // the restart is kept with this
	allot(t, e, "alpha", theDeployer, 10)
	four["deployment"] = "d5"
	tooMuch(t, e, theDeployer, "PUT", cid(1), four, "4000 MiB")
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 1000, 1, map[string]any{"deployment": "d5"}))
}

func TestTheFirstLimitIsOnlyFreeOnce(t *testing.T) {
	e, alpha := deployed(t, 50)
	switched(t, e, "alpha", "off")
	step(t, e, alpha, 1, 201, 0, 1)
	switched(t, e, "alpha", "on")
	step(t, e, alpha, 2, 200, 100, 1)
	step(t, e, alpha, 3, 200, 0, 1)
	tooMuch(t, e, theDeployer, "PUT", cid(1), of("one", 9000, 1, map[string]any{"deployment": "d4"}), "9000 MiB")
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 100, 1, map[string]any{"deployment": "d4"}))
}

// A task from before nodes-75 ran for a while: what it saw healthy has no size. The last definition says more than an older result.
func TestAnOldResultIsNotWhatRanLast(t *testing.T) {
	e, alpha := deployed(t, 100)
	step(t, e, alpha, 1, 201, 1000, 3)
	step(t, e, alpha, 2, 200, 100, 1)
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 50, 1, map[string]any{"deployment": "d3"}))
	hasServices(t, e, "alpha", theDeployer, 100, 100, 0)
	e.Exec(t, "UPDATE service_result SET ran_replicas = NULL, ran_memory_bytes = NULL WHERE generation = 2")
	hasServices(t, e, "alpha", theDeployer, 100, 100, 0)
}

// The comparison says no when the request would be refused.
func TestTheComparisonOfANameThatIsNotFree(t *testing.T) {
	e, alpha := deployed(t, 50)
	go e.Nodes.Watch(t.Context(), 10*time.Millisecond)
	alpha.swarm.abilities = []any{"compare"}
	alpha.swarm.unmanaged = []any{map[string]any{"name": "taken", "application": "env:taken", "image": "taken:1"}}
	step(t, e, alpha, 1, 201, 1000, 1)
	room := func(query string, body map[string]any) bool {
		t.Helper()
		c := alpha.asksAs(t, theDeployer, query, body, func(serviceQuestion) map[string]any {
			return map[string]any{"found": false, "changes": []any{}, "replacesTasks": false, "problems": []any{}, "problem": nil}
		})
		return c.Room != nil && c.Room.Free
	}

	// A takeover without a result has no name yet. No name is not that one.
	asked(t, e, theDeployer, "POST", cid(2)+"/takeover", 201, map[string]any{"consumer": "tests", "swarm": "alpha", "application": "env:taken"})
	two := onMachine("t2", 1, "m1")
	alpha.says(t, tasked(cid(1), "one", 1, "running", "healthy", onMachine("t1", 1, "m1")), tasked(cid(2), "taken", 1, "running", "pending", two))
	alpha.limitInDocker(t, map[string]int{cid(2): 600})
	hasServices(t, e, "alpha", theDeployer, 1600, 1600, 0)
	three := of("three", 500, 1, nil)
	tooMuch(t, e, theDeployer, "PUT", cid(3), three, "500 MiB")
	for _, query := range []string{"", "?replaces=", "?replaces=,other,"} {
		if room(query, three) {
			t.Errorf("%q: free", query)
		}
	}

	// One that is being removed gives nothing to the next one of its name, but its memory is free by then.
	asked(t, e, theDeployer, "DELETE", cid(1), 202, nil)
	hasServices(t, e, "alpha", theDeployer, 1600, 1600, 0)
	if !room("", of("one", 1400, 1, nil)) {
		t.Error("its own memory is in the way")
	}
	allot(t, e, "alpha", theDeployer, 20) // 800, of which the takeover has 600
	again := of("one", 1000, 1, nil)
	if room("", again) {
		t.Error("it has what the one before had")
	}
	alpha.says(t, tasked(cid(2), "taken", 1, "running", "pending", two))
	tooMuch(t, e, theDeployer, "PUT", cid(4), again, "1000 MiB")
}

// A maintenance is about containers. What it stops keeps its place in the allotment, and neither a service nor the answer about one knows of it.
func TestAMaintenanceChangesNothingForServices(t *testing.T) {
	e, alpha := deployed(t, 50)
	go e.Nodes.Watch(t.Context(), 10*time.Millisecond)
	alpha.swarm.abilities = []any{"compare"}
	has(e, t, theDeployer, cid(9), request(300, nil))
	alpha.take(t)
	alpha.containers = []any{reported(cid(9), 1, "running", nil)}
	alpha.report(t)
	step(t, e, alpha, 1, 201, 1000, 1)
	fits, over := of("two", 700, 1, nil), of("two", 701, 1, nil)
	free := func(body map[string]any) bool {
		t.Helper()
		return alpha.asksAs(t, theDeployer, "", body, func(serviceQuestion) map[string]any {
			return map[string]any{"found": false, "changes": []any{}, "replacesTasks": false, "problems": []any{}, "problem": nil}
		}).Room.Free
	}
	same := func() {
		t.Helper()
		hasServices(t, e, "alpha", theDeployer, 1300, 1000, 0)
		if !free(fits) || free(over) {
			t.Error("the comparison says something else")
		}
		if status, _, raw := e.Call(t, theDeployer, "PUT", servicesPath+"/"+cid(2), over); status != 409 || !strings.Contains(string(raw), "have 1300 MiB") || strings.Contains(string(raw), "maintenance") {
			t.Errorf("%d %s", status, raw)
		}
	}
	same()
	e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/alpha/maintenance", map[string]any{"containers": "stop"}, nil)
	if err := e.Nodes.TendMaintenance(t.Context()); err != nil {
		t.Fatal(err)
	}
	same()
	list := alpha.take(t).Containers
	if len(list) != 1 || list[0].Wanted != "stopped" {
		t.Fatalf("it is not stopped: %+v", list)
	}
	alpha.containers = []any{reported(cid(9), list[0].Generation, "stopped", map[string]any{"exitCode": 0})}
	alpha.report(t)
	same()
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 900, 1, map[string]any{"deployment": "d2"}))
	asked(t, e, theDeployer, "PUT", cid(2), 201, fits)
}
