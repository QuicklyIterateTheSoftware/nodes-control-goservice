package server_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/nacl/box"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const (
	containersPath = "/nodes/api/containers"
	wantedPath     = "/nodes/api/agent/containers"
	mebi           = 1 << 20
)

// cid is the id of the n-th container that a consumer requests.
func cid(n int) string { return fmt.Sprintf("0c000000-0000-4000-8000-%012d", n) }

type container struct {
	ID, Consumer, Image, Wanted, State, Health, RequestedBy string
	Reference, LastState, Problem, ImageDigest              *string
	Node                                                    struct{ ID, Target string }
	MemoryMb                                                int
	Generation                                              int64
	Environment                                             map[string]string
	SecretNames                                             []string
	Volumes                                                 []struct {
		ID, Name, DockerName string
		Mounted              bool
		SizeBytes            *int64
	}
	RequestedAt, StateSince           time.Time
	StartedAt, FinishedAt, ReportedAt *time.Time
	ExitCode                          *int
	OutOfMemory                       bool
	PullFailed                        bool
	MemoryUsedBytes                   *int64
	Inspect                           json.RawMessage
}

type wanted struct {
	Version    int
	Revision   int64
	Network    struct{ ID, Name string }
	Containers []struct {
		ID, Wanted, Consumer string
		Generation           int64
		MemoryMb             int
		Spec                 struct {
			Image                  string
			Environment            map[string]string
			StopTimeoutSeconds     int
			Restart                struct{ Policy string }
			Volumes, SharedVolumes []struct {
				ID, Name, DockerName, Path string
				ReadOnly                   bool
				Subpath                    *string
			}
			Directories       []wantedDirectory
			Tmpfs             []wantedTmpfs
			SwapMb            int
			ProcessSandbox    bool
			KeepOnPullFailure bool
		}
		SecretNames       []string
		Sealed, SealedFor *string
	}
	Services []wantedService
	Removals []struct{ Kind, ID string }
	Logs     []struct {
		ID, Container string
		Cursor        *string
		Limit         int
	}
	ServiceLogs []struct {
		ID, Service string
		Task        *string
		Limit       int
	}
	Mirror *struct {
		Manager, Image    string
		Environment       map[string]string
		SecretNames       []string
		Sealed, SealedFor *string
		Resets            struct{ Git, Packages, Images int }
	}
	BackupStore *struct {
		BindAddress     string
		Path            string
		CertificatePem  *string
		TrustAnchorsPem string
		Sealed          *string
		SealedFor       *string
	}
}

type wantedTmpfs struct {
	Path   string
	SizeMb int
}

type wantedDirectory struct {
	Source, Path                     string
	ReadOnly, Create, Managed, Cache bool
}

type orphan struct {
	Kind, ID, Name, State string
	Node                  struct{ ID, Target string }
	Consumer              *string
	SizeBytes             *int64
	Since                 time.Time
	DeleteAt              *time.Time
}

// machine is one with Docker: the n-th target, whose agent signs as name.
type machine struct {
	*testkit.Env
	n           int
	name        string
	public      *[32]byte
	private     *[32]byte
	revision    int64
	containers  []any
	volumes     []any
	docker      any
	swarm       *member  // nil for an agent from before nodes-14
	old         bool     // its agent is from before directories
	abilities   []string // none for an agent from before nodes-70
	subnets     any      // nil for an agent from before nodes-12
	cleanup     any      // nil for an agent from before nodes-16
	mirror      any      // nil for an agent from before nodes-18
	memory      any      // nil for an agent from before nodes-64
	managed     any      // nil for an agent from before nodes-20, or one that has not looked yet
	backupStore any      // nil when not reporting backup store state
}

// withDocker joins the n-th target and has both processes of its agent report. free is its free memory in MiB.
func withDocker(t *testing.T, e *testkit.Env, n int, name string, free int) *machine {
	t.Helper()
	e.Join(t, name, name)
	public, private, err := box.GenerateKey(strings.NewReader(strings.Repeat(name, 32)))
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{Env: e, n: n, name: name, public: public, private: private, containers: []any{}, volumes: []any{},
		docker: map[string]any{"version": "29.1", "swarm": "none", "kvm": false, "architecture": "amd64"}}
	m.free(t, free)
	m.report(t)
	return m
}

func (m *machine) headers(t *testing.T, more ...string) []string {
	return m.Agent(t, testkit.ID(m.n), m.name, more...)
}

func (m *machine) free(t *testing.T, mb int) {
	t.Helper()
	m.measures(t, mb, 0)
}

// measures has it report a memory of which containers may use mb without a setting, and how much of all is in use.
func (m *machine) measures(t *testing.T, mb, used int) {
	t.Helper()
	body := resources("/")
	total := int64(mb+2048) * mebi
	body["memory"] = map[string]any{"totalBytes": total, "availableBytes": total - int64(used)*mebi, "usedBytes": int64(used) * mebi}
	putResources(t, m.Env, m.n, m.name, body)
}

func (m *machine) key() string { return base64.StdEncoding.EncodeToString(m.public[:]) }

func (m *machine) body() map[string]any {
	out := map[string]any{"agentVersion": testkit.AgentVersion, "sealingKey": m.key(), "revision": m.revision, "docker": m.docker,
		"containers": m.containers, "volumes": m.volumes}
	if !m.old {
		out["directories"] = true
	}
	if m.abilities != nil {
		out["abilities"] = m.abilities
	}
	if m.swarm != nil {
		m.swarm.add(out, m.revision)
	}
	if m.subnets != nil {
		out["subnets"] = m.subnets
	}
	if m.cleanup != nil {
		out["cleanup"] = m.cleanup
	}
	if m.mirror != nil {
		out["mirror"] = m.mirror
	}
	if m.memory != nil {
		out["memory"] = m.memory
	}
	if m.managed != nil {
		out["managed"] = m.managed
	}
	if m.backupStore != nil {
		out["backupStore"] = m.backupStore
	}
	return out
}

// report sends the report, and is what the service asks the inspect documents of.
func (m *machine) report(t *testing.T) []string {
	t.Helper()
	var out struct{ Inspect, InspectServices []string }
	m.Must(t, "", "PUT", wantedPath, m.body(), &out, m.headers(t)...)
	if out.Inspect == nil || out.InspectServices == nil {
		t.Error("inspect or inspectServices is null")
	}
	if m.swarm != nil {
		m.swarm.asked = out.InspectServices
	}
	return out.Inspect
}

// take reads the wanted list, and the next report has carried it out.
func (m *machine) take(t *testing.T) (out wanted) {
	t.Helper()
	m.Must(t, "", "GET", wantedPath, nil, &out, m.headers(t)...)
	m.revision = out.Revision
	return out
}

// reported is one container of a report.
func reported(id string, generation int64, state string, more map[string]any) map[string]any {
	out := map[string]any{"id": id, "generation": generation, "consumer": "tests", "state": state, "health": "none", "startedAt": nil, "finishedAt": nil,
		"exitCode": nil, "outOfMemory": false, "image": "alpine", "imageDigest": nil, "memoryUsedBytes": nil, "problem": nil, "pull": nil, "inspectHash": nil}
	maps.Copy(out, more)
	return out
}

func reportedVolume(id, dockerName string) map[string]any {
	return map[string]any{"id": id, "name": "work", "dockerName": dockerName, "consumer": "tests", "shared": false, "sizeBytes": 4096}
}

func request(memoryMb int, more map[string]any) map[string]any {
	out := map[string]any{"consumer": "tests", "image": "alpine:3", "memoryMb": memoryMb}
	maps.Copy(out, more)
	return out
}

func put(t *testing.T, e *testkit.Env, id string, body map[string]any) (out container) {
	t.Helper()
	e.Must(t, testkit.Admin, "PUT", containersPath+"/"+id, body, &out)
	return out
}

// via is a call to another task of the service.
func via(t *testing.T, e *testkit.Env, url, caller, method, path string, body any) (int, []byte) {
	t.Helper()
	other := &testkit.Env{URL: url, Idp: e.Idp}
	status, _, raw := other.Call(t, caller, method, path, body)
	return status, raw
}

func view(t *testing.T, e *testkit.Env, id string) (out container) {
	t.Helper()
	e.Must(t, "qits:agent", "GET", containersPath+"/"+id, nil, &out)
	return out
}

func orphansOf(t *testing.T, e *testkit.Env) (out []orphan) {
	t.Helper()
	e.Must(t, "qits:agent", "GET", "/nodes/api/orphans", nil, &out)
	return out
}

func count(t *testing.T, e *testkit.Env, table string) (n int) {
	t.Helper()
	if err := e.Pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func refusedContainer(t *testing.T, e *testkit.Env, code, id string, body map[string]any) string {
	t.Helper()
	e.Refused(t, 409, code, testkit.Admin, "PUT", containersPath+"/"+id, body)
	_, _, raw := e.Call(t, testkit.Admin, "PUT", containersPath+"/"+id, body)
	var p struct{ Message string }
	_ = json.Unmarshal(raw, &p)
	return p.Message
}

func TestAContainerGoesWhereMostMemoryIsFree(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta", "gamma")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	withDocker(t, e, 2, "beta", 6000)

	if c := put(t, e, cid(1), request(3000, nil)); c.Node.Target != "beta" || c.State != "waiting" || c.Wanted != "running" || c.Generation != 1 || c.MemoryMb != 3000 {
		t.Fatalf("the first: %+v", c)
	}
	// Its memory is taken from the answer on, before the node has heard of it: beta has 3000 left.
	if c := put(t, e, cid(2), request(1000, nil)); c.Node.Target != "alpha" {
		t.Fatalf("the second is on %s", c.Node.Target)
	}
	// 3000 each now: the lowest id. What alpha's container uses is not counted beside its limit.
	alpha.take(t)
	alpha.containers = []any{reported(cid(2), 1, "running", map[string]any{"memoryUsedBytes": 600 * mebi})}
	alpha.measures(t, 4000, 600)
	alpha.report(t)
	if c := put(t, e, cid(3), request(3000, nil)); c.Node.Target != "alpha" {
		t.Fatalf("the third is on %s", c.Node.Target)
	}
	message := refusedContainer(t, e, "no-space", cid(4), request(3001, nil))
	if !strings.HasPrefix(message, "no space available: ") || !strings.Contains(message, "3001 MiB") || !strings.Contains(message, "3000 MiB") {
		t.Errorf("message %q", message)
	}
	if n := count(t, e, "container"); n != 3 {
		t.Errorf("%d containers are kept", n)
	}
	e.Refused(t, 404, "unknown-container", testkit.Admin, "GET", containersPath+"/"+cid(4), nil)

	// One that has ended takes nothing any more.
	alpha.containers = []any{reported(cid(2), 1, "exited", nil), reported(cid(3), 1, "running", map[string]any{"memoryUsedBytes": 3000 * mebi})}
	alpha.measures(t, 4000, 3000)
	alpha.report(t)
	put(t, e, cid(5), request(1000, map[string]any{"node": "alpha"}))
}

func TestWhichNodesFit(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta", "gamma", "delta")
	refusedContainer(t, e, "no-space", cid(1), request(100, nil))
	alpha := withDocker(t, e, 1, "alpha", 2000)
	beta := withDocker(t, e, 2, "beta", 1000)
	gamma := withDocker(t, e, 3, "gamma", 9000)
	gamma.docker = nil
	gamma.report(t)

	if c := put(t, e, cid(1), request(100, nil)); c.Node.Target != "alpha" {
		t.Errorf("without Docker on gamma: %s", c.Node.Target)
	}
	if c := put(t, e, cid(2), request(100, map[string]any{"node": "beta"})); c.Node.ID != testkit.ID(2) {
		t.Errorf("named: %s", c.Node.Target)
	}
	if c := put(t, e, cid(3), request(100, map[string]any{"node": testkit.ID(2)})); c.Node.ID != testkit.ID(2) {
		t.Errorf("named by id: %s", c.Node.Target)
	}
	refusedContainer(t, e, "no-space", cid(4), request(1500, map[string]any{"node": "beta"}))
	refusedContainer(t, e, "node-unfit", cid(4), request(100, map[string]any{"node": "gamma"}))
	refusedContainer(t, e, "node-unfit", cid(4), request(100, map[string]any{"node": "delta"}))
	e.Refused(t, 404, "unknown-node", testkit.Admin, "PUT", containersPath+"/"+cid(4), request(100, map[string]any{"node": "omega"}))
	refusedContainer(t, e, "node-unfit", cid(2), request(100, map[string]any{"node": "alpha", "image": "other"})) // it never moves

	kvm := map[string]any{"devices": []string{"/dev/kvm"}}
	refusedContainer(t, e, "no-space", cid(4), request(100, kvm)) // gamma may have it: its Docker does not answer
	refusedContainer(t, e, "node-unfit", cid(4), request(100, map[string]any{"devices": []string{"/dev/kvm"}, "node": "alpha"}))
	beta.docker = map[string]any{"version": "29.1", "swarm": "worker", "kvm": true, "architecture": "amd64"}
	beta.report(t)
	if c := put(t, e, cid(4), request(100, kvm)); c.Node.Target != "beta" {
		t.Errorf("with /dev/kvm: %s", c.Node.Target)
	}

	// Away: alpha's second process does not call, and then neither are its resources current.
	e.Clock.Add(40 * time.Second)
	alpha.free(t, 2000)
	beta.free(t, 1000)
	beta.report(t)
	e.Clock.Add(21 * time.Second)
	if c := put(t, e, cid(5), request(100, nil)); c.Node.Target != "beta" {
		t.Errorf("alpha is away: %s", c.Node.Target)
	}
	refusedContainer(t, e, "node-unfit", cid(6), request(100, map[string]any{"node": "alpha"}))
	e.Clock.Add(40 * time.Second)
	alpha.report(t)
	beta.report(t)
	refusedContainer(t, e, "no-space", cid(6), request(100, nil))
}

// seedLegacyContainerVolume attaches a pre-existing legacy Docker volume directly in the database so tests can cover
// inspection, orphan lifecycle, and removal of volumes that predate the qits-5999 refusal of new Docker volumes.
func seedLegacyContainerVolume(t *testing.T, e *testkit.Env, nodeID, containerID, volumeID, name, path, consumer string) {
	t.Helper()
	dockerName := "nodes-" + containerID + "-" + name
	e.Exec(t, `INSERT INTO container_volume (id, node_id, container_id, name, docker_name, consumer, changed_revision)
		VALUES ($1, $2, $3, $4, $5, $6, (SELECT revision FROM workload))`,
		volumeID, nodeID, containerID, name, dockerName, consumer)
	e.Exec(t, `UPDATE container SET spec = jsonb_set(spec, '{volumes}',
		COALESCE(spec->'volumes', '[]'::jsonb) || jsonb_build_array(jsonb_build_object('name', $2::text, 'path', $3::text)))
		WHERE id = $1`, containerID, name, path)
}

// The same request changes nothing, also when both come at once; another one is a new generation in the same place.
func TestARequestIsRepeated(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	body := request(1000, map[string]any{"environment": map[string]string{"B": "2", "A": "1"}, "secrets": map[string]string{"TOKEN": "a-secret-value"}})

	var statuses sync.Map
	var all sync.WaitGroup
	for i := range 8 {
		all.Go(func() {
			status, _, _ := e.Call(t, testkit.Admin, "PUT", containersPath+"/"+cid(1), body)
			statuses.Store(i, status)
		})
	}
	all.Wait()
	got := map[int]int{}
	statuses.Range(func(_, status any) bool { got[status.(int)]++; return true })
	if got[201] != 1 || got[200] != 7 {
		t.Fatalf("answers %v", got)
	}
	first := view(t, e, cid(1))
	list := alpha.take(t)
	if len(list.Containers) != 1 || first.Generation != 1 {
		t.Fatalf("%+v %+v", first, list)
	}
	withDocker(t, e, 2, "beta", 20000)
	if status, _, _ := e.Call(t, testkit.Admin, "PUT", containersPath+"/"+strings.ToUpper(cid(1)), body); status != 200 {
		t.Errorf("in capitals: %d", status)
	}
	if again := alpha.take(t); again.Revision != list.Revision {
		t.Errorf("a repeated request raised the revision")
	}

	alpha.containers = []any{reported(cid(1), 1, "running", nil)}
	alpha.report(t)
	if c := view(t, e, cid(1)); c.State != "running" {
		t.Fatalf("%+v", c)
	}
	body["registryLogin"] = map[string]string{"username": "somebody", "password": "a-new-token"}
	if c := put(t, e, cid(1), body); c.Generation != 1 || c.State != "running" {
		t.Errorf("another login made another container: %+v", c)
	}
	body["secrets"] = map[string]string{"TOKEN": "another-value"}
	c := put(t, e, cid(1), body)
	if c.Generation != 2 || c.Node.Target != "alpha" || c.State != "waiting" || c.StartedAt != nil {
		t.Errorf("the new generation: %+v", c)
	}
	// What the node says of the older one says nothing of this.
	alpha.containers = []any{reported(cid(1), 1, "exited", map[string]any{"exitCode": 1})}
	alpha.report(t)
	if c := view(t, e, cid(1)); c.State != "waiting" || c.ExitCode != nil {
		t.Errorf("an old report: %+v", c)
	}
	alpha.containers = []any{reported(cid(1), 2, "exited", map[string]any{"exitCode": 1})}
	alpha.report(t)
	if c := view(t, e, cid(1)); c.State != "exited" || *c.ExitCode != 1 {
		t.Errorf("%+v", c)
	}
	if c := put(t, e, cid(1), body); c.Generation != 3 || c.State != "waiting" { // the same one, which has ended, starts
		t.Errorf("after its end: %+v", c)
	}
}

func TestStartStopMemoryAndTheEnd(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	at := func(action string) string { return containersPath + "/" + cid(1) + action }
	put(t, e, cid(1), request(3000, nil))
	seedLegacyContainerVolume(t, e, testkit.ID(1), cid(1), cid(99), "work", "/work", "tests")
	volume := view(t, e, cid(1)).Volumes[0]
	alpha.take(t)
	alpha.volumes = []any{reportedVolume(volume.ID, volume.DockerName)}
	alpha.containers = []any{reported(cid(1), 1, "running", map[string]any{"memoryUsedBytes": 1000 * mebi})}
	alpha.measures(t, 4000, 1000)
	alpha.report(t)

	var c container
	e.Must(t, testkit.Admin, "POST", at("/start"), nil, &c)
	if c.Generation != 1 || c.State != "running" {
		t.Errorf("start of a running one: %+v", c)
	}
	// 4000 is all there is, whatever it uses of that.
	e.Refused(t, 409, "no-space", testkit.Admin, "PUT", at("/memory"), map[string]any{"memoryMb": 4001})
	e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", at("/memory"), map[string]any{"memoryMb": 15})
	e.Must(t, testkit.Admin, "PUT", at("/memory"), map[string]any{"memoryMb": 4000}, &c)
	if c.MemoryMb != 4000 || c.Generation != 1 || c.State != "running" {
		t.Errorf("memory: %+v", c)
	}
	if list := alpha.take(t); list.Containers[0].MemoryMb != 4000 || list.Containers[0].Generation != 1 {
		t.Errorf("%+v", list)
	}

	e.Refused(t, 409, "volume-in-use", testkit.Admin, "DELETE", at("/volumes/work"), nil)
	e.Must(t, testkit.Admin, "POST", at("/stop"), nil, &c)
	if c.Wanted != "stopped" || c.State != "stopping" || c.Generation != 1 {
		t.Errorf("stop: %+v", c)
	}
	refusedContainer(t, e, "no-space", cid(2), request(1000, nil)) // until it has ended
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "stopped", nil)}
	alpha.free(t, 4000)
	alpha.report(t)
	if c := view(t, e, cid(1)); c.State != "stopped" {
		t.Errorf("stopped: %+v", c)
	}
	put(t, e, cid(2), request(1000, nil))
	e.Refused(t, 409, "no-space", testkit.Admin, "POST", at("/start"), nil)
	e.Must(t, testkit.Admin, "PUT", at("/memory"), map[string]any{"memoryMb": 2000}, nil)
	e.Must(t, testkit.Admin, "POST", at("/start"), nil, &c)
	if c.Generation != 2 || c.State != "waiting" || c.Wanted != "running" || c.Volumes[0].ID != volume.ID || c.MemoryMb != 2000 {
		t.Errorf("start: %+v", c)
	}

	e.Refused(t, 404, "unknown-volume", testkit.Admin, "DELETE", at("/volumes/other"), nil)
	e.Must(t, testkit.Admin, "POST", at("/stop"), nil, nil)
	e.Must(t, testkit.Admin, "DELETE", at("/volumes/work"), nil, &c)
	if len(c.Volumes) != 0 {
		t.Errorf("%+v", c.Volumes)
	}
	if list := alpha.take(t); len(list.Removals) != 1 || list.Removals[0].Kind != "volume" || list.Removals[0].ID != volume.ID {
		t.Errorf("removals %+v", list.Removals)
	}
	e.Must(t, testkit.Admin, "POST", at("/start"), nil, &c)
	if len(c.Volumes) != 1 || c.Volumes[0].ID == volume.ID {
		t.Errorf("the volume of the next start: %+v", c.Volumes)
	}

	if status, _, _ := e.Call(t, testkit.Admin, "DELETE", at(""), nil); status != 202 {
		t.Errorf("give up: %d", status)
	}
	if c := view(t, e, cid(1)); c.Wanted != "ended" || c.State != "ending" {
		t.Errorf("given up: %+v", c)
	}
	if status, _, _ := e.Call(t, testkit.Admin, "DELETE", at(""), nil); status != 202 {
		t.Errorf("again: %d", status)
	}
	for _, call := range [][2]string{{"POST", "/start"}, {"POST", "/stop"}, {"DELETE", "/volumes/work"}, {"GET", "/logs"}} {
		e.Refused(t, 409, "ended", testkit.Admin, call[0], at(call[1]), nil)
	}
	e.Refused(t, 409, "ended", testkit.Admin, "PUT", at("/memory"), map[string]any{"memoryMb": 100})
	refusedContainer(t, e, "ended", cid(1), request(100, nil))
	alpha.containers, alpha.volumes = []any{}, []any{}
	alpha.take(t)
	alpha.report(t)
	e.Refused(t, 404, "unknown-container", testkit.Admin, "GET", at(""), nil)

	// Nobody ever heard of this one.
	put(t, e, cid(3), request(100, nil))
	if status, _, _ := e.Call(t, testkit.Admin, "DELETE", containersPath+"/"+cid(3), nil); status != 204 {
		t.Errorf("give up what was never on a node: %d", status)
	}
	if list := alpha.take(t); len(list.Containers) != 1 || len(orphansOf(t, e)) != 0 {
		t.Errorf("%+v %+v", list.Containers, orphansOf(t, e))
	}
}

func TestANodeIsAway(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	put(t, e, cid(1), request(1000, nil))
	put(t, e, cid(2), request(1000, nil))
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", nil)}
	alpha.report(t)
	last := e.Clock.Now()
	e.Clock.Add(61 * time.Second)
	alpha.free(t, 4000) // the VPN's process is there, that of Docker is not
	if c := view(t, e, cid(1)); c.State != "node-away" || str(c.LastState) != "running" || !c.StateSince.Equal(last) {
		t.Errorf("%+v", c)
	}
	if c := view(t, e, cid(2)); c.State != "node-away" || str(c.LastState) != "waiting" {
		t.Errorf("%+v", c)
	}
	e.Refused(t, 503, "node-away", testkit.Admin, "GET", containersPath+"/"+cid(1)+"/logs", nil)
	var c container
	e.Must(t, testkit.Admin, "POST", containersPath+"/"+cid(1)+"/stop", nil, &c)
	if c.State != "node-away" || str(c.LastState) != "stopping" || c.Wanted != "stopped" {
		t.Errorf("stopped while away: %+v", c)
	}
	if status, _, _ := e.Call(t, testkit.Admin, "DELETE", containersPath+"/"+cid(1), nil); status != 202 {
		t.Errorf("give up while away: %d", status)
	}
	if c := view(t, e, cid(1)); c.State != "ending" || c.LastState != nil {
		t.Errorf("%+v", c)
	}
	alpha.report(t)
	if c := view(t, e, cid(2)); c.State != "waiting" || c.LastState != nil {
		t.Errorf("back: %+v", c)
	}
	e.Clock.Add(59 * time.Second)
	alpha.report(t)
	e.Clock.Add(2 * time.Second)
	if c := view(t, e, cid(2)); c.State != "node-away" { // its resources are too old
		t.Errorf("without resources: %+v", c)
	}

	// Removed and joined again: the entries stay, and the node is away until its second process calls with the new key.
	alpha.free(t, 4000)
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha", nil, nil)
	e.Refused(t, 401, "agent-refused", "", "GET", wantedPath, nil, alpha.headers(t)...)
	e.Refused(t, 401, "agent-refused", "", "PUT", wantedPath, alpha.body(), alpha.headers(t)...)
	if c := view(t, e, cid(2)); c.State != "node-away" {
		t.Errorf("removed: %+v", c)
	}
	e.Join(t, "alpha", "alpha")
	alpha.free(t, 4000)
	if c := view(t, e, cid(2)); c.State != "node-away" {
		t.Errorf("joined again: %+v", c)
	}
	alpha.report(t)
	if c := view(t, e, cid(2)); c.State != "waiting" {
		t.Errorf("reported again: %+v", c)
	}
	for _, id := range []string{cid(1), cid(2)} {
		e.Call(t, testkit.Admin, "DELETE", containersPath+"/"+id, nil)
	}
	e.Delete(t, "alpha")
	for _, table := range []string{"container", "docker_agent", "reported_container", "container_volume"} {
		if n := count(t, e, table); n != 0 {
			t.Errorf("%s has %d rows", table, n)
		}
	}
}

// dump is every row of every table as text, with binary columns also as they are read.
func dump(t *testing.T, e *testkit.Env) string {
	t.Helper()
	ctx := context.Background()
	rows, err := e.Pool.Query(ctx, "SELECT table_name, column_name, data_type FROM information_schema.columns WHERE table_schema = 'public'")
	if err != nil {
		t.Fatal(err)
	}
	var selects []string
	for rows.Next() {
		var table, column, kind string
		if err := rows.Scan(&table, &column, &kind); err != nil {
			t.Fatal(err)
		}
		as := fmt.Sprintf("%q::text", column)
		if kind == "bytea" {
			as = fmt.Sprintf("encode(%q, 'escape')", column)
		}
		selects = append(selects, fmt.Sprintf("SELECT coalesce(string_agg(%s, E'\\n'), '') FROM %q", as, table))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	for _, s := range selects {
		var text string
		if err := e.Pool.QueryRow(ctx, s).Scan(&text); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		out.WriteString(text + "\n")
	}
	return out.String()
}

func TestSecretsAreNowhere(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	const token, password = "s3cr3t-of-the-variable", "p4ssw0rd-of-the-registry"
	body := request(1000, map[string]any{"environment": map[string]string{"OPEN": "readable-value"}, "secrets": map[string]string{"TOKEN": token},
		"registryLogin": map[string]string{"username": "somebody", "password": password}})
	var said bytes.Buffer
	call := func(method, path string, body any) {
		t.Helper()
		_, header, raw := e.Call(t, testkit.Admin, method, path, body)
		fmt.Fprintln(&said, header, string(raw))
	}
	at := containersPath + "/" + cid(1)
	call("PUT", at, body)
	call("PUT", at, body)
	call("GET", at, nil)
	call("GET", containersPath, nil)
	raw, _ := json.Marshal(body)
	call("PUT", at, strings.Replace(string(raw), `"memoryMb":1000`, `"memoryMb":"`+token+`"`, 1))
	call("PUT", at, strings.TrimSuffix(string(raw), "}"))
	wrong := func(change map[string]any) { call("PUT", at, request(1000, change)) }
	wrong(map[string]any{"devices": []string{token}})
	wrong(map[string]any{"restart": map[string]any{"policy": password}})
	wrong(map[string]any{"secrets": map[string]string{"A=" + token: password}})
	wrong(map[string]any{"secrets": map[string]string{"A": token + "\x00"}})
	wrong(map[string]any{"secrets": map[string]string{"A": token}, "environment": map[string]string{"A": password}})
	wrong(map[string]any{"registryLogin": map[string]string{"username": "", "password": password}})
	wrong(map[string]any{token: password, "image": ""})
	list := alpha.take(t)
	open, _ := json.Marshal(list)
	said.Write(open)

	for where, text := range map[string]string{"an answer": said.String(), "the log": e.Log.String(), "the database": dump(t, e)} {
		for _, secret := range []string{token, password, base64.StdEncoding.EncodeToString([]byte(token))} {
			if strings.Contains(text, secret) {
				t.Errorf("%s is in %s", secret, where)
			}
		}
	}
	if db := dump(t, e); !strings.Contains(db, "readable-value") || !strings.Contains(db, "TOKEN") {
		t.Error("the dump has not even what is no secret")
	}

	// Only the agent can open them.
	c := list.Containers[0]
	sealed, err := base64.StdEncoding.DecodeString(*c.Sealed)
	if err != nil || *c.SealedFor != alpha.key() || strings.Join(c.SecretNames, " ") != "TOKEN" {
		t.Fatalf("%v %+v", err, c)
	}
	clear, ok := box.OpenAnonymous(nil, sealed, alpha.public, alpha.private)
	if want := `{"secrets":{"TOKEN":"` + token + `"},"registryLogin":{"username":"somebody","password":"` + password + `"}}`; !ok || string(clear) != want {
		t.Errorf("%v %s", ok, clear)
	}
}

func TestSecretsAreLost(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	body := request(100, map[string]any{"secrets": map[string]string{"TOKEN": "value"}})
	put(t, e, cid(1), body)
	put(t, e, cid(2), request(100, nil))
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "exited", nil), reported(cid(2), 1, "exited", nil)}
	alpha.report(t)
	e.Must(t, testkit.Admin, "POST", containersPath+"/"+cid(1)+"/start", nil, nil) // the same key
	alpha.containers = []any{reported(cid(1), 2, "failed", nil), reported(cid(2), 1, "exited", nil)}
	alpha.public, alpha.private, _ = box.GenerateKey(strings.NewReader(strings.Repeat("new", 32)))
	alpha.report(t)
	e.Refused(t, 409, "secrets-lost", testkit.Admin, "POST", containersPath+"/"+cid(1)+"/start", nil)
	e.Must(t, testkit.Admin, "POST", containersPath+"/"+cid(2)+"/start", nil, nil) // has none
	put(t, e, cid(1), body)
	if c := alpha.take(t).Containers[0]; c.Generation != 3 || *c.SealedFor != alpha.key() {
		t.Errorf("%+v", c)
	}
}

func TestRequestsThatAreWrong(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	withDocker(t, e, 1, "alpha", 4000)
	mount := func(name, path, sub string) []any {
		return []any{map[string]any{"name": name, "path": path, "subpath": sub}}
	}
	directory := func(source, path string) []any {
		return []any{map[string]any{"source": source, "path": path}}
	}
	var many []any
	for i := range 65 {
		many = append(many, directory("/srv/qits", fmt.Sprintf("/d%d", i))...)
	}
	for name, change := range map[string]map[string]any{
		"no source":              {"directories": directory("", "/work")},
		"source is relative":     {"directories": directory("srv/qits", "/work")},
		"source is not shortest": {"directories": directory("/srv/qits/../other", "/work")},
		"source ends with /":     {"directories": directory("/srv/qits/", "/work")},
		"source is the root":     {"directories": directory("/", "/work")},
		"source with NUL":        {"directories": directory("/srv/qits/\x00", "/work")},
		"source is long":         {"directories": directory("/srv/qits/"+strings.Repeat("x", 4096), "/work")},
		"directory without path": {"directories": directory("/srv/qits", "")},
		"directory at the root":  {"directories": directory("/srv/qits", "/")},
		"directory's path":       {"directories": directory("/srv/qits", "/work/")},
		"directories at a path":  {"directories": append(directory("/srv/qits/a", "/work"), directory("/srv/qits/b", "/work")...)},
		"directory at a volume":  {"directories": directory("/srv/qits", "/work"), "volumes": mount("work", "/work", "")},
		"directory at a shared":  {"directories": directory("/srv/qits", "/work"), "sharedVolumes": mount("m2", "/work", "")},
		"many directories":       {"directories": many},
		"no consumer":            {"consumer": ""},
		"image":                  {"image": "a b"},
		"little memory":          {"memoryMb": 15},
		"much memory":            {"memoryMb": 1048577},
		"device":                 {"devices": []string{"/dev/sda"}},
		"network host":           {"network": "host"},
		"network of a container": {"network": "container:x"},
		"volumes refused":        {"volumes": mount("work", "/work", "")},
		"sharedVolumes refused":  {"sharedVolumes": mount("qits_m2", "/m2", "")},
		"volume name":            {"volumes": mount("Work", "/work", "")},
		"volume path":            {"volumes": mount("work", "work", "")},
		"volume at the root":     {"volumes": mount("work", "/", "")},
		"subpath out":            {"volumes": mount("work", "/work", "../x")},
		"two at one path":        {"volumes": mount("work", "/work", ""), "sharedVolumes": mount("m2", "/work", "")},
		"another's volume":       {"sharedVolumes": mount("nodes-x-work", "/work", "")},
		"restart":                {"restart": map[string]any{"policy": "often"}},
		"retries":                {"restart": map[string]any{"policy": "always", "maximumRetries": 3}},
		"stop timeout":           {"stopTimeoutSeconds": 301},
		"builds as root":         {"imageBuilds": true, "dropCapabilities": true, "user": "0"},
		"builds by name":         {"imageBuilds": true, "dropCapabilities": true, "user": "me"},
		"builds with all":        {"imageBuilds": true, "user": "1000"},
		"builds without more":    {"imageBuilds": true, "dropCapabilities": true, "noNewPrivileges": true, "user": "1000"},
		"a variable's name":      {"environment": map[string]string{"A B": "x"}},
		"a variable twice":       {"environment": map[string]string{"A": "x"}, "secrets": map[string]string{"A": "y"}},
		"too large":              {"command": []string{strings.Repeat("x", 128<<10)}},
	} {
		t.Run(name, func(t *testing.T) {
			e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", containersPath+"/"+cid(1), request(100, change))
		})
	}
	e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", containersPath+"/mine", request(100, nil))
	if n := count(t, e, "container"); n != 0 {
		t.Errorf("%d are kept", n)
	}
	put(t, e, cid(1), request(100, map[string]any{"imageBuilds": true, "dropCapabilities": true, "user": "1000", "devices": []string{"/dev/fuse", "/dev/net/tun"}}))
	var list wanted
	e.Must(t, "", "GET", wantedPath, nil, &list, e.Agent(t, testkit.ID(1), "alpha")...)
	spec := list.Containers[0].Spec
	if len(spec.Volumes) != 0 || len(spec.SharedVolumes) != 0 || spec.StopTimeoutSeconds != 10 || spec.Restart.Policy != "no" ||
		list.Network.ID != testkit.ID(1) || list.Network.Name != "nodes-containers" || list.Version != 1 {
		t.Errorf("%+v", list)
	}
}

func TestWhoMayDoWhatWithContainers(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	put(t, e, cid(1), request(100, nil))
	alpha.take(t)
	one := containersPath + "/" + cid(1)
	for _, call := range []struct {
		method, path string
		writes       bool
	}{
		{"GET", containersPath, false}, {"GET", one, false}, {"GET", "/nodes/api/orphans", false}, {"GET", one + "/logs?limit=0", false},
		{"PUT", one, true}, {"DELETE", one, true}, {"POST", one + "/start", true}, {"POST", one + "/stop", true}, {"PUT", one + "/memory", true},
		{"DELETE", one + "/volumes/work", true}, {"DELETE", "/nodes/api/orphans/alpha/volume/" + cid(9), true},
	} {
		for caller, may := range map[string]bool{"": false, "qits:desk": !call.writes, "qits:agent": !call.writes, "qits:other": false} {
			status, _, raw := e.Call(t, caller, call.method, call.path, nil)
			if got := status != 401 && status != 403; got != may {
				t.Errorf("%s %s as %q: %d %s", call.method, call.path, caller, status, raw)
			}
		}
	}
	for _, caller := range []string{testkit.Admin, "qits:desk-admin", "qits:admin-agent", "qits-workspaces"} { // the last is a service
		e.Must(t, caller, "PUT", one+"/memory", map[string]any{"memoryMb": 100}, nil)
	}
	if c := view(t, e, cid(1)); c.State != "waiting" || c.Generation != 1 {
		t.Errorf("somebody changed it: %+v", c)
	}
	e.Refused(t, 401, "agent-refused", testkit.Admin, "GET", wantedPath, nil)
}

func TestTheContainersOfANodeAndAConsumer(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	withDocker(t, e, 2, "beta", 3000)
	put(t, e, cid(1), request(100, map[string]any{"node": "alpha", "reference": "one"}))
	put(t, e, cid(2), request(100, map[string]any{"node": "beta"}))
	put(t, e, cid(3), request(100, map[string]any{"node": "beta", "consumer": "others"}))
	for query, want := range map[string]string{"": "1 2 3", "?node=beta": "2 3", "?consumer=tests": "1 2", "?node=" + testkit.ID(2) + "&consumer=others": "3", "?consumer=none": ""} {
		var list []container
		e.Must(t, "qits:agent", "GET", containersPath+query, nil, &list)
		var got []string
		for _, c := range list {
			got = append(got, strings.TrimLeft(c.ID[len(c.ID)-12:], "0"))
			if c.Inspect != nil {
				t.Error("a list has an inspect document")
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%q: %q, want %q", query, got, want)
		}
	}
	e.Refused(t, 404, "unknown-node", "qits:agent", "GET", containersPath+"?node=gamma", nil)
	// Only the nodes with a change read again, and the peer lists never.
	before := peers(t, e, 1, "alpha").Revision
	was := alpha.take(t).Revision
	put(t, e, cid(4), request(100, map[string]any{"node": "beta"}))
	if now := alpha.take(t).Revision; now != was {
		t.Errorf("alpha's list went from %d to %d", was, now)
	}
	if now := peers(t, e, 1, "alpha").Revision; now != before {
		t.Errorf("the peer list went from %d to %d", before, now)
	}
}
