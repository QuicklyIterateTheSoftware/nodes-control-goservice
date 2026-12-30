package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	"qits.wohlben.eu/qits-eventstream-golib"
)

var happenings = []string{nodes.NodeLost, nodes.NodeBack, nodes.NodeMaintenanceStarted, nodes.NodeMaintenanceEnded, nodes.NodeOomKilled}

// happened is what was published of the nodes since the last look, a line for each event with some fields of its payload.
func happened(t *testing.T, e *testkit.Env, fields ...string) string {
	t.Helper()
	var out []string
	for _, event := range e.Events.Take(happenings...) {
		out = append(out, event.Name+" "+fieldsOf(t, event, fields...))
	}
	return strings.Join(out, "\n")
}

func fieldsOf(t *testing.T, event eventstream.Event, fields ...string) string {
	t.Helper()
	raw, err := json.Marshal(event.Payload)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, field := range append([]string{"nodeName"}, fields...) {
		value, ok := payload[field]
		if !ok {
			t.Errorf("%s has no %s: %s", event.Name, field, raw)
		}
		out = append(out, fmt.Sprint(value))
	}
	return strings.Join(out, " ")
}

// watch looks at the contacts every 30 s for some time, in which these nodes call. Each is called by its number.
func watch(t *testing.T, e *testkit.Env, network *nodes.Nodes, by time.Duration, calling ...int) {
	t.Helper()
	for range by / (30 * time.Second) {
		e.Clock.Add(30 * time.Second)
		for _, n := range calling {
			e.Report(t, testkit.ID(n), machineOf(n), 27812, nil)
		}
		if err := network.WatchContacts(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
}

func machineOf(n int) string { return fmt.Sprintf("machine %d", n) }

// threeNodes have joined, and call.
func threeNodes(t *testing.T) *testkit.Env {
	t.Helper()
	e := testkit.Start(t)
	e.Sync(t, "alpha", "laptop", "nas")
	for n, name := range []string{"alpha", "laptop", "nas"} {
		e.Join(t, name, machineOf(n+1))
	}
	watch(t, e, e.Nodes, 10*time.Minute, 1, 2, 3)
	e.Events.Take()
	return e
}

func want(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s:\n%s\nwant:\n%s", what, got, want)
	}
}

func TestALostNodeIsToldOnce(t *testing.T) {
	e := threeNodes(t)
	var since time.Time // the calls are noted every 30 s at most
	if err := e.Pool.QueryRow(t.Context(), "SELECT last_contact_at FROM node WHERE id = $1", testkit.ID(2)).Scan(&since); err != nil {
		t.Fatal(err)
	}
	since = since.UTC()
	watch(t, e, e.Nodes, 4*time.Minute, 1, 3)
	want(t, "before five minutes", happened(t, e), "")
	watch(t, e, e.Nodes, 20*time.Minute, 1, 3)
	want(t, "after them", happened(t, e, "nodeId", "lastContactAt", "maintenance"), "NodeLost laptop "+testkit.ID(2)+" "+since.Format(time.RFC3339)+" <nil>")
	watch(t, e, e.Nodes, time.Minute, 1, 2, 3)
	want(t, "when it calls", happened(t, e, "lostSince", "backAt"),
		"NodeBack laptop "+since.Format(time.RFC3339)+" "+e.Clock.Now().Add(-30*time.Second).Format(time.RFC3339))
	watch(t, e, e.Nodes, 20*time.Minute, 1, 2, 3)
	want(t, "afterwards", happened(t, e), "")
}

func TestAShortSilenceIsNoLoss(t *testing.T) {
	e := threeNodes(t)
	for range 5 {
		watch(t, e, e.Nodes, 4*time.Minute, 1, 3)
		watch(t, e, e.Nodes, 30*time.Second, 1, 2, 3)
	}
	want(t, "a node with a bad line", happened(t, e), "")

	// Its other process still calls.
	for range 20 {
		e.Clock.Add(30 * time.Second)
		e.Exec(t, "INSERT INTO docker_agent (node_id, last_call_at) VALUES ($1, $2) ON CONFLICT (node_id) DO UPDATE SET last_call_at = $2", testkit.ID(2), e.Clock.Now())
		e.Report(t, testkit.ID(1), machineOf(1), 27812, nil)
		e.Report(t, testkit.ID(3), machineOf(3), 27812, nil)
		if err := e.Nodes.WatchContacts(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	want(t, "a node of which one process calls", happened(t, e), "")
}

// Nothing is lost because this service was away: after its start, and after it could not look, everybody has five minutes.
func TestAServiceThatWasAwayLosesNobody(t *testing.T) {
	e := threeNodes(t)
	e.Clock.Add(time.Hour) // the service is down
	restarted := another(e)
	watch(t, e, restarted, 4*time.Minute+30*time.Second, 1)
	watch(t, e, restarted, time.Minute, 1, 2)
	want(t, "after a restart", happened(t, e), "NodeLost nas")
	watch(t, e, restarted, time.Minute, 1, 2, 3)
	want(t, "after a restart", happened(t, e), "NodeBack nas")

	e.Clock.Add(time.Hour) // its machine sleeps
	watch(t, e, restarted, 4*time.Minute, 1)
	watch(t, e, restarted, 30*time.Second, 1, 2, 3)
	want(t, "after a sleep", happened(t, e), "")

	watch(t, e, restarted, time.Hour) // nobody gets through
	want(t, "while nobody calls", happened(t, e), "")
	watch(t, e, restarted, 4*time.Minute, 1)
	watch(t, e, restarted, 30*time.Second, 1, 2, 3)
	want(t, "when the way is free again", happened(t, e), "")
}

func TestAnUpdateOfTheAgentIsNoLoss(t *testing.T) {
	e := threeNodes(t)
	e.Exec(t, `INSERT INTO agent_update (node_id, asked_at, installed, offered_at, offered_build, offered_version, platform_host, silent, updater, wanted_at, wanted_build)
		VALUES ($1, $2, 'old', $2, 'new', '2026.1230.1', false, false, 'agent', $2, 'new')`, testkit.ID(2), e.Clock.Now())
	watch(t, e, e.Nodes, 14*time.Minute, 1, 3)
	want(t, "during the update", happened(t, e), "")
	watch(t, e, e.Nodes, 2*time.Minute, 1, 3)
	want(t, "when it takes too long", happened(t, e), "NodeLost laptop")
}

// atOnce has two tasks do the same. Nobody can write to the table until both want to, so both have found the same to be told before either tells it.
func atOnce(t *testing.T, e *testkit.Env, other *nodes.Nodes, table string, do func(*nodes.Nodes) error) {
	t.Helper()
	hold, err := e.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback(context.WithoutCancel(t.Context())) //nolint:errcheck // after a commit there is nothing to roll back
	if _, err := hold.Exec(t.Context(), "LOCK TABLE "+table+" IN EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	var both sync.WaitGroup
	for _, network := range []*nodes.Nodes{e.Nodes, other} {
		both.Go(func() {
			if err := do(network); err != nil {
				t.Error(err)
			}
		})
	}
	waiting := 0
	for until := time.Now().Add(10 * time.Second); waiting < 2 && time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
		if err := hold.QueryRow(t.Context(), "SELECT count(*) FROM pg_locks WHERE NOT granted AND relation = $1::regclass", table).Scan(&waiting); err != nil {
			t.Error(err)
			break
		}
	}
	if waiting != 2 {
		t.Errorf("%d tasks want to write to %s, not both", waiting, table)
	}
	if err := hold.Commit(t.Context()); err != nil {
		t.Error(err)
	}
	both.Wait()
}

func TestTwoTasksTellALossOnce(t *testing.T) {
	e := threeNodes(t)
	// Both tasks have listened for long, and laptop is silent for four minutes.
	other := another(e)
	for i := range 20 {
		e.Clock.Add(30 * time.Second)
		for n := 1; n <= 3; n++ {
			if n != 2 || i < 12 {
				e.Report(t, testkit.ID(n), machineOf(n), 27812, nil)
			}
		}
		for _, network := range []*nodes.Nodes{e.Nodes, other} {
			if err := network.WatchContacts(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
	}
	want(t, "before five minutes", happened(t, e), "")
	look := func(network *nodes.Nodes) error { return network.WatchContacts(t.Context()) }
	e.Clock.Add(time.Minute)
	e.Report(t, testkit.ID(1), machineOf(1), 27812, nil)
	e.Report(t, testkit.ID(3), machineOf(3), 27812, nil)
	atOnce(t, e, other, "node_lost", look)
	want(t, "the loss", happened(t, e), "NodeLost laptop")

	e.Report(t, testkit.ID(2), machineOf(2), 27812, nil)
	atOnce(t, e, other, "node_lost", look)
	want(t, "the return", happened(t, e), "NodeBack laptop")
}

func TestTwoTasksTellTheEndOfAMaintenanceOnce(t *testing.T) {
	e := threeNodes(t)
	maintain(t, e, "laptop", map[string]any{"until": "1h"})
	want(t, "the start", happened(t, e), "NodeMaintenanceStarted laptop")
	e.Clock.Add(time.Hour + time.Second)
	atOnce(t, e, another(e), "network", func(network *nodes.Nodes) error { return network.TendMaintenance(t.Context()) })
	want(t, "the end", happened(t, e), "NodeMaintenanceEnded laptop")
}

func TestTwoTasksPublishOnce(t *testing.T) {
	e := threeNodes(t)
	e.Events.Fail(errors.New("no stream"))
	maintain(t, e, "nas", nil)
	e.Events.Fail(nil)
	atOnce(t, e, another(e), "happening", func(network *nodes.Nodes) error { return network.TellHappenings(t.Context()) })
	want(t, "both tasks", happened(t, e), "NodeMaintenanceStarted nas")
}

func TestAMaintenanceIsAnnounced(t *testing.T) {
	e := threeNodes(t)
	from := e.Clock.Now()
	maintain(t, e, "laptop", map[string]any{"until": "2h", "reason": "kernel upgrade", "containers": "stop"})
	want(t, "the start", happened(t, e, "nodeId", "startedAt", "until", "reason", "containers", "startedBy"),
		"NodeMaintenanceStarted laptop "+testkit.ID(2)+" "+from.Format(time.RFC3339)+" "+from.Add(2*time.Hour).Format(time.RFC3339)+" kernel upgrade stop "+testkit.Admin)
	maintain(t, e, "laptop", map[string]any{"until": "1h", "reason": "kernel upgrade"})
	want(t, "another end", happened(t, e), "")
	watch(t, e, e.Nodes, 6*time.Minute, 1, 3)
	if got := happened(t, e, "maintenance"); !strings.HasPrefix(got, "NodeLost laptop map[reason:kernel upgrade since:") {
		t.Errorf("a loss in the maintenance: %s", got)
	}
	e.Clock.Set(from.Add(time.Hour + time.Second))
	for range 2 {
		tendWindows(t, e)
	}
	want(t, "the end by itself", happened(t, e, "endedBy", "endedAt"), "NodeMaintenanceEnded laptop <nil> "+from.Add(time.Hour+time.Second).Format(time.RFC3339))

	maintain(t, e, "nas", nil)
	want(t, "one without an end", happened(t, e, "until", "reason"), "NodeMaintenanceStarted nas <nil> <nil>")
	endMaintenance(t, e, "nas")
	want(t, "ended by a person", happened(t, e, "endedBy"), "NodeMaintenanceEnded nas "+testkit.Admin)

	recurs(t, e, "nas", "00:00", "00:00")
	want(t, "a recurring one", happened(t, e, "startedBy"), "NodeMaintenanceStarted nas <nil>")
}

func TestAKillForMemoryIsAnnounced(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	has(e, t, workspaces, cid(1), request(1000, map[string]any{"reference": "step 7"}))
	alpha.runs(t)
	kill := func(id string, more map[string]any) {
		t.Helper()
		body := map[string]any{"outOfMemory": true, "startedAt": e.Clock.Now().Add(-time.Minute)}
		for k, v := range more {
			body[k] = v
		}
		state := "exited"
		if body["finishedAt"] == nil {
			state = "running"
		}
		alpha.containers = []any{reported(id, 1, state, body)}
		alpha.report(t)
	}
	e.Events.Take()
	ended := e.Clock.Now().Add(-10 * time.Second)
	started := ended.Add(-time.Minute)
	kill(cid(1), map[string]any{"startedAt": started, "finishedAt": ended, "exitCode": 137})
	want(t, "the kill", happened(t, e, "containerId", "reference", "consumer", "memoryMb", "runs", "serviceName", "killedAt"),
		"NodeContainerOomKilled alpha "+cid(1)+" step 7 tests 1000 false <nil> "+ended.Format(time.RFC3339))
	kill(cid(1), map[string]any{"startedAt": started, "finishedAt": ended, "exitCode": 137, "problem": "still so"})
	want(t, "the same one again", happened(t, e), "")

	// It starts again and again, and is killed each time.
	for range 4 {
		e.Clock.Add(3 * time.Minute)
		kill(cid(1), nil)
	}
	want(t, "in ten minutes", happened(t, e, "runs"), "NodeContainerOomKilled alpha true")

	e.Clock.Add(time.Hour)
	kill(cid(9), map[string]any{"finishedAt": e.Clock.Now().Add(-2 * time.Hour), "startedAt": nil})
	want(t, "an old one that nobody knew", happened(t, e), "")
	kill(cid(8), map[string]any{"finishedAt": e.Clock.Now()})
	want(t, "one that nobody requested", happened(t, e, "containerId", "reference"), "NodeContainerOomKilled alpha "+cid(8)+" <nil>")
}

func TestAKilledSwarmServiceIsAnnounced(t *testing.T) {
	e, alpha := oneManager(t)
	task := func(id, state string, killed bool) map[string]any {
		return map[string]any{"id": "c" + id, "task": "t" + id, "state": state, "health": "none", "exitCode": nil, "outOfMemory": killed}
	}
	of := func(tasks ...string) map[string]any {
		out := reportedService(cid(1), "example", 1, "running", nil)
		list := []any{}
		for _, id := range tasks {
			list = append(list, map[string]any{"id": "t" + id, "slot": 1, "nodeId": "m1", "wanted": "running", "state": "running", "since": nil, "error": nil, "exitCode": nil, "image": "example:1", "container": "c" + id})
		}
		out["tasks"] = list
		return out
	}
	alpha.swarm.tasks = []any{task("1", "running", false)}
	alpha.says(t, of("1"))
	e.Events.Take()
	alpha.swarm.tasks = []any{task("1", "exited", true), task("2", "running", false)}
	alpha.says(t, of("1", "2"))
	want(t, "the kill", happened(t, e, "serviceId", "serviceName", "consumer", "containerId"), "NodeContainerOomKilled alpha "+cid(1)+" example tests <nil>")
	alpha.swarm.tasks = []any{task("1", "exited", true), task("2", "exited", true)}
	alpha.says(t, of("1", "2"))
	want(t, "the next task within ten minutes", happened(t, e), "")
}

// A kill stays in the reports for as long as Docker has the container. It is no news, also when more than ten minutes have passed and the report has
// changed in something else.
func TestAnOldKillIsNoNews(t *testing.T) {
	e, alpha := oneManager(t)
	killed, ended := e.Clock.Now().Add(-time.Minute), e.Clock.Now()
	says := func(exited, health string) {
		t.Helper()
		alpha.containers = []any{
			reported(cid(5), 1, "exited", map[string]any{"outOfMemory": true, "startedAt": killed, "finishedAt": ended, "exitCode": 137, "problem": exited}),
			reported(cid(6), 1, "running", map[string]any{"outOfMemory": true, "startedAt": killed, "problem": exited}),
		}
		alpha.swarm.tasks = []any{
			map[string]any{"id": "c1", "task": "t1", "state": "exited", "health": "none", "exitCode": 137, "outOfMemory": true},
			map[string]any{"id": "c2", "task": "t2", "state": "running", "health": health, "exitCode": nil, "outOfMemory": false},
		}
		alpha.report(t)
	}
	e.Events.Take()
	says("one", "starting")
	want(t, "the kills", happened(t, e, "containerId"), "NodeContainerOomKilled alpha "+cid(5)+"\nNodeContainerOomKilled alpha "+cid(6)+"\nNodeContainerOomKilled alpha <nil>")
	e.Clock.Add(11 * time.Minute)
	says("another", "healthy")
	want(t, "eleven minutes later", happened(t, e, "containerId"), "")
}

// What the first report of a node says of its swarm tasks can be from any time.
func TestTheFirstReportTellsOfNoKilledTask(t *testing.T) {
	e, alpha := oneManager(t)
	e.Exec(t, "UPDATE docker_agent SET reported_at = NULL")
	e.Events.Take()
	alpha.swarm.tasks = []any{map[string]any{"id": "c1", "task": "t1", "state": "exited", "health": "none", "exitCode": 137, "outOfMemory": true}}
	alpha.report(t)
	want(t, "the first report", happened(t, e), "")
}

// A service that dies right after each start comes and goes between two reports. It is told once in ten minutes, by its name; without a manager that
// tells of its tasks, once for the node.
func TestAServiceThatIsKilledAgainAndAgainIsToldOnce(t *testing.T) {
	for _, known := range []bool{true, false} {
		e, alpha := oneManager(t)
		alpha.says(t, reportedService(cid(1), "example", 1, "running", nil))
		e.Events.Take()
		round := func(i int) {
			id := fmt.Sprint(i)
			alpha.swarm.tasks = []any{map[string]any{"id": "c" + id, "task": "t" + id, "state": "exited", "health": "none", "exitCode": 137, "outOfMemory": true}}
			service := reportedService(cid(1), "example", 1, "running", nil)
			if known {
				service["tasks"] = []any{map[string]any{"id": "t" + id, "slot": 1, "nodeId": "m1", "wanted": "shutdown", "state": "failed", "since": nil, "error": nil, "exitCode": 137, "image": "example:1", "container": "c" + id}}
			}
			alpha.says(t, service)
		}
		told := "NodeContainerOomKilled alpha example"
		if !known {
			told = "NodeContainerOomKilled alpha <nil>"
		}
		round(1)
		want(t, "the first kill", happened(t, e, "serviceName"), told)
		for i := range 5 {
			e.Clock.Add(time.Minute)
			round(2 + i)
		}
		want(t, "the kills after it", happened(t, e), "")
		e.Clock.Add(6 * time.Minute)
		round(9)
		want(t, "a kill ten minutes later", happened(t, e, "serviceName"), told)
	}
}

// What cannot be published stays due, in its order, and a second try is the same event.
func TestWhatHappenedIsToldLater(t *testing.T) {
	e := threeNodes(t)
	e.Events.Fail(errors.New("no stream"))
	maintain(t, e, "nas", map[string]any{"until": "2h"})
	endMaintenance(t, e, "nas")
	if err := e.Nodes.TellHappenings(t.Context()); err == nil {
		t.Error("it counts as told")
	}
	var id string
	if err := e.Pool.QueryRow(t.Context(), "SELECT id FROM happening WHERE told_at IS NULL ORDER BY seq LIMIT 1").Scan(&id); err != nil {
		t.Fatal(err)
	}
	e.Events.Fail(nil)
	for range 2 {
		if err := e.Nodes.TellHappenings(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	events := e.Events.Take(happenings...)
	if len(events) != 2 || events[0].Name != nodes.NodeMaintenanceStarted || events[1].Name != nodes.NodeMaintenanceEnded || events[0].ID != id {
		t.Errorf("%+v, want the event %s first", events, id)
	}
	e.Clock.Add(25 * time.Hour)
	if err := e.Nodes.WatchContacts(t.Context()); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := e.Pool.QueryRow(t.Context(), "SELECT count(*) FROM happening").Scan(&left); err != nil || left != 0 {
		t.Errorf("%d are kept: %v", left, err)
	}
}
