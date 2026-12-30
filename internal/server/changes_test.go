package server_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/bus"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// told are the NodesChanged since the last call, each as "node change,change; node ...", with the numbers of
// the nodes.
func told(t *testing.T, e *testkit.Env) (out []string) {
	t.Helper()
	for _, event := range e.Events.Take(bus.NodesChanged) {
		raw, err := json.Marshal(event.Payload)
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Nodes []struct {
				NodeID  string
				Changes []string
			}
		}
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatal(err)
		}
		var all []string
		for _, n := range payload.Nodes {
			all = append(all, strings.TrimLeft(n.NodeID[len(n.NodeID)-3:], "0")+" "+strings.Join(n.Changes, ","))
		}
		out = append(out, strings.Join(all, "; "))
	}
	return out
}

// rest is what is told later, once after has passed.
func rest(t *testing.T, e *testkit.Env, after time.Duration) []string {
	t.Helper()
	e.Clock.Add(after)
	if err := e.Nodes.TellRest(t.Context()); err != nil {
		t.Fatal(err)
	}
	return told(t, e)
}

func TestWhatIsTold(t *testing.T) {
	h := atHome(t)
	path := func(way map[string]any) func() {
		return func() {
			way["peer"], way["since"] = testkit.ID(1), h.Clock.Now()
			h.Report(t, testkit.ID(4), "far", 27812, []string{"192.168.1.5"}, way)
		}
	}
	must := func(method, path, body string) func() {
		return func() { h.Must(t, admin, method, "/nodes/api/"+path, body, nil) }
	}
	for _, c := range []struct {
		what string
		do   func()
		want string
	}{
		{"the same report again", func() { h.reports(4, "far", "lan 192.168.1.5") }, ""},
		{"another address", func() { h.reports(4, "far", "lan 192.168.1.6") }, "4 report"},
		{"the first path", path(map[string]any{"way": "none"}), "4 paths,report"},
		{"another path", path(map[string]any{"way": "gateway", "gateway": testkit.ID(1)}), "4 paths"},
		{"the same path since later", path(map[string]any{"way": "gateway", "gateway": testkit.ID(1)}), ""},
		{"a problem", path(map[string]any{"way": "gateway", "gateway": testkit.ID(1), "problem": "loses large packets"}), "4 paths"},
		{"the ports", must("PUT", "nodes/far/allowed-ports", `{"ports":[]}`), "4 settings"},
		{"the memory", must("PUT", "nodes/far/memory-limit", `{"memoryLimitMb":256}`), "4 settings"},
		{"the public addresses", must("PUT", "nodes/hub/public-addresses", `{"addresses":[{"address":"203.0.113.7","port":27812}]}`), "1 settings"},
		{"a suggestion", func() { h.reports(2, "laptop", "lan 192.168.1.20", result{3, "192.168.1.5", 850}) }, "2 suggestions; 3 suggestions"},
		{"the same with another time", func() { h.reports(2, "laptop", "lan 192.168.1.20", result{3, "192.168.1.5", 700}) }, ""},
		{"it is gone", func() { h.reports(2, "laptop", "lan 192.168.1.20", result{3, "192.168.1.5", 0}) }, "2 suggestions; 3 suggestions"},
		{"a direct connection", must("PUT", "direct-connections/laptop/nas", `{"address":"192.168.1.5"}`), "2 direct-connections; 3 direct-connections"},
		{"it is ended", must("DELETE", "direct-connections/laptop/nas", ""), "2 direct-connections; 3 direct-connections"},
		{"a name", func() { h.Sync(t, "hub", "laptop", "nas", "away") }, "4 name"},
		{"no new name", func() { h.Sync(t, "hub", "laptop", "nas", "away") }, ""},
		{"no name any more", func() { h.Sync(t, "hub", "laptop", "nas", "Not a label") }, "4 name"},
		{"still none, of another target name", func() { h.Sync(t, "hub", "laptop", "nas", "No label") }, "4 name"},
		{"a new target", func() { h.Sync(t, "hub", "laptop", "nas", "far", "new") }, "4 name; 5 name"},
		{"an invitation", func() { h.Token(t, "new") }, "5 invitation"},
		{"it is taken back", must("DELETE", "nodes/new/join-token", ""), "5 invitation"},
		{"a removal", must("DELETE", "nodes/far", ""), "4 removed"},
		{"a new name here", must("PUT", "nodes/new/name", `{"name":"newer"}`), "5 name"},
		{"a deleted target", func() { h.Sync(t, "hub", "laptop", "nas", "far") }, ""},
		{"a deleted node", must("DELETE", "nodes/newer/entry", ""), "5 deleted"},
		{"a refused call", func() {
			h.Refused(t, 404, "unknown-node", admin, "PUT", "/nodes/api/nodes/nowhere/memory-limit", `{"memoryLimitMb":256}`)
		}, ""},
	} {
		h.Quiet(t)
		c.do()
		if got := strings.Join(told(t, h.Env), " | "); got != c.want {
			t.Errorf("%s: %q, want %q", c.what, got, c.want)
		}
	}

	token := h.Token(t, "far")
	h.Quiet(t)
	h.Must(t, "", "POST", "/join", testkit.JoinBody(token, "far-again"), nil)
	if got := told(t, h.Env); fmt.Sprint(got) != "[4 joined]" {
		t.Errorf("a join: %q", got)
	}
}

// The payload has ids and names of changes, and nothing else.
func TestThePayloadOfNodesChanged(t *testing.T) {
	h := atHome(t)
	h.Quiet(t)
	h.reports(2, "laptop", "lan 192.168.1.77")
	events := h.Events.Take()
	if len(events) != 1 {
		t.Fatalf("events %+v", events)
	}
	raw, err := json.Marshal(events[0].Payload)
	if want := `{"nodes":[{"nodeId":"` + testkit.ID(2) + `","changes":["report"]}]}`; err != nil || string(raw) != want || events[0].Name != "NodesChanged" || events[0].Description != "changed nodes: 1" {
		t.Errorf("%s %q %s", events[0].Name, events[0].Description, raw)
	}
}

// A path that flaps, on every node at once, makes one event a minute.
func TestAFlappingPathIsBounded(t *testing.T) {
	h := atHome(t)
	h.Quiet(t)
	ways := []map[string]any{{"way": "none"}, {"way": "gateway", "gateway": testkit.ID(1)}}
	var events []string
	const minutes = 10
	for second := 0; second < minutes*60; second += 5 {
		for i, name := range []string{"laptop", "nas", "far"} {
			way := ways[second/5%2]
			way["peer"], way["since"] = testkit.ID(1), h.Clock.Now()
			h.Report(t, testkit.ID(i+2), name, 27812, []string{"192.168.1.20"}, way)
		}
		events = append(events, rest(t, h.Env, 5*time.Second)...)
	}
	if len(events) != minutes+1 { // the first at once, and then one at the end of each minute
		t.Errorf("%d events in %d minutes: %q", len(events), minutes, events)
	}
	if last := events[len(events)-1]; last != "2 paths; 3 paths; 4 paths" {
		t.Errorf("the last one: %s", last)
	}
}

// What people do is told within 5 seconds, and takes along what else has waited.
func TestAChangeByPeopleWaitsLittle(t *testing.T) {
	h := atHome(t)
	h.Quiet(t)
	ports := func() {
		h.Must(t, admin, "PUT", "/nodes/api/nodes/laptop/allowed-ports", `{"ports":[]}`, nil)
	}
	want := func(what string, got []string, want string) {
		t.Helper()
		if fmt.Sprint(got) != want {
			t.Errorf("%s: %q, want %s", what, got, want)
		}
	}
	ports()
	want("at once", told(t, h.Env), "[2 settings]")
	h.reports(4, "far", "lan 192.168.1.6")
	want("a report waits", rest(t, h.Env, 6*time.Second), "[]")
	h.Clock.Add(-2 * time.Second)
	ports()
	ports()
	want("4 seconds", told(t, h.Env), "[]")
	want("5 seconds", rest(t, h.Env, time.Second), "[2 settings; 4 report]")
	want("nothing is left", rest(t, h.Env, time.Hour), "[]")
	ports()
	told(t, h.Env)
	ports()
	want("a clock that was set back", rest(t, h.Env, -time.Hour), "[2 settings]")
}

// Two tasks run at once during a deployment, and what one left the other tells, once.
func TestTwoTasksTellOnce(t *testing.T) {
	h := atHome(t)
	h.Quiet(t)
	h.Must(t, admin, "PUT", "/nodes/api/nodes/laptop/allowed-ports", `{"ports":[]}`, nil)
	h.Must(t, admin, "PUT", "/nodes/api/nodes/nas/allowed-ports", `{"ports":[]}`, nil)
	told(t, h.Env)
	h.Clock.Add(5 * time.Second)
	second := nodes.New(&nodes.Nodes{Pool: h.Pool, Targets: h.System, Network: nodes.Default, Domain: testkit.Domain, Now: h.Clock.Now, Random: h.Random,
		Log: h.Nodes.Log, Announce: h.Nodes.Announce, Changed: h.Nodes.Changed})
	done := make(chan error)
	for _, task := range []*nodes.Nodes{h.Nodes, second, h.Nodes, second} {
		go func() { done <- task.TellRest(t.Context()) }()
	}
	for range 4 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if got := told(t, h.Env); fmt.Sprint(got) != "[3 settings]" {
		t.Errorf("told %q", got)
	}
}
