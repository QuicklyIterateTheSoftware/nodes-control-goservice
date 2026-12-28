package relay

import (
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

type counter struct{ n *atomic.Int64 }

func (c counter) Write(p []byte) (int, error) { c.n.Add(int64(len(p))); return len(p), nil }

// The agent says the limit and who shares a line. It counts for connections that are open, and goes with the agent that said it (nodes-47).
func TestTheUploadLimit(t *testing.T) {
	var got atomic.Int64
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(counter{&got}, c) }()
		}
	}()
	w := newWorld(t)
	w.set("tcp 10.231.0.6:443", ln.Addr().String())
	g, p := startRelay(t, w, &flows{})
	waitUntil(t, "the relay works", func() bool { return g.told().Connected && g.told().Check.IsValid() })
	c, err := p.net.DialTCPAddrPort(netip.MustParseAddrPort("10.231.0.6:443"))
	if err != nil {
		t.Fatal(err)
	}
	var push sync.WaitGroup
	defer push.Wait()
	defer c.Close()
	push.Go(func() {
		for buf := make([]byte, 64<<10); ; {
			if _, err := c.Write(buf); err != nil {
				return
			}
		}
	})
	rate := func(d time.Duration) float64 {
		before := got.Load()
		time.Sleep(d)
		return float64(got.Load()-before) * 8 / 1e6 / d.Seconds()
	}
	const mbit = 20
	waitUntil(t, "what is free is used", func() bool { return got.Load() > 4<<20 })
	if free := rate(time.Second); free < 2*mbit {
		t.Fatalf("without a limit only %.0f Mbit/s: this test says nothing", free)
	}
	at := netip.MustParseAddr("198.51.100.7")
	limit := wire.Uploads{Mbit: mbit, Nodes: []wire.UploadNode{{Name: "a", Addr: netip.MustParseAddr(peerAddr), At: at}, {Name: "b", Addr: netip.MustParseAddr("100.97.0.99"), At: at}}}
	g.send([]byte(`{"mbit":"much"}`)) // passed by
	g.send(limit.Text())
	time.Sleep(500 * time.Millisecond)
	if now := rate(3 * time.Second); now > mbit*1.1 || now < mbit*0.7 {
		t.Errorf("%.1f Mbit/s with a limit of %d", now, mbit)
	}
	limit.Nodes = limit.Nodes[:1]
	g.send(limit.Text())
	waitUntil(t, "a node that is alone has no limit", func() bool { return rate(500*time.Millisecond) > 2*mbit })
	g.leave()
	waitUntil(t, "the limit goes with the agent", func() bool { return g.uploads.Limit().Mbit == 0 })
}
