package mesh

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/agenttest"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

var entrance = netip.MustParseAddrPort("203.0.113.1:27812")

func (a *node) phone(t testing.TB, w *world, n byte) *agenttest.Phone {
	p := w.net.NewPhone(t, fmt.Sprint("phone", n), netip.AddrFrom4([4]byte{100, 99, 0, n}), fmt.Sprintf("198.51.100.%d", 100+n))
	a.devices = append(a.devices, control.Device{ID: fmt.Sprint("device", n), Addr: p.Addr, Key: p.Key})
	return p
}

// segment is one of TCP, and datagram one of UDP, with nothing in it that a stack would answer.
func segment(from, to netip.Addr, src, dst uint16, flags byte) []byte {
	return raw(protocolTCP, from, to, []byte{byte(src >> 8), byte(src), byte(dst >> 8), byte(dst), 0, 0, 0, 1, 0, 0, 0, 1, 0x50, flags, 0, 0, 0, 0, 0, 0})
}

func datagram(from, to netip.Addr, src, dst uint16) []byte {
	return raw(protocolUDP, from, to, []byte{byte(src >> 8), byte(src), byte(dst >> 8), byte(dst), 0, 8, 0, 0})
}

// A device comes to the services at 443 and to the DNS, and to nothing else.
func TestADevice(t *testing.T) {
	t.Parallel()
	w, a, b, g1, _ := home(t, 0)
	g1.share(t)
	more := netip.MustParsePrefix("10.231.32.0/20") // which the entrance uses, and does not share
	b.shares = []control.Share{{Subnet: more}}
	g1.uses, a.uses = []netip.Prefix{apps, more}, []netip.Prefix{apps}
	for _, n := range w.nodes {
		n.ports = []control.Port{{TCP: true, Port: 443}, {TCP: true, Port: 27813}, {TCP: false, Port: 53}}
	}
	phone, other := g1.phone(t, w, 3), g1.phone(t, w, 4) // 3 is the last number of the node a, too
	w.start()
	vip, leave := agenttest.NewRelay(t, g1.relay, service)
	for _, port := range []uint16{443, 80, 27813} {
		vip.Listen(t, port)
		for _, h := range []*agenttest.Host{a.host, b.host, g1.host, other.Host} {
			h.Listen(t, port)
		}
	}
	all := "0.0.0.0/0" // whatever the config says, a client can ask for more
	phone.On(t, g1.Key, entrance, all)
	other.On(t, g1.Key, entrance, all)
	for _, p := range []*agenttest.Phone{phone, other} {
		if err := p.Dial(vip, 443, 5*time.Second); err != nil {
			t.Fatalf("HTTPS: %v", err)
		}
	}
	eventually(t, "a to the entrance", 20*time.Second, func() bool { return a.host.Dial(g1.host, 443, time.Second) == nil })

	closed(t, "another port of a service", phone.Host, vip, 80)
	for name, to := range map[string]*agenttest.Host{"the entrance": g1.host, "a node": a.host, "another device": other.Host, "itself": phone.Host} {
		if name != "itself" {
			for _, port := range []uint16{443, 80, 27813} {
				closed(t, fmt.Sprint("a device to ", name, " at ", port), phone.Host, to, port)
			}
			if phone.Ping(to, 400*time.Millisecond) == nil {
				t.Errorf("a ping to %s", name)
			}
		}
	}
	closed(t, "a node to a device", a.host, phone.Host, 443)
	closed(t, "the entrance to a device", g1.host, phone.Host, 443)
	phone.Listen(t, 443)
	closed(t, "the shared network to a device", vip, phone.Host, 443)

	// From the relay to a device: only what a service or the DNS answers.
	for what, p := range map[string][]byte{
		"another port": segment(service, phone.Addr, 80, 5000, tcpAck), "a new connection": segment(service, phone.Addr, 443, 5000, tcpSyn), "no device": segment(service, netip.MustParseAddr("100.99.0.77"), 443, 5000, tcpAck),
		"beside the share": segment(netip.MustParseAddr("10.231.16.1"), phone.Addr, 443, 5000, tcpAck), "UDP of a service": datagram(service, phone.Addr, 443, 5000),
	} {
		before := g1.mesh.Counts().Refused
		vip.TUN.Inject(p)
		eventually(t, what+" to a device is refused", 2*time.Second, func() bool { return g1.mesh.Counts().Refused > before })
	}

	// DNS, there and back.
	dns := netip.MustParseAddr("10.231.0.1")
	answers, err := phone.Net.DialUDPAddrPort(netip.AddrPort{}, netip.AddrPortFrom(dns, 53))
	if err != nil {
		t.Fatal(err)
	}
	refused := g1.mesh.Counts().Refused
	if _, err = answers.Write([]byte("question")); err != nil {
		t.Fatal(err)
	}
	port := answers.LocalAddr().(interface{ AddrPort() netip.AddrPort }).AddrPort().Port()
	answer := datagram(dns, phone.Addr, 53, port)
	vip.TUN.Inject(answer)
	_ = answers.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := answers.Read(make([]byte, 9)); err != nil || g1.mesh.Counts().Refused != refused {
		t.Errorf("DNS: %v, refused %d", err, g1.mesh.Counts().Refused-refused)
	}

	// By hand, whatever a client could make up. A relay that only listens sees what arrives. WireGuard ties the address to the key.
	leave()
	plain, err := net.DialUnix("unixpacket", nil, &net.UnixAddr{Name: g1.relay, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	eventually(t, "the relay that listens", 3*time.Second, func() bool { up, _, _ := g1.mesh.Relay(); return up })
	fragment := segment(phone.Addr, service, 5000, 443, tcpAck)
	fragment[6] = 0x20
	later := segment(phone.Addr, service, 5000, 443, tcpAck)
	later[7] = 1
	for what, p := range map[string][]byte{
		"HTTPS over UDP": datagram(phone.Addr, service, 5000, 443), "DNS at a service": datagram(phone.Addr, service, 5000, 53), "HTTPS at the DNS": segment(phone.Addr, dns, 5000, 443, tcpSyn),
		"a fragment": fragment, "a later fragment": later, "ICMP": raw(1, phone.Addr, service, make([]byte, 8)), "a question of the agents": raw(protocolProbe, phone.Addr, service, make([]byte, 40)),
		"no ports": raw(protocolTCP, phone.Addr, service, make([]byte, 6)), "the internet": segment(phone.Addr, netip.MustParseAddr("8.8.8.8"), 5000, 443, tcpSyn),
		"beside the share": segment(phone.Addr, netip.MustParseAddr("10.231.16.1"), 5000, 443, tcpSyn), "a container": segment(phone.Addr, netip.MustParseAddr("172.17.0.2"), 5000, 443, tcpSyn),
		"the share of another node":     segment(phone.Addr, netip.MustParseAddr("10.231.32.5"), 5000, 443, tcpSyn),
		"the address of another device": segment(other.Addr, service, 5000, 443, tcpSyn), "the address of a node": segment(a.Addr, service, 5000, 443, tcpSyn),
	} {
		phone.TUN.Inject(p)
		mark := segment(phone.Addr, service, 6000, 443, tcpAck)
		phone.TUN.Inject(mark)
		buf, end := make([]byte, 2000), time.Now().Add(3*time.Second)
		for { // the relay may still get something of before
			_ = plain.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			n, err := plain.Read(buf)
			if errors.Is(err, os.ErrDeadlineExceeded) && time.Now().Before(end) {
				phone.TUN.Inject(mark) // a busy machine can lose one
				continue
			}
			if err != nil {
				t.Fatalf("after %s: %v", what, err)
			}
			if [4]byte(buf[12:16]) == other.Addr.As4() || slices.Equal(buf[:n], p) || buf[20] == 5000>>8 && buf[21] == 5000&0xff {
				t.Errorf("%s gets through", what)
			}
			if n > 22 && buf[20] == 6000>>8 && buf[21] == 6000&0xff {
				break
			}
		}
	}
	if k := g1.mesh.Clients(); len(k) != 2 || k[0].ID != "device3" || time.Since(k[0].Seen) > time.Minute || k[0].At.Addr().String() != "198.51.100.103" {
		t.Errorf("%+v", k)
	}
	if a.mesh.Clients() != nil {
		t.Error("a node that is not the entrance has devices")
	}
}

// A removed device is out at once, in the middle of a download, and its address and key are free for others.
func TestARemovedDevice(t *testing.T) {
	t.Parallel()
	w, _, _, g1, _ := home(t, 0)
	g1.share(t)
	phone, stays := g1.phone(t, w, 3), g1.phone(t, w, 4)
	next := w.net.NewPhone(t, "next", phone.Addr, "198.51.100.150")
	w.start()
	vip, _ := agenttest.NewRelay(t, g1.relay, service)
	phone.On(t, g1.Key, entrance, "10.231.0.0/16")
	stays.On(t, g1.Key, entrance, "10.231.0.0/16")
	next.On(t, g1.Key, entrance, "10.231.0.0/16")
	up := agenttest.NewStream(t, phone.Host, vip, 443, 8<<10)
	if err := up.Flows(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	g1.devices = g1.devices[1:]
	start := time.Now()
	w.apply()
	t.Logf("the list is applied in %s", time.Since(start))
	if g1.mesh.outside.session(phone.Key) {
		t.Error("WireGuard still has the removed one")
	}
	time.Sleep(100 * time.Millisecond) // what the relay has already
	had := up.Received()
	time.Sleep(7 * time.Second) // more than one new handshake
	if got := up.Received(); got != had {
		t.Errorf("%d bytes after the removal", got-had)
	}
	if err := stays.Dial(&agenttest.Host{Addr: service}, 443, 3*time.Second); err != nil {
		// the listener of the stream takes it
		t.Errorf("another device went with it: %v", err)
	}
	g1.devices = append(g1.devices, control.Device{ID: "next", Addr: next.Addr, Key: next.Key})
	w.apply()
	if err := next.Dial(&agenttest.Host{Addr: service}, 443, 10*time.Second); err != nil {
		t.Errorf("the next one at the address: %v", err)
	}
	had = up.Received()
	time.Sleep(time.Second)
	if up.Received() != had {
		t.Error("the removed one is back with the next one at its address")
	}
	// The same key under another address, as a new device.
	g1.devices = []control.Device{{ID: "again", Addr: netip.MustParseAddr("100.99.0.9"), Key: phone.Key}}
	w.apply()
	if k := g1.mesh.Clients(); len(k) != 1 || k[0].ID != "again" {
		t.Errorf("%+v", k)
	}
	closed(t, "the old address", phone.Host, &agenttest.Host{Addr: service}, 443)
}

// Devices that send as fast as they can leave the nodes what they need, and a relay that hangs does not change that.
func TestDevicesDoNotStarveTheNodes(t *testing.T) {
	t.Parallel()
	w, a, b, g1, _ := home(t, 0)
	g1.share(t)
	a.uses = []netip.Prefix{apps}
	b.ports = []control.Port{{TCP: true, Port: 80}}
	w.start()
	m := g1.mesh
	if m.devices.most >= m.others.most/2 || m.devices.of != &m.others {
		t.Fatalf("the devices may have %d of the nodes' %d", m.devices.most, m.others.most)
	}
	for n := range byte(20) {
		g1.phone(t, w, 100+n)
	}
	w.apply()
	taken := 0
	for i := range m.clients { // all that they can ever hold
		if c := m.clients[i].Load(); c != nil {
			own := 0
			for m.pool.get(&c.share, 100) != nil {
				own++
			}
			if taken += own; own > int(m.devices.most)/2 {
				t.Errorf("one device has %d", own)
			}
		}
	}
	if taken == 0 || taken > int(m.devices.most) {
		t.Errorf("the devices have %d of %d", taken, m.devices.most)
	}
	left := 0
	for m.pool.get(&m.others, 100) != nil {
		left++
	}
	if left < int(m.others.most-m.devices.most) {
		t.Errorf("%d are left to the nodes", left)
	}
}

// After a restart the entrance calls the devices, which are back before they notice anything themselves.
func TestDevicesAfterARestart(t *testing.T) {
	t.Parallel()
	w, _, _, g1, _ := home(t, 5*time.Millisecond)
	g1.share(t)
	phone := g1.phone(t, w, 3)
	w.start()
	vip, _ := agenttest.NewRelay(t, g1.relay, service)
	phone.On(t, g1.Key, entrance, "10.231.0.0/16")
	vip.Listen(t, 443)
	if err := phone.Dial(vip, 443, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	back := func(what string, known bool) time.Duration {
		time.Sleep(6 * time.Second) // WireGuard makes one handshake in 5 s
		g1.clients = g1.mesh.Clients()
		if !known {
			g1.clients = nil
		}
		g1.mesh.Close()
		w.start(g1)
		vip.Relay(t, g1.relay)
		start := time.Now()
		for phone.Dial(vip, 443, 250*time.Millisecond) != nil {
			if time.Since(start) > 30*time.Second {
				t.Fatalf("%s: not back", what)
			}
		}
		t.Logf("%s: back after %s", what, time.Since(start))
		return time.Since(start)
	}
	if took := back("called", true); took > 2*time.Second {
		t.Errorf("a called device needs %s", took)
	}
	back("not called", false)
}

// One that was here long ago is not called: its place can be somebody else's. Nor is an address that no device can have.
func TestWhichDevicesAreCalled(t *testing.T) {
	t.Parallel()
	for _, k := range []struct {
		ago  time.Duration
		at   string
		call int64
	}{{time.Minute, "198.51.100.77:5000", 1}, {time.Hour, "198.51.100.77:5000", 0}, {time.Minute, "100.97.0.5:443", 0}, {time.Minute, "127.0.0.1:443", 0}} {
		w := newWorld(t, 0)
		g := w.add(1, "g1", "10.1.1.1", "203.0.113.1", true)
		g.phone(t, w, 3)
		g.clients = []Client{{ID: "device3", At: netip.MustParseAddrPort(k.at), Seen: time.Now().Add(-k.ago)}}
		w.start()
		time.Sleep(300 * time.Millisecond)
		if n := w.net.Unreachable(); n != k.call { // nobody is there
			t.Errorf("%s ago at %s: called %d times", k.ago, k.at, n)
		}
		if at := g.mesh.Clients()[0].At; at.IsValid() && at.String() != "198.51.100.77:5000" {
			t.Errorf("the place %s is taken", at)
		}
	}
}
