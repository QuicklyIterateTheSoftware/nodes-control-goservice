package relays

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
	"qits.wohlben.eu/nodes-control-goservice/internal/relay/wire"
)

const subnet = "10.231.0.0/20"

// world is a node that manages a swarm, and a clock that the test moves on. It is the Host. A relay in it does nothing: the test says for it how it does.
type world struct {
	t       *testing.T
	d       *enginetest.Engine
	c       *engine.Client
	l       *Loop
	top     string
	program string
	network string // its ID

	mu     sync.Mutex
	log    bytes.Buffer
	ahead  time.Duration
	listed time.Time
	end    func()
}

func (w *world) Write(p []byte) (int, error) { w.mu.Lock(); defer w.mu.Unlock(); return w.log.Write(p) }
func (w *world) Log() *slog.Logger           { return slog.New(slog.NewTextHandler(w, nil)) }
func (w *world) StateDir() string            { return filepath.Join(w.top, "own") }
func (w *world) AgentStateDir() string       { return filepath.Join(w.top, "agent") }
func (w *world) Listed() time.Time           { w.mu.Lock(); defer w.mu.Unlock(); return w.listed }
func (w *world) Now() time.Time              { w.mu.Lock(); defer w.mu.Unlock(); return time.Now().Add(w.ahead) }
func (w *world) later(d time.Duration)       { w.mu.Lock(); w.ahead += d; w.mu.Unlock() }

func newWorld(t *testing.T) *world {
	t.Helper()
	w := &world{t: t, d: enginetest.New(t), top: t.TempDir(), program: "one", end: func() {}}
	w.d.SetSwarm("manager")
	w.c = engine.New(w.d.Socket)
	w.makeNetwork(true)
	w.d.Load("app:1", enginetest.Image{})
	w.service("web")
	w.service("api")
	w.socket()
	t.Cleanup(func() { w.end() })
	w.start()
	w.want(share())
	return w
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) makeNetwork(attachable bool) {
	w.t.Helper()
	id, err := w.c.CreateNetwork(w.t.Context(), engine.NetworkSpec{Name: "apps", Driver: "overlay", Attachable: attachable, Subnet: subnet})
	w.must(err)
	w.network = id
}

func (w *world) service(name string) {
	w.t.Helper()
	doc, err := engine.ServiceSpec{Name: name, Image: "app:1", Networks: []engine.ServiceNetwork{{Target: w.network}}}.Document()
	w.must(err)
	_, _, err = w.c.CreateService(w.t.Context(), doc, nil)
	w.must(err)
}

// socket is the agent of the network, which starts.
func (w *world) socket() {
	at := agent.RelaySocket(w.AgentStateDir())
	w.must(os.MkdirAll(filepath.Dir(at), 0o755))
	w.must(os.WriteFile(at+"x", nil, 0o600))
	w.must(os.Rename(at+"x", at))
}

func share() []control.SharedNetwork {
	return []control.SharedNetwork{{Network: "apps", Subnet: netip.MustParsePrefix(subnet), Ports: []uint16{443}, DNS: "dns:5300"}}
}

func (w *world) start() {
	w.mu.Lock()
	w.listed = time.Time{}
	w.mu.Unlock()
	program := w.program
	l := newLoop(w, Options{Docker: engine.New(w.d.Socket), Tick: 2 * time.Millisecond, Program: func() ([]byte, error) {
		if program == "" {
			return nil, errNoProgram
		}
		return []byte(program), nil
	}})
	w.l = l
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { defer close(ended); _ = l.Run(ctx) }()
	w.end = sync.OnceFunc(func() { cancel(); <-ended })
}

// update is another agent in the place of this one, with what it was told before.
func (w *world) update(program string) {
	w.end()
	w.program = program
	w.start()
	w.l.Take(&control.WantedList{Shares: share()})
}

func (w *world) want(shares []control.SharedNetwork) {
	w.l.Take(&control.WantedList{Shares: shares})
	now := w.Now()
	w.mu.Lock()
	w.listed = now
	w.mu.Unlock()
}

func (w *world) eventually(what string, ok func() bool) {
	w.t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(2 * time.Millisecond) {
		w.later(20 * time.Millisecond) // or it takes as long as in the real world
		if time.Now().After(end) {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.t.Fatalf("not in time: %s; it says %q, containers %+v\n%s", what, w.l.Line(), w.d.Containers(), w.log.String())
		}
	}
}

// relays are the containers of the loop.
func (w *world) relays() (all []enginetest.Container) {
	for _, c := range w.d.Containers() {
		if c.Config.Labels[labelRelay] != "" {
			all = append(all, c)
		}
	}
	return all
}

func (w *world) runs(program string) enginetest.Container {
	w.t.Helper()
	var c enginetest.Container
	w.eventually("the relay "+program+" runs", func() bool {
		all := w.relays()
		if len(all) != 1 || !all[0].State.Running {
			return false
		}
		c = all[0]
		return w.d.Files(c.Config.Image)[programName] == program
	})
	return c
}

// says is what a relay writes of itself.
func (w *world) says(c enginetest.Container, s wire.Status) {
	w.t.Helper()
	at := filepath.Join(w.l.statusDir(c.Config.Labels[labelRelay]), wire.StatusFile)
	w.must(os.WriteFile(at+".tmp", s.Text(), 0o600))
	w.must(os.Rename(at+".tmp", at))
}

func (w *world) works(c enginetest.Container) {
	w.t.Helper()
	w.says(c, wire.Status{Services: 2, Check: netip.MustParseAddrPort("10.231.0.2:443"), Connected: true, Worked: w.Now()})
	w.later(lookEvery)
	w.eventually("it is seen to work", func() bool { return strings.HasPrefix(w.l.Line(), "works: 2") })
}

func (w *world) list() (s wire.Share) {
	raw, _ := os.ReadFile(filepath.Join(w.l.shareDir(), wire.ShareFile))
	_ = json.Unmarshal(raw, &s)
	return s
}

// quiet is time for some looks, of the clock and of the loop.
func (w *world) quiet(d time.Duration) {
	for range 4 {
		w.later(d / 4)
		time.Sleep(15 * time.Millisecond)
	}
}

// looks is time in which the loop looks at least twice, however slow the machine is.
func (w *world) looks(d time.Duration) {
	w.t.Helper()
	for range 2 {
		before := len(w.d.Calls())
		w.later(d / 2)
		w.eventually("a look", func() bool { return len(w.d.Calls()) > before })
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTheContainer(t *testing.T) {
	w := newWorld(t)
	c := w.runs("one")
	h := c.Config.HostConfig
	if len(h.CapAdd) != 1 || h.CapAdd[0] != "NET_ADMIN" || !slices.Equal(h.CapDrop, []string{"ALL"}) || !slices.Equal(h.SecurityOpt, []string{"no-new-privileges"}) || !h.ReadonlyRootfs ||
		h.Memory != memory || h.MemorySwap != memory || h.NetworkMode != w.network || h.RestartPolicy.Name != "unless-stopped" || h.LogConfig.Config["max-size"] == "" || h.LogConfig.Config["max-file"] == "" ||
		len(h.Devices) != 1 || len(c.Config.Env) != 0 || !strings.HasPrefix(c.Config.Image, "sha256:") {
		t.Errorf("%+v", c.Config)
	}
	for _, m := range h.Mounts {
		if m.Type != "bind" || m.ReadOnly != (m.Target != wire.StatusDir) || !strings.HasPrefix(m.Source, w.top) {
			t.Errorf("%+v", m)
		}
	}
	w.eventually("the services", func() bool { return len(w.list().Services) == 2 })
	if s := w.list(); s.Subnet.String() != subnet || !slices.Equal(s.Ports, []uint16{443}) || s.DNS != "dns:5300" || len(s.Services) != 2 {
		t.Errorf("%+v", s)
	}
	w.works(c)

	// It stays: over another start of this process, more services and other ports.
	w.service("more")
	w.eventually("another service", func() bool { w.later(lookEvery); return len(w.list().Services) == 3 })
	w.update("one")
	other := share()
	other[0].Ports = []uint16{443, 8443}
	w.want(other)
	w.eventually("another port", func() bool { return len(w.list().Ports) == 2 })
	w.quiet(time.Minute)
	if now := w.runs("one"); now.ID != c.ID {
		t.Error("another container")
	}

	// Somebody stops it, and the machine starts again.
	w.d.Exit(c.Name, 0)
	w.eventually("it runs again", func() bool { w.later(lookEvery); all := w.relays(); return len(all) == 1 && all[0].State.Running })
	w.d.Vanish(c.Name)
	w.eventually("it is made again", func() bool { w.later(lookEvery); all := w.relays(); return len(all) == 1 && all[0].State.Running })
}

// What cannot be read, and an empty answer, change nothing.
func TestTheServicesStay(t *testing.T) {
	w := newWorld(t)
	c := w.runs("one")
	w.works(c)
	w.eventually("the services", func() bool { w.later(lookEvery); return len(w.list().Services) == 2 })
	before := w.list()
	stays := func(what string) {
		t.Helper()
		w.quiet(time.Minute)
		if now := w.list(); len(now.Services) != 2 || !slices.Equal(now.Services, before.Services) || len(w.relays()) != 1 || w.relays()[0].ID != c.ID {
			t.Errorf("%s: %+v, %+v", what, now, w.relays())
		}
	}
	for range 3 {
		w.d.Fail("GET", "/services", 500, "a fault")
	}
	stays("errors")
	w.d.SetSwarmAway(true)
	stays("a swarm without a leader")
	w.d.SetSwarmAway(false)
	w.d.RemoveService("web")
	w.d.RemoveService("api")
	stays("no service at all")
	w.service("new")
	w.eventually("a new one counts alone", func() bool { w.later(lookEvery); return len(w.list().Services) == 1 })
}

// The services of before are none of another subnet.
func TestAnotherSubnetWithoutServices(t *testing.T) {
	w := newWorld(t)
	w.works(w.runs("one"))
	_, err := w.c.CreateNetwork(t.Context(), engine.NetworkSpec{Name: "other", Driver: "overlay", Attachable: true, Subnet: "10.232.0.0/20"})
	w.must(err)
	other := share()
	other[0].Network, other[0].Subnet = "other", netip.MustParsePrefix("10.232.0.0/20")
	w.want(other)
	w.eventually("the new subnet", func() bool { w.later(lookEvery); return w.list().Subnet.String() == "10.232.0.0/20" })
	if got := w.list().Services; len(got) != 0 {
		t.Errorf("%v", got)
	}
}

func TestTheLastRelayComesBack(t *testing.T) {
	w := newWorld(t)
	w.works(w.runs("one"))
	w.update("two")
	c := w.runs("two")
	w.says(c, wire.Status{Services: 2, Connected: true, Problem: "no way"})
	w.quiet(prove - 5*time.Second)
	w.runs("two")
	// The agent beside it starts again: that time does not count.
	w.socket()
	w.looks(prove - 5*time.Second)
	if n, err := loadNotes(w.l.dir); err != nil || n.Bad != "" {
		t.Errorf("%+v, %v", n, err)
	}
	w.runs("two")
	w.quiet(prove)
	back := w.runs("one")
	if back.ID == c.ID {
		t.Error("not the last one")
	}
	w.works(back)
	// This one is not tried again, also after a start. The next one is.
	w.update("two")
	w.quiet(time.Minute)
	if now := w.runs("one"); now.ID != back.ID {
		t.Error("another container")
	}
	w.update("three")
	w.works(w.runs("three"))
	if files, _ := os.ReadDir(filepath.Join(w.l.dir, "programs")); len(files) != 1 {
		t.Errorf("%d programs are kept", len(files))
	}
	w.eventually("the old images are gone", func() bool { return len(w.d.Imported()) <= 2 })
}

// Docker takes the new one and cannot start it.
func TestANewRelayThatDoesNotStart(t *testing.T) {
	w := newWorld(t)
	w.works(w.runs("one"))
	bad := func() bool { n, err := loadNotes(w.l.dir); return err == nil && n.Bad != "" }
	w.d.SetDevices()
	w.update("two")
	w.eventually("the last one is made again", func() bool {
		all := w.relays()
		return len(all) == 1 && w.d.Files(all[0].Config.Image)[programName] == "one" && bad()
	})
	w.d.SetDevices("/dev/net/tun")
	w.works(w.runs("one"))
}

// Somebody cleans up the images: the last program is still there.
func TestAnImageThatIsGone(t *testing.T) {
	w := newWorld(t)
	c := w.runs("one")
	w.works(c)
	w.update("two")
	two := w.runs("two")
	w.d.RemoveImage(c.Config.Image)
	w.quiet(2 * prove)
	w.runs("one")
	_ = two
}

// It has to work also when the one before had stopped working some time ago, or was away: after a restart of the machine together with an update.
func TestANewRelayIsAlwaysJudged(t *testing.T) {
	for what, away := range map[string]bool{"it worked last long ago": false, "no container is left": true} {
		w := newWorld(t)
		c := w.runs("one")
		w.works(c)
		w.end()
		w.later(2 * lately)
		if away {
			w.d.Vanish(c.Name)
		}
		w.update("two")
		w.runs("two")
		w.eventually(what+": the last one comes back", func() bool {
			all := w.relays()
			return len(all) == 1 && w.d.Files(all[0].Config.Image)[programName] == "one"
		})
		w.works(w.runs("one"))
		w.end()
	}
}

// A Docker that does not take the new one leaves the old one at work.
func TestTheOldOneWorksUntilTheNewOneIsThere(t *testing.T) {
	for what, path := range map[string]string{"no image": "/images/create", "no container": "/containers/create"} {
		w := newWorld(t)
		c := w.runs("one")
		w.works(c)
		w.d.Fail("POST", path, 500, "a full disk") // at the start, and again with the list
		w.d.Fail("POST", path, 500, "a full disk")
		w.update("two")
		w.eventually(what, func() bool { return strings.Contains(w.l.Line(), "a full disk") })
		if now := w.runs("one"); now.ID != c.ID {
			t.Errorf("%s: another container", what)
		}
		w.later(lookEvery)
		w.runs("two")
	}
}

func TestTheEndOfAShare(t *testing.T) {
	w := newWorld(t)
	w.runs("one")
	// A saved list says nothing of what is wanted now.
	w.update("one")
	w.l.Take(&control.WantedList{})
	w.quiet(time.Minute)
	w.runs("one")
	w.want(nil)
	w.eventually("it is gone", func() bool { return len(w.relays()) == 0 && w.l.Line() == "" })
	w.want(share())
	w.runs("one")
}

func TestWhatCannotBeShared(t *testing.T) {
	w := newWorld(t)
	c := w.runs("one")
	says := func(text string) {
		t.Helper()
		w.eventually(text, func() bool { return strings.Contains(w.l.Line(), text) })
		if all := w.relays(); len(all) != 1 || all[0].ID != c.ID {
			t.Errorf("%s: %+v", text, all)
		}
	}
	other := share()
	other[0].Subnet = netip.MustParsePrefix("10.232.0.0/20")
	w.want(other)
	says("is no network of the swarm with the subnet 10.232.0.0/20")
	other[0] = share()[0]
	other[0].Network = "nowhere"
	w.want(other)
	says("not found")
	w.must(os.RemoveAll(filepath.Dir(agent.RelaySocket(w.AgentStateDir()))))
	w.want(share())
	says("waits for the agent")
	w.socket() // in a new directory: the container has the old one
	w.eventually("another container", func() bool {
		w.later(lookEvery)
		all := w.relays()
		return len(all) == 1 && all[0].ID != c.ID && all[0].State.Running
	})

	w = newWorld(t)
	w.runs("one")
	w.end()
	w.program = ""
	w.start()
	w.want(share())
	w.eventually("no program", func() bool { return w.l.Line() == errNoProgram.Error() })
}

func TestANetworkThatTakesNoContainers(t *testing.T) {
	w := &world{t: t, d: enginetest.New(t), top: t.TempDir(), program: "one"}
	w.d.SetSwarm("manager")
	w.c = engine.New(w.d.Socket)
	w.makeNetwork(false)
	w.socket()
	w.start()
	defer w.end()
	w.want(share())
	w.eventually("it says so", func() bool { return strings.Contains(w.l.Line(), "--attachable") })
}

// Replacing or removing a running relay sends SIGTERM via Docker stop before removing the container,
// and still removes the container if stop fails (nodes-54).
func TestRemoveStopsBeforeDeleting(t *testing.T) {
	w := newWorld(t)
	first := w.runs("one")
	w.works(first)

	// Replace with a new program: old relay is stopped before it is removed and before the new one starts.
	w.update("two")
	second := w.runs("two")
	calls := w.d.Calls()
	stopFirst := slices.Index(calls, "POST /containers/"+first.ID+"/stop")
	delFirst := slices.Index(calls, "DELETE /containers/"+first.ID)
	startSecond := slices.Index(calls, "POST /containers/"+second.ID+"/start")
	if stopFirst < 0 || delFirst < 0 || startSecond < 0 || !(stopFirst < delFirst && delFirst < startSecond) {
		t.Fatalf("replace order: stopFirst=%d delFirst=%d startSecond=%d\ncalls: %v", stopFirst, delFirst, startSecond, calls)
	}

	// End the share: running relay is stopped before it is removed.
	w.want(nil)
	w.eventually("second is gone", func() bool { return len(w.relays()) == 0 })
	calls = w.d.Calls()
	stopSecond := slices.Index(calls, "POST /containers/"+second.ID+"/stop")
	delSecond := slices.Index(calls, "DELETE /containers/"+second.ID)
	if stopSecond < 0 || delSecond < 0 || !(stopSecond < delSecond) {
		t.Fatalf("remove order: stopSecond=%d delSecond=%d\ncalls: %v", stopSecond, delSecond, calls)
	}

	// If stop fails, the container is still removed so replacement is never blocked.
	w.want(share())
	third := w.runs("two")
	w.d.Fail("POST", "/containers/"+third.ID+"/stop", 500, "stuck")
	w.want(nil)
	w.eventually("third is still removed after stop failure", func() bool { return len(w.relays()) == 0 })
	calls = w.d.Calls()
	stopThird := slices.Index(calls, "POST /containers/"+third.ID+"/stop")
	delThird := slices.Index(calls, "DELETE /containers/"+third.ID)
	if stopThird < 0 || delThird < 0 || !(stopThird < delThird) {
		t.Fatalf("remove after stop failure: stopThird=%d delThird=%d\ncalls: %v", stopThird, delThird, calls)
	}
}
