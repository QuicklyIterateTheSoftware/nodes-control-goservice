// Package relay takes the packets of other nodes into a shared network of this one. The agent hands them over on a unix socket; the relay ends each TCP
// connection and opens a new one to the service (package forward has the rules), and hands back the answers.
//
// It is the data plane of qits-gateway-service without its WireGuard, and imports nothing of the agent but the words they share (package wire): only a
// real change of the relay gives another program, and only another program replaces the container, which ends its connections.
package relay

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/tun"

	"qits.wohlben.eu/nodes-control-goservice/internal/relay/flowlog"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/forward"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/kerneltcp"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/lines"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/memlimit"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/netstack"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

const (
	cgroup = "/sys/fs/cgroup"
	// pressure: above this share of the soft memory limit in live heap and sockets, new flows are refused and idle ones closed.
	pressure = 0.75
	// tester is the address of the relay's own connections through itself (RFC 5737, used nowhere).
	tester = "192.0.2.1"
)

// Options are where a relay finds the others. The rest is for tests; the zero value is the real thing.
type Options struct {
	SocketDir, ShareDir, StatusDir string
	Log                            *slog.Logger

	// Kernel makes the kernel's TCP; without it, or when it fails, gVisor carries the connections.
	Kernel func(mtu int) (tun.Device, net.Listener, error)
	Lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	Dial   func(ctx context.Context, network, addr string) (net.Conn, error)
	Flows  func(flowlog.Record)
	Limits forward.Limits
	// Pressure takes the place of the look at the memory.
	Pressure func() bool
	// Look is how often the share is read; Test how often the way is tested, and TestFirst until that worked.
	Look, Test, TestFirst time.Duration
	// Adjust changes the forwarder before it begins.
	Adjust func(*forward.Forwarder)
}

// Relay is one that runs.
type Relay struct {
	o       Options
	log     *slog.Logger
	forward *forward.Forwarder
	flows   *flowlog.Log
	dev     tun.Device
	link    *link
	test    *test
	uploads *lines.Limiter
	nodes   atomic.Pointer[[]lines.Node] // as the agent says
	closing atomic.Bool

	mu     sync.Mutex
	share  wire.Share // its Subnet is not valid before the first one
	status wire.Status
	poke   chan struct{} // the status is another one
}

// Run relays until ctx ends, or something breaks that only a new start repairs.
func Run(ctx context.Context, o Options) error {
	r, err := start(&o)
	if err != nil {
		return err
	}
	return r.run(ctx)
}

func (r *Relay) run(ctx context.Context) (err error) {
	workCtx, workCancel := context.WithCancel(ctx)
	linkCtx, linkCancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer linkCancel()
	defer workCancel()
	broken := make(chan error, 2)
	wg.Go(func() { r.follow(workCtx) })
	wg.Go(func() { r.link.connect(linkCtx) })
	wg.Go(func() { broken <- r.link.out() })
	wg.Go(func() { broken <- r.test.out() })
	wg.Go(func() { r.flows.Run(workCtx.Done()) })
	wg.Go(func() { r.forward.Run(workCtx.Done()) })
	wg.Go(func() { r.uploads.Run(workCtx.Done()) })
	wg.Go(func() { r.testing(workCtx) })
	wg.Go(func() { r.tell(workCtx) })
	wg.Go(func() { r.load(workCtx) })
	select {
	case <-ctx.Done():
	case err = <-broken:
	}
	r.closing.Store(true)
	workCancel()
	aborted := r.forward.Close()
	if err == nil && aborted > 0 {
		r.link.drain(drainQuiet, drainMax)
	}
	r.test.close()
	_ = r.dev.Close()
	linkCancel()
	return err
}

func start(o *Options) (*Relay, error) {
	or := func(d *time.Duration, other time.Duration) {
		if *d <= 0 {
			*d = other
		}
	}
	or(&o.Look, time.Second)
	or(&o.Test, 30*time.Second)
	or(&o.TestFirst, 2*time.Second)
	r := &Relay{o: *o, log: o.Log, poke: make(chan struct{}, 1), status: wire.Status{Problem: "it has just begun"}}
	r.flows = &flowlog.Log{Emit: r.record}
	press := o.Pressure
	if press == nil {
		press = func() bool { return memlimit.Pressure(pressure, memlimit.Sockets(cgroup)) }
	}
	r.uploads = &lines.Limiter{Pressure: press, Log: o.Log, Nodes: func() []lines.Node {
		if all := r.nodes.Load(); all != nil {
			return *all
		}
		return nil
	}}
	r.forward = &forward.Forwarder{Lookup: o.Lookup, Dial: o.Dial, Flows: r.flows, Log: o.Log, Limits: o.Limits, Pressure: press, Uploads: r.uploads}
	// The stack takes packets for every address, and none is its own: so nothing answers a ping.
	stack, err := netstack.New(netip.MustParseAddr("192.0.2.2"), wire.MTU)
	if err != nil {
		return nil, err
	}
	r.forward.Stack, r.dev = stack.Stack, stack
	if o.Kernel != nil {
		if d, err := kernelTCP(o, stack); err != nil {
			o.Log.Warn("the kernel does not carry the connections of the nodes, gVisor does: downloads are slow when packets are lost", "error", err)
		} else {
			r.dev, r.forward.Kernel = d, d
			o.Log.Info("the kernel carries the connections of the nodes", "congestionControl", kerneltcp.Congestion)
		}
	}
	if o.Adjust != nil {
		o.Adjust(r.forward)
	}
	stack.Forward(r.forward.TCP, r.forward.UDP)
	if r.test, err = newTest(r.dev); err != nil {
		_ = r.dev.Close()
		return nil, err
	}
	r.link = &link{path: filepath.Join(o.SocketDir, wire.Socket), dev: r.dev, test: r.test, log: o.Log, changed: r.connected, uploads: r.limit}
	return r, nil
}

func kernelTCP(o *Options, inner tun.Device) (*kerneltcp.Device, error) {
	dev, ln, err := o.Kernel(wire.MTU)
	if err != nil {
		return nil, err
	}
	d, err := kerneltcp.New(inner, dev, ln, wire.MTU, o.Log)
	if err != nil {
		_ = ln.Close()
		_ = dev.Close()
		return nil, err
	}
	return d, nil
}

// follow reads the share whenever its file is another one. While nobody writes it, or what is there cannot be read, the last one counts.
func (r *Relay) follow(ctx context.Context) {
	path, trouble := filepath.Join(r.o.ShareDir, wire.ShareFile), ""
	var seen os.FileInfo
	for {
		if now, err := os.Stat(path); err == nil && (seen == nil || !os.SameFile(seen, now) || !seen.ModTime().Equal(now.ModTime())) {
			s, err := readShare(path)
			if err == nil {
				seen, trouble = now, ""
				r.take(s)
			} else if err.Error() != trouble {
				trouble = err.Error()
				r.log.Warn("the services of the network cannot be read, the last ones count", "error", err)
			}
		}
		if !wait(ctx, r.o.Look) {
			return
		}
	}
}

func readShare(path string) (wire.Share, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return wire.Share{}, err
	}
	return wire.ParseShare(raw)
}

func (r *Relay) take(s wire.Share) {
	rules := forward.Rules{Subnet: s.Subnet, Ports: s.Ports, Services: map[netip.Addr]bool{}}
	for _, a := range s.Services {
		rules.Services[a] = true
	}
	if s.DNS != "" {
		host, port, err := net.SplitHostPort(s.DNS)
		n, wrong := net.LookupPort("udp", port)
		if err == nil && wrong == nil {
			rules.DNSAlias, rules.DNSPort = host, n
		}
	}
	r.forward.SetRules(rules)
	r.mu.Lock()
	r.share = s
	r.mu.Unlock()
	r.log.Info("the network and its services", "subnet", s.Subnet, "ports", s.Ports, "services", len(s.Services), "dns", s.DNS)
	r.say(func(now *wire.Status) { now.Services = len(s.Services) })
}

func (r *Relay) connected(is bool) {
	if !is {
		r.uploads.Set(lines.Limit{}) // the next agent may be one from before the limit, and say nothing of it
	}
	r.say(func(s *wire.Status) { s.Connected = is })
}

// limit takes over what the agent says of the uploads.
func (r *Relay) limit(u wire.Uploads) {
	if r.closing.Load() {
		return
	}
	nodes := make([]lines.Node, len(u.Nodes))
	for i, n := range u.Nodes {
		nodes[i] = lines.Node{Name: n.Name, Addr: n.Addr, At: n.At}
	}
	r.nodes.Store(&nodes)
	r.uploads.Set(lines.Limit{Mbit: u.Mbit, Until: u.Until})
}

// say changes the status, and tells the others when it is another one.
func (r *Relay) say(change func(*wire.Status)) {
	r.mu.Lock()
	before := r.status
	change(&r.status)
	same := before == r.status
	r.mu.Unlock()
	if !same {
		select {
		case r.poke <- struct{}{}:
		default:
		}
	}
}

// tell gives the status to the agent and to the agent for containers.
func (r *Relay) tell(ctx context.Context) {
	tick := time.NewTicker(wire.Every)
	defer tick.Stop()
	trouble := false
	for {
		r.mu.Lock()
		s := r.status
		r.mu.Unlock()
		r.link.say(s.Text())
		err := writeStatus(filepath.Join(r.o.StatusDir, wire.StatusFile), s.Text())
		if err != nil && !trouble {
			r.log.Warn("the status cannot be written", "error", err)
		}
		trouble = err != nil
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-r.poke:
		}
	}
}

func writeStatus(path string, raw []byte) error {
	if err := os.WriteFile(path+".tmp", raw, 0o600); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// record logs a flow. A DNS question that was answered is none of interest, and there are many.
func (r *Relay) record(f flowlog.Record) {
	if f.Node == tester {
		return
	}
	if r.o.Flows != nil {
		r.o.Flows(f)
	}
	if f.DstPort == 53 && f.Result == flowlog.OK {
		return
	}
	r.log.Info("flow", "node", f.Node, "proto", f.Proto, "dst", netip.AddrPortFrom(addr(f.DstIP), f.DstPort), "start", f.Start.UTC(), "durationMs", f.DurationMs,
		"bytesIn", f.BytesIn, "bytesOut", f.BytesOut, "result", f.Result, "interim", f.Interim)
}

func addr(text string) netip.Addr {
	a, _ := netip.ParseAddr(text)
	return a
}

// load logs every ten minutes how much there is.
func (r *Relay) load(ctx context.Context) {
	for wait(ctx, 10*time.Minute) {
		st, h, tcp := r.forward.Stats(), memlimit.Read(), kerneltcp.ReadCounters()
		r.log.Info("load", "tcpFlows", st.TCP, "udpFlows", st.UDP, "bufferedBytes", st.Buffered, "stalledFlows", st.Stalled, "shedTotal", st.Shed, "refusedTotal", st.Refused,
			"heapLiveBytes", h.Live, "goroutines", h.Goroutines, "socketBytes", memlimit.Sockets(cgroup), "memoryLimitBytes", memlimit.Limit(),
			"tcpSegmentsSent", tcp.SegmentsSent, "tcpRetransmits", tcp.Retransmits, "tcpTimeouts", tcp.Timeouts, "droppedPackets", r.link.dropped.Load())
	}
}

func wait(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
