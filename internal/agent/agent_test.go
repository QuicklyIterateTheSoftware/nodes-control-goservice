package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/tun"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/uses"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// Whole agents, with the real control service over a test database, on machines in memory.
func TestMain(m *testing.M) {
	if raw := os.Getenv(childEnv); raw != "" { // memory_test.go
		if err := child(raw); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	testkit.Main(m)
}

const service = "https://nodes." + testkit.Domain

// outside is the service's public address, for a join, with the ingress on 8443; outside443 with it on 443.
const (
	outside443 = "https://nodes.public." + testkit.Domain
	outside    = outside443 + ":8443"
)

// wrongToken has the form of a join token.
var wrongToken = "qits_node_" + strings.Repeat("x", 43) + "." + strings.Repeat("A", 43)

// place is a network of machines with one control service.
type place struct {
	*testkit.Env
	t    *testing.T
	net  *agenttest.Internet
	down atomic.Bool // the control service
	lose atomic.Bool // the next answer

	public  string                               // what the public ingress reaches
	between atomic.Pointer[func(*http.Response)] // what the public ingress makes of an answer
	key     atomic.Value                         // the download key of the last call there, which the ingress takes off
}

// RoundTrip is the way to the service, whose name and certificate do not exist here.
func (p *place) RoundTrip(r *http.Request) (*http.Response, error) {
	if p.down.Load() {
		return nil, errors.New("connection refused")
	}
	at := p.URL
	switch {
	case strings.HasPrefix(r.URL.String(), service+"/"):
	case strings.HasPrefix(r.URL.String(), outside+"/"), strings.HasPrefix(r.URL.String(), outside443+"/"):
		at = p.public
	default:
		return nil, fmt.Errorf("a call to %s", r.URL)
	}
	to, err := url.Parse(at)
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	if at == p.public {
		p.key.Store(r.Header.Get("Qits-Key"))
		r.Header.Del("Qits-Key")
	}
	r.URL.Scheme, r.URL.Host, r.Host = to.Scheme, to.Host, ""
	res, err := http.DefaultTransport.RoundTrip(r)
	if change := p.between.Load(); err == nil && change != nil && at == p.public {
		(*change)(res)
	}
	if err == nil && p.lose.Swap(false) {
		_ = res.Body.Close()
		return nil, errors.New("connection reset")
	}
	if err == nil && p.down.Load() {
		_ = res.Body.Close()
		return nil, errors.New("connection reset")
	}
	return res, err
}

func (p *place) http() *http.Client { return &http.Client{Transport: p} }

type box struct {
	p       *place
	name    string
	id      string
	dir     string
	lan     string
	machine *agenttest.Machine
	host    *agenttest.Host
	log     *lines
	ways    *agent.Outside // instead of the short way of place.RoundTrip
	measure agent.Measure
	kernel  *kernel
	more    func(*agent.Options)
	stop    context.CancelFunc
	ended   chan error
}

type lines struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lines) Write(b []byte) (int, error) { l.mu.Lock(); defer l.mu.Unlock(); return l.b.Write(b) }
func (l *lines) String() string              { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

func newPlace(t *testing.T, targets ...string) *place {
	p := &place{Env: testkit.Start(t), t: t, net: agenttest.New(time.Millisecond)}
	p.public = p.Public(t, nil)
	p.Sync(t, targets...)
	return p
}

func (p *place) box(name, lan, wan string) *box {
	nat := wan != "203.0.113.7"
	b := &box{p: p, name: name, dir: p.t.TempDir(), lan: lan, machine: p.net.Machine(name, lan, wan, nat), log: &lines{}}
	p.t.Cleanup(b.off)
	return b
}

func (b *box) join() *control.List {
	b.p.t.Helper()
	l, err := agent.Join(b.p.t.Context(), agent.Joining{StateDir: b.dir, URL: service, Token: b.p.Token(b.p.t, b.name), HTTP: b.p.http()})
	if err != nil {
		b.p.t.Fatalf("%s: %v", b.name, err)
	}
	b.id = l.Self.ID
	if b.host == nil {
		b.host = agenttest.NewHost(b.p.t, l.Self.Addr)
	}
	return l
}

func (b *box) on() *box {
	b.p.t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	b.stop, b.ended = stop, ended
	calls, ways := b.p.http(), agent.Outside{Listen: b.listen}
	if b.ways != nil {
		calls, ways = nil, *b.ways
	}
	if b.kernel == nil {
		b.kernel = &kernel{b: b}
	}
	b.kernel.set(func(k *kernel) { k.routed = false }) // they went with the device
	go func() {
		o := agent.Options{
			StateDir: b.dir, RuntimeDir: b.dir + "/run", Version: "dev", Log: slog.New(slog.NewTextHandler(b.log, nil)).With("on", b.name),
			Now: b.p.Clock.Now, HTTP: calls, Outside: ways, Bind: func() conn.Bind { return b.machine }, Limit: func(int64) {}, WSL2NAT: func() bool { return false },
			Tunnel: func(addr netip.Addr, network netip.Prefix, mtu int) (tun.Device, error) {
				if addr != b.host.Addr || network.String() != "100.97.0.0/24" || mtu != 1280 {
					return nil, fmt.Errorf("a tunnel device with %s in %s, MTU %d", addr, network, mtu)
				}
				return b.host.TUN.Plug(), nil
			},
			Addresses: func(netip.Prefix) []control.ReportedAddress {
				return []control.ReportedAddress{{Address: b.lan, Interface: "eth0", Kind: "lan"}}
			},
			Measure: b.measure, Routes: func(netip.Addr) uses.Machine { return b.kernel }, Through: b.kernel.through, Notify: func(bool) bool { return false },
		}
		if b.more != nil {
			b.more(&o)
		}
		ended <- agent.Run(ctx, o)
	}()
	return b
}

func (b *box) listen(at netip.AddrPort) (net.Listener, error) {
	return b.host.Net.ListenTCPAddrPort(at)
}

// off is a power cut for the program: only the state directory stays.
func (b *box) off() {
	if b.stop != nil {
		b.stop()
		if err := <-b.ended; err != nil {
			b.p.t.Errorf("%s ended with %v", b.name, err)
		}
		b.stop = nil
	}
	_ = os.RemoveAll(b.dir + "/run") // the status goes with the program, as systemd's RuntimeDirectory= does
}

func (b *box) status() (s agent.Status) {
	raw, _ := os.ReadFile(agent.StatusFile(b.dir + "/run"))
	_ = json.Unmarshal(raw, &s)
	return s
}

func eventually(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(within); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within %s: %s", within, what)
		}
	}
}

func reach(t *testing.T, a, b *box) {
	t.Helper()
	if err := a.host.Ping(b.host, 25*time.Second); err != nil {
		t.Fatalf("%s to %s: %v\n%s%s", a.name, b.name, err, a.log, b.log)
	}
}

// office is a gateway outside, and two nodes at one place.
func office(t *testing.T) (p *place, gate, laptop, nas *box) {
	p = newPlace(t, "platform", "laptop", "nas")
	p.Gateway(t, "platform")
	gate, laptop, nas = p.box("platform", "10.1.1.1", "203.0.113.7"), p.box("laptop", "192.168.1.20", "198.51.100.1"), p.box("nas", "192.168.1.5", "198.51.100.1")
	for _, b := range []*box{gate, laptop, nas} {
		b.join()
	}
	for _, b := range []*box{gate, laptop, nas} {
		b.on()
	}
	return
}

func (p *place) ports(node string, ports string) {
	p.Must(p.t, testkit.Admin, "PUT", "/nodes/api/nodes/"+node+"/allowed-ports", `{"ports":[`+ports+`]}`, nil)
}

const open80 = `{"protocol":"tcp","port":80}`

// Changes of the network arrive without a restart, and a restart needs nobody.
func TestALifeOfANode(t *testing.T) {
	p, gate, laptop, nas := office(t)
	defer func() {
		if t.Failed() {
			for _, b := range []*box{gate, laptop, nas} {
				raw, _ := json.Marshal(b.status())
				state, _ := agent.Load(b.dir)
				t.Logf("%s\n%s\n%s", b.log, raw, state.List)
			}
		}
	}()
	reach(t, laptop, gate)
	reach(t, laptop, nas)
	nas.host.Listen(t, 80)
	if laptop.host.Dial(nas.host, 80, time.Second) == nil {
		t.Error("a port that nobody allowed is open")
	}
	p.ports("nas", open80)
	eventually(t, "the allowed port", 10*time.Second, func() bool { return laptop.host.Dial(nas.host, 80, time.Second) == nil })
	p.ports("nas", `{"protocol":"tcp","port":81}`)
	s := func() *agenttest.Stream {
		eventually(t, "the other port", 10*time.Second, func() bool { return laptop.host.Dial(nas.host, 80, 500*time.Millisecond) != nil })
		return agenttest.NewStream(t, laptop.host, nas.host, 81, 8<<10)
	}()

	// The agents find out that they are at one place, and an accepted suggestion moves the connection.
	var suggested []struct{ ID string }
	eventually(t, "a suggestion", 40*time.Second, func() bool {
		p.Must(t, testkit.Admin, "GET", "/nodes/api/suggestions", nil, &suggested)
		return len(suggested) > 0
	})
	s.Mark()
	p.Must(t, testkit.Admin, "POST", "/nodes/api/suggestions/"+suggested[0].ID+"/accept", nil, nil)
	eventually(t, "the direct way in the service", 40*time.Second, func() bool {
		var paths []struct{ Way string }
		p.Must(t, testkit.Admin, "GET", "/nodes/api/nodes/laptop/paths", nil, &paths)
		n := 0
		for _, w := range paths {
			if w.Way == "direct" {
				n++
			}
		}
		return n == 1
	})
	if s.Pause() > time.Second {
		t.Errorf("silence of %s on the way to the direct connection", s.Pause())
	}

	// A start of the machine, with the control service down: the same keys, port and address, from the disk.
	p.down.Store(true)
	before, _ := os.ReadFile(agent.File(nas.dir))
	nas.off()
	nas.on()
	reach(t, laptop, nas)
	after, _ := os.ReadFile(agent.File(nas.dir))
	var one, two agent.State
	if json.Unmarshal(before, &one) != nil || json.Unmarshal(after, &two) != nil || !bytes.Equal(one.WireGuard, two.WireGuard) || !bytes.Equal(one.Signing, two.Signing) || one.Port != two.Port || one.Port == 0 {
		t.Error("another key or port after the start")
	}
	eventually(t, "the status tells it", 10*time.Second, func() bool { return strings.HasPrefix(nas.status().Service, "no answer") })
	p.down.Store(false)
	if err := s.End(); err != nil {
		t.Error(err)
	}

	// Another memory limit needs a new start, which systemd does.
	p.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/memory-limit", `{"memoryLimitMb":256}`, nil)
	select {
	case err := <-laptop.ended:
		if !errors.Is(err, agent.ErrRestart) {
			t.Errorf("ended with %v", err)
		}
		laptop.stop = nil
	case <-time.After(20 * time.Second):
		t.Error("another memory limit changes nothing")
	}
	if mib, err := agent.MemoryLimit(laptop.dir); mib != 256 || err != nil {
		t.Errorf("%d, %v", mib, err)
	}
	laptop.on()
	reach(t, laptop, nas)

	for _, b := range []*box{gate, laptop, nas} {
		info, err := os.Stat(agent.File(b.dir))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%v, %v", info, err)
		}
		noSecrets(t, b)
	}
}

func noSecrets(t *testing.T, b *box) {
	t.Helper()
	s, err := agent.Load(b.dir)
	if err != nil {
		t.Fatal(err)
	}
	status, _ := os.ReadFile(agent.StatusFile(b.dir + "/run"))
	for _, text := range []string{b.log.String(), string(status)} {
		for _, key := range [][]byte{s.WireGuard, s.Signing} {
			raw, _ := json.Marshal(key)
			if strings.Contains(text, strings.Trim(string(raw), `"`)) || strings.Contains(text, fmt.Sprintf("%x", key)) {
				t.Errorf("%s tells a private key", b.name)
			}
		}
		if strings.Contains(text, "qits_node_") || strings.Contains(text, "eyJ") {
			t.Errorf("%s tells a token", b.name)
		}
	}
}

// A restored or empty database refuses everybody. No connection may notice.
func TestAServiceThatRefusesEverybodyInterruptsNothing(t *testing.T) {
	p, gate, laptop, nas := office(t)
	p.ports("nas", open80)
	reach(t, laptop, nas)
	reach(t, laptop, gate)
	time.Sleep(6 * time.Second)
	s := agenttest.NewStream(t, laptop.host, nas.host, 80, 8<<10)
	s.Mark()
	p.Exec(t, "DELETE FROM system_target")
	p.Exec(t, "SELECT set_config('nodes.delete', 'on', true); DELETE FROM node")
	for _, b := range []*box{gate, laptop, nas} {
		b.off() // the waiting calls would hear of it after 50 s only
	}
	for _, b := range []*box{gate, laptop, nas} {
		b.on()
	}
	for _, b := range []*box{gate, laptop, nas} {
		eventually(t, b.name+" is refused", 70*time.Second, func() bool { return b.status().Refused })
		if !strings.Contains(b.log.String(), "REFUSES THIS NODE") || !strings.Contains(b.status().Service, "Join again") {
			t.Errorf("%s does not say it: %s", b.name, b.status().Service)
		}
	}
	reach(t, laptop, nas)
	// The restarts were an outage of the stream, and it flows again when TCP sends again, not when the way is back.
	if err := s.Flows(time.Minute); err != nil {
		t.Fatal(err)
	}
	s.Mark()
	time.Sleep(5 * time.Second)
	if s.Pause() > time.Second {
		t.Errorf("silence of %s while everybody is refused", s.Pause())
	}
	// Everybody joins again, one after the other.
	p.Sync(t, "platform", "laptop", "nas")
	p.Gateway(t, "platform")
	p.ports("nas", open80)
	for _, b := range []*box{gate, laptop, nas} {
		b.off()
		b.join()
		b.on()
	}
	reach(t, laptop, nas)
	eventually(t, "all is well", 20*time.Second, func() bool { return laptop.status().Service == "ok" && nas.status().Service == "ok" })
	if err := s.End(); err != nil {
		t.Error(err)
	}
}

// The others drop a removed node, so it reaches nobody, also through the gateway; and it says why.
func TestARemovedNode(t *testing.T) {
	p, gate, laptop, nas := office(t)
	reach(t, laptop, nas)
	reach(t, laptop, gate)
	reach(t, nas, gate)
	p.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/laptop", nil, nil)
	eventually(t, "it hears of it", 10*time.Second, func() bool { return laptop.status().Refused })
	for _, to := range []*box{gate, nas} {
		eventually(t, to.name+" drops laptop", 10*time.Second, func() bool {
			s := to.status()
			return s.Node != "" && !slices.ContainsFunc(s.Paths, func(path control.Path) bool { return path.Peer == laptop.id })
		})
	}
	for _, to := range []*box{gate, nas} {
		if laptop.host.Ping(to.host, 2*time.Second) == nil || to.host.Ping(laptop.host, time.Second) == nil {
			t.Errorf("the removed node and %s reach each other", to.name)
		}
	}
	reach(t, nas, gate)
	laptop.off() // it runs until somebody stops it: no error
	laptop.join()
	laptop.on()
	reach(t, laptop, nas)
}

func TestJoining(t *testing.T) {
	p := newPlace(t, "platform", "laptop", "nas")
	b := p.box("laptop", "192.168.1.20", "198.51.100.1")
	ctx := t.Context()
	join := func(url, token string) (*control.List, error) {
		return agent.Join(ctx, agent.Joining{StateDir: b.dir, URL: url, Token: token, HTTP: p.http()})
	}
	for _, bad := range []string{"", "http://nodes-control.example.org", "https://", "nodes-control.example.org", "https://u:p@nodes-control.example.org", service + "/x", service + "?x"} {
		if _, err := join(bad, "x"); err == nil {
			t.Errorf("a join at %q", bad)
		}
	}
	if err := agent.Run(ctx, agent.Options{StateDir: b.dir}); !errors.Is(err, agent.ErrNotJoined) {
		t.Errorf("a start before the join: %v", err)
	}
	if _, err := join(service, wrongToken); !control.Is(err, 403, control.TokenRefused) {
		t.Errorf("a wrong token: %v", err)
	}
	if err := agent.Run(ctx, agent.Options{StateDir: b.dir}); !errors.Is(err, agent.ErrNotJoined) {
		t.Errorf("a start after a refused join: %v", err)
	}

	// The answer is lost: the same command works a second time.
	token := p.Token(t, "laptop")
	p.lose.Store(true)
	if _, err := join(service, token); err == nil {
		t.Error("a lost answer is no error")
	}
	first, err := join(service, token)
	if err != nil {
		t.Fatalf("the same join again: %v", err)
	}

	// Joining again: a refusal changes nothing, a new token keeps the keys and the address.
	before, _ := os.ReadFile(agent.File(b.dir))
	if _, err := join(service, wrongToken); err == nil {
		t.Error("a wrong token")
	}
	if after, _ := os.ReadFile(agent.File(b.dir)); !bytes.Equal(before, after) {
		t.Error("a refused join changed the state")
	}
	again, err := join(service, p.Token(t, "laptop"))
	if err != nil || again.Self.Key != first.Self.Key || again.Self.Addr != first.Self.Addr {
		t.Errorf("%+v, %v", again, err)
	}

	// The copy of a machine becomes a node of its own.
	other := p.box("nas", "192.168.1.5", "198.51.100.1")
	if err := os.WriteFile(agent.File(other.dir), before, 0o600); err != nil {
		t.Fatal(err)
	}
	if l := other.join(); l.Self.Key == first.Self.Key || l.Self.Name != "nas" {
		t.Errorf("the copy joined as %+v", l.Self)
	}

	// A damaged state, or one of a later version, is not started and not replaced, except by a join.
	for _, damaged := range [][]byte{before[:len(before)/2], nil, []byte(`{"version":2}`), bytes.Replace(before, []byte(`"version":1`), []byte(`"version":7`), 1), make([]byte, 100)} {
		if err := os.WriteFile(agent.File(b.dir), damaged, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := agent.Run(ctx, agent.Options{StateDir: b.dir}); err == nil || errors.Is(err, agent.ErrNotJoined) {
			t.Errorf("a damaged state: %v", err)
		}
		if now, _ := os.ReadFile(agent.File(b.dir)); !bytes.Equal(now, damaged) {
			t.Error("a damaged state was overwritten")
		}
	}
	if _, err := join(service, p.Token(t, "laptop")); err != nil {
		t.Errorf("a join over a damaged state: %v", err)
	}
	if _, err := agent.Load(b.dir); err != nil {
		t.Error(err)
	}
}

// A container finds the same token at every start.
func TestJoiningAtTheStartOfAContainer(t *testing.T) {
	p := newPlace(t, "laptop")
	dir := t.TempDir()
	log := slog.New(slog.DiscardHandler)
	token := p.Token(t, "laptop")
	start := func(token string) error {
		return agent.JoinAtStart(t.Context(), agent.Joining{StateDir: dir, URL: service, Token: token, HTTP: p.http()}, log)
	}
	if err := start(wrongToken); err == nil {
		t.Error("a wrong token")
	}
	if err := start(token); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(agent.File(dir))
	p.down.Store(true) // the same token does not even ask
	if err := start(token); err != nil {
		t.Error(err)
	}
	if err := start(strings.ReplaceAll(wrongToken, "x", "y")); err != nil {
		t.Errorf("a new token while nobody answers: %v", err)
	}
	p.down.Store(false)
	if after, _ := os.ReadFile(agent.File(dir)); !bytes.Equal(before, after) {
		t.Error("the state is another one")
	}
	if err := start(p.Token(t, "laptop")); err != nil {
		t.Error(err)
	}
}
