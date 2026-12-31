package server_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/nacl/box"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const mirrorImage = "registry.qits.example.org/qits/qits-mirror-node-go:"

type nodeMirror struct {
	Node       struct{ ID, Target string }
	Manager    string
	Image      string
	Version    *string
	SwitchedAt *time.Time
	Resets     struct{ Git, Packages, Images int }
	Serves     bool
	LastCallAt *time.Time
	Reported   *struct {
		Manager, State, StatusVolume string
		Addresses                    *struct{ Packages, Images string }
		Client                       *string
	}
}

func mirrorPath(target string) string { return "/nodes/api/nodes/" + target + "/mirror" }

// mirrorOf reads both calls, which have to say the same.
func mirrorOf(t *testing.T, e *testkit.Env, target string) (out nodeMirror) {
	t.Helper()
	e.Must(t, "qits:agent", "GET", mirrorPath(target), nil, &out)
	var all []nodeMirror
	e.Must(t, "qits:agent", "GET", "/nodes/api/mirrors", nil, &all)
	i := slices.IndexFunc(all, func(m nodeMirror) bool { return m.Node.Target == target })
	a, _ := json.Marshal(out)
	if i < 0 {
		t.Fatalf("%s is not in the list", target)
	}
	if b, _ := json.Marshal(all[i]); string(a) != string(b) {
		t.Errorf("the list has %s, and the node is %s", b, a)
	}
	return out
}

// mirrors has the machine say how its mirror does.
func (m *machine) mirrors(t *testing.T, manager, state string, more map[string]any) {
	t.Helper()
	serves := state == "serves"
	out := map[string]any{"manager": manager, "state": state, "container": "mirror", "image": mirrorImage + "1", "startedAt": m.Clock.Now(), "client": nil,
		"addresses": map[string]any{"packages": "http://172.20.0.1:47380/artifacts/registry/", "images": "http://172.21.0.1:47381"},
		"serves":    map[string]any{"git": serves, "packages": serves, "images": serves}, "statusVolume": "told", "directory": "/srv/qits/mirror/githost",
		"replacement": nil, "failed": nil, "resets": map[string]any{"git": 0, "packages": 0, "images": 0}, "resetWaits": nil, "problem": nil}
	maps.Copy(out, more)
	m.mirror = out
	m.report(t)
}

func tend(t *testing.T, e *testkit.Env, want ...string) {
	t.Helper()
	if err := e.Nodes.TendMirrorClients(t.Context()); err != nil {
		t.Fatal(err)
	}
	if live := e.MirrorClients.Live(); !slices.Equal(live, want) {
		t.Errorf("the clients are %q, want %q", live, want)
	}
}

func TestEveryNodeStartsWithTheMirrorOfTheRunner(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	for _, target := range []string{"alpha", "beta"} { // from an agent of before, and of none
		if m := mirrorOf(t, e, target); m.Manager != "runner" || m.SwitchedAt != nil || m.Reported != nil || m.Serves {
			t.Errorf("%+v", m)
		}
		e.Refused(t, 409, "no-mirror", testkit.Admin, "PUT", mirrorPath(target), map[string]any{"manager": "agent"})
	}
	alpha.mirrors(t, "runner", "serves", nil)
	if m := mirrorOf(t, e, "alpha"); !m.Serves || m.Reported.Addresses.Packages != "http://172.20.0.1:47380/artifacts/registry/" || m.Reported.Addresses.Images != "http://172.21.0.1:47381" || m.Manager != "runner" {
		t.Errorf("%+v", m)
	}
	// Wire compatibility: an older agent that still sends addresses.git is accepted and the response omits git.
	alpha.mirrors(t, "runner", "serves", map[string]any{
		"addresses": map[string]any{"git": "http://172.20.0.1:47380/git/", "packages": "http://172.20.0.1:47380/artifacts/registry/", "images": "http://172.21.0.1:47381"},
	})
	var raw map[string]any
	e.Must(t, "qits:agent", "GET", mirrorPath("alpha"), nil, &raw)
	addrs := raw["reported"].(map[string]any)["addresses"].(map[string]any)
	if _, hasGit := addrs["git"]; hasGit || addrs["packages"] != "http://172.20.0.1:47380/artifacts/registry/" || addrs["images"] != "http://172.21.0.1:47381" {
		t.Errorf("unexpected addresses from legacy report: %v", addrs)
	}
	if list := alpha.take(t); list.Mirror != nil {
		t.Errorf("the agent is told %+v, although nobody switched its node", list.Mirror)
	}
	tend(t, e)
	e.Refused(t, 409, "not-managed", testkit.Admin, "POST", mirrorPath("alpha")+"/resets", map[string]any{"part": "git"})
	e.Clock.Add(2 * time.Minute) // nobody knows any more
	if m := mirrorOf(t, e, "alpha"); m.Serves || m.Reported == nil {
		t.Errorf("%+v", m)
	}

	e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", mirrorPath("alpha"), map[string]any{})
	e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", mirrorPath("alpha"), map[string]any{"manager": "agent", "version": "latest"})
	e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", mirrorPath("alpha"), map[string]any{"manager": "runner", "version": "2026.1228.1"})
	if status, _, _ := e.Call(t, "qits:agent", "PUT", mirrorPath("alpha"), map[string]any{"manager": "agent"}); status != 403 {
		t.Errorf("an agent of the platform got %d", status)
	}
}

func TestASwitchAndTheWayBack(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	alpha.mirrors(t, "runner", "serves", nil)
	before := alpha.take(t).Revision
	var m nodeMirror
	e.Must(t, testkit.Admin, "PUT", mirrorPath("alpha"), map[string]any{"manager": "agent"}, &m)
	if m.Manager != "agent" || m.SwitchedAt == nil || m.Reported.Manager != "runner" || m.Image != mirrorImage+testkit.MirrorVersion {
		t.Errorf("%+v", m)
	}
	list := alpha.take(t)
	if w := list.Mirror; w == nil || w.Manager != "agent" || w.Sealed != nil || list.Revision <= before {
		t.Fatalf("before there is a client: %+v", w)
	}

	e.MirrorClients.Fail(errors.New("away"))
	if err := e.Nodes.TendMirrorClients(t.Context()); err == nil {
		t.Error("it is fine without qits-idp")
	}
	e.MirrorClients.Fail(nil)
	tend(t, e, "dyn-node-mirror-1")
	tend(t, e, "dyn-node-mirror-1")
	w := alpha.take(t).Mirror
	if w.Environment["QITS_MIRROR_NODE_CLIENT_ID"] != "dyn-node-mirror-1" || w.Environment["QITS_MIRROR_NODE_GITHOST_URL"] != "https://githost.qits.example.org/git" ||
		!slices.Equal(w.SecretNames, []string{"QITS_MIRROR_NODE_CLIENT_SECRET"}) || *w.SealedFor != alpha.key() {
		t.Errorf("%+v", w)
	}
	raw, _ := base64.StdEncoding.DecodeString(*w.Sealed)
	open, ok := box.OpenAnonymous(nil, raw, alpha.public, alpha.private)
	var secrets struct {
		Secrets       map[string]string
		RegistryLogin struct{ Username, Password string }
	}
	if !ok || json.Unmarshal(open, &secrets) != nil || secrets.Secrets["QITS_MIRROR_NODE_CLIENT_SECRET"] != testkit.MirrorSecret || secrets.RegistryLogin.Username != "dyn-node-mirror-1" {
		t.Errorf("the agent opens %+v", secrets)
	}

	alpha.mirrors(t, "agent", "serves", map[string]any{"client": "dyn-node-mirror-1"})
	// Another key of the node: a new client, and the old one ends once the mirror has the new one and nothing waits.
	alpha.public, alpha.private, _ = box.GenerateKey(strings.NewReader(strings.Repeat("another", 32)))
	alpha.report(t)
	tend(t, e, "dyn-node-mirror-1", "dyn-node-mirror-2")
	alpha.mirrors(t, "agent", "serves", map[string]any{"client": "dyn-node-mirror-2",
		"replacement": map[string]any{"image": "x:1", "since": e.Clock.Now(), "until": nil, "waits": "a step"}})
	tend(t, e, "dyn-node-mirror-1", "dyn-node-mirror-2")
	alpha.mirrors(t, "agent", "serves", map[string]any{"client": "dyn-node-mirror-2"})
	tend(t, e, "dyn-node-mirror-2")

	e.Must(t, testkit.Admin, "POST", mirrorPath("alpha")+"/resets", map[string]any{"part": "packages"}, &m)
	if got := alpha.take(t).Mirror.Resets; got.Packages != 1 || got.Git != 0 || m.Resets.Packages != 1 {
		t.Errorf("%+v", got)
	}
	e.Must(t, testkit.Admin, "PUT", mirrorPath("alpha"), map[string]any{"manager": "agent", "version": "2026.1227.7"}, nil)
	if got := alpha.take(t).Mirror; got.Image != mirrorImage+"2026.1227.7" || got.Resets.Packages != 1 {
		t.Errorf("%+v", got)
	}

	e.Must(t, testkit.Admin, "PUT", mirrorPath("alpha"), map[string]any{"manager": "runner"}, nil)
	if got := alpha.take(t).Mirror; got == nil || got.Manager != "runner" {
		t.Errorf("%+v", got) // the agent is told to give it back: no word would leave it where it is
	}
	tend(t, e, "dyn-node-mirror-2") // it is still in use
	alpha.mirrors(t, "none", "absent", nil)
	tend(t, e)
}

// An agent that returns asks for its list before it reports: until then nobody knows how the mirror is (nodes-96).
func TestAReturningAgentDoesNotMakeAnOldReportCount(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	alpha.mirrors(t, "runner", "serves", nil)
	e.Must(t, testkit.Admin, "PUT", mirrorPath("alpha"), map[string]any{"manager": "agent"}, nil)
	tend(t, e, "dyn-node-mirror-1")
	alpha.mirrors(t, "agent", "serves", map[string]any{"client": "dyn-node-mirror-1"})
	alpha.public, alpha.private, _ = box.GenerateKey(strings.NewReader(strings.Repeat("another", 32)))
	alpha.report(t)
	tend(t, e, "dyn-node-mirror-1", "dyn-node-mirror-2")
	alpha.mirrors(t, "agent", "serves", map[string]any{"client": "dyn-node-mirror-2"})

	e.Clock.Add(40 * time.Second)
	alpha.take(t)
	e.Clock.Add(40 * time.Second) // the call is fresh, and the report is not
	if m := mirrorOf(t, e, "alpha"); m.Serves || m.Reported.State != "serves" || e.Clock.Now().Sub(*m.LastCallAt) != 40*time.Second {
		t.Errorf("an old report counts: %+v", m)
	}
	tend(t, e, "dyn-node-mirror-1", "dyn-node-mirror-2") // the mirror before may be back
	alpha.report(t)                                      // the same once more
	if m := mirrorOf(t, e, "alpha"); !m.Serves {
		t.Errorf("a new report does not count: %+v", m)
	}
	tend(t, e, "dyn-node-mirror-2")
}

func TestAResetIsTakenBack(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	path := mirrorPath("alpha") + "/resets"
	e.Refused(t, 409, "no-mirror", testkit.Admin, "DELETE", path+"/git", nil)
	alpha.mirrors(t, "runner", "serves", nil)
	e.Must(t, testkit.Admin, "PUT", mirrorPath("alpha"), map[string]any{"manager": "agent"}, nil)
	done := func(git int) {
		alpha.mirrors(t, "agent", "serves", map[string]any{"resets": map[string]any{"git": git, "packages": 0, "images": 0}})
	}
	is := func(what string, git, packages int) {
		t.Helper()
		m, w := mirrorOf(t, e, "alpha").Resets, alpha.take(t).Mirror.Resets
		if m.Git != git || m.Packages != packages || int(w.Git) != git || int(w.Packages) != packages {
			t.Errorf("%s: %+v, and the agent gets %+v", what, m, w)
		}
	}
	reset := func(part string) { e.Must(t, testkit.Admin, "POST", path, map[string]any{"part": part}, nil) }
	back := func(part string) { e.Must(t, testkit.Admin, "DELETE", path+"/"+part, nil, nil) }
	done(0)
	reset("git")
	done(1)
	reset("git")
	reset("git")
	reset("packages")
	is("three resets", 3, 1)
	before := alpha.take(t).Revision
	back("git")
	is("that of git is taken back, and the one that is done stays", 1, 1)
	revision := alpha.take(t).Revision
	if revision <= before {
		t.Error("the agent is not told")
	}
	back("git")
	back("images")
	if alpha.take(t).Revision != revision {
		t.Error("nothing was open, and the agent is told something")
	}
	done(2) // it was at it already
	reset("git")
	is("a new one after that", 3, 1)

	e.Refused(t, 400, "invalid-request", testkit.Admin, "DELETE", path+"/everything", nil)
	for _, who := range []string{"qits:agent", "qits:desk"} {
		if status, _, _ := e.Call(t, who, "DELETE", path+"/git", nil); status != 403 {
			t.Errorf("%s got %d", who, status)
		}
	}
	e.Must(t, testkit.Admin, "PUT", mirrorPath("alpha"), map[string]any{"manager": "runner"}, nil)
	is("a switch to the runner takes back all", 2, 0)
}

func TestAClientEndsWithItsNode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	alpha.mirrors(t, "runner", "serves", nil)
	e.Must(t, testkit.Admin, "PUT", mirrorPath("alpha"), map[string]any{"manager": "agent"}, nil)
	tend(t, e, "dyn-node-mirror-1")
	e.Delete(t, "alpha")
	tend(t, e)
}

// The clean-up of the registry must know every image that an agent could need again.
func TestTheImagesOfTheAgents(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	want := func(want string) {
		t.Helper()
		var got struct {
			Pins []struct {
				Image, Version string
				Targets        []struct{ Name, Reason string }
			}
		}
		e.Must(t, "qits:agent", "GET", "/nodes/api/pins/images", nil, &got)
		var all []string
		for _, p := range got.Pins {
			for _, target := range p.Targets {
				all = append(all, strings.Join([]string{p.Image, p.Version, target.Name, target.Reason}, " "))
			}
		}
		if short := strings.Join(all, ", "); short != want {
			t.Errorf("%s\nwant %s", short, want)
		}
	}
	alpha.mirrors(t, "runner", "serves", nil)
	want("") // that of the runner is qits-system's
	put(t, e, cid(1), request(100, map[string]any{"image": "registry.qits.example.org/qits/example:7"}))
	put(t, e, cid(2), request(100, map[string]any{"image": "docker.io/library/alpine@sha256:8f43"}))
	e.Must(t, testkit.Admin, "PUT", mirrorPath("alpha"), map[string]any{"manager": "agent"}, nil)
	alpha.mirrors(t, "agent", "serves", nil)
	want("docker.io/library/alpine sha256:8f43 alpha PINNED, qits/example 7 alpha PINNED, qits/qits-mirror-node-go 1 alpha RUNNING, " +
		"qits/qits-mirror-node-go " + testkit.MirrorVersion + " alpha PINNED")
}

// Containers only pin their image while waiting, pulling or starting at their current generation (nodes-169).
func TestContainerImagePinsFollowContainerState(t *testing.T) {
	e, alpha := oneManager(t)
	allPins := func() string {
		t.Helper()
		var got struct {
			Pins []struct {
				Image, Version string
				Targets        []struct{ Name, Reason string }
			}
		}
		e.Must(t, "qits:agent", "GET", "/nodes/api/pins/images", nil, &got)
		var all []string
		for _, p := range got.Pins {
			for _, target := range p.Targets {
				all = append(all, strings.Join([]string{p.Image, p.Version, target.Name, target.Reason}, " "))
			}
		}
		return strings.Join(all, ", ")
	}
	wantPins := func(what, want string) {
		t.Helper()
		if got := allPins(); got != want {
			t.Errorf("%s:\n got %s\nwant %s", what, got, want)
		}
	}

	// Newly requested container (wanted=running, no reported_container yet) is pinned.
	put(t, e, cid(1), request(100, map[string]any{"image": "registry.qits.example.org/qits/workspace:1"}))
	wantPins("waiting container", "qits/workspace 1 alpha PINNED")

	// Pulling and starting at current generation keep it pinned.
	alpha.take(t)
	for _, state := range []string{"pulling", "starting"} {
		alpha.containers = []any{reported(cid(1), 1, state, nil)}
		alpha.report(t)
		wantPins(state+" container", "qits/workspace 1 alpha PINNED")
	}

	// Once running at the current generation, its image is no longer pinned.
	alpha.containers = []any{reported(cid(1), 1, "running", nil)}
	alpha.report(t)
	wantPins("running container", "")

	// Exited and failed containers at current generation are not pinned.
	for _, state := range []string{"exited", "failed"} {
		alpha.containers = []any{reported(cid(1), 1, state, nil)}
		alpha.report(t)
		wantPins(state+" container", "")
	}

	// Stopped container (wanted=stopped, whether still reporting starting or stopped) is not pinned.
	alpha.containers = []any{reported(cid(1), 1, "starting", nil)}
	alpha.report(t)
	wantPins("starting before stop", "qits/workspace 1 alpha PINNED")
	e.Must(t, testkit.Admin, "POST", containersPath+"/"+cid(1)+"/stop", nil, nil)
	wantPins("wanted=stopped while still reporting starting", "")
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "stopped", nil)}
	alpha.report(t)
	wantPins("stopped container", "")

	// Starting a stopped container bumps generation and re-pins until the new generation runs.
	var c container
	e.Must(t, testkit.Admin, "POST", containersPath+"/"+cid(1)+"/start", nil, &c)
	if c.Generation != 2 {
		t.Fatalf("expected generation 2 after start, got %d", c.Generation)
	}
	wantPins("restarted container before agent reports gen 2", "qits/workspace 1 alpha PINNED")
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 2, "pulling", nil)}
	alpha.report(t)
	wantPins("restarted container pulling gen 2", "qits/workspace 1 alpha PINNED")
	alpha.containers = []any{reported(cid(1), 2, "running", nil)}
	alpha.report(t)
	wantPins("restarted container running gen 2", "")

	// Renewing a running container in place with a new image bumps generation and re-pins the new image.
	c = put(t, e, cid(1), request(100, map[string]any{"image": "registry.qits.example.org/qits/workspace:2"}))
	if c.Generation != 3 {
		t.Fatalf("expected generation 3 after renew, got %d", c.Generation)
	}
	// Agent still reports gen 2 running: gen 3 has no report yet, so the new image is pinned.
	wantPins("renewed container while gen 2 still reported running", "qits/workspace 2 alpha PINNED")
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 3, "starting", nil)}
	alpha.report(t)
	wantPins("renewed container starting gen 3", "qits/workspace 2 alpha PINNED")
	alpha.containers = []any{reported(cid(1), 3, "running", nil)}
	alpha.report(t)
	wantPins("renewed container running gen 3", "")

	// Services (PINNED/RUNNING), rollbacks (ROLLBACK), node agents (PINNED), and node mirrors (PINNED/RUNNING) remain pinned.
	svcID := cid(2)
	alpha.becomes(t, svcID, "healthy", nil, definition("d1", map[string]any{"image": ourRegistry + "qits/app:1"}))
	alpha.becomes(t, svcID, "healthy", nil, definition("d2", map[string]any{"image": ourRegistry + "qits/app:2"}))
	alpha.mirrors(t, "runner", "serves", nil)
	e.Must(t, testkit.Admin, "PUT", mirrorPath("alpha"), map[string]any{"manager": "agent"}, nil)
	alpha.mirrors(t, "agent", "serves", nil)
	const nextAgent = "2026.1231.9"
	e.Report(t, testkit.ID(1), "alpha", 27812, nil)
	e.Store.Release(nextAgent)
	e.Must(t, "runner "+testkit.ID(1), "POST", nodesPath+"/"+testkit.ID(1)+"/agent-update",
		map[string]any{"platform": "linux-amd64", "installed": testkit.Build(testkit.AgentVersion), "platformHost": false, "failed": nil}, nil)
	wantPins("running container excluded while service, rollback, agent update and mirror remain pinned",
		"example 1 alpha RUNNING, "+
			"qits/app 1 alpha ROLLBACK, "+
			"qits/app 2 alpha PINNED, "+
			"qits/nodes-control "+nextAgent+" alpha PINNED, "+
			"qits/qits-mirror-node-go 1 alpha RUNNING, "+
			"qits/qits-mirror-node-go "+testkit.MirrorVersion+" alpha PINNED")
}
