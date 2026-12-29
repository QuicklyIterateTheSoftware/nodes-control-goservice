package server_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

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
	var r []struct{ ContainerMemory map[string]int64 }
	e.Must(t, testkit.Admin, "GET", "/nodes/api/resources", nil, &r)
	if m := r[0].ContainerMemory; m["limitsBytes"] != 0 || m["freeBytes"] != 4000*mebi {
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
	tooMuch(t, e, theDeployer, "PUT", cid(1), of("one", 1501, 1, nil), "no allotment")
	allot(t, e, "alpha", theDeployer, 50)
	tooMuch(t, e, testkit.Admin, "PUT", cid(1)+"/replicas", map[string]any{"replicas": 2}, "3000 MiB were asked for", "for 2 of the tasks of one")
	asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 2000, 1, nil))
	hasServices(t, e, "alpha", theDeployer, 2000, 2000, 0)
	text := asked(t, e, theDeployer, "PUT", cid(1), 200, of("one", 2000, 1, nil)) // the same again, whatever is left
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

	// One that was scaled to 0 takes nothing, so that its start is asked for.
	alpha.says(t, tasked(cid(2), "two", 1, "running", nil, onMachine("t9", 1, "m1")))
	asked(t, e, theDeployer, "PUT", cid(2)+"/replicas", 200, map[string]any{"replicas": 0})
	alpha.says(t, tasked(cid(2), "two", 2, "stopped", "healthy"))
	tooMuch(t, e, theDeployer, "PUT", cid(2)+"/replicas", map[string]any{"replicas": 1}, "1800 MiB")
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
	e, alpha, beta := twoManagers(t) // and m3, which is no node here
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

	// One with a volume stays where that is, and beta's allotments decide nothing.
	beta.swarm.names = []any{"data"}
	beta.report(t)
	data := map[string]any{"volumes": []any{map[string]any{"name": "data", "path": "/data"}}}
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
	asked(t, e, theDeployer, "PUT", cid(1), 201, of("one", 500, 1, nil))
	s.until("the service counts", used("used 500, permanent 1500, job 4000"))
	alpha.says(t, tasked(cid(1), "one", 1, "running", "healthy", onMachine("t1", 1, "m1")))
	alpha.limitInDocker(t, map[string]int{cid(1): 700})
	s.until("somebody gave it more with Docker", used("used 700, permanent 1300, job 4000"))
	if again := listen(t, e, e.URL, theDeployer).ready(); again.rows[testkit.ID(1)].Services[0].UsedMb != 700 {
		t.Errorf("%+v", again.rows[testkit.ID(1)])
	}
}
