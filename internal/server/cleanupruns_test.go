package server_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

type cleanupRun struct {
	ID                          string
	Node                        struct{ ID, Target string }
	DryRun                      bool
	UnusedForSeconds            int64
	AskedBy, State              string
	AskedAt                     time.Time
	LookedAt, EndedAt           *time.Time
	DueCount, DueBytes          int64
	Removed, FreedBytes, Failed int64
	Problem                     *string
	Things                      []struct{ Kind, ID, Name string }
}

type namedRun struct {
	ID               string
	Remove           bool
	UnusedForSeconds int64
}

func runsPath(target string) string { return cleanupPath(target) + "/runs" }

// cleaner is a machine whose agent does runs, at a service whose agents remove.
func cleaner(t *testing.T) (*testkit.Env, *machine) {
	t.Helper()
	e := testkit.Start(t)
	e.Nodes.RemoveUnused, e.Nodes.LogWait = true, 20*time.Millisecond
	e.Sync(t, "alpha", "beta")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	alpha.abilities = []string{"cleanup-run"}
	alpha.cleans(t, nil)
	return e, alpha
}

// named is the run in the list of the machine, nil for none.
func (m *machine) named(t *testing.T) *namedRun {
	t.Helper()
	var list struct{ Cleanup struct{ Run *namedRun } }
	m.Must(t, "", "GET", wantedPath, nil, &list, m.headers(t)...)
	return list.Cleanup.Run
}

// ran has the agent report how a run does.
func (m *machine) ran(t *testing.T, id, state string, more map[string]any) {
	t.Helper()
	run := map[string]any{"id": id, "state": state, "lookedAt": nil, "things": []any{}, "removed": 0, "freedBytes": 0, "failed": 0, "problem": nil}
	maps.Copy(run, more)
	m.cleans(t, map[string]any{"run": run})
}

func dueThings(own ...any) (out []any) {
	for i, bytes := range own {
		out = append(out, map[string]any{"kind": "image", "id": fmt.Sprint("sha256:", i), "name": fmt.Sprint("registry.qits.example.org/qits/a:", i), "ownBytes": bytes, "unusedForSeconds": 4000})
	}
	return out
}

func runsOf(t *testing.T, e *testkit.Env, target string) []cleanupRun {
	t.Helper()
	var out struct{ Runs []cleanupRun }
	e.Must(t, "qits:agent", "GET", runsPath(target), nil, &out)
	return out.Runs
}

// askRun gives a run that the agent has not taken up when the answer comes.
func askRun(t *testing.T, e *testkit.Env, body any) (r cleanupRun) {
	t.Helper()
	e.Must(t, testkit.Admin, "POST", runsPath("alpha"), body, &r)
	return r
}

func TestACleanupRun(t *testing.T) {
	e, alpha := cleaner(t)
	e.Nodes.LogWait = time.Minute
	tag, asked := alpha.tag(t), e.Clock.Now()
	got := make(chan cleanupRun, 1)
	go func() {
		var r cleanupRun
		_, _, raw := e.Call(t, testkit.Admin, "POST", runsPath("alpha"), `{"dryRun":false,"unusedFor":"2h"}`)
		_ = json.Unmarshal(raw, &r)
		got <- r
	}()
	var list struct{ Cleanup struct{ Run *namedRun } }
	e.Must(t, "", "GET", wantedPath, nil, &list, alpha.headers(t, "If-None-Match", tag, "Prefer", "wait=50")...) // it comes at once
	run := list.Cleanup.Run
	if run == nil || !run.Remove || run.UnusedForSeconds != 7200 {
		t.Fatalf("%+v", run)
	}
	alpha.ran(t, run.ID, "running", nil)
	looked := e.Clock.Now()
	things := map[string]any{"lookedAt": looked, "things": dueThings(50, 5, nil)}
	alpha.ran(t, run.ID, "running", things)
	r := <-got
	if r.ID != run.ID || r.State != "running" || r.DryRun || r.UnusedForSeconds != 7200 || r.Node.Target != "alpha" || r.AskedBy == "" || !r.AskedAt.Equal(asked) || !r.LookedAt.Equal(looked) ||
		r.EndedAt != nil || r.DueCount != 3 || r.DueBytes != 55 || len(r.Things) != 3 || r.Things[2].ID != "sha256:2" {
		t.Errorf("%+v", r)
	}

	things["removed"], things["freedBytes"], things["failed"] = 1, 50, 1
	alpha.ran(t, run.ID, "running", things)
	if r := runsOf(t, e, "alpha")[0]; r.State != "running" || r.Removed != 1 || r.FreedBytes != 50 || r.Failed != 1 || r.Things != nil {
		t.Errorf("%+v", r)
	}
	if alpha.named(t) == nil {
		t.Error("the list lacks a run that goes on")
	}
	things["removed"], things["freedBytes"] = 2, 55
	e.Clock.Add(time.Minute)
	alpha.ran(t, run.ID, "done", things)
	if alpha.named(t) != nil {
		t.Error("the list has a run that has ended")
	}
	alpha.ran(t, run.ID, "running", things) // a report from before the new list
	if r := runsOf(t, e, "alpha")[0]; r.State != "done" || r.Removed != 2 || r.FreedBytes != 55 || r.DueCount != 3 || r.EndedAt == nil || !r.EndedAt.Equal(e.Clock.Now()) || r.Problem != nil {
		t.Errorf("%+v", r)
	}
	if len(runsOf(t, e, "beta")) != 0 {
		t.Error("beta has a run")
	}
}

// Without a word it is a dry run of an hour.
func TestTheBodyOfACleanupRun(t *testing.T) {
	e, alpha := cleaner(t)
	end := func() {
		t.Helper()
		alpha.ran(t, alpha.named(t).ID, "done", nil)
	}
	for _, body := range []any{nil, `{}`, `{"dryRun":null}`, `{"dryRun":true}`} {
		if r := askRun(t, e, body); !r.DryRun || r.UnusedForSeconds != 3600 || r.State != "asked" || r.Things == nil {
			t.Errorf("%v: %+v", body, r)
		}
		if run := alpha.named(t); run == nil || run.Remove || run.UnusedForSeconds != 3600 {
			t.Errorf("%v: %+v", body, run)
		}
		end()
	}
	for text, seconds := range map[string]int64{"10m": 600, "600s": 600, "PT2H": 7200, "1d": 86400, "30d": 2592000, "1h30m": 5400} {
		if r := askRun(t, e, map[string]any{"unusedFor": text}); r.UnusedForSeconds != seconds {
			t.Errorf("%s: %+v", text, r)
		}
		end()
	}
	before := len(runsOf(t, e, "alpha"))
	for _, body := range []string{`{"unusedFor":"9m"}`, `{"unusedFor":"599s"}`, `{"unusedFor":"31d"}`, `{"unusedFor":"2592001s"}`, `{"unusedFor":"99999d"}`, `{"unusedFor":"soon"}`, `{"unusedFor":"-1h"}`, `{"unusedFor":"2027-01-01T00:00:00Z"}`,
		`{"unusedFor":3600}`, `{"dryRun":"no"}`, `[]`, `{"dryRun":false`,
		// Without a refusal these would be a run with the default of an hour.
		`{"dryRun":false,"unused_for":"7d"}`, `{"dryRun":false,"UnusedFor":"7d"}`, `{"dryRun":false,"unusedFor":""}`, `{"dryRun":false,"unusedFor":" "}`, `{"unusedFor":""}`, `{"dry_run":true}`,
		`{"dryRun":false,"unusedFor":"7d","x":"` + strings.Repeat("x", 5000) + `"}`} {
		e.Refused(t, 400, "invalid-request", testkit.Admin, "POST", runsPath("alpha"), body)
	}
	if after := len(runsOf(t, e, "alpha")); after != before || alpha.named(t) != nil {
		t.Errorf("%d runs, and %d before", after, before)
	}
}

func TestWhoMayRunACleanup(t *testing.T) {
	e, alpha := cleaner(t)
	for _, role := range []string{"qits:admin", "qits:admin-agent", "qits:desk-admin", "qits:system"} {
		e.Must(t, role, "POST", runsPath("alpha"), nil, nil)
		alpha.ran(t, alpha.named(t).ID, "done", nil)
	}
	for _, role := range []string{"qits:desk", "qits:agent", "qits:stranger"} {
		for _, body := range []any{nil, `{"dryRun":false}`} {
			if status, _, _ := e.Call(t, role, "POST", runsPath("alpha"), body); status != 403 {
				t.Errorf("%s: %d", role, status)
			}
		}
	}
	if status, _, _ := e.Call(t, "", "POST", runsPath("alpha"), nil); status != 401 {
		t.Errorf("without a sign-in: %d", status)
	}
	for _, role := range []string{"qits:admin", "qits:admin-agent", "qits:desk-admin", "qits:desk", "qits:agent"} {
		e.Must(t, role, "GET", runsPath("alpha"), nil, nil)
	}
	if n := len(runsOf(t, e, "alpha")); n != 4 {
		t.Errorf("%d runs", n)
	}
	e.Refused(t, 404, "unknown-node", testkit.Admin, "GET", runsPath("omega"), nil)
}

// What is refused is not kept: the node gets no run later.
func TestACleanupRunThatIsRefused(t *testing.T) {
	e, alpha := cleaner(t)
	const real = `{"dryRun":false}`
	refused := func(status int, code, target, body string) {
		t.Helper()
		before := count(t, e, "cleanup_run")
		e.Refused(t, status, code, testkit.Admin, "POST", runsPath(target), body)
		if after := count(t, e, "cleanup_run"); after != before {
			t.Errorf("%s: it was stored", code)
		}
	}
	refused(404, "unknown-node", "omega", real)
	refused(503, "node-away", "beta", real) // it never joined

	e.Clock.Add(61 * time.Second)
	refused(503, "node-away", "alpha", real)
	refused(503, "node-away", "alpha", `{}`)
	alpha.report(t) // it is back
	if run := alpha.named(t); run != nil {
		t.Errorf("a run starts when it is back: %+v", run)
	}
	docker := alpha.docker
	alpha.docker = nil
	alpha.report(t)
	refused(503, "node-away", "alpha", real)
	alpha.docker, alpha.abilities = docker, []string{"terminal"}
	alpha.report(t)
	refused(409, "agent-too-old", "alpha", real)
	refused(409, "agent-too-old", "alpha", `{}`)
	alpha.abilities = []string{"cleanup-run"}
	alpha.report(t)

	e.Nodes.RemoveUnused = false
	refused(409, "cleanup-off", "alpha", real)
	if run := alpha.named(t); run != nil {
		t.Errorf("%+v", run)
	}
	first := askRun(t, e, nil) // a dry run works
	e.Nodes.RemoveUnused = true
	refused(409, "cleanup-running", "alpha", real)
	alpha.ran(t, first.ID, "running", nil)
	refused(409, "cleanup-running", "alpha", `{}`)
	alpha.ran(t, first.ID, "done", nil)
	askRun(t, e, real)
}

// The agent did not hear of it in time: it must not begin when it comes back, also before anybody has noted that the run is over.
func TestACleanupRunThatIsNotTakenUp(t *testing.T) {
	e, alpha := cleaner(t)
	first := askRun(t, e, `{"dryRun":false}`)
	e.Clock.Add(90 * time.Second)
	if run := alpha.named(t); run == nil || run.ID != first.ID {
		t.Errorf("%+v", run)
	}
	e.Clock.Add(time.Second)
	if run := alpha.named(t); run != nil {
		t.Errorf("%+v", run)
	}
	alpha.report(t)
	e.Refused(t, 409, "cleanup-running", testkit.Admin, "POST", runsPath("alpha"), nil)
	e.Clock.Add(30 * time.Second)
	alpha.report(t)
	second := askRun(t, e, nil) // without waiting for the clean-up of the service
	runs := runsOf(t, e, "alpha")
	if len(runs) != 2 || runs[0].ID != second.ID || runs[1].State != "stopped" || runs[1].EndedAt == nil || !strings.Contains(str(runs[1].Problem), "did not take it up") {
		t.Errorf("%+v", runs)
	}
	alpha.ran(t, first.ID, "running", nil) // late
	if r := runsOf(t, e, "alpha")[1]; r.State != "stopped" {
		t.Errorf("%+v", r)
	}
	e.Clock.Add(2*time.Minute + time.Second)
	cleanUp(t, e)
	if r := runsOf(t, e, "alpha")[0]; r.State != "stopped" {
		t.Errorf("%+v", r)
	}
}

func TestACleanupRunWhoseAgentIsGone(t *testing.T) {
	e, alpha := cleaner(t)
	last := func(state, says string) {
		t.Helper()
		if r := runsOf(t, e, "alpha")[0]; r.State != state || says != "" && !strings.Contains(str(r.Problem), says) {
			t.Errorf("%+v, want %s: %s", r, state, says)
		}
	}
	begin := func() (r cleanupRun) {
		t.Helper()
		e.Clock.Add(time.Second)
		alpha.report(t)
		r = askRun(t, e, `{"dryRun":false}`)
		alpha.ran(t, r.ID, "running", map[string]any{"removed": 1})
		return r
	}
	// Silence. A report that repeats the last one is one all the same.
	begin()
	e.Clock.Add(9 * time.Minute)
	alpha.report(t)
	e.Clock.Add(10 * time.Minute)
	cleanUp(t, e)
	last("running", "")
	e.Clock.Add(time.Second)
	if run := alpha.named(t); run != nil {
		t.Errorf("%+v", run)
	}
	cleanUp(t, e)
	last("stopped", "not heard for 10 minutes")

	// An agent from before was put back: when the new one comes again, it must not get the run, whose id the old one has dropped.
	begin()
	alpha.cleans(t, nil)
	last("stopped", "does not know it")
	if run := alpha.named(t); run != nil {
		t.Errorf("%+v", run)
	}
	begin()
	alpha.cleanup = nil
	alpha.report(t)
	last("stopped", "does not know it")

	begin()
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha", nil, nil)
	last("stopped", "removed")
	if r := runsOf(t, e, "alpha")[0]; r.Removed != 1 {
		t.Errorf("%+v", r)
	}
	e.Clock.Add(31 * 24 * time.Hour)
	if len(runsOf(t, e, "alpha")) != 0 {
		t.Error("runs of a month ago are shown")
	}
	cleanUp(t, e)
	if n := count(t, e, "cleanup_run"); n != 0 {
		t.Errorf("%d are stored", n)
	}
}

func TestAReportOfAWrongRun(t *testing.T) {
	e, alpha := cleaner(t)
	id := askRun(t, e, nil).ID
	for what, more := range map[string]map[string]any{
		"no UUID": {"id": "1"}, "asked": {"state": "asked"}, "no state": {"state": nil}, "another state": {"state": "maybe"}, "less than none": {"removed": -1}, "negative bytes": {"freedBytes": -1},
		"negative failures": {"failed": -1}, "1001 things": {"things": dueThings(make([]any, 1001)...)}, "a negative size": {"things": dueThings(-1)},
	} {
		run := map[string]any{"id": id, "state": "running", "lookedAt": nil, "things": []any{}, "removed": 0, "freedBytes": 0, "failed": 0, "problem": nil}
		maps.Copy(run, more)
		alpha.cleanup = cleaned(e.Clock.Now(), map[string]any{"run": run})
		t.Run(what, func(t *testing.T) {
			e.Refused(t, 400, "invalid-request", "", "PUT", wantedPath, alpha.body(), alpha.headers(t)...)
		})
	}
	alpha.ran(t, rid(9), "done", nil) // of another one
	if r := runsOf(t, e, "alpha")[0]; r.State != "asked" {
		t.Errorf("%+v", r)
	}
	alpha.ran(t, id, "stopped", map[string]any{"problem": "two\nlines", "things": dueThings(make([]any, 1000)...), "lookedAt": e.Clock.Now()})
	if r := runsOf(t, e, "alpha")[0]; r.State != "stopped" || str(r.Problem) != "two lines" || r.DueCount != 1000 {
		t.Errorf("%+v", r)
	}
}

// The call waits at one task of the service, and the agent reports to the other.
func TestACleanupRunThroughTwoTasks(t *testing.T) {
	e, alpha := cleaner(t)
	other := nodes.New(&nodes.Nodes{Pool: e.Pool, Targets: e.System, Network: nodes.Default, Domain: testkit.Domain, Now: e.Clock.Now, Random: e.Random, Log: e.Nodes.Log,
		Announce: e.Nodes.Announce, Changed: e.Nodes.Changed, RemoveUnused: true, LogWait: time.Minute})
	at := &testkit.Env{URL: e.Serve(t, other, nil), Idp: e.Idp}
	go e.Nodes.Watch(t.Context(), 10*time.Millisecond)
	go other.Watch(t.Context(), 10*time.Millisecond)
	got := make(chan cleanupRun, 1)
	go func() {
		var r cleanupRun
		_, _, raw := at.Call(t, testkit.Admin, "POST", runsPath("alpha"), nil)
		_ = json.Unmarshal(raw, &r)
		got <- r
	}()
	var run *namedRun
	for deadline := time.Now().Add(20 * time.Second); run == nil; time.Sleep(5 * time.Millisecond) {
		if run = alpha.named(t); time.Now().After(deadline) {
			t.Fatal("the list has no run")
		}
	}
	alpha.ran(t, run.ID, "done", map[string]any{"lookedAt": e.Clock.Now(), "things": dueThings(7)})
	if r := <-got; r.ID != run.ID || r.State != "done" || !slices.Equal([]int64{r.DueCount, r.DueBytes, int64(len(r.Things))}, []int64{1, 7, 1}) {
		t.Errorf("%+v", r)
	}
}
