package server_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

type logs struct {
	Lines []struct {
		At           time.Time
		Stream, Text string
	}
	NextCursor, Problem *string
}

func running(t *testing.T, e *testkit.Env) *machine {
	t.Helper()
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	put(t, e, cid(1), request(100, nil))
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", nil)}
	alpha.report(t)
	return alpha
}

// asked waits for a question in the wanted list, as the agent does.
func (m *machine) asked(t *testing.T, tag string) wanted {
	t.Helper()
	var list wanted
	m.Must(t, "", "GET", wantedPath, nil, &list, m.headers(t, "If-None-Match", tag, "Prefer", "wait=50")...)
	if len(list.Logs) != 1 {
		t.Fatalf("questions %+v", list.Logs)
	}
	return list
}

func (m *machine) tag(t *testing.T) string {
	t.Helper()
	_, header, _ := m.Call(t, "", "GET", wantedPath, nil, m.headers(t)...)
	return header.Get("ETag")
}

// The question and the answer go through two tasks of the service: the consumer waits at one, the agent calls the other.
func TestAPageOfLogs(t *testing.T) {
	e := testkit.Start(t)
	alpha := running(t, e)
	other := nodes.New(&nodes.Nodes{Pool: e.Pool, Targets: e.System, Network: nodes.Default, Domain: testkit.Domain, Now: e.Clock.Now, Random: e.Random, Log: e.Nodes.Log,
		Announce: e.Nodes.Announce, Changed: e.Nodes.Changed})
	url := e.Serve(t, other, nil)
	go e.Nodes.Watch(t.Context(), 10*time.Millisecond)
	go other.Watch(t.Context(), 10*time.Millisecond)

	tag := alpha.tag(t)
	type answer struct {
		status int
		page   logs
	}
	got := make(chan answer, 1)
	go func() {
		status, raw := via(t, e, url, testkit.Admin, "GET", containersPath+"/"+cid(1)+"/logs?cursor=abc&limit=7", nil)
		var page logs
		_ = json.Unmarshal(raw, &page)
		got <- answer{status, page}
	}()
	list := alpha.asked(t, tag)
	question := list.Logs[0]
	if question.Container != cid(1) || str(question.Cursor) != "abc" || question.Limit != 7 {
		t.Errorf("%+v", question)
	}
	path := "/nodes/api/agent/container-logs/" + question.ID
	page := map[string]any{"lines": []any{map[string]any{"at": "2026-01-05T08:00:00.000000001Z", "stream": "stderr", "text": "hello"},
		map[string]any{"at": "2026-01-05T08:00:01Z", "stream": "stdout", "text": strings.Repeat("x", 20000)}}, "nextCursor": "def", "problem": nil}
	e.Must(t, "", "PUT", path, page, nil, alpha.headers(t)...)
	a := <-got
	if a.status != 200 || len(a.page.Lines) != 2 || a.page.Lines[0].Text != "hello" || a.page.Lines[0].Stream != "stderr" || a.page.Lines[0].At.Nanosecond() != 1 ||
		len(a.page.Lines[1].Text) != 16<<10 || str(a.page.NextCursor) != "def" {
		t.Errorf("%d %+v", a.status, a.page)
	}
	e.Refused(t, 404, "unknown-question", "", "PUT", path, page, alpha.headers(t)...)
	if n := count(t, e, "log_question"); n != 0 {
		t.Errorf("%d questions stay", n)
	}
	if list := alpha.take(t); len(list.Logs) != 0 {
		t.Errorf("%+v", list.Logs)
	}
}

func TestLogsThatDoNotCome(t *testing.T) {
	e := testkit.Start(t)
	e.Nodes.LogWait = 50 * time.Millisecond
	alpha := running(t, e)
	path := containersPath + "/" + cid(1) + "/logs"
	e.Refused(t, 504, "no-answer", testkit.Admin, "GET", path, nil)
	if n := count(t, e, "log_question"); n != 0 {
		t.Errorf("%d questions stay", n)
	}
	for _, query := range []string{"?limit=0", "?limit=1001", "?limit=many", "?cursor=" + strings.Repeat("x", 1025)} {
		e.Refused(t, 400, "invalid-request", testkit.Admin, "GET", path+query, nil)
	}
	e.Refused(t, 404, "unknown-container", testkit.Admin, "GET", containersPath+"/"+cid(2)+"/logs", nil)
	e.Refused(t, 404, "unknown-question", "", "PUT", "/nodes/api/agent/container-logs/x", map[string]any{"lines": []any{}, "nextCursor": nil, "problem": nil}, alpha.headers(t)...)

	// The task that asked has died: the question goes after a minute.
	e.Exec(t, "INSERT INTO log_question (id, container_id, node_id, lines, asked_at) VALUES ($1, $2, $3, 5, $4)", cid(70), cid(1), testkit.ID(1), e.Clock.Now())
	clean := func(want int) {
		t.Helper()
		if err := e.Nodes.CleanUp(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := len(alpha.take(t).Logs); n != want {
			t.Errorf("%d questions, want %d", n, want)
		}
	}
	clean(1)
	e.Clock.Add(61 * time.Second)
	clean(0)
}
