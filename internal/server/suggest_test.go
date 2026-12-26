package server_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/bus"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

type suggestion struct {
	ID              string
	Caller, Callee  ref
	Address, State  string
	Port            int
	RoundTripMicros int
	TestedAt        time.Time
	DecidedBy       *string
}

func suggestions(t *testing.T, e *testkit.Env) (out []suggestion) {
	t.Helper()
	e.Must(t, "qits:desk", "GET", "/nodes/api/suggestions", nil, &out)
	return out
}

// open are the open ones, as "caller>callee address".
func open(t *testing.T, e *testkit.Env) string {
	t.Helper()
	var lines []string
	for _, s := range suggestions(t, e) {
		if s.State == "open" {
			lines = append(lines, s.Caller.Target+">"+s.Callee.Target+" "+s.Address)
		}
	}
	return strings.Join(lines, ", ")
}

// home is a gateway in the internet, and laptop, nas and far, the nodes 2 to 4. The gateway sees laptop and
// nas at one address, and far at another.
type home struct {
	*testkit.Env
	t *testing.T
}

func atHome(t *testing.T) home {
	t.Helper()
	e := testkit.Start(t)
	e.Sync(t, "hub", "laptop", "nas", "far")
	e.Gateway(t, "hub")
	for _, name := range []string{"hub", "laptop", "nas", "far"} {
		e.Join(t, name, name)
	}
	h := home{e, t}
	h.sees("198.51.100.1", "198.51.100.1", "198.51.100.2")
	h.reports(2, "laptop", "lan 192.168.1.20")
	h.reports(3, "nas", "lan 192.168.1.5")
	h.reports(4, "far", "lan 192.168.1.5")
	return h
}

// sees says at which outside addresses the gateway sees the nodes 2, 3, ...
func (h home) sees(outside ...string) {
	h.t.Helper()
	var paths []map[string]any
	for i, address := range outside {
		paths = append(paths, map[string]any{"peer": testkit.ID(i + 2), "way": "gateway", "gateway": testkit.ID(1), "since": h.Clock.Now(), "seenAt": address})
	}
	h.Report(h.t, testkit.ID(1), "hub", 27812, []string{"10.0.0.1"}, paths...)
}

// result is a test's: peer, address, and the round trip, 0 for no answer.
type result struct {
	peer    int
	address string
	micros  int
}

// reports sends a node's addresses, "kind address" each separated by commas, and the results of its tests.
func (h home) reports(id int, name, addresses string, results ...result) {
	h.t.Helper()
	body := testkit.ReportBody(27812, nil)
	var list, tests []any
	for _, a := range strings.Split(addresses, ", ") {
		if kind, address, ok := strings.Cut(a, " "); ok {
			list = append(list, map[string]any{"address": address, "interface": "eth0", "kind": kind})
		}
	}
	for _, r := range results {
		test := map[string]any{"peer": testkit.ID(r.peer), "address": r.address, "port": 27812, "testedAt": h.Clock.Now()}
		if r.micros > 0 {
			test["roundTripMicros"] = r.micros
		}
		tests = append(tests, test)
	}
	if list != nil {
		body["addresses"] = list
	}
	body["tests"] = tests
	body["wsl2Nat"] = name == "wsl"
	h.Must(h.t, "", "PUT", "/nodes/api/agent/report", body, nil, h.Agent(h.t, testkit.ID(id), name)...)
}

// asked is what a node is to test, as "peer address,address".
func (h home) asked(id int, name string) string {
	h.t.Helper()
	var lines []string
	for _, p := range peers(h.t, h.Env, id, name).Peers {
		if p.Test != nil {
			lines = append(lines, fmt.Sprintf("%s %s", str(p.Name), strings.Join(p.Test.Addresses, ",")))
			if p.Test.Port != 27812 {
				h.t.Errorf("port %d", p.Test.Port)
			}
		}
	}
	return strings.Join(lines, "; ")
}

func TestWhichNodesTestEachOther(t *testing.T) {
	h := atHome(t)
	want := func(what string, asked ...string) {
		t.Helper()
		for i, name := range []string{"hub", "laptop", "nas", "far"} {
			if got := h.asked(i+1, name); got != asked[i] {
				t.Errorf("%s: %s is asked for %q, want %q", what, name, got, asked[i])
			}
		}
	}
	// Private addresses only behind the same outside address: elsewhere they are a stranger's.
	want("two at home", "", "nas 192.168.1.5", "laptop 192.168.1.20", "")
	h.reports(4, "far", "lan 192.168.1.5, public 2001:db8:4::1")
	want("one has a public address", "far 2001:db8:4::1", "nas 192.168.1.5; far 2001:db8:4::1", "laptop 192.168.1.20; far 2001:db8:4::1", "")
	h.sees("198.51.100.1", "198.51.100.3", "198.51.100.2")
	h.reports(4, "far", "lan 192.168.1.5")
	want("no two together", "", "", "", "")
	// What everybody seems to have is the gateway's own address translation.
	h.sees("172.17.0.1", "172.17.0.1", "172.17.0.1")
	want("behind Docker", "", "", "", "")
	h.sees("2001:db8:1:1::a", "2001:db8:1:1::b", "2001:db8:1:2::b")
	want("one IPv6 network", "", "nas 192.168.1.5", "laptop 192.168.1.20", "")
	// The gateway at home, which everybody dials at its public address already.
	h.sees("203.0.113.7", "198.51.100.1", "198.51.100.2")
	want("beside the gateway", "laptop 192.168.1.20", "hub 10.0.0.1", "", "")
	// Only a gateway is believed.
	h.sees()
	h.Report(t, testkit.ID(4), "far", 27812, nil, map[string]any{"peer": testkit.ID(2), "way": "none", "since": h.Clock.Now(), "seenAt": "198.51.100.1"},
		map[string]any{"peer": testkit.ID(3), "way": "none", "since": h.Clock.Now(), "seenAt": "198.51.100.1"})
	want("a node that is no gateway", "", "", "", "")

	h.sees("198.51.100.1", "198.51.100.1")
	h.Must(t, admin, "PUT", "/nodes/api/direct-connections/laptop/nas", `{"address":"10.9.9.9"}`, nil)
	want("connected", "", "", "", "")
	h.Must(t, admin, "DELETE", "/nodes/api/direct-connections/laptop/nas", nil, nil)
	want("no longer connected", "", "nas 192.168.1.5", "laptop 192.168.1.20", "")
}

// One direction is enough: a WSL2 calls a container on the NAS, which cannot call back.
func TestOneDirectionIsEnough(t *testing.T) {
	h := atHome(t)
	h.Join(t, "laptop", "wsl")
	h.sees("198.51.100.1", "198.51.100.1", "198.51.100.2")
	h.reports(2, "wsl", "lan 172.20.0.2")
	if got := h.asked(3, "nas"); got != "" {
		t.Errorf("the NAS is to call a WSL2: %s", got)
	}
	h.Events.Take(bus.DirectConnectionSuggested)
	before := h.Log.String()
	h.reports(3, "nas", "lan 192.168.1.5", result{2, "172.20.0.2", 0}) // it tried
	h.reports(2, "wsl", "lan 172.20.0.2", result{3, "192.168.1.5", 850})
	all := suggestions(t, h.Env)
	if len(all) != 1 || open(t, h.Env) != "laptop>nas 192.168.1.5" || all[0].Port != 27812 || all[0].RoundTripMicros != 850 || !all[0].TestedAt.Equal(h.Clock.Now()) {
		t.Fatalf("suggestions %+v", all)
	}
	if logged := strings.TrimPrefix(h.Log.String(), before); strings.Contains(logged, `"WARN"`) || strings.Contains(logged, `"ERROR"`) {
		t.Errorf("the direction that fails is reported: %s", logged)
	}
	events := h.Events.Take(bus.DirectConnectionSuggested)
	if len(events) != 1 || events[0].Description != "laptop can call nas directly at 192.168.1.5" {
		t.Fatalf("events %+v", events)
	}
	payload, err := json.Marshal(events[0].Payload)
	if want := fmt.Sprintf(`{"suggestionId":%q,"callerId":%q,"callerName":"laptop","calleeId":%q,"calleeName":"nas","address":"192.168.1.5","port":27812,"roundTripMicros":850}`,
		all[0].ID, testkit.ID(2), testkit.ID(3)); err != nil || string(payload) != want {
		t.Errorf("payload %s\nwant    %s", payload, want)
	}

	var made connection
	h.Must(t, "qits:agent", "POST", "/nodes/api/suggestions/"+all[0].ID+"/accept", nil, &made)
	if made.Caller.Target != "laptop" || made.Address != "192.168.1.5" || made.Port != nil || made.DefinedBy != "a-qits:agent" {
		t.Errorf("connection %+v", made)
	}
	equal(t, []string{to(t, h.Env, 2, "wsl", 3), to(t, h.Env, 3, "nas", 2)}, []string{"2 192.168.1.5 27812", "2 192.168.1.5 27812"})
}

func TestBothDirectionsAreOneSuggestion(t *testing.T) {
	h := atHome(t)
	h.reports(3, "nas", "lan 192.168.1.5", result{2, "192.168.1.20", 700})
	if got := open(t, h.Env); got != "nas>laptop 192.168.1.20" {
		t.Errorf("one works: %s", got)
	}
	id := suggestions(t, h.Env)[0].ID
	h.reports(2, "laptop", "lan 192.168.1.20", result{3, "192.168.1.5", 900})
	if got := open(t, h.Env); got != "laptop>nas 192.168.1.5" || suggestions(t, h.Env)[0].ID != id { // the lower id calls
		t.Errorf("both work: %s", got)
	}
	if n := len(h.Events.Take(bus.DirectConnectionSuggested)); n != 1 {
		t.Errorf("%d events", n)
	}
	// A gateway is called, whatever its id is.
	h.sees("203.0.113.7", "198.51.100.1", "198.51.100.2")
	h.reports(2, "laptop", "lan 192.168.1.20", result{1, "10.0.0.1", 300})
	h.Must(t, "", "PUT", "/nodes/api/agent/report", map[string]any{"agentVersion": "dev", "port": 27812, "wsl2Nat": false,
		"addresses": []any{map[string]any{"address": "10.0.0.1", "interface": "eth0", "kind": "lan"}},
		"paths":     []any{map[string]any{"peer": testkit.ID(2), "way": "gateway", "gateway": testkit.ID(1), "since": h.Clock.Now(), "seenAt": "203.0.113.7"}},
		"tests":     []any{map[string]any{"peer": testkit.ID(2), "address": "192.168.1.20", "port": 27812, "roundTripMicros": 200, "testedAt": h.Clock.Now()}},
	}, nil, h.Agent(t, testkit.ID(1), "hub")...)
	if got := open(t, h.Env); got != "laptop>hub 10.0.0.1" {
		t.Errorf("a gateway: %s", got)
	}
}

func TestASuggestionComesAndGoes(t *testing.T) {
	h := atHome(t)
	events := func(want int) {
		t.Helper()
		if got := h.Events.Take(bus.DirectConnectionSuggested); len(got) != want {
			t.Errorf("%d events, want %d", len(got), want)
		}
	}
	both := "lan 192.168.1.5, lan 192.168.1.6"
	passes := func(results ...result) { t.Helper(); h.reports(2, "laptop", "lan 192.168.1.20", results...) }
	h.reports(3, "nas", both)
	passes(result{3, "192.168.1.5", 0})
	passes(result{3, "192.168.1.99", 5}, result{4, "192.168.1.5", 5}) // it was not asked for these
	if got := open(t, h.Env); got != "" {
		t.Errorf("without a test that passed: %s", got)
	}
	passes(result{3, "192.168.1.5", 900}, result{3, "192.168.1.6", 500})
	if got := open(t, h.Env); got != "laptop>nas 192.168.1.6" {
		t.Errorf("the faster one: %s", got)
	}
	passes(result{3, "192.168.1.5", 400}, result{3, "192.168.1.6", 600})
	if got := suggestions(t, h.Env); got[0].Address != "192.168.1.6" || got[0].RoundTripMicros != 600 {
		t.Errorf("it stays where it is: %+v", got)
	}
	events(1)
	passes(result{3, "192.168.1.5", 0}, result{3, "192.168.1.6", 0})
	if got := suggestions(t, h.Env); len(got) != 0 {
		t.Errorf("its test failed: %+v", got)
	}
	passes(result{3, "192.168.1.5", 400})
	h.reports(3, "nas", "lan 192.168.1.6")
	if got := open(t, h.Env); got != "" {
		t.Errorf("its address is gone: %s", got)
	}
	h.reports(3, "nas", both)
	events(1) // 192.168.1.5, which came twice

	// Dismissed: also for the other address, which was known.
	id := suggestions(t, h.Env)[0].ID
	var s suggestion
	h.Must(t, "qits:desk", "POST", "/nodes/api/suggestions/"+id+"/dismiss", nil, &s)
	if s.State != "dismissed" || str(s.DecidedBy) != "a-qits:desk" {
		t.Errorf("dismissed: %+v", s)
	}
	h.Refused(t, 409, "suggestion-not-open", admin, "POST", "/nodes/api/suggestions/"+id+"/dismiss", nil)
	h.Refused(t, 409, "suggestion-not-open", admin, "POST", "/nodes/api/suggestions/"+id+"/accept", nil)
	passes(result{3, "192.168.1.5", 400}, result{3, "192.168.1.6", 400})
	if got := h.asked(2, "laptop") + h.asked(3, "nas") + open(t, h.Env); got != "" {
		t.Errorf("a dismissed one is back: %s", got)
	}
	events(0)
	h.reports(3, "nas", "lan 192.168.1.5, lan 192.168.1.7")
	if got := h.asked(2, "laptop"); got != "nas 192.168.1.7" {
		t.Errorf("a new address: %s", got)
	}
	passes(result{3, "192.168.1.7", 400})
	if got := open(t, h.Env); got != "laptop>nas 192.168.1.7" {
		t.Errorf("a new address: %s", got)
	}
	events(1)
	// Somebody connects them by hand meanwhile.
	h.Must(t, admin, "PUT", "/nodes/api/direct-connections/nas/laptop", `{"address":"10.1.1.1"}`, nil)
	if got := suggestions(t, h.Env); len(got) != 1 || got[0].ID != id {
		t.Errorf("connected by hand: %+v", got)
	}
}

func TestWhoMayDecideASuggestion(t *testing.T) {
	h := atHome(t)
	h.reports(2, "laptop", "lan 192.168.1.20", result{3, "192.168.1.5", 900})
	path := "/nodes/api/suggestions/" + suggestions(t, h.Env)[0].ID
	for role, want := range map[string]int{"qits:user": 403, "": 401} {
		for _, call := range [][2]string{{"GET", "/nodes/api/suggestions"}, {"POST", path + "/accept"}, {"POST", path + "/dismiss"}} {
			if status, _, _ := h.Call(t, role, call[0], call[1], nil); status != want {
				t.Errorf("%q %v: %d, want %d", role, call, status, want)
			}
		}
	}
	for _, id := range []string{"x", testkit.ID(77), "urn:uuid:" + testkit.ID(77)} {
		h.Refused(t, 404, "unknown-suggestion", admin, "POST", "/nodes/api/suggestions/"+id+"/accept", nil)
	}
	for _, wrong := range []string{
		`{"address":"10.0.0.1","port":1}`, `{"address":"x","port":1,"testedAt":"2026-01-05T08:00:00Z"}`, `{"address":"10.0.0.1","port":0,"testedAt":"2026-01-05T08:00:00Z"}`,
		`{"address":"10.0.0.1","port":1,"testedAt":"2026-01-05T08:00:00Z","roundTripMicros":0}`,
	} {
		h.Refused(t, 400, "invalid-request", "", "PUT", "/nodes/api/agent/report", `{"agentVersion":"dev","port":1,"wsl2Nat":false,"addresses":[],"paths":[],"tests":[`+wrong+`]}`, h.Agent(t, testkit.ID(2), "laptop")...)
	}
	// Another machine is no longer known to be there.
	h.Join(t, "nas", "new nas")
	if got := suggestions(t, h.Env); len(got) != 0 {
		t.Errorf("the called machine is replaced: %+v", got)
	}
}

// A time that cannot be written as JSON would end every answer that has it.
func TestTimesThatNobodyCanRead(t *testing.T) {
	h := atHome(t)
	report := func(since, testedAt string) string {
		return fmt.Sprintf(`{"agentVersion":"dev","port":27812,"wsl2Nat":false,"addresses":[{"address":"192.168.1.20","interface":"eth0","kind":"lan"}],
			"paths":[{"peer":%q,"way":"none","since":%q}],
			"tests":[{"peer":%q,"address":"192.168.1.5","port":27812,"roundTripMicros":9,"testedAt":%q}]}`, testkit.ID(3), since, testkit.ID(3), testedAt)
	}
	now := h.Clock.Now()
	good, at := now.Format(time.RFC3339), func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	send := func(body string, want int) {
		t.Helper()
		if status, _, answer := h.Call(t, "", "PUT", "/nodes/api/agent/report", body, h.Agent(t, testkit.ID(2), "laptop")...); status != want {
			t.Errorf("%s: %d %s, want %d", body, status, answer, want)
		}
	}
	for _, wrong := range []string{"9999-12-31T23:59:59-23:00", "0000-01-01T00:00:00+23:00", "1999-12-31T23:59:59Z", "2101-01-01T00:00:00Z", "2100-12-31T23:59:59-01:00"} {
		send(report(wrong, good), 400)
		send(report(good, wrong), 400)
	}
	send(report(good, at(61*time.Second)), 400)
	send(report(good, at(59*time.Second)), 204)
	send(report("2000-01-01T00:00:00Z", "2000-01-01T00:00:00Z"), 204)
	h.Must(t, admin, "GET", "/nodes/api/suggestions", nil, nil)
	h.Must(t, admin, "GET", "/nodes/api/nodes/laptop/paths", nil, nil)
}

// A link that comes and goes is told once a day, not each time.
func TestAnAlternatingLinkIsToldOnceADay(t *testing.T) {
	h := atHome(t)
	h.reports(3, "nas", "lan 192.168.1.5, lan 192.168.1.6")
	flap := func(address string, want int) {
		t.Helper()
		h.reports(2, "laptop", "lan 192.168.1.20", result{3, address, 0})
		if got := open(t, h.Env); got != "" {
			t.Errorf("open: %s", got)
		}
		h.reports(2, "laptop", "lan 192.168.1.20", result{3, address, 900})
		if got := open(t, h.Env); got != "laptop>nas "+address {
			t.Errorf("open: %s", got)
		}
		if got := len(h.Events.Take(bus.DirectConnectionSuggested)); got != want {
			t.Errorf("%s: %d events, want %d", address, got, want)
		}
	}
	flap("192.168.1.5", 1)
	flap("192.168.1.5", 0)
	flap("192.168.1.6", 1) // another address is news
	flap("192.168.1.5", 0)
	h.Clock.Add(23 * time.Hour)
	flap("192.168.1.5", 0)
	h.Clock.Add(time.Hour)
	flap("192.168.1.5", 1)
	flap("192.168.1.5", 0)
}

// What one node says decides where others send packets, so little of it is believed.
// A node that goes on naming new addresses is told of a few times a day too. The list has every suggestion.
func TestNewAddressesAreToldAFewTimesADay(t *testing.T) {
	h := atHome(t)
	told := func(address string) int {
		t.Helper()
		h.reports(3, "nas", "lan "+address)
		h.reports(2, "laptop", "lan 192.168.1.20", result{3, address, 900})
		if got := open(t, h.Env); got != "laptop>nas "+address {
			t.Errorf("open: %s", got)
		}
		return len(h.Events.Take(bus.DirectConnectionSuggested))
	}
	var got []int
	for i := range 6 {
		got = append(got, told(fmt.Sprint("192.168.1.", 30+i)))
	}
	if fmt.Sprint(got) != "[1 1 1 0 0 0]" {
		t.Errorf("told %v", got)
	}
	h.Clock.Add(25 * time.Hour)
	if n := told("192.168.1.40"); n != 1 {
		t.Errorf("a day later: told %d", n)
	}
}

func TestHowFarANodeIsBelieved(t *testing.T) {
	h := atHome(t)
	var public, private []string
	for i := range 6 {
		public = append(public, fmt.Sprint("public 2001:db8::", 10+i)) // with a public IPv4 one it would be a gateway
		private = append(private, fmt.Sprint("lan 192.168.1.", 10+i))
	}
	h.reports(4, "far", strings.Join(public, ", "))
	if got := h.asked(2, "laptop"); got != "nas 192.168.1.5; far 2001:db8::10,2001:db8::11,2001:db8::12,2001:db8::13" {
		t.Errorf("public: %s", got)
	}
	h.reports(3, "nas", strings.Join(private, ", "))
	h.reports(4, "far", "lan 192.168.1.5")
	if got := h.asked(2, "laptop"); got != "nas 192.168.1.10,192.168.1.11,192.168.1.12,192.168.1.13" {
		t.Errorf("private: %s", got)
	}

	// One gateway puts all nodes in one place. Another one that sees two of them apart is enough against it.
	h.sees("198.51.100.1", "198.51.100.1", "198.51.100.1")
	if got := h.asked(4, "far"); !strings.Contains(got, "laptop") || !strings.Contains(got, "nas") {
		t.Errorf("one gateway: %s", got)
	}
	h.Sync(t, "hub", "laptop", "nas", "far", "hub2")
	h.Must(t, admin, "PUT", "/nodes/api/nodes/hub2/public-addresses", `{"addresses":[{"address":"203.0.113.8","port":27812}]}`, nil)
	h.Join(t, "hub2", "hub2")
	at := func(peer int, seen string) map[string]any {
		return map[string]any{"peer": testkit.ID(peer), "way": "none", "since": h.Clock.Now(), "seenAt": seen}
	}
	h.Report(t, testkit.ID(5), "hub2", 27812, nil, at(2, "198.51.100.1"), at(3, "198.51.100.1"), at(4, "198.51.100.2"))
	if got := h.asked(4, "far"); got != "" {
		t.Errorf("two gateways that differ: %s", got)
	}
	if got := h.asked(2, "laptop"); !strings.HasPrefix(got, "nas ") || strings.Contains(got, "far") {
		t.Errorf("two gateways that agree: %s", got)
	}
	// Seen by IPv6 at one gateway and by IPv4 at the other: no contradiction.
	h.Report(t, testkit.ID(5), "hub2", 27812, nil, at(2, "198.51.100.1"), at(3, "2001:db8::1"))
	if got := h.asked(2, "laptop"); !strings.HasPrefix(got, "nas ") {
		t.Errorf("two families: %s", got)
	}
}

// More nodes at one outside address than one place has are no place.
func TestACrowdIsNoPlace(t *testing.T) {
	e := testkit.Start(t)
	targets := []string{"hub"}
	for i := range 33 {
		targets = append(targets, fmt.Sprint("n", i))
	}
	e.Sync(t, targets...)
	e.Gateway(t, "hub")
	var seen []map[string]any
	for i, target := range targets {
		e.Join(t, target, target)
		if i > 0 {
			seen = append(seen, map[string]any{"peer": testkit.ID(i + 1), "way": "none", "since": e.Clock.Now(), "seenAt": "198.51.100.1"})
		}
	}
	for i := 1; i <= 2; i++ {
		e.Report(t, testkit.ID(i+1), targets[i], 27812, []string{fmt.Sprint("192.168.1.", i)})
	}
	h := home{e, t}
	e.Report(t, testkit.ID(1), "hub", 27812, nil, seen[:32]...)
	if got := h.asked(2, "n0"); got != "n1 192.168.1.2" {
		t.Errorf("32 nodes: %s", got)
	}
	e.Report(t, testkit.ID(1), "hub", 27812, nil, seen...)
	if got := h.asked(2, "n0"); got != "" {
		t.Errorf("33 nodes: %s", got)
	}
}

// Only what was asked for is stored, and all of it at once.
func TestResultsThatNobodyAskedFor(t *testing.T) {
	h := atHome(t)
	h.reports(3, "nas", "lan 192.168.1.5, lan 192.168.1.6")
	h.reports(2, "laptop", "lan 192.168.1.20", result{3, "192.168.1.5", 900}, result{3, "192.168.1.6", 0}, result{3, "8.8.8.8", 1}, result{4, "192.168.1.5", 1}, result{1, "10.0.0.1", 1}, result{2, "192.168.1.20", 1}, result{77, "192.168.1.5", 1})
	stored := func() string {
		t.Helper()
		var out string
		if err := h.Pool.QueryRow(t.Context(), "SELECT coalesce(string_agg(host(address) || ' ' || coalesce(round_trip_micros::text, 'none'), ', ' ORDER BY address), '') FROM test").Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := stored(); got != "192.168.1.5 900, 192.168.1.6 none" {
		t.Errorf("stored: %s", got)
	}
	h.reports(2, "laptop", "lan 192.168.1.20")
	if got := stored(); got != "" {
		t.Errorf("stored: %s", got)
	}
}
