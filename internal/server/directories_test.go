package server_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// ofQits is a service of the project qits, and ofNone one whose token names no project.
const (
	ofQits = "qits-workspaces of qits"
	ofNone = "qits-workspaces"
)

func directory(source, path string) map[string]any {
	return map[string]any{"source": source, "path": path}
}

func mounting(directories ...any) map[string]any {
	return map[string]any{"directories": directories}
}

// putAs requests a container as a caller, which has to work.
func putAs(t *testing.T, e *testkit.Env, caller, id string, body map[string]any) (out container) {
	t.Helper()
	e.Must(t, caller, "PUT", containersPath+"/"+id, body, &out)
	return out
}

func TestWhoMayMountADirectory(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	one := containersPath + "/" + cid(1)
	for name, c := range map[string]struct{ caller, source, says string }{
		"outside":             {ofQits, "/etc", "/srv/qits"},
		"another project":     {ofQits, "/srv/other/data", `"/srv/other/data"`},
		"the same beginning":  {ofQits, "/srv/qits-other", "/srv/qits"},
		"all projects":        {ofQits, "/srv", "/srv/qits"},
		"project root":        {ofQits, "/srv/qits", "mount a subdirectory below /srv/qits/"},
		"no project":          {ofNone, "/srv/qits/workspaces/17", "names no project"},
		"an admin":            {testkit.Admin, "/srv/qits/workspaces/17", "names no project"},
		"the project .":       {"a of .", "/srv/qits/workspaces/17", "no name of a directory"},
		"the project ..":      {"a of ..", "/etc", "no name of a directory"},
		"a project with /":    {"a of qits/x", "/srv/qits/x", "no name of a directory"},
		"a project with NUL":  {"a of qits\x00", "/srv/qits/workspaces/17", "no name of a directory"},
		"a node that is none": {ofNone, "/srv/qits/workspaces/17", "names no project"},
	} {
		t.Run(name, func(t *testing.T) {
			body := request(100, mounting(directory("/srv/qits/good", "/good"), directory(c.source, "/data")))
			if name == "a node that is none" { // the check comes before any work
				body["node"] = "omega"
			}
			e.Refused(t, 403, "directory-refused", c.caller, "PUT", one, body)
			_, _, raw := e.Call(t, c.caller, "PUT", one, body)
			var p struct{ Message string }
			if err := json.Unmarshal(raw, &p); err != nil || !strings.Contains(p.Message, c.says) {
				t.Errorf("%v %q", err, p.Message)
			}
		})
	}
	if n := count(t, e, "container"); n != 0 {
		t.Fatalf("%d are kept", n)
	}

	body := request(100, mounting(directory("/srv/qits/qits-workspaces/node-work", "/all"), directory("/srv/qits/workspaces/17", "/workspace")))
	putAs(t, e, ofQits, cid(1), body)
	revision := alpha.take(t).Revision
	if c := putAs(t, e, ofQits, cid(1), body); c.Generation != 1 {
		t.Errorf("repeated: %+v", c)
	}
	// Each request is checked, whoever made the first one.
	for _, caller := range []string{ofNone, testkit.Admin, "qits-workspaces of other"} {
		e.Refused(t, 403, "directory-refused", caller, "PUT", one, body)
		e.Refused(t, 403, "directory-refused", caller, "PUT", one, request(200, mounting(directory("/srv/qits/qits-workspaces/node-work", "/all"))))
	}
	if now := alpha.take(t).Revision; now != revision {
		t.Errorf("a refused request took the revision from %d to %d", revision, now)
	}
	// Without directories no project is needed, and neither to start what was requested.
	put(t, e, cid(2), request(100, nil))
	put(t, e, cid(3), request(100, map[string]any{"directories": []any{}}))
	var c container
	e.Must(t, testkit.Admin, "POST", one+"/stop", nil, nil)
	e.Must(t, testkit.Admin, "POST", one+"/start", nil, &c)
	if c.Generation != 2 || c.Wanted != "running" {
		t.Errorf("started: %+v", c)
	}
	if list := alpha.take(t); len(list.Containers[0].Spec.Directories) != 2 {
		t.Errorf("started without its directories: %+v", list.Containers[0])
	}
}

func TestDirectoriesInTheWantedList(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	const shared = "/srv/qits/workspaces/17"
	putAs(t, e, ofQits, cid(1), request(100, mounting(map[string]any{"source": shared, "path": "/workspace", "readOnly": true, "create": true}, directory(shared, "/again"))))
	putAs(t, e, ofQits, cid(2), request(100, mounting(directory(shared, "/workspace")))) // several can have one
	put(t, e, cid(3), request(100, nil))
	list := alpha.take(t)
	for i, want := range [][]wantedDirectory{
		{{Source: shared, Path: "/workspace", ReadOnly: true, Create: true}, {Source: shared, Path: "/again"}},
		{{Source: shared, Path: "/workspace"}},
		{},
	} {
		if got := list.Containers[i].Spec.Directories; got == nil || !slices.Equal(got, want) {
			t.Errorf("%d: %+v, want %+v", i, got, want)
		}
	}

	// Another directory is another container. Its end leaves the directory alone.
	if c := putAs(t, e, ofQits, cid(2), request(100, mounting(directory(shared+"/tree", "/workspace")))); c.Generation != 2 {
		t.Errorf("%+v", c)
	}
	alpha.containers = []any{reported(cid(1), 1, "running", nil)}
	alpha.report(t)
	if status, _, _ := e.Call(t, testkit.Admin, "DELETE", containersPath+"/"+cid(1), nil); status != 202 {
		t.Errorf("give up: %d", status)
	}
	_, _, raw := e.Call(t, "", "GET", wantedPath, nil, alpha.headers(t)...)
	var given struct{ Removals []any }
	if err := json.Unmarshal(raw, &given); err != nil || given.Removals == nil || len(given.Removals) != 0 {
		t.Errorf("%v: removals %+v", err, given.Removals)
	}
	alpha.take(t)
	alpha.containers = []any{}
	alpha.report(t)
	e.Refused(t, 404, "unknown-container", testkit.Admin, "GET", containersPath+"/"+cid(1), nil)
	if list := alpha.take(t); len(list.Removals) != 0 || len(orphansOf(t, e)) != 0 {
		t.Errorf("after the end: %+v, orphans %+v", list.Removals, orphansOf(t, e))
	}
}

// An agent from before directories would run the container without them.
func TestAnAgentFromBeforeDirectories(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	alpha.old = true
	alpha.report(t)
	unfit := func(method, path string, body any) {
		t.Helper()
		e.Refused(t, 409, "node-unfit", ofQits, method, containersPath+"/"+cid(1)+path, body)
		_, _, raw := e.Call(t, ofQits, method, containersPath+"/"+cid(1)+path, body)
		if !strings.Contains(string(raw), "needs an update") {
			t.Errorf("%s", raw)
		}
	}
	body := func(source string) map[string]any { return request(100, mounting(directory(source, "/data"))) }
	named := body("/srv/qits/a")
	named["node"] = "alpha"
	unfit("PUT", "", named)
	e.Refused(t, 409, "no-space", ofQits, "PUT", containersPath+"/"+cid(1), body("/srv/qits/a"))
	put(t, e, cid(9), request(100, map[string]any{"node": "alpha"}))

	beta := withDocker(t, e, 2, "beta", 1000)
	if c := putAs(t, e, ofQits, cid(1), body("/srv/qits/a")); c.Node.Target != "beta" {
		t.Fatalf("it is on %s", c.Node.Target)
	}
	beta.take(t)
	beta.containers = []any{reported(cid(1), 1, "running", nil)}
	beta.report(t)

	// While Docker does not answer, the last word counts.
	engine := beta.docker
	beta.docker, beta.old = nil, true
	beta.report(t)
	if c := putAs(t, e, ofQits, cid(1), body("/srv/qits/b")); c.Generation != 2 {
		t.Errorf("%+v", c)
	}

	// Put back to an old release. Its container still takes its memory, so nothing else would ask the node.
	beta.docker = engine
	beta.report(t)
	unfit("PUT", "", body("/srv/qits/c"))
	if c := putAs(t, e, ofQits, cid(1), body("/srv/qits/b")); c.Generation != 2 { // on its way already
		t.Errorf("%+v", c)
	}
	at := containersPath + "/" + cid(1)
	e.Must(t, testkit.Admin, "PUT", at+"/memory", map[string]any{"memoryMb": 200}, nil) // makes no container
	e.Must(t, testkit.Admin, "POST", at+"/stop", nil, nil)
	unfit("POST", "/start", nil)
	e.Clock.Add(2 * time.Minute) // and away
	unfit("POST", "/start", nil)
	unfit("PUT", "", body("/srv/qits/c"))
	if c := view(t, e, cid(1)); c.Generation != 2 {
		t.Errorf("%+v", c)
	}

	beta.old = false
	beta.free(t, 1000)
	beta.report(t)
	e.Must(t, testkit.Admin, "POST", at+"/start", nil, nil)
}

func TestManagedContainerDirectories(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)

	// Without managed-directories ability, a managed or cache directory is refused (409 no-space / node-unfit).
	managedBody := request(100, map[string]any{
		"component": "qits-release",
		"directories": []any{
			map[string]any{"name": "go-cache", "path": "/go-cache", "cache": true},
			map[string]any{"name": "work", "path": "/work", "readOnly": true},
		},
	})
	e.Refused(t, 409, "node-unfit", ofQits, "PUT", containersPath+"/"+cid(1), managedBody)

	// Report managed-directories ability.
	alpha.abilities = []string{"managed-directories"}
	alpha.report(t)

	// Ordinary service caller resolves project from its token and emits Managed + Cache on WantedDirectory.
	putAs(t, e, ofQits, cid(1), managedBody)
	list := alpha.take(t)
	want := []wantedDirectory{
		{Source: "/srv/qits/qits-release/go-cache", Path: "/go-cache", Create: true, Managed: true, Cache: true},
		{Source: "/srv/qits/qits-release/work", Path: "/work", ReadOnly: true, Create: true, Managed: true},
	}
	if got := list.Containers[0].Spec.Directories; !slices.Equal(got, want) {
		t.Fatalf("wanted directories = %+v, want %+v", got, want)
	}

	// Repeating the exact same request keeps generation 1.
	if c := putAs(t, e, ofQits, cid(1), managedBody); c.Generation != 1 {
		t.Errorf("repeated managed request bumped generation: %+v", c)
	}

	// Ordinary caller cannot name another project (403 directory-refused).
	otherProj := request(100, map[string]any{
		"project":     "other",
		"component":   "qits-release",
		"directories": []any{map[string]any{"name": "go-cache", "path": "/go-cache"}},
	})
	e.Refused(t, 403, "directory-refused", ofQits, "PUT", containersPath+"/"+cid(2), otherProj)

	// Cross-project admin requires explicit project, and can request for any project.
	e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", containersPath+"/"+cid(2), managedBody)
	putAs(t, e, testkit.Admin, cid(2), otherProj)
	list = alpha.take(t)
	if got := list.Containers[1].Spec.Directories; len(got) != 1 || got[0].Source != "/srv/other/qits-release/go-cache" || !got[0].Managed {
		t.Fatalf("admin managed directory = %+v", got)
	}

	// Validation: name without component, both name and source, neither name nor source.
	e.Refused(t, 400, "invalid-request", ofQits, "PUT", containersPath+"/"+cid(3), request(100, mounting(map[string]any{"name": "x", "path": "/x"})))
	e.Refused(t, 400, "invalid-request", ofQits, "PUT", containersPath+"/"+cid(3), request(100, map[string]any{
		"component":   "qits-release",
		"directories": []any{map[string]any{"name": "x", "source": "/srv/qits/x", "path": "/x"}},
	}))
	e.Refused(t, 400, "invalid-request", ofQits, "PUT", containersPath+"/"+cid(3), request(100, mounting(map[string]any{"path": "/x"})))
}

func TestOrchestratorCrossProjectDirectories(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	alpha.abilities = []string{"managed-directories"}
	alpha.report(t)

	orchestratorOfQits := testkit.Orchestrator + " of qits"

	// Orchestrator (with or without service_project) may mount cross-project managed directories
	// read-only (backup) and read-write (restore), and must name project explicitly.
	e.Refused(t, 400, "invalid-request", orchestratorOfQits, "PUT", containersPath+"/"+cid(1), request(100, map[string]any{
		"component":   "web",
		"directories": []any{map[string]any{"name": "data", "path": "/data", "readOnly": true}},
	}))
	e.Refused(t, 400, "invalid-request", testkit.Orchestrator, "PUT", containersPath+"/"+cid(1), request(100, map[string]any{
		"component":   "web",
		"directories": []any{map[string]any{"name": "data", "path": "/data"}},
	}))

	putAs(t, e, orchestratorOfQits, cid(1), request(100, map[string]any{
		"project":   "other",
		"component": "web",
		"directories": []any{
			map[string]any{"name": "data", "path": "/backup", "readOnly": true},
			map[string]any{"name": "uploads", "path": "/restore", "readOnly": false},
		},
	}))
	putAs(t, e, testkit.Orchestrator, cid(2), request(100, map[string]any{
		"project":     "other",
		"component":   "web",
		"directories": []any{map[string]any{"name": "data", "path": "/data"}},
	}))

	// Orchestrator (with or without service_project) may mount cross-project 3+-segment source paths
	// under /srv/<project>/<component>/<name> both read-only and read-write.
	putAs(t, e, orchestratorOfQits, cid(3), request(100, mounting(
		map[string]any{"source": "/srv/other/web/data", "path": "/backup", "readOnly": true},
		map[string]any{"source": "/srv/other/web/data/sub", "path": "/restore", "readOnly": false},
	)))
	putAs(t, e, testkit.Orchestrator, cid(4), request(100, mounting(
		map[string]any{"source": "/srv/third-proj/api/state", "path": "/state"},
	)))

	list := alpha.take(t)
	if len(list.Containers) != 4 {
		t.Fatalf("expected 4 containers, got %d", len(list.Containers))
	}
	wantManaged := []wantedDirectory{
		{Source: "/srv/other/web/data", Path: "/backup", ReadOnly: true, Create: true, Managed: true},
		{Source: "/srv/other/web/uploads", Path: "/restore", Create: true, Managed: true},
	}
	if got := list.Containers[0].Spec.Directories; !slices.Equal(got, wantManaged) {
		t.Errorf("managed directories = %+v, want %+v", got, wantManaged)
	}
	wantSource := []wantedDirectory{
		{Source: "/srv/other/web/data", Path: "/backup", ReadOnly: true},
		{Source: "/srv/other/web/data/sub", Path: "/restore"},
	}
	if got := list.Containers[2].Spec.Directories; !slices.Equal(got, wantSource) {
		t.Errorf("source directories = %+v, want %+v", got, wantSource)
	}

	// Orchestrator is refused (403 directory-refused) for /srv, /srv/<project>, /srv/<project>/<component>,
	// non-/srv paths, and invalid project/component/name segments — even for its own project.
	for _, bad := range []string{
		"/srv",
		"/srv/other",
		"/srv/other/comp",
		"/srv/qits",
		"/srv/qits/comp",
		"/etc",
		"/srv-other/a/b/c",
		"/srv/Bad/comp/data",
		"/srv/other/Bad/data",
		"/srv/other/comp/.hidden",
	} {
		for _, caller := range []string{orchestratorOfQits, testkit.Orchestrator} {
			e.Refused(t, 403, "directory-refused", caller, "PUT", containersPath+"/"+cid(5), request(100, mounting(directory(bad, "/data"))))
		}
	}

	// Ordinary project callers remain restricted to their own service_project.
	e.Refused(t, 403, "directory-refused", ofQits, "PUT", containersPath+"/"+cid(5), request(100, mounting(directory("/srv/other/web/data", "/data"))))
}
