package server_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

type ref struct{ ID, Target string }

type connection struct {
	Caller, Callee        ref
	Address, AddressState string
	Port, DialledPort     *int
	DefinedBy             string
}

func connections(t *testing.T, e *testkit.Env) (out []connection) {
	t.Helper()
	e.Must(t, admin, "GET", "/nodes/api/direct-connections", nil, &out)
	return out
}

// three joins laptop, nas and box, the nodes 1 to 3.
func three(t *testing.T) *testkit.Env {
	t.Helper()
	e := testkit.Start(t)
	e.Sync(t, "laptop", "nas", "box")
	for _, name := range []string{"laptop", "nas", "box"} {
		e.Join(t, name, name)
	}
	return e
}

func tagOf(t *testing.T, e *testkit.Env, id int, name string) string {
	t.Helper()
	_, header, _ := e.Call(t, "", "GET", "/nodes/api/agent/peers", nil, e.Agent(t, testkit.ID(id), name)...)
	return header.Get("ETag")
}

// to is the direct connection with peer in the list of a node, as "caller address port".
func to(t *testing.T, e *testkit.Env, id int, name string, peer int) string {
	t.Helper()
	for _, p := range peers(t, e, id, name).Peers {
		if p.ID == testkit.ID(peer) {
			if p.Direct == nil {
				return "none"
			}
			return fmt.Sprintf("%s %s %d", p.Direct.Caller[len(p.Direct.Caller)-1:], p.Direct.Address, p.Direct.Port)
		}
	}
	return "no peer"
}

func TestAnAgentReportsItsMachine(t *testing.T) {
	e := three(t)
	path := "/nodes/api/agent/report"
	if n := get(t, e, "laptop"); n.Report != nil {
		t.Errorf("before: %+v", n.Report)
	}
	before := tagOf(t, e, 2, "nas")
	e.Must(t, "", "PUT", path, `{"agentVersion":"dev","port":27812,"wsl2Nat":true,"later":1,"paths":[],"addresses":[
		{"address":"192.168.1.20","interface":"enp3s0","kind":"lan"},
		{"address":"2a01:4f8::20","interface":"Ethernet 2","kind":"public"},
		{"address":"100.64.3.4","interface":"wwan0","kind":"other"}]}`, nil, e.Agent(t, testkit.ID(1), "laptop")...)
	n := get(t, e, "laptop")
	if r := n.Report; r == nil || !r.ReportedAt.Equal(e.Clock.Now()) || r.AgentVersion != "dev" || r.Port != 27812 || !r.Wsl2Nat ||
		fmt.Sprint(r.Addresses) != "[{100.64.3.4 wwan0 other} {192.168.1.20 enp3s0 lan} {2a01:4f8::20 Ethernet 2 public}]" {
		t.Errorf("report %+v", r)
	}
	if len(n.PublicAddresses) != 0 || peers(t, e, 2, "nas").Peers[0].Role != "node" {
		t.Error("a reported address makes a gateway")
	}
	if tagOf(t, e, 2, "nas") != before {
		t.Error("a report that no list shows changes the lists")
	}
	// The next one replaces it.
	e.Clock.Add(time.Hour)
	e.Report(t, testkit.ID(1), "laptop", 27813, []string{"192.168.1.21"})
	if r := get(t, e, "laptop").Report; !r.ReportedAt.Equal(e.Clock.Now()) || r.AgentVersion != testkit.AgentVersion || r.Port != 27813 || r.Wsl2Nat || len(r.Addresses) != 1 {
		t.Errorf("report %+v", r)
	}

	refused := func(what string, body any) {
		t.Helper()
		before := t.Failed()
		if e.Refused(t, 400, "invalid-request", "", "PUT", path, body, e.Agent(t, testkit.ID(1), "laptop")...); t.Failed() && !before {
			t.Error("this was:", what)
		}
	}
	for _, address := range []string{"", "x", "127.0.0.1", "::1", "169.254.1.1", "fe80::1", "fe80::1%eth0", "0.0.0.0", "224.0.0.1", "255.255.255.255", "100.97.0.3", "192.168.1.1/24", "::ffff:10.0.0.1"} {
		refused(address, testkit.ReportBody(27812, []string{address}))
	}
	refused("twice", testkit.ReportBody(27812, []string{"10.0.0.1", "10.0.0.1"}))
	var many []string
	for i := range 33 {
		many = append(many, fmt.Sprint("10.0.0.", i+1))
	}
	refused("too many", testkit.ReportBody(27812, many))
	for _, version := range []any{nil, "", "v1", "2026.1224", "2026.0919.1", "2026.1224.0930", "2026.1224.93000 ", "2026.1224.93000\n", "2026.1224.9300000", "DEV", 1} {
		body := testkit.ReportBody(27812, nil)
		body["agentVersion"] = version
		refused(fmt.Sprintf("the version %q", version), body)
	}
	refused("no port", testkit.ReportBody(0, nil))
	refused("nothing", "{}")
	refused("too large", strings.Repeat(" ", 600<<10))
	with := func(field string, value any) map[string]any {
		body := testkit.ReportBody(27812, []string{"10.0.0.1"})
		body["addresses"].([]any)[0].(map[string]any)[field] = value
		return body
	}
	refused("a private public address", with("kind", "public"))
	refused("an unknown kind", with("kind", "tunnel"))
	refused("no kind", with("kind", nil))
	refused("no interface", with("interface", ""))
	refused("a long interface", with("interface", strings.Repeat("a", 65)))
	refused("two lines", with("interface", "a\nb"))
	if r := get(t, e, "laptop").Report; r.AgentVersion != testkit.AgentVersion || r.Port != 27813 || len(r.Addresses) != 1 {
		t.Errorf("a refused report changes it: %+v", r)
	}
	e.Refused(t, 401, "agent-refused", "", "PUT", path, testkit.ReportBody(1, nil), e.Agent(t, testkit.ID(1), "nas")...)

	// Another machine, or none: nothing is known of it.
	e.Join(t, "laptop", "new laptop")
	if n := get(t, e, "laptop"); n.Report != nil {
		t.Errorf("a new machine has the old one's report: %+v", n.Report)
	}
	e.Report(t, testkit.ID(1), "new laptop", 27812, []string{"10.0.0.1"})
	e.Must(t, admin, "DELETE", "/nodes/api/nodes/laptop", nil, &n)
	if n.Report != nil {
		t.Errorf("a removed one: %+v", n.Report)
	}
}

func TestADirectConnection(t *testing.T) {
	e := three(t)
	path := "/nodes/api/direct-connections/laptop/nas"
	e.Report(t, testkit.ID(2), "nas", 27812, []string{"192.168.1.5", "10.0.0.5"})
	before := tagOf(t, e, 3, "box")
	var c connection
	e.Must(t, "qits:agent", "PUT", path, `{"address":"192.168.1.5"}`, &c)
	if c.Caller != (ref{testkit.ID(1), "laptop"}) || c.Callee != (ref{testkit.ID(2), "nas"}) || c.Address != "192.168.1.5" ||
		c.Port != nil || *c.DialledPort != 27812 || c.AddressState != "reported" || c.DefinedBy != "a-qits:agent" {
		t.Errorf("connection %+v", c)
	}
	// Both ends learn who calls and where, and nobody else does.
	equal(t, []string{to(t, e, 1, "laptop", 2), to(t, e, 2, "nas", 1), to(t, e, 3, "box", 1), to(t, e, 3, "box", 2)},
		[]string{"1 192.168.1.5 27812", "1 192.168.1.5 27812", "none", "none"})
	if tagOf(t, e, 3, "box") == before {
		t.Error("it is no change of the lists")
	}
	if self := peers(t, e, 2, "nas").Self; len(self.AllowedPorts) != 0 {
		t.Errorf("it opens ports: %+v", self)
	}

	// The callee's port moves with its report, unless one was given.
	revision := peers(t, e, 1, "laptop").Peers[0].Revision
	e.Report(t, testkit.ID(2), "nas", 30000, []string{"192.168.1.5"})
	equal(t, []string{to(t, e, 1, "laptop", 2), to(t, e, 2, "nas", 1)}, []string{"1 192.168.1.5 30000", "1 192.168.1.5 30000"})
	if peers(t, e, 1, "laptop").Peers[0].Revision == revision {
		t.Error("the entry has its old revision")
	}
	e.Must(t, "qits:desk", "PUT", path, `{"address":"192.168.1.5","port":40000}`, nil)
	e.Report(t, testkit.ID(2), "nas", 27812, []string{"192.168.1.5"})
	equal(t, []string{to(t, e, 1, "laptop", 2)}, []string{"1 192.168.1.5 40000"})

	// The address is reported no more: it is marked, and stays.
	e.Report(t, testkit.ID(2), "nas", 27812, []string{"192.168.1.6"})
	if c := connections(t, e); len(c) != 1 || c[0].AddressState != "no-longer-reported" || to(t, e, 1, "laptop", 2) != "1 192.168.1.5 40000" {
		t.Errorf("connections %+v", c)
	}

	// One for each pair: the other direction replaces it.
	e.Must(t, admin, "PUT", "/nodes/api/direct-connections/nas/laptop", `{"address":"10.1.1.1"}`, &c)
	if c.AddressState != "free" || c.DialledPort != nil || len(connections(t, e)) != 1 {
		t.Errorf("connection %+v", c)
	}
	equal(t, []string{to(t, e, 1, "laptop", 2)}, []string{"none"}) // no port is known yet
	e.Report(t, testkit.ID(1), "laptop", 5000, nil)
	equal(t, []string{to(t, e, 1, "laptop", 2)}, []string{"2 10.1.1.1 5000"})

	// It outlives the node's absence.
	e.Must(t, admin, "DELETE", "/nodes/api/nodes/laptop", nil, nil)
	if len(connections(t, e)) != 1 {
		t.Error("it is gone with the node's keys")
	}
	e.Join(t, "laptop", "laptop")
	e.Report(t, testkit.ID(1), "laptop", 5001, nil)
	equal(t, []string{to(t, e, 2, "nas", 1)}, []string{"2 10.1.1.1 5001"})

	revision = peers(t, e, 1, "laptop").Peers[0].Revision
	e.Must(t, admin, "DELETE", path, nil, nil) // in either order
	if peers(t, e, 1, "laptop").Peers[0].Revision == revision || to(t, e, 1, "laptop", 2) != "none" || len(connections(t, e)) != 0 {
		t.Error("it is not gone")
	}
	e.Refused(t, 404, "no-direct-connection", admin, "DELETE", path, nil)

	e.Must(t, admin, "PUT", path, `{"address":"10.1.1.1","port":1}`, nil)
	if err := e.Nodes.TargetDeleted(t.Context(), testkit.ID(2)); err != nil || len(connections(t, e)) != 0 {
		t.Errorf("a deleted target keeps it, %v", err)
	}
}

func TestWhoMayDefineADirectConnection(t *testing.T) {
	e := three(t)
	e.Report(t, testkit.ID(2), "nas", 27812, []string{"192.168.1.5"})
	path := "/nodes/api/direct-connections/laptop/nas"
	for _, role := range []string{"qits:desk", "qits:agent"} {
		e.Must(t, role, "PUT", path, `{"address":"192.168.1.5","port":7}`, nil)
		e.Refused(t, 409, "address-not-reported", role, "PUT", path, `{"address":"192.168.1.6"}`)
		// The caller's own address is not the callee's.
		e.Refused(t, 409, "address-not-reported", role, "PUT", "/nodes/api/direct-connections/nas/laptop", `{"address":"192.168.1.5"}`)
		e.Must(t, role, "GET", "/nodes/api/direct-connections", nil, nil)
		e.Must(t, role, "DELETE", path, nil, nil)
	}
	for _, role := range []string{"qits:admin", "qits:admin-agent", "qits:desk-admin"} {
		e.Must(t, role, "PUT", path, `{"address":"192.168.1.6"}`, nil)
	}
	for role, want := range map[string]int{"qits:user": 403, "": 401} {
		for _, call := range [][2]string{{"GET", "/nodes/api/direct-connections"}, {"PUT", path}, {"DELETE", path}, {"GET", "/nodes/api/nodes/nas/paths"}} {
			if status, _, _ := e.Call(t, role, call[0], call[1], `{"address":"192.168.1.5"}`); status != want {
				t.Errorf("%q %v: %d, want %d", role, call, status, want)
			}
		}
	}
	for _, body := range []string{"", "{}", `{"address":"x"}`, `{"address":"127.0.0.1"}`, `{"address":"100.97.0.2"}`, `{"address":"nas.example.org"}`, `{"address":"10.0.0.1","port":0}`, `{"address":"10.0.0.1","port":65536}`} {
		e.Refused(t, 400, "invalid-request", admin, "PUT", path, body)
	}
	e.Refused(t, 400, "invalid-request", admin, "PUT", "/nodes/api/direct-connections/nas/"+testkit.ID(2), `{"address":"10.0.0.1"}`)
	e.Refused(t, 404, "unknown-node", admin, "PUT", "/nodes/api/direct-connections/nas/nowhere", `{"address":"10.0.0.1"}`)
	e.Refused(t, 404, "unknown-node", admin, "DELETE", "/nodes/api/direct-connections/nowhere/nas", nil)
}

func TestAnAgentReportsItsWays(t *testing.T) {
	e := three(t)
	since := e.Clock.Now().Add(-time.Minute).Format(time.RFC3339)
	way := func(peer int, way string, more ...string) map[string]any {
		out := map[string]any{"peer": testkit.ID(peer), "way": way, "since": since}
		for i := 0; i < len(more); i += 2 {
			out[more[i]] = more[i+1]
		}
		return out
	}
	ways := func(target string) string {
		t.Helper()
		_, _, raw := e.Call(t, admin, "GET", "/nodes/api/nodes/"+target+"/paths", nil)
		var out []struct {
			Peer    ref
			Way     string
			Gateway *ref
			Since   time.Time
			Problem *string
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, p := range out {
			line := p.Peer.Target + " " + p.Way
			if p.Gateway != nil {
				line += " " + p.Gateway.Target
			}
			if p.Problem != nil {
				line += " (" + *p.Problem + ")"
			}
			if !p.Since.Equal(e.Clock.Now().Add(-time.Minute)) {
				t.Errorf("since %s", p.Since)
			}
			lines = append(lines, line)
		}
		return strings.Join(lines, ", ")
	}
	before := tagOf(t, e, 2, "nas")
	e.Report(t, testkit.ID(1), "laptop", 27812, nil, way(2, "gateway", "gateway", testkit.ID(3), "problem", "no answer from 192.168.1.5"), way(3, "direct"),
		way(9, "none"), way(1, "none")) // a node that left, and itself
	if got := ways("laptop"); got != "box direct, nas gateway box (no answer from 192.168.1.5)" {
		t.Error(got)
	}
	if got := ways("nas"); got != "" {
		t.Error(got)
	}
	if tagOf(t, e, 2, "nas") != before {
		t.Error("a way changes the lists")
	}
	for _, wrong := range []map[string]any{
		way(2, "gateway"), way(2, "direct", "gateway", testkit.ID(3)), way(2, "tunnel"), way(2, "none", "since", ""),
		way(2, "none", "problem", strings.Repeat("a", 201)), way(2, "none", "problem", "a\nb"), {"peer": testkit.ID(2), "way": "none"}, {"peer": testkit.ID(2), "since": since},
	} {
		e.Refused(t, 400, "invalid-request", "", "PUT", "/nodes/api/agent/report", testkit.ReportBody(1, nil, wrong), e.Agent(t, testkit.ID(1), "laptop")...)
	}
	e.Refused(t, 400, "invalid-request", "", "PUT", "/nodes/api/agent/report", testkit.ReportBody(1, nil, way(2, "none"), way(2, "none")), e.Agent(t, testkit.ID(1), "laptop")...)
	e.Must(t, admin, "DELETE", "/nodes/api/nodes/box", nil, nil)
	if got := ways("laptop"); got != "" {
		t.Errorf("ways through a node that left: %s", got)
	}
	e.Refused(t, 404, "unknown-node", admin, "GET", "/nodes/api/nodes/nowhere/paths", nil)
}

// Who cannot make a connection cannot take it away.
func TestAConnectionToAFreeAddressIsTheAdmins(t *testing.T) {
	e := three(t)
	e.Report(t, testkit.ID(2), "nas", 27812, []string{"192.168.1.5"})
	path, back := "/nodes/api/direct-connections/laptop/nas", "/nodes/api/direct-connections/nas/laptop"
	adminOnly := func(want bool) {
		t.Helper()
		var list []struct{ AdminOnly *bool }
		e.Must(t, "qits:desk", "GET", "/nodes/api/direct-connections", nil, &list)
		if len(list) != 1 || list[0].AdminOnly == nil || *list[0].AdminOnly != want {
			t.Errorf("list %+v, want adminOnly %t", list, want)
		}
	}
	e.Must(t, "qits:desk-admin", "PUT", path, `{"address":"10.9.9.9"}`, nil)
	adminOnly(true)
	for _, role := range []string{"qits:desk", "qits:agent"} {
		e.Report(t, testkit.ID(1), "laptop", 27812, []string{"192.168.1.20"})
		e.Refused(t, 409, "admin-only", role, "PUT", path, `{"address":"192.168.1.5"}`)
		e.Refused(t, 409, "admin-only", role, "PUT", back, `{"address":"192.168.1.20"}`)
		e.Refused(t, 409, "admin-only", role, "DELETE", path, nil)
		e.Refused(t, 409, "admin-only", role, "DELETE", back, nil)
	}
	if got := to(t, e, 1, "laptop", 2); got != "1 10.9.9.9 27812" {
		t.Errorf("it is changed: %s", got)
	}
	// With a reported address it is everybody's.
	e.Must(t, admin, "PUT", path, `{"address":"192.168.1.5"}`, nil)
	adminOnly(false)
	e.Must(t, "qits:agent", "DELETE", path, nil, nil)
	e.Must(t, admin, "PUT", path, `{"address":"10.9.9.9"}`, nil)
	e.Must(t, "qits:admin-agent", "DELETE", back, nil, nil)
}
