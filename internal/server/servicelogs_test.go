package server_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

type serviceLogsView struct {
	Tasks []struct {
		ID   string
		Slot int32
		Node *struct {
			ID               string
			Hostname, Target *string
		}
		State   string
		Problem *string
	}
	Lines []struct {
		At     time.Time
		Task   string
		Slot   int32
		Node   *string
		Stream string
		Text   string
	}
	Problem *string
}

func (m *machine) askedServiceLogs(t *testing.T, tag string) wanted {
	t.Helper()
	var list wanted
	m.Must(t, "", "GET", wantedPath, nil, &list, m.headers(t, "If-None-Match", tag, "Prefer", "wait=50")...)
	if len(list.ServiceLogs) != 1 {
		t.Fatalf("service log questions %+v", list.ServiceLogs)
	}
	return list
}

func TestServiceLogsRoundTrip(t *testing.T) {
	e, alpha := oneManager(t)
	// Add a second swarm node that is not a managed target, to test hostname fallback alongside target name.
	const workerSwarmID = "w1k9m3c7r5b8n4d6f0ghw2x5y"
	alpha.swarm.nodes = append(alpha.swarm.nodes, map[string]any{"id": workerSwarmID, "hostname": "worker-box", "role": "worker", "state": "ready", "availability": "active"})
	alpha.swarm.abilities = []any{"service-logs"}
	alpha.report(t)

	id := cid(1)
	alpha.becomes(t, id, "healthy", nil, definition("d1", nil))

	other := nodes.New(&nodes.Nodes{Pool: e.Pool, Targets: e.System, Network: nodes.Default, Domain: testkit.Domain, Now: e.Clock.Now, Random: e.Random, Log: e.Nodes.Log,
		Announce: e.Nodes.Announce, Changed: e.Nodes.Changed})
	url := e.Serve(t, other, nil)
	go e.Nodes.Watch(t.Context(), 10*time.Millisecond)
	go other.Watch(t.Context(), 10*time.Millisecond)

	const taskA = "t1k9m3c7r5b8n4d6f0ghw2x5y"
	const taskB = "t2k9m3c7r5b8n4d6f0ghw2x5y"
	tag := alpha.tag(t)
	type answer struct {
		status int
		header http.Header
		body   serviceLogsView
	}
	got := make(chan answer, 1)
	go func() {
		otherEnv := &testkit.Env{URL: url, Idp: e.Idp}
		status, header, raw := otherEnv.Call(t, testkit.Admin, "GET", servicesPath+"/"+id+"/logs?task="+taskA+"&limit=12", nil)
		var body serviceLogsView
		_ = json.Unmarshal(raw, &body)
		got <- answer{status, header, body}
	}()

	list := alpha.askedServiceLogs(t, tag)
	q := list.ServiceLogs[0]
	if q.Service != id || str(q.Task) != taskA || q.Limit != 12 {
		t.Fatalf("unexpected question %+v", q)
	}
	path := "/nodes/api/agent/service-logs/" + q.ID
	payload := map[string]any{
		"tasks": []any{
			map[string]any{"id": taskA, "slot": 1, "nodeId": "m1", "state": "running", "problem": nil},
			map[string]any{"id": taskB, "slot": 2, "nodeId": workerSwarmID, "state": "running", "problem": nil},
		},
		"lines": []any{
			// Out of order timestamps to verify stable ascending sort.
			map[string]any{"at": "2026-01-05T08:00:02Z", "task": taskB, "slot": 2, "nodeId": workerSwarmID, "stream": "stderr", "text": strings.Repeat("x", 20000)},
			map[string]any{"at": "2026-01-05T08:00:01.000000001Z", "task": taskA, "slot": 1, "nodeId": "m1", "stream": "stdout", "text": "hello from alpha"},
		},
		"problem": nil,
	}
	e.Must(t, "", "PUT", path, payload, nil, alpha.headers(t)...)

	a := <-got
	if a.status != 200 || a.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d cache-control=%q", a.status, a.header.Get("Cache-Control"))
	}
	if len(a.body.Tasks) != 2 || a.body.Tasks[0].Node == nil || str(a.body.Tasks[0].Node.Target) != "alpha" ||
		a.body.Tasks[1].Node == nil || str(a.body.Tasks[1].Node.Hostname) != "worker-box" || a.body.Tasks[1].Node.Target != nil {
		t.Errorf("tasks enrichment wrong: %+v", a.body.Tasks)
	}
	if len(a.body.Lines) != 2 || a.body.Lines[0].Text != "hello from alpha" || str(a.body.Lines[0].Node) != "alpha" || a.body.Lines[0].At.Nanosecond() != 1 ||
		len(a.body.Lines[1].Text) != 16<<10 || str(a.body.Lines[1].Node) != "worker-box" || a.body.Lines[1].Stream != "stderr" {
		t.Errorf("lines wrong: %+v", a.body.Lines)
	}
	// Duplicate answer is 404 unknown-question; table and wanted list are clean.
	e.Refused(t, 404, "unknown-question", "", "PUT", path, payload, alpha.headers(t)...)
	if n := count(t, e, "service_log_question"); n != 0 {
		t.Errorf("%d questions stay", n)
	}
	if list := alpha.take(t); len(list.ServiceLogs) != 0 {
		t.Errorf("question still in wanted list: %+v", list.ServiceLogs)
	}
}

func TestServiceLogsRefusalsAndSweep(t *testing.T) {
	e, alpha := oneManager(t)
	e.Nodes.LogWait = 50 * time.Millisecond
	id := cid(1)
	alpha.becomes(t, id, "healthy", nil, definition("d1", nil))
	path := servicesPath + "/" + id + "/logs"

	// Without service-logs ability -> 409 agent-too-old.
	e.Refused(t, 409, "agent-too-old", testkit.Admin, "GET", path, nil)

	// Enable service-logs ability.
	alpha.swarm.abilities = []any{"service-logs"}
	alpha.report(t)

	// No answer -> 504 no-answer, question cleaned up.
	e.Refused(t, 504, "no-answer", testkit.Admin, "GET", path, nil)
	if n := count(t, e, "service_log_question"); n != 0 {
		t.Errorf("%d questions stay", n)
	}

	// Bad parameters -> 400 invalid-request.
	for _, query := range []string{"?limit=0", "?limit=201", "?limit=many", "?task=bad/id", "?task=" + strings.Repeat("a", 65)} {
		e.Refused(t, 400, "invalid-request", testkit.Admin, "GET", path+query, nil)
	}
	// Unknown service -> 404 unknown-service.
	e.Refused(t, 404, "unknown-service", testkit.Admin, "GET", servicesPath+"/"+cid(2)+"/logs", nil)
	// Unknown question -> 404 unknown-question.
	e.Refused(t, 404, "unknown-question", "", "PUT", "/nodes/api/agent/service-logs/x", map[string]any{"tasks": []any{}, "lines": []any{}, "problem": nil}, alpha.headers(t)...)

	// Stale question sweep after 1 minute.
	e.Exec(t, "INSERT INTO service_log_question (id, service_id, node_id, lines, asked_at) VALUES ($1, $2, $3, 5, $4)", cid(70), id, testkit.ID(1), e.Clock.Now())
	clean := func(want int) {
		t.Helper()
		if err := e.Nodes.CleanUp(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := len(alpha.take(t).ServiceLogs); n != want {
			t.Errorf("%d service log questions, want %d", n, want)
		}
	}
	clean(1)
	e.Clock.Add(61 * time.Second)
	clean(0)

	// Manager away -> 503 node-away.
	e.Clock.Add(2 * time.Minute)
	e.Refused(t, 503, "node-away", testkit.Admin, "GET", path, nil)

	// Bring manager back, remove service -> 409 ended.
	alpha.report(t)
	e.Must(t, testkit.Admin, "DELETE", servicesPath+"/"+id, nil, nil)
	e.Refused(t, 409, "ended", testkit.Admin, "GET", path, nil)
}
