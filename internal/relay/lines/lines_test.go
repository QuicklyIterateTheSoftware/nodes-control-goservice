package lines

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/netip"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// These run on the clock of synctest, so the times are exact.

const piece32 = 32 << 10 // what io.Copy passes on at once

func tunnel(n int) netip.Addr {
	return netip.AddrFrom4([4]byte{100, 96, byte(n >> 8), byte(n)})
}

func node(n int, at string) Node {
	a, _ := netip.ParseAddr(at)
	return Node{Name: fmt.Sprintf("node-%d", n), Addr: tunnel(n), At: a}
}

func limiter(log *bytes.Buffer, nodes ...Node) *Limiter {
	return &Limiter{Nodes: func() []Node { return nodes }, Log: slog.New(slog.NewTextHandler(log, nil))}
}

// push sends on a new connection until stop, and counts.
func push(l *Limiter, node int, stop *atomic.Bool, sent *atomic.Int64) {
	f := l.Flow(tunnel(node))
	for !stop.Load() {
		f.Sent(piece32)
		sent.Add(piece32)
		time.Sleep(time.Millisecond) // a push that is not braked must let the clock go on
	}
}

const home, office = "198.51.100.7", "203.0.113.9"

func between(t *testing.T, what string, got, from, to float64) {
	t.Helper()
	if got < from || got > to {
		t.Errorf("%s: %.2f, want %.2f to %.2f", what, got, from, to)
	}
}

// Two that push at once share the rate, a small call beside them does not wait, and a node at another address has no limit.
func TestTwoPushersShareALine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		l := limiter(&log, node(1, home), node(2, home), node(3, office))
		l.Set(Limit{Mbit: 80})
		var stop atomic.Bool
		var one, two, other atomic.Int64
		go push(l, 1, &stop, &one)
		go push(l, 2, &stop, &two)
		go push(l, 3, &stop, &other)
		time.Sleep(5 * time.Second)

		began := time.Now()
		call := l.Flow(tunnel(1))
		for range Free / piece32 {
			call.Sent(piece32)
		}
		if d := time.Since(began); d != 0 {
			t.Errorf("a small call waited %v", d)
		}
		time.Sleep(5 * time.Second)
		stop.Store(true)
		// 10 s at 80 Mbit/s, and what is free.
		between(t, "MB of both", float64(one.Load()+two.Load())/1e6, 100, 103)
		between(t, "MB of the first", float64(one.Load())/1e6, 50, 52)
		if other.Load() < 5*one.Load() {
			t.Errorf("a node alone at its address was braked: %d bytes, %d of a braked one", other.Load(), one.Load())
		}
		time.Sleep(time.Second)
	})
}

// used is a connection that has used up what is free.
func used(l *Limiter, node int) *Flow {
	f := l.Flow(tunnel(node))
	f.Sent(Free)
	return f
}

// many begins busy connections of the first node, which send all they may.
func many(l *Limiter, connections int, stop *atomic.Bool, sent *atomic.Int64) {
	for range connections {
		f := used(l, 1)
		go func() {
			for !stop.Load() {
				f.Sent(piece32)
				sent.Add(piece32)
			}
		}()
	}
}

// An old connection that says little, a terminal for example, waits for the piece that passes just then and not for all the busy ones.
func TestAQuietConnectionStaysQuick(t *testing.T) {
	for _, c := range []struct{ mbit, uploads int }{{60, 10}, {10, 200}, {10, 950}} {
		synctest.Test(t, func(t *testing.T) {
			l := limiter(&bytes.Buffer{}, node(1, home), node(2, home))
			l.Set(Limit{Mbit: c.mbit})
			var stop atomic.Bool
			var sent atomic.Int64
			many(l, c.uploads, &stop, &sent)
			terminal, git := used(l, 2), used(l, 2)
			onePiece := time.Duration(piece32 * 8000 / c.mbit)
			time.Sleep(3 * time.Second)
			for i := range 100 {
				began := time.Now()
				terminal.Sent(200)
				if d := time.Since(began); d > onePiece+time.Millisecond {
					t.Errorf("%d uploads at %d Mbit/s: a key waited %v", c.uploads, c.mbit, d)
				}
				time.Sleep(time.Duration(20+i) * time.Millisecond)
			}
			// One that asks and waits for answers: 128 KiB at once after some seconds.
			began := time.Now()
			for range 4 {
				git.Sent(piece32)
			}
			if d := time.Since(began); d > 7*onePiece {
				t.Errorf("%d uploads at %d Mbit/s: 128 KiB waited %v", c.uploads, c.mbit, d)
			}
			stop.Store(true)
			l.Set(Limit{})
			synctest.Wait()
		})
	}
}

// However many quiet connections speak, the busy ones go on, and all together keep to the rate.
func TestBusyOnesNeverStandStill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter(&bytes.Buffer{}, node(1, home), node(2, home))
		l.Set(Limit{Mbit: 10})
		var stop atomic.Bool
		var busy, quick atomic.Int64
		many(l, 5, &stop, &busy)
		for range 100 { // 100 kB/s each, less than what comes back
			f := used(l, 2)
			go func() {
				for !stop.Load() {
					time.Sleep(20 * time.Millisecond)
					f.Sent(2000)
					quick.Add(2000)
				}
			}()
		}
		time.Sleep(60 * time.Second)
		between(t, "Mbit/s of all", float64(busy.Load()+quick.Load())*8/1e6/60, 9.8, 10.1)
		between(t, "Mbit/s of the busy ones", float64(busy.Load())*8/1e6/60, 2.4, 3.5)
		stop.Store(true)
		l.Set(Limit{})
		time.Sleep(time.Second)
	})
}

// The busy ones share by bytes, whatever the size of their pieces.
func TestSmallPiecesGetTheSameShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter(&bytes.Buffer{}, node(1, home), node(2, home))
		l.Set(Limit{Mbit: 60})
		var stop atomic.Bool
		var large, small atomic.Int64
		many(l, 9, &stop, &large)
		f := used(l, 2)
		go func() {
			for !stop.Load() {
				f.Sent(1000)
				small.Add(1000)
			}
		}()
		time.Sleep(30 * time.Second)
		between(t, "its bytes and those of another one", float64(small.Load())/(float64(large.Load())/9), 0.9, 1.1)
		stop.Store(true)
		l.Set(Limit{})
		synctest.Wait()
	})
}

// Whoever waits goes on at once when its node is alone, or somewhere else. Who is still on the line keeps waiting.
func TestAnotherLineLetsGo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nodes := []Node{node(1, home), node(2, home), node(3, home)}
		l := limiter(&bytes.Buffer{})
		l.Nodes = func() []Node { return nodes }
		l.Set(Limit{Mbit: 8})
		var gone [4]atomic.Bool
		wait := func(node int) {
			f := used(l, node)
			go func() { f.Sent(100 << 20); gone[node].Store(true) }()
			synctest.Wait()
		}
		is := func(what string, want ...bool) {
			t.Helper()
			synctest.Wait()
			for i, w := range want {
				if got := gone[i+1].Load(); got != w {
					t.Errorf("%s: node %d goes on: %v", what, i+1, got)
				}
			}
		}
		l.Flow(tunnel(2)).Sent(100 << 20) // has the line for some time
		wait(1)
		wait(2)
		wait(3)
		began := time.Now()
		is("at first", false, false, false)
		nodes[2] = node(3, office)
		l.look()
		is("the third is somewhere else", false, false, true)
		nodes[0] = node(1, office)
		l.Set(Limit{Mbit: 8}) // the same limit, and it looks
		is("the second is alone", true, true, true)
		if d := time.Since(began); d != 0 {
			t.Errorf("after %v", d)
		}
	})
}

// Who is alone at an address, has none, comes from Docker's own network or is not known, never waits.
func TestWhoIsNotBraked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter(&bytes.Buffer{}, node(1, home), node(2, ""), node(3, ""), node(4, "172.18.0.1"), node(5, "172.18.0.1"),
			node(6, "2001:db8:0:1::1"), node(7, "2001:db8:0:2::1"))
		l.Set(Limit{Mbit: 5})
		began := time.Now()
		for n := range 9 {
			f := l.Flow(tunnel(n))
			f.Sent(100 << 20)
			f.Sent(piece32)
		}
		var none *Limiter
		none.Flow(tunnel(1)).Sent(100 << 20)
		if d := time.Since(began); d != 0 {
			t.Errorf("they waited %v", d)
		}
	})
}

// With IPv6 each machine has an address of its own, and the line has the network.
func TestALineOfIPv6(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter(&bytes.Buffer{}, node(1, "2001:db8:0:1::1"), node(2, "2001:db8:0:1:ffff::2"))
		l.Set(Limit{Mbit: 8})
		began := time.Now()
		l.Flow(tunnel(1)).Sent(2_000_000)
		l.Flow(tunnel(2)).Sent(2_000_000)
		if d := time.Since(began); d != 2*time.Second {
			t.Errorf("after 2 MB at 8 Mbit/s the other one waited %v", d)
		}
	})
}

// Thousands of connections keep to the rate and get the same, and all of them go on at once when the limit goes.
func TestThousandsOfConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const flows = 5000
		l := limiter(&bytes.Buffer{}, node(1, home), node(2, home))
		l.Set(Limit{Mbit: 60})
		var stop atomic.Bool
		var each [flows]atomic.Int64
		var done atomic.Int64
		for i := range flows {
			go func() {
				defer done.Add(1)
				f := l.Flow(tunnel(1 + i%2))
				f.sent = Free
				for !stop.Load() {
					f.Sent(piece32)
					each[i].Add(piece32)
				}
			}()
		}
		time.Sleep(60 * time.Second)
		var sum, least, most int64
		least = 1 << 62
		for i := range each {
			n := each[i].Load()
			sum, least, most = sum+n, min(least, n), max(most, n)
		}
		between(t, "Mbit/s of all", float64(sum)*8/1e6/60, 58, 60.1)
		if most-least > 2*piece32 { // the very first one is one piece ahead
			t.Errorf("one sent %d bytes and another one %d", least, most)
		}
		stop.Store(true)
		began := time.Now()
		l.Set(Limit{})
		synctest.Wait()
		if done.Load() != flows || time.Since(began) != 0 {
			t.Errorf("%d of %d went on when the limit went", done.Load(), flows)
		}
	})
}

// A limit for a while ends by itself, also for who waits then.
func TestALimitEndsByItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		l := limiter(&log, node(1, home), node(2, home))
		l.Set(Limit{Mbit: 8, Until: time.Now().Add(3 * time.Second)})
		began := time.Now()
		f := l.Flow(tunnel(1))
		f.Sent(100 << 20) // has the line for longer than that
		f.Sent(100 << 20)
		if d := time.Since(began); d != 3*time.Second {
			t.Errorf("it waited %v", d)
		}
		f.Sent(100 << 20)
		if d := time.Since(began); d != 3*time.Second {
			t.Errorf("and after the end until %v", d)
		}
		l.Report(Every)
		if !strings.Contains(log.String(), "there is no upload limit") {
			t.Error("the end is not logged")
		}
	})
}

// What waits is held in memory. While that is short nobody waits, else the gateway would refuse connections instead.
func TestNobodyWaitsWhileMemoryIsShort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter(&bytes.Buffer{}, node(1, home), node(2, home))
		short := true
		l.Pressure = func() bool { return short }
		l.Set(Limit{Mbit: 8})
		f, began := l.Flow(tunnel(1)), time.Now()
		f.Sent(2_000_000)
		if d := time.Since(began); d != 0 {
			t.Errorf("it waited %v", d)
		}
		short = false
		f.Sent(1_000_000)
		f.Sent(1_000_000)
		if d := time.Since(began); d != time.Second {
			t.Errorf("with memory again it waited %v", d)
		}
	})
}

// When Run stops, every connection waiting on the upload limit is released at once (nodes-54).
func TestRunReleasesWaitersOnDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter(&bytes.Buffer{}, node(1, home), node(2, home))
		done := make(chan struct{})
		exited := make(chan struct{})
		go func() {
			defer close(exited)
			l.Run(done)
		}()
		l.Set(Limit{Mbit: 8})
		l.Flow(tunnel(2)).Sent(100 << 20) // holds the line
		var released atomic.Bool
		f := used(l, 1)
		go func() {
			f.Sent(100 << 20)
			released.Store(true)
		}()
		synctest.Wait()
		if released.Load() {
			t.Fatal("waiter did not block")
		}
		began := time.Now()
		close(done)
		synctest.Wait()
		<-exited
		if !released.Load() || time.Since(began) != 0 {
			t.Fatalf("released=%v after %v", released.Load(), time.Since(began))
		}
	})
}

// The log says who shares a line, and while it brakes whom, how much and how many wait.
func TestTheLogSaysWhoIsBraked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		nodes := []Node{node(1, home), node(2, home), node(3, office)}
		l := limiter(&log)
		l.Nodes = func() []Node { return nodes }
		has := func(text string) {
			t.Helper()
			if !strings.Contains(log.String(), text) {
				t.Errorf("no %q in\n%s", text, log.String())
			}
			log.Reset()
		}
		l.Set(Limit{Mbit: 80})
		has(`msg="the upload limit is set" mbit=80 until="" lines="198.51.100.7: node-1, node-2"`)
		l.Report(Every)
		if log.Len() > 0 {
			t.Errorf("nobody is braked, and it says %s", log.String())
		}
		var stop atomic.Bool
		var sent atomic.Int64
		go push(l, 1, &stop, &sent)
		go push(l, 1, &stop, &sent)
		go push(l, 2, &stop, &sent)
		time.Sleep(Every)
		l.Report(Every)
		if !regexp.MustCompile(`msg="upload limit" line=198.51.100.7 limitMbit=80 sentMbit=(79|80)[.0-9]* nodesMbit="node-1 5[0-9.]+, node-2 2[0-9.]+" waitingConnections=3 waitedMs=\d+`).MatchString(log.String()) {
			t.Errorf("no record of the brake in\n%s", log.String())
		}
		log.Reset()
		stop.Store(true)
		time.Sleep(time.Second)

		nodes = append(nodes, node(4, office))
		l.look()
		has(`msg="the upload limit counts for other nodes now" lines="198.51.100.7: node-1, node-2; 203.0.113.9: node-3, node-4"`)
	})
}
