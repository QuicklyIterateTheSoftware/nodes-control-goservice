package relay

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun/netstack"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"

	"qits.wohlben.eu/nodes-control-goservice/internal/relay/flowlog"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/forward"
)

// The DNS sessions of qits-5358: one lookup is one session, because a client
// uses a new port for each, and it ends once it is answered.

// dnsQuery is a DNS message: a header with the id, and a question that tells
// dnsService how to answer.
func dnsQuery(id uint16, question string) []byte {
	b := make([]byte, 12, 12+len(question))
	binary.BigEndian.PutUint16(b, id)
	b[5] = 1
	return append(b, question...)
}

// dnsService answers a query with its own bytes, the response bit set, after
// 15 ms. The question changes that: "slow" waits for slow, "silent" gets no
// answer, "large" is answered with 20000 bytes.
func dnsService(t *testing.T, slow time.Duration) string {
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	go func() {
		buf := make([]byte, 65535)
		for {
			n, from, err := c.ReadFrom(buf)
			if err != nil {
				return
			}
			answer, after := bytes.Clone(buf[:n]), 15*time.Millisecond
			answer[2] |= 0x80
			switch string(answer[12:]) {
			case "silent":
				continue
			case "slow":
				after = slow
			case "large":
				answer = append(answer, bytes.Repeat([]byte("x"), 20000-n)...)
			}
			time.AfterFunc(after, func() { _, _ = c.WriteTo(answer, from) })
		}
	}()
	return c.LocalAddr().String()
}

// dnsRelay is a relay in front of dnsService, and another node.
func dnsRelay(t *testing.T, limits forward.Limits, slow time.Duration, times func(*forward.Forwarder)) (*relayed, *peer, *flows) {
	t.Helper()
	w, rec := newWorld(t), &flows{}
	w.set("udp 10.231.1.53:5300", dnsService(t, slow))
	g, p := startRelay(t, w, rec, func(o *Options) { o.Limits, o.Adjust = limits, times })
	return g, p, rec
}

// dnsClient is a client's socket: one port.
type dnsClient struct{ *gonet.UDPConn }

func dialDNS(n *netstack.Net, port uint16) (dnsClient, error) {
	c, err := n.DialUDPAddrPort(netip.AddrPortFrom(netip.MustParseAddr(peerAddr), port), netip.MustParseAddrPort("10.231.0.1:53"))
	return dnsClient{c}, err
}

func (c dnsClient) ask(id uint16, question string) error {
	_, err := c.Write(dnsQuery(id, question))
	return err
}

// answer reads one answer and returns its id and what follows the header.
func (c dnsClient) answer(wait time.Duration) (uint16, string, error) {
	buf := make([]byte, 65535)
	_ = c.SetReadDeadline(time.Now().Add(wait))
	n, err := c.Read(buf)
	if err != nil {
		return 0, "", err
	}
	if n < 12 || buf[2]&0x80 == 0 {
		return 0, "", errors.New("not a DNS answer")
	}
	return binary.BigEndian.Uint16(buf), string(buf[12:n]), nil
}

// lookup asks once, with no second try, and wants the answer to it.
func (c dnsClient) lookup(id uint16, question string, wait time.Duration) error {
	if err := c.ask(id, question); err != nil {
		return err
	}
	got, text, err := c.answer(wait)
	if err == nil && (got != id || text != question) {
		err = fmt.Errorf("asked %d %q, got %d %q", id, question, got, text)
	}
	return err
}

func mustDialDNS(t *testing.T, p *peer, port uint16) dnsClient {
	t.Helper()
	c, err := dialDNS(p.net, port)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// lookups makes n lookups, one every gap, each from a new port, and returns
// the failures and the most sessions the relay held.
func lookups(g *relayed, p *peer, n int, gap time.Duration) (failed []error, most int) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := time.Now()
	for i := range n {
		time.Sleep(time.Until(start.Add(time.Duration(i) * gap)))
		most = max(most, g.forward.Stats().UDP)
		wg.Go(func() {
			c, err := dialDNS(p.net, uint16(20000+i))
			if err == nil {
				err = c.lookup(uint16(i), "name", 4*time.Second)
				c.Close()
			}
			if err != nil {
				mu.Lock()
				failed = append(failed, fmt.Errorf("lookup %d: %w", i, err))
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return failed, most
}

// 2000 lookups at 200 per second, each from a new port, with the limits and
// times the relay runs with.
func TestDNSLookupsFromNewPorts(t *testing.T) {
	const n = 2000
	g, peer, rec := dnsRelay(t, forward.Limits{}, 0, nil)
	failed, most := lookups(g, peer, n, 5*time.Millisecond)
	st := g.forward.Stats()
	t.Logf("%d of %d lookups failed; at most %d sessions, %d refused", len(failed), n, most, st.Refused)
	if len(failed) > 0 || st.Refused != 0 {
		t.Fatalf("%d of %d lookups failed, %d flows refused; the first: %v", len(failed), n, st.Refused, failed[:min(1, len(failed))])
	}
	if most >= forward.DefaultMaxEach {
		t.Fatalf("%d sessions open at 200 lookups per second", most)
	}
	waitUntil(t, "every session ends", func() bool { return g.forward.Stats().UDP == 0 && g.flows.Open() == 0 })
	rec.mu.Lock()
	defer rec.mu.Unlock()
	records := 0
	for _, r := range rec.list {
		if r.DstPort == 53 {
			records++
			if r.Result != flowlog.OK || r.BytesIn != 16 || r.BytesOut != 16 || r.DstAlias != dnsAlias {
				t.Fatalf("the record of a lookup: %+v", r)
			}
		}
	}
	if records != n {
		t.Fatalf("%d flow records for %d lookups", records, n)
	}
}

// At the limit an answered session makes room at once; one that waits stays
// and gets its answer.
func TestDNSAnsweredSessionsMakeRoom(t *testing.T) {
	const limit = 8
	g, peer, rec := dnsRelay(t, forward.Limits{MaxUDP: limit}, 3*time.Second,
		func(f *forward.Forwarder) { f.DNSLinger = time.Hour })
	slow := mustDialDNS(t, peer, 10000)
	if err := slow.ask(1, "slow"); err != nil {
		t.Fatal(err)
	}
	most := 0
	for i := range 100 { // one after the other: on a slow machine more than the limit would wait at once, and be refused
		if err := mustDialDNS(t, peer, uint16(20000+i)).lookup(uint16(i), "name", 10*time.Second); err != nil {
			t.Fatalf("lookup %d: %v", i, err)
		}
		most = max(most, g.forward.Stats().UDP)
	}
	if most != limit {
		t.Fatalf("%d sessions, limit %d", most, limit)
	}
	if id, text, err := slow.answer(10 * time.Second); err != nil || id != 1 || text != "slow" {
		t.Fatalf("the slow answer: %d %q, %v", id, text, err)
	}
	if st := g.forward.Stats(); st.UDP != limit || st.Shed != 0 || st.Refused != 0 {
		t.Fatalf("%+v, want %d sessions, none shed or refused", st, limit)
	}
	rec.waitFor(t, "a session closed to make room", func(r flowlog.Record) bool { return r.DstPort == 53 && r.Result == flowlog.OK })
}

// Queries that get no answer: the limit holds, further ones are refused, and
// the sessions end after DNSIdle.
func TestDNSLimitHoldsWithoutAnswers(t *testing.T) {
	const limit, tries = 8, 40
	g, peer, _ := dnsRelay(t, forward.Limits{MaxUDP: limit}, 0,
		func(f *forward.Forwarder) { f.DNSIdle, f.DNSLinger = 2*time.Second, 50*time.Millisecond })
	for i := range tries {
		if err := mustDialDNS(t, peer, uint16(20000+i)).ask(uint16(i), "silent"); err != nil {
			t.Fatal(err)
		}
		if st := g.forward.Stats(); st.UDP > limit {
			t.Fatalf("%d sessions, limit %d", st.UDP, limit)
		}
	}
	waitUntil(t, "the queries past the limit are refused", func() bool { return g.forward.Stats().Refused == tries-limit })
	if st := g.forward.Stats(); st.UDP != limit {
		t.Fatalf("%d sessions wait, want %d", st.UDP, limit)
	}
	waitUntil(t, "the unanswered sessions end", func() bool { return g.forward.Stats().UDP == 0 })
	if err := mustDialDNS(t, peer, 30000).lookup(1, "name", time.Second); err != nil {
		t.Fatalf("after they ended: %v", err)
	}
}

// An answer that takes longer than DNSLinger but less than DNSIdle arrives,
// also when another query of the port was answered long before.
func TestDNSSlowAnswer(t *testing.T) {
	g, peer, _ := dnsRelay(t, forward.Limits{}, 2*time.Second,
		func(f *forward.Forwarder) { f.DNSIdle, f.DNSLinger = 4*time.Second, 50*time.Millisecond })
	c := mustDialDNS(t, peer, 10000)
	if err := errors.Join(c.ask(1, "name"), c.ask(2, "slow")); err != nil {
		t.Fatal(err)
	}
	if id, _, err := c.answer(time.Second); err != nil || id != 1 {
		t.Fatalf("the first answer: %d, %v", id, err)
	}
	if id, text, err := c.answer(4 * time.Second); err != nil || id != 2 || text != "slow" {
		t.Fatalf("the slow answer: %d %q, %v", id, text, err)
	}
	waitUntil(t, "the session ends", func() bool { return g.forward.Stats().UDP == 0 })
}

// Later queries from one port are answered whenever they come: while the
// session lingers, after it ended, and while it ends. The last is what the
// many small gaps around DNSLinger look for.
func TestDNSNextQueryFromTheSamePort(t *testing.T) {
	const linger = 20 * time.Millisecond
	g, peer, _ := dnsRelay(t, forward.Limits{}, 0, func(f *forward.Forwarder) { f.DNSLinger = linger })
	c := mustDialDNS(t, peer, 10000)
	for i := range 2 {
		if err := c.lookup(uint16(i), "name", time.Second); err != nil {
			t.Fatalf("query %d on the session: %v", i, err)
		}
	}
	waitUntil(t, "the session ends", func() bool { return g.forward.Stats().UDP == 0 })
	if err := c.lookup(3, "name", time.Second); err != nil {
		t.Fatalf("a query after the session ended: %v", err)
	}
	if err := c.ask(4, "large"); err != nil {
		t.Fatal(err)
	}
	if _, text, err := c.answer(time.Second); err != nil || len(text) != 20000-12 {
		t.Fatalf("a large answer: %d bytes, %v", len(text)+12, err)
	}

	var wg sync.WaitGroup
	for p := range 32 {
		c := mustDialDNS(t, peer, uint16(20000+p))
		wg.Go(func() {
			for i := range 100 {
				if err := c.lookup(uint16(i), "name", 2*time.Second); err != nil {
					t.Errorf("port %d, query %d: %v", p, i, err)
					return
				}
				// From 1 ms before the linger ends to 1 ms after it.
				time.Sleep(linger - time.Millisecond + time.Duration((p*7+i)%40)*50*time.Microsecond)
			}
		})
	}
	wg.Wait()
}
