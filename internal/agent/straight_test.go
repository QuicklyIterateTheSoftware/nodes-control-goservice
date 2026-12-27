package agent

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// twoWays is a line with one node, which leads to the service, and a straight way that a test makes good or bad.
type twoWays struct {
	l        *line
	c        *http.Client
	through  atomic.Int32 // connections through the node
	straight atomic.Pointer[func() (net.Conn, error)]
}

func newTwoWays(t *testing.T) (w *twoWays, service string) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/large" {
			_, _ = w.Write(make([]byte, 64<<10))
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	service = srv.Listener.Addr().String()
	w = &twoWays{}
	w.is(func() (net.Conn, error) { return nil, errors.New("no route to host") })
	node := netip.MustParseAddr("100.97.0.1")
	w.l = newLine(Outside{
		Again: 100 * time.Millisecond,
		Roots: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs,
		Lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.231.0.5")}, nil
		},
		Dial: func(_ context.Context, _, address string) (net.Conn, error) {
			if strings.HasPrefix(address, node.String()) {
				w.through.Add(1)
				return net.Dial("tcp", service)
			}
			return (*w.straight.Load())()
		},
	}, nil, nil)
	w.l.through = func() []netip.Addr { return []netip.Addr{node} }
	w.c = w.l.client()
	t.Cleanup(w.c.CloseIdleConnections)
	return w, service
}

func (w *twoWays) is(way func() (net.Conn, error)) { w.straight.Store(&way) }

// calls gets the large answer again and again.
func (w *twoWays) calls(d time.Duration) (good, bad int) {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		r, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.com/large", nil)
		res, err := w.c.Do(r)
		if err == nil {
			_, err = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
		}
		if cancel(); err == nil {
			good++
		} else {
			bad++
		}
	}
	return good, bad
}

// short lets the beginning of a conversation in, and nothing after that.
type short struct {
	net.Conn
	left int
	end  chan struct{}
}

func (s *short) Read(b []byte) (int, error) {
	if s.left <= 0 {
		<-s.end
		return 0, net.ErrClosed
	}
	n, err := s.Conn.Read(b)
	s.left -= n
	return n, err
}

func (s *short) Close() error {
	defer func() { _ = recover() }() // it was closed before
	close(s.end)
	return s.Conn.Close()
}

// A way that loses only what is large answers the question whether it is back. It must not get the calls for good.
func TestAStraightWayThatLosesLargeAnswers(t *testing.T) {
	t.Parallel()
	w, service := newTwoWays(t)
	w.l.Again = 400 * time.Millisecond // two calls that fail are within five times that
	if _, bad := w.calls(300 * time.Millisecond); bad > 0 || !w.l.by().IsValid() {
		t.Fatalf("%d bad, by %v", bad, w.l.by())
	}
	w.is(func() (net.Conn, error) {
		c, err := net.Dial("tcp", service)
		return &short{Conn: c, left: 12 << 10, end: make(chan struct{})}, err
	})
	good, bad := w.calls(6 * time.Second)
	if bad < 2 || bad > 8 || good < 100 { // two before each time that the nodes go first
		t.Errorf("%d good and %d bad", good, bad)
	}
	// It gets well.
	w.is(func() (net.Conn, error) { return net.Dial("tcp", service) })
	for end := time.Now().Add(30 * time.Second); w.l.by().IsValid(); {
		if time.Now().After(end) {
			t.Fatal("the straight way is not taken any more")
		}
		w.calls(50 * time.Millisecond)
	}
}

// The way changes only for one that dial would wait for: for another it goes through the node again, with a connection more each time.
func TestASlowStraightWay(t *testing.T) {
	t.Parallel()
	w, service := newTwoWays(t)
	w.calls(200 * time.Millisecond)
	w.is(func() (net.Conn, error) { time.Sleep(patience + 500*time.Millisecond); return net.Dial("tcp", service) })
	if _, bad := w.calls(7 * time.Second); bad > 0 || w.through.Load() != 1 || !w.l.by().IsValid() {
		t.Errorf("%d bad, %d connections through the node, by %v", bad, w.through.Load(), w.l.by())
	}
}

// An edge without the service behind it answers, too.
func TestAStraightWayWithoutTheService(t *testing.T) {
	t.Parallel()
	w, _ := newTwoWays(t)
	var asked atomic.Int32
	edge := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { asked.Add(1); w.WriteHeader(502) }))
	defer edge.Close()
	w.calls(200 * time.Millisecond)
	w.is(func() (net.Conn, error) { return net.Dial("tcp", edge.Listener.Addr().String()) })
	if w.calls(time.Second); asked.Load() < 2 || w.through.Load() != 1 || !w.l.by().IsValid() {
		t.Errorf("asked %d times, %d connections through the node, by %v", asked.Load(), w.through.Load(), w.l.by())
	}
}

// After each loss in a row the nodes go first for longer, up to an hour. A loss after a long time without one is the first again.
func TestHowLongTheNodesGoFirst(t *testing.T) {
	l := newLine(Outside{Again: time.Minute}, nil, nil)
	node := netip.MustParseAddr("100.97.0.1")
	l.through = func() []netip.Addr { return []netip.Addr{node} }
	for i, want := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour} {
		if ways := l.ways(); len(ways) != 2 || ways[0].IsValid() {
			t.Errorf("%d: %v", i, ways)
		}
		on := &way{}
		l.lost(on)
		l.lost(on) // another call on the same connection
		if ways := l.ways(); ways[0].IsValid() {
			t.Errorf("%d: one connection is enough: %v", i, ways)
		}
		l.lost(&way{})
		l.lost(&way{}) // the last way that was left
		if ways := l.ways(); len(ways) != 2 || ways[0] != node || l.shy != want {
			t.Errorf("%d: %v, for %s", i, ways, l.shy)
		}
		l.aside = time.Now().Add(-time.Minute)
		if l.answered(node) {
			t.Errorf("%d: the straight way is tried although the nodes go first", i)
		}
		l.until = time.Now()
		if !l.answered(node) {
			t.Errorf("%d: the straight way is not tried again", i)
		}
	}
	l.until = time.Now().Add(-3 * time.Hour)
	l.lost(&way{})
	if l.lost(&way{}); l.shy != 5*time.Minute {
		t.Errorf("for %s", l.shy)
	}

	// Two that are far apart are two deployments of the control service.
	l.until = time.Time{}
	l.lost(&way{})
	l.cut = l.cut.Add(-6 * time.Minute)
	if l.lost(&way{}); !l.until.IsZero() {
		t.Error("two losses in six minutes are enough")
	}
	if l.lost(&way{}); l.until.IsZero() {
		t.Error("the later one does not count as the first")
	}
}
