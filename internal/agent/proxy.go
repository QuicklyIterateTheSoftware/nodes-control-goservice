package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// The proxy for the programs of this machine: a browser on Windows, and what cannot use the routes. An admin switches it on for a node. It
// has the address that the companion of qits-network-access had, so nothing needs another setting. It connects to HTTPS of the platform's
// own names and only through the tunnel, into the shared networks that this node uses: nothing that the routes do not open anyway.
const (
	// ProxyAddress is for programs of this machine only.
	ProxyAddress = "127.0.0.1:47813"

	// Most connections are idle ones of a browser, which hold hardly any memory. One that is stuck holds up to proxySocket twice, in each
	// direction, in the kernel. With less, a git clone over a long way would be slow: that much can be under way at once.
	maxProxied = 128
	// maxAccepted is all open connections: those, and the ones that have not said yet what they want. More of them wait in the kernel.
	maxAccepted = 256
	proxyHeader = 10 * time.Second // to say it
	proxySocket = 128 << 10
	// proxyIdle is longer than any poll of the platform waits. A connection that is quiet for longer is begun anew by whoever has it.
	proxyIdle   = 15 * time.Minute
	proxyLookup = 3 * time.Second // of each of the two that are asked
	proxyDial   = 10 * time.Second
)

type proxy struct {
	domain string // of the platform
	node   func() (name, address string)
	// used are the shared networks with routes, now.
	used func() []netip.Prefix
	// ask resolves a name at the DNS of a shared network, and system as this machine does.
	ask     func(ctx context.Context, at netip.AddrPort, host string) ([]netip.Addr, error)
	system  func(ctx context.Context, network, host string) ([]netip.Addr, error)
	through func(ctx context.Context, network, address string) (net.Conn, error)
	idle    time.Duration
	header  time.Duration // zero is proxyHeader

	mu   sync.Mutex
	open int
}

// lets reports whether a name is one of the platform: the apps, and the control service of the nodes. The other names below nodes are machines.
func (p *proxy) lets(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == "qits."+p.domain || host == "nodes."+p.domain || strings.HasSuffix(host, ".qits."+p.domain) && !strings.HasPrefix(host, ".")
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff") // no page can load the script as its own, and learn the domain
	switch {
	case r.Header.Get("Sec-Fetch-Site") == "cross-site":
		http.Error(w, "not for other sites", http.StatusForbidden)
	case r.Method == http.MethodConnect:
		p.connect(w, r)
	case r.URL.IsAbs() || r.Method != http.MethodGet && r.Method != http.MethodHead || !local(r.Host):
		http.Error(w, "only CONNECT to the platform is served", http.StatusForbidden)
	case r.URL.Path == "/healthz":
		p.health(w)
	case r.URL.Path == "/proxy.pac":
		w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprintf(w, pac, p.domain, ProxyAddress)
	default:
		http.Error(w, "there is only /healthz and /proxy.pac", http.StatusForbidden)
	}
}

// local keeps a page of the internet out, whose name leads here.
func local(host string) bool {
	h, _, err := net.SplitHostPort(host)
	return err == nil && (h == "127.0.0.1" || strings.EqualFold(h, "localhost"))
}

// domainForm keeps everything out of the script that is no domain.
var domainForm = regexp.MustCompile(`^[0-9a-z.-]+$`)

// pac is what the companion says, word for word.
const pac = `function FindProxyForURL(url, host) {
  if (dnsDomainIs(host, ".qits.%[1]s") || host == "qits.%[1]s" || host == "nodes.%[1]s")
    return "PROXY %[2]s; DIRECT";
  return "DIRECT";
}
`

// health is 200 when a shared network is in use: without one, nothing can be reached. node tells an agent from the companion. The
// domain is for a CLI that nobody has signed in yet; the script names it too.
func (p *proxy) health(w http.ResponseWriter) {
	name, address := p.node()
	networks := []string{}
	for _, s := range p.used() {
		networks = append(networks, s.String())
	}
	w.Header().Set("Content-Type", "application/json")
	if len(networks) == 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"node": name, "address": address, "domain": p.domain, "networks": networks})
}

func (p *proxy) connect(w http.ResponseWriter, r *http.Request) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil || port != "443" || !p.lets(host) {
		http.Error(w, "the proxy of the node connects to port 443 of the platform's own names only", http.StatusForbidden)
		return
	}
	if !p.take() {
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		return
	}
	defer p.give()
	at, err := p.lookup(r.Context(), host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), proxyDial)
	to, err := p.through(ctx, "tcp", netip.AddrPortFrom(at, 443).String())
	cancel()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer to.Close()
	from, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	early, _ := buffered.Reader.Peek(buffered.Reader.Buffered()) // what the program sent without waiting
	if _, err = to.Write(early); err == nil {
		_, err = from.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
	}
	if err != nil {
		_ = from.Close()
		return
	}
	if c, ok := from.(*placed); ok {
		small(c.Conn)
	}
	holds(to, proxySocket)
	copyBoth(r.Context(), from, to, p.idle)
}

// lookup gives an address of the name in a shared network that this node uses. The DNS there knows the platform best; this machine's is for
// when it does not answer.
func (p *proxy) lookup(ctx context.Context, host string) (netip.Addr, error) {
	used := p.used()
	if len(used) == 0 {
		return netip.Addr{}, errors.New("this node uses no shared network")
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	find := func(ask func(context.Context) ([]netip.Addr, error)) netip.Addr {
		ctx, cancel := context.WithTimeout(ctx, proxyLookup)
		defer cancel()
		addrs, _ := ask(ctx)
		for _, a := range addrs {
			for _, s := range used {
				if a = a.Unmap(); s.Contains(a) {
					return a
				}
			}
		}
		return netip.Addr{}
	}
	for _, s := range used {
		at := netip.AddrPortFrom(s.Masked().Addr().Next(), 53)
		if a := find(func(ctx context.Context) ([]netip.Addr, error) { return p.ask(ctx, at, host) }); a.IsValid() {
			return a, nil
		}
	}
	if a := find(func(ctx context.Context) ([]netip.Addr, error) { return p.system(ctx, "ip", host+".") }); a.IsValid() {
		return a, nil
	}
	return netip.Addr{}, fmt.Errorf("%s has no address in a shared network that this node uses", host)
}

// askDNS asks one server for the IPv4 addresses of a name. Go's resolver would look into /etc/hosts first, where a machine can still have an
// address of before.
func askDNS(ctx context.Context, dial func(ctx context.Context, network, address string) (net.Conn, error), at netip.AddrPort, host string) (out []netip.Addr, err error) {
	name, err := dnsmessage.NewName(host + ".")
	if err != nil {
		return nil, err
	}
	question := dnsmessage.Question{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
	m := dnsmessage.Message{Header: dnsmessage.Header{ID: uint16(rand.Uint32()), RecursionDesired: true}, Questions: []dnsmessage.Question{question}}
	raw, err := m.Pack()
	if err != nil {
		return nil, err
	}
	c, err := dial(ctx, "udp", at.String())
	if err != nil {
		return nil, err
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { _ = c.Close() })()
	buf := make([]byte, 1500)
	for ctx.Err() == nil { // one that is lost is asked again
		if _, err := c.Write(raw); err != nil {
			return nil, err
		}
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		for {
			n, err := c.Read(buf)
			if errors.Is(err, os.ErrDeadlineExceeded) {
				break
			} else if err != nil {
				return nil, err
			}
			var a dnsmessage.Message
			if a.Unpack(buf[:n]) != nil || a.ID != m.ID || !a.Response || len(a.Questions) != 1 || a.Questions[0].Type != question.Type || !strings.EqualFold(a.Questions[0].Name.String(), name.String()) {
				continue
			}
			for _, r := range a.Answers {
				if r, ok := r.Body.(*dnsmessage.AResource); ok {
					out = append(out, netip.AddrFrom4(r.A))
				}
			}
			return out, nil
		}
	}
	return nil, ctx.Err()
}

func (p *proxy) take() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open >= maxProxied {
		return false
	}
	p.open++
	return true
}

func (p *proxy) give() { p.mu.Lock(); p.open--; p.mu.Unlock() }

// serve ends with ctx, and all its connections with it.
func (p *proxy) serve(ctx context.Context, ln net.Listener) {
	s := &http.Server{Handler: p, ReadHeaderTimeout: cmp.Or(p.header, proxyHeader), MaxHeaderBytes: 16 << 10, BaseContext: func(net.Listener) context.Context { return ctx }}
	s.SetKeepAlivesEnabled(false) // one that waits for a second question would take the place of another
	defer context.AfterFunc(ctx, func() { _ = s.Close() })()
	_ = s.Serve(&bounded{Listener: ln, places: make(chan struct{}, maxAccepted), closed: make(chan struct{})})
	for { // Close does not know the connections that were taken over; they end with ctx
		p.mu.Lock()
		left := p.open
		p.mu.Unlock()
		if left == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// bounded takes a connection only when it has a place for it. The place is free again when the connection is closed.
type bounded struct {
	net.Listener
	places chan struct{}
	closed chan struct{}
	once   sync.Once
}

func (b *bounded) Accept() (net.Conn, error) {
	select {
	case b.places <- struct{}{}:
	case <-b.closed:
		return nil, net.ErrClosed
	}
	c, err := b.Listener.Accept()
	if err != nil {
		<-b.places
		return nil, err
	}
	return &placed{Conn: c, free: sync.OnceFunc(func() { <-b.places })}, nil
}

func (b *bounded) Close() error {
	b.once.Do(func() { close(b.closed) })
	return b.Listener.Close()
}

type placed struct {
	net.Conn
	free func()
}

func (p *placed) Close() error { defer p.free(); return p.Conn.Close() }

// proxied switches the proxy as the list says.
func (a *agent) proxied(ctx context.Context, on bool) {
	if on == (a.endProxy != nil) {
		return
	}
	if !on {
		a.endProxy()
		a.endProxy = nil
		return
	}
	host, _, _ := net.SplitHostPort(address(a.client.Base))
	domain, ok := strings.CutPrefix(strings.ToLower(host), "nodes.")
	ok = ok && domainForm.MatchString(domain)
	p := &proxy{domain: domain, node: a.itself, used: a.routed, system: a.line.Lookup, through: a.o.Through, idle: proxyIdle, ask: func(ctx context.Context, at netip.AddrPort, host string) ([]netip.Addr, error) {
		return askDNS(ctx, a.o.Through, at, host)
	}}
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	running.Go(func() {
		for {
			why := "the control service is not at nodes.<domain>, so the names of the platform are not known"
			var ln net.Listener
			if ok {
				var err error
				why = ""
				if ln, err = a.o.Proxy(); err != nil {
					why = err.Error()
				}
			}
			a.mu.Lock()
			news := a.proxy == nil || a.proxy.Problem != why
			a.proxy = &ProxyStatus{Address: ProxyAddress, Problem: why}
			a.mu.Unlock()
			if news {
				a.soon()
			}
			if news && why != "" {
				a.o.Log.Warn("the proxy cannot serve, and tries again", "error", why)
			} else if news {
				a.o.Log.Info("the proxy serves", "address", ProxyAddress)
			}
			if ln != nil {
				p.serve(ctx, ln)
			}
			if !wait(ctx, proxyAgain) {
				return
			}
		}
	})
	a.endProxy = func() {
		cancel()
		running.Wait()
		a.mu.Lock()
		a.proxy = nil
		a.mu.Unlock()
		a.soon()
		a.o.Log.Info("the proxy is off")
	}
}

// proxyAgain is how soon a taken port is tried again: the companion has it until somebody ends that.
const proxyAgain = 3 * time.Second

// ProxyStatus is the proxy while it is switched on. With a Problem it does not serve.
type ProxyStatus struct {
	Address string `json:"address"`
	Problem string `json:"problem,omitempty"`
}

func (a *agent) itself() (name, address string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	l, err := a.state.list()
	if err != nil {
		return "", ""
	}
	return l.Self.String(), l.Self.Addr.String()
}

// routed are the shared networks whose use is on. One on trial can go at any moment.
func (a *agent) routed() (out []netip.Prefix) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, u := range a.used() {
		if s, err := netip.ParsePrefix(u.Subnet); err == nil && u.State == control.UseOn {
			out = append(out, s)
		}
	}
	return out
}
