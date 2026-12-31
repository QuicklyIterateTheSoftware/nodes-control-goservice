package server_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func workload(t *testing.T, e *testkit.Env) (revision int64) {
	t.Helper()
	if err := e.Pool.QueryRow(context.Background(), "SELECT revision FROM workload").Scan(&revision); err != nil {
		t.Fatal(err)
	}
	return revision
}

func TestWhatIsGoneIsForgottenByTheRule(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	put(t, e, cid(1), request(100, nil))
	seedLegacyContainerVolume(t, e, testkit.ID(1), cid(1), cid(91), "work", "/work", "tests")
	volume := view(t, e, cid(1)).Volumes[0]
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", nil)}
	alpha.volumes = []any{reportedVolume(volume.ID, volume.DockerName)}
	alpha.report(t)
	e.Must(t, testkit.Admin, "DELETE", containersPath+"/"+cid(1), nil, nil)

	alpha.containers, alpha.volumes = []any{}, []any{}
	alpha.report(t) // of the list before
	if n := count(t, e, "container"); n != 1 {
		t.Fatal("a report of an older list has ended it")
	}
	list := alpha.take(t)
	docker := alpha.docker
	alpha.docker = nil
	alpha.report(t) // Docker does not answer
	if n := count(t, e, "container"); n != 1 {
		t.Fatal("a report without Docker has ended it")
	}
	alpha.docker = docker
	alpha.containers = []any{reported(cid(1), 1, "stopping", nil)}
	alpha.volumes = []any{reportedVolume(volume.ID, volume.DockerName)}
	alpha.report(t)
	if n := count(t, e, "container"); n != 1 {
		t.Fatal("it is still there")
	}
	alpha.revision += 1000 // of a database that was replaced by an older one
	alpha.containers = []any{}
	alpha.report(t)
	if n := count(t, e, "container"); n != 1 {
		t.Fatal("a revision that never was has ended it")
	}
	alpha.revision = list.Revision
	alpha.report(t)
	if n := count(t, e, "container"); n != 0 {
		t.Fatal("it is gone")
	}
	if n := count(t, e, "container_volume"); n != 1 {
		t.Fatal("its volume is still there")
	}
	if list := alpha.take(t); len(list.Containers) != 0 {
		t.Errorf("%+v", list)
	}
}

func TestDockerDoesNotAnswer(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	put(t, e, cid(1), request(100, nil))
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", map[string]any{"startedAt": "2026-01-05T07:59:00Z", "memoryUsedBytes": 5})}
	alpha.report(t)
	alpha.docker, alpha.containers = nil, []any{}
	alpha.report(t)
	if c := view(t, e, cid(1)); c.State != "running" || c.StartedAt == nil {
		t.Errorf("%+v", c)
	}
	e.Refused(t, 503, "node-away", testkit.Admin, "GET", containersPath+"/"+cid(1)+"/logs", nil)
}

func TestTheSameReportIsCheap(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	put(t, e, cid(1), request(100, nil))
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", nil)}
	alpha.report(t)
	since := view(t, e, cid(1)).StateSince
	revision := workload(t, e)

	// The lock is taken: a report that repeats the last one does not need it.
	tx, err := e.Pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), "SELECT 1 FROM workload FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	e.Clock.Add(30 * time.Second)
	done := make(chan struct{})
	go func() { defer close(done); alpha.report(t) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("it waits for the lock")
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	<-done
	if c := view(t, e, cid(1)); !c.StateSince.Equal(since) || !c.ReportedAt.Equal(e.Clock.Now()) {
		t.Errorf("%+v", c)
	}
	alpha.containers = []any{reported(cid(1), 1, "running", map[string]any{"memoryUsedBytes": 7})}
	alpha.report(t)
	if c := view(t, e, cid(1)); !c.StateSince.Equal(since) || *c.MemoryUsedBytes != 7 {
		t.Errorf("%+v", c)
	}
	if now := workload(t, e); now != revision {
		t.Errorf("reports raised the revision from %d to %d", revision, now)
	}
}

func TestTheInspectDocument(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	put(t, e, cid(1), request(100, nil))
	alpha.take(t)
	document := `{"Id":"abc","Config":{"Env":["TOKEN=***"]}}`
	sum := sha256.Sum256([]byte(document))
	hash := hex.EncodeToString(sum[:])
	alpha.containers = []any{reported(cid(1), 1, "running", map[string]any{"inspectHash": hash})}
	if ask := alpha.report(t); strings.Join(ask, " ") != cid(1) {
		t.Errorf("asked for %q", ask)
	}
	if ask := alpha.report(t); strings.Join(ask, " ") != cid(1) {
		t.Errorf("the same report: asked for %q", ask)
	}
	if c := view(t, e, cid(1)); string(c.Inspect) != "null" {
		t.Errorf("inspect %s", c.Inspect)
	}
	path := wantedPath + "/" + cid(1) + "/inspect"
	e.Must(t, "", "PUT", path, document, nil, alpha.headers(t, "Inspect-Hash", hash)...)
	if ask := alpha.report(t); len(ask) != 0 {
		t.Errorf("asked again: %q", ask)
	}
	if c := view(t, e, cid(1)); string(c.Inspect) != document {
		t.Errorf("inspect %s", c.Inspect)
	}
	e.Refused(t, 400, "invalid-request", "", "PUT", path, "[]", alpha.headers(t)...)
	e.Refused(t, 400, "invalid-request", "", "PUT", path, `{"a":"`+strings.Repeat("x", 256<<10)+`"}`, alpha.headers(t)...)
	e.Refused(t, 404, "unknown-container", "", "PUT", wantedPath+"/"+cid(2)+"/inspect", document, alpha.headers(t)...)
	put(t, e, cid(1), request(100, map[string]any{"image": "other"}))
	if c := view(t, e, cid(1)); string(c.Inspect) != "null" {
		t.Errorf("of an older generation: %s", c.Inspect)
	}
}

func TestReportsThatAreWrong(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	for name, change := range map[string]func(map[string]any){
		"version":       func(b map[string]any) { b["agentVersion"] = "old" },
		"key":           func(b map[string]any) { b["sealingKey"] = "short" },
		"revision":      func(b map[string]any) { b["revision"] = -1 },
		"swarm":         func(b map[string]any) { b["docker"].(map[string]any)["swarm"] = "boss" },
		"no containers": func(b map[string]any) { delete(b, "containers") },
		"no volumes":    func(b map[string]any) { b["volumes"] = nil },
		"state":         func(b map[string]any) { b["containers"] = []any{reported(cid(1), 1, "asleep", nil)} },
		"twice": func(b map[string]any) {
			b["containers"] = []any{reported(cid(1), 1, "running", nil), reported(cid(1), 1, "running", nil)}
		},
		"negative": func(b map[string]any) {
			b["containers"] = []any{reported(cid(1), 1, "running", map[string]any{"memoryUsedBytes": -1})}
		},
		"hash": func(b map[string]any) {
			b["containers"] = []any{reported(cid(1), 1, "running", map[string]any{"inspectHash": "x"})}
		},
	} {
		t.Run(name, func(t *testing.T) {
			body := alpha.body()
			body["docker"] = map[string]any{"version": "29.1", "swarm": "none", "kvm": false, "architecture": "amd64"}
			change(body)
			e.Refused(t, 400, "invalid-request", "", "PUT", wantedPath, body, alpha.headers(t)...)
		})
	}
	// What a machine says is made fit, and a label of somebody else is left out.
	put(t, e, cid(1), request(100, nil))
	alpha.containers = []any{reported("not-ours", 1, "running", nil), reported(cid(1), 1, "failed", map[string]any{
		"problem": "no such image:\n\x00 x" + strings.Repeat("y", 2000), "finishedAt": "0001-01-01T00:00:00Z"})}
	alpha.report(t)
	if c := view(t, e, cid(1)); c.State != "failed" || !strings.HasPrefix(str(c.Problem), "no such image:   x") || len(*c.Problem) != 1000 || c.FinishedAt != nil {
		t.Errorf("%+v", c)
	}
	if o := orphansOf(t, e); len(o) != 0 {
		t.Errorf("%+v", o)
	}
}

// The held call of one task ends with a write of another one, which only the watch notices.
func TestTheWantedListIsWaitedFor(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	status, header, _ := e.Call(t, "", "GET", wantedPath, nil, alpha.headers(t)...)
	tag := header.Get("ETag")
	if status != 200 || tag == "" {
		t.Fatalf("%d %q", status, tag)
	}
	if status, header, body := e.Call(t, "", "GET", wantedPath, nil, alpha.headers(t, "If-None-Match", tag)...); status != 304 || header.Get("ETag") != tag || len(body) != 0 {
		t.Errorf("%d %q %s", status, header.Get("ETag"), body)
	}
	e.Refused(t, 400, "invalid-request", "", "GET", wantedPath, nil, alpha.headers(t, "Prefer", "wait=soon")...)

	other := nodes.New(&nodes.Nodes{Pool: e.Pool, Targets: e.System, Network: nodes.Default, Domain: testkit.Domain, Now: e.Clock.Now, Random: e.Random, Log: e.Nodes.Log,
		Announce: e.Nodes.Announce, Changed: e.Nodes.Changed})
	url := e.Serve(t, other, nil)
	watching, stop := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() { defer close(ended); e.Nodes.Watch(watching, 10*time.Millisecond) }()
	got := make(chan wanted, 1)
	go func() {
		var list wanted
		status, _, raw := e.Call(t, "", "GET", wantedPath, nil, alpha.headers(t, "If-None-Match", tag, "Prefer", "wait=50")...)
		if status == 200 {
			_ = json.Unmarshal(raw, &list)
		}
		got <- list
	}()
	time.Sleep(50 * time.Millisecond)
	if status, raw := via(t, e, url, testkit.Admin, "PUT", containersPath+"/"+cid(1), request(100, nil)); status != 201 {
		t.Fatalf("%d %s", status, raw)
	}
	select {
	case list := <-got:
		if len(list.Containers) != 1 {
			t.Errorf("%+v", list)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the change does not arrive")
	}

	// The end of the service ends the calls that wait.
	_, header, _ = e.Call(t, "", "GET", wantedPath, nil, alpha.headers(t)...)
	last := make(chan int, 1)
	go func() {
		status, _, _ := e.Call(t, "", "GET", wantedPath, nil, alpha.headers(t, "If-None-Match", header.Get("ETag"), "Prefer", "wait=50")...)
		last <- status
	}()
	time.Sleep(50 * time.Millisecond)
	stop()
	<-ended
	select {
	case status := <-last:
		if status != 304 {
			t.Errorf("%d", status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the shutdown waits")
	}
}

func TestTheSecondProcessHasALimitOfItsOwn(t *testing.T) {
	limits := server.NewLimits()
	e := testkit.StartLimited(t, limits)
	e.Sync(t, "alpha")
	e.Join(t, "alpha", "alpha")
	headers := func() []string { return e.Agent(t, testkit.ID(1), "alpha") }
	ok := 0
	for ; ok < 5000; ok++ {
		if status, header, _ := e.Call(t, "", "GET", wantedPath, nil, headers()...); status == 429 && header.Get("Retry-After") != "" {
			break
		} else if status != 200 {
			t.Fatalf("%d", status)
		}
	}
	if ok < 60 || ok == 5000 {
		t.Errorf("%d calls passed at once", ok)
	}
	if status, _, _ := e.Call(t, "", "GET", "/nodes/api/agent/peers", nil, headers()...); status != 200 {
		t.Errorf("the VPN's process: %d", status)
	}
}

func TestCapabilities(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	type capabilities struct {
		Capabilities struct {
			Gateway, Docker  bool
			DockerSwarm      string
			DockerReportedAt *time.Time
			Kvm              bool
			Architecture     string
		}
	}
	read := func(name string) capabilities {
		t.Helper()
		var out capabilities
		e.Must(t, "qits:agent", "GET", "/nodes/api/nodes/"+name, nil, &out)
		return out
	}
	if c := read("beta").Capabilities; c.Docker || c.Gateway || c.DockerSwarm != "none" || c.DockerReportedAt != nil || c.Kvm || c.Architecture != "" {
		t.Errorf("never reported: %+v", c)
	}
	alpha := withDocker(t, e, 1, "alpha", 100)
	e.Quiet(t)
	alpha.docker = map[string]any{"version": "29.1", "swarm": "manager", "kvm": true, "architecture": "amd64"}
	alpha.report(t)
	if c := read("alpha").Capabilities; !c.Docker || c.DockerSwarm != "manager" || c.DockerReportedAt == nil || !c.Kvm || c.Architecture != "amd64" {
		t.Errorf("%+v", c)
	}
	if got := rest(t, e, 2*time.Minute); strings.Join(got, "|") != "1 report" {
		t.Errorf("told %q", got)
	}
	alpha.docker = nil
	alpha.report(t)
	if c := read("alpha").Capabilities; c.Docker || c.DockerSwarm != "none" || c.DockerReportedAt == nil {
		t.Errorf("Docker is away: %+v", c)
	}
}
