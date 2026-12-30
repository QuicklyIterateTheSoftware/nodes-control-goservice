package forward

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var (
	apps = netip.MustParsePrefix("10.231.0.0/20")
	web  = netip.MustParseAddr("10.231.7.33")
	node = netip.MustParseAddr("100.97.0.2")
)

func TestRules(t *testing.T) {
	var dns netip.Addr
	f := &Forwarder{AliasTTL: -1, Lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
		if host != "dev-dns" || !dns.IsValid() {
			return nil, errors.New("no such host")
		}
		return []netip.Addr{dns}, nil
	}}
	check := func(proto, dst, want string, wantErr error) {
		t.Helper()
		got, err := f.Resolve(context.Background(), proto, netip.MustParseAddrPort(dst))
		if !errors.Is(err, wantErr) || (err == nil && got.String() != want) {
			t.Errorf("%s %s: %s, %v; want %s, %v", proto, dst, got, err, want, wantErr)
		}
	}
	check("tcp", "10.231.7.33:443", "", errRefused) // no rules yet
	rules := Rules{Subnet: apps, Services: map[netip.Addr]bool{web: true, netip.MustParseAddr("10.231.0.1"): true, netip.MustParseAddr("8.8.8.8"): true}, Ports: []uint16{443, 8443}}
	f.SetRules(rules)
	check("tcp", "10.231.7.33:443", "10.231.7.33:443", nil)
	check("tcp", "10.231.7.33:8443", "10.231.7.33:8443", nil)
	for _, closed := range []string{"10.231.7.33:5432", "10.231.7.33:80", "10.231.7.33:2375", "10.231.7.34:443", "10.231.0.1:443", "10.231.0.1:53", "10.231.15.255:443", "10.231.0.0:443", "8.8.8.8:443", "127.0.0.1:443", "172.18.0.1:443", "100.97.0.1:22"} {
		check("tcp", closed, "", errRefused)
	}
	check("udp", "10.231.7.33:443", "", errRefused)

	rules.DNSAlias, rules.DNSPort = "dev-dns", 5300
	f.SetRules(rules)
	check("udp", "10.231.0.1:53", "", errUnresolved)
	dns = netip.MustParseAddr("10.231.1.53")
	check("udp", "10.231.0.1:53", "dev-dns(10.231.1.53:5300)", nil)
	check("tcp", "10.231.0.1:53", "dev-dns(10.231.1.53:5300)", nil)
	check("tcp", "10.231.0.1:5300", "", errRefused)
	check("udp", "1.1.1.1:53", "", errRefused)
	// A name that leads out of the network, or back to the relay.
	for _, at := range []string{"172.18.0.1", "127.0.0.1", "10.231.0.1"} {
		dns = netip.MustParseAddr(at)
		check("udp", "10.231.0.1:53", "", errUnresolved)
	}
}

func TestProbeRules(t *testing.T) {
	// Zero rules never match a probe.
	if (Rules{}).Probe("tcp", netip.MustParseAddrPort("10.231.0.1:443")) {
		t.Error("zero rules matched a probe")
	}
	if (Rules{}).Probe("tcp", netip.AddrPort{}) {
		t.Error("zero rules matched an invalid AddrPort")
	}

	rules := Rules{
		Subnet:   apps,
		Services: map[netip.Addr]bool{web: true},
		Ports:    []uint16{53, 443, 8443},
		DNSAlias: "dev-dns",
		DNSPort:  5300,
	}
	for _, want := range []string{"10.231.0.1:443", "10.231.0.1:8443"} {
		if !rules.Probe("tcp", netip.MustParseAddrPort(want)) {
			t.Errorf("Probe(tcp, %s) = false, want true", want)
		}
		// Static and Resolve must never accept Self() on non-53 ports, so Self() is never dialled upstream.
		if err := rules.Static("tcp", netip.MustParseAddrPort(want)); !errors.Is(err, errRefused) {
			t.Errorf("Static(tcp, %s) = %v, want errRefused", want, err)
		}
	}
	for _, tc := range []struct {
		proto string
		dst   string
	}{
		{"udp", "10.231.0.1:443"},  // UDP never probes
		{"udp", "10.231.0.1:53"},   // DNS, not probe
		{"tcp", "10.231.0.1:53"},   // port 53 excluded even when in Ports
		{"tcp", "10.231.0.1:80"},   // closed port
		{"tcp", "10.231.0.1:5432"}, // closed port
		{"tcp", "10.231.7.33:443"}, // service address, not Self
		{"tcp", "10.231.0.0:443"},  // network address, not Self
		{"tcp", "192.168.1.1:443"}, // outside subnet
	} {
		if rules.Probe(tc.proto, netip.MustParseAddrPort(tc.dst)) {
			t.Errorf("Probe(%s, %s) = true, want false", tc.proto, tc.dst)
		}
	}

	// Resolve never returns Self() even when Probe matches.
	f := &Forwarder{}
	f.SetRules(rules)
	if got, err := f.Resolve(context.Background(), "tcp", netip.MustParseAddrPort("10.231.0.1:443")); !errors.Is(err, errRefused) {
		t.Errorf("Resolve(tcp, 10.231.0.1:443) = %s, %v; want errRefused", got, err)
	}

	// hasInterface honors explicit HasInterface, is a no-op when Dial is set, and checks interfaceIn otherwise.
	fCustom := &Forwarder{HasInterface: func(netip.Prefix) error { return ErrNoInterface }}
	if err := fCustom.hasInterface(apps); !errors.Is(err, ErrNoInterface) {
		t.Errorf("hasInterface with custom error = %v, want ErrNoInterface", err)
	}
	fCustom.HasInterface = func(netip.Prefix) error { return nil }
	if err := fCustom.hasInterface(apps); err != nil {
		t.Errorf("hasInterface with custom nil = %v, want nil", err)
	}
	fDial := &Forwarder{Dial: func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("unused") }}
	if err := fDial.hasInterface(apps); err != nil {
		t.Errorf("hasInterface with Dial set = %v, want nil", err)
	}
	fReal := &Forwarder{}
	if err := fReal.hasInterface(netip.MustParsePrefix("198.51.100.0/24")); !errors.Is(err, ErrNoInterface) {
		t.Errorf("hasInterface with real interfaceIn on absent subnet = %v, want ErrNoInterface", err)
	}
}

// A peer side that fails (a keepalive timeout, say) must end the flow, even
// when the service stays silent and never closes. Before qits-3554 the relay
// only half-closed the service and waited on it for ever, with the flow's
// buffers and goroutines held.
func TestRelayEndsWhenOneSideFails(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	held := make(chan net.Conn, 1)
	go func() {
		c, err := l.Accept()
		if err == nil {
			held <- c // silent: never reads, writes or closes
		}
	}()
	upstream, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		select {
		case c := <-held:
			c.Close()
		default:
		}
	}()
	peer, other := net.Pipe()
	defer other.Close()
	_ = peer.SetReadDeadline(time.Now()) // the peer side fails at once
	done := make(chan string, 1)
	nop := func(int64) {}
	go func() { done <- relayTCP(peer, upstream, nop, nop) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the relay still holds the flow after its peer side failed")
	}
}

// The flow limit: at the limit the longest idle flow is closed to make room;
// with no idle flow the new one is refused. Slots are released at the end.
func TestLimitsShedOldestIdle(t *testing.T) {
	f := &Forwarder{Limits: Limits{MaxTCP: 2, ShedIdle: 50 * time.Millisecond}}
	aborted := map[string]bool{}
	take := func(name string) *slot {
		s := f.admit("tcp", node)
		if s != nil {
			s.attach(func() { aborted[name] = true }, func() (int64, bool) { return 100, true })
		}
		return s
	}
	a, b := take("a"), take("b")
	if a == nil || b == nil {
		t.Fatal("refused below the limit")
	}
	if take("c") != nil {
		t.Fatal("admitted past the limit with no idle flow")
	}
	if st := f.Stats(); st.TCP != 2 || st.Buffered != 200 || st.Stalled != 2 || st.Refused != 1 {
		t.Fatalf("stats: %+v", st)
	}
	time.Sleep(60 * time.Millisecond)
	b.touch() // b is active again; a is idle
	d := take("d")
	if d == nil || !aborted["a"] || aborted["b"] || a.result(flowlogOK) != "shed" {
		t.Fatalf("want a shed for d: admitted %v, aborted %v", d != nil, aborted)
	}
	if st := f.Stats(); st.TCP != 2 || st.Shed != 1 {
		t.Fatalf("stats after the shed: %+v", st)
	}
	f.release(a) // the relay of a ends; its slot is already free
	f.release(b)
	f.release(d)
	if st := f.Stats(); st.TCP != 0 || st.UDP != 0 {
		t.Fatalf("slots not released: %+v", st)
	}
	// Under memory pressure every new flow is refused.
	f.Pressure = func() bool { return true }
	if f.admit("udp", node) != nil {
		t.Fatal("admitted under memory pressure")
	}
}

const flowlogOK = "ok"

// Under memory pressure Run closes idle flows, the longest idle first.
func TestRunShedsUnderPressure(t *testing.T) {
	f := &Forwarder{Limits: Limits{ShedIdle: time.Millisecond}}
	var closed []int
	var mu sync.Mutex
	for i := range 3 {
		s := f.admit("udp", node)
		s.last.Store(time.Now().Add(time.Duration(i-10) * time.Second).UnixNano())
		s.attach(func() { mu.Lock(); closed = append(closed, i); mu.Unlock() }, func() (int64, bool) { return 0, false })
	}
	var pressure atomic.Bool
	pressure.Store(true)
	f.Pressure = pressure.Load
	done := make(chan struct{})
	go f.Run(done)
	deadline := time.Now().Add(3 * time.Second)
	for f.Stats().UDP == 3 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	pressure.Store(false)
	close(done)
	mu.Lock()
	defer mu.Unlock()
	if len(closed) == 0 || closed[0] != 0 {
		t.Fatalf("closed %v under pressure; want the longest idle (0) first", closed)
	}
}

// One node cannot use up the flows of all, and only its own make room for it.
func TestTheShareOfANode(t *testing.T) {
	f := &Forwarder{Limits: Limits{MaxTCP: 5, MaxEach: 2, ShedIdle: time.Millisecond}}
	other := netip.MustParseAddr("100.97.0.3")
	aborted := ""
	take := func(name string, from netip.Addr) *slot {
		s := f.admit("tcp", from)
		if s != nil {
			s.attach(func() { aborted += name }, func() (int64, bool) { return 0, false })
		}
		return s
	}
	take("x", other)
	time.Sleep(5 * time.Millisecond) // the longest idle one is the other node's
	a, b := take("a", node), take("b", node)
	if a == nil || b == nil {
		t.Fatal("refused below its share")
	}
	a.last.Store(time.Now().Add(time.Hour).UnixNano())
	b.last.Store(time.Now().Add(time.Hour).UnixNano())
	if take("c", node) != nil || aborted != "" {
		t.Errorf("more than its share; closed: %q", aborted)
	}
	if take("y", other) == nil || f.admit("udp", node) == nil {
		t.Error("the share of one is that of another, or of another kind")
	}
	a.last.Store(0)
	if take("d", node) == nil || aborted != "a" {
		t.Errorf("its own idle one makes no room; closed: %q", aborted)
	}
	f.release(a)
	f.release(b)
	if take("e", node) == nil {
		t.Error("what ended still counts")
	}
}

// With the limits that the relay runs with, one node has room for the jobs of several builds at once, and leaves half to the others. A device has
// no more than before.
func TestOneNodeOpensManyAtOnce(t *testing.T) {
	f := &Forwarder{}
	count := func(proto string, from netip.Addr) int {
		n := 0
		for f.admit(proto, from) != nil {
			n++
		}
		return n
	}
	other := netip.MustParseAddr("100.97.0.3")
	if n := count("tcp", node); n != 512 {
		t.Errorf("one node has %d TCP connections", n)
	}
	if n := count("tcp", netip.MustParseAddr("100.99.0.1")); n != 128 {
		t.Errorf("one device has %d TCP connections beside it", n)
	}
	if n := count("tcp", other); n != 1024-512-128 {
		t.Errorf("another node has %d TCP connections beside them", n)
	}
	if n, m := count("udp", node), count("udp", other); n != 256 || m != 256 {
		t.Errorf("two nodes have %d and %d UDP sessions", n, m)
	}
}

// Devices have a quarter of the flows, however many they are and whatever they do, and no flow of a node makes room for theirs.
func TestTheShareOfAllDevices(t *testing.T) {
	for _, proto := range []string{"tcp", "udp"} {
		f := &Forwarder{Limits: Limits{MaxTCP: 40, MaxUDP: 40, ShedIdle: time.Millisecond}}
		closed := map[netip.Addr]int{}
		take := func(from netip.Addr) *slot {
			s := f.admit(proto, from)
			if s != nil {
				s.attach(func() { closed[from]++ }, func() (int64, bool) { return 0, false })
			}
			return s
		}
		busy := func(s *slot) { s.last.Store(time.Now().Add(time.Hour).UnixNano()) }
		device := func(n byte) netip.Addr { return netip.AddrFrom4([4]byte{100, 99, 0, n}) }
		idle := take(node) // the longest idle one of all
		time.Sleep(5 * time.Millisecond)
		had := map[byte]int{}
		var one *slot
		for range 30 {
			for _, n := range []byte{1, 2, 3} {
				if s := take(device(n)); s != nil {
					busy(s)
					had[n]++
					one = s
				}
			}
		}
		if had[1]+had[2]+had[3] != 10 || idle.shed.Load() {
			t.Errorf("%s: the devices have %v of 40; closed %v", proto, had, closed)
		}
		single := &Forwarder{Limits: Limits{MaxTCP: 40, MaxUDP: 40}}
		n := 0
		for single.admit(proto, device(1)) != nil {
			n++
		}
		if n != 5 {
			t.Errorf("%s: one device has %d of 40", proto, n)
		}
		for i := range 29 { // with the idle one, all that the devices left
			s := take(netip.AddrFrom4([4]byte{100, 97, 0, byte(10 + i)}))
			if s == nil {
				t.Fatalf("%s: a node is refused with %d open", proto, i+11)
			}
			if i > 0 {
				busy(s)
			}
		}
		// Now everything is full. A device gets nothing of it even when one of its own ended elsewhere, and a node closes what idles.
		f.release(one)
		if s := take(node); s == nil {
			t.Errorf("%s: the place of a device is not for a node", proto)
		} else {
			busy(s)
		}
		time.Sleep(5 * time.Millisecond)
		if take(device(9)) != nil || len(closed) != 0 {
			t.Errorf("%s: a device took the place of a node: %v", proto, closed)
		}
		if take(node) == nil || closed[node] != 1 {
			t.Errorf("%s: an idle flow makes no room for a node: %v", proto, closed)
		}
	}
}

func TestCloseAbortsAndRefuses(t *testing.T) {
	f := &Forwarder{}
	ctx := f.context()
	var tcpAborted, lateAborted, udpAborted atomic.Int32
	s1 := f.admit("tcp", node)
	s2 := f.admit("tcp", node) // attaches concurrently with Close
	s3 := f.admit("udp", node)
	if s1 == nil || s2 == nil || s3 == nil {
		t.Fatal("admit failed before Close")
	}
	s1.attach(func() {
		tcpAborted.Add(1)
		f.release(s1)
	}, func() (int64, bool) { return 0, false })
	s3.attach(func() {
		udpAborted.Add(1)
		f.release(s3)
	}, func() (int64, bool) { return 0, false })

	done := make(chan int, 1)
	go func() { done <- f.Close() }()

	// Wait until Close has cancelled the internal context, then attach s2.
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel context")
	}
	s2.attach(func() {
		lateAborted.Add(1)
		f.release(s2)
	}, func() (int64, bool) { return 0, false })

	select {
	case n := <-done:
		if n != 2 {
			t.Fatalf("Close returned %d TCP flows, want 2", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not finish after slots released")
	}
	if tcpAborted.Load() != 1 || lateAborted.Load() != 1 || udpAborted.Load() != 1 {
		t.Fatalf("aborts: tcp=%d late=%d udp=%d, want 1/1/1", tcpAborted.Load(), lateAborted.Load(), udpAborted.Load())
	}
	if s1.result(flowlogOK) != "reset" || s2.result(flowlogOK) != "reset" || s3.result(flowlogOK) != flowlogOK {
		t.Fatalf("results: s1=%s s2=%s s3=%s", s1.result(flowlogOK), s2.result(flowlogOK), s3.result(flowlogOK))
	}
	if f.admit("tcp", node) != nil || f.admit("udp", node) != nil {
		t.Fatal("admitted a flow after Close")
	}
	if st := f.Stats(); st.Refused != 0 || st.Shed != 0 || st.TCP != 0 || st.UDP != 0 {
		t.Fatalf("stats after Close: %+v", st)
	}
}
