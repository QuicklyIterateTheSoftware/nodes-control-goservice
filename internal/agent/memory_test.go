package agent_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/tun"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/wireguard/udp"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// childEnv has the order for an agent in a process of its own, so that its memory is only its own.
const childEnv = "NODES_AGENT_TEST_CHILD"

type order struct {
	Dir, Service, Addr, LAN string
	To                      []string          // whom its machine sends to, all the time
	Real                    map[string]string // the socket behind each address of the test's internet
	Port                    uint16
}

// translated is the agent's own socket, on the loopback address: the control service takes no such address, so the lists
// have others.
type translated struct {
	*udp.Bind
	real map[string]string
	port uint16
}

func (b translated) Open(port uint16) ([]conn.ReceiveFunc, uint16, error) {
	fns, _, err := b.Bind.Open(b.port)
	names := map[string]netip.AddrPort{}
	for name, real := range b.real {
		names[real] = netip.MustParseAddrPort(name)
	}
	for i, receive := range fns {
		fns[i] = func(bufs [][]byte, sizes []int, from []conn.Endpoint) (int, error) {
			n, err := receive(bufs, sizes, from)
			for _, e := range from[:n] {
				if e, ok := e.(*udp.Endpoint); ok {
					if name, ok := names[e.String()]; ok {
						e.AddrPort = name
					}
				}
			}
			return n, err
		}
	}
	return fns, port, err
}

func (b translated) Send(bufs [][]byte, to conn.Endpoint) error {
	if real, ok := b.real[to.DstToString()]; ok {
		to = &udp.Endpoint{AddrPort: netip.MustParseAddrPort(real)}
	}
	return b.Bind.Send(bufs, to)
}

// sender is a kernel whose programs send large packets as fast as the agent takes them.
type sender struct {
	agenttest.Cable
	packets [][]byte
	next    int
	got     atomic.Int64
	pause   atomic.Bool
	closed  chan struct{}
}

func newSender(from string, to []string) *sender {
	s := &sender{closed: make(chan struct{})}
	src := netip.MustParseAddr(from).As4()
	for _, t := range to {
		dst := netip.MustParseAddr(t).As4()
		p := make([]byte, 1280)
		p[0], p[8], p[9] = 0x45, 64, 17
		binary.BigEndian.PutUint16(p[2:], uint16(len(p)))
		copy(p[12:], src[:])
		copy(p[16:], dst[:])
		sum := uint32(0)
		for i := 0; i < 20; i += 2 {
			sum += uint32(binary.BigEndian.Uint16(p[i:]))
		}
		sum = sum>>16 + sum&0xffff
		binary.BigEndian.PutUint16(p[10:], ^uint16(sum+sum>>16))
		binary.BigEndian.PutUint16(p[20:], 53)
		binary.BigEndian.PutUint16(p[22:], 53)
		binary.BigEndian.PutUint16(p[24:], uint16(len(p)-20))
		s.packets = append(s.packets, p)
	}
	return s
}

func (*sender) BatchSize() int           { return 128 }
func (*sender) Events() <-chan tun.Event { return nil }
func (s *sender) Close() error           { close(s.closed); return nil }
func (s *sender) Write(b [][]byte, _ int) (int, error) {
	s.got.Add(int64(len(b)))
	return len(b), nil
}
func (s *sender) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	pause := time.Millisecond
	if s.pause.Load() {
		pause = 50 * time.Millisecond
	}
	select {
	case <-s.closed:
		return 0, net.ErrClosed
	case <-time.After(pause):
	}
	if s.pause.Load() {
		bufs, sizes = bufs[:1], sizes[:1]
	}
	for i := range bufs {
		sizes[i] = copy(bufs[i][offset:], s.packets[s.next%len(s.packets)])
		s.next++
	}
	return len(bufs), nil
}

// to is the way to the control service, whose name does not exist here.
type to string

func (t to) RoundTrip(r *http.Request) (*http.Response, error) {
	u, err := url.Parse(string(t))
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = u.Scheme, u.Host, ""
	return http.DefaultTransport.RoundTrip(r)
}

func (o order) options(s *sender) agent.Options {
	return agent.Options{
		StateDir: o.Dir, RuntimeDir: o.Dir + "/run", Version: "dev", Log: slog.New(slog.DiscardHandler),
		HTTP: &http.Client{Transport: to(o.Service)}, Bind: func() conn.Bind { return translated{udp.New(), o.Real, o.Port} },
		WSL2NAT: func() bool { return false },
		Tunnel:  func(netip.Addr, netip.Prefix, int) (tun.Device, error) { return s, nil },
		Addresses: func(netip.Prefix) []control.ReportedAddress {
			return []control.ReportedAddress{{Address: o.LAN, Interface: "eth0", Kind: "lan"}}
		},
	}
}

type measured struct {
	RSS, Anon, Peak           int // MiB, of the kernel
	Heap, Runtime, Goroutines int
	Got                       int64
}

func child(raw string) error {
	var o order
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		return err
	}
	s := newSender(o.Addr, o.To)
	go func() {
		fmt.Fprintln(os.Stderr, "the agent ended:", agent.Run(context.Background(), o.options(s)))
		os.Exit(1)
	}()
	for in := bufio.NewScanner(os.Stdin); in.Scan(); { // each line is answered
		s.pause.Store(in.Text() == "pause")
		if in.Text() == "free" {
			debug.FreeOSMemory()
		}
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		out := measured{Heap: int(m.HeapAlloc >> 20), Runtime: int((m.Sys - m.HeapReleased) >> 20), Goroutines: runtime.NumGoroutine(), Got: s.got.Load()}
		status, _ := os.ReadFile("/proc/self/status")
		for l := range strings.Lines(string(status)) {
			if f := strings.Fields(l); len(f) > 1 {
				n, _ := strconv.Atoi(f[1])
				switch f[0] {
				case "VmRSS:":
					out.RSS = n >> 10
				case "RssAnon:":
					out.Anon = n >> 10
				case "VmHWM:":
					out.Peak = n >> 10
				}
			}
		}
		line, _ := json.Marshal(out)
		fmt.Printf("%s\n", line)
	}
	return nil
}

// crowd is a real agent in a process of its own, and three more in this one, all sending to each other.
type crowd struct {
	t      *testing.T
	p      *place
	dir    string
	in     io.Writer
	out    *bufio.Reader
	others []*sender
}

func newCrowd(t *testing.T, mib int) *crowd {
	p := newPlace(t, "platform", "laptop", "nas", "desk")
	p.Gateway(t, "platform")
	c := &crowd{t: t, p: p}
	go func() { // the service's clock runs, as the agent's does
		for first, start := p.Clock.Now(), time.Now(); t.Context().Err() == nil; time.Sleep(100 * time.Millisecond) {
			p.Clock.Set(first.Add(time.Since(start)))
		}
	}()
	real, ports := map[string]string{}, []uint16{}
	outside := []string{"203.0.113.7", "192.168.1.20", "192.168.1.5", "192.168.1.6"}
	for _, a := range outside {
		at := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(agenttest.FreePort(t)))
		real[a+":27812"], ports = at.String(), append(ports, at.Port())
	}
	var orders []order
	for i, name := range []string{"platform", "laptop", "nas", "desk"} {
		b := p.box(name, outside[i], "203.0.113.7")
		l := b.join()
		p.ports(name, `{"protocol":"udp","port":53}`)
		orders = append(orders, order{Dir: b.dir, Service: p.URL, Addr: l.Self.Addr.String(), LAN: outside[i], Real: real, Port: ports[i]})
	}
	p.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/memory-limit", map[string]int{"memoryLimitMb": mib}, nil)
	for i := range orders {
		for j := range orders {
			if i != j {
				orders[i].To = append(orders[i].To, orders[j].Addr)
			}
		}
	}
	for i, o := range orders {
		if i == 1 {
			continue
		}
		s := newSender(o.Addr, o.To)
		c.others = append(c.others, s)
		ctx, stop := context.WithCancel(context.Background())
		ended := make(chan error, 1)
		options := o.options(s)
		options.Limit = func(int64) {}
		go func() { ended <- agent.Run(ctx, options) }()
		t.Cleanup(func() { stop(); <-ended })
	}
	c.dir = orders[1].Dir
	raw, _ := json.Marshal(orders[1])
	cmd := exec.Command(os.Args[0])
	cmd.Env, cmd.Stderr = append(os.Environ(), childEnv+"="+string(raw)), os.Stderr
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("the agent died: %v", err)
		}
	})
	c.in, c.out = in, bufio.NewReader(out)
	return c
}

func (c *crowd) ask(what string) (m measured) {
	c.t.Helper()
	fmt.Fprintln(c.in, what)
	line, err := c.out.ReadBytes('\n')
	if err == nil {
		err = json.Unmarshal(line, &m)
	}
	if err != nil {
		c.t.Fatalf("the agent does not answer: %v", err)
	}
	return m
}

func (c *crowd) pause(on bool) {
	for _, s := range c.others {
		s.pause.Store(on)
	}
	if on {
		c.ask("pause")
	} else {
		c.ask("go")
	}
}

// ways are the ones in use, by the name of the node.
func (c *crowd) ways() map[string]string {
	var s agent.Status
	raw, _ := os.ReadFile(agent.StatusFile(c.dir + "/run"))
	_ = json.Unmarshal(raw, &s)
	out := map[string]string{}
	for _, p := range s.Paths {
		out[s.Names[p.Peer]] = p.Way
	}
	return out
}

// direct defines the direct connections of the measured agent with two others, or takes them away.
func (c *crowd) direct(on bool) {
	for name, at := range map[string]string{"nas": "192.168.1.5", "desk": "192.168.1.6"} {
		if on {
			c.p.Must(c.t, testkit.Admin, "PUT", "/nodes/api/direct-connections/laptop/"+name, map[string]string{"address": at}, nil)
		} else {
			c.p.Must(c.t, testkit.Admin, "DELETE", "/nodes/api/direct-connections/laptop/"+name, nil, nil)
		}
	}
}

func (c *crowd) settle(way string) {
	c.t.Helper()
	// Settle at the paused rate so the loopback UDP receive buffer does not tail-drop probes and handshakes.
	c.pause(true)
	eventually(c.t, "every node is reached: "+way, 40*time.Second, func() bool {
		w := c.ways()
		return w["nas"] == way && w["desk"] == way && w["platform"] == "gateway"
	})
}

// A whole agent with the usual limit in a process of its own, among four nodes that send to each other as fast as they
// can: neither traffic nor changes of the paths bring it near its limit, and nothing stays behind.
func TestAnAgentStaysBelowItsLimit(t *testing.T) {
	agenttest.Measures(t)
	const limit = 128
	c := newCrowd(t, limit)
	rest := func() measured {
		c.pause(true)
		time.Sleep(time.Second)
		for range 3 { // what the pools keep goes with the second collection
			c.ask("free")
		}
		return c.ask("pause")
	}
	c.settle("gateway")
	before := rest()
	t.Logf("at first:     %+v", before)
	c.pause(false)
	for range 12 { // too fast to follow all of them
		c.direct(true)
		time.Sleep(100 * time.Millisecond)
		c.p.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/platform/public-addresses", map[string]any{"addresses": []any{}}, nil)
		time.Sleep(100 * time.Millisecond)
		c.p.Gateway(t, "platform")
		time.Sleep(100 * time.Millisecond)
		c.direct(false)
		time.Sleep(100 * time.Millisecond)
	}
	c.settle("gateway")
	c.pause(false)
	time.Sleep(2 * time.Second)
	c.pause(true)
	c.direct(true)
	c.settle("direct")
	c.pause(false)
	time.Sleep(2 * time.Second)
	c.pause(true)
	c.direct(false)
	c.settle("gateway")
	c.pause(false)
	time.Sleep(time.Second)
	t.Logf("at work:      %+v", c.ask("go"))
	after := rest()
	t.Logf("at rest:      %+v", after)
	if after.Peak > limit*8/10 || after.Peak <= 0 {
		t.Errorf("%d of %d MiB", after.Peak, limit)
	}
	if after.Goroutines > before.Goroutines+5 || after.Heap > before.Heap+16 {
		t.Errorf("something stays behind: %+v, and at first %+v", after, before)
	}
}
