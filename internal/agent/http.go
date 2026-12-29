package agent

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/machine"
)

// Outside is how the agent reaches others, and is reached. A nil field is the real thing; tests have others.
type Outside struct {
	Lookup func(ctx context.Context, network, host string) ([]netip.Addr, error)
	Dial   func(ctx context.Context, network, address string) (net.Conn, error)
	Listen func(at netip.AddrPort) (net.Listener, error)
	Roots  *x509.CertPool
	// Again is how long calls go through another node before the straight way is tried again.
	Again time.Duration
}

const (
	// patience is how long one way to the control service has to itself before the next one is tried beside it.
	patience = 2 * time.Second
	// atOnce is how many nodes are tried for one connection. The next connection tries others.
	atOnce = 5
	// connecting is the time for a connection, over whatever way.
	connecting = 14 * time.Second
	// again: a connection through another node can last for ever, while the straight way came a moment later, as after a start.
	again = time.Minute
)

// line makes the connections to the control service: straight to its address in the private network, or, where that is
// not reached, through another node (forward.go). TLS goes from here to the control service either way, and its
// certificate is checked against the name.
//
// The name is resolved for each connection, and the addresses that worked are kept: when no DNS answers, as after a
// start without a network that is complete, the last ones are dialled.
type line struct {
	Outside
	keep func([]netip.Addr)
	// through are the nodes that can be asked, the best first. nil asks none.
	through func() []netip.Addr

	one  chan struct{} // one connection at a time
	mu   sync.Mutex
	last []netip.Addr
	via  netip.Addr // the node that the last complete answer came through; not valid for a straight one
	// aside is since when answers come through other nodes, or when the straight way was last tried again.
	aside time.Time
	// cut is when a connection on the straight way broke with a call on it. shy is how long the nodes go first after the second one, and until
	// says when that ends.
	cut   time.Time
	shy   time.Duration
	until time.Time
	// failed are the nodes that led to no answer since their last one, by when: the lowest number is the longest ago.
	failed map[netip.Addr]int
	fails  int
}

func newLine(o Outside, known []netip.Addr, keep func([]netip.Addr)) *line {
	if o.Lookup == nil {
		o.Lookup = net.DefaultResolver.LookupNetIP
	}
	if o.Dial == nil {
		o.Dial = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	}
	if o.Listen == nil {
		o.Listen = machine.Listen
	}
	if o.Again <= 0 {
		o.Again = again
	}
	return &line{Outside: o, last: known, keep: keep, one: make(chan struct{}, 1)}
}

// HTTPClient calls the control service at its own address, and through no other node.
func HTTPClient() *http.Client { return newLine(Outside{}, nil, nil).client() }

// client follows no redirect and uses no proxy: the token of a join goes to the named service, and to nobody else.
func (l *line) client() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &answers{l: l, now: l.transport()},
	}
}

func (l *line) transport() *http.Transport {
	return &http.Transport{
		DialTLSContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			select {
			case l.one <- struct{}{}:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			defer func() { <-l.one }()
			return l.dial(ctx, address)
		},
		IdleConnTimeout: 2 * time.Minute, MaxIdleConns: 4,
		MaxResponseHeaderBytes: 64 << 10, ForceAttemptHTTP2: true,
		// A node in between can be gone without a word.
		HTTP2: &http.HTTP2Config{SendPingTimeout: 20 * time.Second, PingTimeout: 10 * time.Second},
	}
}

// way is a connection, and the node that it goes through.
type way struct {
	net.Conn
	via  netip.Addr
	lost bool // line.lost has it, with the lock of the line
}

// answers learns which node leads to answers. A TLS connection alone does not say it: a node can pass on the beginning
// of one, and nothing after that.
type answers struct {
	l   *line
	mu  sync.Mutex
	now *http.Transport // for the next call
}

func (a *answers) current() *http.Transport {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.now
}

// leave gives the next calls another transport than old, and says whether it was old until now.
func (a *answers) leave(old *http.Transport) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.now != old {
		return false
	}
	a.now = a.l.transport()
	return true
}

// back tries the straight way with a whole call, while the others go on through a node. When the service itself answers it, and as soon
// as dial wants it, the next calls get a new connection, and that is a straight one.
func (a *answers) back(old *http.Transport, to url.URL) {
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	t := newLine(a.l.Outside, a.l.known(), nil).transport()
	defer t.CloseIdleConnections()
	to.Path, to.RawPath, to.RawQuery = "/", "", ""
	r, err := http.NewRequestWithContext(ctx, http.MethodHead, to.String(), nil)
	if err != nil {
		return
	}
	res, err := t.RoundTrip(r)
	if err != nil {
		return
	}
	_ = res.Body.Close()
	if res.StatusCode >= 500 { // of somebody in front of the service, which is not there
		return
	}
	if a.leave(old) {
		old.CloseIdleConnections()
	}
}

// CloseIdleConnections is for http.Client. What a transport that was left still has ends by its IdleConnTimeout.
func (a *answers) CloseIdleConnections() { a.current().CloseIdleConnections() }

func (a *answers) RoundTrip(r *http.Request) (*http.Response, error) {
	t := a.current()
	var mu sync.Mutex
	var on *way
	lost := func() { // with mu
		if on != nil {
			if on.via.IsValid() {
				a.l.broken(on.via)
			} else if r.Context().Err() != context.Canceled { // then nobody waits for it any more
				a.l.lost(on)
			}
			// The pool of HTTP/2 learns of the end of a connection late, and would give it to the next call.
			left := a.leave(t)
			_ = on.Close() // or the calls beside this one wait on it as well
			on = nil
			if left {
				t.CloseIdleConnections() // GotConn holds no lock of net/http
			}
		}
	}
	res, err := t.RoundTrip(r.WithContext(httptrace.WithClientTrace(r.Context(), &httptrace.ClientTrace{GotConn: func(got httptrace.GotConnInfo) {
		conn, ok := got.Conn.(*tls.Conn)
		if !ok {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		lost() // the transport tries again by itself
		on, _ = conn.NetConn().(*way)
	}})))
	end := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			if r.Context().Err() == context.Canceled && res != nil && res.ProtoMajor == 2 {
				return // canceling one multiplexed HTTP/2 stream does not mean the connection broke
			}
			lost()
		} else if on != nil && a.l.answered(on.via) {
			go a.back(t, *r.URL)
		}
	}
	if err != nil {
		end(err)
		return nil, err
	}
	if res.Body == http.NoBody {
		end(nil)
	} else {
		res.Body = &ending{res.Body, end}
	}
	return res, nil
}

// ending says how the reading of a body ended: with nil when all of it came.
type ending struct {
	io.ReadCloser
	end func(error)
}

func (e *ending) Read(b []byte) (int, error) {
	n, err := e.ReadCloser.Read(b)
	if err != nil && e.end != nil {
		if err == io.EOF {
			e.end(nil)
		} else {
			e.end(err)
		}
		e.end = nil
	}
	return n, err
}

// straight connects to the control service's own address. An address inside the tunnels is none: whoever passes a
// call on would send it round in circles.
func (l *line) straight(ctx context.Context, address string, refused func(netip.Addr) bool) (net.Conn, []netip.Addr, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, nil, err
	}
	asking, cancel := context.WithTimeout(ctx, 5*time.Second)
	addrs, err := l.Lookup(asking, "ip", host)
	cancel()
	if err != nil || len(addrs) == 0 {
		l.mu.Lock()
		addrs = slices.Clone(l.last)
		l.mu.Unlock()
		if len(addrs) == 0 {
			return nil, nil, errors.Join(err, errors.New("no address of the control service is known"))
		}
	}
	var errs []error
	for _, a := range addrs {
		if a = a.Unmap(); refused(a) {
			errs = append(errs, fmt.Errorf("%s cannot be the control service's address", a))
			continue
		}
		c, err := l.Dial(ctx, "tcp", net.JoinHostPort(a.String(), port))
		if err == nil {
			return c, addrs, nil
		}
		errs = append(errs, err)
	}
	return nil, nil, errors.Join(errs...)
}

// secure makes c a connection to the control service, or closes it.
func (l *line) secure(ctx context.Context, c net.Conn, address string) (net.Conn, error) {
	host, _, _ := net.SplitHostPort(address)
	conn := tls.Client(c, &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: l.Roots, ServerName: host, NextProtos: []string{"h2", "http/1.1"}})
	if err := conn.HandshakeContext(ctx); err != nil {
		_ = c.Close()
		return nil, err
	}
	return conn, nil
}

// dial tries the straight way, and then node after node. The first one that leads to the control service counts.
func (l *line) dial(ctx context.Context, address string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, connecting)
	defer cancel()
	type result struct {
		c     net.Conn
		via   netip.Addr
		addrs []netip.Addr
		err   error
	}
	ways := l.ways()
	results := make(chan result, len(ways)) // nobody waits to give its own
	try := func(via netip.Addr) {
		r := result{via: via}
		if via.IsValid() {
			r.c, r.err = l.Dial(ctx, "tcp", net.JoinHostPort(via.String(), strconv.Itoa(control.ForwardPort)))
		} else {
			r.c, r.addrs, r.err = l.straight(ctx, address, control.Inside)
		}
		if r.err == nil {
			r.c, r.err = l.secure(ctx, &way{Conn: r.c, via: via}, address)
		}
		if r.err != nil && via.IsValid() {
			r.err = fmt.Errorf("through %s: %w", via, r.err)
		}
		results <- r
	}
	var errs []error
	started, ended := 0, 0
	next := time.NewTimer(0)
	defer next.Stop()
	for ended < len(ways) {
		select {
		case <-next.C:
			if started < len(ways) {
				go try(ways[started])
				started++
				next.Reset(patience)
			}
		case r := <-results:
			ended++
			if r.err != nil {
				errs = append(errs, r.err)
				l.broken(r.via)
				next.Reset(0)
				continue
			}
			go func(open int) { // the others were too late
				for range open {
					if late := <-results; late.err == nil {
						_ = late.c.Close()
					}
				}
			}(started - ended)
			l.reached(r.addrs)
			return r.c, nil
		}
	}
	return nil, errors.Join(errs...)
}

// ways are those to try for this connection. The zero one is straight, and is the first, but for some time after it has lost a call.
func (l *line) ways() []netip.Addr {
	nodes, first := l.nodes(), 0
	l.mu.Lock()
	defer l.mu.Unlock()
	if time.Now().Before(l.until) {
		first = min(2, len(nodes))
	}
	return slices.Insert(nodes, first, netip.Addr{})
}

// lost notes a call that began on the straight way, and got no whole answer: there may be ways that lose only what is large, and a small
// question does not show it. One connection alone says nothing, whatever number of calls it had: it also breaks when the service starts again. After
// the second one the nodes go first, each time in a row for longer.
func (l *line) lost(on *way) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if on.lost || now.Before(l.until) { // it was the last that was left
		return
	}
	on.lost = true
	if first := l.cut; first.IsZero() || now.Sub(first) > 5*l.Again {
		l.cut = now
		return
	}
	l.cut = time.Time{}
	if l.shy *= 2; l.shy == 0 || now.Sub(l.until) > l.shy { // it had worked for long
		l.shy = 5 * l.Again
	}
	l.shy = min(l.shy, 60*l.Again)
	l.until = now.Add(l.shy)
}

// nodes are those to try for this connection: the one that the last answer came through, the best of those that have not
// failed, and then those that have, the one longest ago first.
func (l *line) nodes() []netip.Addr {
	if l.through == nil {
		return nil
	}
	all := l.through()
	l.mu.Lock()
	defer l.mu.Unlock()
	rank := func(a netip.Addr) int {
		if a == l.via {
			return -1
		}
		return l.failed[a] // 0 for none
	}
	slices.SortStableFunc(all, func(a, b netip.Addr) int { return cmp.Compare(rank(a), rank(b)) })
	return all[:min(len(all), atOnce)]
}

// answered notes a complete answer through a node, or a straight one. It says whether to try the straight way again.
func (l *line) answered(via netip.Addr) (again bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.via = via
	delete(l.failed, via)
	now := time.Now()
	switch {
	case !via.IsValid():
		l.aside = time.Time{}
	case l.aside.IsZero():
		l.aside = now
	case now.Sub(l.aside) >= l.Again && !now.Before(l.until):
		l.aside = now
		return true
	}
	return false
}

// broken notes that a node led to no answer.
func (l *line) broken(via netip.Addr) {
	if !via.IsValid() {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.via == via {
		l.via = netip.Addr{}
	}
	if len(l.failed) > 1000 { // more than there can be nodes: most are gone
		clear(l.failed)
	}
	if l.failed == nil {
		l.failed = map[netip.Addr]int{}
	}
	l.fails++
	l.failed[via] = l.fails
}

// reached keeps the addresses with which the control service was reached straight, with its certificate.
func (l *line) reached(addrs []netip.Addr) {
	if len(addrs) == 0 {
		return
	}
	slices.SortFunc(addrs, netip.Addr.Compare)
	l.mu.Lock()
	news := !slices.Equal(addrs, l.last)
	l.last = addrs
	l.mu.Unlock()
	// Without the lock: keep waits for the agent, and that may wait for by. line.one lets only one connection be made at a time, so the
	// last addresses are kept last.
	if news && l.keep != nil {
		l.keep(addrs)
	}
}

// known are the last addresses of the control service.
func (l *line) known() []netip.Addr {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.last)
}

// by is the node that the last answer came through.
func (l *line) by() netip.Addr {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.via
}
