package uses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// All of these run in the time of testing/synctest: ten minutes take none.

var (
	apps   = netip.MustParsePrefix("10.231.0.0/20")
	vip    = netip.MustParseAddrPort("10.231.7.33:443")
	sharer = control.Node{ID: "sharer", Name: "platform", Addr: netip.MustParseAddr("100.97.0.1"), Key: "key one"}
)

// world is a machine, and what is around it.
type world struct {
	t   *testing.T
	dir string
	u   *Uses

	mu       sync.Mutex
	routed   bool
	told     bool // that routes are about to be made
	changes  int  // of the routes
	tunnel   bool // the way through the nodes' network leads to the services
	old      bool // the old VPN does
	path     bool // to the sharing node
	inside   bool // the control service is in the shared network
	service  *control.List
	hangs    int // from this question on there is no answer at all
	asked    int
	obstacle error
	stuck    bool   // routes cannot be taken away
	before   func() // is called before a route changes
	other    bool   // another route wins
	open     string // the key with which devices are let in
}

func (w *world) set(f func()) { w.mu.Lock(); defer w.mu.Unlock(); f() }
func (w *world) count(n *int) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return *n
}
func (w *world) isRouted() (is bool) { w.set(func() { is = w.routed }); return is }

func (w *world) Obstacle(netip.Prefix) error { w.mu.Lock(); defer w.mu.Unlock(); return w.obstacle }
func (w *world) Add(p netip.Prefix) error {
	w.set(func() {
		if !w.told {
			w.t.Error("nobody was told of the routes")
		}
	})
	return w.change(p, true)
}
func (w *world) Remove(p netip.Prefix) error {
	w.set(func() { w.told = false })
	return w.change(p, false)
}
func (w *world) change(p netip.Prefix, on bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if p != apps {
		w.t.Errorf("a route to %s", p)
	}
	if !on && w.stuck {
		return errors.New("the kernel does not want to")
	}
	if w.routed != on {
		if w.before != nil {
			w.before()
		}
		w.routed = on
		w.changes++
	}
	return nil
}
func (w *world) Reserve(netip.Prefix) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.old {
		return "qits0"
	}
	return ""
}
func (w *world) Connect(ctx context.Context, by string, at netip.AddrPort) error {
	if at != vip {
		w.t.Errorf("a connection to %s", at)
	}
	w.mu.Lock()
	ok, other := by == Tunnel && w.tunnel || by == Routed && w.routed && w.tunnel || by == "qits0" && w.old, by == Routed && (!w.routed || w.other)
	w.mu.Unlock()
	if other {
		return ErrOtherWay
	}
	if ok {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (w *world) ask(ctx context.Context, inside bool) (*control.List, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked++
	if w.hangs > 0 && w.asked >= w.hangs {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if inside != w.inside {
		w.t.Error("asked by the wrong way")
	}
	if w.service == nil || inside && !(w.routed && w.tunnel) {
		return nil, errors.New("no answer")
	}
	return w.service, nil
}

func list(uses ...control.Use) *control.List {
	return &control.List{Self: control.Self{Node: control.Node{ID: "me", Addr: netip.MustParseAddr("100.97.0.2")}, Uses: uses},
		Peers: []control.Peer{{Node: sharer, Shares: []control.Share{{Subnet: apps, Check: vip}}}}}
}

func trying(id string) *control.List {
	return list(control.Use{Subnet: apps, ID: id, Time: 10 * time.Minute})
}
func using(id string) *control.List {
	return list(control.Use{Subnet: apps, ID: id, Time: 10 * time.Minute, On: true})
}

func in(t *testing.T, f func(w *world)) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		w := &world{t: t, dir: dir, tunnel: true, old: true, path: true, inside: true}
		f(w)
		if w.u != nil {
			w.u.Close()
			if w.isRouted() && !w.stuck {
				t.Error("a route is left behind")
			}
		}
	})
}

// start is a start of the agent, with the saved list.
func (w *world) start(l *control.List) {
	w.u = Start(Options{
		Dir: w.dir, Machine: w, Log: slog.New(slog.DiscardHandler), Now: time.Now, Ask: w.ask, Changed: func() {},
		Routes:  func() { w.set(func() { w.told = true }) },
		Reaches: func(netip.Addr) bool { w.mu.Lock(); defer w.mu.Unlock(); return w.path },
		Check:   func() netip.AddrPort { return vip },
		Open: func(p netip.Prefix, key string) {
			w.set(func() {
				if w.open = key; key != "" && (p != apps || !w.routed) {
					w.t.Errorf("%s is open for devices, routed %v", p, w.routed)
				}
			})
		},
		Inside: func(context.Context, netip.Prefix) (bool, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.inside, nil
		},
	}, l)
}

// crash ends the agent: its device and its routes go, and only the files stay.
func (w *world) crash() {
	w.u.Close()
	w.set(func() { w.routed = false })
}

func (w *world) after(d time.Duration, state string, routed bool) {
	w.t.Helper()
	time.Sleep(d)
	synctest.Wait()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.u.Routed() != routed && !w.stuck {
		w.t.Errorf("routed is %v", !routed)
	}
	if open := state == control.UseOn && routed; (w.open != "") != open { // in every state of all these tests
		w.t.Errorf("%s, routed %v: open for devices with the key %q", state, routed, w.open)
	}
	got := w.u.Report()
	if len(got) != 1 || got[0].State != state || w.routed != routed {
		problem := ""
		if len(got) == 1 && got[0].Problem != nil {
			problem = *got[0].Problem
		}
		w.t.Fatalf("%+v (%s), routed %v; want %s, %v", got, problem, w.routed, state, routed)
	}
}

// confirmed brings a node to the use of the network.
func (w *world) confirmed() {
	w.t.Helper()
	w.set(func() { w.service = trying("one") })
	w.start(list())
	w.u.Apply(trying("one"))
	w.after(3*time.Second, control.UsePassed, true)
	w.set(func() { w.service = using("one") })
	w.after(6*time.Second, control.UseOn, true)
}

func TestATrialThatIsConfirmed(t *testing.T) {
	in(t, func(w *world) {
		w.confirmed()
		w.u.Apply(using("one"))
		w.after(24*time.Hour, control.UseOn, true)
		if w.count(&w.changes) != 1 {
			t.Errorf("%d changes of the routes", w.count(&w.changes))
		}
		w.u.Apply(list()) // off
		time.Sleep(time.Second)
		if w.isRouted() || len(w.u.Report()) != 0 {
			t.Error("off changes nothing")
		}
		w.u.Apply(using("one")) // as when the service was away with an older release
		w.after(3*time.Second, control.UseOn, true)
	})
}

func TestATrialEndsByItself(t *testing.T) {
	in(t, func(w *world) {
		w.service = trying("one")
		w.start(list())
		w.u.Apply(trying("one"))
		w.after(9*time.Minute+58*time.Second, control.UsePassed, true)
		w.after(3*time.Second, control.UseExpired, false)
		w.set(func() { w.service = using("one") }) // too late
		w.u.Apply(using("one"))
		w.after(time.Hour, control.UseExpired, false)
		w.u.Apply(trying("two")) // an admin tries again
		w.after(3*time.Second, control.UsePassed, true)
	})
}

func TestATrialThatFails(t *testing.T) {
	for name, c := range map[string]struct {
		set   func(w *world)
		after time.Duration
	}{
		"the tunnel leads nowhere":   {func(w *world) { w.tunnel = false }, 27 * time.Second},
		"the service is not reached": {func(w *world) { w.service = nil }, 27 * time.Second},
		"another route wins":         {func(w *world) { w.other = true }, 27 * time.Second},
		"the machine uses it itself": {func(w *world) { w.obstacle = errors.New("a LAN") }, time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			in(t, func(w *world) {
				w.service = trying("one")
				c.set(w)
				w.start(list())
				w.u.Apply(trying("one"))
				w.after(c.after, control.UseFailed, false)
				w.set(func() { w.tunnel, w.other, w.obstacle, w.service = true, false, nil, using("one") })
				w.u.Apply(using("one")) // whatever comes later, it has failed
				w.after(20*time.Minute, control.UseFailed, false)
				w.crash()
				w.start(using("one"))
				w.after(20*time.Minute, control.UseFailed, false)
			})
		})
	}
	t.Run("it says what was wrong, and not that the time was over", func(t *testing.T) {
		in(t, func(w *world) {
			w.hangs = 3
			w.start(list())
			w.u.Apply(trying("one"))
			w.after(27*time.Second, control.UseFailed, false)
			if p := *w.u.Report()[0].Problem; !strings.Contains(p, "over the new way: no answer") {
				t.Error(p)
			}
		})
	})
	t.Run("nothing to test with", func(t *testing.T) {
		in(t, func(w *world) {
			w.start(list())
			l := trying("one")
			l.Peers[0].Shares[0].Check = netip.AddrPort{}
			w.u.Apply(l)
			w.after(time.Second, control.UseFailed, false)
			if w.count(&w.changes) != 0 {
				t.Error("a route was made")
			}
		})
	})
	t.Run("no way to the other node", func(t *testing.T) {
		in(t, func(w *world) {
			w.path = false
			w.start(list())
			w.u.Apply(trying("one"))
			w.after(9*time.Minute, control.UseWaiting, false)
			w.after(2*time.Minute, control.UseExpired, false)
		})
	})
	t.Run("a tunnel is called in there", func(t *testing.T) {
		in(t, func(w *world) {
			w.start(list())
			l := trying("one")
			l.Peers[0].Endpoints = []control.Endpoint{{AddrPort: netip.MustParseAddrPort("10.231.9.9:27812")}}
			w.u.Apply(l)
			w.after(time.Second, control.UseFailed, false)
			if w.count(&w.changes) != 0 {
				t.Error("a route was made")
			}
		})
	})
}

// B3: only an answer that came over the new way confirms. The agent saves a list before it applies it, so one with `on` can be on
// the disk although nobody ever got an answer by that way.
func TestAListFromTheDiskConfirmsNothing(t *testing.T) {
	in(t, func(w *world) {
		w.service = trying("one")
		w.start(list())
		w.u.Apply(trying("one"))
		w.after(3*time.Second, control.UsePassed, true)
		w.set(func() { w.service = nil }) // the new way breaks now, and `on` comes over another one
		w.u.Apply(using("one"))
		w.after(time.Minute, control.UsePassed, true)
		w.crash()
		w.start(using("one"))
		w.after(time.Minute, control.UseExpired, false)
		if w.count(&w.changes) != 2 {
			t.Errorf("%d changes of the routes: the saved list made one", w.count(&w.changes))
		}
	})
	in(t, func(w *world) { // and when it stays so, the trial ends as any other
		w.service = trying("one")
		w.start(list())
		w.u.Apply(trying("one"))
		w.after(3*time.Second, control.UsePassed, true)
		w.set(func() { w.service = nil })
		w.u.Apply(using("one"))
		w.after(10*time.Minute, control.UseExpired, false)
	})
}

func TestAStartDuringATrialEndsIt(t *testing.T) {
	in(t, func(w *world) {
		w.service = trying("one")
		w.start(list())
		w.u.Apply(trying("one"))
		w.after(3*time.Second, control.UsePassed, true)
		w.crash()
		w.start(trying("one"))
		w.after(time.Minute, control.UseExpired, false)
		w.u.Apply(trying("one"))
		w.after(time.Minute, control.UseExpired, false)
	})
}

func TestUnknownAndDamaged(t *testing.T) {
	in(t, func(w *world) { // a machine that joined in the place of another
		w.service = using("one")
		w.start(list())
		w.u.Apply(using("one"))
		w.after(time.Minute, control.UseExpired, false)
	})
	in(t, func(w *world) {
		w.confirmed()
		w.crash()
		if err := os.WriteFile(File(w.dir), []byte(`{"version":1,"uses":`), 0o600); err != nil {
			t.Fatal(err)
		}
		w.start(using("one"))
		w.after(time.Minute, control.UseExpired, false)
	})
	in(t, func(w *world) { // it was lost, and the service still names the trial
		w.start(trying("one"))
		w.u.Apply(trying("one"))
		w.after(time.Minute, control.UseExpired, false)
	})
}

// Whatever happens, the file knows of a change before the routes have it.
func TestTheFileIsFirst(t *testing.T) {
	in(t, func(w *world) {
		w.before = func() {
			if all, err := load(w.dir); err != nil || !w.routed && all["one"].State != trial {
				t.Errorf("%v, %+v", err, all)
			}
		}
		w.confirmed()
		if all, _ := load(w.dir); all["one"].State != control.UseOn || all["one"].Key != "key one" {
			t.Errorf("%+v", all)
		}
		w.set(func() { w.before = nil })
	})
	in(t, func(w *world) { // no file, no route
		w.start(list())
		if err := os.Mkdir(File(w.dir)+".tmp", 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(File(w.dir)+".tmp/x", nil, 0o600) // nothing can replace it
		w.u.Apply(trying("one"))
		w.after(time.Minute, control.UseFailed, false)
		if w.count(&w.changes) != 0 {
			t.Error("a route was made")
		}
	})
}

// After a start nobody is asked first: the control service may be behind this very route.
func TestAStartWithoutTheService(t *testing.T) {
	in(t, func(w *world) {
		w.confirmed()
		w.crash()
		w.set(func() { w.service, w.path, w.tunnel, w.old = nil, false, false, false })
		asked := w.count(&w.asked)
		w.start(using("one"))
		w.after(time.Hour, control.UseWaiting, false)
		w.set(func() { w.path = true })
		w.after(2*time.Second, control.UseOn, true)
		if w.count(&w.asked) != asked {
			t.Error("the service was asked")
		}
	})
}

// What has changed at the machine since counts, too.
func TestAStartWithSomethingInTheWay(t *testing.T) {
	in(t, func(w *world) {
		w.confirmed()
		w.crash()
		w.set(func() { w.obstacle = errors.New("a LAN with the same addresses") })
		w.start(using("one"))
		w.after(time.Hour, control.UseWaiting, false)
		w.set(func() { w.obstacle = nil })
		w.after(time.Minute, control.UseOn, true)
	})
}

// B1: the routes go only when another way works and this one does not.
func TestTheRoutesGoOnlyForAnotherWay(t *testing.T) {
	in(t, func(w *world) {
		w.confirmed()
		w.set(func() { w.tunnel, w.old = false, false }) // the platform is down
		w.after(3*time.Hour, control.UseOn, true)
		if w.count(&w.changes) != 1 {
			t.Errorf("%d changes of the routes", w.count(&w.changes))
		}
		w.set(func() { w.old = true })
		w.after(time.Minute, control.UseWithdrawn, false)
		w.after(time.Hour, control.UseWithdrawn, false)
		w.set(func() { w.tunnel = true })
		w.after(3*time.Minute, control.UseOn, true)
	})
	in(t, func(w *world) { // one failure is none
		w.confirmed()
		for range 20 {
			w.set(func() { w.tunnel = false })
			time.Sleep(50 * time.Second)
			w.set(func() { w.tunnel = true })
			w.after(40*time.Second, control.UseOn, true)
		}
	})
	in(t, func(w *world) { // the other way goes, and with it the reason to stay away
		w.confirmed()
		w.set(func() { w.tunnel = false })
		w.after(3*time.Minute, control.UseWithdrawn, false)
		w.set(func() { w.old = false })
		w.after(3*time.Minute, control.UseOn, true)
	})
	in(t, func(w *world) { // nobody knows a service: nothing is known of the way either
		w.confirmed()
		l := using("one")
		l.Peers[0].Shares[0].Check = netip.AddrPort{}
		w.u.Apply(l)
		w.set(func() { w.tunnel = false })
		w.after(time.Hour, control.UseOn, true)
	})
}

// An outage of a minute was over before the use said anything: programs were cut off, and it was on without a problem.
func TestAShortOutageIsSaid(t *testing.T) {
	in(t, func(w *world) {
		w.confirmed()
		problem := func(want bool) {
			t.Helper()
			if got := w.u.Report()[0].Problem; (got != nil) != want {
				t.Errorf("a problem is said: %v", got != nil)
			}
		}
		for range 20 { // at every place between two tests
			w.set(func() { w.tunnel = false })
			w.after(36*time.Second, control.UseOn, true)
			problem(true)
			w.after(14*time.Second, control.UseOn, true) // the old VPN works, and the routes stay all the same
			w.set(func() { w.tunnel = true })
			w.after(11*time.Second, control.UseOn, true) // one good test, and it is said until the next
			problem(true)
			w.after(30*time.Second, control.UseOn, true)
			problem(false)
			time.Sleep(7 * time.Second)
		}
		if n := w.count(&w.changes); n != 1 {
			t.Errorf("%d changes of the routes", n)
		}
	})
}

// On a line that loses every second connection each test would else be news, and each news a report.
func TestALossyLineIsOneNews(t *testing.T) {
	in(t, func(w *world) {
		w.confirmed()
		news := 0
		w.u.o.Changed = func() { w.set(func() { news++ }) }
		for range 20 {
			w.set(func() { w.tunnel = false })
			time.Sleep(36 * time.Second) // one has failed at least
			w.set(func() { w.tunnel = true })
			time.Sleep(11 * time.Second) // one was good, and no more
		}
		if n := w.count(&news); n != 1 {
			t.Errorf("%d reports", n)
		}
		w.after(time.Minute, control.UseOn, true)
		if n := w.count(&news); n != 2 || w.u.Report()[0].Problem != nil || w.count(&w.changes) != 1 {
			t.Errorf("%d reports, %d changes of the routes", n, w.count(&w.changes))
		}
	})
}

// Each change of the routes ends connections, so a way that comes and goes is changed less and less.
func TestAWayThatComesAndGoes(t *testing.T) {
	in(t, func(w *world) {
		w.confirmed()
		for range 24 * 12 { // a day
			w.set(func() { w.tunnel = !w.tunnel })
			time.Sleep(5 * time.Minute)
		}
		synctest.Wait()
		if w.count(&w.changes) > 24*7 { // without Hold it would be every one of the 288
			t.Errorf("%d changes in a day", w.count(&w.changes))
		}
	})
}

// The network of another machine is no reason to send it this one's traffic, until a service was reached there.
func TestAnotherMachineShares(t *testing.T) {
	in(t, func(w *world) {
		w.confirmed()
		l := using("one")
		l.Peers[0].Key = "key two"
		w.set(func() { w.tunnel = false })
		w.u.Apply(l)
		w.after(2*time.Second, control.UseWaiting, false)
		w.after(time.Hour, control.UseWaiting, false)
		w.crash()
		w.start(l)
		w.after(time.Hour, control.UseWaiting, false)
		w.set(func() { w.tunnel = true })
		w.after(3*time.Minute, control.UseOn, true)
		w.crash()
		w.set(func() { w.tunnel = false })
		w.start(l)
		w.after(2*time.Second, control.UseOn, true) // now it is known
	})
	in(t, func(w *world) {
		w.service = trying("one")
		w.start(list())
		w.u.Apply(trying("one"))
		w.after(3*time.Second, control.UsePassed, true)
		l := trying("one")
		l.Peers[0].Key = "key two"
		w.u.Apply(l)
		w.after(6*time.Second, control.UseFailed, false)
	})
}

// `nodes-agent use off` holds until an admin tries again.
func TestOffAtTheMachine(t *testing.T) {
	in(t, func(w *world) {
		w.confirmed()
		w.crash()
		if n, err := Off(w.dir, using("one").Self.Uses, time.Now()); n != 1 || err != nil {
			t.Error(n, err)
		}
		if n, err := Off(w.dir, using("one").Self.Uses, time.Now()); n != 0 || err != nil {
			t.Error(n, err)
		}
		w.start(using("one"))
		w.after(time.Hour, control.UseStopped, false)
		w.u.Apply(using("one"))
		w.after(time.Hour, control.UseStopped, false)
		if p := w.u.Report()[0].Problem; p == nil || !strings.Contains(*p, "use off") {
			t.Error(p)
		}
		w.set(func() { w.service = trying("two") })
		w.u.Apply(trying("two"))
		w.after(3*time.Second, control.UsePassed, true)
	})
	dir := t.TempDir() // one that the file does not know, and a damaged file
	_ = os.WriteFile(File(dir), []byte("{"), 0o600)
	if n, err := Off(dir, using("one").Self.Uses, time.Now()); n != 1 || err != nil {
		t.Error(n, err)
	}
}

// As in T2 of nodes-15: one is switched off during its trial, one while it is on. Neither counts as in use later.
func TestTheEndOfAUseIsWrittenDown(t *testing.T) {
	in(t, func(w *world) {
		w.service = trying("one")
		w.start(list())
		w.u.Apply(trying("one"))
		w.after(3*time.Second, control.UsePassed, true)
		w.u.Apply(list())
		time.Sleep(time.Second)
		w.set(func() { w.service = using("two") })
		w.u.Apply(trying("two"))
		w.after(8*time.Second, control.UseOn, true)
		w.u.Apply(list())
		time.Sleep(time.Second)
		all, err := load(w.dir)
		if err != nil || len(all) != 2 || all["one"].inUse() || all["two"].inUse() || w.isRouted() {
			t.Errorf("%+v, %v, routed %v", all, err, w.isRouted())
		}
		// `use off` also holds for one that the list has again later.
		w.crash()
		if n, err := Off(w.dir, nil, time.Now()); n != 0 || err != nil {
			t.Error(n, err)
		}
		w.start(using("two"))
		w.after(time.Hour, control.UseStopped, false)
	})
	in(t, func(w *world) { // it is gone from the list while its trial is confirmed, or only begins
		w.start(list())
		ctx, stop := context.WithCancel(context.Background())
		stop()
		if err := w.u.note(ctx, "one", kept{Subnet: apps, State: control.UseOn}); err == nil || len(w.u.kept) > 0 {
			t.Error("it is in use after its end", err)
		}
	})
}

// What an older agent has left in the file: `use off` does not count it, and the next list ends it. A list from the disk ends nothing.
func TestLeftovers(t *testing.T) {
	in(t, func(w *world) {
		leave := func() {
			if err := save(w.dir, map[string]kept{"one": {Subnet: apps, State: trial}, "two": {Subnet: apps, State: control.UseOn, Key: "key one"}}); err != nil {
				t.Fatal(err)
			}
		}
		leave()
		if n, err := Off(w.dir, nil, time.Now()); n != 0 || err != nil {
			t.Error(n, err)
		}
		leave()
		if n, err := Off(w.dir, using("two").Self.Uses, time.Now()); n != 1 || err != nil {
			t.Error(n, err)
		}
		leave()
		w.start(list())
		if all, _ := load(w.dir); !all["one"].inUse() || !all["two"].inUse() {
			t.Errorf("a list from the disk ended them: %+v", all)
		}
		w.u.Apply(using("two"))
		w.after(3*time.Second, control.UseOn, true)
		if all, _ := load(w.dir); all["one"].inUse() || !all["two"].inUse() {
			t.Errorf("%+v", all)
		}
		w.crash()
		w.start(using("two"))
		w.after(3*time.Second, control.UseOn, true)
	})
}

// unlisted brings a node to a use that was on and has left the list.
func (w *world) unlisted() {
	w.t.Helper()
	w.confirmed()
	w.u.Apply(list())
	time.Sleep(time.Second)
	if all, _ := load(w.dir); !all["one"].Unlisted || w.isRouted() {
		w.t.Fatalf("%+v, routed %v", all, w.isRouted())
	}
}

// The agent before the field `unlisted`, put back after an update: it takes State for what it was, and reports each other one as it is.
func TestAnOlderAgentReadsTheFile(t *testing.T) {
	in(t, func(w *world) {
		w.set(func() { w.service = trying("zero") })
		w.start(list())
		w.u.Apply(trying("zero"))
		w.after(3*time.Second, control.UsePassed, true)
		w.u.Apply(list())
		w.crash()
		w.unlisted()
		raw, err := os.ReadFile(File(w.dir))
		if err != nil {
			t.Fatal(err)
		}
		var old struct {
			Version int
			Uses    map[string]struct {
				Subnet netip.Prefix
				State  string
				Key    string
			}
		}
		if err := json.Unmarshal(raw, &old); err != nil || old.Version != 1 || len(old.Uses) != 2 {
			t.Fatal(string(raw), err)
		}
		if one := old.Uses["one"]; one.State != "on" || one.Key != "key one" || one.Subnet != apps {
			t.Errorf("it does not go on with it, and its `use off` does not end it: %+v", one)
		}
		if zero := old.Uses["zero"]; zero.State != "stopped" {
			t.Errorf("%+v", zero)
		}
	})
}

// The contract has no word for it but this one.
func TestATrialOfWhatWasOn(t *testing.T) {
	in(t, func(w *world) {
		w.unlisted()
		w.u.Apply(trying("one"))
		w.after(time.Minute, control.UseExpired, false)
		w.u.Apply(using("one"))
		w.after(3*time.Second, control.UseOn, true)
	})
}

// The list on the disk may be older than the end of the use.
func TestOnlyTheServiceTakesAUseUpAgain(t *testing.T) {
	in(t, func(w *world) {
		w.unlisted()
		w.crash()
		w.set(func() { w.service, w.inside = nil, false }) // it is asked as always, not by the routes that are not there
		w.start(using("one"))
		w.after(time.Hour, control.UseWaiting, false)
		w.set(func() { w.service = list() })
		w.after(time.Hour, control.UseWaiting, false)
		if all, _ := load(w.dir); !all["one"].Unlisted {
			t.Errorf("%+v", all)
		}
		w.set(func() { w.service = using("one") }) // the very list that is on the disk, so no new one comes
		w.after(time.Minute, control.UseOn, true)
		if all, _ := load(w.dir); !all["one"].inUse() || all["one"].Key != "key one" {
			t.Errorf("%+v", all)
		}
	})
}

// Old trials are forgotten, and never one that is on.
func TestWhatIsForgotten(t *testing.T) {
	dir, all, day := t.TempDir(), map[string]kept{}, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	all["the first"] = kept{Subnet: apps, State: control.UseOn, At: day}
	for i := range maxKept + 10 {
		all[fmt.Sprint(i)] = kept{Subnet: apps, State: control.UseExpired, At: day.Add(time.Duration(i+1) * time.Hour)}
	}
	if err := save(dir, all); err != nil {
		t.Fatal(err)
	}
	got, err := load(dir)
	if err != nil || len(got) != maxKept || got["the first"].State != control.UseOn {
		t.Errorf("%d left, %+v, %v", len(got), got["the first"], err)
	}
	if _, old := got["10"]; old {
		t.Error("the oldest is there")
	}
	if _, last := got[fmt.Sprint(maxKept+9)]; !last {
		t.Error("the last one is gone")
	}
}

// B2: routes that stay longer than they may are a reason to end the process.
func TestARouteThatStays(t *testing.T) {
	in(t, func(w *world) {
		w.service = trying("one")
		w.start(list())
		w.u.Apply(trying("one"))
		w.after(9*time.Minute, control.UsePassed, true)
		if w.u.Overdue() {
			t.Error("during the trial")
		}
		w.set(func() { w.stuck = true })
		time.Sleep(2 * time.Minute)
		if !w.u.Overdue() || !w.u.Routed() {
			t.Error("the routes of an ended trial are nothing to worry about")
		}
	})
	in(t, func(w *world) { // a clock of trials that stands still
		w.confirmed()
		time.Sleep(24 * time.Hour)
		if w.u.Overdue() {
			t.Error("a use that is on")
		}
		w.u.due(apps, time.Now())
		time.Sleep(11 * time.Second)
		w.u.mu.Lock() // as while the file is written, on a disk that hangs
		if !w.u.Overdue() {
			t.Error("a trial whose end nobody noticed")
		}
		w.u.mu.Unlock()
		w.u.due(apps, time.Time{})
	})
}

// The devices of people come in only for a use that is on, by the machine with which it was tried, and with the routes. `after` looks each time.
func TestDevicesFollowTheUse(t *testing.T) {
	key := func(w *world, want string) {
		t.Helper()
		synctest.Wait()
		w.set(func() {
			if w.open != want {
				t.Errorf("open with the key %q, not %q", w.open, want)
			}
		})
	}
	in(t, func(w *world) {
		w.service = trying("one")
		w.start(list())
		w.u.Apply(trying("one"))
		w.after(3*time.Second, control.UsePassed, true) // the machine has routes, and devices do not come in
		key(w, "")
		w.after(10*time.Minute, control.UseExpired, false)
		w.set(func() { w.service = trying("two") })
		w.u.Apply(trying("two"))
		w.after(3*time.Second, control.UsePassed, true)
		w.set(func() { w.service = using("two") })
		w.after(6*time.Second, control.UseOn, true)
		key(w, "key one")
		w.set(func() { w.tunnel = false })
		w.after(3*time.Minute, control.UseWithdrawn, false)
		w.set(func() { w.tunnel = true })
		w.after(3*time.Minute, control.UseOn, true)
		key(w, "key one")

		w.crash()
		key(w, "")
		w.set(func() { w.path = false })
		w.start(using("two"))
		w.after(time.Hour, control.UseWaiting, false)
		w.set(func() { w.path = true })
		w.after(2*time.Second, control.UseOn, true)

		l := using("two") // another machine shares it
		l.Peers[0].Key = "key two"
		w.set(func() { w.tunnel = false })
		w.u.Apply(l)
		w.after(2*time.Second, control.UseWaiting, false)
		key(w, "")
		w.set(func() { w.tunnel = true })
		w.after(3*time.Minute, control.UseOn, true)
		key(w, "key two")
		w.u.Apply(list()) // off
		time.Sleep(time.Second)
		key(w, "")
	})
	in(t, func(w *world) { // the kernel keeps the routes: devices are out all the same
		w.confirmed()
		w.set(func() { w.stuck = true })
		w.u.Apply(list())
		time.Sleep(time.Second)
		key(w, "")
	})
	in(t, func(w *world) { // `use off` at the machine
		w.confirmed()
		w.crash()
		if _, err := Off(w.dir, using("one").Self.Uses, time.Now()); err != nil {
			t.Fatal(err)
		}
		w.start(using("one"))
		w.after(time.Hour, control.UseStopped, false)
	})
}

// The next trial begins after the routes of the last one are gone, and a use beside the control service asks as always.
func TestOneAfterTheOther(t *testing.T) {
	in(t, func(w *world) {
		w.inside = false
		w.service = trying("one")
		w.start(list())
		w.u.Apply(trying("one"))
		w.after(3*time.Second, control.UsePassed, true)
		w.set(func() { w.service = using("two") })
		w.u.Apply(trying("two"))
		w.after(2*time.Second, control.UsePassed, true)
		if w.count(&w.changes) != 3 {
			t.Errorf("%d changes", w.count(&w.changes))
		}
		w.after(6*time.Second, control.UseOn, true)
	})
}
