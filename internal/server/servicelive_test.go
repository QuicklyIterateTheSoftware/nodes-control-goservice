package server_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const hostclaim = "qits.platform.deployments.hostclaim"

// liveFacts are what an agent reports of a service, with a label of its own.
func liveFacts(label string, more map[string]any) map[string]any {
	out := map[string]any{"labels": map[string]any{hostclaim: label}, "image": "example:1", "replicas": 1, "ports": []any{map[string]any{"published": 443, "target": 8443, "protocol": "tcp", "mode": "host"}},
		"networks": []any{map[string]any{"name": "dev-net", "address": "10.0.3.2"}, map[string]any{"name": nil, "address": nil}}, "dns": []any{"192.0.2.53"}, "updatedAt": "2026-12-28T10:00:00.123456789Z"}
	maps.Copy(out, more)
	return out
}

func with(m map[string]any, live any) map[string]any {
	out := maps.Clone(m)
	out["live"] = live
	return out
}

type liveSwarm struct {
	Away      bool
	LiveAt    *time.Time
	Abilities []string
	Nodes     []struct {
		ID        string
		ChangedAt *time.Time
	}
	Unmanaged []struct {
		Name, Application, Image string
		Live                     json.RawMessage
	}
}

func theOnlySwarm(t *testing.T, e *testkit.Env) liveSwarm {
	t.Helper()
	var out struct{ Swarms []liveSwarm }
	raw := []liveSwarm{}
	status, _, body := e.Call(t, "qits:agent", "GET", "/nodes/api/swarms", nil)
	if status != http.StatusOK {
		t.Fatalf("%d %s", status, body)
	}
	if json.Unmarshal(body, &raw) != nil {
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		raw = out.Swarms
	}
	if len(raw) != 1 {
		t.Fatalf("%s", body)
	}
	return raw[0]
}

// labelOf is the label of live facts, "null" when there are none.
func labelOf(t *testing.T, live json.RawMessage) string {
	t.Helper()
	var out *struct{ Labels map[string]string }
	if len(live) == 0 {
		return "missing"
	}
	if err := json.Unmarshal(live, &out); err != nil {
		t.Fatal(err)
	}
	if out == nil {
		return "null"
	}
	return out.Labels[hostclaim]
}

func liveOf(t *testing.T, e *testkit.Env, id string) (one, listed string) {
	t.Helper()
	var s struct{ Live json.RawMessage }
	e.Must(t, "qits:agent", "GET", servicesPath+"/"+id, nil, &s)
	var all []struct {
		ID   string
		Live json.RawMessage
	}
	status, _, body := e.Call(t, "qits:agent", "GET", servicesPath, nil)
	if err := json.Unmarshal(body, &all); status != http.StatusOK || err != nil {
		t.Fatalf("%d %s %v", status, body, err)
	}
	for _, v := range all {
		if v.ID == id {
			listed = labelOf(t, v.Live)
		}
	}
	return labelOf(t, s.Live), listed
}

func TestTheLiveFactsOfTheServicesOfASwarm(t *testing.T) {
	e, alpha := oneManager(t)
	other := map[string]any{"name": "other", "application": "env:other", "image": "other:1"}
	alpha.swarm.unmanaged = []any{other}
	putService(t, e, cid(1), 201, definition("d1", nil))

	// An agent from before says nothing of it, and that is what is shown.
	alpha.says(t, reportedService(cid(1), "example", 1, "running", "healthy"))
	if one, listed := liveOf(t, e, cid(1)); one != "null" || listed != "null" {
		t.Errorf("%s %s", one, listed)
	}
	if s := theOnlySwarm(t, e); s.LiveAt != nil || s.Nodes[0].ChangedAt != nil || len(s.Unmanaged) != 1 || labelOf(t, s.Unmanaged[0].Live) != "null" {
		t.Errorf("%+v", s)
	}

	alpha.swarm.abilities = []any{"live"}
	alpha.swarm.nodes = []any{maps.Clone(alpha.swarm.nodes[0].(map[string]any))}
	alpha.swarm.nodes[0].(map[string]any)["changedAt"] = "2026-12-28T09:00:00Z"
	alpha.swarm.unmanaged = []any{with(other, liveFacts("other.example", nil))}
	e.Clock.Add(time.Second)
	alpha.says(t, with(reportedService(cid(1), "example", 1, "running", nil), liveFacts("first.example", nil)))
	first := e.Clock.Now()
	if one, listed := liveOf(t, e, cid(1)); one != "first.example" || listed != one {
		t.Errorf("%s %s", one, listed)
	}
	s := theOnlySwarm(t, e)
	if s.LiveAt == nil || !s.LiveAt.Equal(first) || s.Nodes[0].ChangedAt == nil || s.Nodes[0].ChangedAt.Hour() != 9 || !slices.Contains(s.Abilities, "live") {
		t.Errorf("%+v", s)
	}
	want := `{"labels":{"qits.platform.deployments.hostclaim":"other.example"},"image":"example:1","replicas":1,"ports":[{"published":443,"target":8443,"protocol":"tcp","mode":"host"}],` +
		`"networks":[{"name":"dev-net","address":"10.0.3.2"},{"name":null,"address":null}],"dns":["192.0.2.53"],"updatedAt":"2026-12-28T10:00:00.123456Z"}`
	if got := string(s.Unmanaged[0].Live); got != want {
		t.Errorf("%s", got)
	}

	// The next generation is asked for, and Swarm still has the version before: that is live.
	putService(t, e, cid(1), 200, definition("d2", nil))
	if one, listed := liveOf(t, e, cid(1)); one != "first.example" || listed != one || viewService(t, e, cid(1)).Running != nil {
		t.Errorf("%s %s", one, listed)
	}

	// The same report again is a new look all the same.
	e.Clock.Add(10 * time.Second)
	alpha.report(t)
	if s := theOnlySwarm(t, e); !s.LiveAt.Equal(e.Clock.Now()) {
		t.Errorf("%s, and it is %s", s.LiveAt, e.Clock.Now())
	}
	// Swarm does not answer an agent that calls: the facts stay, and their age shows.
	last := e.Clock.Now()
	alpha.swarm.silent = true
	for range 3 {
		e.Clock.Add(20 * time.Second)
		alpha.report(t)
	}
	if s := theOnlySwarm(t, e); s.Away || s.LiveAt == nil || !s.LiveAt.Equal(last) || labelOf(t, s.Unmanaged[0].Live) != "other.example" {
		t.Errorf("%+v", s)
	}
	if one, _ := liveOf(t, e, cid(1)); one != "first.example" {
		t.Error(one)
	}
	// The way back to an agent from before.
	alpha.swarm.silent, alpha.swarm.abilities, alpha.swarm.unmanaged = false, nil, []any{other}
	alpha.says(t, reportedService(cid(1), "example", 1, "running", nil))
	if one, _ := liveOf(t, e, cid(1)); one != "null" {
		t.Error(one)
	}
	if s := theOnlySwarm(t, e); s.LiveAt != nil || labelOf(t, s.Unmanaged[0].Live) != "null" {
		t.Errorf("%+v", s)
	}
}

// Facts that break a rule are not known. The service is there all the same.
func TestLiveFactsThatCannotBe(t *testing.T) {
	e, alpha := oneManager(t)
	alpha.swarm.abilities = []any{"live"}
	port := func(name string, value any) map[string]any {
		p := map[string]any{"published": 443, "target": 8443, "protocol": "tcp", "mode": "host"}
		p[name] = value
		return map[string]any{"ports": []any{p}}
	}
	for name, more := range map[string]map[string]any{
		"another label":     {"labels": map[string]any{hostclaim: "x", "com.example.token": "hush"}},
		"too much":          {"labels": map[string]any{hostclaim: strings.Repeat("x", 16<<10)}},
		"no port":           port("target", 70000),
		"no published port": port("published", 0),
		"another protocol":  port("protocol", "icmp"),
		"negative replicas": {"replicas": -1},
		"no labels":         {"labels": nil},
	} {
		alpha.swarm.unmanaged = []any{map[string]any{"name": "other", "application": "env:other", "image": "other:1", "live": liveFacts("x", more)}}
		status, _, raw := alpha.Call(t, "", "PUT", wantedPath, alpha.body(), alpha.headers(t)...)
		if status == http.StatusBadRequest { // the document itself forbids it
			continue
		}
		if s := theOnlySwarm(t, e); status != http.StatusOK || len(s.Unmanaged) != 1 || labelOf(t, s.Unmanaged[0].Live) != "null" {
			t.Errorf("%s: %d %s %+v", name, status, raw, s)
		}
	}
}

func TestTheNetworksThatTheCleanupKeeps(t *testing.T) {
	e, alpha, beta := twoManagers(t)
	type list struct{ Cleanup map[string]json.RawMessage }
	networks := func(m *machine) string {
		t.Helper()
		var out list
		m.Must(t, "", "GET", wantedPath, nil, &out, m.headers(t)...)
		return string(out.Cleanup["networks"])
	}
	if a, b := networks(alpha), networks(beta); a != "[]" || b != "null" {
		t.Errorf("%s, and of the other manager %s", a, b)
	}
	putService(t, e, cid(1), 201, definition("d1", map[string]any{"networks": []any{map[string]any{"name": "net-a"}, map[string]any{"name": "net-b"}},
		"dns": map[string]any{"resolver": map[string]any{"service": "dns", "network": "net-dns"}}}))
	put(t, e, cid(2), request(100, map[string]any{"node": "beta", "network": "net-c"})) // on another machine of the swarm
	put(t, e, cid(3), request(100, map[string]any{"node": "beta"}))
	if _, err := e.Pool.Exec(t.Context(), `INSERT INTO node_share (node_id, network, subnet, ports, dns, set_at, set_by) VALUES ($1, 'net-shared', '10.232.0.0/20', '{443}', NULL, now(), 'x')`, testkit.ID(1)); err != nil {
		t.Fatal(err)
	}
	if got := networks(alpha); got != `["net-a","net-b","net-c","net-dns","net-shared"]` {
		t.Error(got)
	}
	// The version that can be put back needs its networks too.
	alpha.says(t, reportedService(cid(1), "example", 1, "running", "healthy"))
	putService(t, e, cid(1), 200, definition("d2", map[string]any{"networks": []any{map[string]any{"name": "net-a"}}}))
	if got := networks(alpha); got != `["net-a","net-b","net-c","net-dns","net-shared"]` {
		t.Error(got)
	}
	alpha.cleans(t, map[string]any{"found": []any{map[string]any{"kind": "network", "id": "n1", "name": "net-x", "sizeBytes": nil, "ownBytes": nil, "state": "due", "unusedForSeconds": 90000}},
		"removals": []any{map[string]any{"id": rid(1), "kind": "network", "name": "net-y", "at": e.Clock.Now(), "freedBytes": nil, "problem": nil}}})
	if c := cleanupOf(t, e, "alpha"); len(c.Found) != 1 || c.Found[0].Kind != "network" || c.DueCount != 1 || c.DueBytes != 0 || len(c.Removals) != 1 || c.Removals[0].Kind != "network" || c.Removed != 1 {
		t.Errorf("%+v", c)
	}
	// A control service from before knows no such kind, and must be able to come back: where it reads there is none (TestTheWayBack did that with its code).
	if n := count(t, e, "cleanup_removal"); n != 0 || count(t, e, "cleanup_network_removal") != 1 {
		t.Errorf("%d removals are where a control service from before reads them", n)
	}
	var found string
	if err := e.Pool.QueryRow(t.Context(), "SELECT found::text FROM node_cleanup").Scan(&found); err != nil || found != "[]" {
		t.Errorf("%s %v", found, err)
	}
	e.Quiet(t)
	first := written(t, e)
	alpha.report(t)
	if again := written(t, e); again != first {
		t.Errorf("%s was written again: %s", first, again)
	}
	e.Clock.Add(31 * 24 * time.Hour)
	cleanUp(t, e)
	if n := count(t, e, "cleanup_network_removal"); n != 0 {
		t.Errorf("%d old ones are stored", n)
	}
}
