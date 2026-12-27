package relay

import (
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"

	"qits.wohlben.eu/nodes-control-goservice/internal/relay/flowlog"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

func TestWhatIsOpen(t *testing.T) {
	t.Run("gVisor carries TCP", func(t *testing.T) { t.Parallel(); testWhatIsOpen(t, nil) })
	t.Run("the kernel carries TCP", func(t *testing.T) { t.Parallel(); testWhatIsOpen(t, standInKernel) })
}

func testWhatIsOpen(t *testing.T, kernel func(int) (tun.Device, net.Listener, error)) {
	w, rec := newWorld(t), &flows{}
	postgres := tcpService(t, "postgres")
	w.set("tcp 10.231.0.5:5432", postgres)
	w.set("tcp 10.231.9.9:443", postgres) // a container that is no service
	w.set("tcp 192.168.1.1:443", postgres)
	g, p := startRelay(t, w, rec, func(o *Options) { o.Kernel = kernel })
	open := func(addr, want string) {
		t.Helper()
		if got, err := p.tcp(t, addr, "hello"); err != nil || got != want+":hello" {
			t.Errorf("%s: %q, %v", addr, got, err)
		}
	}
	closed := func(addr string) {
		t.Helper()
		if got, err := p.tcp(t, addr, "x"); !isRefused(err) {
			t.Errorf("%s: %q, %v, want a refused connection", addr, got, err)
		}
	}
	open("10.231.0.5:443", "tcp-service")
	r := rec.waitFor(t, "the flow", func(r flowlog.Record) bool { return r.DstIP == "10.231.0.5" })
	if r.Node != peerAddr || r.Result != flowlog.OK || r.DstPort != 443 || r.BytesIn != 6 || r.BytesOut != 18 {
		t.Errorf("the record: %+v", r)
	}
	// A service that does not listen: the agents rely on it that this is no connection, not one that ends at once.
	closed("10.231.0.6:443")
	for _, addr := range []string{"10.231.0.5:5432", "10.231.9.9:443", "192.168.1.1:443", "10.231.0.1:443", "10.231.0.1:80"} {
		closed(addr)
	}
	if got, err := p.udp(t, "10.231.0.1:53", "query"); err != nil || got != "the-dns:query" {
		t.Errorf("DNS over UDP: %q, %v", got, err)
	}
	open("10.231.0.1:53", "the-dns")
	w.dnsUp.Store(false)
	closed("10.231.0.1:53")

	// The share is another one. What cannot be read changes nothing.
	s := share()
	s.Ports, s.Services = []uint16{5432}, s.Services[:1]
	g.write(t, s)
	waitUntil(t, "another port is open", func() bool { got, _ := p.tcp(t, "10.231.0.5:5432", "a"); return got == "postgres:a" })
	closed("10.231.0.5:443")
	for _, bad := range []string{"", "{", `{"subnet":"10.231.0.0/20","ports":[],"services":[]}`, `{"subnet":"10.231.0.0/20","ports":[443],"services":["8.8.8.8"]}`} {
		if err := os.WriteFile(filepath.Join(g.dir, wire.ShareFile), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
		open("10.231.0.5:5432", "postgres")
	}
	if err := os.Remove(filepath.Join(g.dir, wire.ShareFile)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	open("10.231.0.5:5432", "postgres")
}

// The relay says that it works only while a connection through it reaches a service and the agent takes its packets.
func TestTheStatus(t *testing.T) {
	w, rec := newWorld(t), &flows{}
	listening := w.targets["tcp 10.231.0.5:443"]
	w.set("tcp 10.231.0.5:443", w.targets["tcp closed"])
	g, _ := startRelay(t, w, rec, func(o *Options) { o.Kernel = standInKernel })
	waitUntil(t, "it says why not", func() bool { return strings.Contains(g.told().Problem, "10.231.0.5:443") })
	if s := g.file(); s.Check.IsValid() || !s.Worked.IsZero() || !s.Connected {
		t.Errorf("%+v", s)
	}
	w.set("tcp 10.231.0.7:443", listening)
	want := netip.MustParseAddrPort("10.231.0.7:443")
	waitUntil(t, "it works", func() bool { s := g.told(); return s.Check == want && s.Problem == "" && !s.Worked.IsZero() })
	waitUntil(t, "the file says it, too", func() bool { return g.file().Check == want })
	// Another service that comes back is no reason to name another one.
	w.set("tcp 10.231.0.5:443", listening)
	time.Sleep(300 * time.Millisecond)
	if s := g.told(); s.Check != want {
		t.Errorf("%+v", s)
	}
	for _, r := range rec.list {
		t.Errorf("its own connections are in the log: %+v", r)
	}

	// Without the agent it does not work, whatever it reaches.
	g.leave()
	waitUntil(t, "the agent is gone", func() bool { return !g.file().Connected })
	before := g.file().Worked
	time.Sleep(300 * time.Millisecond)
	if s := g.file(); !s.Worked.Equal(before) || !s.Check.IsValid() {
		t.Errorf("%+v, worked before at %s", s, before)
	}
	p := g.agent(t) // the next one
	waitUntil(t, "it works again", func() bool { return g.file().Worked.After(before) })
	if got, err := p.tcp(t, "10.231.0.5:443", "again"); err != nil || got != "tcp-service:again" {
		t.Errorf("%q, %v", got, err)
	}

	s := share()
	s.Services = nil
	g.write(t, s)
	waitUntil(t, "no service is left", func() bool { s := g.told(); return !s.Check.IsValid() && s.Services == 0 && s.Problem != "" })
}
