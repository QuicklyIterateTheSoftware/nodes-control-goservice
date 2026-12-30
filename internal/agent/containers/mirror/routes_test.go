package mirror

import (
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

// throughMirror is what the runner of qits-system writes for this node, byte for byte (ArtifactsEnvText in internal/nodemirror/routing.go there).
var throughMirror = routes{
	artifacts: `QITS_NODE_MAVEN_REPOSITORY_URL=http://172.30.0.1:47380/artifacts/registry/artifacts/maven/maven
QITS_NODE_MAVEN_CENTRAL_URL=http://172.30.0.1:47380/artifacts/registry/artifacts/maven/central
QITS_NODE_MAVEN_GOOGLE_URL=http://172.30.0.1:47380/artifacts/registry/artifacts/maven/google
QITS_NODE_NPM_REGISTRY_URL=http://172.30.0.1:47380/artifacts/registry/artifacts/npm/npm/
QITS_NODE_NPM_PROXY_URL=http://172.30.0.1:47380/artifacts/registry/artifacts/npm/npmjs/
QITS_NODE_GOPROXY=http://172.30.0.1:47380/artifacts/registry/artifacts/go/go,http://172.30.0.1:47380/artifacts/registry/artifacts/go/golang,off
`,
}

const leasesOf, buildOf, tells = "qits-system-runner-leases-a1b2c3d4", "qits-system-runner-build-a1b2c3d4", "qits-system-runner-node-git-write-a1b2c3d4"

func (w *world) reads() routes { w.mu.Lock(); defer w.mu.Unlock(); return w.files }

func (w *world) readers(at netip.Addr) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	if at.String() != w.at {
		w.t.Errorf("the connections to %s were counted", at)
	}
	return w.connected
}

func (w *world) connects(n int) { w.mu.Lock(); w.connected = n; w.mu.Unlock() }

func (w *world) nobodyLost() {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.lost) > 0 {
		w.t.Errorf("%d times: %s", len(w.lost), w.lost[0])
	}
}

func (w *world) network(name string) engine.Network {
	w.t.Helper()
	n, err := w.c.Network(w.t.Context(), name)
	w.must(err)
	return n
}

func (w *world) problem(text string) func() bool {
	return func() bool { r := w.report(); return r.Problem != nil && strings.Contains(*r.Problem, text) }
}

// Criterion 1.
func TestAMachineThatNeverHadTheRunner(t *testing.T) {
	w := newWorld(t)
	w.end()
	for _, c := range w.d.Containers() {
		w.must(w.c.Remove(t.Context(), c.ID, engine.Removal{Force: true}))
	}
	w.d.RemoveNetwork(leasesOf)
	w.d.RemoveNetwork(buildOf)
	w.mu.Lock()
	w.files, w.at, w.lost = routes{}, "172.18.0.1", nil // Docker's first choice
	w.mu.Unlock()
	w.start()
	w.want(wanted(control.MirrorAgent, two))
	w.eventually("the mirror", w.runsAs(control.MirrorAgent, two))
	if a := w.report().Addresses; a == nil || a.Packages != "http://172.18.0.1:47380/artifacts/registry/" || a.Images != "http://172.19.0.1:47381" {
		t.Errorf("%+v", a)
	}
	leases, build := w.network(leasesOf), w.network(buildOf)
	if leases.Driver != "bridge" || leases.Options["com.docker.network.bridge.enable_icc"] != "false" || build.Driver != "bridge" || build.Options["com.docker.network.bridge.enable_icc"] != "" {
		t.Errorf("%+v\n%+v", leases, build)
	}
	w.eventually("workspaces read through it", func() bool {
		return w.reads() == routes{artifacts: strings.ReplaceAll(throughMirror.artifacts, "172.30", "172.18")}
	})
	w.nobodyLost()
}

// Criterion 3: the networks are the same ones, and nobody reads through a mirror that is away, from the runner to the agent, to another image and back.
func TestAWorkspaceReadsAllTheTime(t *testing.T) {
	w := newWorld(t)
	leases, build := w.network(leasesOf), w.network(buildOf)
	past := func(change func()) {
		t.Helper()
		change()
		w.eventually("workspaces are led past the mirror", func() bool { return w.reads() == routes{} })
	}
	w.want(wanted(control.MirrorAgent, two))
	past(func() { w.answers("v1") })
	w.eventually("the mirror of the agent", w.runsAs(control.MirrorAgent, two))
	w.eventually("workspaces read through it", func() bool { return w.reads() == throughMirror })
	past(func() { w.want(wanted(control.MirrorAgent, one)) })
	w.eventually("the other image", w.runsAs(control.MirrorAgent, one))
	w.eventually("workspaces read through it", func() bool { return w.reads() == throughMirror })
	past(func() { w.want(wanted(control.MirrorAgent, bad)) })
	w.eventually("the one before", func() bool { return w.report().Failed != nil && w.runsAs(control.MirrorAgent, one)() })
	w.eventually("workspaces read through it", func() bool { return w.reads() == throughMirror })
	past(func() { w.want(wanted(control.MirrorRunner, one)) })
	w.eventually("no mirror of the agent", func() bool { return w.report().State == control.MirrorAbsent })
	w.goesOn(time.Minute)
	if w.reads() != (routes{}) {
		t.Error("the agent writes what is the runner's again")
	}
	if a, b := w.network(leasesOf), w.network(buildOf); a.ID != leases.ID || b.ID != build.ID {
		t.Error("a network was made anew")
	}
	w.nobodyLost()
	w.onlyOne()
}

// What reads through the mirror comes to its end before that is stopped, but nothing holds it for ever.
func TestAReadEndsBeforeTheMirrorIsStopped(t *testing.T) {
	for name, ends := range map[string]bool{"it ends": true, "it does not end": false} {
		t.Run(name, func(t *testing.T) {
			w := taken(t)
			w.eventually("workspaces read through it", func() bool { return w.reads() == throughMirror })
			w.connects(1)
			old := id(w)
			w.want(wanted(control.MirrorAgent, one))
			w.eventually("past", func() bool { return w.reads() == routes{} })
			if ends {
				w.goesOn(leaveMost / 3)
				if c, _ := w.d.Container(old); !c.State.Running {
					t.Fatal("the mirror was stopped under who reads")
				}
				w.connects(0)
			}
			w.within(leaveMost+time.Minute, "the other image", w.runsAs(control.MirrorAgent, one))
			w.nobodyLost()
		})
	}
}

func TestAResetLeadsWorkspacesPastTheMirror(t *testing.T) {
	w := taken(t)
	w.eventually("workspaces read through it", func() bool { return w.reads() == throughMirror })
	w.lacking(40)
	w.want(resetting(1))
	w.eventually("it fills", func() bool {
		return w.report().ResetWaits != nil && strings.Contains(*w.report().ResetWaits, "39 of 79")
	})
	if w.reads() != (routes{}) {
		t.Error("workspaces would read packages through a mirror that is refilling")
	}
	w.within(2*stallMax, "the reset ends without all", w.problem("ended although"))
	w.eventually("packages come through the mirror again", func() bool { return w.reads() == throughMirror })
	w.lacking(0)
	w.eventually("no problem once all repositories are held", func() bool { return w.report().Problem == nil })
	w.nobodyLost()
}

func TestRouteScriptRemovesStaleGitconfig(t *testing.T) {
	dir := t.TempDir()
	stale := filepath.Join(dir, "gitconfig")
	staleTmp := filepath.Join(dir, "gitconfig.agent.tmp")
	artifactsPath := filepath.Join(dir, "artifacts.env")
	for _, p := range []string{stale, staleTmp} {
		if err := os.WriteFile(p, []byte("[url \"http://172.30.0.1:47380/git/\"]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := strings.ReplaceAll(routeScript, toldTarget, dir)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "ARTIFACTS="+throughMirror.artifacts)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("routeScript failed: %v\n%s", err, out)
	}
	for _, p := range []string{stale, staleTmp} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s should have been deleted, stat err = %v", filepath.Base(p), err)
		}
	}
	got, err := os.ReadFile(artifactsPath)
	if err != nil {
		t.Fatalf("read artifacts.env: %v", err)
	}
	if string(got) != throughMirror.artifacts {
		t.Errorf("artifacts.env = %q, want %q", got, throughMirror.artifacts)
	}
	if _, err := os.Stat(filepath.Join(dir, "CACHEDIR.TAG")); err != nil {
		t.Errorf("CACHEDIR.TAG missing: %v", err)
	}
}

func TestAMirrorThatIsDownIsNotReadThrough(t *testing.T) {
	const checked = "registry.example/qits/qits-mirror-node-go:checked"
	w := newWorld(t)
	w.d.Publish(checked, enginetest.Image{HealthCheck: true})
	w.want(wanted(control.MirrorAgent, checked))
	w.answers("v1")
	w.eventually("the mirror of the agent", w.runsAs(control.MirrorAgent, checked))
	w.eventually("workspaces read through it", func() bool { return w.reads() == throughMirror })
	w.d.SetHealth(base, "unhealthy")
	w.within(time.Minute, "past", func() bool { return w.reads() == routes{} })
	w.d.SetHealth(base, "healthy")
	w.within(time.Minute, "through", func() bool { return w.reads() == throughMirror })
}

// The process ends right after it has led the workspaces past the mirror of the runner, and nobody wants the agent to have it any more.
func TestTheMirrorOfTheRunnerGetsItsReadersBack(t *testing.T) {
	w := newWorld(t)
	w.connects(1) // so it waits before the stop
	w.want(wanted(control.MirrorAgent, two))
	w.answers("v1")
	w.eventually("past", func() bool { return w.reads() == routes{} })
	w.end()
	if c, _ := w.d.Container(base); c.Config.Labels[labelRunnerMirror] == "" || !c.State.Running {
		t.Fatal("it was too late for this test")
	}
	w.start()
	w.want(wanted(control.MirrorRunner, two))
	w.eventually("through", func() bool { return w.reads() == throughMirror })
	w.onlyOne()
	w.nobodyLost()
}

// The same, and the next process goes on.
func TestATakeoverThatWasBrokenOffGoesOn(t *testing.T) {
	w := newWorld(t)
	w.connects(1)
	w.want(wanted(control.MirrorAgent, two))
	w.answers("v1")
	w.eventually("past", func() bool { return w.reads() == routes{} })
	w.end()
	w.connects(0)
	w.start()
	w.want(wanted(control.MirrorAgent, two))
	w.eventually("the mirror of the agent", w.runsAs(control.MirrorAgent, two))
	w.eventually("through", func() bool { return w.reads() == throughMirror })
	w.nobodyLost()
}

// A runner from before the agreement on the files may write them in the moment in which the agent leads past the mirror: it had looked for the hold before.
func TestTheRunnerWritesAtTheSameTime(t *testing.T) {
	w := taken(t)
	w.eventually("workspaces read through it", func() bool { return w.reads() == throughMirror })
	w.runs(tells+"-abc123", "app:1", nil)
	w.want(wanted(control.MirrorAgent, one))
	w.eventually("past", func() bool { return w.reads() == routes{} })
	w.goesOn(2 * leaveLeast)
	w.mu.Lock()
	w.files = throughMirror
	w.mu.Unlock()
	w.d.Exit(tells+"-abc123", 0)
	w.eventually("past again", func() bool { return w.reads() == routes{} })
	w.eventually("the other image", w.runsAs(control.MirrorAgent, one))
	w.nobodyLost()
}

// Criterion 2: whoever removes the runner may remove its networks too. They come back as they were, and the mirror goes on.
func TestANetworkThatIsGoneComesBackAsItWas(t *testing.T) {
	w := taken(t)
	mirror := id(w)
	w.must(w.c.Remove(t.Context(), "runner", engine.Removal{Force: true}))
	w.d.RemoveNetwork(leasesOf)
	w.d.RemoveNetwork(buildOf)
	w.eventually("the networks", func() bool {
		_, err := w.c.Network(t.Context(), buildOf)
		return err == nil
	})
	for name, want := range map[string]string{leasesOf: "172.30.0.1", buildOf: "172.31.0.1"} {
		if at, _ := w.network(name).Gateway(); at.String() != want {
			t.Errorf("%s has %s", name, at)
		}
	}
	w.goesOn(time.Minute)
	if id(w) != mirror || !w.runsAs(control.MirrorAgent, two)() {
		t.Error("the mirror is another one, or does not serve")
	}
}

func TestANetworkWhoseSubnetIsTaken(t *testing.T) {
	w := taken(t)
	mirror := id(w)
	w.d.RemoveNetwork(leasesOf)
	w.d.AddNetwork("somebody", "172.30.0.0/16")
	w.eventually("the word", w.problem("cannot be made again with its subnet 172.30.0.0/16"))
	if id(w) != mirror {
		t.Error("the mirror is another one")
	}
	w.d.RemoveNetwork("somebody")
	w.eventually("no word", func() bool { return w.report().Problem == nil })
}

func TestANetworkWithAnotherSubnetIsLeftAlone(t *testing.T) {
	another := func(w *world) string {
		w.d.RemoveNetwork(leasesOf)
		w.d.AddNetwork(leasesOf, "172.25.0.0/16")
		return w.network(leasesOf).ID
	}
	check := func(w *world, network, mirror string) {
		w.t.Helper()
		w.eventually("the word", w.problem("has the address 172.25.0.1, and the mirror of this node listens on 172.30.0.1"))
		w.goesOn(3 * changeWait)
		if c, _ := w.d.Container(base); c.ID != mirror || !c.State.Running || w.network(leasesOf).ID != network {
			w.t.Error("something was changed")
		}
	}
	t.Run("of the runner", func(t *testing.T) {
		w := newWorld(t)
		w.end()
		mirror, network := id(w), another(w)
		w.start()
		w.want(wanted(control.MirrorAgent, two))
		check(w, network, mirror)
		if len(w.d.Containers()) != 2 {
			t.Error("there is a claim")
		}
	})
	t.Run("of the agent", func(t *testing.T) {
		w := taken(t)
		mirror, network := id(w), another(w)
		check(w, network, mirror)
		w.eventually("past", func() bool { return w.reads() == routes{} })
		w.mu.Lock()
		w.at = "172.25.0.1"
		w.mu.Unlock()
		w.must(w.c.Remove(t.Context(), base, engine.Removal{Force: true})) // what the message says to do
		w.answers("v1")
		w.eventually("the mirror at the new address", w.runsAs(control.MirrorAgent, two))
	})
}

func TestTheWayBackWithAnotherSubnet(t *testing.T) {
	w := taken(t)
	w.d.RemoveNetwork(leasesOf)
	w.d.AddNetwork(leasesOf, "172.25.0.0/16")
	w.eventually("the word", w.problem("has the address 172.25.0.1"))
	w.want(wanted(control.MirrorRunner, two))
	w.eventually("no mirror of the agent", func() bool { return w.report().State == control.MirrorAbsent })
}

// The runner makes the network in the same moment.
func TestTheRunnerMakesTheNetworkFirst(t *testing.T) {
	w := newWorld(t)
	w.end()
	w.d.RemoveNetwork(leasesOf)
	w.d.Meanwhile("POST", "/networks/create", func() { w.d.AddNetwork(leasesOf, "172.30.0.0/16") })
	w.start()
	w.want(wanted(control.MirrorAgent, two))
	w.answers("v1")
	w.eventually("the mirror of the agent", w.runsAs(control.MirrorAgent, two))
	made := 0
	for _, call := range w.d.Calls() {
		if strings.HasPrefix(call, "POST /networks/create") {
			made++
		}
	}
	if made != 1 {
		t.Errorf("%d networks were asked for", made)
	}
}

func TestTheRunnerIsToldWhoWritesTheFiles(t *testing.T) {
	w := taken(t)
	if c, _ := w.d.Container(base); c.Config.Labels["qits.nodes.mirror.routes"] != "agent" {
		t.Errorf("%v", c.Config.Labels)
	}
}

func TestConnections(t *testing.T) {
	const table = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 01001EAC:B914 00000000:0000 0A 00000000:00000000 00:00000000 00000000 10001        0 1 1 0000000000000000 100 0 0 10 0
   1: 01001EAC:B914 05001EAC:A1B2 01 00000000:00000000 00:00000000 00000000 10001        0 2 1 0000000000000000 20 4 30 10 -1
   2: 01001EAC:B914 0200A8C0:A1B3 01 00000000:00000000 00:00000000 00000000 10001        0 3 1 0000000000000000 20 4 30 10 -1
   3: 01001EAC:B914 01001EAC:A1B4 01 00000000:00000000 00:00000000 00000000 10001        0 4 1 0000000000000000 20 4 30 10 -1
   4: 01001EAC:B914 05001EAC:A1B5 06 00000000:00000000 00:00000000 00000000     0        0 0 3 0000000000000000
   5: 01001EAC:0016 05001EAC:A1B6 01 00000000:00000000 00:00000000 00000000     0        0 5 1 0000000000000000 20 4 30 10 -1
   6: 01001FAC:B914 05001EAC:A1B7 01 00000000:00000000 00:00000000 00000000     0        0 6 1 0000000000000000 20 4 30 10 -1
`
	at := netip.MustParseAddr("172.30.0.1")
	if n := connections(strings.NewReader(table), at); n != 2 { // not the listener, the machine itself, one that has ended, another port and another address
		t.Errorf("%d", n)
	}
	if !slices.Contains([]int{0}, readers(at)) || connections(strings.NewReader(table), netip.Addr{}) != 0 {
		t.Error("there are none")
	}
}
