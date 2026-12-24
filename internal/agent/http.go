package agent

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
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
}

const (
	// patience is how long one way to the control service has to itself before the next one is tried beside it.
	patience = 2 * time.Second
	// atOnce is how many nodes are tried for one connection. The next connection tries others.
	atOnce = 5
	// connecting is the time for a connection, over whatever way.
	connecting = 14 * time.Second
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
	via  netip.Addr // the node of the last connection; not valid for a straight one
	skip int        // how many nodes were tried in vain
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
	return &line{Outside: o, last: known, keep: keep, one: make(chan struct{}, 1)}
}

// HTTPClient calls the control service at its own address, and through no other node.
func HTTPClient() *http.Client { return newLine(Outside{}, nil, nil).client() }

// client follows no redirect and uses no proxy: the token of a join goes to the named service, and to nobody else.
func (l *line) client() *http.Client {
	return &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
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
		},
	}
}

// straight connects to the control service's own address. An address inside the tunnels is none: whoever passes a
// call on would send it round in circles.
func (l *line) straight(ctx context.Context, address string) (net.Conn, []netip.Addr, error) {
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
		if control.Inside(a) {
			errs = append(errs, fmt.Errorf("%s is a node's address, and not the control service's", a))
			continue
		}
		c, err := l.Dial(ctx, "tcp", net.JoinHostPort(a.Unmap().String(), port))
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
	ways := append([]netip.Addr{{}}, l.nodes()...)
	results := make(chan result, len(ways)) // nobody waits to give its own
	try := func(via netip.Addr) {
		r := result{via: via}
		if via.IsValid() {
			r.c, r.err = l.Dial(ctx, "tcp", net.JoinHostPort(via.String(), strconv.Itoa(control.ForwardPort)))
		} else {
			r.c, r.addrs, r.err = l.straight(ctx, address)
		}
		if r.err == nil {
			r.c, r.err = l.secure(ctx, r.c, address)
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
			l.worked(r.via, r.addrs)
			return r.c, nil
		}
	}
	l.mu.Lock()
	l.skip += len(ways) - 1
	l.mu.Unlock()
	return nil, errors.Join(errs...)
}

// nodes are those to try for this connection: the one that worked last, and then the best that were not tried yet.
func (l *line) nodes() []netip.Addr {
	if l.through == nil {
		return nil
	}
	all := l.through()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(all) == 0 {
		return nil
	}
	n := l.skip % len(all)
	all = slices.Concat(all[n:], all[:n])
	slices.SortStableFunc(all, func(a, b netip.Addr) int { return cmp.Compare(btoi(b == l.via), btoi(a == l.via)) })
	return all[:min(len(all), atOnce)]
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (l *line) worked(via netip.Addr, addrs []netip.Addr) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.via, l.skip = via, 0
	if via.IsValid() {
		return
	}
	slices.SortFunc(addrs, netip.Addr.Compare)
	if l.keep != nil && !slices.Equal(addrs, l.last) {
		l.keep(addrs)
	}
	l.last = addrs
}

// by is the node that the last connection went through.
func (l *line) by() netip.Addr {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.via
}
