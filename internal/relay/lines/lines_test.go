package lines

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/netip"
	"regexp"
	"strings"
	"sync"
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
		for range 4 {
			call.Sent(First / 4)
		}
		if d := time.Since(began); d != 0 {
			t.Errorf("a small call waited %v", d)
		}
		time.Sleep(5 * time.Second)
		stop.Store(true)
		// 10 s at 80 Mbit/s.
		between(t, "MB of both", float64(one.Load()+two.Load())/1e6, 99.5, 100.2)
		between(t, "MB of the first", float64(one.Load())/1e6, 49.7, 50.3)
		if other.Load() < 5*one.Load() {
			t.Errorf("a node alone at its address was braked: %d bytes, %d of a braked one", other.Load(), one.Load())
		}
		time.Sleep(time.Second)
	})
}

// used is a connection that is no new one any more.
func used(l *Limiter, node int) *Flow {
	f := l.Flow(tunnel(node))
	f.sent = Allowance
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
				f.sent = Allowance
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

// short sends upload after upload, each of 1 MB on a new connection, until stop.
func short(l *Limiter, who netip.Addr, stop *atomic.Bool, sent *atomic.Int64) {
	for !stop.Load() {
		f := l.Flow(who)
		for _, bytes := range []int64{1500, 8000, 20000} { // the first ones are small, as TCP begins
			f.Sent(bytes)
			sent.Add(bytes)
		}
		for range 30 {
			f.Sent(piece32)
			sent.Add(piece32)
		}
		time.Sleep(20 * time.Millisecond) // the next handshake
	}
}

func rate(sent *atomic.Int64, during time.Duration) float64 {
	return float64(sent.Load()) * 8 / 1e6 / during.Seconds()
}

// Uploads of 1 MB, each on a new connection, keep to the limit like one large upload, many at once or one after the other, and a busy one and a
// terminal beside them go on (nodes-57).
func TestManyShortUploadsKeepToTheLimit(t *testing.T) {
	for _, c := range []struct{ mbit, uploads int }{{60, 1}, {60, 200}, {10, 200}} {
		synctest.Test(t, func(t *testing.T) {
			l := limiter(&bytes.Buffer{}, node(1, home), node(2, home))
			l.Set(Limit{Mbit: c.mbit})
			var stop atomic.Bool
			var busy, shorts atomic.Int64
			many(l, 1, &stop, &busy)
			for range c.uploads {
				go short(l, tunnel(1), &stop, &shorts)
			}
			terminal := used(l, 2)
			time.Sleep(30 * time.Second) // each has passed a piece on before it waits: that is over by then
			busy.Store(0)
			shorts.Store(0)
			began, onePiece, slowest := time.Now(), time.Duration(piece32*8000/c.mbit), time.Duration(0)
			for time.Since(began) < 60*time.Second {
				at := time.Now()
				terminal.Sent(200)
				slowest = max(slowest, time.Since(at))
				time.Sleep(50 * time.Millisecond)
			}
			took := time.Since(began)
			between(t, "Mbit/s of all", rate(&busy, took)+rate(&shorts, took), 0.97*float64(c.mbit), 1.01*float64(c.mbit))
			if busy.Load() < shorts.Load()/int64(2*c.uploads) {
				t.Errorf("the large upload got %d bytes, %d short ones %d", busy.Load(), c.uploads, shorts.Load())
			}
			// The piece that passes, one that makes up for first bytes, a new one that is quick, and one of the busy ones between them.
			if slowest > 4*onePiece+time.Millisecond {
				t.Errorf("%d short uploads at %d Mbit/s: a key waited %v", c.uploads, c.mbit, slowest)
			}
			stop.Store(true)
			l.Set(Limit{})
			time.Sleep(time.Second)
		})
	}
}

// The first bytes of a connection never wait, whatever the others do: a handshake, a small call.
func TestTheFirstBytesNeverWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter(&bytes.Buffer{}, node(1, home), node(2, home))
		l.Set(Limit{Mbit: 10})
		var stop atomic.Bool
		var sent atomic.Int64
		many(l, 700, &stop, &sent)
		for range 200 { // these use up what new ones may send before the busy ones
			go short(l, tunnel(1), &stop, &sent)
		}
		time.Sleep(20 * time.Second)
		for i := range 200 {
			began, call := time.Now(), l.Flow(tunnel(1+i%2))
			for _, bytes := range []int64{500, 3000, 400, First - 3900} {
				call.Sent(bytes)
			}
			if d := time.Since(began); d != 0 {
				t.Fatalf("a handshake waited %v", d)
			}
			time.Sleep(10 * time.Millisecond)
		}
		stop.Store(true)
		l.Set(Limit{})
		time.Sleep(time.Second)
	})
}

// A single new connection beside many busy ones is quick, also when it sends some more than that.
func TestANewCallIsQuick(t *testing.T) {
	for _, c := range []struct{ mbit, uploads int }{{60, 100}, {10, 950}} {
		synctest.Test(t, func(t *testing.T) {
			l := limiter(&bytes.Buffer{}, node(1, home), node(2, home))
			l.Set(Limit{Mbit: c.mbit})
			var stop atomic.Bool
			var sent atomic.Int64
			many(l, c.uploads, &stop, &sent)
			time.Sleep(3 * time.Second)
			onePiece := time.Duration(piece32 * 8000 / c.mbit)
			for _, call := range []struct {
				pieces int
				most   time.Duration
			}{{1, onePiece + time.Millisecond}, {4, 7 * onePiece}} {
				began, f := time.Now(), l.Flow(tunnel(2))
				for range call.pieces {
					f.Sent(piece32)
				}
				if d := time.Since(began); d > call.most {
					t.Errorf("%d uploads at %d Mbit/s: a new call of %d pieces waited %v", c.uploads, c.mbit, call.pieces, d)
				}
				time.Sleep(2 * time.Second)
			}
			stop.Store(true)
			l.Set(Limit{})
			synctest.Wait()
		})
	}
}

// Calls so small that they never wait count all the same: the busy ones make room for them. When the calls alone are more than the line
// carries, the busy ones keep a quarter, and have it all again soon after.
func TestSmallCallsAreMadeUpFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter(&bytes.Buffer{}, node(1, home), node(2, home))
		l.Set(Limit{Mbit: 20})
		var stop, end atomic.Bool
		var busy, calls atomic.Int64
		var every atomic.Int64
		every.Store(int64(10 * time.Millisecond)) // 100 calls a second are 13 Mbit/s
		many(l, 5, &stop, &busy)
		go func() {
			for !end.Load() {
				l.Flow(tunnel(2)).Sent(First)
				calls.Add(First)
				time.Sleep(time.Duration(every.Load()))
			}
		}()
		during := func(d time.Duration) (float64, float64) {
			busy.Store(0)
			calls.Store(0)
			time.Sleep(d)
			return rate(&busy, d), rate(&calls, d)
		}
		time.Sleep(time.Second)
		b, c := during(20 * time.Second)
		between(t, "Mbit/s of all", b+c, 19.7, 20.3)
		between(t, "Mbit/s of the calls", c, 13, 13.2)
		every.Store(int64(2 * time.Millisecond)) // 65 Mbit/s
		time.Sleep(time.Minute)
		b, _ = during(20 * time.Second)
		between(t, "Mbit/s of the busy ones beside too many calls", b, 4.8, 5.3)
		end.Store(true)
		time.Sleep(15 * time.Second) // 16 MiB take 9 s at three quarters of 20 Mbit/s
		b, _ = during(20 * time.Second)
		between(t, "Mbit/s of the busy ones after it", b, 19.7, 20.3)

		// Another limit lets everybody go, in the middle of making up for the calls. It counts them again at once.
		end.Store(false)
		go func() {
			for !end.Load() {
				l.Flow(tunnel(2)).Sent(First)
				calls.Add(First)
				time.Sleep(10 * time.Millisecond)
			}
		}()
		time.Sleep(time.Second + time.Millisecond)
		l.Set(Limit{Mbit: 30})
		b, c = during(20 * time.Second)
		between(t, "Mbit/s of all with another limit", b+c, 29.5, 30.5)
		end.Store(true)
		stop.Store(true)
		l.Set(Limit{})
		time.Sleep(time.Second)
	})
}

// Whatever changes while they wait, the limit, the nodes of a line or the memory, nobody is forgotten, and the limit holds again after it.
func TestNobodyIsForgotten(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		at := []string{home, home, home, home}
		var mu sync.Mutex
		var pressed atomic.Bool
		l := limiter(&bytes.Buffer{})
		l.Pressure = pressed.Load
		l.Nodes = func() (out []Node) {
			mu.Lock()
			defer mu.Unlock()
			for i, a := range at {
				out = append(out, node(i+1, a))
			}
			return out
		}
		l.Set(Limit{Mbit: 60})
		var stop atomic.Bool
		var sent atomic.Int64
		for i := range 100 {
			go short(l, tunnel(1+i%4), &stop, &sent)
			go func() {
				f := used(l, 1+i%4)
				for !stop.Load() {
					f.Sent(piece32)
					sent.Add(piece32)
					time.Sleep(time.Millisecond)
				}
			}()
		}
		for i := range 200 {
			time.Sleep(time.Duration(7+i%13) * time.Millisecond)
			mu.Lock()
			at[i%4] = []string{home, office, ""}[i%3]
			mu.Unlock()
			pressed.Store(i%7 == 0)
			switch i % 5 {
			case 0:
				l.Set(Limit{Mbit: 10 + i})
			case 1:
				l.Set(Limit{})
			case 2:
				l.Set(Limit{Mbit: 30, Until: time.Now().Add(9 * time.Millisecond)})
			default:
				l.look()
			}
		}
		mu.Lock()
		at = []string{home, home, home, home}
		mu.Unlock()
		pressed.Store(false)
		l.Set(Limit{Mbit: 60})
		time.Sleep(5 * time.Second)
		sent.Store(0)
		time.Sleep(10 * time.Second)
		between(t, "Mbit/s after all that", rate(&sent, 10*time.Second), 58, 61)
		stop.Store(true)
		time.Sleep(20 * time.Second) // all end by themselves, else synctest finds them
	})
}

// device is a phone, with its address.
func device(n int, at string) Node {
	d := node(n, at)
	d.Name, d.Addr = fmt.Sprintf("device-%d", n), netip.AddrFrom4([4]byte{100, 99, 0, byte(n)})
	return d
}

// sends has connections of a node or device send all they may, and counts.
func sends(l *Limiter, who Node, connections int, stop *atomic.Bool, sent *atomic.Int64) {
	for range connections {
		f := l.Flow(who.Addr)
		f.sent = Allowance
		go func() {
			for !stop.Load() {
				f.Sent(piece32)
				sent.Add(piece32)
				time.Sleep(time.Millisecond) // one that is not braked must let the clock go on
			}
		}()
	}
}

// A device and the nodes behind its address stay below the limit together, and the nodes have the larger part however many connections the
// device has. A terminal of a node stays quick. Alone, the device has all of it (nodes-55).
func TestADeviceSharesTheLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		phone, n := device(1, home), node(1, home)
		l := limiter(&bytes.Buffer{}, n, phone)
		l.Set(Limit{Mbit: 60})
		var stop atomic.Bool
		var fromPhone, fromNode atomic.Int64
		sends(l, phone, 100, &stop, &fromPhone)
		time.Sleep(10 * time.Second)
		between(t, "Mbit/s of the device alone", float64(fromPhone.Load())*8/1e6/10, 58, 61)

		terminal := used(l, 1)
		time.Sleep(3 * time.Second)
		for range 100 {
			began := time.Now()
			terminal.Sent(200)
			if d := time.Since(began); d > 2*piece32*8000/60 {
				t.Errorf("a key waited %v", d)
			}
			time.Sleep(20 * time.Millisecond)
		}

		sends(l, n, 1, &stop, &fromNode)
		fromPhone.Store(0)
		fromNode.Store(0)
		time.Sleep(20 * time.Second)
		between(t, "Mbit/s of both", float64(fromPhone.Load()+fromNode.Load())*8/1e6/20, 58, 60.5)
		between(t, "Mbit/s of one connection of the node", float64(fromNode.Load())*8/1e6/20, 43, 46)
		stop.Store(true)
		time.Sleep(time.Second)
	})
}

// A device at an address without a node has no limit. When it comes to that of the nodes it is braked, and when it leaves it goes on at once.
func TestADeviceSomewhereElse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		phone, other := device(1, office), device(2, office)
		nodes := []Node{node(1, home), node(2, home), phone, other}
		l := limiter(&bytes.Buffer{})
		l.Nodes = func() []Node { return nodes }
		l.Set(Limit{Mbit: 8})
		quick := func(what string, want bool) {
			t.Helper()
			f := l.Flow(phone.Addr)
			f.sent = Allowance
			began := time.Now()
			f.Sent(1_000_000)
			f.Sent(1_000_000)
			if d := time.Since(began); (d == 0) != want {
				t.Errorf("%s: it waited %v", what, d)
			}
		}
		quick("two devices, and no node", true)
		nodes[2].At = nodes[0].At
		l.look()
		quick("at the nodes", false)
		var gone atomic.Bool
		f := l.Flow(phone.Addr)
		f.sent = Allowance
		go func() { f.Sent(100 << 20); f.Sent(100 << 20); gone.Store(true) }()
		synctest.Wait()
		nodes[2].At = other.At
		l.look()
		if synctest.Wait(); !gone.Load() {
			t.Error("it waits at a line that it has left")
		}
		quick("away again", true)
	})
}

// A device whose address is not known waits at the line with the most nodes, also when that is one node, and shares it with them.
func TestADeviceOfUnknownAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		phone := device(1, "")
		for name, nodes := range map[string][]Node{
			"not in the list":            {node(1, home), node(2, home), node(3, office)},
			"one node":                   {node(1, home)},
			"in the list, but not where": {node(1, home), node(2, home), phone},
			"with an address of Docker":  {node(1, home), node(2, home), device(1, "172.18.0.1")},
		} {
			l := limiter(&bytes.Buffer{}, nodes...)
			l.Set(Limit{Mbit: 60})
			var stop atomic.Bool
			var fromPhone, fromNode atomic.Int64
			sends(l, phone, 20, &stop, &fromPhone)
			time.Sleep(time.Second)
			fromPhone.Store(0)
			sharing := len(nodes) > 1
			if sharing {
				sends(l, nodes[0], 1, &stop, &fromNode)
			}
			for range 10 {
				time.Sleep(time.Second)
				l.look() // each second, as in Run: who waits stays
			}
			all := float64(fromPhone.Load()+fromNode.Load()) * 8 / 1e6 / 10
			between(t, name+": Mbit/s of all", all, 57, 62)
			if sharing {
				between(t, name+": Mbit/s of the node", float64(fromNode.Load())*8/1e6/10, 42, 47)
			}
			stop.Store(true)
			time.Sleep(time.Second)
		}
	})
}

// Short uploads of a device keep to the limit, too, also when its address is not known, and the nodes keep their three quarters beside any
// number of them. A small new call of either is quick meanwhile (nodes-57).
func TestShortUploadsOfADevice(t *testing.T) {
	for name, at := range map[string]string{"at the node": home, "of unknown address": ""} {
		synctest.Test(t, func(t *testing.T) {
			phone, n := device(1, at), node(1, home)
			away := device(2, office)
			l := limiter(&bytes.Buffer{}, n, node(2, home), phone, away)
			l.Set(Limit{Mbit: 60})
			var stop atomic.Bool
			var fromPhone, fromNode atomic.Int64
			during := func(d time.Duration) (float64, float64) {
				fromPhone.Store(0)
				fromNode.Store(0)
				time.Sleep(d)
				return rate(&fromPhone, d), rate(&fromNode, d)
			}
			for range 200 {
				go short(l, phone.Addr, &stop, &fromPhone)
			}
			time.Sleep(10 * time.Second)
			alone, _ := during(20 * time.Second)
			between(t, name+": Mbit/s of the device alone", alone, 58, 61)

			sends(l, n, 1, &stop, &fromNode)
			time.Sleep(3 * time.Second)
			p, b := during(20 * time.Second)
			between(t, name+": Mbit/s of both", p+b, 58, 61)
			between(t, name+": Mbit/s of the node", b, 43, 46)

			const onePiece = time.Duration(piece32 * 8000 / 60)
			call := func(who string, a netip.Addr, pieces int, most time.Duration) {
				t.Helper()
				began, f := time.Now(), l.Flow(a)
				f.Sent(First)
				if d := time.Since(began); d != 0 {
					t.Errorf("%s: the first bytes of %s waited %v", name, who, d)
				}
				for range pieces {
					f.Sent(piece32)
				}
				if d := time.Since(began); d > most {
					t.Errorf("%s: a call of %s waited %v", name, who, d)
				}
			}
			call("the node", n.Addr, 3, 10*onePiece)
			call("the device", phone.Addr, 0, 0)
			call("a device somewhere else", away.Addr, 100, 0)
			stop.Store(true)
			l.Set(Limit{})
			time.Sleep(time.Second)
		})
	}
}

// budget sets 200 busy uploads at 60 Mbit/s and a new connection that uses up what new ones may send before them. waits sends 32 KiB pieces on a
// connection and says how long that took; a piece behind all the uploads waits a round of 200 pieces, 0.87 s.
func budget(t *testing.T, test func(l *Limiter, onePiece time.Duration, waits func(f *Flow, pieces int) time.Duration)) {
	synctest.Test(t, func(t *testing.T) {
		l := limiter(&bytes.Buffer{}, node(1, home), node(2, home))
		l.Set(Limit{Mbit: 60})
		var stop atomic.Bool
		var sent atomic.Int64
		many(l, 200, &stop, &sent)
		time.Sleep(3 * time.Second)
		waits := func(f *Flow, pieces int) time.Duration {
			began := time.Now()
			for range pieces {
				f.Sent(piece32)
			}
			return time.Since(began)
		}
		onePiece := time.Duration(piece32 * 8000 / 60)
		if d := waits(l.Flow(tunnel(2)), Allowance/piece32); d > 15*onePiece {
			t.Errorf("the call that uses up the budget waited %v", d)
		}
		test(l, onePiece, waits)
		stop.Store(true)
		l.Set(Limit{})
		synctest.Wait()
	})
}

// What new connections may send before the busy ones comes back, 128 KiB in each second, however often it was used up (nodes-82).
func TestTheBudgetOfNewCallsComesBack(t *testing.T) {
	budget(t, func(l *Limiter, onePiece time.Duration, waits func(*Flow, int) time.Duration) {
		if d := waits(l.Flow(tunnel(2)), 1); d < 100*onePiece {
			t.Errorf("the budget is used up, and a new call waited only %v", d)
		}
		for i := range 10 {
			time.Sleep(1100 * time.Millisecond)
			if d := waits(l.Flow(tunnel(2)), 4); d > 7*onePiece {
				t.Errorf("new call %d of 128 KiB waited %v", i, d)
			}
		}
	})
}

// A connection that found the budget used up stays with the busy ones, also when there is some again: that is for new ones (nodes-82).
func TestWhoMissedTheBudgetStaysBusy(t *testing.T) {
	budget(t, func(l *Limiter, onePiece time.Duration, waits func(*Flow, int) time.Duration) {
		late := l.Flow(tunnel(2))
		for i := range 4 { // 128 KiB, so it is not old by what it has sent. In each round of the uploads 112 KiB come back
			if d := waits(late, 1); d < 100*onePiece {
				t.Errorf("piece %d of the one that missed the budget waited only %v", i, d)
			}
		}
		if d := waits(l.Flow(tunnel(2)), 4); d > 7*onePiece {
			t.Errorf("there is a budget again, and a new call waited %v", d)
		}
	})
}

// What is still to be made up for stays so when a node leaves the line, and what comes after it is made up for, too (nodes-82).
func TestCallsAreMadeUpForWhenANodeLeaves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nodes := []Node{node(1, home), node(2, home), node(3, home)}
		l := limiter(&bytes.Buffer{})
		l.Nodes = func() []Node { return nodes }
		l.Set(Limit{Mbit: 60})
		var stop atomic.Bool
		var busy, calls atomic.Int64
		many(l, 5, &stop, &busy)
		call := func() {
			l.Flow(tunnel(2)).Sent(First)
			calls.Add(First)
		}
		go func() {
			for !stop.Load() {
				call()
				time.Sleep(First * 8000 / 40) // 40 Mbit/s
			}
		}()
		all := func() float64 {
			time.Sleep(5 * time.Second)
			busy.Store(0)
			calls.Store(0)
			time.Sleep(20 * time.Second)
			return rate(&busy, 20*time.Second) + rate(&calls, 20*time.Second)
		}
		between(t, "Mbit/s of all", all(), 59, 61)
		for range 100 { // at once, so that there is certainly something to make up for when the node leaves
			call()
		}
		nodes[2] = node(3, office)
		l.look()
		between(t, "Mbit/s of all when a node has left", all(), 59, 61)
		stop.Store(true)
		l.Set(Limit{})
		time.Sleep(time.Second)
	})
}

// The log counts what a connection sends without a wait, too, for its node and in the sum (nodes-82).
func TestTheLogCountsTheFirstBytes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		l := limiter(&log, node(1, home), node(2, home))
		l.Set(Limit{Mbit: 20})
		var stop atomic.Bool
		var busy atomic.Int64
		many(l, 5, &stop, &busy)
		go func() {
			for !stop.Load() {
				l.Flow(tunnel(2)).Sent(First)
				time.Sleep(10 * time.Millisecond) // 13.1 Mbit/s
			}
		}()
		time.Sleep(Every)
		l.Report(Every)
		log.Reset()
		time.Sleep(Every)
		l.Report(Every)
		if !regexp.MustCompile(`sentMbit=(19\.[5-9]|20|20\.[1-5]) nodesMbit="node-1 (6\.[5-9]|7\.[0-3]), node-2 13\.[0-2]"`).MatchString(log.String()) {
			t.Errorf("the first bytes are not in\n%s", log.String())
		}
		stop.Store(true)
		l.Set(Limit{})
		time.Sleep(time.Second)
	})
}

// The small calls of a device are made up for by the devices: a busy node beside them keeps its three quarters (nodes-82).
func TestSmallCallsOfADevice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		phone := device(1, home)
		l := limiter(&bytes.Buffer{}, node(1, home), phone)
		l.Set(Limit{Mbit: 60})
		var stop atomic.Bool
		var busy atomic.Int64
		many(l, 5, &stop, &busy)
		go func() {
			for !stop.Load() {
				l.Flow(phone.Addr).Sent(First)
				time.Sleep(2 * time.Millisecond) // 65 Mbit/s
			}
		}()
		time.Sleep(5 * time.Second)
		busy.Store(0)
		time.Sleep(20 * time.Second)
		between(t, "Mbit/s of the node", rate(&busy, 20*time.Second), 44, 46)
		stop.Store(true)
		l.Set(Limit{})
		time.Sleep(time.Second)
	})
}
