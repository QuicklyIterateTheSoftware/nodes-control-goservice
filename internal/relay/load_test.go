package relay

import (
	"context"
	"io"
	"net"
	"net/netip"
	"runtime"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/relay/flowlog"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/forward"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/netstack"
)

// The memory proof of qits-3554, in one process: many flows to a service
// that sends without pause, to a peer that does not read. The relay holds
// no more flows than its limit, each flow holds no more than its buffers, and
// all of it is freed when the flows close.

// bulkService sends to every connection until it closes.
func bulkService(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		buf := make([]byte, 32<<10)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				for {
					if _, err := c.Write(buf); err != nil {
						return
					}
				}
			}()
		}
	}()
	return l.Addr().String()
}

func heapInUse() int64 {
	for range 3 {
		runtime.GC()
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapInuse)
}

func TestFlowsStayBoundedAndAreReleased(t *testing.T) {
	const limit, tries = 48, 64
	w := newWorld(t)
	w.set("tcp 10.231.0.7:443", bulkService(t))
	rec := &flows{}
	g, peer := startRelay(t, w, rec, func(o *Options) {
		o.Limits = forward.Limits{MaxTCP: limit, MaxUDP: limit, ShedIdle: time.Hour}
		o.Test = time.Hour // its own connection would be one of them
	})
	waitUntil(t, "the relay has tested itself", func() bool { return g.told().Check.IsValid() })
	ctx := t.Context()
	if _, err := peer.tcp(t, "10.231.0.5:443", "warm"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the warm-up flow ends", func() bool { return g.forward.Stats().TCP == 0 })
	baseHeap, baseRoutines := heapInUse(), runtime.NumGoroutine()

	// Open more flows than the limit; nobody reads them.
	var conns []net.Conn
	refused := 0
	for range tries {
		dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
		c, err := peer.net.DialContextTCPAddrPort(dctx, netip.MustParseAddrPort("10.231.0.7:443"))
		dcancel()
		if err != nil {
			refused++
			continue
		}
		conns = append(conns, c)
	}
	if len(conns) != limit || refused != tries-limit {
		t.Fatalf("opened %d and refused %d flows; want %d and %d", len(conns), refused, limit, tries-limit)
	}
	// Let the buffers fill: the service sends until the relay stops reading.
	time.Sleep(3 * time.Second)
	st := g.forward.Stats()
	full := heapInUse()
	perFlow := (full - baseHeap) / limit
	t.Logf("%d flows, %d stalled: %d bytes buffered by the relay, heap +%d MiB (%d KiB a flow, both ends of the tunnel)",
		st.TCP, st.Stalled, st.Buffered, (full-baseHeap)>>20, perFlow>>10)
	if st.TCP != limit {
		t.Fatalf("the relay holds %d TCP flows, want %d", st.TCP, limit)
	}
	if st.Stalled != limit {
		t.Fatalf("%d of %d flows are stalled; the peer reads none", st.Stalled, limit)
	}
	if max := int64(limit) * 2 * netstack.MaxBuffer; st.Buffered > max {
		t.Fatalf("the relay buffers %d bytes for %d flows; at most %d", st.Buffered, limit, max)
	}
	// The heap holds both ends of the tunnel: the test peer's stack keeps
	// about 1.2 MiB a flow. With gVisor's default buffers a flow costs about
	// 2.3 MiB here, with the relay's bounded ones about 1.7 MiB.
	if perFlow > 2<<20 {
		t.Fatalf("each stalled flow costs %d KiB of heap; want at most 2 MiB", perFlow>>10)
	}

	// Close them all: every flow ends and its memory is freed.
	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func() { defer wg.Done(); c.Close() }()
	}
	wg.Wait()
	waitUntil(t, "every flow ends", func() bool {
		s := g.forward.Stats()
		return s.TCP == 0 && g.flows.Open() == 0
	})
	waitUntil(t, "the goroutines end", func() bool { return runtime.NumGoroutine() <= baseRoutines+5 })
	after := heapInUse()
	t.Logf("after close: heap %+d KiB against the start", (after-baseHeap)>>10)
	if after-baseHeap > 16<<20 {
		t.Fatalf("the heap kept %d MiB after every flow closed", (after-baseHeap)>>20)
	}
	rec.waitFor(t, "a refused flow", func(r flowlog.Record) bool { return r.Result == flowlog.Shed })
}

// A download arrives whole, its flow record is right, and the end of one side
// reaches the other.
func TestKernelCarriesADownload(t *testing.T) {
	const size = 5 << 20
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(io.Discard, c) // until the peer's half-close
		buf := make([]byte, size)
		for i := range buf {
			buf[i] = byte(i * 31 >> 3)
		}
		_, _ = c.Write(buf)
	}()
	w := newWorld(t)
	w.set("tcp 10.231.0.7:443", l.Addr().String())
	rec := &flows{}
	_, peer := startRelay(t, w, rec, func(o *Options) { o.Kernel = standInKernel })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	c, err := peer.net.DialContextTCPAddrPort(ctx, netip.MustParseAddrPort("10.231.0.7:443"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := c.Write([]byte("get")); err != nil {
		t.Fatal(err)
	}
	if err := c.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(c)
	if err != nil || len(got) != size {
		t.Fatalf("read %d bytes, %v; want %d", len(got), err, size)
	}
	for i := range got {
		if got[i] != byte(i*31>>3) {
			t.Fatalf("byte %d is wrong", i)
		}
	}
	r := rec.waitFor(t, "the download", func(r flowlog.Record) bool { return r.DstIP == "10.231.0.7" })
	if r.Result != flowlog.OK || r.BytesIn != 3 || r.BytesOut != size || r.Node != peerAddr {
		t.Fatalf("the flow record: %+v", r)
	}
}

// At the limit the relay resets the longest idle flow, in the kernel too.
func TestKernelFlowIsShed(t *testing.T) {
	w := newWorld(t)
	rec := &flows{}
	g, peer := startRelay(t, w, rec, func(o *Options) {
		o.Kernel, o.Test, o.Limits = standInKernel, time.Hour, forward.Limits{MaxTCP: 1, ShedIdle: 100 * time.Millisecond}
	})
	waitUntil(t, "the relay has tested itself", func() bool { return g.told().Check.IsValid() && g.forward.Stats().TCP == 0 })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	idle, err := peer.net.DialContextTCPAddrPort(ctx, netip.MustParseAddrPort("10.231.0.5:443"))
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	// On a slow machine it begins to be idle late, and until then the next one is refused.
	waitUntil(t, "the next flow gets its place", func() bool {
		got, err := peer.tcp(t, "10.231.0.5:443", "next")
		return err == nil && got == "tcp-service:next"
	})
	_ = idle.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := idle.Read(make([]byte, 1)); err == nil {
		t.Fatal("the idle flow is still open")
	}
	rec.waitFor(t, "the shed flow", func(r flowlog.Record) bool { return r.Result == flowlog.Shed })
}
