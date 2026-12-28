package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// proxying is a proxy on a node that uses one network, with a service in it that sends back what it gets.
type proxying struct {
	*proxy
	mu     sync.Mutex
	asked  []string // the DNS, in order
	dialed []string
	names  map[string]string // at the DNS of the shared network
	here   map[string]string // at this machine's
	at     string
}

func newProxying(t *testing.T, header ...time.Duration) *proxying {
	t.Helper()
	p := &proxying{names: map[string]string{}, here: map[string]string{}}
	find := func(where string, names map[string]string, host string) ([]netip.Addr, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.asked = append(p.asked, where)
		if a, ok := names[strings.TrimSuffix(host, ".")]; ok {
			return []netip.Addr{netip.MustParseAddr(a)}, nil
		}
		return nil, errors.New("no such host")
	}
	p.proxy = &proxy{
		domain: "example.org", idle: time.Minute, header: append(header, 0)[0], node: func() (string, string) { return "laptop", "100.97.0.2" },
		used: func() []netip.Prefix { return []netip.Prefix{netip.MustParsePrefix("10.231.0.0/20")} },
		ask: func(_ context.Context, at netip.AddrPort, host string) ([]netip.Addr, error) {
			return find(at.String(), p.names, host)
		},
		system: func(_ context.Context, _, host string) ([]netip.Addr, error) { return find("here", p.here, host) },
		through: func(_ context.Context, network, address string) (net.Conn, error) {
			p.mu.Lock()
			p.dialed = append(p.dialed, network+" "+address)
			p.mu.Unlock()
			a, b := net.Pipe()
			go func() { _, _ = io.Copy(b, b) }()
			return a, nil
		},
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { p.serve(ctx, ln); close(ended) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Error("the proxy does not end")
		}
	})
	p.at = ln.Addr().String()
	return p
}

// says sends raw bytes and gives the status line's code, the rest, and the connection.
func (p *proxying) says(t *testing.T, raw string) (string, *bufio.Reader, net.Conn) {
	t.Helper()
	c, err := net.Dial("tcp4", p.at)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(c)
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("%.60q: %v", raw, err)
	}
	return strings.Fields(line)[1], r, c
}

func TestWhereTheProxyConnects(t *testing.T) {
	p := newProxying(t)
	inside, outside := "10.231.0.5", "93.184.216.34"
	for _, name := range []string{"qits.example.org", "githost.qits.example.org", "a.b.qits.example.org", "nodes.example.org", "example.org", "www.example.org", "laptop.nodes.example.org", "public.qits.example.com", "xqits.example.org", "qits.example.org.evil.com", "evil.com", "10.231.0.5", "npmjs.org"} {
		p.names[name], p.here[name] = inside, inside // whoever has the DNS can say what they want
	}
	p.names["public.qits.example.org"], p.here["public.qits.example.org"] = outside, outside
	p.names["beside.qits.example.org"] = "10.231.16.1"
	p.names["loop.qits.example.org"] = "127.0.0.1"
	p.here["fallback.qits.example.org"] = inside
	connect := func(to string) string { return "CONNECT " + to + " HTTP/1.1\r\nHost: " + to + "\r\n\r\n" }
	for to, want := range map[string]string{
		"qits.example.org:443": "200", "githost.qits.example.org:443": "200", "a.b.qits.example.org:443": "200", "nodes.example.org:443": "200", "QITS.Example.org:443": "200",
		"qits.example.org.:443": "200", "fallback.qits.example.org:443": "200",
		"qits.example.org:80": "403", "qits.example.org:27813": "403", "qits.example.org:0443": "403",
		"example.org:443": "403", "www.example.org:443": "403", "laptop.nodes.example.org:443": "403", "public.qits.example.com:443": "403", "xqits.example.org:443": "403",
		"qits.example.org.evil.com:443": "403", "evil.com:443": "403", "npmjs.org:443": "403", ".qits.example.org:443": "403",
		"10.231.0.5:443": "403", "[::ffff:10.231.0.5]:443": "403", "127.0.0.1:443": "403", "100.97.0.1:443": "403",
		"public.qits.example.org:443": "403", "beside.qits.example.org:443": "403", "loop.qits.example.org:443": "403", "unknown.qits.example.org:443": "403",
	} {
		p.mu.Lock()
		p.dialed = nil
		p.mu.Unlock()
		got, _, _ := p.says(t, connect(to))
		p.mu.Lock()
		if got != want || want == "200" && fmt.Sprint(p.dialed) != "[tcp 10.231.0.5:443]" || want != "200" && p.dialed != nil {
			t.Errorf("%s: %s, dialed %v", to, got, p.dialed)
		}
		p.mu.Unlock()
	}
	for _, other := range []string{
		"GET http://qits.example.org/ HTTP/1.1\r\nHost: qits.example.org\r\n\r\n", "GET https://qits.example.org/healthz HTTP/1.1\r\nHost: qits.example.org\r\n\r\n",
		"GET / HTTP/1.1\r\nHost: 127.0.0.1:47813\r\n\r\n", "POST /healthz HTTP/1.1\r\nHost: 127.0.0.1:47813\r\nContent-Length: 0\r\n\r\n",
		"GET /healthz HTTP/1.1\r\nHost: evil.com:47813\r\n\r\n", "GET /proxy.pac HTTP/1.1\r\nHost: evil.com\r\n\r\n",
	} {
		if got, _, _ := p.says(t, other); got != "403" {
			t.Errorf("%q: %s", other, got)
		}
	}

	// The DNS of the shared network comes first, and this machine's only when that one knows nothing.
	for host, want := range map[string]string{"qits.example.org": "[10.231.0.1:53]", "fallback.qits.example.org": "[10.231.0.1:53 here]"} {
		p.mu.Lock()
		p.asked = nil
		p.mu.Unlock()
		p.says(t, connect(host+":443"))
		p.mu.Lock()
		if fmt.Sprint(p.asked) != want {
			t.Errorf("%s: asked %v", host, p.asked)
		}
		p.mu.Unlock()
	}

	// The bytes, also those that come with the request.
	code, r, c := p.says(t, connect("qits.example.org:443")+"early ")
	if _, err := c.Write([]byte("and late")); err != nil || code != "200" {
		t.Fatal(code, err)
	}
	if _, err := r.ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	back := make([]byte, len("early and late"))
	if _, err := io.ReadFull(r, back); err != nil || string(back) != "early and late" {
		t.Errorf("%q, %v", back, err)
	}
}

func TestWhatTheProxySaysOfItself(t *testing.T) {
	p := newProxying(t)
	get := func(path string) (string, string) {
		code, r, _ := p.says(t, "GET "+path+" HTTP/1.1\r\nHost: "+p.at+"\r\nConnection: close\r\n\r\n")
		rest, _ := io.ReadAll(r)
		return code, string(rest)
	}
	if code, body := get("/healthz"); code != "200" || !strings.Contains(body, `{"address":"100.97.0.2","domain":"example.org","networks":["10.231.0.0/20"],"node":"laptop"}`) {
		t.Error(code, body)
	}
	if code, body := get("/proxy.pac"); code != "200" || !strings.Contains(body, `dnsDomainIs(host, ".qits.example.org") || host == "qits.example.org" || host == "nodes.example.org"`) || !strings.Contains(body, `"PROXY 127.0.0.1:47813; DIRECT"`) {
		t.Error(code, body)
	}
	p.names["qits.example.org"] = "10.231.0.5"
	var held []net.Conn
	for range maxProxied {
		_, _, c := p.says(t, "CONNECT qits.example.org:443 HTTP/1.1\r\nHost: qits.example.org:443\r\n\r\n")
		held = append(held, c)
	}
	if code, _, _ := p.says(t, "CONNECT qits.example.org:443 HTTP/1.1\r\nHost: qits.example.org:443\r\n\r\n"); code != "503" {
		t.Errorf("one connection too many: %s", code)
	}
	if code, _ := get("/healthz"); code != "200" {
		t.Errorf("healthz while it is full: %s", code)
	}
	_ = held[0].Close()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if code, _, _ := p.says(t, "CONNECT qits.example.org:443 HTTP/1.1\r\nHost: qits.example.org:443\r\n\r\n"); code == "200" {
			break
		} else if time.Now().After(end) {
			t.Fatal("a place is not given back")
		}
	}

	p.used = func() []netip.Prefix { return nil }
	if code, body := get("/healthz"); code != "503" || !strings.Contains(body, "laptop") {
		t.Error(code, body)
	}
}

// Whoever opens connections and says nothing, or not all, holds no more than the bound, and only for a while.
func TestConnectionsThatSayNothing(t *testing.T) {
	p := newProxying(t, 2*time.Second)
	started := func() (n int) { // the server has a goroutine for each that it took
		raw := make([]byte, 16<<20)
		return strings.Count(string(raw[:runtime.Stack(raw, true)]), "net/http.(*conn).serve(")
	}
	before := started()
	for i := range 3 * maxAccepted {
		c, err := net.Dial("tcp4", p.at)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if i%2 == 0 {
			_, _ = c.Write([]byte("CONNECT qits.example.org:443 HTTP/1.1\r\nX: "))
		}
	}
	most := 0
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		most = max(most, started()-before)
	}
	if most != maxAccepted {
		t.Errorf("%d are taken at once", most)
	}
	c, err := net.Dial("tcp4", p.at)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	_, _ = c.Write([]byte("GET /healthz HTTP/1.1\r\nHost: 127.0.0.1:47813\r\n\r\n"))
	raw, err := io.ReadAll(c) // to the end: it does not wait for a second question
	if err != nil || !strings.HasPrefix(string(raw), "HTTP/1.1 200") {
		t.Errorf("one that asks after them: %.60q, %v", raw, err)
	}
}

// A page of another site cannot load the script, which has the platform's domain.
func TestTheProxyAndOtherSites(t *testing.T) {
	p := newProxying(t)
	for from, want := range map[string]string{"cross-site": "403", "none": "200", "same-origin": "200", "": "200"} {
		for _, path := range []string{"/proxy.pac", "/healthz"} {
			code, r, _ := p.says(t, "GET "+path+" HTTP/1.1\r\nHost: "+p.at+"\r\nSec-Fetch-Site: "+from+"\r\n\r\n")
			rest, _ := io.ReadAll(r)
			if code != want || !strings.Contains(string(rest), "X-Content-Type-Options: nosniff\r\n") || code == "403" && strings.Contains(string(rest), "example.org") {
				t.Errorf("%s from %q: %s %s", path, from, code, rest)
			}
		}
	}
}

// The DNS of the shared network is asked itself: /etc/hosts of this machine has localhost, and has no say.
func TestTheDNSOfTheSharedNetworkIsAsked(t *testing.T) {
	server, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go func() {
		buf := make([]byte, 1500)
		for n := 0; ; n++ {
			k, from, err := server.ReadFrom(buf)
			if err != nil {
				return
			}
			var m dnsmessage.Message
			if n == 0 || m.Unpack(buf[:k]) != nil { // the first one is lost
				continue
			}
			m.Response = true
			wrong := m
			wrong.ID++
			answer := func(m dnsmessage.Message, a [4]byte) {
				q := m.Questions[0]
				m.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: q.Name, Class: q.Class}, Body: &dnsmessage.AResource{A: a}}}
				raw, _ := m.Pack()
				_, _ = server.WriteTo(raw, from)
			}
			answer(wrong, [4]byte{10, 231, 6, 6}) // to another question
			answer(m, [4]byte{10, 231, 0, 5})
		}
	}()
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, address)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	at := netip.MustParseAddrPort(server.LocalAddr().String())
	if got, err := askDNS(ctx, dial, at, "localhost"); err != nil || fmt.Sprint(got) != "[10.231.0.5]" {
		t.Errorf("%v, %v", got, err)
	}
	_ = server.Close()
	short, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if got, err := askDNS(short, dial, at, "localhost"); err == nil {
		t.Errorf("without a server: %v", got)
	}
}
