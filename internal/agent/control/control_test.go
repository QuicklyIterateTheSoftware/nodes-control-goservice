package control_test

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/server"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// The refusals come from the service itself, over a test database; the lists are its recordings.
func TestMain(m *testing.M) { testkit.Main(m) }

func recording(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile("../../../golden-masters/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestTheRecordedListIsRead(t *testing.T) {
	raw := recording(t, "nodes-asked-by-the-agent-of-one/getAgentPeers.json")
	l, err := control.ParseList([]byte(raw), testkit.Key("laptop"))
	if err != nil {
		t.Fatal(err)
	}
	p := l.Peers[0]
	if l.Self.Name != "laptop" || !slices.Equal(l.Self.Ports, []control.Port{{TCP: true, Port: 22}}) || l.Self.MemoryMb != 128 || l.Self.N() != 2 ||
		!p.Gateway || p.Endpoints[0].String() != "203.0.113.7:27812" || p.Endpoints[0].Host == "" || p.Direct.Caller != l.Self.ID || p.Direct.At.String() != "192.168.1.5:27812" {
		t.Errorf("%+v", l)
	}
	l, err = control.ParseList([]byte(recording(t, "two-nodes-at-one-place-asked-by-the-agent-of-one/getAgentPeers.json")), testkit.Key("laptop"))
	if err != nil || !slices.ContainsFunc(l.Peers, func(p control.Peer) bool { return p.Test != nil && p.Test.Addrs[0].String() == "192.168.1.5" }) {
		t.Errorf("%+v, %v", l, err)
	}

	change := func(old, new string) string {
		if !strings.Contains(raw, old) {
			t.Fatalf("no %s in the recording", old)
		}
		return strings.Replace(raw, old, new, 1)
	}
	for name, doc := range map[string]string{
		"another version": change(`"version": 1`, `"version": 2`), "no version": change(`"version": 1,`, ""), "no revision": change(`"revision": 6,`, ""),
		"another network": change("100.97.0.0/24", "100.97.0.0/16"), "a strange MTU": change(`"mtu": 1280`, `"mtu": 9000`), "no peers": change(`"peers"`, `"pears"`),
		"another node's": change(testkit.Key("laptop"), testkit.Key("nas")), "too large": raw + strings.Repeat(" ", 1<<20), "no JSON": raw[:200],
		"no ports": change(`"allowedPorts"`, `"ports"`), "little memory": change(`"memoryLimitMb": 128`, `"memoryLimitMb": 1`),
		"an address twice": change(`"address": "100.97.0.1"`, `"address": "100.97.0.2"`), "a foreign address": change(`"address": "100.97.0.1"`, `"address": "10.0.0.1"`),
		"a key twice": change(testkit.Key("platform"), testkit.Key("laptop")), "a broken key": change(testkit.Key("platform"), "AAAA"),
		"a public network": strings.ReplaceAll(raw, "100.97.0.", "1.1.1."), "the network of loopback": strings.ReplaceAll(raw, "100.97.0.", "127.0.0."),
		"another nodes' network": strings.ReplaceAll(raw, "100.97.0.", "100.98.1."), "a call into a gateway's network": change("192.168.1.5", "100.98.1.3"),
		"a negative revision": change(`"revision": 6`, `"revision": -6`), "a huge revision": change(`"revision": 6`, `"revision": 9007199254740992`),
		"a name with control characters": change(`"name": "laptop"`, `"name": "\u001b[2J"`), "a name with a line break": change(`"name": "platform"`, `"name": "a\nb"`),
		"an id with control characters": change(`"id": "`, `"id": "\u0007`),
		"a call to itself":              change("192.168.1.5", "127.0.0.1"), "a call to many": change("192.168.1.5", "224.0.0.1"), "a call into the tunnel": change("192.168.1.5", "100.97.0.1"),
	} {
		if l, err := control.ParseList([]byte(doc), testkit.Key("laptop")); err == nil {
			t.Errorf("%s was taken: %+v", name, l)
		}
	}
	tests := func(n int) string {
		two := recording(t, "two-nodes-at-one-place-asked-by-the-agent-of-one/getAgentPeers.json")
		many := ""
		for i := range n {
			many += fmt.Sprintf(`"192.168.2.%d", `, i+1)
		}
		i := strings.Index(two, `"addresses": [`) + len(`"addresses": [`)
		return two[:i] + strings.TrimSuffix(many, ", ") + two[i+strings.Index(two[i:], "]"):]
	}
	if _, err := control.ParseList([]byte(tests(8)), testkit.Key("laptop")); err != nil {
		t.Errorf("a test of 8 addresses: %v", err)
	}
	if _, err := control.ParseList([]byte(tests(9)), testkit.Key("laptop")); err == nil {
		t.Error("a test of 9 addresses was taken")
	}
	// What is not known: a port with another field stays closed, other things are left out.
	for doc, check := range map[string]func(*control.List) bool{
		change(`"port": 22`, `"port": 22, "from": ["nas"]`):    func(l *control.List) bool { return len(l.Self.Ports) == 0 },
		change(`"protocol": "tcp"`, `"protocol": "sctp"`):      func(l *control.List) bool { return len(l.Self.Ports) == 0 },
		change(`"role": "gateway"`, `"role": "observer"`):      func(l *control.List) bool { return len(l.Peers) == 0 },
		change(`"kind": "public"`, `"kind": "carrier-pigeon"`): func(l *control.List) bool { return len(l.Peers[0].Endpoints) == 0 },
		change(`"memoryLimitMb": 128`, `"later": true`):        func(l *control.List) bool { return l.Self.MemoryMb == 128 },
	} {
		if l, err := control.ParseList([]byte(doc), testkit.Key("laptop")); err != nil || !check(l) {
			t.Errorf("%+v, %v", l, err)
		}
	}
}

func signer(name string) ed25519.PrivateKey {
	seed := sha256.Sum256([]byte(name))
	return ed25519.NewKeyFromSeed(seed[:])
}

func client(e *testkit.Env, id, name string) *control.Client {
	return &control.Client{Base: e.URL, Audience: "nodes-control." + testkit.Domain, HTTP: http.DefaultClient, Now: e.Clock.Now, ID: id, Key: signer(name)}
}

func TestTheCallsAgainstTheService(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop", "nas")
	c := client(e, testkit.ID(1), "laptop")
	ctx := t.Context()
	public := func(name string) string {
		return base64.StdEncoding.EncodeToString(signer(name).Public().(ed25519.PublicKey))
	}

	if _, _, err := c.Peers(ctx, "", 0); !control.Is(err, 401, control.AgentRefused) {
		t.Errorf("before the join: %v", err)
	}
	token := e.Token(t, "laptop")
	key := func(token string) ed25519.PublicKey {
		_, text, _ := strings.Cut(token, ".")
		key, _ := base64.RawURLEncoding.DecodeString(text)
		return key
	}
	if _, err := c.Join(ctx, token, signer("another service").Public().(ed25519.PublicKey), testkit.Key("laptop"), public("laptop")); err == nil {
		t.Error("the answer of another service was taken")
	}
	first, err := c.Join(ctx, token, key(token), testkit.Key("laptop"), public("laptop"))
	if err != nil {
		t.Fatal(err)
	}
	if again, err := c.Join(ctx, token, key(token), testkit.Key("laptop"), public("laptop")); err != nil || string(again) != string(first) {
		t.Errorf("the same join again: %s, %v", again, err)
	}
	if _, err := c.Join(ctx, token, key(token), testkit.Key("other"), public("other")); !control.Is(err, 403, control.TokenRefused) {
		t.Errorf("a used token: %v", err)
	}
	if _, err := c.Join(ctx, e.Token(t, "nas"), key(token), testkit.Key("laptop"), public("nas")); !control.Is(err, 409, control.KeyInUse) {
		t.Errorf("a key of another: %v", err)
	}

	raw, etag, err := c.Peers(ctx, "", 0)
	if err != nil || etag == "" {
		t.Fatalf("%s, %v", raw, err)
	}
	if _, err := control.ParseList(raw, testkit.Key("laptop")); err != nil {
		t.Error(err)
	}
	if raw, same, err := c.Peers(ctx, etag, time.Second); raw != nil || same != etag || err != nil {
		t.Errorf("without a change: %s, %v", raw, err)
	}
	report := control.Report{Port: 27812, Addresses: []control.ReportedAddress{{Address: "192.168.1.20", Interface: "eth0", Kind: "lan"}}, Paths: []control.Path{}}
	if err := c.Report(ctx, report); err != nil {
		t.Error(err)
	}
	report.Port = 0
	if err := c.Report(ctx, report); !control.Is(err, 400, "invalid-request") {
		t.Errorf("a wrong report: %v", err)
	}

	// A machine without a clock begins at 1970: after the refusal it knows the time, and no path is that old.
	report.Port = 27812
	c.Now = func() time.Time { return time.Unix(100, 0) }
	report.Paths = []control.Path{{Peer: testkit.ID(2), Way: control.WayNone, Since: time.Unix(50, 0)}}
	report.Tests = []control.TestResult{{Peer: testkit.ID(2), Address: "192.168.1.5", Port: 27812, TestedAt: time.Unix(60, 0)}}
	if err := c.Report(ctx, report); err != nil {
		t.Errorf("without a clock: %v", err)
	}

	// The machine's clock is wrong by an hour: the answer tells the time, and the call is made again.
	real := e.Clock.Now
	c.Now = func() time.Time { return real().Add(-time.Hour) }
	if _, _, err := c.Peers(ctx, "", 0); err != nil || c.Skew() != time.Hour {
		t.Errorf("with a wrong clock: %v, skew %s", err, c.Skew())
	}
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/laptop", nil, nil)
	if _, _, err := c.Peers(ctx, etag, 0); !control.Is(err, 401, control.AgentRefused) {
		t.Errorf("after the removal: %v", err)
	}
}

func TestTheLimitSaysWhenToComeBack(t *testing.T) {
	e := testkit.StartLimited(t, server.NewLimits())
	e.Sync(t, "laptop")
	e.Join(t, "laptop", "laptop")
	c := client(e, testkit.ID(1), "laptop")
	for range 30 {
		_, _, err := c.Peers(t.Context(), "", 0)
		if r, ok := err.(*control.Refusal); ok && r.Status == 429 {
			if r.RetryAfter < time.Second {
				t.Errorf("%+v", r)
			}
			return
		}
	}
	t.Error("no limit")
}

// What stands between the agent and the service may answer, too: no page of a proxy is a refusal of the service.
func TestAStrangersAnswerHasNoCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "<html>", 401) }))
	defer srv.Close()
	c := &control.Client{Base: srv.URL, HTTP: http.DefaultClient, Now: time.Now, ID: "x", Key: signer("x")}
	if _, _, err := c.Peers(t.Context(), "", 0); !control.Is(err, 401, "") {
		t.Error(err)
	}
}
