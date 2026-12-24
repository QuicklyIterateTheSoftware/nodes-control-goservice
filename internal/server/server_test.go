package server_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"golang.org/x/time/rate"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/system"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const admin = testkit.Admin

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
	Report                                *struct {
		ReportedAt   time.Time
		AgentVersion string
		Port         int
		Wsl2Nat      bool
		Addresses    []struct{ Address, Interface, Kind string }
	}
}

type peer struct {
	ID, Address, PublicKey, Role string
	Name                         *string
	Endpoints                    []map[string]any
	Direct                       *direct
	Test                         *struct {
		Addresses []string
		Port      int
	}
	Revision int64
}

type direct struct {
	Caller, Address string
	Port            int
}

type list struct {
	Version  int
	Revision int64
	Network  struct {
		CIDR string
		MTU  int
	}
	Self struct {
		ID, Address, PublicKey, Role string
		Endpoints                    []map[string]any
		Name                         *string
		AllowedPorts                 []port
		MemoryLimitMb                int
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

// peers are the agent's own list, for the machine name.
func peers(t *testing.T, e *testkit.Env, id int, name string) (out list) {
	t.Helper()
	e.Must(t, "", "GET", "/nodes/api/agent/peers", nil, &out, e.Agent(t, testkit.ID(id), name)...)
	return out
}

var join = testkit.JoinBody

func TestAMachineJoins(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "ws-proof")

	var invited struct {
		Token     string
		ExpiresAt time.Time
		Node      node
	}
	e.Must(t, admin, "POST", "/nodes/api/join-tokens", map[string]any{"target": "laptop", "ttlMinutes": 5}, &invited)
	if want := e.Clock.Now().Add(5 * time.Minute); !invited.ExpiresAt.Equal(want) || !invited.Node.JoinTokenExpiresAt.Equal(want) {
		t.Errorf("expires %s, node %v", invited.ExpiresAt, invited.Node.JoinTokenExpiresAt)
	}
	// The first node, on an empty network.
	var got list
	e.Must(t, "", "POST", "/join", join(invited.Token, "laptop"), &got)
	if got.Version != 1 || got.Network.CIDR != "100.97.0.0/24" || got.Network.MTU != 1280 || got.Peers == nil || len(got.Peers) != 0 {
		t.Errorf("list %+v", got)
	}
	if s := got.Self; s.ID != testkit.ID(2) || str(s.Name) != "laptop" || s.Address != "100.97.0.1" || s.PublicKey != testkit.Key("laptop") ||
		s.Role != "node" || s.AllowedPorts == nil || len(s.AllowedPorts) != 0 {
		t.Errorf("self %+v", got.Self)
	}
	equal(t, names(t, e), []string{"laptop private 100.97.0.1"})
	n := get(t, e, "laptop")
	if str(n.Address) != "100.97.0.1" || str(n.PublicKey) != testkit.Key("laptop") || n.JoinTokenExpiresAt != nil || !n.JoinedAt.Equal(e.Clock.Now()) || n.LastContactAt != nil {
		t.Errorf("node %+v", n)
	}

	e.Join(t, "ws-proof", "ws-proof")
	list := peers(t, e, 2, "laptop")
	if len(list.Peers) != 1 || list.Peers[0].Address != "100.97.0.2" || list.Peers[0].Role != "node" || list.Peers[0].Endpoints == nil || list.Peers[0].PublicKey != testkit.Key("ws-proof") {
		t.Errorf("list %+v", list)
	}
}

// A gateway is a node like the others, with a recorded address. There can be several, and any can go.
func TestGateways(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "other")
	e.Gateway(t, "platform") // before it joins
	e.Join(t, "platform", "platform")
	e.Join(t, "laptop", "laptop")
	want := "[map[address:203.0.113.7 host:public.platform.nodes.example.org kind:public port:27812]]"
	if self := peers(t, e, 1, "platform").Self; self.Role != "gateway" || fmt.Sprint(self.Endpoints) != want {
		t.Errorf("self %+v", self)
	}
	before := peers(t, e, 2, "laptop")
	if p := before.Peers; len(p) != 1 || p[0].Role != "gateway" || p[0].ID != testkit.ID(1) || fmt.Sprint(p[0].Endpoints) != want {
		t.Errorf("peers %+v", p)
	}
	e.Join(t, "other", "other")
	e.Gateway(t, "other")
	if p := peers(t, e, 2, "laptop").Peers; len(p) != 2 || p[0].Role != "gateway" || p[1].Role != "gateway" || p[1].Revision == before.Peers[0].Revision {
		t.Errorf("peers %+v", p)
	}
	e.Must(t, admin, "DELETE", "/nodes/api/nodes/platform", nil, nil)
	if p := peers(t, e, 2, "laptop").Peers; len(p) != 1 || p[0].ID != testkit.ID(3) {
		t.Errorf("peers %+v", p)
	}
	e.Must(t, admin, "PUT", "/nodes/api/nodes/other/public-addresses", `{"addresses":[]}`, nil)
	if p := peers(t, e, 2, "laptop").Peers; p[0].Role != "node" || len(p[0].Endpoints) != 0 {
		t.Errorf("peers %+v", p)
	}
}

func TestAJoinTokenWorksOnce(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop")
	e.Gateway(t, "platform")
	refused := func(token, key string) string {
		t.Helper()
		status, _, body := e.Call(t, "", "POST", "/join", join(token, key))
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
	e.Must(t, "", "POST", "/join", join(token, "one"), nil)
	revision := get(t, e, "laptop")
	e.Must(t, "", "POST", "/join", join(token, "one"), nil) // its answer was lost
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
	token, _, _ := strings.Cut(e.Token(t, "laptop"), ".")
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
	e.Gateway(t, "platform")
	token := e.Token(t, "laptop")
	const machines = 8
	statuses := make([]int, machines)
	var wg sync.WaitGroup
	for i := range machines {
		wg.Go(func() {
			statuses[i], _, _ = e.Call(t, "", "POST", "/join", join(token, fmt.Sprint("machine", i)))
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
	e.Gateway(t, "platform")
	var wg sync.WaitGroup
	for _, target := range targets {
		token := e.Token(t, target)
		wg.Go(func() {
			if status, _, body := e.Call(t, "", "POST", "/join", join(token, target)); status != 200 {
				t.Errorf("%s: %d %s", target, status, body)
			}
		})
	}
	wg.Wait()
	addresses := map[string]bool{}
	for _, target := range targets {
		addresses[str(get(t, e, target).Address)] = true
	}
	if len(addresses) != len(targets) || !addresses["100.97.0.1"] || !addresses["100.97.0.7"] {
		t.Errorf("addresses %v", addresses)
	}
}

func TestANewJoinReplacesTheKeyAndKeepsTheRest(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "other")
	e.Gateway(t, "platform")
	e.Join(t, "laptop", "old")
	e.Join(t, "other", "other")
	e.Must(t, admin, "PUT", "/nodes/api/nodes/laptop/allowed-ports", map[string]any{"ports": []port{{"tcp", 22}}}, nil)
	e.Join(t, "laptop", "new")
	n := get(t, e, "laptop")
	if str(n.Address) != "100.97.0.1" || str(n.PublicKey) != testkit.Key("new") || len(n.AllowedPorts) != 1 {
		t.Errorf("node %+v", n)
	}
	e.Refused(t, 401, "agent-refused", "", "GET", "/nodes/api/agent/peers", nil, e.Agent(t, testkit.ID(2), "old")...)
	if p := peers(t, e, 3, "other").Peers; len(p) != 1 || p[0].PublicKey != testkit.Key("new") {
		t.Errorf("peers %+v", p)
	}
}

func TestAJoinThatCannotWorkLeavesTheToken(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "other")
	token := e.Token(t, "laptop")
	e.Join(t, "other", "other")
	with := func(field string, value any) map[string]any {
		body := join(token, "laptop")
		body[field] = value
		return body
	}
	e.Refused(t, 409, "key-in-use", "", "POST", "/join", with("publicKey", testkit.Key("other")))
	e.Refused(t, 409, "key-in-use", "", "POST", "/join", with("signingKey", testkit.SigningKey("other")))
	for _, field := range []string{"publicKey", "signingKey"} {
		key := with(field, nil)
		delete(key, field)
		for _, body := range []any{key, with(field, ""), with(field, "abc"), with(field, testkit.Key("x")[:43]+"B"), with(field, testkit.Key("x")+"\n")} {
			e.Refused(t, 400, "invalid-request", "", "POST", "/join", body)
		}
	}
	for _, body := range []any{"", "[]", "{", strings.Repeat(" ", 5000)} {
		e.Refused(t, 400, "invalid-request", "", "POST", "/join", body)
	}
	e.Must(t, "", "POST", "/join", join(token, "laptop"), nil)
	// The same token and tunnel key, and another agent's key.
	e.Refused(t, 403, "token-refused", "", "POST", "/join", with("signingKey", testkit.SigningKey("x")))
}

func TestTheNetworkIsFull(t *testing.T) {
	e := testkit.Start(t)
	e.Nodes.Network.CIDR = netip.MustParsePrefix("100.97.0.0/29") // .7 is the broadcast address
	targets := []string{"a", "b", "c", "d", "e", "f", "g"}
	e.Sync(t, targets...)
	e.Gateway(t, "a")
	for _, target := range targets[:6] {
		e.Join(t, target, target)
	}
	if last := str(get(t, e, "f").Address); last != "100.97.0.6" {
		t.Errorf("the last address is %s", last)
	}
	token := e.Token(t, "g")
	e.Refused(t, 503, "network-full", "", "POST", "/join", join(token, "g"))
	e.Join(t, "c", "c again") // it has its address
	e.Must(t, admin, "DELETE", "/nodes/api/nodes/b", nil, nil)
	e.Must(t, "", "POST", "/join", join(token, "g"), nil)
	if got := str(get(t, e, "g").Address); got != "100.97.0.2" {
		t.Errorf("the free address is not given: %s", got)
	}
}

func TestRemove(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop")
	e.Gateway(t, "platform")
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
	e.Refused(t, 403, "token-refused", "", "POST", "/join", join(token, "laptop"))
	e.Refused(t, 401, "agent-refused", "", "GET", "/nodes/api/agent/peers", nil, e.Agent(t, testkit.ID(2), "laptop")...)
	e.Must(t, admin, "DELETE", "/nodes/api/nodes/platform", nil, nil)
	equal(t, names(t, e), []string{"public.platform public 203.0.113.7"}) // they are the machine's
	e.Refused(t, 404, "unknown-node", admin, "DELETE", "/nodes/api/nodes/nowhere", nil)
}

func TestTheTargetNamesTheNode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "Old Box", "spare")
	e.Gateway(t, "platform")
	e.Join(t, "laptop", "laptop")
	e.Join(t, testkit.ID(3), "box")

	n := get(t, e, testkit.ID(3))
	if n.Name != nil || str(n.NameProblem) != "not-a-dns-label" || n.Target != "Old Box" || n.Address == nil {
		t.Errorf("a name that is no label: %+v", n)
	}
	if !strings.Contains(e.Log.String(), "a node has no name") {
		t.Error("it is not reported")
	}
	equal(t, names(t, e), []string{"laptop private 100.97.0.1", "public.platform public 203.0.113.7"})

	// Renamed: the node follows, its address stays.
	e.Sync(t, "host", "notebook", "box", "spare")
	equal(t, names(t, e), []string{"box private 100.97.0.2", "public.host public 203.0.113.7", "notebook private 100.97.0.1"})
	if own := peers(t, e, 2, "laptop"); str(own.Self.Name) != "notebook" || str(own.Peers[0].Name) != "box" {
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
	e.Gateway(t, "platform")
	e.Join(t, "laptop", "laptop")
	e.Join(t, "box", "box")
	token := e.Token(t, "laptop")

	// The event.
	if err := e.Nodes.TargetDeleted(t.Context(), testkit.ID(2)); err != nil {
		t.Fatal(err)
	}
	e.Refused(t, 404, "unknown-node", admin, "GET", "/nodes/api/nodes/laptop", nil)
	e.Refused(t, 403, "token-refused", "", "POST", "/join", join(token, "laptop"))
	equal(t, names(t, e), []string{"box private 100.97.0.2", "public.platform public 203.0.113.7"})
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
	e.Gateway(t, "platform")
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
	e.Gateway(t, "platform")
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
	e.Gateway(t, "platform")
	put := "/nodes/api/nodes/laptop/public-addresses"
	entry := func(address string, port int) map[string]any {
		return map[string]any{"address": address, "port": port}
	}
	body := func(entries ...map[string]any) map[string]any {
		if entries == nil {
			entries = []map[string]any{}
		}
		return map[string]any{"addresses": entries}
	}
	var n node
	e.Must(t, admin, "PUT", put, body(entry("2001:db8::1", 27812), entry("203.0.113.9", 27812)), &n)
	if len(n.PublicAddresses) != 2 {
		t.Errorf("node %+v", n)
	}
	equal(t, names(t, e), []string{"public.laptop public 203.0.113.9,2001:db8::1", "public.platform public 203.0.113.7"})

	for _, address := range []string{"", "x", "10.0.0.1", "192.168.1.1", "100.64.0.1", "100.97.0.1", "127.0.0.1", "169.254.1.1", "224.0.0.1", "0.0.0.0", "255.255.255.255", "::1", "fe80::1", "fe80::1%eth0", "fd00::1", "::ffff:203.0.113.7", "203.0.113.7/32"} {
		e.Refused(t, 400, "invalid-request", admin, "PUT", put, body(entry(address, 27812)))
	}
	ok := entry("203.0.113.9", 27812)
	for _, wrong := range []any{"", "{}", `{"addresses":null}`, body(ok, ok), body(entry("203.0.113.9", 0)), body(entry("203.0.113.9", 65536)),
		body(map[string]any{"address": "203.0.113.9"}), body(map[string]any{"port": 1}),
		body(ok, entry("2001:db8::1", 27813)), body(slices.Repeat([]map[string]any{ok}, 9)...)} {
		e.Refused(t, 400, "invalid-request", admin, "PUT", put, wrong)
	}
	e.Must(t, admin, "PUT", put, body(ok), nil)
	equal(t, names(t, e), []string{"public.laptop public 203.0.113.9", "public.platform public 203.0.113.7"})
}

// qits-dns refuses more than 300 names of one source, and would keep the old ones for ever.
func TestTheNamesStayBelowTheLimitOfDNS(t *testing.T) {
	e := testkit.Start(t)
	var targets []string
	for i := range 60 {
		targets = append(targets, fmt.Sprintf("node-%02d", i))
	}
	e.Sync(t, targets...)
	body := map[string]any{"addresses": []any{map[string]any{"address": "203.0.113.9", "port": 27812}}}
	for _, target := range targets[:46] {
		e.Must(t, admin, "PUT", "/nodes/api/nodes/"+target+"/public-addresses", body, nil)
	}
	e.Refused(t, 409, "too-many-gateways", admin, "PUT", "/nodes/api/nodes/node-50/public-addresses", body)
	e.Must(t, admin, "PUT", "/nodes/api/nodes/node-00/public-addresses", body, nil)
	if got := len(names(t, e)); got+254 != 300 {
		t.Errorf("%d public names", got)
	}
}

func TestAllowedPorts(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "box")
	e.Gateway(t, "platform")
	e.Join(t, "laptop", "laptop")
	e.Join(t, "box", "box")
	path := "/nodes/api/nodes/laptop/allowed-ports"
	var n node
	e.Must(t, admin, "PUT", path, `{"ports":[{"protocol":"udp","port":53},{"protocol":"tcp","port":22}]}`, &n)
	if !slices.Equal(n.AllowedPorts, []port{{"tcp", 22}, {"udp", 53}}) {
		t.Errorf("ports %v", n.AllowedPorts)
	}
	own, other := peers(t, e, 2, "laptop"), peers(t, e, 3, "box")
	if len(own.Self.AllowedPorts) != 2 {
		t.Errorf("self %+v", own.Self)
	}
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

func TestOnlyTheAgentOfANodeIsHeard(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop", "box", "spare")
	e.Join(t, "laptop", "laptop")
	e.Join(t, "box", "box")
	path, id := "/nodes/api/agent/peers", testkit.ID(1)
	refused := func(what, code, token string) {
		t.Helper()
		before := t.Failed()
		if e.Refused(t, 401, code, "", "GET", path, nil, "Nodes-Agent-Token", token); t.Failed() && !before {
			t.Error("this was:", what)
		}
	}
	changed := func(claim string, value any) string {
		claims := e.Claims(id)
		if claims[claim] = value; value == nil {
			delete(claims, claim)
		}
		return testkit.Sign(t, "laptop", claims)
	}
	now := e.Clock.Now()
	at := func(d time.Duration) int64 { return now.Add(d).Unix() }

	good := testkit.Sign(t, "laptop", e.Claims(id))
	e.Must(t, "", "GET", path, nil, nil, "Nodes-Agent-Token", good)
	refused("a second use", "token-replayed", good)

	refused("nothing", "agent-refused", "")
	refused("no token", "agent-refused", "a.b.c")
	refused("a huge one", "agent-refused", strings.Repeat("a", 5000))
	refused("another node's key", "agent-refused", testkit.Sign(t, "box", e.Claims(id)))
	refused("a node that has not joined", "agent-refused", testkit.Sign(t, "spare", e.Claims(testkit.ID(3))))
	refused("no such node", "agent-refused", testkit.Sign(t, "laptop", e.Claims(testkit.ID(9))))
	refused("an id in another form", "agent-refused", changed("sub", strings.ToUpper(id)))
	refused("a name", "agent-refused", changed("sub", "laptop"))
	refused("another service", "agent-refused", changed("aud", "qits-platform"))
	for _, claim := range []string{"sub", "aud", "iat", "exp", "jti"} {
		refused("without "+claim, "agent-refused", changed(claim, nil))
	}
	refused("a short id", "agent-refused", changed("jti", "x"))
	refused("a long life", "agent-refused", changed("exp", at(121*time.Second)))
	refused("a life backwards", "agent-refused", changed("exp", at(-time.Second)))
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, e.Claims(id)).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	refused("unsigned", "agent-refused", unsigned)
	// The public key, taken for a shared secret.
	raw, _ := base64.StdEncoding.DecodeString(testkit.SigningKey("laptop"))
	shared, err := jwt.NewWithClaims(jwt.SigningMethodHS256, e.Claims(id)).SignedString(raw)
	if err != nil {
		t.Fatal(err)
	}
	refused("HS256", "agent-refused", shared)

	// A clock that is a little wrong does no harm; one that is more learns the time.
	life := func(from, to time.Duration) string {
		claims := e.Claims(id)
		claims["iat"], claims["exp"] = at(from), at(to)
		return testkit.Sign(t, "laptop", claims)
	}
	e.Must(t, "", "GET", path, nil, nil, "Nodes-Agent-Token", life(-110*time.Second, -50*time.Second))
	e.Must(t, "", "GET", path, nil, nil, "Nodes-Agent-Token", life(50*time.Second, 110*time.Second))
	refused("a slow clock", "clock-skew", life(-3*time.Minute, -2*time.Minute))
	refused("a fast clock", "clock-skew", life(2*time.Minute, 3*time.Minute))
	_, _, body := e.Call(t, "", "GET", path, nil, "Nodes-Agent-Token", life(-3*time.Minute, -2*time.Minute))
	if !strings.Contains(string(body), `"serverTime":"`+now.Format(time.RFC3339)+`"`) {
		t.Errorf("%s", body)
	}
	// Nobody without the key learns more than that it was refused.
	claims := e.Claims(id)
	claims["exp"] = at(-time.Hour)
	refused("expired and not its key", "agent-refused", testkit.Sign(t, "box", claims))

	// Used tokens are forgotten once they are of no use.
	e.Clock.Add(time.Hour)
	e.Must(t, "", "GET", path, nil, nil, e.Agent(t, id, "laptop")...)
	var kept int
	if err := e.Pool.QueryRow(t.Context(), "SELECT count(*) FROM agent_token").Scan(&kept); err != nil || kept != 1 {
		t.Errorf("%d tokens are kept, %v", kept, err)
	}
	refused("the first one, much later", "clock-skew", good)
}

// A node that is removed or replaced while its agent waits gets no list any more.
func TestARemovedNodeIsRefusedAtOnce(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop", "box")
	e.Join(t, "laptop", "laptop")
	e.Join(t, "box", "box")
	path := "/nodes/api/agent/peers"
	waiting := func(id int, name string) chan int {
		_, header, _ := e.Call(t, "", "GET", path, nil, e.Agent(t, testkit.ID(id), name)...)
		headers := e.Agent(t, testkit.ID(id), name, "If-None-Match", header.Get("ETag"), "Prefer", "wait=50")
		status := make(chan int, 1)
		go func() {
			code, _, _ := e.Call(t, "", "GET", path, nil, headers...)
			status <- code
		}()
		time.Sleep(200 * time.Millisecond)
		return status
	}
	ends := func(status chan int) {
		t.Helper()
		select {
		case code := <-status:
			if code != 401 {
				t.Errorf("%d", code)
			}
		case <-time.After(10 * time.Second):
			t.Error("it waits on")
		}
	}
	removed := waiting(1, "laptop")
	e.Must(t, admin, "DELETE", "/nodes/api/nodes/laptop", nil, nil)
	ends(removed)
	e.Refused(t, 401, "agent-refused", "", "GET", path, nil, e.Agent(t, testkit.ID(1), "laptop")...)
	replaced := waiting(2, "box")
	e.Join(t, "box", "a new box")
	ends(replaced)
	e.Refused(t, 401, "agent-refused", "", "GET", path, nil, e.Agent(t, testkit.ID(2), "box")...)
	// The same tunnel key, and another agent's signature.
	waits := waiting(2, "a new box")
	body := join(e.Token(t, "box"), "a new box")
	body["signingKey"] = testkit.SigningKey("its next agent")
	e.Must(t, "", "POST", "/join", body, nil)
	ends(waits)
}

func TestTheRateIsLimited(t *testing.T) {
	e := testkit.StartLimited(t, server.NewLimits())
	e.Sync(t, "laptop", "box")
	e.Join(t, "laptop", "laptop")
	e.Join(t, "box", "box")
	until := func(what string, most int, call func() (int, http.Header)) {
		t.Helper()
		for range most {
			if status, header := call(); status == 429 {
				if header.Get("Retry-After") == "" {
					t.Error("without Retry-After")
				}
				return
			}
		}
		t.Errorf("%s: %d calls and no limit", what, most)
	}
	agent := func(id int, name string) (int, http.Header) {
		status, header, _ := e.Call(t, "", "GET", "/nodes/api/agent/peers", nil, e.Agent(t, testkit.ID(id), name)...)
		return status, header
	}
	until("one agent", 60, func() (int, http.Header) { return agent(1, "laptop") })
	if status, _ := agent(2, "box"); status != 200 {
		t.Errorf("another agent pays for it: %d", status)
	}
	// Calls that nobody signed run into the shared limit, and take nothing from the nodes.
	until("unsigned calls", 1000, func() (int, http.Header) {
		status, header, _ := e.Call(t, "", "GET", "/nodes/api/agent/peers", nil, "Nodes-Agent-Token", "junk")
		return status, header
	})
	if status, _ := agent(2, "box"); status != 200 {
		t.Errorf("strangers lock an agent out: %d", status)
	}
	until("joins", 200, func() (int, http.Header) {
		status, header, _ := e.Call(t, "", "POST", "/join", join("x", "x"))
		return status, header
	})
}

// What a node may do is counted before anything is stored, so many calls at once leave no more tokens than the
// limit lets through.
func TestALimitedNodeStoresNothing(t *testing.T) {
	limits := server.NewLimits()
	limits.PerNode = func() *rate.Limiter { return rate.NewLimiter(0, 10) }
	e := testkit.StartLimited(t, limits)
	e.Sync(t, "laptop")
	e.Join(t, "laptop", "laptop")
	var calls sync.WaitGroup
	for range 16 {
		calls.Go(func() {
			for range 10 {
				e.Call(t, "", "GET", "/nodes/api/agent/peers", nil, e.Agent(t, testkit.ID(1), "laptop")...)
			}
		})
	}
	calls.Wait()
	var kept int
	if err := e.Pool.QueryRow(t.Context(), "SELECT count(*) FROM agent_token").Scan(&kept); err != nil || kept != 10 {
		t.Errorf("160 calls left %d tokens, %v; the limit lets 10 through", kept, err)
	}
}

// Strangers use up their own limit only: a node still learns what is wrong with its token. That counts for the node.
func TestStrangersDoNotHideWhatIsWrong(t *testing.T) {
	limits := server.NewLimits()
	limits.Refused = rate.NewLimiter(0, 0)
	limits.PerNode = func() *rate.Limiter { return rate.NewLimiter(0, 4) }
	e := testkit.StartLimited(t, limits)
	e.Sync(t, "laptop", "box")
	e.Join(t, "laptop", "laptop")
	e.Join(t, "box", "box")
	refused := func(status int, code, token string) {
		t.Helper()
		e.Refused(t, status, code, "", "GET", "/nodes/api/agent/peers", nil, "Nodes-Agent-Token", token)
	}
	slow := func(id int, name string) string {
		claims := e.Claims(testkit.ID(id))
		then := e.Clock.Now().Add(-10 * time.Minute)
		claims["iat"], claims["exp"] = then.Unix(), then.Add(time.Minute).Unix()
		return testkit.Sign(t, name, claims)
	}
	refused(429, "rate-limited", "junk")
	refused(429, "rate-limited", slow(1, "box")) // not its key
	good := e.Agent(t, testkit.ID(1), "laptop")
	e.Must(t, "", "GET", "/nodes/api/agent/peers", nil, nil, good...)
	refused(401, "token-replayed", good[1])
	refused(401, "clock-skew", slow(1, "laptop"))
	refused(401, "clock-skew", slow(1, "laptop"))
	refused(429, "rate-limited", slow(1, "laptop")) // its fifth call
	refused(401, "clock-skew", slow(2, "box"))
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
	e.Gateway(t, "platform")
	e.Join(t, "laptop", "laptop")
	path := "/nodes/api/agent/peers"
	with := func(headers ...string) []string { return e.Agent(t, testkit.ID(2), "laptop", headers...) }

	status, header, body := e.Call(t, "", "GET", path, nil, with()...)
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
	status, header, body = e.Call(t, "", "GET", path, nil, with("If-None-Match", tag)...)
	if status != 304 || header.Get("ETag") != tag || len(body) != 0 {
		t.Errorf("%d %q %s", status, header.Get("ETag"), body)
	}
	start := time.Now()
	if status, _, _ = e.Call(t, "", "GET", path, nil, with("If-None-Match", tag, "Prefer", "wait=1")...); status != 304 || time.Since(start) < 900*time.Millisecond {
		t.Errorf("%d after %s", status, time.Since(start))
	}
	// Without a tag there is nothing to wait for.
	if status, _, _ = e.Call(t, "", "GET", path, nil, with("Prefer", "wait=50")...); status != 200 {
		t.Errorf("%d", status)
	}

	changed := make(chan list)
	go func() {
		var got list
		defer func() { changed <- got }()
		e.Must(t, "", "GET", path, nil, &got, with("If-None-Match", tag, "Prefer", "respond-async, wait=50")...)
	}()
	time.Sleep(100 * time.Millisecond)
	e.Join(t, "box", "box")
	select {
	case got := <-changed:
		if got.Revision == first.Revision || len(got.Peers) != 1 || got.Peers[0].Address != "100.97.0.2" {
			t.Errorf("list %+v", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the change does not arrive")
	}
	e.Refused(t, 400, "invalid-request", "", "GET", path, nil, with("Prefer", "wait=soon")...)
	e.Refused(t, 400, "invalid-request", "", "GET", path, nil, with("Prefer", "wait=-1")...)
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
	e.Gateway(t, "platform")
	token := e.Token(t, "laptop")
	e.Exec(t, "ALTER TABLE node RENAME TO away")
	e.Refused(t, 503, "unavailable", "", "GET", "/nodes/api/names?project=nodes", nil)
	e.Refused(t, 503, "unavailable", "", "POST", "/join", join(token, "laptop"))
	e.Refused(t, 500, "internal", "", "GET", "/nodes/api/agent/peers", nil, e.Agent(t, testkit.ID(2), "laptop")...)
	e.Exec(t, "ALTER TABLE away RENAME TO node")
	e.Must(t, "", "POST", "/join", join(token, "laptop"), nil)
}

func TestProbesAndSpec(t *testing.T) {
	e := testkit.Start(t)
	for _, path := range []string{"/nodes/q/health/ready", "/nodes/q/health/live", "/nodes/q/openapi"} {
		caller := ""
		if path == "/nodes/q/openapi" {
			caller = admin
		}
		if status, _, body := e.Call(t, caller, "GET", path, nil); status != 200 || len(body) == 0 {
			t.Errorf("%s: %d", path, status)
		}
	}
}

func TestTheMemoryOfAnAgent(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "box")
	e.Gateway(t, "platform")
	token := func(more string) string {
		t.Helper()
		var out struct{ Token string }
		e.Must(t, admin, "POST", "/nodes/api/join-tokens", `{"target":"laptop"`+more+`}`, &out)
		return out.Token
	}
	enter := func(token, name string, want int) {
		t.Helper()
		var got list
		e.Must(t, "", "POST", "/join", join(token, name), &got)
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
	own := func(more ...string) []string { return e.Agent(t, testkit.ID(2), "b", more...) }
	_, before, _ := e.Call(t, "", "GET", "/nodes/api/agent/peers", nil, own()...)
	e.Must(t, admin, "PUT", path, `{"memoryLimitMb":4096}`, nil)
	status, after, body := e.Call(t, "", "GET", "/nodes/api/agent/peers", nil, own("If-None-Match", before.Get("ETag"))...)
	if status != 200 || after.Get("ETag") == before.Get("ETag") || !strings.Contains(string(body), `"memoryLimitMb":4096`) {
		t.Errorf("%d %s", status, body)
	}
	enter(token(""), "c", 4096) // a new join keeps it
	e.Join(t, "box", "box")
	if _, _, body := e.Call(t, "", "GET", "/nodes/api/agent/peers", nil, e.Agent(t, testkit.ID(3), "box")...); strings.Contains(string(body), "4096") {
		t.Errorf("another node reads it: %s", body)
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
