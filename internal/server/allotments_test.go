package server_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

type allotment struct {
	Node                     struct{ ID, Target string }
	Service                  string
	Applies, Waits           bool
	Percent                  *int32
	AllottedMb               *int64
	UsedMb                   int64
	NewPermanentMb, NewJobMb *int64
}

func (a allotment) String() string {
	word := func(n *int64) string {
		if n == nil {
			return "-"
		}
		return fmt.Sprint(*n)
	}
	percent := "-"
	if a.Percent != nil {
		percent = fmt.Sprint(*a.Percent)
	}
	return fmt.Sprintf("%s%% of %s: %s, used %d, permanent %s, job %s, applies %t, waits %t", percent, a.Node.Target, word(a.AllottedMb), a.UsedMb,
		word(a.NewPermanentMb), word(a.NewJobMb), a.Applies, a.Waits)
}

func allot(t *testing.T, e *testkit.Env, node, service string, percent int) (out allotment) {
	t.Helper()
	e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/"+node+"/allotments/"+service, map[string]any{"percent": percent}, &out)
	return out
}

func switched(t *testing.T, e *testkit.Env, node, state string) {
	t.Helper()
	var n struct{ AllotmentsApply bool }
	e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/"+node+"/allotments", map[string]any{"state": state}, &n)
	if n.AllotmentsApply != (state == "on") {
		t.Fatalf("%s: %+v", state, n)
	}
}

// rowOf is what a service reads of itself on a node.
func rowOf(t *testing.T, e *testkit.Env, node, service string) string {
	t.Helper()
	var list []allotment
	e.Must(t, service, "GET", "/nodes/api/allotments?node="+node+"&service="+service, nil, &list)
	if len(list) == 0 {
		return "none"
	}
	return list[0].String()
}

func shows(t *testing.T, e *testkit.Env, service, want string) {
	t.Helper()
	if got := rowOf(t, e, "alpha", service); got != want {
		t.Errorf("%s: %s, want %s", service, got, want)
	}
}

func job(memoryMb int) map[string]any { return request(memoryMb, map[string]any{"job": true}) }

func ask(t *testing.T, e *testkit.Env, caller, method, path string, body any) (int, string) {
	t.Helper()
	status, _, raw := e.Call(t, caller, method, path, body)
	var p struct{ Code, Message string }
	_ = json.Unmarshal(raw, &p)
	return status, p.Code + ": " + p.Message
}

// noRoom checks that a request is refused, and that the refusal says all of want.
func noRoom(t *testing.T, e *testkit.Env, caller, id string, body map[string]any, want ...string) {
	t.Helper()
	refusedSpace(t, e, caller, "PUT", containersPath+"/"+id, body, want...)
}

func refusedSpace(t *testing.T, e *testkit.Env, caller, method, path string, body any, want ...string) {
	t.Helper()
	status, text := ask(t, e, caller, method, path, body)
	if status != 409 || !strings.HasPrefix(text, "no-space: no space available: ") {
		t.Errorf("%s %s: %d %s", method, path, status, text)
	}
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%q lacks %q", text, w)
		}
	}
	if len(want) == 0 && strings.Contains(text, "llotment") {
		t.Errorf("%q names an allotment", text)
	}
}

func memory(t *testing.T, e *testkit.Env, caller, id string, mb int) {
	t.Helper()
	e.Must(t, caller, "PUT", containersPath+"/"+id+"/memory", map[string]any{"memoryMb": mb}, nil)
}

func givenUp(t *testing.T, e *testkit.Env, caller, id string) {
	t.Helper()
	e.Must(t, caller, "DELETE", containersPath+"/"+id, nil, nil)
}

// alphaOf is a node with 10000 MiB for containers whose allotments apply.
func alphaOf(t *testing.T, releasesPercent, workspacesPercent int) (*testkit.Env, *machine) {
	t.Helper()
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 10000)
	allot(t, e, "alpha", releases, releasesPercent)
	allot(t, e, "alpha", workspaces, workspacesPercent)
	switched(t, e, "alpha", "on")
	return e, alpha
}

// Until they are switched on, allotments change nothing, and are shown.
func TestAllotmentsAreOnlyShownUntilTheyAreOn(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	withDocker(t, e, 1, "alpha", 10000)
	has(e, t, workspaces, cid(1), request(6000, nil))
	shows(t, e, workspaces, "-% of alpha: -, used 6000, permanent 4000, job 4000, applies false, waits false")
	if got := allot(t, e, "alpha", workspaces, 55).String(); got != "55% of alpha: 5500, used 6000, permanent 4000, job 4000, applies false, waits false" {
		t.Error(got)
	}
	has(e, t, workspaces, cid(2), request(3000, nil)) // past its percentage
	has(e, t, releases, cid(3), request(500, nil))    // without one
	noRoom(t, e, releases, cid(4), job(600))          // and nobody waits for it
	if n := count(t, e, "memory_turn"); n != 0 {
		t.Errorf("%d turns", n)
	}
	switched(t, e, "alpha", "on")
	shows(t, e, workspaces, "55% of alpha: 5500, used 9000, permanent 0, job 500, applies true, waits false")
	shows(t, e, releases, "-% of alpha: -, used 500, permanent 0, job 0, applies true, waits false")
	noRoom(t, e, releases, cid(4), job(100), "has free is 0 MiB for "+releases, "The service has no allotment on the node alpha")
	noRoom(t, e, "dev-qits-other", cid(4), request(100, nil), "no allotment")
	switched(t, e, "alpha", "off")
	has(e, t, releases, cid(4), job(100))
}

func TestAPermanentContainerNeverPassesTheAllotment(t *testing.T) {
	e, alpha := alphaOf(t, 45, 55)
	has(e, t, workspaces, cid(1), request(3000, nil))
	has(e, t, workspaces, cid(2), request(2000, map[string]any{"job": false}))
	shows(t, e, workspaces, "55% of alpha: 5500, used 5000, permanent 500, job 5000, applies true, waits false")
	noRoom(t, e, workspaces, cid(3), request(501, nil), "501 MiB were asked for", "has free is 500 MiB for "+workspaces, "Its allotment on the node alpha is the reason: 55 %, which is 5500 MiB", "5000 MiB")
	noRoom(t, e, workspaces, cid(3), request(501, map[string]any{"node": "alpha"}), "Its allotment")
	refusedSpace(t, e, workspaces, "PUT", containersPath+"/"+cid(2)+"/memory", map[string]any{"memoryMb": 2501}, "Its allotment")
	noRoom(t, e, workspaces, cid(2), request(2501, map[string]any{"image": "another"}), "Its allotment")
	memory(t, e, workspaces, cid(2), 2500)
	if n := count(t, e, "memory_turn"); n != 0 { // the allotment is no want of memory
		t.Errorf("%d turns", n)
	}

	// A start, also by a person, and a request by one: the container stays the service's.
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", nil), reported(cid(2), 1, "exited", nil)}
	alpha.report(t)
	has(e, t, workspaces, cid(3), request(1000, nil))
	for _, caller := range []string{workspaces, testkit.Admin} {
		refusedSpace(t, e, caller, "POST", containersPath+"/"+cid(2)+"/start", nil, "Its allotment")
	}
	noRoom(t, e, testkit.Admin, cid(1), request(4501, nil), "Its allotment")

	// What a person requests counts for nobody.
	has(e, t, testkit.Admin, cid(4), request(5000, nil))
	shows(t, e, workspaces, "55% of alpha: 5500, used 4000, permanent 1000, job 1000, applies true, waits false")

	// A container that becomes another service's counts for that one, and so does a job that becomes permanent.
	noRoom(t, e, releases, cid(1), request(4501, map[string]any{"image": "another"}), "has free is 4000 MiB for "+releases, "Its allotment")
	allot(t, e, "alpha", releases, 20)
	noRoom(t, e, releases, cid(1), request(3000, map[string]any{"image": "another"}), "has free is 2000 MiB for "+releases)
	allot(t, e, "alpha", releases, 0)
	has(e, t, releases, cid(5), job(500))
	noRoom(t, e, releases, cid(5), request(500, nil), "0 %")
}

// Requests at one moment through two tasks of the service do not pass it together.
func TestManyRequestsAtOnceDoNotPassTheAllotment(t *testing.T) {
	e, _ := alphaOf(t, 45, 55)
	url := e.Serve(t, another(e), nil)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			at := e.URL
			if i%2 == 0 {
				at = url
			}
			via(t, e, at, workspaces, "PUT", containersPath+"/"+cid(i+1), request(1000, nil))
		})
	}
	wg.Wait()
	shows(t, e, workspaces, "55% of alpha: 5500, used 5000, permanent 500, job 5000, applies true, waits false")
}

func another(e *testkit.Env) *nodes.Nodes {
	was := e.Nodes
	return nodes.New(&nodes.Nodes{Pool: was.Pool, Targets: was.Targets, Network: was.Network, Domain: was.Domain, Now: was.Now, Random: was.Random, Log: was.Log,
		Announce: was.Announce, Changed: was.Changed, Happened: was.Happened})
}

// With the numbers of ws-proof: 40960 MiB, of which workspaces have all that they can get.
func TestAReleaseStepGetsMemoryBesideWorkspaces(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 40960)
	allot(t, e, "alpha", releases, 45)
	allot(t, e, "alpha", workspaces, 55)
	switched(t, e, "alpha", "on")
	for i, mb := range []int{6144, 6144, 6144, 4096} {
		has(e, t, workspaces, cid(i+1), request(mb, nil))
	}
	noRoom(t, e, workspaces, cid(5), request(16, nil), "55 %, which is 22528 MiB")
	has(e, t, releases, cid(6), job(128))
	alpha.take(t)
	alpha.containers = []any{reported(cid(6), 1, "running", nil)}
	alpha.report(t)
	memory(t, e, releases, cid(6), 18432)
	shows(t, e, releases, "45% of alpha: 18432, used 18432, permanent 0, job 0, applies true, waits false")
}

// Either service fills a node of 50:50 with jobs, and the other one gets it in turn.
func TestTheJobsOfTwoServicesTakeTurns(t *testing.T) {
	e, _ := alphaOf(t, 50, 50)
	turn := func(first, second string, from int) {
		t.Helper()
		for i := range 5 {
			has(e, t, first, cid(from+i), job(2000))
		}
		noRoom(t, e, second, cid(from+5), job(2000))
		shows(t, e, second, "50% of alpha: 5000, used 0, permanent 0, job 0, applies true, waits true")
		givenUp(t, e, first, cid(from))
		noRoom(t, e, first, cid(from+6), job(16), "has free is 0 MiB for "+first, "is used up", "the turn of "+second)
		shows(t, e, first, "50% of alpha: 5000, used 8000, permanent 0, job 0, applies true, waits false")
		has(e, t, second, cid(from+5), job(2000))
		shows(t, e, second, "50% of alpha: 5000, used 2000, permanent 0, job 0, applies true, waits false")
		givenUp(t, e, first, cid(from+1))
		has(e, t, first, cid(from+6), job(2000)) // nobody waits
		for _, i := range []int{2, 3, 4, 6} {
			givenUp(t, e, first, cid(from+i))
		}
		for i := range 4 {
			has(e, t, second, cid(from+10+i), job(2000)) // to 100 %
		}
		for _, i := range []int{5, 10, 11, 12, 13} {
			givenUp(t, e, second, cid(from+i))
		}
	}
	turn(releases, workspaces, 100)
	turn(workspaces, releases, 200)
}

// The turn of a service is kept in the database, for 3 minutes after it asked last. Only its own container ends it.
func TestHowLongATurnLasts(t *testing.T) {
	e, _ := alphaOf(t, 50, 50)
	has(e, t, releases, cid(1), job(8000))
	noRoom(t, e, workspaces, cid(2), request(4000, nil))
	has(e, t, workspaces, cid(3), request(500, nil)) // a smaller one does not end it
	blocked := func(what string) {
		t.Helper()
		noRoom(t, e, releases, cid(9), job(100), "the turn of "+workspaces)
		if t.Failed() {
			t.Fatal(what)
		}
	}
	blocked("asked")
	was := e.URL
	e.URL = e.Serve(t, another(e), nil)
	blocked("another task, as after a restart")
	e.URL = was
	step := func(d time.Duration) {
		e.Clock.Set(e.Clock.Now().Add(d))
	}
	fresh := func() { // the node goes on reporting
		e.Exec(t, "UPDATE docker_agent SET last_call_at = $1", e.Clock.Now())
		e.Exec(t, "UPDATE node_resources SET received_at = $1", e.Clock.Now())
	}
	step(2 * time.Minute)
	fresh()
	noRoom(t, e, workspaces, cid(2), request(4000, nil)) // asks again
	step(2*time.Minute + 59*time.Second)
	fresh()
	blocked("4:59 after the first, 2:59 after the last")
	step(time.Second)
	fresh()
	has(e, t, releases, cid(4), job(100))
	if n := count(t, e, "memory_turn"); n != 0 {
		t.Errorf("%d turns", n)
	}

	noRoom(t, e, workspaces, cid(2), request(4000, nil))
	blocked("again")
	givenUp(t, e, releases, cid(1))
	has(e, t, workspaces, cid(2), request(4000, nil))
	has(e, t, releases, cid(5), job(5000)) // served, so that it is nobody's turn

	// What could never fit there waits for nothing, and a service that has used up its own has no turn.
	givenUp(t, e, workspaces, cid(2))
	noRoom(t, e, workspaces, cid(6), job(10001))
	noRoom(t, e, releases, cid(6), job(9000))
	if n := count(t, e, "memory_turn"); n != 0 {
		t.Errorf("%d turns", n)
	}
	// Switched off and on again, nobody has a turn.
	noRoom(t, e, workspaces, cid(6), job(9000))
	switched(t, e, "alpha", "off")
	switched(t, e, "alpha", "on")
	has(e, t, releases, cid(7), job(100))
}

// A service that waits stops nothing that has begun.
func TestAJobThatRunsGrowsWhileAnotherServiceWaits(t *testing.T) {
	e, alpha := alphaOf(t, 50, 50)
	has(e, t, releases, cid(1), job(6000))
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", nil)}
	alpha.report(t)
	noRoom(t, e, workspaces, cid(2), request(5000, nil))
	memory(t, e, releases, cid(1), 128)
	memory(t, e, releases, cid(1), 7000)
	noRoom(t, e, releases, cid(3), job(100), "the turn of "+workspaces)
	has(e, t, releases, cid(1), map[string]any{"consumer": "tests", "image": "another", "memoryMb": 7500, "job": true}) // its next generation too
	refusedSpace(t, e, releases, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": 10001})         // only what is free

	// Nor does an allotment that is lower, or gone.
	allot(t, e, "alpha", releases, 1)
	memory(t, e, releases, cid(1), 7600)
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha/allotments/"+releases, nil, nil)
	memory(t, e, releases, cid(1), 7700)
	noRoom(t, e, releases, cid(3), job(100), "no allotment")
}

func TestALowerAllotmentStopsNothing(t *testing.T) {
	e, alpha := alphaOf(t, 45, 55)
	has(e, t, workspaces, cid(1), request(5000, nil))
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", nil)}
	alpha.report(t)
	revision := alpha.take(t).Revision
	allot(t, e, "alpha", workspaces, 10)
	shows(t, e, workspaces, "10% of alpha: 1000, used 5000, permanent 0, job 5000, applies true, waits false")
	if c := view(t, e, cid(1)); c.State != "running" || c.Wanted != "running" || c.MemoryMb != 5000 {
		t.Errorf("%+v", c)
	}
	if now := alpha.take(t); now.Revision != revision || len(now.Containers) != 1 || now.Containers[0].Wanted != "running" {
		t.Errorf("the node is told %+v", now)
	}
	refusedSpace(t, e, workspaces, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": 5001}, "Its allotment")
	memory(t, e, workspaces, cid(1), 4000)
	has(e, t, workspaces, cid(1), request(4000, map[string]any{"image": "another"}))
}

// Without a named node a container goes to the one with the most free memory of those where its service may have it.
func TestTheAllotmentsChooseTheNode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	withDocker(t, e, 1, "alpha", 10000)
	withDocker(t, e, 2, "beta", 5000)
	switched(t, e, "alpha", "on")
	place := func(caller, id string, body map[string]any, want string) {
		t.Helper()
		has(e, t, caller, id, body)
		if c := view(t, e, id); c.Node.Target != want {
			t.Errorf("%s is on %s, not %s", id, c.Node.Target, want)
		}
	}
	place(workspaces, cid(1), request(1000, nil), "beta")
	allot(t, e, "alpha", workspaces, 50)
	place(workspaces, cid(2), request(5000, nil), "alpha")
	place(workspaces, cid(3), request(4000, nil), "beta")
	noRoom(t, e, workspaces, cid(4), request(1000, nil), "Its allotment on the node alpha")

	// Once they apply anywhere, a target that is new takes nothing until somebody says whose it is.
	e.Sync(t, "alpha", "beta", "gamma")
	withDocker(t, e, 3, "gamma", 90000)
	noRoom(t, e, workspaces, cid(4), request(1000, nil), "no allotment on the node gamma")
	allot(t, e, "gamma", workspaces, 100)
	place(workspaces, cid(4), request(1000, nil), "gamma")
	if got := rowOf(t, e, "beta", workspaces); !strings.Contains(got, "applies false") {
		t.Error(got)
	}
}

func TestAllotmentsWithWrongValues(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	path := "/nodes/api/nodes/alpha/allotments"
	if got := allot(t, e, "alpha", releases, 100).String(); got != "100% of alpha: -, used 0, permanent -, job -, applies false, waits false" {
		t.Error(got) // nothing was measured
	}
	for _, wrong := range []string{`{"percent":-1}`, `{"percent":101}`, `{"percent":null}`, `{}`, `{"percent":1.5}`} {
		e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", path+"/"+releases, wrong)
	}
	e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", path+"/a%20b", `{"percent":1}`)
	for _, wrong := range []string{`{}`, `{"state":"maybe"}`, `{"state":null}`} {
		e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", path, wrong)
	}
	e.Refused(t, 404, "unknown-node", testkit.Admin, "PUT", "/nodes/api/nodes/nowhere/allotments", `{"state":"on"}`)
	e.Refused(t, 404, "unknown-node", testkit.Admin, "PUT", "/nodes/api/nodes/nowhere/allotments/x", `{"percent":1}`)
	e.Refused(t, 404, "unknown-node", testkit.Admin, "DELETE", "/nodes/api/nodes/nowhere/allotments/x", nil)
	e.Refused(t, 404, "unknown-node", testkit.Admin, "GET", "/nodes/api/allotments?node=nowhere", nil)
	for _, c := range [][2]string{{"PUT", path}, {"PUT", path + "/x"}, {"DELETE", path + "/x"}} {
		if status, _, _ := e.Call(t, "qits:agent", c[0], c[1], `{}`); status != 403 {
			t.Errorf("%s %s by an agent: %d", c[0], c[1], status)
		}
	}
}

// A service that was refused hears on the live stream when it is worth asking again: of its allotment, and of its turn.
func TestTheLiveStreamSaysWhatAServiceCanGet(t *testing.T) {
	e, _ := alphaOf(t, 50, 50)
	s := listen(t, e, e.URL, releases).ready()
	row := func(service, want string) func(string) bool {
		return func(string) bool {
			for _, a := range s.rows[testkit.ID(1)].Services {
				if a.Service == service && a.String() == want {
					return s.rows[testkit.ID(1)].AllotmentsApply
				}
			}
			return false
		}
	}
	has(e, t, releases, cid(1), job(9000))
	s.until("used up", row(releases, "50% of alpha: 5000, used 9000, permanent 0, job 1000, applies true, waits false"))
	noRoom(t, e, workspaces, cid(2), request(3000, nil))
	s.until("another service waits", row(releases, "50% of alpha: 5000, used 9000, permanent 0, job 0, applies true, waits false"))
	if !row(workspaces, "50% of alpha: 5000, used 0, permanent 1000, job 1000, applies true, waits true")("") {
		t.Errorf("%+v", s.rows[testkit.ID(1)])
	}
	allot(t, e, "alpha", workspaces, 0) // which is not below its allotment then
	s.until("nobody waits", row(releases, "50% of alpha: 5000, used 9000, permanent 0, job 1000, applies true, waits false"))
	allot(t, e, "alpha", releases, 95)
	s.until("a higher allotment", row(releases, "95% of alpha: 9500, used 9000, permanent 500, job 1000, applies true, waits false"))
}

// A lower limit that waits (nodes-69) leaves the larger one counted, for the allotment as for the node.
func TestALimitThatWaitsToGoDownCountsForTheAllotment(t *testing.T) {
	e, alpha := alphaOf(t, 45, 55)
	has(e, t, workspaces, cid(1), request(4000, nil))
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", limited(4000, 1))}
	alpha.report(t)
	memory(t, e, workspaces, cid(1), 1000)
	shows(t, e, workspaces, "55% of alpha: 5500, used 4000, permanent 1500, job 6000, applies true, waits false")
	noRoom(t, e, workspaces, cid(2), request(1501, nil), "Its allotment", "5500 MiB, and its other containers have 4000 MiB")

	// Another limit is lowered before the agent said that it was ever in force: nobody knows which one is there.
	memory(t, e, workspaces, cid(1), 5000)
	memory(t, e, workspaces, cid(1), 1000)
	shows(t, e, workspaces, "55% of alpha: 5500, used 5000, permanent 500, job 5000, applies true, waits false")
	noRoom(t, e, workspaces, cid(2), request(501, nil), "Its allotment", "5000 MiB")

	// What it still has it may have back, also with a lower allotment. More is refused.
	allot(t, e, "alpha", workspaces, 20)
	memory(t, e, workspaces, cid(1), 5000)
	refusedSpace(t, e, workspaces, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": 5001}, "Its allotment")
	allot(t, e, "alpha", workspaces, 55)
	memory(t, e, workspaces, cid(1), 1000)
	alpha.containers = []any{reported(cid(1), 1, "running", limited(1000, 6))}
	alpha.report(t)
	shows(t, e, workspaces, "55% of alpha: 5500, used 1000, permanent 4500, job 9000, applies true, waits false")
	has(e, t, workspaces, cid(2), request(4500, nil))
}

// A refusal names the free memory to wait for only when that is what helps.
func TestARefusalByAnAllotmentNamesNoFreeMemory(t *testing.T) {
	e, _ := alphaOf(t, 50, 50)
	node := testkit.ID(1)
	onAlpha := map[string]any{"node": "alpha"}
	put := func(caller, path string, body map[string]any) noSpace {
		t.Helper()
		p := refusedMemory(t, e, caller, "PUT", containersPath+"/"+path, body)
		if p.Code != "no-space" {
			t.Fatalf("%+v", p)
		}
		return p
	}
	needs := func(p noSpace, mb int64) {
		t.Helper()
		if p.FreeMemoryNeededMb == nil || *p.FreeMemoryNeededMb != mb {
			t.Errorf("%s: needs %v, want %d", p.Message, p.FreeMemoryNeededMb, mb)
		}
	}
	inVain := func(p noSpace, named bool) {
		t.Helper()
		if p.FreeMemoryNeededMb != nil || named != (p.Node != nil && *p.Node == node) {
			t.Errorf("%+v", p)
		}
	}
	has(e, t, workspaces, cid(1), request(2000, nil))
	inVain(put(workspaces, cid(2), request(3001, nil)), false)
	inVain(put(workspaces, cid(2), request(3001, onAlpha)), true)
	inVain(put(workspaces, cid(1)+"/memory", map[string]any{"memoryMb": 5001}), true)

	// Free memory is the reason: a job past the allotment, one that runs, and a permanent container below it.
	has(e, t, releases, cid(3), job(7000))
	needs(put(workspaces, cid(2), request(3000, nil)), 3000)
	needs(put(workspaces, cid(1)+"/memory", map[string]any{"memoryMb": 5000}), 3000)
	needs(put(releases, cid(3)+"/memory", map[string]any{"memoryMb": 8500}), 1500)

	// Now it is the turn of the workspaces, whatever is free.
	inVain(put(releases, cid(4), job(500)), false)
	inVain(put(releases, cid(4), job(5000)), false)
}

// With a node whose allotment refuses and another one without the memory, no number would be right: the first may have that much free.
func TestARefusalOfTwoNodes(t *testing.T) {
	e, _ := alphaOf(t, 50, 10)
	e.Sync(t, "alpha", "beta")
	withDocker(t, e, 2, "beta", 2000)
	switched(t, e, "beta", "off")
	if p := refusedMemory(t, e, workspaces, "PUT", containersPath+"/"+cid(1), request(3000, nil)); p.FreeMemoryNeededMb != nil || p.Node != nil {
		t.Errorf("%+v", p)
	}
}

// The same when the allotment is the reason: only the rows of the nodes that can take it count.
func TestARefusalByAnAllotmentNamesTheNodesThatCount(t *testing.T) {
	e, alpha := alphaOf(t, 50, 10)
	e.Sync(t, "alpha", "beta")
	alpha.docker.(map[string]any)["kvm"] = true
	alpha.report(t)
	withDocker(t, e, 2, "beta", 9000)
	switched(t, e, "beta", "off")
	p := refusedMemory(t, e, workspaces, "PUT", containersPath+"/"+cid(1), request(3000, map[string]any{"devices": []string{"/dev/kvm"}}))
	if p.FreeMemoryNeededMb != nil || p.Node == nil || *p.Node != testkit.ID(1) || p.Nodes != nil || !strings.Contains(p.Message, "Its allotment") {
		t.Errorf("%+v", p)
	}
}
