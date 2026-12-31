package server_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/nacl/box"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const (
	servicesPath = "/nodes/api/services"
	theSwarm     = "swarm1"
)

type serviceResult struct {
	Generation         int64
	Operation, Outcome string
	Deployment         *string
	Kept               bool
	Reason, Problem    *string
	ImageDigest        *string
	At                 *time.Time
	RequestedBy        string
	HealthySince       *time.Time
	ImageLocal         *bool
	ReturnsTo          *int64
	FailedTasks        []struct {
		ID, State string
		Node      *struct {
			ID               string
			Hostname, Target *string
		}
		Error, Log *string
		ExitCode   *int
	}
}

type service struct {
	ID, Consumer, Swarm, Wanted, State, RequestedBy string
	Name, Application, Image, LastState, Problem    *string
	Generation                                      int64
	Replicas, Running, MemoryMb                     *int
	Environment                                     map[string]string
	SecretNames                                     []string
	StateSince                                      time.Time
	ReportedAt                                      *time.Time
	Result                                          *serviceResult
	VersionBefore                                   *struct {
		Generation        int64
		Deployment, Image string
	}
	Tasks []struct {
		ID, Health, State string
		Node              *struct {
			ID               string
			Hostname, Target *string
		}
		ExitCode    *int
		OutOfMemory bool
	}
	Inspect json.RawMessage
}

type wantedService struct {
	ID, Operation, Wanted, Consumer string
	Name, Application               *string
	Generation                      int64
	Replicas                        *int
	Settled, Begun, Recreate        bool
	DataNodes, SecretNames          []string
	KeepSecrets                     []string
	Definition                      map[string]any
	Sealed, SealedFor               *string
}

// member is what a machine is in a swarm.
type member struct {
	id, node, role                              string
	silent                                      bool // Swarm does not answer
	nodes                                       []any
	services, unmanaged, tasks, names, networks []any
	asked                                       []string // for inspect documents
	abilities                                   []any    // nil: an agent from before them
}

func (m *member) add(body map[string]any, revision int64) {
	networks := m.networks
	if networks == nil {
		networks = []any{}
	}
	body["volumeNames"], body["containerNetworks"], body["taskContainers"], body["swarm"] = m.names, networks, m.tasks, nil
	if body["docker"] == nil {
		return
	}
	body["docker"] = map[string]any{"version": "29.1", "swarm": m.role, "kvm": false, "architecture": "amd64", "swarmNodeId": m.node}
	if m.silent {
		body["docker"].(map[string]any)["swarmNodeId"] = nil
	} else if m.role == "manager" {
		body["swarm"] = map[string]any{"id": m.id, "managers": 1, "nodes": m.nodes, "upstreamDns": []any{"192.0.2." + m.node[1:]}, "revision": revision,
			"unmanaged": m.unmanaged, "services": m.services}
		if m.abilities != nil {
			body["swarm"].(map[string]any)["abilities"] = m.abilities
		}
	}
}

func inSwarm(node, role string) map[string]any {
	return map[string]any{"id": node, "hostname": "host-" + node, "role": role, "state": "ready", "availability": "active"}
}

// inTheSwarm joins the n-th target, which is the machine m<n> of the swarm. nodes are all machines of the swarm.
func inTheSwarm(t *testing.T, e *testkit.Env, n int, name, role string, nodes ...any) *machine {
	t.Helper()
	m := withDocker(t, e, n, name, 4000)
	m.swarm = &member{id: theSwarm, node: fmt.Sprintf("m%d", n), role: role, nodes: nodes, services: []any{}, unmanaged: []any{}, tasks: []any{}, names: []any{}}
	m.report(t)
	return m
}

// oneManager is a swarm of one machine, which is the target alpha.
func oneManager(t *testing.T) (*testkit.Env, *machine) {
	t.Helper()
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta", "gamma")
	return e, inTheSwarm(t, e, 1, "alpha", "manager", inSwarm("m1", "manager"))
}

// twoManagers is one of two managers. alpha acts.
func twoManagers(t *testing.T) (e *testkit.Env, alpha, beta *machine) {
	t.Helper()
	e = testkit.Start(t)
	e.Sync(t, "alpha", "beta", "gamma")
	nodes := []any{inSwarm("m1", "manager"), inSwarm("m2", "manager"), inSwarm("m3", "worker")}
	alpha = inTheSwarm(t, e, 1, "alpha", "manager", nodes...)
	return e, alpha, inTheSwarm(t, e, 2, "beta", "manager", nodes...)
}

func definition(deployment string, more map[string]any) map[string]any {
	out := map[string]any{"consumer": "tests", "swarm": "alpha", "name": "example", "deployment": deployment, "replicas": 1, "image": "example:1"}
	maps.Copy(out, more)
	return out
}

func putService(t *testing.T, e *testkit.Env, id string, want int, body map[string]any) (out service) {
	t.Helper()
	return callService(t, e, "PUT", "/"+id, want, body)
}

func callService(t *testing.T, e *testkit.Env, method, path string, want int, body any) (out service) {
	t.Helper()
	status, _, raw := e.Call(t, testkit.Admin, method, servicesPath+path, body)
	if status != want {
		t.Fatalf("%s %s: %d %s, want %d", method, path, status, raw, want)
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func refusedService(t *testing.T, e *testkit.Env, status int, code, method, path string, body any) {
	t.Helper()
	e.Refused(t, status, code, testkit.Admin, method, servicesPath+path, body)
}

func viewService(t *testing.T, e *testkit.Env, id string) (out service) {
	t.Helper()
	e.Must(t, "qits:agent", "GET", servicesPath+"/"+id, nil, &out)
	return out
}

func resultsOf(t *testing.T, e *testkit.Env, id, query string) (out []serviceResult) {
	t.Helper()
	e.Must(t, "qits:agent", "GET", servicesPath+"/"+id+"/results"+query, nil, &out)
	return out
}

// reportedService is a service of a report.
func reportedService(id, name string, generation int64, state string, outcome any) map[string]any {
	out := map[string]any{"id": id, "name": name, "consumer": "tests", "generation": generation, "state": state, "problem": nil, "image": "example:1", "replicas": 1,
		"running": 1, "update": nil, "inspectHash": nil, "tasks": []any{}, "result": nil}
	if outcome != nil {
		out["result"] = outcomeOf(generation, outcome.(string), nil)
	}
	return out
}

func outcomeOf(generation int64, outcome string, more map[string]any) map[string]any {
	out := map[string]any{"generation": generation, "outcome": outcome, "kept": false, "reason": nil, "problem": nil, "failedTasks": []any{}, "imageDigest": nil, "at": nil}
	maps.Copy(out, more)
	return out
}

// says has the machine take the wanted list and report these services.
func (m *machine) says(t *testing.T, services ...any) {
	t.Helper()
	m.take(t)
	m.swarm.services = append([]any{}, services...)
	m.report(t)
}

func (m *machine) only(t *testing.T) wantedService {
	t.Helper()
	list := m.take(t).Services
	if len(list) != 1 {
		t.Fatalf("%d services: %+v", len(list), list)
	}
	return list[0]
}

func (m *machine) open(t *testing.T, s wantedService) (out struct {
	Secrets, Files map[string]string
	RegistryLogin  *struct{ Username, Password string }
}) {
	t.Helper()
	if s.Sealed == nil || *s.SealedFor != m.key() {
		t.Fatalf("not sealed for %s: %+v", m.name, s)
	}
	raw, err := base64.StdEncoding.DecodeString(*s.Sealed)
	if err != nil {
		t.Fatal(err)
	}
	text, ok := box.OpenAnonymous(nil, raw, m.public, m.private)
	if !ok {
		t.Fatal("the box does not open")
	}
	if err := json.Unmarshal(text, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAServiceFromItsRequestToItsEnd(t *testing.T) {
	e, alpha := oneManager(t)
	id := cid(1)
	s := putService(t, e, id, 201, definition("d1", map[string]any{"memoryMb": 256, "environment": map[string]any{"A": "1"}}))
	if s.Generation != 1 || s.State != "waiting" || s.Swarm != theSwarm || str(s.Name) != "example" || s.Result.Outcome != "pending" || str(s.Result.Deployment) != "d1" ||
		*s.Replicas != 1 || *s.MemoryMb != 256 || s.Environment["A"] != "1" || s.Running != nil {
		t.Fatalf("%+v %+v", s, s.Result)
	}
	w := alpha.only(t)
	if w.Operation != "deploy" || w.Wanted != "running" || w.Generation != 1 || w.Settled || w.Begun || w.Recreate || str(w.Name) != "example" || w.Sealed != nil ||
		w.Definition["swarm"] != theSwarm || w.Definition["node"] != nil || w.Definition["timeoutSeconds"] != 180.0 || w.Definition["health"] != nil {
		t.Fatalf("%+v", w)
	}
	alpha.says(t, reportedService(id, "example", 1, "updating", "pending"))
	if w := alpha.only(t); !w.Begun || w.Settled {
		t.Errorf("%+v", w)
	}
	if s := viewService(t, e, id); s.State != "updating" || *s.Running != 1 || s.Result.Outcome != "pending" || s.ReportedAt == nil {
		t.Errorf("%+v", s)
	}
	alpha.says(t, reportedService(id, "example", 1, "running", "healthy"))
	if w := alpha.only(t); !w.Settled || !w.Recreate {
		t.Errorf("%+v", w)
	}
	revision := workload(t, e)
	alpha.says(t, reportedService(id, "example", 1, "running", nil)) // the result is taken over
	if s := viewService(t, e, id); s.State != "running" || s.Result.Outcome != "healthy" || s.Result.At == nil || workload(t, e) != revision {
		t.Errorf("%+v", s)
	}

	// The end needs a list with it, and a report without the service.
	if s := callService(t, e, "DELETE", "/"+id, 202, nil); s.State != "ending" || s.Wanted != "ended" {
		t.Errorf("%+v", s)
	}
	callService(t, e, "DELETE", "/"+id, 202, nil)
	refusedService(t, e, 409, "ended", "PUT", "/"+id, definition("d1", nil))
	refusedService(t, e, 409, "ended", "POST", "/"+id+"/restart", nil)
	refusedService(t, e, 409, "ended", "POST", "/"+id+"/handback", nil)
	refusedService(t, e, 409, "name-taken", "PUT", "/"+cid(2), definition("d1", nil))
	alpha.swarm.services = []any{}
	alpha.report(t) // of the list before
	if count(t, e, "service") != 1 {
		t.Fatal("a report of an older list has ended it")
	}
	alpha.says(t, reportedService(id, "example", 1, "running", nil))
	if w := alpha.only(t); w.Wanted != "ended" || count(t, e, "service") != 1 {
		t.Fatalf("it is still there: %+v", w)
	}
	list := alpha.take(t)
	alpha.revision += 1000 // of a database that was replaced by an older one
	alpha.swarm.services = []any{}
	alpha.report(t)
	if count(t, e, "service") != 1 {
		t.Fatal("a revision that never was has ended it")
	}
	alpha.revision = list.Revision
	alpha.swarm.silent = true
	alpha.report(t)
	if count(t, e, "service") != 1 {
		t.Fatal("a report without Swarm has ended it")
	}
	alpha.swarm.silent = false
	alpha.says(t, reportedService(id, "example", 1, "gone", nil))
	if count(t, e, "service") != 0 || len(alpha.take(t).Services) != 0 {
		t.Fatal("it is gone")
	}
	refusedService(t, e, 404, "unknown-service", "GET", "/"+id, nil)
}

func TestTheSameRequestChangesNothing(t *testing.T) {
	e, alpha := oneManager(t)
	id := cid(1)
	body := definition("d1", map[string]any{"registryLogin": map[string]any{"username": "u", "password": "p1"}, "secrets": map[string]any{"TOKEN": "t"}})
	putService(t, e, id, 201, body)
	for _, outcome := range []string{"pending", "failed", "rolled-back"} {
		if outcome == "rolled-back" {
			body["deployment"] = "d2" // tried again on purpose
			if s := putService(t, e, id, 200, body); s.Generation != 2 {
				t.Fatalf("%+v", s)
			}
		}
		generation := viewService(t, e, id).Generation
		alpha.says(t, reportedService(id, "example", generation, "running", outcome))
		revision := workload(t, e)
		body["registryLogin"] = map[string]any{"username": "u", "password": outcome}
		if s := putService(t, e, id, 200, body); s.Generation != generation || s.Result.Outcome != outcome || workload(t, e) != revision {
			t.Errorf("%s: %+v", outcome, s)
		}
		same := maps.Clone(body)
		same["swarm"] = theSwarm // another name of the same
		if s := putService(t, e, id, 200, same); s.Generation != generation {
			t.Errorf("%s: %+v", outcome, s)
		}
	}
	if w := alpha.only(t); w.Recreate || !w.Settled {
		t.Errorf("%+v", w)
	}
	body["secrets"], body["deployment"] = map[string]any{"TOKEN": "other"}, "d2b"
	if s := putService(t, e, id, 200, body); s.Generation != 3 {
		t.Errorf("another secret: %+v", s)
	}
	// Also when the swarm goes by another name now.
	alpha.says(t, reportedService(id, "example", 3, "running", "healthy"))
	e.Sync(t, "renamed", "beta", "gamma")
	if s := putService(t, e, id, 200, body); s.Generation != 3 {
		t.Errorf("%+v", s)
	}
	body["deployment"] = "d3"
	refusedService(t, e, 404, "unknown-swarm", "PUT", "/"+id, body)
}

func TestWhatHasBegunIsNotOvertaken(t *testing.T) {
	e, alpha := oneManager(t)
	id := cid(1)
	putService(t, e, id, 201, definition("d1", nil))
	alpha.take(t) // it has the list, and has said nothing
	// What they start from is in Swarm, and the first definition is not yet: it would be lost.
	refusedService(t, e, 409, "update-running", "POST", "/"+id+"/restart", nil)
	refusedService(t, e, 409, "update-running", "PUT", "/"+id+"/replicas", map[string]any{"replicas": 3})
	if s := putService(t, e, id, 200, definition("d2", nil)); s.Generation != 2 {
		t.Fatalf("%+v", s)
	}
	if r := resultsOf(t, e, id, ""); len(r) != 2 || r[0].Outcome != "pending" || r[1].Outcome != "superseded" || r[1].At == nil {
		t.Errorf("%+v", r)
	}
	alpha.says(t, reportedService(id, "example", 1, "running", "healthy")) // it was quicker
	if r := resultsOf(t, e, id, "?deployment=d1"); len(r) != 1 || r[0].Outcome != "superseded" {
		t.Errorf("a result has changed: %+v", r)
	}
	if s := viewService(t, e, id); s.State != "waiting" || s.Running != nil {
		t.Errorf("%+v", s)
	}
	v := reportedService(id, "example", 1, "running", nil)
	v["result"] = outcomeOf(2, "pending", nil) // begun, by its result only
	alpha.says(t, v)
	refusedService(t, e, 409, "update-running", "PUT", "/"+id, definition("d3", nil))
	refusedService(t, e, 409, "update-running", "POST", "/"+id+"/restart", map[string]any{"deployment": "r1"})
	refusedService(t, e, 409, "update-running", "PUT", "/"+id+"/replicas", map[string]any{"replicas": 3})
	putService(t, e, id, 200, definition("d2", nil))
	alpha.says(t, reportedService(id, "example", 2, "running", "rolled-back"))
	alpha.says(t, reportedService(id, "example", 2, "running", "healthy"))
	if s := viewService(t, e, id); s.Result.Outcome != "rolled-back" || s.State != "running" {
		t.Errorf("a result has changed: %+v", s.Result)
	}
}

func TestRestartAndScale(t *testing.T) {
	e, alpha := oneManager(t)
	id := cid(1)
	path := "/" + id
	putService(t, e, id, 201, definition("d1", nil))
	alpha.says(t, reportedService(id, "example", 1, "running", "healthy"))
	for range 2 {
		if s := callService(t, e, "POST", path+"/restart", 200, map[string]any{"deployment": "r1"}); s.Generation != 2 || s.Result.Operation != "restart" || str(s.Result.Deployment) != "r1" {
			t.Fatalf("%+v", s)
		}
	}
	if w := alpha.only(t); w.Operation != "restart" || w.Definition["deployment"] != "d1" || !w.Recreate || w.Settled || w.Begun {
		t.Errorf("%+v", w)
	}
	alpha.says(t, reportedService(id, "example", 2, "running", "failed"))
	if w := alpha.only(t); !w.Recreate {
		t.Error("the definition is still a good one")
	}
	for range 2 {
		if s := callService(t, e, "PUT", path+"/replicas", 200, map[string]any{"replicas": 0, "deployment": "s1"}); s.Generation != 3 || *s.Replicas != 0 {
			t.Fatalf("%+v", s)
		}
	}
	callService(t, e, "PUT", path+"/replicas", 200, map[string]any{"replicas": 0})
	if w := alpha.only(t); w.Operation != "scale" || *w.Replicas != 0 || w.Definition["replicas"] != 0.0 || w.Generation != 3 {
		t.Errorf("%+v", w)
	}
	alpha.says(t, reportedService(id, "example", 3, "stopped", "healthy"))
	if s := viewService(t, e, id); s.State != "stopped" {
		t.Errorf("%+v", s)
	}
	// The old and the new number are both the same request.
	for _, replicas := range []int{1, 0} {
		if s := putService(t, e, id, 200, definition("d1", map[string]any{"replicas": replicas})); s.Generation != 3 || *s.Replicas != 0 {
			t.Errorf("%+v", s)
		}
	}
	if s := putService(t, e, id, 200, definition("d2", map[string]any{"replicas": 2})); s.Generation != 4 || *s.Replicas != 2 {
		t.Errorf("%+v", s)
	}
	alpha.says(t, reportedService(id, "example", 4, "running", "rolled-back"))
	if alpha.only(t).Recreate {
		t.Error("a definition that failed is no good one")
	}
	callService(t, e, "POST", path+"/restart", 200, nil)
	alpha.says(t, reportedService(id, "example", 5, "running", "healthy"))
	if alpha.only(t).Recreate {
		t.Error("a restart makes no definition a good one")
	}
	callService(t, e, "POST", path+"/restart", 200, nil) // without a word each one counts
	if s := viewService(t, e, id); s.Generation != 6 || s.Result.Deployment != nil {
		t.Errorf("%+v", s)
	}
	refusedService(t, e, 400, "invalid-request", "PUT", path+"/replicas", map[string]any{})
	refusedService(t, e, 400, "invalid-request", "PUT", path+"/replicas", map[string]any{"replicas": -1})
	refusedService(t, e, 404, "unknown-service", "POST", "/"+cid(9)+"/restart", nil)

	for i := range 20 {
		alpha.says(t, reportedService(id, "example", int64(6+i), "running", "healthy"))
		callService(t, e, "POST", path+"/restart", 200, nil)
	}
	if r := resultsOf(t, e, id, ""); len(r) != 20 || r[0].Generation != 26 || r[19].Generation != 7 {
		t.Errorf("%d results", len(r))
	}
}

func TestTheSecretsOfAService(t *testing.T) {
	const secret, content, password = "s3cr3t-value", "s3cr3t-content", "s3cr3t-password"
	e, alpha, beta := twoManagers(t)
	id := cid(1)
	s := putService(t, e, id, 201, definition("d1", map[string]any{"secrets": map[string]any{"TOKEN": secret},
		"registryLogin": map[string]any{"username": "u", "password": password},
		"secretFiles":   []any{map[string]any{"secret": "example-key", "path": "tls.key", "content": content, "mode": 288, "labels": map[string]any{"app": "x"}}}}))
	if !slices.Equal(s.SecretNames, []string{"TOKEN"}) || count(t, e, "service_secret") != 2 {
		t.Fatalf("%+v", s)
	}
	w := alpha.only(t)
	if o := alpha.open(t, w); o.Secrets["TOKEN"] != secret || o.Files["example-key"] != content || o.RegistryLogin.Password != password {
		t.Errorf("%+v", o)
	}
	file := w.Definition["secretFiles"].([]any)[0].(map[string]any)
	if _, ok := file["content"]; ok || file["mode"] != 288.0 || file["uid"] != "0" || file["labels"].(map[string]any)["app"] != "x" || !slices.Equal(w.SecretNames, []string{"TOKEN"}) {
		t.Errorf("%+v", file)
	}
	var stored string
	if err := e.Pool.QueryRow(t.Context(), "SELECT string_agg(s::text, '') || (SELECT string_agg(encode(x.sealed, 'escape'), '') FROM service_secret x) FROM service s").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	_, _, answer := e.Call(t, testkit.Admin, "GET", servicesPath+"/"+id, nil)
	_, _, listed := e.Call(t, testkit.Admin, "GET", servicesPath, nil)
	for where, text := range map[string]string{"database": stored, "answer": string(answer), "list": string(listed), "log": e.Log.String()} {
		for _, value := range []string{secret, content, password} {
			if strings.Contains(text, value) {
				t.Errorf("%s has %s", where, value)
			}
		}
	}

	// beta acts, and has its own box.
	e.Clock.Add(4*time.Minute + time.Second)
	beta.report(t)
	if o := beta.open(t, beta.only(t)); o.Secrets["TOKEN"] != secret {
		t.Errorf("%+v", o)
	}
	// One that joined later has none, and can see that something is missing.
	gamma := withDocker(t, e, 3, "gamma", 4000)
	nodes := []any{inSwarm("m1", "manager"), inSwarm("m2", "manager"), inSwarm("m3", "manager")}
	gamma.swarm = &member{id: theSwarm, node: "m3", role: "manager", nodes: nodes, services: []any{}, unmanaged: []any{}, tasks: []any{}, names: []any{}}
	e.Clock.Add(4*time.Minute + time.Second)
	gamma.report(t)
	if w := gamma.only(t); w.Sealed != nil || w.SealedFor != nil || !slices.Equal(w.SecretNames, []string{"TOKEN"}) {
		t.Errorf("%+v", w)
	}

	// No key at all.
	e.Exec(t, "UPDATE docker_agent SET sealing_key = NULL")
	refusedService(t, e, 409, "swarm-away", "PUT", "/"+cid(2), definition("d1", map[string]any{"name": "other", "swarm": theSwarm, "secrets": map[string]any{"A": "b"}}))
	putService(t, e, cid(2), 201, definition("d1", map[string]any{"name": "other", "swarm": theSwarm}))
}

func TestWhoActsForASwarm(t *testing.T) {
	e, alpha, beta := twoManagers(t)
	id, going, lost := cid(1), cid(2), cid(3)
	putService(t, e, id, 201, definition("d1", nil))
	putService(t, e, going, 201, definition("d1", map[string]any{"name": "going"}))
	alpha.says(t, reportedService(id, "example", 1, "updating", "pending"), reportedService(going, "going", 1, "running", "healthy"), reportedService(lost, "lost", 4, "running", nil))
	if list := beta.take(t); len(list.Services) != 0 {
		t.Fatalf("%+v", list.Services)
	}

	// What a manager that does not act says of the services counts for nothing, of the swarm it does.
	beta.swarm.services = []any{reportedService(id, "example", 1, "running", "healthy"), reportedService(cid(9), "nobody", 1, "running", nil)}
	beta.swarm.unmanaged = []any{map[string]any{"name": "x", "application": "x", "image": "x"}}
	beta.swarm.names = []any{"data"}
	beta.swarm.nodes = append(slices.Clone(beta.swarm.nodes), inSwarm("m4", "worker"))
	beta.report(t)
	if s := viewService(t, e, id); s.State != "updating" || s.Result.Outcome != "pending" {
		t.Errorf("%+v", s)
	}
	type swarm struct {
		ID            string
		ActingManager *struct{ Target string }
		Away          bool
		Nodes         []struct {
			ID   string
			Node *struct{ Target string }
		}
		UpstreamDNS []string
		Unmanaged   []struct{ Name, Application string }
	}
	look := func() swarm {
		t.Helper()
		var all []swarm
		e.Must(t, "qits:agent", "GET", "/nodes/api/swarms", nil, &all)
		if len(all) != 1 {
			t.Fatalf("%+v", all)
		}
		return all[0]
	}
	if s := look(); s.ActingManager.Target != "alpha" || s.Away || len(s.Nodes) != 4 || s.Nodes[1].Node.Target != "beta" || s.Nodes[3].Node != nil ||
		!slices.Equal(s.UpstreamDNS, []string{"192.0.2.1"}) || len(s.Unmanaged) != 0 {
		t.Errorf("%+v", s)
	}
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/orphans/alpha/service/"+lost, nil, nil)
	callService(t, e, "DELETE", "/"+going, 202, nil)

	clean := func() {
		t.Helper()
		if err := e.Nodes.CleanUp(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	before := alpha.take(t).Revision
	e.Clock.Add(50 * time.Second)
	beta.report(t)
	clean()
	if s := look(); s.ActingManager.Target != "alpha" || workload(t, e) != before {
		t.Fatalf("too early: %+v", s)
	}
	// The agent of alpha may still change something for a while, though it hears nothing.
	e.Clock.Add(3 * time.Minute)
	beta.report(t)
	clean()
	if s := look(); s.ActingManager.Target != "alpha" || workload(t, e) != before {
		t.Fatalf("too early: %+v", s)
	}
	e.Clock.Add(11 * time.Second)
	clean() // nobody asks for anything
	if s := look(); s.ActingManager.Target != "beta" || !slices.Equal(s.UpstreamDNS, []string{"192.0.2.2"}) {
		t.Fatalf("%+v", s)
	}
	if list := beta.take(t); len(list.Services) != 2 || list.Revision <= before || !list.Services[0].Begun || len(list.Removals) != 1 || list.Removals[0].ID != lost {
		t.Errorf("%+v", list)
	}
	if list := alpha.take(t); len(list.Services) != 0 || list.Revision <= before || len(list.Removals) != 0 {
		t.Errorf("%+v", list)
	}
	// The report that it repeats counts now.
	beta.revision = before
	beta.report(t)
	if s := viewService(t, e, id); s.State != "running" || s.Result.Outcome != "healthy" {
		t.Errorf("%+v", s)
	}
	if count(t, e, "service") != 2 || count(t, e, "orphan_removal") != 1 {
		t.Error("the new one has not confirmed that it is gone")
	}
	beta.take(t)
	beta.report(t)
	if count(t, e, "service") != 1 || count(t, e, "orphan_removal") != 0 {
		t.Error("it has")
	}

	// alpha is back, and beta stays: until its Docker does not answer.
	alpha.report(t)
	if s := look(); s.ActingManager.Target != "beta" {
		t.Errorf("%+v", s)
	}
	beta.docker = nil
	beta.report(t)
	if s := look(); s.ActingManager.Target != "alpha" {
		t.Errorf("%+v", s)
	}
	alpha.docker = nil
	alpha.report(t)
	if s := look(); s.ActingManager.Target != "alpha" { // nobody else can
		t.Errorf("%+v", s)
	}
	alpha.docker = beta.name // anything: it answers again
	alpha.swarm.role = "worker"
	alpha.report(t)
	beta.docker = beta.name
	beta.report(t)
	if s := look(); s.ActingManager.Target != "beta" {
		t.Errorf("alpha is no manager any more: %+v", s)
	}

	e.Clock.Add(61 * time.Second)
	if s := viewService(t, e, id); s.State != "swarm-away" || str(s.LastState) != "running" || !s.StateSince.Equal(e.Clock.Now().Add(-61*time.Second)) || !look().Away {
		t.Errorf("%+v", s)
	}
	e.Clock.Add(3 * time.Minute) // now beta has lost its turn
	// A report that repeats the last one is enough.
	alpha.swarm.role = "manager"
	alpha.report(t)
	e.Clock.Add(30 * time.Second)
	beta.report(t)
	alpha.report(t)
	if s := look(); s.ActingManager.Target != "alpha" {
		t.Errorf("%+v", s)
	}
	e.Clock.Add(4 * time.Minute)
	beta.report(t)
	if s := look(); s.ActingManager.Target != "alpha" {
		t.Errorf("too early: %+v", s)
	}
	e.Clock.Add(time.Second)
	beta.report(t)
	if s := look(); s.ActingManager.Target != "beta" {
		t.Errorf("%+v", s)
	}
}

func TestAnAgentFromBeforeGetsNoServices(t *testing.T) {
	e, alpha := oneManager(t)
	putService(t, e, cid(1), 201, definition("d1", nil))
	was := alpha.swarm
	alpha.swarm, alpha.docker = nil, map[string]any{"version": "29.1", "swarm": "manager", "kvm": false, "architecture": "amd64"}
	alpha.report(t)
	if list := alpha.take(t); len(list.Services) != 0 {
		t.Errorf("%+v", list.Services)
	}
	alpha.swarm = was
	alpha.report(t)
	alpha.only(t)
}

func TestWhereTheDataOfAServiceIs(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta", "gamma", "delta")
	nodes := []any{inSwarm("m1", "manager"), inSwarm("m2", "worker"), inSwarm("m3", "worker")}
	alpha := inTheSwarm(t, e, 1, "alpha", "manager", nodes...)
	beta := inTheSwarm(t, e, 2, "beta", "worker")
	withDocker(t, e, 3, "gamma", 4000)
	mount := func(name string) any { return map[string]any{"name": name, "path": "/" + name} }
	refusedService(t, e, 400, "invalid-request", "PUT", "/"+cid(1), definition("d1", map[string]any{"name": "a.b"}))
	refusedService(t, e, 404, "unknown-node", "PUT", "/"+cid(1), definition("d1", map[string]any{"node": "nobody"}))
	refusedService(t, e, 400, "invalid-request", "PUT", "/"+cid(1), definition("d1", map[string]any{"node": "gamma"}))
	refusedService(t, e, 404, "unknown-swarm", "PUT", "/"+cid(1), definition("d1", map[string]any{"swarm": "beta"})) // no manager
	refusedService(t, e, 404, "unknown-swarm", "PUT", "/"+cid(1), definition("d1", map[string]any{"swarm": "nobody"}))
	refusedService(t, e, 400, "invalid-request", "PUT", "/"+cid(1), definition("d1", map[string]any{"node": "beta", "volumes": []any{mount("a"), mount("b")}}))
	body := definition("d1", map[string]any{"node": "beta"})
	putService(t, e, cid(1), 201, body)
	putService(t, e, cid(2), 201, definition("d1", map[string]any{"name": "without"}))
	body["node"] = testkit.ID(2)
	if s := putService(t, e, cid(1), 200, body); s.Generation != 1 {
		t.Errorf("%+v", s)
	}
	// Seed legacy volumes on cid(1) to verify DataNodes reporting for pre-existing services alongside GET /swarms/{swarm}/volumes.
	e.Exec(t, `UPDATE service SET spec = jsonb_set(spec, '{volumes}', '[{"name":"a","path":"/a","readOnly":false},{"name":"b","path":"/b","readOnly":false}]'::jsonb), volume_names = ARRAY['a','b'] WHERE id = $1`, cid(1))
	list := alpha.take(t)
	if w := list.Services[0]; w.Definition["node"] != "m2" || len(w.DataNodes) != 0 {
		t.Errorf("%+v", w)
	}
	beta.swarm.names = []any{"b", "a", "c"}
	beta.report(t)
	alpha.swarm.names = []any{"a"}
	alpha.report(t)
	after := alpha.take(t)
	if after.Revision <= list.Revision || !slices.Equal(after.Services[0].DataNodes, []string{"m2"}) || len(after.Services[1].DataNodes) != 0 {
		t.Errorf("%+v", after.Services)
	}
	var have []struct {
		ID, Hostname string
		Node         struct{ Target string }
	}
	e.Must(t, "qits:agent", "GET", "/nodes/api/swarms/alpha/volumes?name=a", nil, &have)
	if len(have) != 2 || have[1].ID != "m2" || have[1].Hostname != "host-m2" || have[1].Node.Target != "beta" {
		t.Errorf("%+v", have)
	}
	e.Refused(t, 400, "invalid-request", "qits:agent", "GET", "/nodes/api/swarms/alpha/volumes", nil)
	e.Refused(t, 404, "unknown-swarm", "qits:agent", "GET", "/nodes/api/swarms/nobody/volumes?name=a", nil)

	// The containers of tasks are known from the node that each runs on.
	beta.swarm.tasks = []any{map[string]any{"id": "c1", "task": "t1", "state": "exited", "health": "unhealthy", "exitCode": 137, "outOfMemory": true}}
	beta.report(t)
	v := reportedService(cid(1), "example", 1, "degraded", nil)
	v["tasks"] = []any{map[string]any{"id": "t1", "slot": 1, "nodeId": "m2", "wanted": "shutdown", "state": "failed", "since": nil, "error": "boom", "exitCode": nil, "image": "example:1", "container": "c1"},
		map[string]any{"id": "t2", "slot": 1, "nodeId": nil, "wanted": "running", "state": "pending", "since": nil, "error": nil, "exitCode": nil, "image": "example:1", "container": nil}}
	alpha.says(t, v)
	s := viewService(t, e, cid(1))
	if len(s.Tasks) != 2 || s.Tasks[0].Health != "unhealthy" || !s.Tasks[0].OutOfMemory || *s.Tasks[0].ExitCode != 137 || str(s.Tasks[0].Node.Target) != "beta" || s.Tasks[1].Node != nil {
		t.Errorf("%+v", s.Tasks)
	}
}

func TestTakingOverAndHandingBack(t *testing.T) {
	e, alpha := oneManager(t)
	alpha.swarm.unmanaged = []any{map[string]any{"name": "dev-old", "application": "env:old", "image": "old:1"}}
	alpha.report(t)
	id := cid(1)
	body := map[string]any{"consumer": "tests", "swarm": "alpha", "application": "env:old"}
	refusedService(t, e, 400, "invalid-request", "POST", "/"+id+"/takeover", map[string]any{"consumer": "tests", "swarm": "alpha"})
	refusedService(t, e, 404, "unknown-swarm", "POST", "/"+id+"/takeover", map[string]any{"consumer": "tests", "swarm": "x", "application": "env:old"})
	s := callService(t, e, "POST", "/"+id+"/takeover", 201, body)
	if s.Generation != 1 || s.Name != nil || s.Replicas != nil || str(s.Application) != "env:old" || s.Result.Operation != "takeover" {
		t.Fatalf("%+v", s)
	}
	callService(t, e, "POST", "/"+id+"/takeover", 200, body)
	refusedService(t, e, 409, "name-taken", "POST", "/"+cid(2)+"/takeover", body)
	if w := alpha.only(t); w.Operation != "takeover" || w.Definition != nil || w.Name != nil || str(w.Application) != "env:old" {
		t.Errorf("%+v", w)
	}
	put := definition("d1", map[string]any{"name": "dev-old"})
	refusedService(t, e, 409, "update-running", "PUT", "/"+id, put) // it needs the takeover
	refusedService(t, e, 409, "update-running", "POST", "/"+id+"/restart", nil)
	v := reportedService(id, "dev-old", 1, "running", "healthy")
	v["replicas"] = 3
	alpha.says(t, v)
	if s := viewService(t, e, id); str(s.Name) != "dev-old" || *s.Replicas != 3 || s.Image != nil || s.State != "running" {
		t.Errorf("%+v", s)
	}
	if w := alpha.only(t); str(w.Name) != "dev-old" || w.Recreate || !w.Settled {
		t.Errorf("%+v", w)
	}
	refusedService(t, e, 409, "name-fixed", "PUT", "/"+id, definition("d1", nil))
	refusedService(t, e, 409, "name-taken", "PUT", "/"+cid(3), put)
	callService(t, e, "POST", "/"+id+"/restart", 200, nil)
	if w := alpha.only(t); w.Definition != nil || w.Operation != "restart" {
		t.Errorf("%+v", w)
	}
	if s := putService(t, e, id, 200, put); s.Generation != 3 || str(s.Image) != "example:1" {
		t.Errorf("%+v", s)
	}
	callService(t, e, "POST", "/"+id+"/takeover", 200, body) // the first call comes again
	if s := callService(t, e, "POST", "/"+id+"/handback", 202, nil); s.Wanted != "released" || s.State != "ending" {
		t.Errorf("%+v", s)
	}
	refusedService(t, e, 409, "ended", "DELETE", "/"+id, nil)
	refusedService(t, e, 409, "ended", "POST", "/"+id+"/takeover", body)
	if w := alpha.only(t); w.Wanted != "released" {
		t.Errorf("%+v", w)
	}
	alpha.says(t)
	refusedService(t, e, 404, "unknown-service", "GET", "/"+id, nil)

	// One that fails has no name.
	callService(t, e, "POST", "/"+cid(4)+"/takeover", 201, body)
	v = reportedService(cid(4), "", 1, "gone", nil)
	v["result"] = outcomeOf(1, "failed", map[string]any{"reason": "not-found", "problem": "there is\nnone"})
	alpha.says(t, v)
	if s := viewService(t, e, cid(4)); str(s.Result.Reason) != "not-found" || str(s.Result.Problem) != "there is none" {
		t.Errorf("%+v", s.Result)
	}
	refusedService(t, e, 409, "name-fixed", "PUT", "/"+cid(4), put)
	refusedService(t, e, 409, "name-fixed", "POST", "/"+cid(4)+"/restart", nil)
	callService(t, e, "POST", "/"+cid(4)+"/handback", 202, nil)
	alpha.says(t)
	if count(t, e, "service") != 0 {
		t.Error("it is still there")
	}
}

func TestAServiceThatNobodyHeardOfGoesAtOnce(t *testing.T) {
	e, alpha := oneManager(t)
	putService(t, e, cid(1), 201, definition("d1", nil))
	callService(t, e, "DELETE", "/"+cid(1), 204, nil)
	refusedService(t, e, 404, "unknown-service", "DELETE", "/"+cid(1), nil)
	callService(t, e, "POST", "/"+cid(1)+"/takeover", 201, map[string]any{"consumer": "tests", "swarm": "alpha", "application": "x"})
	callService(t, e, "POST", "/"+cid(1)+"/handback", 204, nil)
	if len(alpha.take(t).Services) != 0 {
		t.Error("it is in the list")
	}

	// Nor can anybody confirm an end when the swarm was dissolved.
	putService(t, e, cid(2), 201, definition("d1", nil))
	putService(t, e, cid(3), 201, definition("d1", map[string]any{"name": "other"}))
	alpha.says(t, reportedService(cid(2), "example", 1, "running", "healthy"))
	callService(t, e, "DELETE", "/"+cid(2), 202, nil)
	alpha.swarm = &member{role: "none", tasks: []any{}, names: []any{}, silent: true}
	alpha.report(t)
	if list := alpha.take(t); len(list.Services) != 0 {
		t.Errorf("%+v", list.Services)
	}
	if err := e.Nodes.CleanUp(t.Context()); err != nil {
		t.Fatal(err)
	}
	refusedService(t, e, 404, "unknown-service", "GET", "/"+cid(2), nil)
	if s := viewService(t, e, cid(3)); s.State != "swarm-away" {
		t.Errorf("%+v", s)
	}
	callService(t, e, "DELETE", "/"+cid(3), 204, nil)
	if err := e.Nodes.CleanUp(t.Context()); err != nil {
		t.Fatal(err)
	}
	if count(t, e, "swarm") != 0 {
		t.Error("the swarm is still known")
	}
}

func TestServicesOfALostDatabase(t *testing.T) {
	e, alpha := oneManager(t)
	alpha.swarm.services = []any{reportedService(cid(1), "example", 7, "running", nil), reportedService(cid(2), "other", 2, "stopped", nil), reportedService(cid(3), "third", 1, "gone", nil)}
	alpha.report(t)
	o := orphansOf(t, e)
	if len(o) != 2 || o[0].Kind != "service" || o[0].ID != cid(1) || o[0].State != "running" || o[0].Node.Target != "alpha" || o[0].Name != "example" || o[1].State != "stopped" {
		t.Fatalf("%+v", o)
	}
	refusedService(t, e, 409, "name-fixed", "PUT", "/"+cid(1), definition("d1", map[string]any{"name": "another"}))
	if s := putService(t, e, cid(1), 201, definition("d1", nil)); s.Generation != 8 || s.State != "waiting" || len(orphansOf(t, e)) != 1 {
		t.Errorf("%+v", s)
	}
	e.Refused(t, 404, "unknown-orphan", testkit.Admin, "DELETE", "/nodes/api/orphans/alpha/service/"+cid(1), nil)
	for range 2 {
		e.Must(t, testkit.Admin, "DELETE", "/nodes/api/orphans/alpha/service/"+cid(2), nil, nil)
	}
	if o := orphansOf(t, e); o[0].State != "removing" {
		t.Errorf("%+v", o)
	}
	refusedService(t, e, 409, "ended", "PUT", "/"+cid(2), definition("d1", map[string]any{"name": "other"}))
	list := alpha.take(t)
	if len(list.Removals) != 1 || list.Removals[0].Kind != "service" || list.Removals[0].ID != cid(2) {
		t.Fatalf("%+v", list.Removals)
	}
	alpha.report(t)
	if count(t, e, "orphan_removal") != 1 {
		t.Error("it is still there")
	}
	alpha.says(t, reportedService(cid(1), "example", 7, "running", nil))
	if count(t, e, "orphan_removal") != 0 || len(orphansOf(t, e)) != 0 {
		t.Error("it is gone")
	}
}

func TestWhatAFailureShows(t *testing.T) {
	e, alpha := oneManager(t)
	id := cid(1)
	putService(t, e, id, 201, definition("d1", nil))
	v := reportedService(id, "example", 1, "degraded", nil)
	task := map[string]any{"id": "t1", "nodeId": "m1", "state": "failed", "error": "exit 1", "exitCode": 1, "log": "first\n" + strings.Repeat("ä", 4000) + "\x00\nlast"}
	v["result"] = outcomeOf(1, "failed", map[string]any{"reason": "unhealthy", "problem": "it does not\nstart", "failedTasks": []any{task, task, task, task}, "at": "2026-01-05T07:59:00Z"})
	alpha.says(t, v)
	r := viewService(t, e, id).Result
	if r.Outcome != "failed" || str(r.Reason) != "unhealthy" || str(r.Problem) != "it does not start" || len(r.FailedTasks) != 3 || r.At.Hour() != 7 {
		t.Fatalf("%+v", r)
	}
	f := r.FailedTasks[0]
	if len(*f.Log) > 6<<10 || len(*f.Log) < 6<<10-4 || !strings.HasSuffix(*f.Log, "ä\nlast") || str(f.Node.Hostname) != "host-m1" || str(f.Node.Target) != "alpha" {
		t.Errorf("%+v", f)
	}
	var all []service
	e.Must(t, "qits:agent", "GET", servicesPath+"?swarm=alpha&consumer=tests", nil, &all)
	if len(all) != 1 || all[0].Tasks != nil || all[0].Inspect != nil || all[0].Result.FailedTasks[0].Log != nil {
		t.Errorf("%+v", all)
	}
	e.Must(t, "qits:agent", "GET", servicesPath+"?consumer=others", nil, &all)
	if len(all) != 0 {
		t.Errorf("%+v", all)
	}
	e.Refused(t, 404, "unknown-swarm", "qits:agent", "GET", servicesPath+"?swarm=x", nil)
}

func TestTheInspectDocumentOfAService(t *testing.T) {
	e, alpha, beta := twoManagers(t)
	putService(t, e, cid(1), 201, definition("d1", nil))
	v := reportedService(cid(1), "example", 1, "running", nil)
	hash := strings.Repeat("ab", 32)
	v["inspectHash"] = hash
	alpha.says(t, v)
	if !slices.Equal(alpha.swarm.asked, []string{cid(1)}) {
		t.Errorf("%q", alpha.swarm.asked)
	}
	beta.report(t)
	if len(beta.swarm.asked) != 0 {
		t.Errorf("%q", beta.swarm.asked)
	}
	path := "/nodes/api/agent/services/" + cid(1) + "/inspect"
	document := `{"ID":"abc","Pad":"` + strings.Repeat("x", 400<<10) + `"}`
	e.Refused(t, 404, "unknown-service", "", "PUT", path, document, beta.headers(t, "Inspect-Hash", hash)...)
	e.Must(t, "", "PUT", path, document, nil, alpha.headers(t, "Inspect-Hash", hash)...)
	alpha.report(t)
	if s := viewService(t, e, cid(1)); len(alpha.swarm.asked) != 0 || string(s.Inspect) != document {
		t.Errorf("%q", alpha.swarm.asked)
	}
	e.Refused(t, 400, "invalid-request", "", "PUT", path, `{"a":"`+strings.Repeat("x", 512<<10)+`"}`, alpha.headers(t)...)
	e.Refused(t, 400, "invalid-request", "", "PUT", path, "[]", alpha.headers(t)...)
}

func TestTheServicesOfASwarmHaveALimit(t *testing.T) {
	e, _ := oneManager(t)
	large := func(n int) map[string]any {
		return definition("d1", map[string]any{"name": fmt.Sprintf("s%d", n), "environment": map[string]any{"A": strings.Repeat("x", 500<<10)}})
	}
	n := 0
	for ; n < 30; n++ {
		if status, _, raw := e.Call(t, testkit.Admin, "PUT", servicesPath+"/"+cid(n), large(n)); status != 201 {
			if !strings.Contains(string(raw), `"too-large"`) || status != 409 {
				t.Fatalf("%d %s", status, raw)
			}
			break
		}
	}
	if n != 24 || count(t, e, "service") != 24 {
		t.Errorf("%d have a place", n)
	}
	if s := putService(t, e, cid(1), 200, definition("d2", map[string]any{"name": "s1"})); s.Generation != 2 {
		t.Errorf("a smaller one: %+v", s)
	}
	refusedService(t, e, 400, "invalid-request", "PUT", "/"+cid(50), definition("d1", map[string]any{"environment": map[string]any{"A": strings.Repeat("x", 513<<10)}}))
}

func TestReportsOfASwarmThatAreWrong(t *testing.T) {
	e, alpha := oneManager(t)
	for name, change := range map[string]func(map[string]any){
		"id":          func(s map[string]any) { s["id"] = "" },
		"no nodes":    func(s map[string]any) { delete(s, "nodes") },
		"no services": func(s map[string]any) { s["services"] = nil },
		"node twice":  func(s map[string]any) { s["nodes"] = []any{inSwarm("m1", "manager"), inSwarm("m1", "manager")} },
		"revision":    func(s map[string]any) { s["revision"] = -1 },
		"state":       func(s map[string]any) { s["services"] = []any{reportedService(cid(1), "a", 1, "asleep", nil)} },
		"outcome":     func(s map[string]any) { s["services"] = []any{reportedService(cid(1), "a", 1, "running", "great")} },
		"twice": func(s map[string]any) {
			s["services"] = []any{reportedService(cid(1), "a", 1, "running", nil), reportedService(cid(1), "a", 1, "running", nil)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			body := alpha.body()
			change(body["swarm"].(map[string]any))
			e.Refused(t, 400, "invalid-request", "", "PUT", wantedPath, body, alpha.headers(t)...)
		})
	}
	alpha.says(t, reportedService("not-ours", "a", 1, "running", nil))
	if o := orphansOf(t, e); len(o) != 0 {
		t.Errorf("%+v", o)
	}
}

func TestWhoMayChangeServices(t *testing.T) {
	e, _ := oneManager(t)
	putService(t, e, cid(1), 201, definition("d1", nil))
	path := servicesPath + "/" + cid(1)
	for _, caller := range []string{"qits:agent", "qits:desk"} {
		for _, call := range [][2]string{{"PUT", ""}, {"DELETE", ""}, {"POST", "/restart"}, {"PUT", "/replicas"}, {"POST", "/takeover"}, {"POST", "/handback"}} {
			if status, _, _ := e.Call(t, caller, call[0], path+call[1], map[string]any{}); status != 403 {
				t.Errorf("%s %s%s: %d", caller, call[0], call[1], status)
			}
		}
		for _, read := range []string{servicesPath, path, path + "/results", "/nodes/api/swarms", "/nodes/api/swarms/alpha/volumes?name=x"} {
			e.Must(t, caller, "GET", read, nil, nil)
		}
	}
}
