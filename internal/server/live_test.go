package server_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const (
	livePath = "/nodes/api/live"
	// The subjects of two services.
	releases   = "dev-qits-release-service"
	workspaces = "dev-qits-workspaces-goservice"
	deployer   = "dev-qits-deployments-goservice"
	// recordedStream is what the client library is tested with (golib/containers). QITS_GOLDEN_UPDATE=true writes it.
	recordedStream   = "../../golib/containers/testdata/stream.txt"
	recordedServices = "../../golib/containers/testdata/services.txt"
)

type inForce struct {
	MemoryMb int
	Change   *int64
}

type liveRow struct {
	ID, State     string
	ExitCode      *int
	Generation    int64
	MemoryMb      int
	MemoryChange  int64
	MemoryInForce *inForce
	MemoryWaits   *struct {
		CountedMb int
		Reason    string
	}
	Target          string
	FreeMemoryMb    *int64
	Maintenance     *struct{ Until *time.Time }
	Health          json.RawMessage // of a node an object, of a container a word
	AllotmentsApply bool
	Services        []allotment
	Running         *int
	Result          *serviceResult
}

// stream is an open GET /nodes/api/live.
type stream struct {
	t      *testing.T
	frames chan string
	said   []string // all that was read of it
	rows   map[string]liveRow
	gone   map[string]bool
}

func listen(t *testing.T, e *testkit.Env, url, caller string) *stream {
	t.Helper()
	return listenTo(t, e, url+livePath, caller)
}

func listenTo(t *testing.T, e *testkit.Env, url, caller string) *stream {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+e.Bearer(t, caller))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("%d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	s := &stream{t: t, frames: make(chan string, 1000), rows: map[string]liveRow{}, gone: map[string]bool{}}
	go func() {
		defer close(s.frames)
		defer res.Body.Close()
		lines := bufio.NewScanner(res.Body)
		lines.Buffer(nil, 1<<20)
		for lines.Scan() {
			if data, ok := strings.CutPrefix(lines.Text(), "data:"); ok {
				s.frames <- data
			}
		}
	}()
	return s
}

// until reads on until something is so.
func (s *stream) until(what string, is func(kind string) bool) {
	s.t.Helper()
	late := time.After(10 * time.Second)
	for {
		select {
		case text, open := <-s.frames:
			if !open {
				s.t.Fatalf("the stream ended before: %s", what)
			}
			s.said = append(s.said, text)
			var f struct {
				Kind, ID string
				Gone     bool
				Row      liveRow
			}
			if err := json.Unmarshal([]byte(text), &f); err != nil {
				s.t.Fatalf("%s: %v", text, err)
			}
			if f.Gone {
				s.gone[f.ID] = true
				delete(s.rows, f.ID)
			} else if f.ID != "" {
				s.rows[f.ID] = f.Row
			}
			if is(f.Kind) {
				return
			}
		case <-late:
			s.t.Fatalf("not said: %s\n%s", what, strings.Join(s.said, "\n"))
		}
	}
}

func (s *stream) ready() *stream {
	s.t.Helper()
	s.until("ready", func(kind string) bool { return kind == "ready" })
	return s
}

// ended waits for the end of the stream.
func (s *stream) ended() {
	s.t.Helper()
	for late := time.After(10 * time.Second); ; {
		select {
		case _, open := <-s.frames:
			if !open {
				return
			}
		case <-late:
			s.t.Fatal("the stream does not end")
		}
	}
}

func (s *stream) shows(id string, mb int, change int64) func(string) bool {
	return func(string) bool {
		in := s.rows[id].MemoryInForce
		return in != nil && in.MemoryMb == mb && in.Change != nil && *in.Change == change
	}
}

func (s *stream) free(id string, mb int64) func(string) bool {
	return func(string) bool { f := s.rows[id].FreeMemoryMb; return f != nil && *f == mb }
}

func has(e *testkit.Env, t *testing.T, caller, id string, body map[string]any) {
	t.Helper()
	e.Must(t, caller, "PUT", containersPath+"/"+id, body, nil)
}

func limited(mb, change int) map[string]any {
	return map[string]any{"limitMb": mb, "limitChange": change}
}

// The whole way of a container, as its service hears it. What is said is recorded for the client library.
func TestAServiceHearsOfItsContainer(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	node := testkit.ID(1)
	has(e, t, releases, cid(1), request(6000, map[string]any{"reference": "a release"}))
	s := listen(t, e, e.URL, releases).ready()
	if c := s.rows[cid(1)]; c.State != "waiting" || c.MemoryMb != 6000 || c.MemoryChange != 1 || c.MemoryInForce != nil || *s.rows[node].FreeMemoryMb != 2000 {
		t.Fatalf("%s", s.said)
	}
	report := func(what, state string, more map[string]any, is func(string) bool) {
		t.Helper()
		alpha.take(t)
		alpha.containers = []any{reported(cid(1), 1, state, more)}
		alpha.report(t)
		s.until(what, is)
	}
	report("it runs", "running", limited(6000, 1), s.shows(cid(1), 6000, 1))

	memory := func(mb int, change int64, free int64) {
		t.Helper()
		var c struct{ MemoryChange int64 }
		e.Must(t, releases, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": mb}, &c)
		if c.MemoryChange != change {
			t.Fatalf("the change to %d has the number %d, not %d", mb, c.MemoryChange, change)
		}
		s.until("the wanted limit", func(string) bool { return s.rows[cid(1)].MemoryChange == change && s.free(node, free)("") })
	}
	memory(128, 2, 2000) // the limit of before counts until the lower one is in force
	if !s.shows(cid(1), 6000, 1)("") {
		t.Error("the limit of before is not in force any more, before anybody said so")
	}
	const why = "its memory limit goes down to 128 MiB once that kills nothing: 900 MiB are in use that cannot be taken back, and 32 MiB more have to stay free"
	waits := limited(6000, 1)
	waits["problem"] = why
	report("why it waits", "running", waits, func(string) bool {
		w := s.rows[cid(1)].MemoryWaits
		return w != nil && w.CountedMb == 6000 && w.Reason == why && s.free(node, 2000)("")
	})
	report("it goes down", "running", limited(128, 2), func(string) bool {
		return s.shows(cid(1), 128, 2)("") && s.rows[cid(1)].MemoryWaits == nil && s.free(node, 7872)("")
	})
	memory(6000, 3, 2000)
	if !s.shows(cid(1), 128, 2)("") {
		t.Error("the third change is in force, before anybody said so")
	}
	report("the third change", "running", limited(6000, 3), s.shows(cid(1), 6000, 3))
	e.Must(t, releases, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": 6000}, nil) // the same: no change

	report("its end", "exited", map[string]any{"exitCode": 3}, func(string) bool {
		c := s.rows[cid(1)]
		return c.ExitCode != nil && *c.ExitCode == 3 && c.MemoryInForce == nil && c.MemoryChange == 3 && s.free(node, 8000)("")
	})
	e.Must(t, releases, "DELETE", containersPath+"/"+cid(1), nil, nil)
	s.until("it was given up", func(string) bool { return s.rows[cid(1)].State == "ending" })
	alpha.take(t)
	alpha.containers = []any{}
	alpha.report(t)
	s.until("it is gone", func(string) bool { return s.gone[cid(1)] })

	s.recorded(recordedStream)
}

// recorded compares what was said with the file that the client library is tested with.
func (s *stream) recorded(path string) {
	s.t.Helper()
	got := []byte(strings.Join(s.said, "\n") + "\n")
	if os.Getenv("QITS_GOLDEN_UPDATE") == "true" {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			s.t.Fatal(err)
		}
	}
	if want, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
		s.t.Errorf("%s is out of date (QITS_GOLDEN_UPDATE=true writes it): %v\n%s", path, err, got)
	}
}

func TestWhoseContainersAreInTheStream(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	withDocker(t, e, 1, "alpha", 8000)
	has(e, t, releases, cid(1), request(100, nil))
	has(e, t, workspaces, cid(2), request(100, map[string]any{"consumer": "qits-release"})) // a word that nobody checks
	has(e, t, testkit.Admin, cid(3), request(100, nil))
	e.Exec(t, "UPDATE container SET owner = NULL WHERE id = $1", cid(1)) // of a task from before nodes-68
	has(e, t, testkit.Admin, cid(2), request(200, nil))                  // it stays the container of its service

	own := listen(t, e, e.URL, releases).ready()
	for caller, want := range map[string][]string{
		releases: {cid(1)}, workspaces: {cid(2)}, "dev-qits-other": {}, testkit.Admin: {cid(1), cid(2), cid(3)}, "qits:agent": {cid(1), cid(2), cid(3)}, "qits:desk": {cid(1), cid(2), cid(3)},
		"qits:admin-agent": {cid(1), cid(2), cid(3)}, "qits:desk-admin": {cid(1), cid(2), cid(3)},
	} {
		s := listen(t, e, e.URL, caller).ready()
		if len(s.rows) != len(want)+1 || s.rows[testkit.ID(1)].FreeMemoryMb == nil {
			t.Errorf("%s sees %v", caller, s.rows)
		}
		for _, id := range want {
			if s.rows[id].ID != id {
				t.Errorf("%s does not see %s", caller, id)
			}
		}
	}
	e.Must(t, workspaces, "PUT", containersPath+"/"+cid(2)+"/memory", map[string]any{"memoryMb": 300}, nil)
	has(e, t, releases, cid(4), request(100, nil))
	own.until("the new container", func(string) bool { return own.rows[cid(4)].ID != "" })
	if text := strings.Join(own.said, "\n"); strings.Contains(text, cid(2)) || strings.Contains(text, cid(3)) {
		t.Errorf("a service hears of the containers of others: %s", text)
	}
	if status, _, _ := e.Call(t, "", "GET", livePath, nil); status != 401 {
		t.Errorf("without a token: %d", status)
	}
	if status, _, _ := e.Call(t, "person p-1", "GET", livePath, nil); status != 403 {
		t.Errorf("without a role: %d", status)
	}
}

func TestTheLimitIsNotKnown(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	put(t, e, cid(1), request(100, nil))
	alpha.take(t)
	for _, c := range []struct {
		what string
		one  map[string]any
		want string
	}{
		{"an agent from before nodes-68", reported(cid(1), 1, "running", nil), "null"},
		{"no number", reported(cid(1), 1, "running", map[string]any{"limitMb": 90}), `{"memoryMb":90,"change":null}`},
		{"a number that never was", reported(cid(1), 1, "running", limited(90, 8)), `{"memoryMb":90,"change":null}`},
		{"another generation", reported(cid(1), 9, "running", limited(100, 1)), "null"},
		{"the present one", reported(cid(1), 1, "running", limited(100, 1)), `{"memoryMb":100,"change":1}`},
	} {
		alpha.containers = []any{c.one}
		alpha.report(t)
		var v struct{ MemoryInForce json.RawMessage }
		e.Must(t, "qits:agent", "GET", containersPath+"/"+cid(1), nil, &v)
		if string(v.MemoryInForce) != c.want {
			t.Errorf("%s: %s", c.what, v.MemoryInForce)
		}
	}
	for _, wrong := range []map[string]any{limited(0, 1), limited(100, 0), {"limitChange": 1}} {
		alpha.containers = []any{reported(cid(1), 1, "running", wrong)}
		if status, _, raw := e.Call(t, "", "PUT", wantedPath, alpha.body(), alpha.headers(t)...); status != 400 {
			t.Errorf("%v: %d %s", wrong, status, raw)
		}
	}
}

// Who was refused for want of memory hears when there is enough, whoever gave it back.
func TestMemoryGetsFree(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	node := testkit.ID(1)
	has(e, t, workspaces, cid(1), request(3500, nil))
	e.Refused(t, 409, "no-space", releases, "PUT", containersPath+"/"+cid(2), request(3000, nil))
	s := listen(t, e, e.URL, releases).ready()
	if !s.free(node, 500)("") {
		t.Fatalf("%v", s.rows)
	}
	e.Must(t, workspaces, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": 500}, nil)
	s.until("a lower limit", s.free(node, 3500))
	has(e, t, releases, cid(2), request(3000, nil))
	s.until("it is taken", s.free(node, 500))
	alpha.free(t, 5000)
	s.until("more was measured", s.free(node, 1500))
	e.Must(t, workspaces, "DELETE", containersPath+"/"+cid(1), nil, nil)
	s.until("another service gives its container up", s.free(node, 2000))
	docker := alpha.docker
	alpha.docker = nil
	alpha.report(t)
	s.until("the node takes nothing", func(string) bool { return s.rows[node].FreeMemoryMb == nil })
	alpha.docker = docker
	alpha.report(t)
	s.until("it is back", s.free(node, 2000))
}

// Two tasks run during a deployment. A stream of one hears of what is written through the other, and when its own one ends, the
// next stream begins with the whole state.
func TestTwoTasksServeTheStream(t *testing.T) {
	e, alpha := oneManager(t)
	has(e, t, releases, cid(1), request(100, nil))

	was := e.Nodes
	other := nodes.New(&nodes.Nodes{Pool: was.Pool, Targets: was.Targets, Network: was.Network, Domain: was.Domain, Now: was.Now, Random: was.Random, Log: was.Log,
		Announce: was.Announce, Changed: was.Changed})
	url := e.Serve(t, other, nil)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	other.StartLive(ctx) // instead of the one of Serve
	watched := make(chan struct{})
	go func() { defer close(watched); other.Watch(ctx, 50*time.Millisecond) }()

	s := listen(t, e, url, releases).ready()
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", limited(100, 1))}
	at := time.Now()
	alpha.report(t)
	s.until("the report to the other task", s.shows(cid(1), 100, 1))
	if d := time.Since(at); d > time.Second {
		t.Errorf("it took %v", d)
	}
	services := listen(t, e, url, deployer).ready()
	deploys(t, e, deployer, cid(2), "example", "d1")
	at = time.Now()
	alpha.says(t, reportedService(cid(2), "example", 1, "running", "healthy"))
	services.until("the result to the other task", func(string) bool {
		r := services.rows[cid(2)].Result
		return r != nil && r.Outcome == "healthy"
	})
	if d := time.Since(at); d > time.Second {
		t.Errorf("the result took %v", d)
	}
	stop()
	s.ended()
	services.ended()
	<-watched
	if status, raw := via(t, e, url, releases, "GET", livePath, nil); status != 503 || !strings.Contains(string(raw), "unavailable") {
		t.Errorf("a task that ends: %d %s", status, raw)
	}
	if s = listen(t, e, e.URL, releases).ready(); !s.shows(cid(1), 100, 1)("") {
		t.Errorf("%v", s.rows)
	}
}

// deploys requests a swarm service as a service.
func deploys(t *testing.T, e *testkit.Env, caller, id, name, deployment string) {
	t.Helper()
	e.Must(t, caller, "PUT", servicesPath+"/"+id, definition(deployment, map[string]any{"name": name}), nil)
}

// The whole way of a deployment, as the service that asked for it hears it (nodes-73). What is said is recorded for the client library.
func TestAServiceHearsOfItsDeployment(t *testing.T) {
	e, alpha := oneManager(t)
	s := listen(t, e, e.URL, deployer).ready()
	row := func() liveRow { return s.rows[cid(1)] }
	deploys(t, e, deployer, cid(1), "example", "d1")
	s.until("it is requested", func(string) bool { return row().State == "waiting" && row().Result.Outcome == "pending" })

	reports := func(what string, state string, outcome map[string]any, is func(liveRow) bool) {
		t.Helper()
		one := reportedService(cid(1), "example", row().Generation, state, nil)
		if outcome != nil {
			one["result"] = outcome
		}
		at := time.Now()
		alpha.says(t, one)
		s.until(what, func(string) bool { return is(row()) })
		if d := time.Since(at); d > time.Second {
			t.Errorf("%s: it took %v", what, d)
		}
	}
	reports("it updates", "updating", outcomeOf(1, "pending", nil), func(r liveRow) bool { return r.State == "updating" && *r.Running == 1 })
	reports("the tasks are healthy, and Swarm still watches them", "updating", outcomeOf(1, "pending", map[string]any{"healthySince": e.Clock.Now()}),
		func(r liveRow) bool { return r.Result.HealthySince != nil && r.Result.Outcome == "pending" })
	reports("the result", "running", outcomeOf(1, "healthy", map[string]any{"healthySince": e.Clock.Now()}),
		func(r liveRow) bool {
			return r.State == "running" && r.Result.Outcome == "healthy" && r.Result.At != nil
		})

	// The time of a report alone is nothing new.
	said := len(s.said)
	for range 3 {
		e.Clock.Add(10 * time.Second)
		alpha.report(t)
		time.Sleep(300 * time.Millisecond)
	}
	deploys(t, e, deployer, cid(1), "example", "d2")
	s.until("the next one", func(string) bool { return row().Generation == 2 })
	for _, text := range s.said[said : len(s.said)-1] {
		if strings.Contains(text, `"kind":"service"`) {
			t.Errorf("nothing changed, and it was said: %s", text)
		}
	}
	const output = "no database at db:5432"
	reports("it fails", "running", outcomeOf(2, "rolled-back", map[string]any{"reason": "unhealthy", "problem": "a task ended", "failedTasks": []any{
		map[string]any{"id": "t1", "nodeId": "m1", "state": "failed", "error": "task: non-zero exit (1)", "exitCode": 1, "log": output}}}),
		func(r liveRow) bool {
			return r.Result.Outcome == "rolled-back" && len(r.Result.FailedTasks) == 1 && *r.Result.FailedTasks[0].ExitCode == 1 && r.Result.FailedTasks[0].Log == nil
		})
	if text := strings.Join(s.said, "\n"); strings.Contains(text, output) {
		t.Error("the output of a task is in the stream")
	}

	// Whoever connects now gets the whole state first.
	if again := listen(t, e, e.URL, deployer).ready(); again.rows[cid(1)].Result.Outcome != "rolled-back" {
		t.Errorf("%s", again.said)
	}
	e.Must(t, deployer, "DELETE", servicesPath+"/"+cid(1), nil, nil)
	s.until("it is given up", func(string) bool { return row().State == "ending" })
	alpha.says(t, reportedService(cid(1), "example", 2, "gone", nil))
	s.until("it is gone", func(string) bool { return s.gone[cid(1)] })
	// The rows of the nodes say what the service takes there. They come by a read of their own, so before or after those of the service.
	ready := slices.IndexFunc(s.said, func(frame string) bool { return strings.Contains(frame, `"kind":"ready"`) })
	s.said = append(s.said[:ready+1:ready+1], slices.DeleteFunc(slices.Clone(s.said[ready+1:]), func(frame string) bool { return strings.Contains(frame, `"kind":"node"`) })...)
	s.recorded(recordedServices)
}

func TestWhoseServicesAreInTheStream(t *testing.T) {
	e, alpha := oneManager(t)
	alpha.swarm.unmanaged = []any{map[string]any{"name": "taken", "application": "env:taken", "image": "taken:1"}}
	alpha.report(t)
	deploys(t, e, deployer, cid(1), "one", "d1")
	deploys(t, e, workspaces, cid(2), "two", "d1")
	deploys(t, e, testkit.Admin, cid(3), "three", "d1")
	callService(t, e, "POST", "/"+cid(4)+"/takeover", 201, map[string]any{"consumer": "qits-deployments", "swarm": "alpha", "application": "env:taken"}) // by a person
	deploys(t, e, testkit.Admin, cid(1), "one", "d2")                                                                                                    // it stays that of its service
	own := listen(t, e, e.URL, deployer).ready()
	all := []string{cid(1), cid(2), cid(3), cid(4)}
	sees := func(when string, want map[string][]string) {
		t.Helper()
		for caller, ids := range want {
			s := listen(t, e, e.URL, caller).ready()
			for _, id := range all {
				if _, there := s.rows[id]; there != slices.Contains(ids, id) {
					t.Errorf("%s: %s sees %s: %v", when, caller, id, there)
				}
			}
		}
	}
	sees("at first", map[string][]string{deployer: {cid(1)}, workspaces: {cid(2)}, "dev-qits-other": {}, testkit.Admin: all, "qits:agent": all})

	// What a person took over is that of the service that defines it first, also when a person has defined it before.
	deploys(t, e, workspaces, cid(3), "three", "d2")
	deploys(t, e, deployer, cid(1), "one", "d3")
	own.until("its own one changes", func(string) bool { return own.rows[cid(1)].Generation == 3 })
	sees("then", map[string][]string{deployer: {cid(1)}, workspaces: {cid(2), cid(3)}})
	if text := strings.Join(own.said, "\n"); strings.Contains(text, cid(2)) || strings.Contains(text, cid(3)) || strings.Contains(text, cid(4)) {
		t.Errorf("a service hears of the services of others: %s", text)
	}
}

// Whatever holds the read of the services up, the containers are told as before.
func TestTheServicesDoNotHoldTheContainersUp(t *testing.T) {
	e, _ := oneManager(t)
	has(e, t, releases, cid(1), request(100, nil))
	deploys(t, e, deployer, cid(2), "example", "d1")
	s := listen(t, e, e.URL, releases).ready()
	tx, err := e.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(t.Context())) //nolint:errcheck // it only holds the lock
	if _, err := tx.Exec(t.Context(), "LOCK TABLE service_result IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	for mb := 101; mb < 105; mb++ {
		at := time.Now()
		e.Must(t, releases, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": mb}, nil)
		s.until("the wanted limit", func(string) bool { return s.rows[cid(1)].MemoryMb == mb })
		if d := time.Since(at); d > time.Second {
			t.Errorf("it took %v", d)
		}
	}
}
