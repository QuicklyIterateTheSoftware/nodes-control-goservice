package server_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const subnetsPath = "/nodes/api/subnets"

type subnetUse struct {
	Kind, Subnet string
	Name         *string
	Nodes        []struct{ Target string }
}

type subnetConflict struct{ First, Second subnetUse }

func (c subnetConflict) String() string {
	side := func(u subnetUse) string {
		var targets []string
		for _, n := range u.Nodes {
			targets = append(targets, n.Target)
		}
		out := u.Kind + " " + u.Subnet
		if u.Name != nil {
			out += " " + *u.Name
		}
		return strings.TrimSpace(out + " " + strings.Join(targets, ","))
	}
	return side(c.First) + " | " + side(c.Second)
}

type swarmSwitch struct {
	ID, Subnet, State, RequestedBy string
	NetworkSize                    int
	Problem                        *string
	RequestedAt                    time.Time
	EndedAt                        *time.Time
}

type nodeSubnets struct {
	Node       struct{ ID, Target string }
	State      string
	ReportedAt *time.Time
	SwarmState *string
	Swarm      *struct {
		ID, Role    string
		Subnets     []string
		NetworkSize *int
	}
	Networks []struct {
		Name, Driver, Scope string
		Subnets             []string
	}
	LocalNetworks    []struct{ Interface, Subnet string }
	Setting          *struct{ Subnet, NetworkSize any }
	SettingConflicts []subnetConflict
	Switch           *swarmSwitch
}

type overview struct {
	Nodes     []nodeSubnets
	Conflicts []subnetConflict
	Suggested *struct {
		Subnet      string
		NetworkSize int
	}
}

func readSubnets(t *testing.T, e *testkit.Env) (out overview) {
	t.Helper()
	e.Must(t, "qits:agent", "GET", subnetsPath, nil, &out)
	return out
}

func subnetsOf(t *testing.T, e *testkit.Env, target string) nodeSubnets {
	t.Helper()
	for _, n := range readSubnets(t, e).Nodes {
		if n.Node.Target == target {
			return n
		}
	}
	t.Fatalf("no node %s", target)
	return nodeSubnets{}
}

func network(name, scope string, subnets ...string) any {
	return map[string]any{"name": name, "driver": "bridge", "scope": scope, "subnets": append([]string{}, subnets...)}
}

func lan(subnet string) any { return map[string]any{"interface": "eth0", "subnet": subnet} }

// uses are the subnets of a machine that is in no swarm.
func uses(more map[string]any) map[string]any {
	out := map[string]any{"swarmState": "inactive", "swarmRange": nil, "networks": []any{network("bridge", "local", "172.17.0.0/16"), network("host", "local")},
		"localNetworks": []any{lan("192.168.188.0/24")}, "newSwarm": nil}
	maps.Copy(out, more)
	return out
}

func rangeOf(size int, subnets ...string) any {
	return map[string]any{"subnets": subnets, "networkSize": size}
}

// subnetsKnown has a machine report that it uses nothing special.
func subnetsKnown(t *testing.T, e *testkit.Env, n int, name string) *machine {
	t.Helper()
	m := withDocker(t, e, n, name, 4000)
	m.uses(t, nil)
	return m
}

func (m *machine) uses(t *testing.T, more map[string]any) {
	t.Helper()
	m.subnets = uses(more)
	m.report(t)
}

// swarmed has a machine report the swarm that it manages.
func (m *machine) swarmed(t *testing.T, id string, subnet string, more map[string]any) {
	t.Helper()
	node := fmt.Sprintf("m%d", m.n)
	m.swarm = &member{id: id, node: node, role: "manager", nodes: []any{inSwarm(node, "manager")}, services: []any{}, unmanaged: []any{}, tasks: []any{}, names: []any{}}
	all := map[string]any{"swarmState": "active", "swarmRange": rangeOf(24, subnet)}
	maps.Copy(all, more)
	m.uses(t, all)
}

// twoNodes are alpha and beta, both in no swarm, and gamma has not joined.
func twoNodes(t *testing.T) (e *testkit.Env, alpha, beta *machine) {
	t.Helper()
	e = testkit.Start(t)
	e.Sync(t, "alpha", "beta", "gamma")
	return e, subnetsKnown(t, e, 1, "alpha"), subnetsKnown(t, e, 2, "beta")
}

func setSubnet(t *testing.T, e *testkit.Env, target, subnet string) (out nodeSubnets) {
	t.Helper()
	e.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/"+target+"/swarm-subnet", map[string]any{"subnet": subnet}, &out)
	return out
}

func swarmPath(target string) string { return "/nodes/api/nodes/" + target + "/swarm" }

func toSwarm(t *testing.T, e *testkit.Env, target string) (out nodeSubnets) {
	t.Helper()
	status, _, raw := e.Call(t, testkit.Admin, "POST", swarmPath(target), nil)
	if status != http.StatusAccepted {
		t.Fatalf("%d %s", status, raw)
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// noSwitch is a switch that is refused, with a message that has all of words. It is what is in conflicts.
func noSwitch(t *testing.T, e *testkit.Env, target, code string, words ...string) []subnetConflict {
	t.Helper()
	want := 409
	switch code {
	case "node-away":
		want = 503
	case "unknown-node":
		want = 404
	}
	status, _, raw := e.Call(t, testkit.Admin, "POST", swarmPath(target), nil)
	var p struct {
		Code, Message string
		Conflicts     []subnetConflict
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}
	if status != want || p.Code != code {
		t.Errorf("the switch of %s: %d %s, want %d %s", target, status, raw, want, code)
	}
	for _, w := range words {
		if !strings.Contains(p.Message, w) {
			t.Errorf("%q has no %q", p.Message, w)
		}
	}
	if (code == "subnet-conflict") != strings.Contains(string(raw), `"conflicts"`) {
		t.Errorf("conflicts in %s", raw)
	}
	return p.Conflicts
}

func noSetting(t *testing.T, e *testkit.Env, target string, status int, code string) {
	t.Helper()
	e.Refused(t, status, code, testkit.Admin, "PUT", "/nodes/api/nodes/"+target+"/swarm-subnet", map[string]any{"subnet": "172.16.128.0/20"})
}

func said(id, state string, problem any) map[string]any {
	return map[string]any{"newSwarm": map[string]any{"id": id, "state": state, "problem": problem}}
}

func (m *machine) newSwarm(t *testing.T) *struct {
	ID, Subnet  string
	NetworkSize int
} {
	t.Helper()
	var out struct {
		NewSwarm *struct {
			ID, Subnet  string
			NetworkSize int
		}
	}
	m.Must(t, "", "GET", wantedPath, nil, &out, m.headers(t)...)
	return out.NewSwarm
}

func cleanUp(t *testing.T, e *testkit.Env) {
	t.Helper()
	if err := e.Nodes.CleanUp(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestSubnetsOfTheNodes(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta", "gamma")
	alpha := subnetsKnown(t, e, 1, "alpha")
	at := e.Clock.Now()
	n := subnetsOf(t, e, "alpha")
	if n.State != "current" || !n.ReportedAt.Equal(at) || str(n.SwarmState) != "inactive" || n.Swarm != nil || len(n.Networks) != 2 || n.Networks[1].Subnets == nil ||
		n.Networks[0].Subnets[0] != "172.17.0.0/16" || n.LocalNetworks[0].Subnet != "192.168.188.0/24" || n.Setting != nil || n.SettingConflicts == nil || n.Switch != nil {
		t.Errorf("%+v", n)
	}
	for _, target := range []string{"beta", "gamma"} {
		if n := subnetsOf(t, e, target); n.State != "missing" || n.ReportedAt != nil || n.Networks == nil || n.LocalNetworks == nil {
			t.Errorf("%+v", n)
		}
	}

	// The same report counts as a new one, and a list that cannot be read stays.
	e.Clock.Add(40 * time.Second)
	alpha.report(t)
	at = e.Clock.Now()
	if n := subnetsOf(t, e, "alpha"); n.State != "current" || !n.ReportedAt.Equal(at) {
		t.Errorf("%+v", n)
	}
	for what, more := range map[string]map[string]any{
		"networks":      {"networks": nil, "localNetworks": []any{lan("192.168.1.0/24")}},
		"localNetworks": {"localNetworks": nil},
		"state":         {"swarmState": nil},
		"all":           {"swarmState": nil, "networks": nil, "localNetworks": nil},
	} {
		alpha.uses(t, nil)
		e.Clock.Add(10 * time.Second)
		before := e.Clock.Now().Add(-10 * time.Second)
		alpha.uses(t, more)
		e.Clock.Add(10 * time.Second)
		alpha.report(t)
		n := subnetsOf(t, e, "alpha")
		if n.State != "out-of-date" || !n.ReportedAt.Equal(before) || len(n.Networks) != 2 || len(n.LocalNetworks) != 1 || str(n.SwarmState) != "inactive" {
			t.Errorf("%s: %+v", what, n)
		}
	}

	docker := alpha.docker
	alpha.docker = nil // also what comes with a silent Docker is taken over
	alpha.uses(t, map[string]any{"swarmState": nil, "networks": nil, "localNetworks": []any{lan("192.168.7.0/24")}})
	if n := subnetsOf(t, e, "alpha"); n.State != "out-of-date" || len(n.Networks) != 2 || n.LocalNetworks[0].Subnet != "192.168.7.0/24" {
		t.Errorf("%+v", n)
	}
	alpha.uses(t, map[string]any{"swarmState": nil, "networks": []any{}})
	if n := subnetsOf(t, e, "alpha"); n.State != "current" || len(n.Networks) != 0 || n.SwarmState != nil {
		t.Errorf("a machine without Docker: %+v", n)
	}
	alpha.docker = docker
	alpha.uses(t, map[string]any{"swarmState": "active"})
	if n := subnetsOf(t, e, "alpha"); n.State != "out-of-date" {
		t.Errorf("an active node without a range: %+v", n)
	}

	alpha.uses(t, nil)
	e.Clock.Add(61 * time.Second)
	if n := subnetsOf(t, e, "alpha"); n.State != "out-of-date" || len(n.Networks) != 2 {
		t.Errorf("%+v", n)
	}
	alpha.subnets = nil
	alpha.report(t)
	if n := subnetsOf(t, e, "alpha"); n.State != "missing" || len(n.Networks) != 0 {
		t.Errorf("an agent from before: %+v", n)
	}
	alpha.uses(t, nil)
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha", nil, nil)
	if n := subnetsOf(t, e, "alpha"); n.State != "missing" || len(n.LocalNetworks) != 0 {
		t.Errorf("a removed node: %+v", n)
	}
}

func TestAReportOfWrongSubnets(t *testing.T) {
	e, alpha, _ := twoNodes(t)
	many := func(n int, one any) (out []any) { return slices.Repeat([]any{one}, n) }
	for _, more := range []map[string]any{
		{"networks": many(1001, network("a", "local"))},
		{"networks": []any{network("a", "local", slices.Repeat([]string{"10.0.0.0/8"}, 33)...)}},
		{"networks": []any{network("a", "local", "10.0.0.0")}},
		{"networks": []any{network("", "local")}},
		{"localNetworks": many(257, lan("10.0.0.0/8"))},
		{"localNetworks": []any{lan("home")}},
		{"swarmRange": rangeOf(24)},
		{"swarmRange": rangeOf(24, slices.Repeat([]string{"10.0.0.0/8"}, 17)...)},
		{"swarmRange": rangeOf(33, "10.0.0.0/8")},
		said("x", "requested", nil),
	} {
		alpha.subnets = uses(more)
		e.Refused(t, 400, "invalid-request", "", "PUT", wantedPath, alpha.body(), alpha.headers(t)...)
	}
}

func TestTheRangeOfASwarm(t *testing.T) {
	e, alpha, beta := twoNodes(t)
	alpha.swarmed(t, "s1", "10.0.0.0/8", nil)
	alpha.swarm.nodes = append(alpha.swarm.nodes, inSwarm("m2", "worker"))
	alpha.report(t)
	beta.swarm = &member{id: "s1", node: "m2", role: "worker", names: []any{}, tasks: []any{}}
	beta.uses(t, map[string]any{"swarmState": "active"})
	for target, role := range map[string]string{"alpha": "manager", "beta": "worker"} {
		n := subnetsOf(t, e, target)
		if n.State != "current" || n.Swarm == nil || n.Swarm.ID != "s1" || n.Swarm.Role != role || fmt.Sprint(n.Swarm.Subnets) != "[10.0.0.0/8]" || *n.Swarm.NetworkSize != 24 {
			t.Errorf("%+v", n)
		}
		noSwitch(t, e, target, "in-swarm", target, role)
		noSetting(t, e, target, 409, "in-swarm")
	}

	// The range stays while the manager is away or knows it not, and the last known role too.
	alpha.swarm.silent = true
	alpha.uses(t, map[string]any{"swarmState": "active"})
	if n := subnetsOf(t, e, "beta"); n.Swarm == nil || len(n.Swarm.Subnets) != 1 {
		t.Errorf("%+v", n)
	}
	for _, m := range []*machine{alpha, beta} {
		m.docker, m.swarm = nil, nil
		m.uses(t, map[string]any{"swarmState": nil, "networks": nil})
	}
	e.Clock.Add(time.Hour)
	cleanUp(t, e)
	for _, target := range []string{"alpha", "beta"} {
		if n := subnetsOf(t, e, target); n.State != "out-of-date" || n.Swarm == nil || len(n.Swarm.Subnets) != 1 {
			t.Errorf("%+v", n)
		}
		noSwitch(t, e, target, "in-swarm")
	}

	// A new join of the only manager: another machine may be there.
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/beta", nil, nil)
	e.Join(t, "alpha", "alpha")
	if o := readSubnets(t, e); o.Nodes[0].Swarm != nil || o.Nodes[0].State != "missing" {
		t.Errorf("%+v", o)
	}
}

func TestAMemberWithoutANameOfItsSwarmIsInOne(t *testing.T) {
	for _, role := range []string{"manager", "worker"} {
		e, alpha, _ := twoNodes(t)
		setSubnet(t, e, "alpha", "172.16.0.0/20")
		alpha.docker = map[string]any{"version": "29.1", "swarm": role, "kvm": false, "architecture": "amd64"} // as an agent from before says it
		alpha.subnets = nil
		alpha.report(t)
		noSwitch(t, e, "alpha", "in-swarm", role)
		alpha.docker = nil
		alpha.report(t)
		alpha.uses(t, map[string]any{"swarmState": nil, "networks": []any{}})
		noSwitch(t, e, "alpha", "in-swarm", role)
		noSetting(t, e, "alpha", 409, "in-swarm")
		e.Clock.Add(time.Hour)
		noSwitch(t, e, "alpha", "in-swarm", role)
	}
}

func TestConflictsBetweenNodes(t *testing.T) {
	e, alpha, beta := twoNodes(t)
	alpha.swarmed(t, "s1", "10.0.0.0/8", map[string]any{"networks": []any{network("bridge", "local", "172.17.0.0/16"), network("qits-private", "swarm", "10.231.0.0/20")}})
	want := func(what string, want ...string) {
		t.Helper()
		var got []string
		for _, c := range readSubnets(t, e).Conflicts {
			got = append(got, c.String())
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, want %q", what, got, want)
		}
	}
	want("docker0 on both")
	beta.swarmed(t, "s2", "10.0.0.0/8", nil)
	want("two default ranges", "swarm 10.0.0.0/8 s1 alpha | swarm 10.0.0.0/8 s2 beta")
	e.Clock.Add(time.Hour)
	want("last known values", "swarm 10.0.0.0/8 s1 alpha | swarm 10.0.0.0/8 s2 beta")
	beta.swarmed(t, "s2", "100.64.0.0/10", nil)
	want("a VPN", "swarm 100.64.0.0/10 s2 beta | vpn 100.99.0.0/24 devices", "swarm 100.64.0.0/10 s2 beta | vpn 100.97.0.0/24 nodes", "swarm 100.64.0.0/10 s2 beta | vpn 100.96.0.0/24 qits-network-access")
	if s := readSubnets(t, e).Suggested; s == nil || s.Subnet != "172.16.0.0/20" || s.NetworkSize != 24 {
		t.Errorf("%+v", s)
	}
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/beta", nil, nil)
	want("a node that is gone for good")
}

func TestTheSetting(t *testing.T) {
	e, alpha, _ := twoNodes(t)
	path := "/nodes/api/nodes/alpha/swarm-subnet"
	for _, body := range []any{"{", `{}`, `{"subnet":"172.16.0.1/20"}`, `{"subnet":"8.8.8.0/24"}`, `{"subnet":"172.16.0.0/20","networkSize":20}`, `{"subnet":"172.16.0.0/20","networkSize":30}`} {
		e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", path, body)
	}
	e.Refused(t, 404, "unknown-node", testkit.Admin, "PUT", "/nodes/api/nodes/nowhere/swarm-subnet", `{"subnet":"172.16.0.0/20"}`)
	if status, _, _ := e.Call(t, "qits:agent", "PUT", path, `{"subnet":"172.16.0.0/20"}`); status != 403 {
		t.Errorf("a reader: %d", status)
	}

	e.Quiet(t)
	if n := setSubnet(t, e, "alpha", "172.17.0.0/20"); n.Setting.Subnet != "172.17.0.0/20" || n.Setting.NetworkSize != 24.0 ||
		fmt.Sprint(n.SettingConflicts) != "[setting 172.17.0.0/20 alpha | network 172.17.0.0/16 bridge alpha setting 172.17.0.0/20 alpha | network 172.17.0.0/16 bridge beta]" {
		t.Errorf("%+v", n)
	}
	if got := told(t, e); fmt.Sprint(got) != "[1 settings]" {
		t.Errorf("told %q", got)
	}
	if o := readSubnets(t, e); len(o.Conflicts) != 0 {
		t.Errorf("a setting is no range of a swarm: %v", o.Conflicts)
	}
	if n := setSubnet(t, e, "gamma", "172.16.0.0/20"); n.State != "missing" || n.Setting == nil {
		t.Errorf("one that has not joined: %+v", n)
	}
	if s := readSubnets(t, e).Suggested; s.Subnet != "172.16.16.0/20" {
		t.Errorf("a setting of another node: %+v", s)
	}
	// It is the machine's, and is of no use in a swarm.
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha", nil, nil)
	if n := subnetsOf(t, e, "alpha"); n.Setting == nil {
		t.Errorf("%+v", n)
	}
	e.Join(t, "alpha", "alpha")
	alpha.swarmed(t, "s1", "10.0.0.0/8", nil)
	if n := subnetsOf(t, e, "alpha"); n.Setting == nil || n.SettingConflicts == nil || len(n.SettingConflicts) != 0 {
		t.Errorf("%+v", n)
	}
	for _, state := range []string{"pending", "error", "locked", "active", "new"} {
		alpha.swarm = nil
		alpha.uses(t, map[string]any{"swarmState": state})
		noSetting(t, e, "alpha", 409, "in-swarm")
		noSwitch(t, e, "alpha", "in-swarm", state)
	}
}

func TestASwitchFromItsRequestToItsEnd(t *testing.T) {
	e, alpha, beta := twoNodes(t)
	setSubnet(t, e, "alpha", "172.16.0.0/20")
	if alpha.newSwarm(t) != nil {
		t.Fatal("a setting is no request")
	}
	e.Quiet(t)
	revision := workload(t, e)
	s := toSwarm(t, e, "alpha").Switch
	if s == nil || s.State != "requested" || s.Subnet != "172.16.0.0/20" || s.NetworkSize != 24 || s.RequestedBy != testkit.Admin || s.EndedAt != nil || workload(t, e) == revision {
		t.Fatalf("%+v", s)
	}
	if got := told(t, e); fmt.Sprint(got) != "[1 settings]" {
		t.Errorf("told %q", got)
	}
	if w := alpha.newSwarm(t); w == nil || w.ID != s.ID || w.Subnet != "172.16.0.0/20" || w.NetworkSize != 24 {
		t.Fatalf("%+v", w)
	}
	if beta.newSwarm(t) != nil {
		t.Error("beta gets the switch of alpha")
	}
	noSwitch(t, e, "alpha", "switch-running", "alpha", "172.16.0.0/20")
	noSetting(t, e, "alpha", 409, "switch-running")

	alpha.uses(t, said(cid(9), "failed", "of another request"))
	if s := subnetsOf(t, e, "alpha").Switch; s.State != "requested" {
		t.Errorf("%+v", s)
	}
	alpha.uses(t, said(s.ID, "running", nil))
	if s := subnetsOf(t, e, "alpha").Switch; s.State != "running" || s.EndedAt != nil {
		t.Errorf("%+v", s)
	}
	if got := rest(t, e, 5*time.Second); fmt.Sprint(got) != "[1 report]" {
		t.Errorf("told %q", got)
	}
	if alpha.newSwarm(t) == nil {
		t.Error("it is running")
	}
	noSwitch(t, e, "alpha", "switch-running")

	// Done, and the role comes later.
	alpha.uses(t, said(s.ID, "done", nil))
	if s := subnetsOf(t, e, "alpha").Switch; s.State != "done" || s.EndedAt == nil || s.Problem != nil {
		t.Errorf("%+v", s)
	}
	if alpha.newSwarm(t) != nil {
		t.Error("it is done")
	}
	noSwitch(t, e, "alpha", "in-swarm")
	noSetting(t, e, "alpha", 409, "in-swarm")
	setSubnet(t, e, "beta", "172.16.0.0/16")
	if c := noSwitch(t, e, "beta", "subnet-conflict", "172.16.0.0/16", "172.16.0.0/20", "alpha", "beta"); len(c) != 1 || c[0].Second.Kind != "new-swarm" {
		t.Errorf("%v", c)
	}

	alpha.swarmed(t, "s1", "172.16.0.0/20", said(s.ID, "done", nil))
	n := subnetsOf(t, e, "alpha")
	if n.Swarm == nil || n.Swarm.Subnets[0] != "172.16.0.0/20" || n.Switch.State != "done" || len(n.SettingConflicts) != 0 {
		t.Errorf("%+v", n)
	}
	if o := readSubnets(t, e); len(o.Conflicts) != 0 {
		t.Errorf("the switch and its swarm conflict: %v", o.Conflicts)
	}
	if c := noSwitch(t, e, "beta", "subnet-conflict", "the swarm of alpha"); len(c) != 1 || c[0].Second.Kind != "swarm" {
		t.Errorf("%v", c)
	}

	// Long after, somebody has it leave the swarm by hand.
	e.Clock.Add(time.Hour)
	alpha.swarm = nil
	beta.report(t)
	alpha.uses(t, said(s.ID, "done", nil))
	if again := toSwarm(t, e, "alpha").Switch; again.ID == s.ID || again.State != "requested" {
		t.Errorf("%+v", again)
	}
	for _, line := range []string{"a node is to be switched", "the switch of a node to a swarm of its own has ended"} {
		if !strings.Contains(e.Log.String(), line) {
			t.Errorf("no log %q", line)
		}
	}
}

func TestASwitchThatFails(t *testing.T) {
	e, alpha, beta := twoNodes(t)
	setSubnet(t, e, "alpha", "172.16.0.0/20")
	first := toSwarm(t, e, "alpha").Switch.ID
	alpha.uses(t, said(first, "failed", "no\nmodule"))
	s := subnetsOf(t, e, "alpha").Switch
	if s.State != "failed" || str(s.Problem) != "no module" || s.EndedAt == nil || alpha.newSwarm(t) != nil {
		t.Errorf("%+v", s)
	}
	second := toSwarm(t, e, "alpha").Switch
	if second.ID == first || second.State != "requested" || second.Problem != nil || second.EndedAt != nil {
		t.Errorf("%+v", second)
	}
	// The agent still reports the first one, also after its restart.
	alpha.report(t)
	alpha.uses(t, map[string]any{"localNetworks": []any{}, "newSwarm": said(first, "failed", "no module")["newSwarm"]})
	if s := subnetsOf(t, e, "alpha").Switch; s.State != "requested" {
		t.Errorf("%+v", s)
	}

	calls := func(d time.Duration) {
		for range int(d / (30 * time.Second)) {
			e.Clock.Add(30 * time.Second)
			alpha.report(t)
			beta.report(t)
			cleanUp(t, e)
		}
	}
	calls(3 * time.Minute)
	if s := subnetsOf(t, e, "alpha").Switch; s.State != "requested" {
		t.Errorf("%+v", s)
	}
	calls(30 * time.Second)
	if s := subnetsOf(t, e, "alpha").Switch; s.State != "failed" || str(s.Problem) != "the agent of the node did not take it up" || alpha.newSwarm(t) != nil {
		t.Errorf("%+v", s)
	}
	alpha.uses(t, said(second.ID, "running", nil))
	if s := subnetsOf(t, e, "alpha").Switch; s.State != "failed" {
		t.Errorf("%+v", s)
	}
	alpha.uses(t, said(second.ID, "failed", "Docker said no"))
	if s := subnetsOf(t, e, "alpha").Switch; s.State != "failed" || str(s.Problem) != "Docker said no" {
		t.Errorf("%+v", s)
	}

	third := toSwarm(t, e, "alpha").Switch.ID
	calls(2 * time.Minute)
	alpha.uses(t, said(third, "running", nil))
	calls(10 * time.Minute)
	if s := subnetsOf(t, e, "alpha").Switch; s.State != "running" {
		t.Errorf("%+v", s)
	}
	calls(30 * time.Second)
	if s := subnetsOf(t, e, "alpha").Switch; s.State != "failed" || s.Problem == nil {
		t.Errorf("%+v", s)
	}
	alpha.uses(t, said(third, "done", nil)) // the agent knows better
	if s := subnetsOf(t, e, "alpha").Switch; s.State != "done" || s.Problem != nil {
		t.Errorf("%+v", s)
	}
	alpha.uses(t, said(third, "failed", "after all"))
	if s := subnetsOf(t, e, "alpha").Switch; s.State != "done" {
		t.Errorf("%+v", s)
	}
}

func TestARemovalEndsASwitch(t *testing.T) {
	for what, do := range map[string]func(*testkit.Env){
		"a removal":  func(e *testkit.Env) { e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha", nil, nil) },
		"a new join": func(e *testkit.Env) { e.Join(t, "alpha", "another") },
	} {
		e, _, _ := twoNodes(t)
		setSubnet(t, e, "alpha", "172.16.0.0/20")
		toSwarm(t, e, "alpha")
		do(e)
		n := subnetsOf(t, e, "alpha")
		if n.State != "missing" || n.Setting == nil || n.Switch.State != "failed" || n.Switch.Problem == nil || n.Switch.EndedAt == nil {
			t.Errorf("%s: %+v %+v", what, n, n.Switch)
		}
		setSubnet(t, e, "beta", "172.16.0.0/20")
	}
	// Its target is deleted.
	e, _, _ := twoNodes(t)
	setSubnet(t, e, "alpha", "172.16.0.0/20")
	toSwarm(t, e, "alpha")
	if err := e.Nodes.TargetDeleted(t.Context(), testkit.ID(1)); err != nil {
		t.Fatal(err)
	}
}

func TestASwitchIsRefusedWhenInDoubt(t *testing.T) {
	e, alpha, beta := twoNodes(t)
	noSwitch(t, e, "nowhere", "unknown-node")
	noSwitch(t, e, "alpha", "no-subnet", "alpha")
	noSwitch(t, e, "gamma", "no-subnet")
	setSubnet(t, e, "alpha", "172.16.0.0/20")
	setSubnet(t, e, "gamma", "172.16.0.0/20")
	noSwitch(t, e, "gamma", "node-away", "gamma")

	docker := alpha.docker
	alpha.docker = nil
	alpha.uses(t, map[string]any{"swarmState": nil, "networks": nil})
	noSwitch(t, e, "alpha", "no-docker", "alpha")
	alpha.uses(t, map[string]any{"swarmState": nil, "networks": []any{}})
	noSwitch(t, e, "alpha", "no-docker")
	alpha.docker = docker
	alpha.uses(t, map[string]any{"networks": nil})
	noSwitch(t, e, "alpha", "subnets-unknown", "alpha")
	alpha.uses(t, nil)

	// The other node.
	for _, more := range []map[string]any{{"networks": nil}, {"localNetworks": nil}, {"swarmState": nil}, {"swarmState": "active"}} {
		beta.uses(t, more)
		noSwitch(t, e, "alpha", "subnets-unknown", "beta")
	}
	beta.uses(t, map[string]any{"swarmState": "locked"})
	noSwitch(t, e, "alpha", "subnets-unknown", "beta", "locked")
	beta.docker = nil
	beta.uses(t, map[string]any{"swarmState": nil, "networks": nil})
	noSwitch(t, e, "alpha", "subnets-unknown", "beta (its Docker does not answer)")
	beta.docker = docker
	beta.subnets = nil
	beta.report(t)
	noSwitch(t, e, "alpha", "subnets-unknown", "beta (its agent is from before this")
	beta.uses(t, nil)
	e.Clock.Add(61 * time.Second)
	noSwitch(t, e, "alpha", "node-away", "alpha")
	alpha.report(t)
	noSwitch(t, e, "alpha", "subnets-unknown", "beta (its agent has not called since")
	e.Join(t, "gamma", "gamma")
	noSwitch(t, e, "alpha", "subnets-unknown", "beta", "gamma (it has not reported them")
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/beta", nil, nil)
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/gamma", nil, nil)
	if status, _, _ := e.Call(t, "qits:agent", "POST", swarmPath("alpha"), nil); status != 403 {
		t.Errorf("a reader: %d", status)
	}
	toSwarm(t, e, "alpha") // the nodes that are gone for good do not matter
}

func TestThePlatformsMachineKeepsItsSwarm(t *testing.T) {
	e, _, _ := twoNodes(t)
	setSubnet(t, e, "alpha", "172.16.0.0/20")
	e.Must(t, "runner "+testkit.ID(1), "POST", "/nodes/api/nodes/"+testkit.ID(1)+"/agent-update", map[string]any{
		"platform": "linux-amd64", "installed": testkit.Build(testkit.AgentVersion), "platformHost": true, "failed": nil}, nil)
	noSwitch(t, e, "alpha", "platform-host", "alpha") // although it reports that it is in no swarm
	e.Clock.Add(time.Hour)
	noSwitch(t, e, "alpha", "platform-host")
}

func TestASwitchWithAConflict(t *testing.T) {
	e, alpha, beta := twoNodes(t)
	for _, c := range []struct {
		what, subnet string
		do           func()
		want         string
	}{
		{"its own bridge", "172.17.0.0/20", func() { beta.uses(t, map[string]any{"networks": []any{}}) }, "setting 172.17.0.0/20 alpha | network 172.17.0.0/16 bridge alpha"},
		{"the bridge of another node", "172.18.0.0/20", func() { beta.uses(t, map[string]any{"networks": []any{network("app", "local", "172.18.1.0/24")}}) },
			"setting 172.18.0.0/20 alpha | network 172.18.1.0/24 app beta"},
		{"its own local network", "192.168.0.0/16", func() { beta.uses(t, map[string]any{"localNetworks": []any{}}) }, "setting 192.168.0.0/16 alpha | local-network 192.168.188.0/24 eth0 alpha"},
		{"that of another node", "192.168.4.0/22", func() { beta.uses(t, map[string]any{"localNetworks": []any{lan("192.168.4.0/24")}}) }, "setting 192.168.4.0/22 alpha | local-network 192.168.4.0/24 eth0 beta"},
		{"this VPN", "100.97.0.0/20", func() {}, "setting 100.97.0.0/20 alpha | vpn 100.97.0.0/24 nodes"},
		{"the VPN from before", "100.96.0.0/20", func() {}, "setting 100.96.0.0/20 alpha | vpn 100.96.0.0/24 qits-network-access"},
		{"the default range of a swarm", "10.231.0.0/20", func() { beta.swarmed(t, "s1", "10.0.0.0/8", nil) }, "setting 10.231.0.0/20 alpha | swarm 10.0.0.0/8 s1 beta"},
	} {
		c.do()
		setSubnet(t, e, "alpha", c.subnet)
		if got := fmt.Sprint(noSwitch(t, e, "alpha", "subnet-conflict", c.subnet, "alpha")); got != "["+c.want+"]" {
			t.Errorf("%s: %s, want %s", c.what, got, c.want)
		}
	}
	if alpha.newSwarm(t) != nil || count(t, e, "swarm_switch") != 0 {
		t.Error("a refused switch is stored")
	}

	// A long list is cut in the message only.
	var all []any
	for i := range 9 {
		all = append(all, network(fmt.Sprint("n", i), "local", fmt.Sprintf("172.20.%d.0/24", i)))
	}
	beta.swarm = nil
	beta.uses(t, map[string]any{"networks": all})
	setSubnet(t, e, "alpha", "172.20.0.0/20")
	if c := noSwitch(t, e, "alpha", "subnet-conflict", "the Docker network n4 of beta", "and 4 more"); len(c) != 9 {
		t.Errorf("%v", c)
	}
}

func TestOfTwoSwitchesAtOnceOneIsRefused(t *testing.T) {
	for range 5 {
		e, _, _ := twoNodes(t)
		setSubnet(t, e, "alpha", "172.16.0.0/20")
		setSubnet(t, e, "beta", "172.16.8.0/21")
		second := nodes.New(&nodes.Nodes{Pool: e.Pool, Targets: e.System, Network: nodes.Default, Domain: testkit.Domain, Now: e.Clock.Now, Random: e.Random,
			Log: e.Nodes.Log, Announce: e.Nodes.Announce, Changed: e.Nodes.Changed})
		done := make(chan error)
		go func() { _, err := e.Nodes.SwitchToSwarm(t.Context(), "alpha", "a"); done <- err }()
		go func() { _, err := second.SwitchToSwarm(t.Context(), "beta", "b"); done <- err }()
		var refused []string
		for range 2 {
			if err := <-done; err != nil {
				refused = append(refused, err.Error())
			}
		}
		if len(refused) != 1 || !strings.Contains(refused[0], "conflicts with") || count(t, e, "swarm_switch") != 1 {
			t.Errorf("%q", refused)
		}
	}
	// Two that have nothing to do with each other both pass.
	e, _, _ := twoNodes(t)
	setSubnet(t, e, "alpha", "172.16.0.0/20")
	setSubnet(t, e, "beta", "172.16.16.0/20")
	toSwarm(t, e, "alpha")
	toSwarm(t, e, "beta")
}

func TestWhatIsToldOfSubnets(t *testing.T) {
	e, alpha, beta := twoNodes(t)
	step := func(what string, do func(), want string) {
		t.Helper()
		e.Quiet(t)
		do()
		if got := fmt.Sprint(rest(t, e, time.Second)); got != want {
			t.Errorf("%s: %s, want %s", what, got, want)
		}
	}
	step("the same again", func() { alpha.report(t) }, "[]")
	step("another container", func() { alpha.containers = []any{reported(cid(1), 1, "running", nil)}; alpha.report(t) }, "[]")
	step("another network", func() { alpha.uses(t, map[string]any{"networks": []any{}}) }, "[1 report]")
	step("a list that cannot be read", func() { alpha.uses(t, map[string]any{"networks": nil}) }, "[1 report]")
	step("still not", func() { alpha.uses(t, map[string]any{"networks": nil, "swarmState": nil}) }, "[]")
	alpha.swarmed(t, "s1", "10.0.0.0/8", nil)
	alpha.swarm.nodes = append(alpha.swarm.nodes, inSwarm("m2", "worker"))
	alpha.report(t)
	beta.swarm = &member{id: "s1", node: "m2", role: "worker", names: []any{}, tasks: []any{}}
	beta.uses(t, map[string]any{"swarmState": "active"})
	e.Exec(t, "UPDATE swarm SET subnets = NULL, network_size = NULL") // as before the first new agent
	step("the range", func() {
		alpha.swarm.nodes = slices.Clone(alpha.swarm.nodes)
		alpha.containers = []any{}
		alpha.report(t)
	}, "[1 report; 2 report]")
	step("the same range", func() { alpha.containers = []any{reported(cid(1), 1, "running", nil)}; alpha.report(t) }, "[]")
}

func TestTheWaitingAgentGetsTheSwitchAtOnce(t *testing.T) {
	e, alpha, _ := twoNodes(t)
	setSubnet(t, e, "alpha", "172.16.0.0/20")
	_, header, _ := e.Call(t, "", "GET", wantedPath, nil, alpha.headers(t)...)
	waiting := alpha.headers(t, "If-None-Match", header.Get("ETag"), "Prefer", "wait=50")
	type answer struct {
		status int
		body   string
	}
	got := make(chan answer, 1)
	go func() {
		status, _, raw := e.Call(t, "", "GET", wantedPath, nil, waiting...)
		got <- answer{status, string(raw)}
	}()
	time.Sleep(100 * time.Millisecond) // it waits, or comes right after: both have to get it
	id := toSwarm(t, e, "alpha").Switch.ID
	select {
	case a := <-got:
		if a.status != 200 || !strings.Contains(a.body, id) {
			t.Errorf("%+v", a)
		}
	case <-time.After(10 * time.Second):
		t.Error("the agent still waits")
	}
}

func TestAReturningAgentCallingWantedBeforeReporting(t *testing.T) {
	e, alpha, beta := twoNodes(t)
	setSubnet(t, e, "alpha", "172.16.0.0/20")

	e.Clock.Add(61 * time.Second)
	alpha.report(t)
	beta.Must(t, "", "GET", wantedPath, nil, nil, beta.headers(t)...)
	if n := subnetsOf(t, e, "beta"); n.State != "out-of-date" {
		t.Errorf("beta after wanted without report: %+v", n)
	}
	noSwitch(t, e, "alpha", "subnets-unknown", "beta (its agent has not reported since")

	beta.uses(t, nil)
	if n := subnetsOf(t, e, "beta"); n.State != "current" {
		t.Errorf("beta after complete report: %+v", n)
	}
	toSwarm(t, e, "alpha")
}
