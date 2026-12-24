package agent

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// Whoever does not lead to the control service costs some time and nothing else.
func TestTheWayThroughOthers(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("it")) }))
	srv.StartTLS()
	defer srv.Close()
	impostor := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("another server got the call") }))
	impostor.TLS = &tls.Config{Certificates: []tls.Certificate{agenttest.Certificate(t, "example.com")}}
	impostor.StartTLS()
	defer impostor.Close()

	var mu sync.Mutex
	var tried []string
	straight := false
	at := map[string]string{"100.97.0.4:27813": impostor.Listener.Addr().String(), "100.97.0.6:27813": srv.Listener.Addr().String()}
	o := Outside{
		Roots: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
		Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("100.97.0.9"), netip.MustParseAddr("10.231.0.5")}, nil
		},
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			mu.Lock()
			tried = append(tried, address)
			direct := straight
			mu.Unlock()
			switch {
			case address == "10.231.0.5:443" && direct:
				return net.Dial(network, srv.Listener.Addr().String())
			case at[address] != "":
				return net.Dial(network, at[address])
			case address == "100.97.0.3:27813": // it answers nothing
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nil, errors.New("refused")
		},
	}
	var kept atomic.Int32
	l := newLine(o, nil, func([]netip.Addr) { kept.Add(1) })
	l.through = func() (all []netip.Addr) {
		for _, a := range []string{"100.97.0.2", "100.97.0.3", "100.97.0.4", "100.97.0.5", "100.97.0.6", "100.97.0.7"} {
			all = append(all, netip.MustParseAddr(a))
		}
		return all
	}
	get := func() ([]string, error) {
		mu.Lock()
		tried = nil
		mu.Unlock()
		c := l.client()
		defer c.CloseIdleConnections()
		res, err := c.Get("https://example.com/")
		if err == nil {
			_, err = io.ReadAll(res.Body)
			_ = res.Body.Close()
		}
		mu.Lock()
		defer mu.Unlock()
		return tried, err
	}
	first, err := get()
	if err != nil || l.by() != netip.MustParseAddr("100.97.0.6") || kept.Load() != 0 {
		t.Fatalf("%v, through %s, tried %q", err, l.by(), first)
	}
	if strings.Contains(strings.Join(first, " "), "100.97.0.9") {
		t.Error("a node's address was taken for the control service's")
	}
	if again, err := get(); err != nil || len(again) != 2 || again[1] != "100.97.0.6:27813" {
		t.Errorf("%v: the one that worked is not the first: %q", err, again)
	}
	mu.Lock()
	straight = true
	mu.Unlock()
	if again, err := get(); err != nil || l.by().IsValid() || kept.Load() != 1 || len(again) != 1 {
		t.Errorf("%v: not straight again: %q", err, again)
	}

	// With more nodes than one connection tries, the next connection tries the others.
	mu.Lock()
	straight = false
	at = map[string]string{"100.97.0.7:27813": srv.Listener.Addr().String()}
	mu.Unlock()
	through := l.through
	l = newLine(o, nil, nil)
	l.through = through
	if _, err := get(); err == nil {
		t.Error("a sixth node was tried at once")
	}
	if tried, err := get(); err != nil {
		t.Errorf("%v: %q", err, tried)
	}
}

// A node that passes the beginning of the TLS on and swallows everything after it is not asked first again.
func TestANodeThatSwallowsEverything(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("it")) }))
		srv.EnableHTTP2 = h2
		srv.StartTLS()
		defer srv.Close()
		var swallows atomic.Bool
		var atBad atomic.Int32
		dial := func(_ context.Context, network, address string) (net.Conn, error) {
			c, err := net.Dial(network, srv.Listener.Addr().String())
			if err != nil || address != "100.97.0.2:27813" {
				return c, err
			}
			atBad.Add(1)
			return &swallowing{Conn: c, on: &swallows}, nil
		}
		l := newLine(Outside{
			Roots: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, Dial: dial,
			Lookup: func(context.Context, string, string) ([]netip.Addr, error) { return nil, errors.New("no such host") },
		}, nil, nil)
		bad, good := netip.MustParseAddr("100.97.0.2"), netip.MustParseAddr("100.97.0.3")
		l.through = func() []netip.Addr { return []netip.Addr{bad, good} }
		c := l.client()
		get := func() error {
			ctx, stop := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer stop()
			r, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com/", nil)
			res, err := c.Do(r)
			if err != nil {
				return err
			}
			defer res.Body.Close()
			_, err = io.ReadAll(res.Body)
			return err
		}
		if err := get(); err != nil || l.by() != bad {
			t.Fatalf("while it is honest: %v, through %s", err, l.by())
		}
		swallows.Store(true)
		if err := get(); err == nil {
			t.Fatal("an answer out of nowhere")
		}
		for range 3 {
			if err := get(); err != nil || l.by() != good {
				t.Errorf("HTTP/2 %t: %v, through %s", h2, err, l.by())
			}
			c.CloseIdleConnections()
		}
		if atBad.Load() != 1 {
			t.Errorf("HTTP/2 %t: it was asked %d times", h2, atBad.Load())
		}
		// From the start: the handshake passes, and nothing else.
		l.answered(bad)
		if err := get(); err == nil || l.by() == bad {
			t.Errorf("HTTP/2 %t: %v, through %s", h2, err, l.by())
		}
		if err := get(); err != nil || l.by() != good {
			t.Errorf("HTTP/2 %t, after one bad call: %v, through %s", h2, err, l.by())
		}
		c.CloseIdleConnections()
	}
}

// swallowing passes a TLS handshake on, and nothing of what comes back later while on says so.
type swallowing struct {
	net.Conn
	on   *atomic.Bool
	wait atomic.Bool
}

func (s *swallowing) Write(b []byte) (int, error) {
	if len(b) > 0 && b[0] == 23 { // the handshake is over
		s.wait.Store(true)
	}
	return s.Conn.Write(b)
}

func (s *swallowing) Read(b []byte) (int, error) {
	for {
		n, err := s.Conn.Read(b)
		if err != nil || !s.on.Load() || !s.wait.Load() {
			return n, err
		}
	}
}

// Whatever its DNS says, a node passes calls on neither to itself nor to its link.
func TestWhereNoCallIsPassedOn(t *testing.T) {
	for text, want := range map[string]bool{
		"127.0.0.1": false, "::ffff:127.0.0.1": false, "127.9.9.9": false, "::1": false, "0.0.0.0": false, "::": false, "::ffff:0.0.0.0": false,
		"169.254.169.254": false, "::ffff:169.254.169.254": false, "fe80::1": false, "224.0.0.1": false, "ff02::1": false, "100.97.0.9": false, "::ffff:100.97.0.9": false,
		"10.231.7.33": true, "192.168.1.1": true, "172.16.0.1": true, "fd00::4": true, "203.0.113.7": true,
	} {
		dialled := false
		l := newLine(Outside{
			Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr(text)}, nil
			},
			Dial: func(context.Context, string, string) (net.Conn, error) {
				dialled = true
				return nil, errors.New("refused")
			},
		}, nil, nil)
		_, _, _ = l.straight(t.Context(), "nodes.example.org:443", notForOthers)
		if dialled != want {
			t.Errorf("%s: dialled %t", text, dialled)
		}
	}
}

// pipes is a listener of connections in memory.
type pipes struct {
	in   chan net.Conn
	done chan struct{}
	once sync.Once
}

func (p *pipes) Accept() (net.Conn, error) {
	select {
	case c := <-p.in:
		return c, nil
	case <-p.done:
		return nil, net.ErrClosed
	}
}
func (p *pipes) Close() error   { p.once.Do(func() { close(p.done) }); return nil }
func (p *pipes) Addr() net.Addr { return nil }

type from struct {
	net.Conn
	addr netip.AddrPort
}

func (f from) RemoteAddr() net.Addr { return net.TCPAddrFromAddrPort(f.addr) }

// Few connections of each node, few of all, none of a stranger, none that nobody uses, and none after the end.
func TestTheBoundsOfPassingOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		echo := func(c net.Conn) {
			buf := make([]byte, 64)
			for {
				n, err := c.Read(buf)
				if err != nil {
					_ = c.Close()
					return
				}
				_, _ = c.Write(buf[:n])
			}
		}
		var reached atomic.Bool
		reached.Store(true)
		f := &forward{
			idle: time.Minute, member: func(a netip.Addr) bool { return a.As4()[3] < 100 },
			straight: func(context.Context) (net.Conn, error) {
				if !reached.Load() {
					return nil, errors.New("no way")
				}
				a, b := net.Pipe()
				go echo(b)
				return a, nil
			},
		}
		ln := &pipes{in: make(chan net.Conn), done: make(chan struct{})}
		ctx, stop := context.WithCancel(t.Context())
		ended := make(chan struct{})
		go func() { f.serve(ctx, ln); close(ended) }()
		call := func(n byte) net.Conn {
			a, b := net.Pipe()
			ln.in <- from{b, netip.AddrPortFrom(netip.AddrFrom4([4]byte{100, 97, 0, n}), 5000)}
			return a
		}
		works := func(c net.Conn) bool {
			if _, err := c.Write([]byte("hello")); err != nil {
				return false
			}
			buf := make([]byte, 5)
			_, err := io.ReadFull(c, buf)
			return err == nil && string(buf) == "hello"
		}
		if works(call(200)) {
			t.Error("a stranger is served")
		}
		var open []net.Conn
		for n := byte(1); n <= maxForwards/forwardsPerNode; n++ {
			for range forwardsPerNode {
				c := call(n)
				if !works(c) {
					t.Fatalf("node %d is not served", n)
				}
				open = append(open, c)
			}
			if works(call(n)) {
				t.Errorf("node %d has more than its part", n)
			}
		}
		if works(call(50)) {
			t.Error("more than all")
		}
		_ = open[0].Close()
		synctest.Wait()
		c := call(50)
		if !works(c) {
			t.Error("a place does not come back")
		}
		time.Sleep(50 * time.Second)
		if !works(c) {
			t.Error("it ended too early")
		}
		time.Sleep(30 * time.Second)
		if works(open[1]) || !works(c) {
			t.Error("not the unused ones are closed")
		}
		time.Sleep(2 * time.Minute)
		reached.Store(false)
		if works(call(1)) {
			t.Error("it passes on without a way")
		}
		reached.Store(true)
		c = call(1)
		if !works(c) || f.all != 1 {
			t.Errorf("%d are counted", f.all)
		}
		stop()
		<-ended
		if works(c) || f.all != 0 || len(f.open) != 0 {
			t.Errorf("after the end: %d", f.all)
		}
	})
}

// The addresses that the agent makes of the one it was given.
func TestTheAddressOfTheService(t *testing.T) {
	for base, want := range map[string]string{"https://nodes.example.org": "nodes.example.org:443", "https://nodes.example.org:8443/": "nodes.example.org:8443"} {
		if got := address(base); got != want {
			t.Errorf("%s: %s", base, got)
		}
	}
	for raw, want := range map[string]string{
		"https://nodes.public.example.org:8443": "https://nodes.example.org", "https://Nodes.PUBLIC.Example.org.:8443/": "https://nodes.example.org",
		"https://nodes.example.org": "https://nodes.example.org", "https://127.0.0.1:1": "https://127.0.0.1:1",
	} {
		if got := home(raw); got != want {
			t.Errorf("%s: %s", raw, got)
		}
	}
	if control.ForwardPort == DefaultPort {
		t.Error("one port for two things")
	}
}
