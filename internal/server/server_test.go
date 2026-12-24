package server_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/system"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	admin   = testkit.Admin
	gateway = testkit.Gateway
)

type port struct {
	Protocol string
	Port     int
}

type node struct {
	ID, Target                            string
	Name, NameProblem, Address, PublicKey *string
	JoinedAt, LastContactAt               *time.Time
	JoinTokenExpiresAt                    *time.Time
	PublicAddresses                       []map[string]any
	AllowedPorts                          []port
	MemoryLimitMb                         int
}

type peer struct {
	ID, Address, PublicKey, Role string
	Name                         *string
	Endpoints                    []map[string]any
	Revision                     int64
}

type list struct {
	Version  int
	Revision int64
	Network  struct {
		CIDR, RelayAddress string
		MTU                int
	}
	Self *struct {
		ID, Address, PublicKey string
		Name                   *string
		AllowedPorts           []port
		MemoryLimitMb          int
	}
	Peers []peer
}

func str(s *string) string {
	if s == nil {
		return "null"
	}
	return *s
}

func get(t *testing.T, e *testkit.Env, target string) (out node) {
	t.Helper()
	e.Must(t, admin, "GET", "/nodes/api/nodes/"+target, nil, &out)
	return out
}

func names(t *testing.T, e *testkit.Env) (out []string) {
	t.Helper()
	var got struct {
		Project string
		Names   []struct {
			Name, Exposure string
			Target         struct{ Addresses []string }
		}
	}
	e.Must(t, "", "GET", "/nodes/api/names?project=nodes", nil, &got)
	if got.Project != "nodes" {
		t.Errorf("project %q", got.Project)
	}
	for _, n := range got.Names {
		out = append(out, n.Name+" "+n.Exposure+" "+strings.Join(n.Target.Addresses, ","))
	}
	return out
}

func equal(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got  %q\nwant %q", got, want)
	}
}

func join(token, key string) map[string]any { return map[string]any{"token": token, "publicKey": key} }

func TestAMachineJoins(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "ws-proof")
	e.Relay(t, "platform")
	equal(t, names(t, e), []string{"public.platform public 203.0.113.7"})

	var invited struct {
		Token     string
		ExpiresAt time.Time
		Node      node
	}
	e.Must(t, admin, "POST", "/nodes/api/join-tokens", map[string]any{"target": "laptop", "ttlMinutes": 5}, &invited)
	if want := e.Clock.Now().Add(5 * time.Minute); !invited.ExpiresAt.Equal(want) || !invited.Node.JoinTokenExpiresAt.Equal(want) {
		t.Errorf("expires %s, node %v", invited.ExpiresAt, invited.Node.JoinTokenExpiresAt)
	}
	key := testkit.Key("laptop")
	var got list
	e.Must(t, "", "POST", "/join", join(invited.Token, key), &got)
	if got.Version != 1 || got.Network.CIDR != "100.97.0.0/24" || got.Network.RelayAddress != "100.97.0.1" || got.Network.MTU != 1380 {
		t.Errorf("list %+v", got)
	}
	if s := got.Self; s == nil || s.ID != testkit.ID(2) || str(s.Name) != "laptop" || s.Address != "100.97.0.2" || s.PublicKey != key || s.AllowedPorts == nil || len(s.AllowedPorts) != 0 {
		t.Errorf("self %+v", got.Self)
	}
	if len(got.Peers) != 1 || got.Peers[0].Role != "relay" || got.Peers[0].ID != "relay" || got.Peers[0].PublicKey != testkit.Key("gateway") ||
		fmt.Sprint(got.Peers[0].Endpoints) != "[map[address:203.0.113.7 host:public.platform.nodes.example.org kind:public port:27812]]" {
		t.Errorf("peers %+v", got.Peers)
	}
	equal(t, names(t, e), []string{"laptop private 100.97.0.2", "public.platform public 203.0.113.7"})

	n := get(t, e, "laptop")
	if str(n.Address) != "100.97.0.2" || str(n.PublicKey) != key || n.JoinTokenExpiresAt != nil || !n.JoinedAt.Equal(e.Clock.Now()) || n.LastContactAt != nil {
		t.Errorf("node %+v", n)
	}

	e.Join(t, "ws-proof", "ws-proof")
	var relay list
	e.Must(t, gateway, "GET", "/nodes/api/gateway/peers", nil, &relay)
	if relay.Self != nil || len(relay.Peers) != 2 || relay.Peers[0].Address != "100.97.0.2" || relay.Peers[1].Address != "100.97.0.3" || relay.Peers[1].Role != "node" || relay.Peers[1].Endpoints == nil {
		t.Errorf("the gateway's list %+v", relay)
	}
}

func TestAJoinTokenWorksOnce(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop")
	e.Relay(t, "platform")
	refused := func(token, key string) string {
		t.Helper()
		status, _, body := e.Call(t, "", "POST", "/join", join(token, testkit.Key(key)))
		if status != 403 {
			t.Errorf("%d %s, want 403", status, body)
		}
		return string(body)
	}
	unknown := refused("qits_node_"+strings.Repeat("A", 43), "x")
	if !strings.Contains(unknown, `"token-refused"`) {
		t.Errorf("unknown: %s", unknown)
	}
	same := func(what, got string) {
		t.Helper()
		if got != unknown {
			t.Errorf("%s answers %s, unknown answers %s", what, got, unknown)
		}
	}
	same("malformed", refused("hello", "x"))
	same("missing", refused("", "x"))

	token := e.Token(t, "laptop")
	e.Must(t, "", "POST", "/join", join(token, testkit.Key("one")), nil)
	revision := get(t, e, "laptop")
	e.Must(t, "", "POST", "/join", join(token, testkit.Key("one")), nil) // its answer was lost
	if again := get(t, e, "laptop"); *again.Address != *revision.Address {
		t.Errorf("a repeated join: %+v", again)
	}
	same("used", refused(token, "two"))

	late := e.Token(t, "laptop")
	e.Clock.Add(nodes.DefaultTTL)
	same("expired", refused(late, "two"))
	same("used and expired", refused(token, "one"))

	replaced := e.Token(t, "laptop")
	fresh := e.Token(t, "laptop")
	same("replaced", refused(replaced, "two"))
	e.Must(t, admin, "DELETE", "/nodes/api/nodes/laptop/join-token", nil, nil)
	same("taken back", refused(fresh, "two"))

	for _, secret := range []string{token, late, replaced, fresh} {
		if strings.Contains(e.Log.String(), secret) || strings.Contains(e.Log.String(), strings.TrimPrefix(secret, "qits_node_")) {
			t.Error("a join token is in the log")
		}
		for _, path := range []string{"/nodes/api/nodes", "/nodes/api/nodes/laptop"} {
			if _, _, body := e.Call(t, admin, "GET", path, nil); strings.Contains(string(body), secret) {
				t.Error("a join token is in", path)
			}
		}
	}
}

func TestATokenIsStoredAsAHash(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	token := e.Token(t, "laptop")
	var row string
	if err := e.Pool.QueryRow(t.Context(), "SELECT join_token::text || encode(token_hash, 'escape') FROM join_token").Scan(&row); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(row, strings.TrimPrefix(token, "qits_node_")) {
		t.Errorf("the token is stored: %s", row)
	}
	if raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(token, "qits_node_")); err != nil || len(raw) != 32 {
		t.Errorf("%d bytes, %v", len(raw), err)
	}
}

// Many machines with one token: one of them is the node.
func TestJoinsAtOnceWithOneToken(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop")
	e.Relay(t, "platform")
	token := e.Token(t, "laptop")
	const machines = 8
	statuses := make([]int, machines)
	var wg sync.WaitGroup
	for i := range machines {
		wg.Go(func() {
			statuses[i], _, _ = e.Call(t, "", "POST", "/join", join(token, testkit.Key(fmt.Sprint("machine", i))))
		})
	}
	wg.Wait()
	won := slices.Index(statuses, 200)
	slices.Sort(statuses)
	if statuses[0] != 200 || statuses[1] != 403 || statuses[machines-1] != 403 {
		t.Fatalf("statuses %v", statuses)
	}
	if n := get(t, e, "laptop"); str(n.PublicKey) != testkit.Key(fmt.Sprint("machine", won)) {
		t.Errorf("the node is not the one that was let in")
	}
}

// Many targets at once: each gets its own address.
func TestJoinsAtOnceOfManyTargets(t *testing.T) {
	e := testkit.Start(t)
	targets := []string{"platform", "a", "b", "c", "d", "e", "f"}
	e.Sync(t, targets...)
	e.Relay(t, "platform")
	var wg sync.WaitGroup
	for _, target := range targets {
		token := e.Token(t, target)
		wg.Go(func() {
			if status, _, body := e.Call(t, "", "POST", "/join", join(token, testkit.Key(target))); status != 200 {
				t.Errorf("%s: %d %s", target, status, body)
			}
		})
	}
	wg.Wait()
	addresses := map[string]bool{}
	for _, target := range targets {
		addresses[str(get(t, e, target).Address)] = true
	}
	if len(addresses) != len(targets) || !addresses["100.97.0.2"] || !addresses["100.97.0.8"] {
		t.Errorf("addresses %v", addresses)
	}
}

func TestANewJoinReplacesTheKeyAndKeepsTheRest(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "other")
	e.Relay(t, "platform")
	e.Join(t, "laptop", "old")
	e.Join(t, "other", "other")
	e.Must(t, admin, "PUT", "/nodes/api/nodes/laptop/allowed-ports", map[string]any{"ports": []port{{"tcp", 22}}}, nil)
	e.Join(t, "laptop", "new")
	n := get(t, e, "laptop")
	if str(n.Address) != "100.97.0.2" || str(n.PublicKey) != testkit.Key("new") || len(n.AllowedPorts) != 1 {
		t.Errorf("node %+v", n)
	}
	e.Refused(t, 404, "unknown-node", gateway, "GET", "/nodes/api/agent/peers", nil, "X-Qits-Node-Key", testkit.Key("old"))
	var relay list
	e.Must(t, gateway, "GET", "/nodes/api/gateway/peers", nil, &relay)
	if len(relay.Peers) != 2 || relay.Peers[0].PublicKey != testkit.Key("new") {
		t.Errorf("peers %+v", relay.Peers)
	}
}

func TestAJoinThatCannotWorkLeavesTheToken(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "other")
	token := e.Token(t, "laptop")
	key := testkit.Key("laptop")
	e.Refused(t, 503, "not-ready", "", "POST", "/join", join(token, key))
	e.Must(t, gateway, "PUT", "/nodes/api/gateway/identity", map[string]any{"publicKey": testkit.Key("gateway")}, nil)
	e.Refused(t, 503, "not-ready", "", "POST", "/join", join(token, key)) // no public address
	e.Relay(t, "platform")
	e.Join(t, "other", "other")
	e.Refused(t, 409, "key-in-use", "", "POST", "/join", join(token, testkit.Key("gateway")))
	e.Refused(t, 409, "key-in-use", "", "POST", "/join", join(token, testkit.Key("other")))
	for _, body := range []any{"", "[]", "{", join(token, ""), join(token, "abc"), join(token, key[:43]+"B"), join(token, key+"\n"), strings.Repeat(" ", 5000)} {
		e.Refused(t, 400, "invalid-request", "", "POST", "/join", body)
	}
	e.Must(t, "", "POST", "/join", join(token, key), nil)
	e.Must(t, admin, "DELETE", "/nodes/api/gateway/identity", nil, nil)
	e.Refused(t, 409, "key-in-use", gateway, "PUT", "/nodes/api/gateway/identity", map[string]any{"publicKey": key})
}

func TestTheNetworkIsFull(t *testing.T) {
	e := testkit.Start(t)
	e.Nodes.Network.CIDR = netip.MustParsePrefix("100.97.0.0/29") // .1 is the gateway, .7 broadcast
	targets := []string{"a", "b", "c", "d", "e", "f"}
	e.Sync(t, targets...)
	e.Relay(t, "a")
	for _, target := range targets[:5] {
		e.Join(t, target, target)
	}
	if last := str(get(t, e, "e").Address); last != "100.97.0.6" {
		t.Errorf("the last address is %s", last)
	}
	token := e.Token(t, "f")
	e.Refused(t, 503, "network-full", "", "POST", "/join", join(token, testkit.Key("f")))
	e.Join(t, "c", "c again") // it has its address
	e.Must(t, admin, "DELETE", "/nodes/api/nodes/b", nil, nil)
	e.Must(t, "", "POST", "/join", join(token, testkit.Key("f")), nil)
	if got := str(get(t, e, "f").Address); got != "100.97.0.3" {
		t.Errorf("the free address is not given: %s", got)
	}
}

func TestRemove(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop")
	e.Relay(t, "platform")
	e.Join(t, "laptop", "laptop")
	e.Join(t, "platform", "platform")
	e.Must(t, admin, "PUT", "/nodes/api/nodes/laptop/allowed-ports", map[string]any{"ports": []port{{"tcp", 22}}}, nil)
	token := e.Token(t, "laptop")
	for range 2 {
		var n node
		e.Must(t, admin, "DELETE", "/nodes/api/nodes/laptop", nil, &n)
		if n.Address != nil || n.PublicKey != nil || n.JoinedAt != nil || n.JoinTokenExpiresAt != nil || len(n.AllowedPorts) != 0 {
			t.Errorf("removed: %+v", n)
		}
	}
	e.Refused(t, 403, "token-refused", "", "POST", "/join", join(token, testkit.Key("laptop")))
	e.Refused(t, 404, "unknown-node", gateway, "GET", "/nodes/api/agent/peers", nil, "X-Qits-Node-Key", testkit.Key("laptop"))
	e.Must(t, admin, "DELETE", "/nodes/api/nodes/platform", nil, nil)
	equal(t, names(t, e), []string{"public.platform public 203.0.113.7"}) // it is where the ingress is reached
	e.Refused(t, 404, "unknown-node", admin, "DELETE", "/nodes/api/nodes/nowhere", nil)
}

func TestTheTargetNamesTheNode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "Old Box", "spare")
	e.Relay(t, "platform")
	e.Join(t, "laptop", "laptop")
	e.Join(t, testkit.ID(3), "box")

	n := get(t, e, testkit.ID(3))
	if n.Name != nil || str(n.NameProblem) != "not-a-dns-label" || n.Target != "Old Box" || n.Address == nil {
		t.Errorf("a name that is no label: %+v", n)
	}
	if !strings.Contains(e.Log.String(), "a node has no name") {
		t.Error("it is not reported")
	}
	equal(t, names(t, e), []string{"laptop private 100.97.0.2", "public.platform public 203.0.113.7"})

	// Renamed: the node follows, its address stays.
	e.Sync(t, "host", "notebook", "box", "spare")
	equal(t, names(t, e), []string{"box private 100.97.0.3", "public.host public 203.0.113.7", "notebook private 100.97.0.2"})
	var own list
	e.Must(t, gateway, "GET", "/nodes/api/agent/peers", nil, &own, "X-Qits-Node-Key", testkit.Key("laptop"))
	if str(own.Self.Name) != "notebook" || own.Peers[0].Endpoints[0]["host"] != "public.host.nodes.example.org" || str(own.Peers[1].Name) != "box" {
		t.Errorf("list %+v", own)
	}

	// A name in use: who has it keeps it.
	e.Sync(t, "host", "notebook", "notebook", "spare")
	if a, b := get(t, e, testkit.ID(2)), get(t, e, testkit.ID(3)); str(a.Name) != "notebook" || b.Name != nil || str(b.NameProblem) != "in-use" {
		t.Errorf("in use: %+v %+v", a, b)
	}
	if n := get(t, e, "notebook"); n.ID != testkit.ID(2) {
		t.Errorf("the name finds %s", n.ID)
	}
	// It becomes free.
	e.Sync(t, "host", "laptop", "notebook", "spare")
	if b := get(t, e, testkit.ID(3)); str(b.Name) != "notebook" || b.NameProblem != nil {
		t.Errorf("free again: %+v", b)
	}
	// Two swap.
	e.Sync(t, "host", "notebook", "laptop", "spare")
	if a, b := get(t, e, testkit.ID(2)), get(t, e, testkit.ID(3)); str(a.Name) != "notebook" || str(b.Name) != "laptop" {
		t.Errorf("swapped: %+v %+v", a, b)
	}
}

func TestLabels(t *testing.T) {
	e := testkit.Start(t)
	good := []string{"a", "0", "ubuntu-16gb-fsn1-1", strings.Repeat("a", 63), "public"}
	bad := []string{"-a", "a-", "A", "a.b", "a_b", "ä", " ", "a\n", strings.Repeat("a", 64)}
	e.Sync(t, append(slices.Clone(good), bad...)...)
	for i, name := range append(slices.Clone(good), bad...) {
		n := get(t, e, testkit.ID(i+1))
		if want := i < len(good); (n.Name != nil) != want {
			t.Errorf("%q: %+v", name, n)
		}
	}
}

func TestADeletedTargetTakesItsNode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "box")
	e.Relay(t, "platform")
	e.Join(t, "laptop", "laptop")
	e.Join(t, "box", "box")
	token := e.Token(t, "laptop")

	// The event.
	if err := e.Nodes.TargetDeleted(t.Context(), testkit.ID(2)); err != nil {
		t.Fatal(err)
	}
	e.Refused(t, 404, "unknown-node", admin, "GET", "/nodes/api/nodes/laptop", nil)
	e.Refused(t, 403, "token-refused", "", "POST", "/join", join(token, testkit.Key("laptop")))
	equal(t, names(t, e), []string{"box private 100.97.0.3", "public.platform public 203.0.113.7"})
	if err := e.Nodes.TargetDeleted(t.Context(), testkit.ID(2)); err != nil {
		t.Error("a second time:", err)
	}

	// The event was lost.
	e.Sync(t, "platform", "", "")
	e.Refused(t, 404, "unknown-node", admin, "GET", "/nodes/api/nodes/box", nil)
	equal(t, names(t, e), []string{"public.platform public 203.0.113.7"})
}

// A node is never lost because a list was short.
func TestAShortListTakesNoNode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop")
	e.Relay(t, "platform")
	e.Join(t, "platform", "platform")
	e.System.HideInList()
	if err := e.Nodes.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	get(t, e, "platform")
	e.Sync(t) // an empty list
	get(t, e, "platform")
	get(t, e, "laptop")
}

func TestSystemIsDown(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop")
	e.Relay(t, "platform")
	e.Join(t, "platform", "platform")
	before := names(t, e)
	e.System.Fail(errors.New("qits-system did not answer"))
	if err := e.Nodes.Sync(t.Context()); err == nil {
		t.Error("a failed sync says nothing")
	}
	equal(t, names(t, e), before)
	e.Join(t, "laptop", "laptop") // known already
	e.Refused(t, 503, "system-unavailable", admin, "POST", "/nodes/api/join-tokens", map[string]any{"target": "new"})
	e.System.Fail(nil)
	e.Refused(t, 404, "unknown-node", admin, "POST", "/nodes/api/join-tokens", map[string]any{"target": "new"})
}

// A target that was made a moment ago is known at its first token.
func TestATokenForANewTarget(t *testing.T) {
	e := testkit.Start(t)
	e.System.Set(system.Target{ID: testkit.ID(1), Name: "fresh"})
	e.Token(t, "fresh")
	for _, body := range []any{"", "[]", map[string]any{}, map[string]any{"target": "fresh", "ttlMinutes": 4}, map[string]any{"target": "fresh", "ttlMinutes": 1441}, map[string]any{"target": "fresh", "ttlMinutes": "x"}} {
		e.Refused(t, 400, "invalid-request", admin, "POST", "/nodes/api/join-tokens", body)
	}
}

func TestPublicAddresses(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop")
	e.Relay(t, "platform")
	put := "/nodes/api/nodes/laptop/public-addresses"
	entry := func(address, protocol string, port int, purpose string) map[string]any {
		return map[string]any{"address": address, "protocol": protocol, "port": port, "purpose": purpose}
	}
	body := func(entries ...map[string]any) map[string]any {
		if entries == nil {
			entries = []map[string]any{}
		}
		return map[string]any{"addresses": entries}
	}
	var n node
	e.Must(t, admin, "PUT", put, body(entry("2001:db8::1", "tcp", 443, "ingress"), entry("203.0.113.9", "tcp", 443, "ingress"), entry("203.0.113.9", "tcp", 80, "ingress")), &n)
	if len(n.PublicAddresses) != 3 {
		t.Errorf("node %+v", n)
	}
	equal(t, names(t, e), []string{"public.laptop public 203.0.113.9,2001:db8::1", "public.platform public 203.0.113.7"})

	for _, address := range []string{"", "x", "10.0.0.1", "192.168.1.1", "100.64.0.1", "100.97.0.1", "127.0.0.1", "169.254.1.1", "224.0.0.1", "0.0.0.0", "255.255.255.255", "::1", "fe80::1", "fe80::1%eth0", "fd00::1", "::ffff:203.0.113.7", "203.0.113.7/32"} {
		e.Refused(t, 400, "invalid-request", admin, "PUT", put, body(entry(address, "tcp", 443, "ingress")))
	}
	ok := entry("203.0.113.9", "tcp", 443, "ingress")
	for _, wrong := range []any{"", "{}", `{"addresses":null}`, body(ok, ok), body(entry("203.0.113.9", "tcp", 0, "ingress")), body(entry("203.0.113.9", "tcp", 65536, "ingress")),
		body(entry("203.0.113.9", "sctp", 1, "ingress")), body(entry("203.0.113.9", "tcp", 1, "other")), body(entry("203.0.113.9", "tcp", 1, "relay")),
		body(map[string]any{"address": "203.0.113.9", "port": 1, "purpose": "ingress"}), body(map[string]any{"address": "203.0.113.9", "port": 1, "protocol": "tcp"}),
		body(slices.Repeat([]map[string]any{ok}, 9)...)} {
		e.Refused(t, 400, "invalid-request", admin, "PUT", put, wrong)
	}
	e.Refused(t, 409, "relay-elsewhere", admin, "PUT", put, body(entry("203.0.113.9", "udp", 27812, "relay")))
	e.Must(t, admin, "PUT", "/nodes/api/nodes/platform/public-addresses", body(), nil)
	e.Must(t, admin, "PUT", put, body(entry("203.0.113.9", "udp", 27812, "relay")), nil)
	equal(t, names(t, e), []string{"public.laptop public 203.0.113.9"})
}

// qits-dns refuses more than 300 names of one source, and would keep the old ones for ever.
func TestTheNamesStayBelowTheLimitOfDNS(t *testing.T) {
	e := testkit.Start(t)
	var targets []string
	for i := range 60 {
		targets = append(targets, fmt.Sprintf("node-%02d", i))
	}
	e.Sync(t, targets...)
	body := map[string]any{"addresses": []any{map[string]any{"address": "203.0.113.9", "protocol": "tcp", "port": 443, "purpose": "ingress"}}}
	for _, target := range targets[:47] {
		e.Must(t, admin, "PUT", "/nodes/api/nodes/"+target+"/public-addresses", body, nil)
	}
	e.Refused(t, 409, "too-many-public-names", admin, "PUT", "/nodes/api/nodes/node-50/public-addresses", body)
	e.Must(t, admin, "PUT", "/nodes/api/nodes/node-00/public-addresses", body, nil)
	if got := len(names(t, e)); got+253 != 300 {
		t.Errorf("%d public names", got)
	}
}

func TestAllowedPorts(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "box")
	e.Relay(t, "platform")
	e.Join(t, "laptop", "laptop")
	e.Join(t, "box", "box")
	path := "/nodes/api/nodes/laptop/allowed-ports"
	var n node
	e.Must(t, admin, "PUT", path, `{"ports":[{"protocol":"udp","port":53},{"protocol":"tcp","port":22}]}`, &n)
	if !slices.Equal(n.AllowedPorts, []port{{"tcp", 22}, {"udp", 53}}) {
		t.Errorf("ports %v", n.AllowedPorts)
	}
	var own, other list
	e.Must(t, gateway, "GET", "/nodes/api/agent/peers", nil, &own, "X-Qits-Node-Key", testkit.Key("laptop"))
	if len(own.Self.AllowedPorts) != 2 {
		t.Errorf("self %+v", own.Self)
	}
	e.Must(t, gateway, "GET", "/nodes/api/agent/peers", nil, &other, "X-Qits-Node-Key", testkit.Key("box"))
	if len(other.Self.AllowedPorts) != 0 {
		t.Errorf("another node's ports: %+v", other.Self)
	}
	many := make([]string, 65)
	for i := range many {
		many[i] = fmt.Sprintf(`{"protocol":"tcp","port":%d}`, i+1)
	}
	for _, wrong := range []string{"", "{}", `{"ports":null}`, `{"ports":[{"protocol":"tcp","port":0}]}`, `{"ports":[{"protocol":"tcp","port":65536}]}`, `{"ports":[{"protocol":"icmp","port":1}]}`,
		`{"ports":[{"port":1}]}`, `{"ports":[{"protocol":"tcp","port":1},{"protocol":"tcp","port":1}]}`, `{"ports":[` + strings.Join(many, ",") + `]}`} {
		e.Refused(t, 400, "invalid-request", admin, "PUT", path, wrong)
	}
	e.Refused(t, 404, "unknown-node", admin, "PUT", "/nodes/api/nodes/nowhere/allowed-ports", `{"ports":[]}`)
	e.Must(t, admin, "PUT", path, `{"ports":[]}`, &n)
	if len(n.AllowedPorts) != 0 {
		t.Errorf("ports %v", n.AllowedPorts)
	}
}

func TestTheGatewaysKey(t *testing.T) {
	e := testkit.Start(t)
	path := "/nodes/api/gateway/identity"
	e.Refused(t, 404, "unknown-gateway", gateway, "GET", path, nil)
	key := map[string]any{"publicKey": testkit.Key("gateway")}
	e.Must(t, gateway, "PUT", path, key, nil)
	e.Must(t, gateway, "PUT", path, key, nil)
	e.Refused(t, 409, "another-key", gateway, "PUT", path, map[string]any{"publicKey": testkit.Key("new")})
	for _, wrong := range []any{"", "{}", map[string]any{"publicKey": "x"}} {
		e.Refused(t, 400, "invalid-request", gateway, "PUT", path, wrong)
	}
	var got struct{ PublicKey string }
	e.Must(t, gateway, "GET", path, nil, &got)
	if got.PublicKey != testkit.Key("gateway") {
		t.Errorf("%+v", got)
	}
	for range 2 {
		e.Must(t, admin, "DELETE", path, nil, nil)
	}
	e.Must(t, gateway, "PUT", path, map[string]any{"publicKey": testkit.Key("new")}, nil)
}

// Whoever may ask as the gateway may ask for any node.
func TestOnlyTheGatewayAsksAsTheGateway(t *testing.T) {
	e := testkit.Start(t)
	for _, caller := range []string{admin, "qits:agent", "dev-qits-gateway", "prod-nodes-gateway", "dev-nodes-control"} {
		for _, op := range [][2]string{{"GET", "/nodes/api/gateway/identity"}, {"PUT", "/nodes/api/gateway/identity"}, {"GET", "/nodes/api/gateway/peers"}, {"GET", "/nodes/api/agent/peers"}} {
			if caller == admin || caller == "qits:agent" {
				if status, _, _ := e.Call(t, caller, op[0], op[1], nil); status != 403 {
					t.Errorf("%s %s as %s: %d", op[0], op[1], caller, status)
				}
				continue
			}
			e.Refused(t, 403, "not-the-gateway", caller, op[0], op[1], nil)
		}
	}
	if status, _, _ := e.Call(t, "", "GET", "/nodes/api/gateway/peers", nil); status != 401 {
		t.Errorf("without a token: %d", status)
	}
	// The gateway's name alone, without its client role.
	token := e.Idp.Mint(t, gateway, "qits:system")
	e.Refused(t, 403, "not-the-gateway", "", "GET", "/nodes/api/gateway/peers", nil, "Authorization", "Bearer "+token)
}

func TestRolesOfPeople(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	for role, want := range map[string][2]int{
		"qits:admin": {200, 200}, "qits:admin-agent": {200, 200}, "qits:desk-admin": {200, 200},
		"qits:desk": {200, 403}, "qits:agent": {200, 403}, "qits:user": {403, 403}, "": {401, 401},
	} {
		read, _, _ := e.Call(t, role, "GET", "/nodes/api/nodes", nil)
		write, _, _ := e.Call(t, role, "PUT", "/nodes/api/nodes/laptop/allowed-ports", `{"ports":[]}`)
		if got := [2]int{read, write}; got != want {
			t.Errorf("%q: read and write %v, want %v", role, got, want)
		}
	}
}

func TestThePeerListIsReadOnceAndThenWaitedFor(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "box")
	e.Relay(t, "platform")
	e.Join(t, "laptop", "laptop")
	path, own := "/nodes/api/agent/peers", []string{"X-Qits-Node-Key", testkit.Key("laptop")}
	with := func(headers ...string) []string { return append(slices.Clone(own), headers...) }

	status, header, body := e.Call(t, gateway, "GET", path, nil, own...)
	tag := header.Get("ETag")
	if status != 200 || tag == "" {
		t.Fatalf("%d %q", status, tag)
	}
	var first list
	if err := json.Unmarshal(body, &first); err != nil {
		t.Fatal(err)
	}
	if n := get(t, e, "laptop"); n.LastContactAt == nil {
		t.Error("the contact is not noted")
	}
	status, header, body = e.Call(t, gateway, "GET", path, nil, with("If-None-Match", tag)...)
	if status != 304 || header.Get("ETag") != tag || len(body) != 0 {
		t.Errorf("%d %q %s", status, header.Get("ETag"), body)
	}
	start := time.Now()
	if status, _, _ = e.Call(t, gateway, "GET", path, nil, with("If-None-Match", tag, "Prefer", "wait=1")...); status != 304 || time.Since(start) < 900*time.Millisecond {
		t.Errorf("%d after %s", status, time.Since(start))
	}
	// Without a tag there is nothing to wait for.
	if status, _, _ = e.Call(t, gateway, "GET", path, nil, with("Prefer", "wait=50")...); status != 200 {
		t.Errorf("%d", status)
	}

	changed := make(chan list)
	go func() {
		var got list
		defer func() { changed <- got }()
		e.Must(t, gateway, "GET", path, nil, &got, with("If-None-Match", tag, "Prefer", "respond-async, wait=50")...)
	}()
	time.Sleep(100 * time.Millisecond)
	e.Join(t, "box", "box")
	select {
	case got := <-changed:
		if got.Revision == first.Revision || len(got.Peers) != 2 || got.Peers[1].Address != "100.97.0.3" {
			t.Errorf("list %+v", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the change does not arrive")
	}
	e.Refused(t, 400, "invalid-request", gateway, "GET", path, nil, with("Prefer", "wait=soon")...)
	e.Refused(t, 400, "invalid-request", gateway, "GET", path, nil)
	e.Refused(t, 400, "invalid-request", gateway, "GET", path, nil, "X-Qits-Node-Key", "x")
	e.Refused(t, 404, "unknown-node", gateway, "GET", path, nil, "X-Qits-Node-Key", testkit.Key("nobody"))
	e.Refused(t, 400, "invalid-request", gateway, "GET", "/nodes/api/gateway/peers", nil, "Prefer", "wait=-1")
}

func TestTheNameSourceRefuses(t *testing.T) {
	e := testkit.Start(t)
	e.Refused(t, 400, "invalid-request", "", "GET", "/nodes/api/names", nil)
	e.Refused(t, 404, "unknown-project", "", "GET", "/nodes/api/names?project=qits", nil)
	if status, header, body := e.Call(t, "", "GET", "/nodes/api/names?project=nodes", nil); status != 200 || strings.TrimSpace(string(body)) != `{"project":"nodes","names":[]}` || header.Get("Content-Length") == "" {
		t.Errorf("%d %s", status, body)
	}
}

// Without its database the service answers no list, rather than an empty one.
func TestTheDatabaseIsAway(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop")
	e.Relay(t, "platform")
	token := e.Token(t, "laptop")
	e.Exec(t, "ALTER TABLE node RENAME TO away")
	e.Refused(t, 503, "unavailable", "", "GET", "/nodes/api/names?project=nodes", nil)
	e.Refused(t, 503, "unavailable", "", "POST", "/join", join(token, testkit.Key("laptop")))
	e.Refused(t, 500, "internal", gateway, "GET", "/nodes/api/gateway/peers", nil)
	e.Exec(t, "ALTER TABLE away RENAME TO node")
	e.Must(t, "", "POST", "/join", join(token, testkit.Key("laptop")), nil)
}

func TestProbesAndSpec(t *testing.T) {
	e := testkit.Start(t)
	for _, path := range []string{"/nodes/q/health/ready", "/nodes/q/health/live", "/nodes/q/openapi"} {
		if status, _, body := e.Call(t, "", "GET", path, nil); status != 200 || len(body) == 0 {
			t.Errorf("%s: %d", path, status)
		}
	}
}

func TestTheMemoryOfAnAgent(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "box")
	e.Relay(t, "platform")
	token := func(more string) string {
		t.Helper()
		var out struct{ Token string }
		e.Must(t, admin, "POST", "/nodes/api/join-tokens", `{"target":"laptop"`+more+`}`, &out)
		return out.Token
	}
	enter := func(token, name string, want int) {
		t.Helper()
		var got list
		e.Must(t, "", "POST", "/join", join(token, testkit.Key(name)), &got)
		if got.Self.MemoryLimitMb != want || get(t, e, "laptop").MemoryLimitMb != want {
			t.Errorf("%d MiB, want %d", got.Self.MemoryLimitMb, want)
		}
	}
	enter(token(""), "a", 128)
	named := token(`,"memoryLimitMb":64`)
	if got := get(t, e, "laptop").MemoryLimitMb; got != 128 {
		t.Errorf("a token that nobody used changes it to %d", got)
	}
	enter(named, "b", 64)
	path := "/nodes/api/nodes/laptop/memory-limit"
	own := []string{"X-Qits-Node-Key", testkit.Key("b")}
	_, before, _ := e.Call(t, gateway, "GET", "/nodes/api/agent/peers", nil, own...)
	e.Must(t, admin, "PUT", path, `{"memoryLimitMb":4096}`, nil)
	status, after, body := e.Call(t, gateway, "GET", "/nodes/api/agent/peers", nil, append(own, "If-None-Match", before.Get("ETag"))...)
	if status != 200 || after.Get("ETag") == before.Get("ETag") || !strings.Contains(string(body), `"memoryLimitMb":4096`) {
		t.Errorf("%d %s", status, body)
	}
	enter(token(""), "c", 4096) // a new join keeps it
	e.Join(t, "box", "box")
	if _, _, body := e.Call(t, gateway, "GET", "/nodes/api/gateway/peers", nil); strings.Contains(string(body), "memoryLimitMb") {
		t.Errorf("the gateway reads it: %s", body)
	}
	for _, wrong := range []string{"63", "4097", "0", "-1", `"x"`, "64.5"} {
		e.Refused(t, 400, "invalid-request", admin, "PUT", path, `{"memoryLimitMb":`+wrong+`}`)
		e.Refused(t, 400, "invalid-request", admin, "POST", "/nodes/api/join-tokens", `{"target":"laptop","memoryLimitMb":`+wrong+`}`)
	}
	e.Refused(t, 400, "invalid-request", admin, "PUT", path, "{}")
	e.Refused(t, 404, "unknown-node", admin, "PUT", "/nodes/api/nodes/nowhere/memory-limit", `{"memoryLimitMb":128}`)
	if status, _, _ := e.Call(t, "qits:agent", "PUT", path, `{"memoryLimitMb":128}`); status != 403 {
		t.Errorf("an agent may change it: %d", status)
	}
	e.Must(t, admin, "DELETE", "/nodes/api/nodes/laptop", nil, nil)
	enter(token(""), "d", 128)
}
