package server_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const (
	appsNet   = "10.231.0.0/20"
	appsCheck = "10.231.7.33:443"
)

type restrictedPort struct {
	Port  int
	Nodes []struct{ Target string }
}

type ownRestrictedPort struct {
	Port  int
	Nodes []string
}

type share struct {
	Node            struct{ Target string }
	Network, Subnet string
	Ports           []int
	RestrictedPorts []restrictedPort
	Dns, State      *string
	UploadLimit     *uploadLimit
	Services        *int
	Check, Problem  *string
	Uses            []struct {
		Node           struct{ Target string }
		Setting, Trial string
		Seconds        int
		RequestedBy    string
		State, Problem *string
		StateSince     *time.Time
	}
	Conflicts []subnetConflict
}

type wantedShare struct {
	Network, Subnet string
	Ports           []int
	RestrictedPorts []int
	Dns             *string
}

type ownShare struct {
	Network, Subnet string
	Ports           []int
	RestrictedPorts []ownRestrictedPort
	Dns             *string
	Users           []string
	UploadLimit     *uploadLimit
}

type uploadLimit struct {
	Mbit  int
	Until *time.Time
}

type peersWithShares struct {
	Revision int64
	Self     struct {
		Shares []ownShare
		Uses   []struct {
			Subnet, State, ID string
			Seconds           int
		}
	}
	Peers []struct {
		ID       string
		Revision int64
		Shares   []struct {
			Subnet string
			Check  *string
		}
	}
}

// sharing are alpha, which manages a swarm with the network apps, beta and gamma, all joined. Nothing is shared yet.
func sharing(t *testing.T) (e *testkit.Env, alpha, beta, gamma *machine) {
	t.Helper()
	e = testkit.Start(t)
	e.Sync(t, "alpha", "beta", "gamma")
	alpha, beta, gamma = subnetsKnown(t, e, 1, "alpha"), subnetsKnown(t, e, 2, "beta"), subnetsKnown(t, e, 3, "gamma")
	alpha.swarmed(t, "s1", "10.0.0.0/8", map[string]any{"networks": []any{network("bridge", "local", "172.17.0.0/16"), network("apps", "swarm", appsNet), network("alone", "local", "172.30.0.0/16")}})
	return e, alpha, beta, gamma
}

func sharePath(target string) string       { return "/nodes/api/nodes/" + target + "/share" }
func usePath(target, sharer string) string { return "/nodes/api/nodes/" + target + "/shares/" + sharer }
func apps(more map[string]any) map[string]any {
	out := map[string]any{"network": "apps", "subnet": appsNet}
	for k, v := range more {
		out[k] = v
	}
	return out
}

func putShare(t *testing.T, e *testkit.Env, more map[string]any) (out share) {
	t.Helper()
	e.Must(t, testkit.Admin, "PUT", sharePath("alpha"), apps(more), &out)
	return out
}

func use(t *testing.T, e *testkit.Env, target, state string) (out share) {
	t.Helper()
	e.Must(t, testkit.Admin, "PUT", usePath(target, "alpha"), map[string]any{"state": state}, &out)
	return out
}

func listShares(t *testing.T, e *testkit.Env) []share {
	t.Helper()
	var out struct{ Shares []share }
	e.Must(t, "qits:agent", "GET", "/nodes/api/shares", nil, &out)
	return out.Shares
}

func (m *machine) peers(t *testing.T) (out peersWithShares, raw string) {
	t.Helper()
	status, _, body := m.Call(t, "", "GET", "/nodes/api/agent/peers", nil, m.headers(t)...)
	if err := json.Unmarshal(body, &out); status != 200 || err != nil {
		t.Fatal(status, err)
	}
	return out, string(body)
}

// tells has the first process of a machine report, with more beside what every report has.
func (m *machine) tells(t *testing.T, more map[string]any) {
	t.Helper()
	body := testkit.ReportBody(27812, []string{"192.168.1.20"})
	for k, v := range more {
		body[k] = v
	}
	m.Must(t, "", "PUT", "/nodes/api/agent/report", body, nil, m.headers(t)...)
}

func using(id, state string, problem any) map[string]any {
	return map[string]any{"uses": []any{map[string]any{"subnet": appsNet, "id": id, "state": state, "problem": problem}}}
}

func shared(state string, check, problem any) map[string]any {
	return map[string]any{"shares": []any{map[string]any{"subnet": appsNet, "state": state, "services": 4, "check": check, "problem": problem}}}
}

// Without a setting both lists are what they were before there were shares, to the byte.
func TestWithoutASettingNothingIsShared(t *testing.T) {
	e, alpha, beta, _ := sharing(t)
	alpha.tells(t, shared("working", appsCheck, nil)) // nobody asked
	beta.tells(t, using(testkit.ID(9), "on", nil))
	if got := listShares(t, e); got == nil || len(got) != 0 {
		t.Errorf("%+v", got)
	}
	for _, m := range []*machine{alpha, beta} {
		_, peers := m.peers(t)
		_, _, wanted := m.Call(t, "", "GET", wantedPath, nil, m.headers(t)...)
		for _, raw := range []string{peers, string(wanted)} {
			if strings.Contains(raw, "share") && !strings.Contains(raw, "sharedVolumes") || strings.Contains(raw, "uses") {
				t.Errorf("%s", raw)
			}
		}
	}
}

func TestAShareReachesTheListsAndNobodyUsesIt(t *testing.T) {
	e, alpha, beta, _ := sharing(t)
	before, _ := beta.peers(t)
	s := putShare(t, e, nil)
	if s.Node.Target != "alpha" || s.Network != "apps" || s.Subnet != appsNet || !slices.Equal(s.Ports, []int{443}) || s.Dns != nil || s.State != nil || s.Uses == nil || s.Conflicts == nil {
		t.Errorf("%+v", s)
	}
	putShare(t, e, map[string]any{"ports": []int{8443, 443, 443}, "dns": "dns-of-apps:5300"})
	want := wantedShare{Network: "apps", Subnet: appsNet, Ports: []int{443, 8443}}
	check := func(what string, got ...wantedShare) {
		if len(got) != 1 || str(got[0].Dns) != "dns-of-apps:5300" || !slices.Equal(got[0].Ports, want.Ports) || got[0].Network != want.Network || got[0].Subnet != want.Subnet {
			t.Errorf("%s: %+v", what, got)
		}
	}
	mine, _ := alpha.peers(t)
	if len(mine.Self.Shares) != 1 || mine.Self.Shares[0].Users == nil || len(mine.Self.Shares[0].Users) != 0 {
		t.Fatalf("a share that nobody uses: %+v", mine.Self)
	}
	check("the peer list", wantedShare{Network: mine.Self.Shares[0].Network, Subnet: mine.Self.Shares[0].Subnet, Ports: mine.Self.Shares[0].Ports, Dns: mine.Self.Shares[0].Dns})
	var wanted struct{ Shares []wantedShare }
	alpha.Must(t, "", "GET", wantedPath, nil, &wanted, alpha.headers(t)...)
	check("the wanted list", wanted.Shares...)

	theirs, _ := beta.peers(t)
	if theirs.Self.Shares != nil || theirs.Self.Uses != nil {
		t.Errorf("beta uses it unasked: %+v", theirs.Self)
	}
	for _, p := range theirs.Peers {
		if is := p.ID == testkit.ID(1); is != (len(p.Shares) == 1) || is && (p.Shares[0].Subnet != appsNet || p.Shares[0].Check != nil || p.Revision == before.Peers[0].Revision) {
			t.Errorf("%+v", p)
		}
	}
	if theirs.Revision == before.Revision {
		t.Error("the revision is the same")
	}

	e.Must(t, testkit.Admin, "DELETE", sharePath("alpha"), nil, nil)
	if _, raw := beta.peers(t); strings.Contains(raw, "shares") {
		t.Errorf("%s", raw)
	}
	e.Refused(t, 404, "no-share", testkit.Admin, "DELETE", sharePath("alpha"), nil)
}

func TestSharesThatAreRefused(t *testing.T) {
	e, alpha, beta, _ := sharing(t)
	for _, more := range []map[string]any{
		{"network": ""}, {"network": "a b"}, {"network": "-v"}, {"network": strings.Repeat("a", 64)},
		{"subnet": "10.231.0.0"}, {"subnet": "10.231.0.1/20"}, {"subnet": "fd00::/20"},
		{"subnet": "10.0.0.0/8"}, {"subnet": "10.230.0.0/15"}, {"subnet": "10.231.0.0/29"},
		{"subnet": "0.0.0.0/0"}, {"subnet": "8.8.0.0/20"},
		{"subnet": "100.96.0.0/24"}, {"subnet": "100.97.0.0/24"}, {"subnet": "100.64.0.0/16"},
		{"ports": []int{}}, {"ports": []int{0}}, {"ports": []int{65536}}, {"ports": slices.Repeat([]int{443}, 17)},
		{"dns": "dns"}, {"dns": "dns:0"}, {"dns": ":53"}, {"dns": "a b:53"}, {"dns": "dns:53:53"},
	} {
		e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", sharePath("alpha"), apps(more))
	}
	e.Refused(t, 404, "unknown-node", testkit.Admin, "PUT", sharePath("nowhere"), apps(nil))
	e.Refused(t, 409, "no-manager", testkit.Admin, "PUT", sharePath("beta"), apps(nil))
	for _, more := range []map[string]any{{"network": "other"}, {"subnet": "10.231.0.0/21"}, {"network": "alone", "subnet": "172.30.0.0/16"}} {
		e.Refused(t, 409, "no-such-network", testkit.Admin, "PUT", sharePath("alpha"), apps(more))
	}
	if status, _, _ := e.Call(t, "qits:agent", "PUT", sharePath("alpha"), apps(nil)); status != 403 {
		t.Errorf("an agent of the platform: %d", status)
	}

	// The range of another swarm is no conflict: Docker's default is the same everywhere. A network of it is, also inside its range.
	swarm := func(more ...any) {
		beta.swarmed(t, "s2", "10.0.0.0/8", map[string]any{"networks": append([]any{network("ingress", "swarm", "10.0.0.0/24")}, more...)})
	}
	swarm(network("apps", "swarm", "10.231.4.0/24"))
	conflicts := func(want string) {
		t.Helper()
		status, _, raw := e.Call(t, testkit.Admin, "PUT", sharePath("alpha"), apps(nil))
		var p struct {
			Code      string
			Conflicts []subnetConflict
		}
		if err := json.Unmarshal(raw, &p); err != nil || status != 409 || p.Code != "subnet-conflict" || fmt.Sprint(p.Conflicts) != want {
			t.Errorf("%d %s, want %s", status, raw, want)
		}
	}
	conflicts("[share 10.231.0.0/20 apps alpha | network 10.231.4.0/24 apps beta]")
	beta.swarm = nil
	beta.uses(t, map[string]any{"localNetworks": []any{lan("10.231.1.0/24")}})
	conflicts("[share 10.231.0.0/20 apps alpha | local-network 10.231.1.0/24 eth0 beta]")
	swarm()
	putShare(t, e, nil)

	// Another node cannot share a part of it.
	beta.swarmed(t, "s2", "10.0.0.0/8", map[string]any{"networks": []any{network("more", "swarm", "10.231.8.0/24")}})
	status, _, raw := e.Call(t, testkit.Admin, "PUT", sharePath("beta"), map[string]any{"network": "more", "subnet": "10.231.8.0/24"})
	if status != 409 || !strings.Contains(string(raw), `"share"`) || !strings.Contains(string(raw), "the shared network apps of alpha") {
		t.Errorf("%d %s", status, raw)
	}
	if got := listShares(t, e)[0].Conflicts; len(got) != 1 {
		t.Errorf("the conflict that came later: %v", got)
	}

	// A worker of the same swarm has the network too.
	beta.swarm = nil
	beta.uses(t, nil)
	alpha.swarm.nodes = append(alpha.swarm.nodes, inSwarm("m2", "worker"))
	alpha.report(t)
	beta.swarm = &member{id: "s1", node: "m2", role: "worker", names: []any{}, tasks: []any{}}
	beta.uses(t, map[string]any{"swarmState": "active", "networks": []any{network("apps", "swarm", appsNet)}})
	if got := putShare(t, e, nil).Conflicts; len(got) != 0 {
		t.Errorf("%v", got)
	}
}

func TestATrialAndThenOn(t *testing.T) {
	e, alpha, beta, _ := sharing(t)
	refused := func(status int, code, state string) {
		t.Helper()
		e.Refused(t, status, code, testkit.Admin, "PUT", usePath("beta", "alpha"), map[string]any{"state": state})
	}
	refused(404, "no-share", "trial")
	putShare(t, e, nil)
	e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", usePath("beta", "alpha"), map[string]any{"state": "trial", "seconds": 59})
	e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", usePath("beta", "alpha"), map[string]any{"seconds": 60})
	e.Refused(t, 404, "unknown-node", testkit.Admin, "PUT", usePath("nowhere", "alpha"), map[string]any{"state": "trial"})
	refused(409, "no-passed-trial", "on") // never without a trial

	first := use(t, e, "beta", "trial").Uses[0]
	if first.Node.Target != "beta" || first.Setting != "trial" || first.Seconds != 600 || first.State != nil {
		t.Errorf("%+v", first)
	}
	list, _ := beta.peers(t)
	if u := list.Self.Uses; len(u) != 1 || u[0].State != "trial" || u[0].ID != first.Trial || u[0].Subnet != appsNet || u[0].Seconds != 600 {
		t.Errorf("%+v", u)
	}
	if other, _ := alpha.peers(t); other.Self.Uses != nil {
		t.Errorf("%+v", other.Self)
	}
	refused(409, "no-passed-trial", "on")
	for _, state := range []string{"waiting", "testing", "failed", "expired", "stopped", "on", "withdrawn"} {
		beta.tells(t, using(first.Trial, state, nil))
		refused(409, "no-passed-trial", "on")
	}
	beta.tells(t, using(testkit.ID(9), "passed", nil)) // of another trial
	refused(409, "no-passed-trial", "on")

	// Another trial begins from the start, whatever the last one did.
	beta.tells(t, using(first.Trial, "passed", nil))
	second := use(t, e, "beta", "trial").Uses[0]
	if second.Trial == first.Trial || second.State != nil {
		t.Errorf("%+v", second)
	}
	beta.tells(t, using(first.Trial, "passed", nil))
	refused(409, "no-passed-trial", "on")

	beta.tells(t, using(second.Trial, "passed", nil))
	e.Clock.Add(601 * time.Second)
	refused(409, "no-passed-trial", "on") // its time is over
	third := use(t, e, "beta", "trial").Uses[0]
	beta.tells(t, using(third.Trial, "passed", nil))
	on := use(t, e, "beta", "on").Uses[0]
	if on.Setting != "on" || on.Trial != third.Trial || str(on.State) != "passed" {
		t.Errorf("%+v", on)
	}
	if list, _ := beta.peers(t); list.Self.Uses[0].State != "on" || list.Self.Uses[0].ID != third.Trial {
		t.Errorf("%+v", list.Self)
	}
	use(t, e, "beta", "on") // once more changes nothing
	refused(409, "already-on", "trial")
	beta.tells(t, using(third.Trial, "withdrawn", "the way does not work"))
	refused(409, "already-on", "trial")

	// The network and the subnet stay while somebody uses them. The ports can change.
	e.Refused(t, 409, "share-in-use", testkit.Admin, "DELETE", sharePath("alpha"), nil)
	alpha.swarmed(t, "s1", "10.0.0.0/8", map[string]any{"networks": []any{network("apps", "swarm", appsNet), network("new", "swarm", "10.232.0.0/20")}})
	e.Refused(t, 409, "share-in-use", testkit.Admin, "PUT", sharePath("alpha"), map[string]any{"network": "new", "subnet": "10.232.0.0/20"})
	if s := putShare(t, e, map[string]any{"ports": []int{443, 8443}}); len(s.Uses) != 1 || s.Uses[0].Setting != "on" {
		t.Errorf("%+v", s)
	}

	// Its time was over at the node when on came: only another trial helps.
	beta.tells(t, using(third.Trial, "expired", nil))
	refused(409, "no-passed-trial", "on")
	use(t, e, "beta", "trial")
	if s := use(t, e, "beta", "off"); len(s.Uses) != 1 || s.Uses[0].Node.Target != "beta" || s.Uses[0].Setting != "off" || s.Uses[0].State != nil || s.Uses[0].Problem != nil || s.Uses[0].StateSince != nil {
		t.Errorf("%+v", s)
	}
	use(t, e, "beta", "off")
	if _, raw := beta.peers(t); strings.Contains(raw, "uses") {
		t.Errorf("%s", raw)
	}
	e.Must(t, testkit.Admin, "PUT", sharePath("alpha"), map[string]any{"network": "new", "subnet": "10.232.0.0/20"}, nil)
	e.Must(t, testkit.Admin, "DELETE", sharePath("alpha"), nil, nil)
}

// What is shared can be corrected whatever the agents report, and takes nothing away from those that use it.
func TestAShareInUseIsCorrected(t *testing.T) {
	e, alpha, _, gamma := sharing(t)
	putShare(t, e, map[string]any{"ports": []int{443, 8443}, "dns": "dns:53"})
	use(t, e, "beta", "trial")
	gamma.uses(t, map[string]any{"localNetworks": []any{lan("10.231.9.0/24")}})
	alpha.swarmed(t, "s1", "10.0.0.0/8", map[string]any{"networks": []any{}})
	s := putShare(t, e, map[string]any{"ports": []int{443, 8443, 9443}, "dns": "other:5300"})
	if !slices.Equal(s.Ports, []int{443, 8443, 9443}) || str(s.Dns) != "other:5300" || len(s.Conflicts) != 1 {
		t.Errorf("%+v", s)
	}
	for name, less := range map[string]map[string]any{
		"a port":       {"ports": []int{443, 8443}, "dns": "other:5300"},
		"all but one":  {"dns": "other:5300"},
		"one replaced": {"ports": []int{443, 8443, 9444}, "dns": "other:5300"},
		"dns":          {"ports": []int{443, 8443, 9443}},
	} {
		if status, _, raw := e.Call(t, testkit.Admin, "PUT", sharePath("alpha"), apps(less)); status != 409 || !strings.Contains(string(raw), `"share-in-use"`) {
			t.Errorf("%s: %d %s", name, status, raw)
		}
	}
	use(t, e, "beta", "off")
	if s := putShare(t, e, nil); !slices.Equal(s.Ports, []int{443}) || s.Dns != nil {
		t.Errorf("%+v", s)
	}
}

// A trial that passed with one machine says nothing about the next one that shares in its place.
func TestAnotherMachineShares(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *testkit.Env, *machine){
		"it joins anew": func(t *testing.T, _ *testkit.Env, alpha *machine) { alpha.Join(t, "alpha", "alpha-again") },
		"it is removed": func(t *testing.T, e *testkit.Env, _ *machine) {
			e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha", nil, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, alpha, beta, gamma := sharing(t)
			putShare(t, e, nil)
			alpha.tells(t, shared("working", appsCheck, nil))
			on := use(t, e, "gamma", "trial").Uses[0].Trial
			gamma.tells(t, using(on, "passed", nil))
			use(t, e, "gamma", "on")
			trial := use(t, e, "beta", "trial").Uses[0].Trial
			beta.tells(t, using(trial, "passed", nil))
			change(t, e, alpha)
			if list, _ := beta.peers(t); list.Self.Uses != nil {
				t.Errorf("%+v", list.Self)
			}
			beta.tells(t, using(trial, "passed", nil)) // its next report, before it has the new list
			e.Refused(t, 409, "no-passed-trial", testkit.Admin, "PUT", usePath("beta", "alpha"), map[string]any{"state": "on"})
			s := listShares(t, e)[0]
			if s.Check != nil || len(s.Uses) != 1 || s.Uses[0].Node.Target != "gamma" || s.Uses[0].Setting != "on" || str(s.Uses[0].State) != "passed" {
				t.Errorf("%+v", s)
			}
		})
	}
}

// Another machine that joins in the place of a user has no trial that passed, and can begin one without an off before.
func TestAnotherMachineUses(t *testing.T) {
	e, _, beta, _ := sharing(t)
	putShare(t, e, nil)
	beta.tells(t, using(use(t, e, "beta", "trial").Uses[0].Trial, "passed", nil))
	use(t, e, "beta", "on")
	beta.Join(t, "beta", "beta-again")
	e.Refused(t, 409, "no-passed-trial", testkit.Admin, "PUT", usePath("beta", "alpha"), map[string]any{"state": "on"})
	if u := use(t, e, "beta", "trial").Uses[0]; u.Setting != "trial" || u.State != nil {
		t.Errorf("%+v", u)
	}
}

// Whoever confirms can say which trial was looked at.
func TestOnNamesItsTrial(t *testing.T) {
	e, _, beta, _ := sharing(t)
	putShare(t, e, nil)
	first, second := use(t, e, "beta", "trial").Uses[0].Trial, use(t, e, "beta", "trial").Uses[0].Trial
	beta.tells(t, using(second, "passed", nil))
	e.Refused(t, 409, "no-passed-trial", testkit.Admin, "PUT", usePath("beta", "alpha"), map[string]any{"state": "on", "id": first})
	e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", usePath("beta", "alpha"), map[string]any{"state": "trial", "id": second})
	var out share
	e.Must(t, testkit.Admin, "PUT", usePath("beta", "alpha"), map[string]any{"state": "on", "id": second}, &out)
	if out.Uses[0].Setting != "on" {
		t.Errorf("%+v", out)
	}
	e.Refused(t, 409, "no-passed-trial", testkit.Admin, "PUT", usePath("beta", "alpha"), map[string]any{"state": "on", "id": first})
}

// An agent that has lost what it knew of a trial must not begin it again.
func TestAnOldTrialLeavesTheList(t *testing.T) {
	e, _, beta, _ := sharing(t)
	putShare(t, e, nil)
	id := use(t, e, "beta", "trial").Uses[0].Trial
	e.Clock.Add(14 * time.Minute)
	if list, _ := beta.peers(t); len(list.Self.Uses) != 1 {
		t.Errorf("%+v", list.Self)
	}
	e.Clock.Add(2 * time.Minute)
	if list, _ := beta.peers(t); list.Self.Uses != nil {
		t.Errorf("%+v", list.Self)
	}
	beta.tells(t, using(id, "expired", nil)) // the admin still sees how it ended
	if u := listShares(t, e)[0].Uses; len(u) != 1 || str(u[0].State) != "expired" {
		t.Errorf("%+v", u)
	}
}

// The node that shares lets in who is to use it, and hears at once of another one.
func TestTheSharerKnowsItsUsers(t *testing.T) {
	e, alpha, beta, gamma := sharing(t)
	putShare(t, e, nil)
	is := func(when string, want ...string) {
		t.Helper()
		if list, _ := alpha.peers(t); !slices.Equal(list.Self.Shares[0].Users, want) {
			t.Errorf("%s: %q, not %q", when, list.Self.Shares[0].Users, want)
		}
	}
	const a, b, g = "100.97.0.1", "100.97.0.2", "100.97.0.3"
	_, header, _ := alpha.Call(t, "", "GET", "/nodes/api/agent/peers", nil, alpha.headers(t)...)
	headers, woken := alpha.headers(t, "If-None-Match", header.Get("ETag"), "Prefer", "wait=20"), make(chan int, 1)
	go func() {
		status, _, _ := alpha.Call(t, "", "GET", "/nodes/api/agent/peers", nil, headers...)
		woken <- status
	}()
	time.Sleep(100 * time.Millisecond)
	id := use(t, e, "gamma", "trial").Uses[0].Trial
	select {
	case status := <-woken:
		if status != 200 {
			t.Error(status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the agent of alpha still waits")
	}
	is("a trial", g)
	use(t, e, "beta", "trial")
	use(t, e, "alpha", "trial")
	is("three trials", a, b, g)
	gamma.tells(t, using(id, "passed", nil))
	use(t, e, "gamma", "on")
	e.Clock.Add(16 * time.Minute)
	is("two that ended long ago", g)
	beta.peers(t)
	use(t, e, "gamma", "off")
	is("nobody")
}

// The machine that shares is outside of its swarm's network itself, and needs its own share once the old VPN is off.
func TestANodeUsesItsOwnShare(t *testing.T) {
	e, alpha, _, _ := sharing(t)
	putShare(t, e, nil)
	id := use(t, e, "alpha", "trial").Uses[0].Trial
	if list, _ := alpha.peers(t); len(list.Self.Shares) != 1 || len(list.Self.Uses) != 1 || list.Self.Uses[0].ID != id {
		t.Errorf("%+v", list.Self)
	}
	alpha.tells(t, using(id, "passed", nil))
	if u := use(t, e, "alpha", "on").Uses[0]; u.Setting != "on" || u.Node.Target != "alpha" {
		t.Errorf("%+v", u)
	}
}

func TestATrialNeedsBothNodesAndAFreeSubnet(t *testing.T) {
	e, _, beta, gamma := sharing(t)
	putShare(t, e, nil)
	trial := map[string]any{"state": "trial"}
	beta.uses(t, map[string]any{"localNetworks": []any{lan("10.231.9.0/24")}}) // it moved since
	e.Refused(t, 409, "subnet-conflict", testkit.Admin, "PUT", usePath("beta", "alpha"), trial)
	use(t, e, "gamma", "trial") // what beta uses does not concern it
	gamma.tells(t, nil)

	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/gamma", nil, nil)
	if u := listShares(t, e)[0].Uses; len(u) != 0 {
		t.Errorf("a removed node still uses it: %+v", u)
	}
	e.Refused(t, 409, "not-joined", testkit.Admin, "PUT", usePath("gamma", "alpha"), trial)
	beta.uses(t, nil)
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha", nil, nil)
	if len(listShares(t, e)) != 1 {
		t.Error("the share of a removed node is gone: it is the machine's")
	}
	e.Refused(t, 409, "not-joined", testkit.Admin, "PUT", usePath("beta", "alpha"), trial)
	if err := e.Nodes.TargetDeleted(t.Context(), testkit.ID(1)); err != nil {
		t.Fatal(err)
	}
	if got := listShares(t, e); len(got) != 0 {
		t.Errorf("%+v", got)
	}
}

func TestWhatTheAgentsSayOfAShare(t *testing.T) {
	e, alpha, beta, _ := sharing(t)
	putShare(t, e, nil)
	check := func() string {
		t.Helper()
		list, _ := beta.peers(t)
		return str(list.Peers[0].Shares[0].Check)
	}
	alpha.tells(t, shared("working", appsCheck, nil))
	if s := listShares(t, e)[0]; str(s.State) != "working" || *s.Services != 4 || str(s.Check) != appsCheck || check() != appsCheck {
		t.Errorf("%+v", s)
	}
	// Else a node in wrong hands could have the others call what it likes.
	for _, bad := range []any{nil, "10.232.0.1:443", "10.231.7.34:22", "10.231.7.34", "example.org:443", "[::ffff:10.231.7.34]:443"} {
		alpha.tells(t, shared("failed", bad, "the relay is away"))
		if s := listShares(t, e)[0]; str(s.State) != "failed" || str(s.Problem) != "the relay is away" || check() != appsCheck {
			t.Errorf("%v: %+v", bad, s)
		}
	}
	other := map[string]any{"shares": []any{map[string]any{"subnet": "10.99.0.0/20", "state": "working", "services": 1, "check": "10.99.0.5:443", "problem": nil}}}
	alpha.tells(t, other)
	beta.tells(t, shared("working", "10.231.7.99:443", nil)) // it shares nothing
	if s := listShares(t, e)[0]; s.Subnet != appsNet || str(s.State) != "failed" || check() != appsCheck {
		t.Errorf("%+v", s)
	}
	for _, more := range []map[string]any{shared("fine", nil, nil), using("x", "fine", nil), {"uses": slices.Repeat(using("x", "on", nil)["uses"].([]any), 254)}} {
		body := testkit.ReportBody(27812, nil)
		for k, v := range more {
			body[k] = v
		}
		e.Refused(t, 400, "invalid-request", "", "PUT", "/nodes/api/agent/report", body, alpha.headers(t)...)
	}

	putShare(t, e, map[string]any{"ports": []int{8443}})
	if got := check(); got != "null" {
		t.Errorf("a check at a port that is closed now: %s", got)
	}
	alpha.tells(t, shared("working", "10.231.7.33:8443", nil))
	alpha.Join(t, "alpha", "alpha-again")
	if s := listShares(t, e)[0]; s.State != nil || s.Services != nil {
		t.Errorf("of the machine from before: %+v", s)
	}
}

// Somebody who shows this reads it again when the live stream names the node, and a report that repeats the last one tells of nothing.
func TestChangesOfSharesAreTold(t *testing.T) {
	e, alpha, beta, _ := sharing(t)
	alpha.tells(t, nil)
	beta.tells(t, nil)
	id := ""
	for _, c := range []struct {
		what string
		do   func()
		want string
	}{
		{"a share", func() { putShare(t, e, nil) }, "1 settings"},
		{"a trial", func() { id = use(t, e, "beta", "trial").Uses[0].Trial }, "1 settings; 2 settings"},
		{"it works", func() { alpha.tells(t, shared("working", appsCheck, nil)) }, "1 report"},
		{"still", func() { alpha.tells(t, shared("working", appsCheck, nil)) }, ""},
		{"it passed", func() { beta.tells(t, using(id, "passed", nil)) }, "2 report"},
		{"it still has", func() { beta.tells(t, using(id, "passed", nil)) }, ""},
		{"on", func() { use(t, e, "beta", "on") }, "1 settings; 2 settings"},
		{"still on", func() { use(t, e, "beta", "on") }, ""},
		{"off", func() { use(t, e, "beta", "off") }, "1 settings; 2 settings"},
		{"no share", func() { e.Must(t, testkit.Admin, "DELETE", sharePath("alpha"), nil, nil) }, "1 settings"},
	} {
		e.Quiet(t)
		c.do()
		if got := strings.Join(told(t, e), " | "); got != c.want {
			t.Errorf("%s: %q, want %q", c.what, got, c.want)
		}
	}
}

// The agents wait for their lists: a switch must reach them at once.
func TestASwitchWakesTheAgent(t *testing.T) {
	e, _, beta, _ := sharing(t)
	putShare(t, e, nil)
	_, header, _ := beta.Call(t, "", "GET", "/nodes/api/agent/peers", nil, beta.headers(t)...)
	headers := beta.headers(t, "If-None-Match", header.Get("ETag"), "Prefer", "wait=20")
	got := make(chan int, 1)
	go func() {
		status, _, _ := beta.Call(t, "", "GET", "/nodes/api/agent/peers", nil, headers...)
		got <- status
	}()
	time.Sleep(100 * time.Millisecond)
	use(t, e, "beta", "trial")
	select {
	case status := <-got:
		if status != 200 {
			t.Error(status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the agent still waits")
	}
}

// An operator limits the uploads into a shared network, for a while or until the next word. The agent that waits for its list has it at once.
func TestAnUploadLimit(t *testing.T) {
	e, alpha, beta, _ := sharing(t)
	path := sharePath("alpha") + "/upload-limit"
	e.Refused(t, 404, "no-share", testkit.Admin, "PUT", path, map[string]any{"mbit": 60})
	putShare(t, e, nil)
	for _, bad := range []map[string]any{{"mbit": 9}, {"mbit": 10001}, {"mbit": -1}, {"mbit": 60, "seconds": 0}, {"mbit": 60, "seconds": 86401}} {
		e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", path, bad)
	}
	listed := func() *uploadLimit {
		list, _ := alpha.peers(t)
		return list.Self.Shares[0].UploadLimit
	}
	if listed() != nil {
		t.Error("a limit that nobody set")
	}
	_, header, _ := alpha.Call(t, "", "GET", "/nodes/api/agent/peers", nil, alpha.headers(t)...)
	headers, woken := alpha.headers(t, "If-None-Match", header.Get("ETag"), "Prefer", "wait=20"), make(chan int, 1)
	go func() {
		status, _, _ := alpha.Call(t, "", "GET", "/nodes/api/agent/peers", nil, headers...)
		woken <- status
	}()
	time.Sleep(100 * time.Millisecond)
	var s share
	e.Must(t, testkit.Admin, "PUT", path, map[string]any{"mbit": 60, "seconds": 600}, &s)
	if s.UploadLimit == nil || s.UploadLimit.Mbit != 60 || s.UploadLimit.Until == nil {
		t.Fatalf("%+v", s.UploadLimit)
	}
	select {
	case status := <-woken:
		if status != 200 {
			t.Error(status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the agent still waits")
	}
	if l := listed(); l == nil || l.Mbit != 60 || !l.Until.Equal(*s.UploadLimit.Until) {
		t.Errorf("in the list: %+v", l)
	}
	if list, _ := beta.peers(t); len(list.Self.Shares) != 0 {
		t.Errorf("another node: %+v", list.Self.Shares)
	}
	putShare(t, e, map[string]any{"ports": []int{443, 8443}})
	if listed() == nil {
		t.Error("another port ends the limit")
	}
	e.Clock.Add(11 * time.Minute)
	if l := listed(); l != nil {
		t.Errorf("after its time: %+v", l)
	}
	s = share{}
	e.Must(t, testkit.Admin, "PUT", path, map[string]any{"mbit": 60}, &s)
	if l := listed(); l == nil || l.Until != nil || s.UploadLimit == nil || s.UploadLimit.Until != nil {
		t.Errorf("one that stays: %+v %+v", l, s.UploadLimit)
	}
	e.Must(t, testkit.Admin, "PUT", path, map[string]any{"mbit": 0}, nil)
	if l := listed(); l != nil {
		t.Errorf("switched off: %+v", l)
	}
}

// A node that joins gets an automatic trial on its first report, and moves to on once it passes, without admin action.
// Other nodes' uses are left untouched.
func TestAutoShareUseOnJoin(t *testing.T) {
	e, alpha, beta, _ := sharing(t)
	putShare(t, e, nil)
	alpha.tells(t, shared("working", appsCheck, nil))
	betaTrial := use(t, e, "beta", "trial").Uses[0].Trial
	beta.tells(t, using(betaTrial, "passed", nil))
	use(t, e, "beta", "on")

	// A new node joins while the share already exists and has a check address.
	e.Sync(t, "alpha", "beta", "gamma", "delta")
	e.Join(t, "delta", "delta")
	delta := &machine{Env: e, n: 4, name: "delta"}

	// The join peer list itself must not carry the trial (agent starts with fresh == false).
	if list, _ := delta.peers(t); len(list.Self.Uses) != 0 {
		t.Fatalf("trial started before first report: %+v", list.Self)
	}
	if s := listShares(t, e)[0]; len(s.Uses) != 1 || s.Uses[0].Node.Target != "beta" {
		t.Fatalf("before first report: %+v", s.Uses)
	}

	// First report activates the automatic trial.
	delta.tells(t, nil)
	list, _ := delta.peers(t)
	if len(list.Self.Uses) != 1 || list.Self.Uses[0].State != "trial" || list.Self.Uses[0].Subnet != appsNet || list.Self.Uses[0].Seconds != 600 {
		t.Fatalf("after first report: %+v", list.Self)
	}
	trialID := list.Self.Uses[0].ID
	if mine, _ := alpha.peers(t); !slices.Equal(mine.Self.Shares[0].Users, []string{"100.97.0.2", "100.97.0.4"}) {
		t.Errorf("sharer users: %q", mine.Self.Shares[0].Users)
	}
	if s := listShares(t, e)[0]; len(s.Uses) != 2 || s.Uses[1].Node.Target != "delta" || s.Uses[1].Setting != "trial" || s.Uses[1].RequestedBy != "automatic" || s.Uses[1].Trial != trialID {
		t.Fatalf("shares list during auto trial: %+v", s.Uses)
	}

	// Passing the check automatically confirms on, without admin action.
	delta.tells(t, using(trialID, "passed", nil))
	if list, _ := delta.peers(t); len(list.Self.Uses) != 1 || list.Self.Uses[0].State != "on" || list.Self.Uses[0].ID != trialID {
		t.Errorf("peer list after pass: %+v", list.Self)
	}
	s := listShares(t, e)[0]
	if len(s.Uses) != 2 {
		t.Fatalf("shares list after pass: %+v", s.Uses)
	}
	if u := s.Uses[0]; u.Node.Target != "beta" || u.Setting != "on" || u.Trial != betaTrial {
		t.Errorf("beta changed: %+v", u)
	}
	if u := s.Uses[1]; u.Node.Target != "delta" || u.Setting != "on" || u.Trial != trialID || u.RequestedBy != "automatic" || str(u.State) != "passed" {
		t.Errorf("delta after pass: %+v", u)
	}
}

// A pending automatic trial waits until the sharer reports a check address.
func TestAutoShareUseWaitsForCheck(t *testing.T) {
	e, alpha, _, _ := sharing(t)
	putShare(t, e, nil)
	e.Sync(t, "alpha", "beta", "gamma", "delta")
	e.Join(t, "delta", "delta")
	delta := &machine{Env: e, n: 4, name: "delta"}

	delta.tells(t, nil)
	if list, _ := delta.peers(t); len(list.Self.Uses) != 0 {
		t.Fatalf("trial started without check address: %+v", list.Self)
	}

	alpha.tells(t, shared("working", appsCheck, nil))
	delta.tells(t, nil)
	if list, _ := delta.peers(t); len(list.Self.Uses) != 1 || list.Self.Uses[0].State != "trial" {
		t.Fatalf("trial did not start once check address arrived: %+v", list.Self)
	}
}

// A failed, expired, or stopped automatic trial leaves the node off with its reason shown, removes it from peer lists,
// does not retry on later reports, and does not block share edits or deletion.
func TestAutoShareUseFailedOrExpired(t *testing.T) {
	for _, tc := range []struct {
		state   string
		problem any
		want    string
	}{
		{"failed", "overlaps eth0 10.231.0.0/24", "overlaps eth0 10.231.0.0/24"},
		{"expired", nil, "null"},
		{"stopped", "stopped by operator", "stopped by operator"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			e, alpha, _, _ := sharing(t)
			putShare(t, e, nil)
			alpha.tells(t, shared("working", appsCheck, nil))
			e.Sync(t, "alpha", "beta", "gamma", "delta")
			e.Join(t, "delta", "delta")
			delta := &machine{Env: e, n: 4, name: "delta"}

			delta.tells(t, nil)
			list, _ := delta.peers(t)
			if len(list.Self.Uses) != 1 {
				t.Fatalf("expected auto trial: %+v", list.Self)
			}
			trialID := list.Self.Uses[0].ID

			delta.tells(t, using(trialID, tc.state, tc.problem))
			if list, _ := delta.peers(t); len(list.Self.Uses) != 0 {
				t.Errorf("still in peer list: %+v", list.Self)
			}
			if mine, _ := alpha.peers(t); len(mine.Self.Shares[0].Users) != 0 {
				t.Errorf("still in sharer users: %q", mine.Self.Shares[0].Users)
			}
			s := listShares(t, e)[0]
			if len(s.Uses) != 1 || s.Uses[0].Node.Target != "delta" || s.Uses[0].Setting != "off" ||
				str(s.Uses[0].State) != tc.state || str(s.Uses[0].Problem) != tc.want || s.Uses[0].StateSince == nil {
				t.Fatalf("unexpected share use: %+v", s.Uses)
			}

			// Subsequent reports must not retry.
			delta.tells(t, nil)
			if list, _ := delta.peers(t); len(list.Self.Uses) != 0 {
				t.Errorf("retried after %s: %+v", tc.state, list.Self)
			}

			// Does not block share edits or deletion.
			e.Must(t, testkit.Admin, "DELETE", sharePath("alpha"), nil, nil)
		})
	}
}

// A use switched off by an admin stays off across reports and rejoins, and manual trials still require manual confirmation.
func TestAutoShareUseAdminOffPersists(t *testing.T) {
	e, alpha, beta, gamma := sharing(t)
	putShare(t, e, nil)
	alpha.tells(t, shared("working", appsCheck, nil))

	// Case 1: admin switches off while on.
	betaTrial := use(t, e, "beta", "trial").Uses[0].Trial
	beta.tells(t, using(betaTrial, "passed", nil))
	use(t, e, "beta", "on")
	use(t, e, "beta", "off")
	// Second off is an idempotent no-op.
	e.Quiet(t)
	use(t, e, "beta", "off")
	if got := told(t, e); len(got) != 0 {
		t.Errorf("second off was not a no-op: %v", got)
	}
	// Stays off across reports, same-key rejoin, and new-key rejoin.
	beta.tells(t, nil)
	beta.Join(t, "beta", "beta")
	beta.tells(t, nil)
	beta.Join(t, "beta", "beta-new")
	beta.name = "beta-new"
	beta.tells(t, nil)
	if list, _ := beta.peers(t); len(list.Self.Uses) != 0 {
		t.Errorf("beta re-enrolled after admin off: %+v", list.Self)
	}

	// Case 2: admin switches off before join.
	e.Sync(t, "alpha", "beta", "gamma", "delta")
	use(t, e, "delta", "off")
	e.Join(t, "delta", "delta")
	delta := &machine{Env: e, n: 4, name: "delta"}
	delta.tells(t, nil)
	if list, _ := delta.peers(t); len(list.Self.Uses) != 0 {
		t.Errorf("delta enrolled despite pre-join admin off: %+v", list.Self)
	}

	// Case 3: admin switches off during an active auto-trial.
	gamma.Join(t, "gamma", "gamma-new")
	gamma.name = "gamma-new"
	gamma.tells(t, nil)
	if list, _ := gamma.peers(t); len(list.Self.Uses) != 1 || list.Self.Uses[0].State != "trial" {
		t.Fatalf("gamma did not get auto trial: %+v", list.Self)
	}
	use(t, e, "gamma", "off")
	gamma.tells(t, nil)
	gamma.Join(t, "gamma", "gamma-newer")
	gamma.name = "gamma-newer"
	gamma.tells(t, nil)
	if list, _ := gamma.peers(t); len(list.Self.Uses) != 0 {
		t.Errorf("gamma re-enrolled after admin off during trial: %+v", list.Self)
	}

	// Admin can still run a manual trial on an opted-out node, and it does NOT auto-confirm.
	manual := use(t, e, "delta", "trial")
	var manualID string
	for _, u := range manual.Uses {
		if u.Node.Target == "delta" {
			manualID = u.Trial
		}
	}
	if manualID == "" {
		t.Fatalf("no manual trial for delta: %+v", manual.Uses)
	}
	delta.tells(t, using(manualID, "passed", nil))
	for _, u := range listShares(t, e)[0].Uses {
		if u.Node.Target == "delta" && (u.Setting != "trial" || str(u.State) != "passed") {
			t.Errorf("manual trial auto-confirmed or wrong state: %+v", u)
		}
	}
	use(t, e, "delta", "off")

	// None of the admin-off entries block share deletion.
	e.Must(t, testkit.Admin, "DELETE", sharePath("alpha"), nil, nil)
}

// Creating a share does not auto-enroll already-joined nodes.
func TestAutoShareUsePutShareDoesNotEnrollExistingNodes(t *testing.T) {
	e, alpha, beta, gamma := sharing(t)
	putShare(t, e, nil)
	alpha.tells(t, shared("working", appsCheck, nil))
	beta.tells(t, nil)
	gamma.tells(t, nil)
	if s := listShares(t, e)[0]; len(s.Uses) != 0 {
		t.Errorf("existing nodes enrolled on PutShare: %+v", s.Uses)
	}
	for _, m := range []*machine{beta, gamma} {
		if list, _ := m.peers(t); len(list.Self.Uses) != 0 {
			t.Errorf("%s got uses: %+v", m.name, list.Self)
		}
	}
}

// Same-key rejoin keeps an active on use; new-key rejoin drops it and runs a fresh auto-trial.
func TestAutoShareUseRejoinKeys(t *testing.T) {
	e, alpha, beta, _ := sharing(t)
	putShare(t, e, nil)
	alpha.tells(t, shared("working", appsCheck, nil))
	first := use(t, e, "beta", "trial").Uses[0].Trial
	beta.tells(t, using(first, "passed", nil))
	use(t, e, "beta", "on")

	// Same keys: stays on, no new trial.
	beta.Join(t, "beta", "beta")
	if list, _ := beta.peers(t); len(list.Self.Uses) != 1 || list.Self.Uses[0].State != "on" || list.Self.Uses[0].ID != first {
		t.Fatalf("same-key rejoin changed on use: %+v", list.Self)
	}
	beta.tells(t, nil)
	if list, _ := beta.peers(t); len(list.Self.Uses) != 1 || list.Self.Uses[0].State != "on" || list.Self.Uses[0].ID != first {
		t.Fatalf("report after same-key rejoin changed on use: %+v", list.Self)
	}

	// New keys: old on use is dropped, first report starts a fresh auto-trial, pass confirms on.
	beta.Join(t, "beta", "beta-new")
	beta.name = "beta-new"
	if list, _ := beta.peers(t); len(list.Self.Uses) != 0 {
		t.Fatalf("new-key rejoin kept old use: %+v", list.Self)
	}
	beta.tells(t, nil)
	list, _ := beta.peers(t)
	if len(list.Self.Uses) != 1 || list.Self.Uses[0].State != "trial" || list.Self.Uses[0].ID == first {
		t.Fatalf("new-key rejoin did not start fresh auto-trial: %+v", list.Self)
	}
	second := list.Self.Uses[0].ID
	beta.tells(t, using(second, "passed", nil))
	if list, _ := beta.peers(t); len(list.Self.Uses) != 1 || list.Self.Uses[0].State != "on" || list.Self.Uses[0].ID != second {
		t.Fatalf("new-key auto-trial did not confirm on: %+v", list.Self)
	}
}

func TestRestrictedPorts(t *testing.T) {
	e, alpha, beta, _ := sharing(t)
	e.Sync(t, "alpha", "beta", "gamma", "unjoined")

	// Validation refusals.
	refuse := func(wantStatus int, wantCode string, body map[string]any) {
		t.Helper()
		status, _, raw := e.Call(t, testkit.Admin, "PUT", sharePath("alpha"), apps(body), nil...)
		if status != wantStatus || !strings.Contains(string(raw), `"`+wantCode+`"`) {
			t.Errorf("got %d %s, want %d %s", status, raw, wantStatus, wantCode)
		}
	}
	// Port 443 is refused in restrictedPorts.
	refuse(400, "invalid-request", map[string]any{"ports": []int{}, "restrictedPorts": []any{map[string]any{"port": 443, "nodes": []string{"beta"}}}})
	// Empty nodes list is refused.
	refuse(400, "invalid-request", map[string]any{"restrictedPorts": []any{map[string]any{"port": 5432, "nodes": []string{}}}})
	// Duplicate port in restrictedPorts is refused.
	refuse(400, "invalid-request", map[string]any{"restrictedPorts": []any{
		map[string]any{"port": 5432, "nodes": []string{"beta"}},
		map[string]any{"port": 5432, "nodes": []string{"gamma"}},
	}})
	// Overlap between ports and restrictedPorts is refused.
	refuse(400, "invalid-request", map[string]any{"ports": []int{443, 5432}, "restrictedPorts": []any{map[string]any{"port": 5432, "nodes": []string{"beta"}}}})
	// Empty ports and empty restrictedPorts is refused.
	refuse(400, "invalid-request", map[string]any{"ports": []int{}})
	// Total > 16 is refused.
	tooMany := make([]int, 16)
	for i := range tooMany {
		tooMany[i] = 8000 + i
	}
	refuse(400, "invalid-request", map[string]any{"ports": tooMany, "restrictedPorts": []any{map[string]any{"port": 5432, "nodes": []string{"beta"}}}})
	// Unknown node returns 404 unknown-node.
	refuse(404, "unknown-node", map[string]any{"restrictedPorts": []any{map[string]any{"port": 5432, "nodes": []string{"no-such-node"}}}})

	// Create share with open 443 (default) and restricted 5432 + 6379 (with duplicate node deduplicated and unsorted input).
	s := putShare(t, e, map[string]any{"restrictedPorts": []any{
		map[string]any{"port": 6379, "nodes": []string{"unjoined"}},
		map[string]any{"port": 5432, "nodes": []string{"gamma", "beta", "beta"}},
	}})
	if !slices.Equal(s.Ports, []int{443}) || len(s.RestrictedPorts) != 2 ||
		s.RestrictedPorts[0].Port != 5432 || len(s.RestrictedPorts[0].Nodes) != 2 ||
		s.RestrictedPorts[0].Nodes[0].Target != "beta" || s.RestrictedPorts[0].Nodes[1].Target != "gamma" ||
		s.RestrictedPorts[1].Port != 6379 || len(s.RestrictedPorts[1].Nodes) != 1 || s.RestrictedPorts[1].Nodes[0].Target != "unjoined" {
		t.Fatalf("unexpected share: %+v", s)
	}

	// WantedShare keeps open ports in ports and restricted ports in restrictedPorts (older-agent fail-closed).
	var wanted struct{ Shares []wantedShare }
	alpha.Must(t, "", "GET", wantedPath, nil, &wanted, alpha.headers(t)...)
	if len(wanted.Shares) != 1 || !slices.Equal(wanted.Shares[0].Ports, []int{443}) || !slices.Equal(wanted.Shares[0].RestrictedPorts, []int{5432, 6379}) {
		t.Fatalf("wanted shares: %+v", wanted.Shares)
	}

	// OwnShare in PeerList has VPN IPs of joined named nodes, and empty slice for unjoined-only port.
	peers, _ := alpha.peers(t)
	if len(peers.Self.Shares) != 1 || !slices.Equal(peers.Self.Shares[0].Ports, []int{443}) || len(peers.Self.Shares[0].RestrictedPorts) != 2 {
		t.Fatalf("own share: %+v", peers.Self.Shares)
	}
	rp5432, rp6379 := peers.Self.Shares[0].RestrictedPorts[0], peers.Self.Shares[0].RestrictedPorts[1]
	if rp5432.Port != 5432 || len(rp5432.Nodes) != 2 || rp6379.Port != 6379 || rp6379.Nodes == nil || len(rp6379.Nodes) != 0 {
		t.Fatalf("own share restrictedPorts: %+v", peers.Self.Shares[0].RestrictedPorts)
	}

	// Health check ignores restricted port 5432 when open port 443 exists, accepts 443.
	alpha.tells(t, shared("working", "10.231.7.33:5432", nil))
	if got := listShares(t, e)[0]; got.Check != nil {
		t.Fatalf("restricted port hijacked check: %+v", *got.Check)
	}
	alpha.tells(t, shared("working", appsCheck, nil))
	if got := listShares(t, e)[0]; got.Check == nil || *got.Check != appsCheck {
		t.Fatalf("open port check not accepted: %+v", got.Check)
	}

	// Put beta on the share so the share is in use.
	trial := use(t, e, "beta", "trial").Uses[0].Trial
	beta.tells(t, using(trial, "passed", nil))
	use(t, e, "beta", "on")

	// While in use: removing open port 443 or moving it is refused (409 share-in-use).
	refuse(409, "share-in-use", map[string]any{"ports": []int{}, "restrictedPorts": []any{map[string]any{"port": 5432, "nodes": []string{"beta"}}}})
	// While in use: adding, changing, removing restricted ports, or moving one to open ports ALL succeed.
	s = putShare(t, e, map[string]any{"ports": []int{443}, "restrictedPorts": []any{
		map[string]any{"port": 5432, "nodes": []string{"beta"}},
		map[string]any{"port": 5433, "nodes": []string{"gamma"}},
	}})
	if len(s.RestrictedPorts) != 2 || len(s.RestrictedPorts[0].Nodes) != 1 || s.RestrictedPorts[0].Nodes[0].Target != "beta" {
		t.Fatalf("live modify failed: %+v", s.RestrictedPorts)
	}
	// Move 5433 to open ports and remove 5432 while in use.
	s = putShare(t, e, map[string]any{"ports": []int{443, 5433}})
	if !slices.Equal(s.Ports, []int{443, 5433}) || len(s.RestrictedPorts) != 0 {
		t.Fatalf("live move/remove failed: %+v", s)
	}
	// When empty, restrictedPorts is omitted from JSON.
	_, rawPeers := alpha.peers(t)
	if strings.Contains(rawPeers, "restrictedPorts") {
		t.Errorf("empty restrictedPorts not omitted in peers: %s", rawPeers)
	}

	// Turn beta off so we can test restricted-only share (ports: []) and cascade on node deletion.
	use(t, e, "beta", "off")
	s = putShare(t, e, map[string]any{"ports": []int{}, "restrictedPorts": []any{map[string]any{"port": 5432, "nodes": []string{"unjoined"}}}})
	if len(s.Ports) != 0 || len(s.RestrictedPorts) != 1 {
		t.Fatalf("restricted-only share: %+v", s)
	}
	// WantedShare has empty ports [] so an older agent skips the share (fail-closed).
	alpha.Must(t, "", "GET", wantedPath, nil, &wanted, alpha.headers(t)...)
	if len(wanted.Shares) != 1 || len(wanted.Shares[0].Ports) != 0 || !slices.Equal(wanted.Shares[0].RestrictedPorts, []int{5432}) {
		t.Fatalf("restricted-only wanted: %+v", wanted.Shares)
	}
	// Health check accepts restricted port 5432 when no open ports exist.
	alpha.tells(t, shared("working", "10.231.7.33:5432", nil))
	if got := listShares(t, e)[0]; got.Check == nil || *got.Check != "10.231.7.33:5432" {
		t.Fatalf("restricted-only check not accepted: %+v", got.Check)
	}

	// Deleting the last named node cascades and closes the restricted port automatically.
	if err := e.Nodes.TargetDeleted(t.Context(), testkit.ID(4)); err != nil {
		t.Fatal(err)
	}
	if got := listShares(t, e)[0]; len(got.RestrictedPorts) != 0 {
		t.Fatalf("deleting last named node did not close port: %+v", got.RestrictedPorts)
	}
	var wantedAfter struct{ Shares []wantedShare }
	alpha.Must(t, "", "GET", wantedPath, nil, &wantedAfter, alpha.headers(t)...)
	if len(wantedAfter.Shares) != 1 || len(wantedAfter.Shares[0].RestrictedPorts) != 0 {
		t.Fatalf("wanted still lists closed port after node delete: %+v", wantedAfter.Shares)
	}
}
