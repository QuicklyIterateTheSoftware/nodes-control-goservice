package agent_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/downloadkey"
)

// platform is where the control service runs, with its real name, a certificate, and an address in the private network,
// which only machines with the old tunnel reach.
type platform struct {
	*place
	at    atomic.Pointer[string] // its address now
	real  string
	roots *x509.CertPool
}

func newPlatform(t *testing.T, targets ...string) *platform {
	p := &platform{place: newPlace(t, targets...)}
	to, _ := url.Parse(p.URL)
	proxy := &httputil.ReverseProxy{FlushInterval: -1, Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(to) }}
	srv := httptest.NewUnstartedServer(proxy)
	cert := agenttest.Certificate(t, "nodes."+testkit.Domain)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}}
	srv.StartTLS()
	t.Cleanup(srv.CloseClientConnections)
	p.real, p.roots = srv.Listener.Addr().String(), x509.NewCertPool()
	p.roots.AddCert(cert.Leaf)
	p.move("10.231.0.5")
	return p
}

func (p *platform) move(to string) { p.at.Store(&to) }

// in puts a machine at its place. With the old tunnel it reaches the control service wherever that is.
func (p *platform) in(b *box, tunnel bool) *box {
	b.ways = &agent.Outside{
		Roots: p.roots, Listen: b.listen,
		Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			if !tunnel {
				return nil, errors.New("no such host")
			}
			return []netip.Addr{netip.MustParseAddr(*p.at.Load())}, nil
		},
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			at := netip.MustParseAddrPort(address)
			switch {
			case at.Addr().String() == *p.at.Load() && at.Port() == 443 && tunnel:
				return (&net.Dialer{}).DialContext(ctx, network, p.real)
			case strings.HasPrefix(address, "100.97."):
				return b.host.Net.DialContextTCPAddrPort(ctx, at)
			}
			return nil, fmt.Errorf("%s: no route to host", address)
		},
	}
	return b
}

// joinOutside joins at the public address, and nothing else is reachable.
func (b *box) joinOutside() error {
	l, err := agent.Join(b.p.t.Context(), agent.Joining{StateDir: b.dir, URL: outside, Token: b.p.Token(b.p.t, b.name), HTTP: b.p.http()})
	if err == nil && b.host == nil {
		b.host = agenttest.NewHost(b.p.t, l.Self.Addr)
	}
	return err
}

func (p *platform) gateway(node, address string) {
	p.t.Helper()
	p.Must(p.t, testkit.Admin, "PUT", "/nodes/api/nodes/"+node+"/public-addresses", map[string]any{"addresses": []any{map[string]any{"address": address, "port": 27812}}}, nil)
}

// at gives a machine another place, with a public address of its own.
func (b *box) at(wan string) *box {
	b.machine = b.p.net.Machine(b.name, b.lan, wan, false)
	if b.host != nil { // it was off, and nothing of its connections is left
		b.host = agenttest.NewHost(b.p.t, b.host.Addr)
	}
	return b
}

func (b *box) works(names int) func() bool {
	return func() bool { st := b.status(); return st.Service == "ok" && len(st.Names) == names }
}

func explain(t *testing.T, boxes ...*box) {
	if t.Failed() {
		for _, b := range boxes {
			t.Logf("%s: %+v\n%s", b.name, b.status(), b.log)
		}
	}
}

// A machine without the old tunnel joins from outside, and hears of changes through a gateway.
func TestAMachineWithoutTheOldTunnel(t *testing.T) {
	p := newPlatform(t, "platform", "laptop", "nas")
	p.gateway("platform", "203.0.113.7")
	gate, laptop := p.in(p.box("platform", "10.1.1.1", "203.0.113.7"), true), p.in(p.box("laptop", "192.168.1.20", "198.51.100.1"), false)
	defer explain(t, gate, laptop)
	gate.join()
	gate.on()
	eventually(t, "the gateway works", 20*time.Second, gate.works(1))

	if err := laptop.joinOutside(); err != nil {
		t.Fatal(err)
	}
	if s, err := agent.Load(laptop.dir); err != nil || s.URL != service {
		t.Fatalf("%v: it goes on at %s", err, s.URL)
	}
	start := time.Now()
	laptop.on()
	eventually(t, "the first call of a new node", 30*time.Second, laptop.works(2))
	if took := time.Since(start); took > 12*time.Second { // WireGuard calls again after 5 s
		t.Errorf("the first call came through after %s", took)
	}
	if err := p.box("nas", "192.168.1.5", "198.51.100.1").joinOutside(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "a changed list", 10*time.Second, laptop.works(3))
	eventually(t, "a report", 40*time.Second, func() bool {
		var n int
		err := p.Pool.QueryRow(t.Context(), "SELECT count(*) FROM node WHERE reported_at IS NOT NULL").Scan(&n)
		return err == nil && n == 2
	})
	if st := laptop.status(); st.Via != "platform" || !strings.HasPrefix(st.Passes, "no: ") {
		t.Errorf("through %q, passes on: %s", st.Via, st.Passes)
	}
	if st := gate.status(); st.Via != "" || st.Passes != "yes" {
		t.Errorf("the gateway goes through %q, passes on: %s", st.Via, st.Passes)
	}
	// The other nodes get to the agent's port, and to no other.
	gate.host.Listen(t, 22)
	if laptop.host.Dial(gate.host, 22, time.Second) == nil {
		t.Error("another port is open")
	}
	noSecrets(t, laptop)
}

// Any node will do, not only a gateway, and one that has no way itself does not send others in circles.
func TestThroughANodeThatIsNoGateway(t *testing.T) {
	p := newPlatform(t, "platform", "laptop", "nas")
	p.gateway("platform", "203.0.113.7")
	gate, laptop, nas := p.in(p.box("platform", "10.1.1.1", "203.0.113.7"), false), p.in(p.box("laptop", "192.168.1.20", "198.51.100.1"), false), p.in(p.box("nas", "192.168.1.5", "198.51.100.1"), true)
	defer explain(t, gate, laptop, nas)
	for _, b := range []*box{nas, laptop, gate} { // each knows those before it
		if err := b.joinOutside(); err != nil {
			t.Fatal(err)
		}
	}
	if err := laptop.joinOutside(); err != nil { // the gateway, too
		t.Fatal(err)
	}
	for _, b := range []*box{gate, laptop, nas} {
		b.on()
	}
	eventually(t, "all work", 60*time.Second, func() bool { return gate.works(3)() && laptop.works(3)() && nas.works(3)() })
	if gate.status().Via != "nas" || laptop.status().Via != "nas" || nas.status().Via != "" {
		t.Errorf("through %q, %q and %q", gate.status().Via, laptop.status().Via, nas.status().Via)
	}
}

// The platform moves while a node is away. One node that is where it was is enough; without any it says what to do.
func TestThePlatformMovesMeanwhile(t *testing.T) {
	p := newPlatform(t, "one", "two", "laptop")
	p.gateway("one", "203.0.113.7")
	p.gateway("two", "203.0.113.8")
	one, two, laptop := p.in(p.box("one", "10.1.1.1", "").at("203.0.113.7"), true), p.in(p.box("two", "10.1.2.1", "").at("203.0.113.8"), true), p.in(p.box("laptop", "192.168.1.20", "198.51.100.1"), false)
	defer explain(t, one, two, laptop)
	one.join()
	two.join()
	one.on()
	two.on()
	if err := laptop.joinOutside(); err != nil {
		t.Fatal(err)
	}
	laptop.on()
	eventually(t, "it works", 40*time.Second, laptop.works(3))
	laptop.off()

	// The service, and the machine it ran on, get other addresses.
	p.move("10.231.0.9")
	p.gateway("one", "203.0.113.17")
	one.off()
	one.at("203.0.113.17").on()
	eventually(t, "the moved machine works", 40*time.Second, one.works(3))
	laptop.on()
	eventually(t, "it recovers through the other", 60*time.Second, laptop.works(3))
	if laptop.status().Via == "" {
		t.Error("it has no way of its own")
	}
	reach(t, laptop, one)
	laptop.off()

	p.gateway("one", "203.0.113.27")
	p.gateway("two", "203.0.113.28")
	one.off()
	two.off()
	one.at("203.0.113.27").on()
	two.at("203.0.113.28").on()
	eventually(t, "both moved", 40*time.Second, func() bool { return one.works(3)() && two.works(3)() })
	laptop.on()
	eventually(t, "it says that it has to join again", 40*time.Second, func() bool {
		return strings.Contains(laptop.status().Service, "join again with a new token")
	})
	time.Sleep(5 * time.Second)
	if laptop.works(3)() {
		t.Error("it works with nobody that it knows")
	}
	laptop.off()
	if err := laptop.joinOutside(); err != nil {
		t.Fatal(err)
	}
	laptop.on()
	eventually(t, "a new token repairs it", 40*time.Second, laptop.works(3))
	reach(t, laptop, one)
}

// A public ingress in wrong hands cannot give a new machine another list.
func TestAHostileIngress(t *testing.T) {
	p := newPlace(t, "laptop", "nas")
	b := p.box("laptop", "192.168.1.20", "198.51.100.1")
	var before []byte
	keep := func(res *http.Response) {
		before, _ = io.ReadAll(res.Body)
		res.Body = io.NopCloser(bytes.NewReader(before))
	}
	p.between.Store(&keep)
	token := p.Token(t, "laptop")
	join := func(dir, token string) error {
		_, err := agent.Join(t.Context(), agent.Joining{StateDir: dir, URL: outside, Token: token, HTTP: p.http()})
		return err
	}
	if err := join(b.dir, token); err != nil {
		t.Fatal(err)
	}
	if key, ok := downloadkey.FromToken(token, "qits_node_"); !ok || p.key.Load() != key {
		t.Errorf("the join sent the download key %q", p.key.Load())
	}
	for what, change := range map[string]func(*http.Response){
		"another list": func(res *http.Response) {
			res.Body = io.NopCloser(bytes.NewReader(bytes.Replace(before, []byte(`"allowedPorts":[]`), []byte(`"allowedPorts":[{"protocol":"tcp","port":22}]`), 1)))
		},
		"no signature": func(res *http.Response) { res.Header.Del("Answer-Signature") },
	} {
		p.between.Store(&change)
		if err := join(b.dir, token); err == nil || !strings.Contains(err.Error(), "not signed") {
			t.Errorf("%s: %v", what, err)
		}
	}
	// The genuine answer to another machine.
	var saved *http.Response
	record := func(res *http.Response) {
		body, _ := io.ReadAll(res.Body)
		res.Body = io.NopCloser(bytes.NewReader(body))
		saved = &http.Response{StatusCode: res.StatusCode, Header: res.Header.Clone(), Body: io.NopCloser(bytes.NewReader(body))}
	}
	p.between.Store(&record)
	if err := join(b.dir, token); err != nil {
		t.Fatal(err)
	}
	other := func(res *http.Response) { *res = *saved }
	p.between.Store(&other)
	if err := join(t.TempDir(), p.Token(t, "nas")); err == nil || !strings.Contains(err.Error(), "not signed") {
		t.Errorf("the answer to another: %v", err)
	}
	p.between.Store(nil)

	// A token without the whole key does not leave the machine.
	p.down.Store(true)
	whole := p.Token(t, "nas")
	key := testkit.ServiceKey(whole)
	secret := strings.TrimSuffix(whole, "."+key)
	for _, bad := range []string{secret, secret + ".", secret + "." + key[1:], secret + "." + key + "." + key, testkit.Secret(whole) + "." + key[1:]} {
		if err := join(t.TempDir(), bad); err == nil || !strings.Contains(err.Error(), "not complete") {
			t.Errorf("a token without the whole key: %v", err)
		}
	}
}

// The join line has no port with the public ingress on 443, and :8443 with it there. The machine keeps neither.
func TestAJoinFromOutsideWithAndWithoutThePort(t *testing.T) {
	p := newPlace(t, "laptop")
	for _, at := range []string{outside443, outside} {
		dir := t.TempDir()
		if _, err := agent.Join(t.Context(), agent.Joining{StateDir: dir, URL: at, Token: p.Token(t, "laptop"), HTTP: p.http()}); err != nil {
			t.Fatalf("%s: %v", at, err)
		}
		if s, err := agent.Load(dir); err != nil || s.URL != service {
			t.Errorf("%s: %v %+v", at, err, s)
		}
	}
}
