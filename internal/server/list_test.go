package server_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/system"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// The list of nodes is that of this service, with or without targets in qits-system (nodes-143).

const nodesPath = "/nodes/api/nodes"

func entry(node string) string { return nodesPath + "/" + node + "/entry" }

func createNode(t *testing.T, e *testkit.Env, name string) (out node) {
	t.Helper()
	status, _, body := e.Call(t, admin, "POST", nodesPath, map[string]any{"name": name})
	if status != 201 {
		t.Fatalf("create %s: %d %s", name, status, body)
	}
	return get(t, e, name)
}

func rename(t *testing.T, e *testkit.Env, node, name string) {
	t.Helper()
	e.Must(t, admin, "PUT", nodesPath+"/"+node+"/name", map[string]any{"name": name}, nil)
}

// listed are the nodes as "id name", by name.
func listed(t *testing.T, e *testkit.Env) (out []string) {
	t.Helper()
	var list []node
	e.Must(t, admin, "GET", nodesPath, nil, &list)
	for _, n := range list {
		out = append(out, n.ID+" "+n.Target)
	}
	return out
}

func set(t *testing.T, e *testkit.Env, targets ...system.Target) {
	t.Helper()
	e.System.Set(targets...)
	if err := e.Nodes.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestADeletedTargetLeavesItsNode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "laptop")
	e.Gateway(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	put(t, e, cid(1), request(1000, nil))
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", nil)}
	alpha.report(t)
	token := e.Token(t, "laptop")
	before, dns := get(t, e, "alpha"), names(t, e)

	e.Sync(t) // qits-system has no target any more
	if after := get(t, e, "alpha"); after.ID != before.ID || str(after.Name) != "alpha" || str(after.Address) != str(before.Address) || str(after.PublicKey) != str(before.PublicKey) {
		t.Errorf("before %+v, after %+v", before, after)
	}
	equal(t, names(t, e), dns)
	if c := view(t, e, cid(1)); c.State != "running" || c.Wanted != "running" {
		t.Errorf("its container: %+v", c)
	}
	if out := alpha.take(t); len(out.Containers) != 1 {
		t.Errorf("its agent gets %+v", out.Containers)
	}
	e.Must(t, "", "POST", "/join", join(token, "laptop"), nil) // an invitation still works
	if strings.Contains(e.Log.String(), "a node is deleted") {
		t.Error("a node is deleted")
	}

	// The machine gets a target again, of another id: it is the same node.
	set(t, e, system.Target{ID: testkit.ID(7), Name: "alpha"})
	equal(t, listed(t, e), []string{testkit.ID(1) + " alpha", testkit.ID(2) + " laptop"})
	if n := get(t, e, testkit.ID(7)); n.ID != testkit.ID(1) {
		t.Errorf("the id of its target finds %s", n.ID)
	}
}

func TestATargetAndItsMachineAreOneNode(t *testing.T) {
	e := testkit.Start(t)
	// Made here first.
	box := createNode(t, e, "box")
	set(t, e, system.Target{ID: testkit.ID(1), Name: "box"}, system.Target{ID: testkit.ID(2), Name: "laptop"})
	equal(t, listed(t, e), []string{box.ID + " box", testkit.ID(2) + " laptop"})
	// A target that nobody has read yet: the node gets its id.
	e.System.Set(system.Target{ID: testkit.ID(1), Name: "box"}, system.Target{ID: testkit.ID(2), Name: "laptop"}, system.Target{ID: testkit.ID(3), Name: "new"})
	e.Refused(t, 409, "name-taken", admin, "POST", nodesPath, map[string]any{"name": "new"})
	if n := get(t, e, "new"); n.ID != testkit.ID(3) {
		t.Errorf("%+v", n)
	}
	// Made by a process from before this, which knows nothing of system_target.
	e.Exec(t, "INSERT INTO node (id, target_name, name, revision) VALUES ($1, 'old', 'old', 0)", testkit.ID(4))
	set(t, e, system.Target{ID: testkit.ID(4), Name: "older"})
	if n := get(t, e, testkit.ID(4)); str(n.Name) == "null" || count(t, e, "node") != 4 {
		t.Errorf("%+v", n)
	}
	if n := len(listed(t, e)); n != 4 {
		t.Errorf("%d nodes", n)
	}
	// Two targets of one name are still two nodes.
	set(t, e, system.Target{ID: testkit.ID(5), Name: "twin"}, system.Target{ID: testkit.ID(6), Name: "twin"})
	if n := len(listed(t, e)); n != 6 {
		t.Errorf("%d nodes", n)
	}
}

func TestWhoNamesANode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	e.Join(t, "alpha", "alpha")
	address := get(t, e, "alpha").Address
	e.Sync(t, "first", "beta") // until it is renamed here, the target names it
	if n := get(t, e, "first"); n.ID != testkit.ID(1) || str(n.Name) != "first" {
		t.Errorf("%+v", n)
	}
	rename(t, e, "first", "mine")
	equal(t, names(t, e), []string{"mine private " + str(address)})
	e.Sync(t, "first", "beta")
	e.Sync(t, "second", "beta") // from then on, only this service does
	if n := get(t, e, testkit.ID(1)); str(n.Name) != "mine" || n.Target != "mine" || str(n.Address) != str(address) {
		t.Errorf("%+v", n)
	}
	rename(t, e, "mine", "mine") // nothing to do

	e.Refused(t, 409, "name-taken", admin, "PUT", nodesPath+"/mine/name", map[string]any{"name": "beta"})
	e.Refused(t, 404, "unknown-node", admin, "PUT", nodesPath+"/nowhere/name", map[string]any{"name": "there"})
	for _, name := range []string{"", "Old Box", "-a", "a.b", strings.Repeat("a", 64), testkit.ID(9)} {
		e.Refused(t, 400, "invalid-request", admin, "PUT", nodesPath+"/mine/name", map[string]any{"name": name})
		e.Refused(t, 400, "invalid-request", admin, "POST", nodesPath, map[string]any{"name": name})
		e.Refused(t, 400, "invalid-request", admin, "POST", "/nodes/api/join-tokens", map[string]any{"target": name, "create": true})
	}
	e.Refused(t, 409, "name-taken", admin, "POST", nodesPath, map[string]any{"name": "beta"})
}

// All of a machine's life here, while qits-system does not answer.
func TestANodeNeedsNoSystem(t *testing.T) {
	e := testkit.Start(t)
	e.System.Fail(errors.New("qits-system did not answer"))
	invite := func(body map[string]any) (out struct {
		Token string
		Node  node
	}) {
		t.Helper()
		status, _, raw := e.Call(t, admin, "POST", "/nodes/api/join-tokens", body)
		if status != 201 {
			t.Fatalf("%d %s", status, raw)
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	first := invite(map[string]any{"target": "buildbox", "create": true})
	e.Must(t, "", "POST", "/join", join(first.Token, "buildbox"), nil)
	if n := get(t, e, "buildbox"); n.ID != first.Node.ID || n.Address == nil || str(n.Name) != "buildbox" {
		t.Errorf("%+v", n)
	}
	e.Refused(t, 409, "name-taken", admin, "POST", "/nodes/api/join-tokens", map[string]any{"target": "buildbox", "create": true})
	invite(map[string]any{"target": "buildbox"}) // it joins again
	if n := createNode(t, e, "spare"); n.Address != nil {
		t.Errorf("%+v", n)
	}
	invite(map[string]any{"target": "spare"})

	rename(t, e, "buildbox", "builder")
	e.Must(t, admin, "DELETE", nodesPath+"/builder", nil, nil) // leaves the network
	e.Must(t, admin, "DELETE", entry("builder"), nil, nil)
	e.Refused(t, 404, "unknown-node", admin, "GET", nodesPath+"/"+first.Node.ID, nil)
	e.Refused(t, 404, "unknown-node", admin, "DELETE", entry("builder"), nil)
	if list := listed(t, e); len(list) != 1 {
		t.Errorf("%q", list)
	}
}

// The machine cannot be reached from outside: there is no token, and no node either.
func TestAnInvitationThatFailsMakesNoNode(t *testing.T) {
	e := testkit.Start(t)
	e.Outside.Fail("nodes.public.example.org:8443", 404)
	e.Refused(t, 409, "outside-unavailable", admin, "POST", "/nodes/api/join-tokens", map[string]any{"target": "box", "create": true, "outside": true})
	if list := listed(t, e); len(list) != 0 {
		t.Errorf("%q", list)
	}
}

// The token cannot be stored, after its node was made: that is gone too, and the next invitation works.
func TestANodeAndItsTokenAreMadeTogether(t *testing.T) {
	e := testkit.Start(t)
	body := map[string]any{"target": "box", "create": true}
	e.Exec(t, "CREATE FUNCTION no() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no'; END $$")
	e.Exec(t, "CREATE TRIGGER no BEFORE INSERT ON join_token FOR EACH ROW EXECUTE FUNCTION no()")
	if status, _, _ := e.Call(t, admin, "POST", "/nodes/api/join-tokens", body); status < 500 {
		t.Errorf("%d", status)
	}
	if list := listed(t, e); len(list) != 0 {
		t.Errorf("%q", list)
	}
	e.Exec(t, "DROP TRIGGER no ON join_token")
	e.Refused(t, 404, "unknown-node", admin, "POST", "/nodes/api/join-tokens", map[string]any{"target": "box"}) // without create
	if status, _, raw := e.Call(t, admin, "POST", "/nodes/api/join-tokens", body); status != 201 || len(listed(t, e)) != 1 {
		t.Errorf("%d %s", status, raw)
	}
}

// The list of the machine's volumes goes when it leaves the network. They are still there, and can hold sign-ins.
func TestAVolumeIsNotForgottenByARemoval(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "spare")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	unknown := func(when string) {
		t.Helper()
		if status, _, body := e.Call(t, admin, "DELETE", entry("alpha"), nil); status != 409 || !strings.Contains(string(body), "has-leftovers") || !strings.Contains(string(body), "not known") {
			t.Errorf("%s: %d %s", when, status, body)
		}
	}
	unknown("before its agent says which it has")
	alpha.manages(t, "agent_claude")
	if status, _, body := e.Call(t, admin, "DELETE", entry("alpha"), nil); status != 409 || !strings.Contains(string(body), "agent_claude") {
		t.Errorf("%d %s", status, body)
	}
	e.Must(t, admin, "DELETE", nodesPath+"/alpha", nil, nil)
	unknown("after it left")
	e.Must(t, admin, "DELETE", entry("alpha")+"?leaveBehind=true", nil, nil)
	e.Must(t, admin, "DELETE", entry("spare"), nil, nil) // no machine was ever there
}

// manages has the agent say that these are all volumes of the platform on its machine.
func (m *machine) manages(t *testing.T, volumes ...string) {
	t.Helper()
	list := []any{}
	for _, name := range volumes {
		list = append(list, map[string]any{"name": name, "driver": "local", "mountpoint": "/x", "sizeBytes": 1, "unused": false, "kind": "container", "usedBy": []string{}})
	}
	body := m.body()
	body["managed"] = map[string]any{"images": []any{}, "volumes": list, "configs": []any{}, "secrets": []any{}}
	m.Must(t, "", "PUT", wantedPath, body, nil, m.headers(t)...)
}

// Another node has the new name of a target: both nodes keep theirs, in the DNS too.
func TestATargetTakesNoNameOfAnotherNode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta", "gamma")
	e.Join(t, "alpha", "alpha")
	address := str(get(t, e, "alpha").Address)
	box := createNode(t, e, "box")
	e.Sync(t, "box", "beta", "gamma")
	if n := get(t, e, testkit.ID(1)); str(n.Name) != "alpha" || n.Target != "alpha" || get(t, e, "box").ID != box.ID {
		t.Errorf("%+v", n)
	}
	equal(t, names(t, e), []string{"alpha private " + address})
	if !strings.Contains(e.Log.String(), "a node keeps its name") {
		t.Error("it is not logged")
	}
	// Whoever wanted the name that is kept now does not get it either.
	e.Sync(t, "box", "alpha", "beta")
	equal(t, listed(t, e), []string{testkit.ID(1) + " alpha", testkit.ID(2) + " beta", box.ID + " box", testkit.ID(3) + " gamma"})
	// The name is free.
	rename(t, e, "box", "case")
	e.Sync(t, "box", "alpha", "beta")
	equal(t, listed(t, e), []string{testkit.ID(2) + " alpha", testkit.ID(3) + " beta", testkit.ID(1) + " box", box.ID + " case"})
	equal(t, names(t, e), []string{"box private " + address})
}

func TestANodeIsDeleted(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	token := e.Token(t, "beta")

	// A container.
	put(t, e, cid(1), request(1000, map[string]any{"volumes": []any{map[string]any{"name": "work", "path": "/work"}}}))
	refused := func(code string) string {
		t.Helper()
		_, _, body := e.Call(t, admin, "DELETE", entry("alpha"), nil)
		e.Refused(t, 409, code, admin, "DELETE", entry("alpha"), nil)
		return string(body)
	}
	if body := refused("has-containers"); !strings.Contains(body, cid(1)) {
		t.Error(body)
	}
	e.Refused(t, 409, "has-containers", admin, "DELETE", entry("alpha")+"?leaveBehind=true", nil)
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", nil)}
	alpha.volumes = []any{reportedVolume(cid(9), "left-of-before")}
	alpha.report(t)

	// Given up, but the machine has not said that it is gone, and has a volume that nobody asked for.
	e.Call(t, admin, "DELETE", containersPath+"/"+cid(1), nil)
	setAllotment(t, e, "alpha", "dev-qits-release")
	refused("has-allotments")
	e.Must(t, admin, "DELETE", nodesPath+"/alpha/allotments/dev-qits-release", nil, nil)
	if body := refused("has-leftovers"); !strings.Contains(body, "left-of-before") {
		t.Error(body)
	}
	e.Refused(t, 400, "invalid-request", admin, "DELETE", entry("alpha")+"?leaveBehind=perhaps", nil)
	var out struct {
		ID, Target          string
		Volumes, Containers []string
	}
	e.Must(t, admin, "DELETE", entry("alpha")+"?leaveBehind=true", nil, &out)
	if out.ID != testkit.ID(1) || out.Target != "alpha" || !slices.Contains(out.Volumes, "left-of-before") || !slices.Contains(out.Containers, cid(1)) {
		t.Errorf("%+v", out)
	}
	if n := count(t, e, "container"); n != 0 {
		t.Errorf("%d containers", n)
	}
	e.Refused(t, 401, "agent-refused", "", "GET", "/nodes/api/agent/peers", nil, alpha.headers(t)...)

	// Its target is still there, and does not bring it back. A new node may have the name.
	e.Sync(t, "alpha", "beta")
	equal(t, listed(t, e), []string{testkit.ID(2) + " beta"})
	e.Must(t, admin, "DELETE", entry("beta"), nil, nil)
	e.Refused(t, 403, "token-refused", "", "POST", "/join", join(token, "beta"))
	if n := createNode(t, e, "alpha"); n.ID == testkit.ID(1) || n.Address != nil {
		t.Errorf("%+v", n)
	}
	e.Sync(t, "alpha", "beta")
	if list := listed(t, e); len(list) != 1 {
		t.Errorf("%q", list)
	}
}

func setAllotment(t *testing.T, e *testkit.Env, node, service string) {
	t.Helper()
	e.Must(t, admin, "PUT", nodesPath+"/"+node+"/allotments/"+service, map[string]any{"percent": 40}, nil)
}

func TestTheLastManagerOfServicesIsNotDeleted(t *testing.T) {
	e, alpha := oneManager(t)
	putService(t, e, cid(1), 201, definition("one", nil))
	e.Refused(t, 409, "has-services", admin, "DELETE", entry("alpha")+"?leaveBehind=true", nil)
	// It is so too after it left the network: it could come back.
	e.Must(t, admin, "DELETE", nodesPath+"/alpha", nil, nil)
	e.Refused(t, 409, "has-services", admin, "DELETE", entry("alpha")+"?leaveBehind=true", nil)
	_ = alpha

	// Another manager can go on with them.
	e, _, _ = twoManagers(t)
	putService(t, e, cid(1), 201, definition("one", nil))
	e.Must(t, admin, "DELETE", entry("alpha")+"?leaveBehind=true", nil, nil)
	if s := viewService(t, e, cid(1)); s.Wanted != "running" {
		t.Errorf("%+v", s)
	}

	// Tasks run on it, whose service nobody here knows.
	e, alpha = oneManager(t)
	alpha.swarm.tasks = []any{map[string]any{"id": "c1", "task": "t1", "state": "running", "health": "none", "exitCode": nil, "outOfMemory": false}}
	alpha.report(t)
	e.Refused(t, 409, "has-services", admin, "DELETE", entry("alpha")+"?leaveBehind=true", nil)
	alpha.swarm.tasks = []any{}
	alpha.report(t)
	e.Must(t, admin, "DELETE", entry("alpha")+"?leaveBehind=true", nil, nil)
}

func TestWhoMayChangeTheList(t *testing.T) {
	e := testkit.Start(t)
	createNode(t, e, "box")
	for _, call := range []struct {
		method, path string
		body         any
	}{
		{"POST", nodesPath, map[string]any{"name": "box"}}, {"PUT", nodesPath + "/box/name", map[string]any{"name": "other"}}, {"DELETE", entry("box"), nil},
	} {
		for caller, want := range map[string]int{"": 401, "qits:agent": 403, "qits:user": 403} {
			if status, _, body := e.Call(t, caller, call.method, call.path, call.body); status != want {
				t.Errorf("%s %s by %q: %d %s", call.method, call.path, caller, status, body)
			}
		}
	}
	for _, role := range []string{"qits:admin-agent", "qits:desk-admin"} {
		e.Must(t, role, "PUT", nodesPath+"/box/name", map[string]any{"name": "box"}, nil)
	}
}

// Until the update is through, and after going back, a process from before this runs on this database. It deletes what has no target.
func TestAProcessFromBeforeDeletesNoNode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	withDocker(t, e, 1, "alpha", 4000)
	put(t, e, cid(1), request(1000, nil))
	tag, err := e.Pool.Exec(t.Context(), "DELETE FROM node WHERE id = $1", testkit.ID(1))
	if err != nil || tag.RowsAffected() != 0 {
		t.Errorf("%s, %v", tag, err)
	}
	get(t, e, "alpha")
	if n := count(t, e, "container"); n != 1 {
		t.Errorf("%d containers", n)
	}
}
