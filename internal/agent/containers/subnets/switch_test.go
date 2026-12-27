package subnets

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

func running(r control.ReportedSubnets) bool {
	return r.NewSwarm != nil && r.NewSwarm.State == control.SwarmRunning
}

func TestANewSwarm(t *testing.T) {
	w := newWorld(t)
	w.until("the first look", read)
	hold := make(chan struct{})
	w.d.FailInit(enginetest.InitFault{Hold: hold})
	w.want(first)
	w.until("it is reported while Docker works", running)
	if raw, _ := os.ReadFile(filepath.Join(w.dir, "swarm.state")); !strings.Contains(string(raw), first) {
		t.Errorf("Docker was asked before the note was there: %s", raw)
	}
	close(hold)
	w.ended(first, control.SwarmDone)
	r := w.report()
	if *r.SwarmState != "active" || !reflect.DeepEqual(r.SwarmRange, &control.ReportedRange{Subnets: []string{"172.16.0.0/20"}, NetworkSize: 24}) || w.count(&w.swarmed) != 1 {
		t.Errorf("%+v, %d", r, w.count(&w.swarmed))
	}
	// The whole request: a ForceNewCluster in it would be the end of a swarm.
	if got := w.d.Inits(); len(got) != 1 || string(got[0]) != `{"ListenAddr":"127.0.0.1:2377","AdvertiseAddr":"127.0.0.1","DefaultAddrPool":["172.16.0.0/20"],"SubnetSize":24}` {
		t.Errorf("%s", got)
	}
	// Whatever is said again, it is not done again: also not when the swarm is gone.
	w.d.SetSwarm("none")
	w.want(first)
	w.quiet()
	w.restart()
	w.want(first)
	w.quiet()
	w.inits(1)
	w.ended(first, control.SwarmDone)
	for _, want := range []string{"a new swarm is made", "the new swarm is there"} {
		if strings.Count(w.log.String(), want) != 1 {
			t.Errorf("%q in %s", want, w.log.String())
		}
	}

	// Another id is another try, and the one that is reported.
	w.want(second)
	w.ended(second, control.SwarmDone)
	w.want(first)
	w.quiet()
	w.inits(2)
	w.ended(second, control.SwarmDone)
}

// Nothing is asked of Docker, and the id is used up.
func TestARefusedSwarm(t *testing.T) {
	network := func(spec engine.NetworkSpec) func(*world) {
		return func(w *world) {
			if _, err := engine.New(w.d.Socket).CreateNetwork(w.t.Context(), spec); err != nil {
				w.t.Fatal(err)
			}
		}
	}
	for name, c := range map[string]struct {
		do   func(w *world)
		want string
	}{
		"a manager":                {func(w *world) { w.d.SetSwarm("manager") }, "part of a swarm already"},
		"a worker":                 {func(w *world) { w.d.SetSwarm("worker") }, "part of a swarm already"},
		"a swarm that is pending":  {func(w *world) { w.d.SetSwarmState("pending", "") }, `"pending"`},
		"a swarm with an error":    {func(w *world) { w.d.SetSwarmState("error", "certificates have expired") }, "certificates have expired"},
		"a swarm that is locked":   {func(w *world) { w.d.SetSwarmState("locked", "") }, `"locked"`},
		"a network of Docker":      {network(engine.NetworkSpec{Name: "shop", Subnet: "172.16.8.0/24"}), "172.16.0.0/20 overlaps 172.16.8.0/24, the network shop of Docker"},
		"a wider one":              {network(engine.NetworkSpec{Name: "shop", Subnet: "172.16.0.0/12"}), "172.16.0.0/12"},
		"a network of the machine": {func(w *world) { w.route(home, "wlan0 000410AC 00000000 0001 0 00FFFFFF") }, "overlaps 172.16.4.0/24, the local network of this machine at wlan0"},
		"no routes":                {func(w *world) { _ = os.Remove(w.routes) }, "the local networks of the machine cannot be read"},
		"no networks":              {func(w *world) { w.d.Fail("GET", "/networks", 500, "no\nnetworks") }, "the networks of Docker cannot be read: no networks"},
		"no state":                 {func(w *world) { w.d.Fail("GET", "/info", 500, "no info") }, "the state of Docker cannot be read: no info"},
		"no Docker any more":       {func(w *world) { w.d.Shutdown() }, "the state of Docker cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.until("the first look", read)
			c.do(w)
			w.want(first)
			if p := w.ended(first, control.SwarmFailed); !strings.Contains(p, c.want) {
				t.Error(p)
			}
			// What stood in the way is gone, and it is not tried all the same.
			w.d.Up()
			w.d.SetSwarm("none")
			w.d.SetSwarmState("", "")
			w.d.RemoveNetwork("shop")
			w.route(home)
			w.quiet()
			w.restart()
			w.want(first)
			w.quiet()
			w.ended(first, control.SwarmFailed)
			w.inits(0)
		})
	}
}

func TestTheNetworksOfTheNodes(t *testing.T) {
	var v view
	v.info = &engine.Info{}
	v.info.Swarm.LocalNodeState = "inactive"
	for subnet, bad := range map[string]bool{"100.97.0.0/20": true, "100.96.0.0/24": true, "100.64.0.0/10": true, "0.0.0.0/0": true, "100.98.0.0/20": false, "x": true} {
		if got := refuse(&control.WantedSwarm{Subnet: subnet, NetworkSize: 24}, v); (got != "") != bad {
			t.Errorf("%s: %q", subnet, got)
		}
	}
}

// Only what the control service says in this run counts, and only for two minutes.
func TestWhoSaysIt(t *testing.T) {
	w := silence(t)
	w.start()
	w.saved(first)
	w.quiet()
	w.contact() // of another time
	w.end()
	w.inits(0)

	w.start()
	w.contact()
	w.later(saidWithin)
	w.saved(first)
	w.quiet()
	if w.report().NewSwarm != nil {
		t.Errorf("%+v", w.report().NewSwarm)
	}
	w.inits(0)
	// It is taken back, and said again.
	w.l.Take(&control.WantedList{Version: 1})
	w.contact()
	w.quiet()
	w.inits(0)
	w.want(first)
	w.ended(first, control.SwarmDone)
	w.inits(1)
}

// The look before the init takes long, and meanwhile nobody wants it any more.
func TestItIsTakenBackDuringTheLook(t *testing.T) {
	w := newWorld(t)
	w.until("the first look", read)
	w.d.Hang()
	before := w.infos()
	w.want(first)
	time.Sleep(20 * time.Millisecond) // the look has begun: a call that hangs is not in Calls yet
	w.l.Take(&control.WantedList{Version: 1})
	w.d.Resume()
	w.quiet()
	if w.infos() == before || w.report().NewSwarm != nil {
		t.Errorf("%+v", w.report().NewSwarm)
	}
	w.inits(0)
}

// What Docker is afterwards counts, not what it answered.
func TestAnInitThatGoesWrong(t *testing.T) {
	const reason = "failed to create ingress network:\n\terror creating vxlan interface: operation not supported (modprobe: FATAL: Module vxlan not found in directory /lib/modules/6.12.15)"
	const oneLine = "failed to create ingress network: error creating vxlan interface: operation not supported (modprobe: FATAL: Module vxlan not found in directory /lib/modules/6.12.15)"
	for name, c := range map[string]struct {
		do    func(w *world, f *enginetest.InitFault)
		state string
		want  []string
	}{
		"a lost answer": {func(_ *world, f *enginetest.InitFault) { f.Lose = true }, control.SwarmDone, nil},
		"an error, then inactive": {func(_ *world, f *enginetest.InitFault) { f.Status, f.Message = 500, reason }, control.SwarmFailed,
			[]string{"Docker did not make the swarm: " + oneLine, `"inactive"`}},
		"an error, then an error": {func(_ *world, f *enginetest.InitFault) {
			f.Status, f.Message, f.State, f.Error = 500, "context deadline exceeded", "error", reason
		}, control.SwarmFailed, []string{"context deadline exceeded", oneLine, `"error"`}},
		"an error, then pending": {func(_ *world, f *enginetest.InitFault) {
			f.Status, f.Message, f.State = 500, "rpc error: code = Unknown desc = "+reason, "pending"
		}, control.SwarmFailed, []string{"Docker did not make the swarm: " + oneLine, `"pending"`}},
		"a swarm of somebody else": {func(w *world, f *enginetest.InitFault) { f.Before = func() { w.d.SetSwarm("manager") } }, control.SwarmFailed,
			[]string{"This node is already part of a swarm.", "10.0.0.0/8"}},
		"a worker of somebody else": {func(w *world, f *enginetest.InitFault) { f.Before = func() { w.d.SetSwarm("worker") } }, control.SwarmFailed,
			[]string{"This node is already part of a swarm."}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.until("the first look", read)
			var f enginetest.InitFault
			c.do(w, &f)
			w.d.FailInit(f)
			w.want(first)
			problem := w.ended(first, c.state)
			for _, want := range c.want {
				if !strings.Contains(problem, want) {
					t.Errorf("no %q in %q", want, problem)
				}
			}
			w.d.SetSwarm("none")
			w.d.SetSwarmState("", "")
			w.want(first)
			w.quiet()
			w.restart()
			w.want(first)
			w.quiet()
			w.ended(first, c.state)
			w.inits(1)
		})
	}
}

// Docker does not say how it went. It is looked at until it is clear, but not for ever.
func TestAnInitWithoutAnAnswer(t *testing.T) {
	for name, c := range map[string]struct {
		do    func(w *world)
		state string
		want  string
	}{
		"it gets there":       {func(w *world) { w.d.SetSwarmState("", "") }, control.SwarmDone, ""},
		"it stays pending":    {func(w *world) { w.later(settleWithin) }, control.SwarmFailed, `"pending"`},
		"it ends in an error": {func(w *world) { w.d.SetSwarmState("error", "no kernel module") }, control.SwarmFailed, "no kernel module"},
		"it has no leader yet": {func(w *world) {
			w.d.SetSwarmAway(true)
			w.d.SetSwarmState("", "")
			w.looks()
			if !running(w.report()) {
				w.t.Errorf("%+v", w.report().NewSwarm)
			}
			w.d.SetSwarmAway(false)
		}, control.SwarmDone, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.until("the first look", read)
			w.d.FailInit(enginetest.InitFault{Lose: true, State: "pending"})
			w.want(first)
			w.until("it waits", running)
			w.looks()
			if !running(w.report()) {
				t.Errorf("it does not wait: %+v", w.report().NewSwarm)
			}
			c.do(w)
			if p := w.ended(first, c.state); !strings.Contains(p, c.want) {
				t.Error(p)
			}
			w.quiet()
			w.inits(1)
		})
	}
}

func TestAnInitThatHangs(t *testing.T) {
	w := silence(t)
	w.timeout = 200 * time.Millisecond
	w.start()
	w.until("the first look", read)
	hold := make(chan struct{})
	defer close(hold)
	w.d.FailInit(enginetest.InitFault{Hold: hold})
	w.want(first)
	w.until("it is begun", running)
	w.looks()
	w.later(settleWithin)
	if p := w.ended(first, control.SwarmFailed); !strings.Contains(p, "no answer in time") {
		t.Error(p)
	}
	w.quiet()
	w.inits(1)
}

// open writes the note of an agent that ended right after it had asked Docker.
func (w *world) open(id string) {
	w.t.Helper()
	n, err := loadNotes(w.dir)
	if err == nil {
		err = n.write(n.with(note{ID: id, Subnet: "172.16.0.0/20", NetworkSize: 24, State: control.SwarmRunning, Begun: time.Now().UTC()}))
	}
	if err != nil {
		w.t.Fatal(err)
	}
}

// The agent ends in each phase of the try.
func TestTheAgentIsInterrupted(t *testing.T) {
	t.Run("before Docker heard of it", func(t *testing.T) {
		w := silence(t)
		w.open(first)
		w.start()
		w.want(first)
		if p := w.ended(first, control.SwarmFailed); !strings.Contains(p, "the agent was interrupted") {
			t.Error(p)
		}
		w.quiet()
		w.inits(0)
	})
	t.Run("while Docker works", func(t *testing.T) {
		w := newWorld(t)
		w.until("the first look", read)
		hold := make(chan struct{})
		w.d.FailInit(enginetest.InitFault{Hold: hold})
		w.want(first)
		w.until("it is begun", running)
		for range 5000 {
			if len(w.d.Inits()) == 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		w.restart()
		w.want(first)
		w.looks()
		if !running(w.report()) {
			t.Errorf("%+v", w.report().NewSwarm)
		}
		close(hold)
		w.ended(first, control.SwarmDone)
		w.inits(1)
	})
	t.Run("after Docker was done", func(t *testing.T) {
		w := silence(t)
		w.open(first)
		w.d.SetPool(24, "172.16.0.0/20")
		w.d.SetSwarm("manager")
		w.start()
		w.ended(first, control.SwarmDone)
		w.inits(0)
	})
	for name, do := range map[string]func(d *enginetest.Engine){
		"another range": func(d *enginetest.Engine) { d.SetPool(24, "172.16.0.0/16"); d.SetSwarm("manager") },
		"another size":  func(d *enginetest.Engine) { d.SetPool(25, "172.16.0.0/20"); d.SetSwarm("manager") },
		"two ranges":    func(d *enginetest.Engine) { d.SetPool(24, "172.16.0.0/20", "172.30.0.0/16"); d.SetSwarm("manager") },
		"a worker":      func(d *enginetest.Engine) { d.SetPool(24, "172.16.0.0/20"); d.SetSwarm("worker") },
	} {
		t.Run(name, func(t *testing.T) {
			w := silence(t)
			w.open(first)
			do(w.d)
			w.start()
			w.ended(first, control.SwarmFailed)
			w.inits(0)
		})
	}
	t.Run("Docker is away", func(t *testing.T) {
		w := silence(t)
		w.open(first)
		w.d.SetPool(24, "172.16.0.0/20")
		w.d.SetSwarm("manager")
		w.d.Shutdown()
		w.start()
		w.until("it waits for Docker", running)
		w.d.Up()
		w.ended(first, control.SwarmDone)

		w.end()
		w.open(second)
		w.d.Shutdown()
		w.start()
		w.until("it waits for Docker", func(r control.ReportedSubnets) bool { return running(r) && r.LocalNetworks != nil })
		w.later(settleWithin)
		if p := w.ended(second, control.SwarmFailed); !strings.Contains(p, "Docker does not answer") {
			t.Error(p)
		}
	})
}

func TestADiskWithFaults(t *testing.T) {
	t.Run("the note cannot be written", func(t *testing.T) {
		w := newWorld(t)
		w.until("the first look", read)
		if err := os.MkdirAll(filepath.Join(w.dir, "swarm.state.tmp", "x"), 0o700); err != nil { // no file can take this name
			t.Fatal(err)
		}
		w.want(first)
		for range 5000 {
			if strings.Contains(w.log.String(), "cannot be noted, so it is not made") {
				break
			}
			time.Sleep(time.Millisecond)
		}
		w.quiet()
		w.inits(0)
		if w.report().NewSwarm != nil {
			t.Errorf("%+v", w.report().NewSwarm)
		}
		_ = os.RemoveAll(filepath.Join(w.dir, "swarm.state.tmp"))
		w.contact()
		w.later(writeAgain)
		w.ended(first, control.SwarmDone)
		w.inits(1)
	})
	t.Run("the result cannot be written", func(t *testing.T) {
		w := newWorld(t)
		w.until("the first look", read)
		blocks := filepath.Join(w.dir, "swarm.state.tmp", "x")
		w.d.FailInit(enginetest.InitFault{Before: func() { _ = os.MkdirAll(blocks, 0o700) }})
		w.want(first)
		w.ended(first, control.SwarmDone)
		w.quiet()
		w.restart()
		w.want(first)
		w.ended(first, control.SwarmDone)
		w.inits(1)
	})
	for name, content := range map[string]string{"damaged notes": `{"version":1,"swarms":[{"id"`, "notes of a newer agent": `{"version":2,"swarms":[]}`, "empty notes": ""} {
		t.Run(name, func(t *testing.T) {
			w := silence(t)
			file := filepath.Join(w.dir, "swarm.state")
			if err := errors.Join(os.MkdirAll(w.dir, 0o700), os.WriteFile(file, []byte(content), 0o600)); err != nil {
				t.Fatal(err)
			}
			w.start()
			w.want(first)
			w.until("the look", read)
			w.quiet()
			w.inits(0)
			if strings.Count(w.log.String(), "cannot be read: none is made") != 1 || w.report().NewSwarm != nil {
				t.Error(w.log.String())
			}
			if raw, _ := os.ReadFile(file); string(raw) != content {
				t.Errorf("%q", raw)
			}
		})
	}
}

func TestTheNotesAreKept(t *testing.T) {
	n := &notes{}
	for i := range notesKept + 5 {
		n.all = n.with(note{ID: string(rune('a' + i)), State: control.SwarmFailed})
	}
	n.all = n.with(note{ID: n.all[len(n.all)-1].ID, State: control.SwarmDone})
	if last, _ := n.last(); len(n.all) != notesKept || last.State != control.SwarmDone || n.has("a") {
		t.Errorf("%d %+v", len(n.all), last)
	}
}

func TestOneLine(t *testing.T) {
	if got := line("a\r\n\tb  c password=hush"); got != "a b c password=***" {
		t.Errorf("%q", got)
	}
	if got := []rune(line(strings.Repeat("ä ", 2000))); len(got) != control.MaxSwarmProblem {
		t.Errorf("%d", len(got))
	}
}
