package containers

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/nacl/box"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

const swarmService = "33333333-0000-4000-8000-000000000001"

// servicesLoop writes down what it is told.
type servicesLoop struct {
	p     *Process
	mu    sync.Mutex
	runs  int
	run   func(ctx context.Context) error
	taken []int64
	knows bool
	away  bool
	looks int
}

func (l *servicesLoop) Run(ctx context.Context) error {
	l.mu.Lock()
	l.runs++
	run := l.run
	l.mu.Unlock()
	return run(ctx)
}

func (l *servicesLoop) Take(w *control.WantedList) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.taken = append(l.taken, w.Revision)
}

func (l *servicesLoop) Add(r *control.ContainersReport) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.knows {
		return false
	}
	r.VolumeNames = []string{"data"}
	if !l.away {
		r.Swarm = &control.ReportedSwarm{ID: "s", Managers: 1, Services: []control.ReportedService{{ID: swarmService, State: control.StateRunning, Replicas: 1, Running: 1}, {ID: "an orphan", Replicas: 1, Running: 1}}}
	}
	return true
}

func (l *servicesLoop) Compare(context.Context, control.ServiceQuestion) control.ServiceComparison {
	return control.ServiceComparison{}
}

func (l *servicesLoop) ServiceLogs(context.Context, control.ServiceLogQuestion) control.ServiceLogAnswer {
	return control.ServiceLogAnswer{}
}

func (l *servicesLoop) InspectService(_ context.Context, id string) ([]byte, string, error) {
	return []byte(`{"of":"` + id + `"}`), strings.Repeat("a", 64), nil
}

func (l *servicesLoop) Look() { l.mu.Lock(); l.looks++; l.mu.Unlock() }

// subnetsLoop writes down what it is told, too.
type subnetsLoop struct {
	mu      sync.Mutex
	runs    int
	run     func(ctx context.Context, run int) error
	swarmed func()
	taken   []*control.WantedSwarm
}

func (l *subnetsLoop) Run(ctx context.Context) error {
	l.mu.Lock()
	l.runs++
	n := l.runs
	l.mu.Unlock()
	return l.run(ctx, n)
}

func (l *subnetsLoop) Take(w *control.WantedList) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.taken = append(l.taken, w.NewSwarm)
}

func (l *subnetsLoop) Add(r *control.ContainersReport) {
	r.Subnets = &control.ReportedSubnets{SwarmRange: &control.ReportedRange{Subnets: []string{"172.16.0.0/20"}, NetworkSize: 24}}
}

// cleanupLoop is broken in every way that a part can be.
type cleanupLoop struct {
	mu    sync.Mutex
	runs  int
	taken int
}

func (l *cleanupLoop) Run(ctx context.Context) error {
	l.mu.Lock()
	l.runs++
	n := l.runs
	l.mu.Unlock()
	switch n {
	case 1:
		panic("hush-hush")
	case 2:
		return errors.New("no")
	}
	<-ctx.Done()
	return nil
}

func (l *cleanupLoop) Take(*control.WantedList) { l.mu.Lock(); l.taken++; l.mu.Unlock() }

func (l *cleanupLoop) Add(r *control.ContainersReport) {
	at, freed, no := time.Unix(1_800_000_000, 0).UTC(), int64(5), "no"
	r.Cleanup = &control.ReportedCleanup{LookedAt: &at, Removals: []control.CleanupRemoval{{FreedBytes: &freed}, {}, {Problem: &no}}}
}

func (l *servicesLoop) set(f func()) { l.mu.Lock(); f(); l.mu.Unlock(); l.p.Changed() }

// relaysLoop, too. Its first run ends in a fault.
type relaysLoop struct {
	mu    sync.Mutex
	runs  int
	taken []*control.WantedList
}

func (l *relaysLoop) Run(ctx context.Context) error {
	l.mu.Lock()
	l.runs++
	first := l.runs == 1
	l.mu.Unlock()
	if first {
		panic("a fault")
	}
	<-ctx.Done()
	return nil
}
func (l *relaysLoop) Take(w *control.WantedList) {
	l.mu.Lock()
	l.taken = append(l.taken, w)
	l.mu.Unlock()
}
func (l *relaysLoop) Line() string { return "works" }

// mirrorsLoop says that there is no mirror.
type mirrorsLoop struct{}

func (*mirrorsLoop) Run(ctx context.Context) error { <-ctx.Done(); return nil }
func (*mirrorsLoop) Take(*control.WantedList)      {}
func (*mirrorsLoop) Add(r *control.ContainersReport) {
	r.Mirror = &control.ReportedMirror{State: control.MirrorAbsent}
}

// joined is a machine with all loops.
func joined(t *testing.T) (*machine, *servicesLoop) {
	return joinedWith(t, &subnetsLoop{run: func(ctx context.Context, _ int) error { <-ctx.Done(); return nil }})
}

func joinedWith(t *testing.T, subnets *subnetsLoop) (*machine, *servicesLoop) {
	return joinedAll(t, subnets, &cleanupLoop{runs: 2})
}

func joinedAll(t *testing.T, subnets *subnetsLoop, cleanup *cleanupLoop) (*machine, *servicesLoop) {
	m := newMachine(t)
	services := &servicesLoop{run: func(ctx context.Context) error { <-ctx.Done(); return nil }}
	m.o.Loop = Join(m.o.Loop, func(p *Process) Services { services.p = p; return services }, func(_ *Process, swarmed func()) Subnets { subnets.swarmed = swarmed; return subnets },
		func(*Process) Relays { return &relaysLoop{} }, func(*Process) Cleanup { return cleanup }, func(*Process) Mirrors { return &mirrorsLoop{} }, nil, nil, nil)
	m.join(laptop)
	return m, services
}

// The relay gets each list and is in the status, and a fault of its loop ends nothing else.
func TestTheRelayInTheProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := joined(t)
		relays, loop := &relaysLoop{}, m.o.Loop
		m.o.Loop = func(p *Process) (Loop, error) {
			l, err := loop(p)
			l.(*joint).relays = relays
			return l, err
		}
		stop := m.start()
		defer func() { _ = stop() }()
		time.Sleep(30 * time.Second)
		synctest.Wait()
		relays.mu.Lock()
		defer relays.mu.Unlock()
		if relays.runs != 2 || len(relays.taken) != 1 {
			t.Errorf("%d runs, %d lists", relays.runs, len(relays.taken))
		}
		if st, err := ReadStatus(m.o.RuntimeDir); err != nil || st.Relay != "works" {
			t.Errorf("%+v, %v", st, err)
		}
	})
}

// One list and one report serve both loops.
func TestBothLoops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, services := joined(t)
		one := 1
		m.service.services = []control.WantedService{{ID: swarmService, Generation: 1, Operation: control.OperationRestart, Wanted: control.WantedRunning, Consumer: "test", Name: "x", Replicas: &one}}
		stop := m.start()
		defer func() { _ = stop() }()
		m.loop.set("running")
		time.Sleep(5 * time.Second)
		synctest.Wait()
		services.mu.Lock()
		taken := slices.Clone(services.taken)
		services.mu.Unlock()
		if !slices.Equal(taken, []int64{1}) || !slices.Equal(m.loop.revisions(), []int64{1}) {
			t.Errorf("%v %v", taken, m.loop.revisions())
		}
		m.service.see(func() {
			if len(m.service.reports) != 0 {
				t.Error("a report before anybody looked at the swarm: it would say that there is none")
			}
			m.service.inspectServices = []string{swarmService}
		})
		services.set(func() { services.knows = true })
		time.Sleep(10 * time.Second)
		synctest.Wait()
		m.service.see(func() {
			if len(m.service.reports) == 0 {
				t.Fatal("no report")
			}
			r := m.service.reports[len(m.service.reports)-1]
			if r.Swarm == nil || len(r.Containers) != 2 || !slices.Equal(r.VolumeNames, []string{"data"}) {
				t.Errorf("%+v", r)
			}
			if want := "services/" + swarmService + "/inspect "; len(m.service.documents) != 1 || !strings.HasPrefix(m.service.documents[0], want) || !strings.Contains(m.service.documents[0], `{"of":"`+swarmService+`"}`) {
				t.Errorf("%q", m.service.documents)
			}
		})
		if st := m.status(); st.Services != 1 || st.ServicesRunning == nil || *st.ServicesRunning != 1 {
			t.Errorf("%+v", st)
		}
		services.set(func() { services.away = true })
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if st := m.status(); st.Services != 1 || st.ServicesRunning != nil {
			t.Errorf("%+v", st)
		}
	})
}

// Trouble with the services does not hold up the containers.
func TestTheServicesHaveTrouble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, services := joined(t)
		services.run = func(context.Context) error {
			if services.runs%2 == 0 {
				panic("hush-hush")
			}
			return errors.New("no")
		}
		stop := m.start()
		m.loop.set("running")
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		m.service.see(func() {
			if len(m.service.reports) == 0 {
				t.Fatal("the containers are not reported")
			}
			if r := m.service.reports[0]; r.Swarm != nil || len(r.Containers) != 2 || m.service.reported[0].Sub(m.service.lists[0]) > 2*time.Minute {
				t.Errorf("%+v", r)
			}
		})
		services.mu.Lock()
		if services.runs < 5 {
			t.Errorf("it began %d times", services.runs)
		}
		services.mu.Unlock()
		if err := stop(); err != nil {
			t.Error(err)
		}
		if strings.Contains(m.log.String(), "hush") {
			t.Error(m.log.String())
		}
	})
}

// Trouble with the subnets, or a Docker that hangs there, holds up nothing: not even their part of the report.
func TestTheSubnetsHaveTrouble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		subnets := &subnetsLoop{run: func(ctx context.Context, run int) error {
			switch run {
			case 1:
				panic("hush-hush")
			case 2:
				return errors.New("no")
			}
			<-ctx.Done()
			return nil
		}}
		m, services := joinedWith(t, subnets)
		m.service.newSwarm = &control.WantedSwarm{ID: swarmService, Subnet: "172.16.0.0/20", NetworkSize: 24}
		services.knows = true
		stop := m.start()
		m.loop.set("running")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		m.service.see(func() {
			if len(m.service.reports) == 0 {
				t.Fatal("the containers are not reported")
			}
			if s := m.service.reports[0].Subnets; s == nil || s.SwarmRange == nil {
				t.Errorf("%+v", s)
			}
		})
		if st := m.status(); st.SwarmRange != "172.16.0.0/20, a /24 for each network" {
			t.Errorf("%+v", st)
		}
		time.Sleep(time.Minute)
		subnets.swarmed()
		synctest.Wait()
		subnets.mu.Lock()
		if subnets.runs != 3 || len(subnets.taken) != 1 || subnets.taken[0] == nil || *subnets.taken[0] != *m.service.newSwarm || services.looks != 1 {
			t.Errorf("%d runs, %+v, %d looks", subnets.runs, subnets.taken, services.looks)
		}
		subnets.mu.Unlock()
		if err := stop(); err != nil {
			t.Error(err)
		}
		if strings.Contains(m.log.String(), "hush") {
			t.Error(m.log.String())
		}
	})
}

// Trouble with the cleanup neither.
func TestTheCleanupHasTrouble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cleanup := &cleanupLoop{}
		m, services := joinedAll(t, &subnetsLoop{run: func(ctx context.Context, _ int) error { <-ctx.Done(); return nil }}, cleanup)
		services.knows = true
		stop := m.start()
		m.loop.set("running")
		time.Sleep(2 * time.Second)
		synctest.Wait()
		m.service.see(func() {
			if len(m.service.reports) == 0 {
				t.Fatal("the containers are not reported")
			}
			if c := m.service.reports[0].Cleanup; c == nil || c.LookedAt == nil {
				t.Errorf("%+v", c)
			}
		})
		if st := m.status().Cleanup; st == nil || st.Removed != 2 || st.FreedBytes != 5 || st.LookedAt.IsZero() {
			t.Errorf("%+v", st)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		cleanup.mu.Lock()
		if cleanup.runs != 3 || cleanup.taken != 1 {
			t.Errorf("%d runs, %d lists", cleanup.runs, cleanup.taken)
		}
		cleanup.mu.Unlock()
		if err := stop(); err != nil {
			t.Error(err)
		}
		if strings.Contains(m.log.String(), "hush") {
			t.Error(m.log.String())
		}
	})
}

// Listed is the time of the list, not of any answer: only that says that this node is still the one to act.
func TestTheTimeOfTheList(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, services := joined(t)
		stop := m.start()
		defer func() { _ = stop() }()
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if old := time.Since(services.p.Listed()); old > contactTolerated {
			t.Errorf("with a service that answers it is %s old", old)
		}
		m.service.see(func() { m.service.status, m.service.code = 503, "x" })
		m.service.change(func() {})
		last := services.p.Listed()
		time.Sleep(10 * time.Minute)
		synctest.Wait()
		if now := services.p.Listed(); now.Sub(last) > contactTolerated {
			t.Errorf("without an answer it went on by %s", now.Sub(last))
		}
	})
}

// contactTolerated is what the loop for the services takes for a contact of now.
const contactTolerated = 2 * time.Minute

func TestTheSecretsOfAService(t *testing.T) {
	k, err := loadSealing(t.TempDir(), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	seal := func(text string) *string {
		raw, err := box.SealAnonymous(nil, []byte(text), &k.public, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		out := base64.StdEncoding.EncodeToString(raw)
		return &out
	}
	name := k.name()
	w := &control.WantedService{SecretNames: []string{"TOKEN"}, SealedFor: &name,
		Sealed: seal(`{"secrets":{"TOKEN":"hush-1"},"registryLogin":{"username":"u","password":"hush-2"},"files":{"tls":"hush-3"}}`)}
	s, err := k.openService(w)
	if err != nil || s.Values["TOKEN"] != "hush-1" || s.Login.Password != "hush-2" || s.Files["tls"] != "hush-3" {
		t.Error(err)
	}
	if shown := fmt.Sprintf("%v %+v %#v %s", s, s, s, s.LogValue()); strings.Contains(shown, "hush") {
		t.Error(shown)
	}
	other := "another"
	if _, err := k.openService(&control.WantedService{Sealed: w.Sealed, SealedFor: &other}); !errors.Is(err, ErrOtherKey) {
		t.Error(err)
	}
	if _, err := k.openService(&control.WantedService{Sealed: w.Sealed, SealedFor: &name}); err == nil || strings.Contains(err.Error(), "hush") {
		t.Errorf("a value without a name in the label: %v", err)
	}
	if s, err := k.openService(&control.WantedService{SecretNames: []string{"TOKEN"}}); err != nil || len(s.Values) != 0 {
		t.Errorf("nothing sealed is told by the caller: %v", err)
	}
}

// usageLoop has something to send every ten seconds.
type usageLoop struct {
	due     chan struct{}
	arrived []bool
	runs    int
	until   []time.Time
}

func (u *usageLoop) Run(ctx context.Context) error {
	if u.runs++; u.runs == 1 {
		return errors.New("a fault")
	}
	for agent.Wait(ctx, 10*time.Second) {
		u.due <- struct{}{}
	}
	return nil
}
func (u *usageLoop) Due() <-chan struct{}  { return u.due }
func (u *usageLoop) Watch(until time.Time) { u.until = append(u.until, until) }
func (u *usageLoop) Report() (*control.ContainersUsage, func(bool)) {
	return &control.ContainersUsage{Containers: []control.ContainerUsage{{ID: "a", Name: "box"}}}, func(ok bool) { u.arrived = append(u.arrived, ok) }
}

// A report that the control service cannot read is not sent again: it would keep back everything after it.
func TestAUsageReportThatIsRefusedIsDropped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := joined(t)
		u, loop := &usageLoop{due: make(chan struct{}), runs: 1}, m.o.Loop
		m.o.Loop = func(p *Process) (Loop, error) {
			l, err := loop(p)
			l.(*joint).usage = u
			return l, err
		}
		m.service.change(func() { m.service.usageStatus = http.StatusBadRequest })
		stop := m.start()
		m.loop.set("running")
		time.Sleep(time.Minute)
		synctest.Wait()
		_ = stop()
		if len(u.arrived) == 0 || slices.Contains(u.arrived, false) || !strings.Contains(m.log.String(), "this report is dropped") {
			t.Errorf("arrived %v", u.arrived)
		}
	})
}

// What the containers use is sent beside the report of the containers. A control service that does not know the call ends nothing, and its loop starts
// again after a fault.
func TestTheUsageInTheProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := joined(t)
		u, loop := &usageLoop{due: make(chan struct{})}, m.o.Loop
		m.o.Loop = func(p *Process) (Loop, error) {
			l, err := loop(p)
			l.(*joint).usage = u
			return l, err
		}
		stop := m.start()
		m.loop.set("running")
		time.Sleep(time.Minute)
		synctest.Wait()
		m.service.change(func() { m.service.usageStatus = http.StatusNoContent })
		time.Sleep(time.Minute)
		synctest.Wait()
		_ = stop()
		if n := len(u.arrived); u.runs != 2 || n < 4 || u.arrived[0] || !u.arrived[n-1] {
			t.Errorf("%d runs, arrived %v", u.runs, u.arrived)
		}
		if n := strings.Count(m.log.String(), "what the containers use did not arrive"); n != 1 {
			t.Errorf("said %d times", n)
		}
		m.service.see(func() {
			if len(m.service.reports) == 0 {
				t.Error("no report of the containers")
			}
		})
	})
}

// Who measures hears until when somebody looks, by the clock of this machine, and that nobody does.
func TestUntilWhenSomebodyLooks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := joined(t)
		u, loop := &usageLoop{due: make(chan struct{}), runs: 1}, m.o.Loop
		m.o.Loop = func(p *Process) (Loop, error) {
			l, err := loop(p)
			l.(*joint).usage = u
			return l, err
		}
		stop := m.start()
		m.loop.set("running")
		time.Sleep(10 * time.Second)
		until := time.Now().Add(2 * time.Minute).UTC()
		m.service.change(func() { m.service.watchUntil = &until })
		time.Sleep(10 * time.Second)
		m.service.change(func() { m.service.watchUntil = nil })
		time.Sleep(5 * time.Second)
		_ = stop()
		if n := len(u.until); n < 3 || !u.until[0].IsZero() || !u.until[n-2].Equal(until) || !u.until[n-1].IsZero() {
			t.Errorf("heard %v, not %v", u.until, until)
		}
	})
}

func TestTheTimeOfWhoLooksIsThatOfTheService(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { // its clock is ten minutes ahead
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, `{"code":"clock-skew","message":"","serverTime":%q}`, now.Add(10*time.Minute).Format(time.RFC3339))
	}))
	defer srv.Close()
	_, key, _ := ed25519.GenerateKey(nil)
	c := &control.Client{Base: srv.URL, HTTP: srv.Client(), Now: func() time.Time { return now }, ID: laptop, Key: key}
	_ = c.PutContainersUsage(t.Context(), control.ContainersUsage{})
	u := &usageLoop{}
	s := &session{p: &Process{loop: &joint{usage: u}}, c: c}
	s.watch(&control.WantedList{WatchUntil: now.Add(12 * time.Minute)})
	if len(u.until) != 1 || !u.until[0].Equal(now.Add(2*time.Minute)) {
		t.Errorf("until %v", u.until)
	}
}
