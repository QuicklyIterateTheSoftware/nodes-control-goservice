package mirror

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

const (
	node     = "a1b2c3d4-0000-4000-8000-000000000001"
	base     = "qits-system-runner-mirror-a1b2c3d4"
	one, two = "registry.example/qits/qits-mirror-node-go:1", "registry.example/qits/qits-mirror-node-go:2"
	bad      = "registry.example/qits/qits-mirror-node-go:bad"
	ends     = "registry.example/qits/qits-mirror-node-go:ends" // ends as soon as it runs
	idleRow  = "S"
)

// world is a node with the mirror of the runner of qits-system, and a clock that goes on by itself, much faster than the real one. It is the Host. Helpers end by themselves, and the
// mirror of each image but bad serves as soon as it runs.
type world struct {
	t   *testing.T
	d   *enginetest.Engine
	c   *engine.Client
	l   *Loop
	dir string
	// host is hostRoot (/srv/qits/qits-workspaces/node-work) and mirrorHost is mirrorRoot (/srv/qits/qits-mirror) of the machine: the helpers work on them as they do there.
	host, mirrorHost string
	srvRoot          string
	fchown           func(fd, uid, gid int) error
	end              func()

	mu      sync.Mutex
	log     bytes.Buffer
	ahead   time.Duration
	slept   time.Duration   // how long the machine was suspended
	asked   int             // how often the loop asked for the time
	sick    map[string]bool // images that do not serve
	told    []string        // each release-waits, in order
	stopped int             // how often mirror-stopped was written
	helped  map[string]bool
	scripts []string
	most    int    // how many mirrors ran at once
	news    int    // calls of Changed
	fails   string // the script whose helper fails
	// onStopTold happens once, when the steps are told of a stop.
	onStopTold func()
	stale      time.Duration
	// The mirror lacks so many of its 79 repositories.
	lacks int
	// at is the address at which the mirror answers.
	at string
	// files are what workspaces read, lost each time that they led to a mirror that did not run, and connected how many are connected to it.
	files     routes
	lost      []string
	connected int
}

func (w *world) Write(p []byte) (int, error) { w.mu.Lock(); defer w.mu.Unlock(); return w.log.Write(p) }
func (w *world) Log() *slog.Logger           { return slog.New(slog.NewTextHandler(w, nil)) }
func (w *world) StateDir() string            { return w.dir }
func (w *world) Changed()                    { w.mu.Lock(); w.news++; w.mu.Unlock() }
func (w *world) changes() int                { w.mu.Lock(); defer w.mu.Unlock(); return w.news }
func (w *world) Now() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked++
	return w.time()
}

// time is Now for who has the lock.
func (w *world) time() time.Time { return suspended(time.Now().Add(w.ahead), w.slept) }

// suspended is what time.Now says after a machine was suspended: the clock on the wall has gone on, and the monotonic one of the same time.Time has not (CLOCK_MONOTONIC of Linux). No
// function of the package time makes such a value, so this writes the seconds, which are the bits from 30 on of the first word (time.Time, with hasMonotonic).
func suspended(t time.Time, d time.Duration) time.Time {
	*(*uint64)(unsafe.Pointer(&t)) += uint64(d/time.Second) << 30
	return t
}

// suspends lets the machine sleep, for whole seconds. The loop and Docker do nothing meanwhile.
func (w *world) suspends(d time.Duration) { w.mu.Lock(); w.slept += d; w.mu.Unlock() }
func (w *world) later(d time.Duration)    { w.mu.Lock(); w.ahead += d; w.mu.Unlock() }
func (w *world) Open(c *control.WantedContainer) (containers.Secrets, error) {
	return containers.Secrets{Values: map[string]string{"QITS_MIRROR_NODE_CLIENT_SECRET": "hush-hush"}, Login: &containers.Login{Username: "me", Password: "hush-hush"}}, nil
}

func newWorld(t *testing.T) *world {
	t.Helper()
	srvRoot := filepath.Join(t.TempDir(), "srv")
	if err := os.Mkdir(srvRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, d: enginetest.New(t), dir: t.TempDir(), host: t.TempDir(), mirrorHost: t.TempDir(), srvRoot: srvRoot, fchown: func(int, int, int) error { return nil }, sick: map[string]bool{bad: true, ends: true}, at: "172.30.0.1", files: throughMirror, helped: map[string]bool{}, end: func() {}}
	w.c = engine.New(w.d.Socket)
	w.d.AddNetwork("qits-system-runner-leases-a1b2c3d4", "172.30.0.0/16")
	w.d.AddNetwork("qits-system-runner-build-a1b2c3d4", "172.31.0.0/16")
	w.d.Load(one, enginetest.Image{})
	w.d.Load("app:1", enginetest.Image{})
	for _, image := range []string{two, bad, ends} {
		w.d.Publish(image, enginetest.Image{Login: &enginetest.Login{Username: "me", Password: "hush-hush"}})
	}
	w.runs("runner", "app:1", map[string]string{labelRunnerProcess: node, labelRunnerVersion: "v1"})
	w.runnersMirror()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.lives(ctx) }()
	t.Cleanup(func() { w.end(); cancel(); <-done })
	w.start()
	return w
}

func (w *world) must(err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) runs(name, image string, labels map[string]string, mounts ...engine.Mount) string {
	w.t.Helper()
	return w.runsSpec(engine.Spec{Name: name, Image: image, Labels: labels, Mounts: mounts})
}

// runnersMirror is that of the runner of qits-system, with its environment as Environment there makes it.
func (w *world) runnersMirror() string {
	w.t.Helper()
	return w.runsSpec(engine.Spec{Name: base, Image: one, Labels: map[string]string{labelRunnerMirror: "0123"}, Env: []string{"QITS_MIRROR_NODE_GITHOST_URL=https://githost.example/git",
		"QITS_MIRROR_NODE_BIND_ADDRESS=172.30.0.1", "QITS_MIRROR_NODE_GIT=true", "QITS_MIRROR_NODE_ARTIFACTS=true", "QITS_MIRROR_NODE_IMAGES_BIND_ADDRESS=172.31.0.1"}})
}

func (w *world) runsSpec(spec engine.Spec) string {
	w.t.Helper()
	id, _, err := w.c.Create(w.t.Context(), spec)
	w.must(err)
	_, err = w.c.Start(w.t.Context(), id)
	w.must(err)
	return id
}

// lives ends the helpers and counts the mirrors, all the time.
func (w *world) lives(ctx context.Context) {
	for ; ctx.Err() == nil; time.Sleep(200 * time.Microsecond) {
		mirrors := 0
		for _, c := range w.d.Containers() {
			if !c.State.Running {
				continue
			}
			if c.Config.HostConfig.NetworkMode == "host" || c.Config.Labels[labelRunnerMirror] != "" {
				mirrors++
			}
			if c.Config.Image == ends && c.Config.Labels[labelHelper] == "" && !c.State.Restarting {
				w.d.ExitIfRunning(c.ID, 1)
			}
			if c.Config.Labels[labelHelper] == "" {
				continue
			}
			code := 0
			var then func()
			w.mu.Lock()
			if w.fails != "" && c.Config.Entrypoint[2] == w.fails {
				code = 1
			}
			if !w.helped[c.ID] {
				w.helped[c.ID] = true
				if script := c.Config.Entrypoint[2]; code == 0 {
					switch {
					case strings.Contains(script, "cd "+hostRoot+"\n"):
						code = w.onHost(script)
					case strings.Contains(script, "cd "+mirrorRoot+"\n"):
						code = w.onMirrorHost(script)
					}
				}
				w.scripts = append(w.scripts, c.Config.Entrypoint[2])
				for _, e := range c.Config.Env {
					if text, ok := strings.CutPrefix(e, "GITCONFIG="); ok && code == 0 {
						w.files.git = text
					}
					if text, ok := strings.CutPrefix(e, "ARTIFACTS="); ok && code == 0 {
						w.files.artifacts = text
					}
					if text, ok := strings.CutPrefix(e, "WAITS="); ok {
						w.told = append(w.told, text)
					}
					if text, ok := strings.CutPrefix(e, "STOPPED="); ok && text != "-" {
						w.stopped++
						then, w.onStopTold = w.onStopTold, nil
					}
				}
			}
			w.mu.Unlock()
			if then != nil {
				then()
			}
			w.d.ExitIfRunning(c.ID, code)
		}
		all := w.d.Containers()
		w.mu.Lock()
		if w.files != (routes{}) && !slices.ContainsFunc(all, func(c enginetest.Container) bool { return c.Name == base && c.State.Running }) {
			w.lost = append(w.lost, "a workspace reads through a mirror that does not run")
		}
		w.most = max(w.most, mirrors)
		w.mu.Unlock()
	}
}

// onHost runs a script of a helper on the directory that stands for that of the machine, and tells Docker when the directory of the repositories is another one than before.
func (w *world) onHost(script string) int {
	at := filepath.Join(w.host, "mirror/githost")
	before, _ := os.Open(at) // open, so that no other one gets its number
	defer before.Close()
	// Only root can chown, and not every machine has flock.
	out, err := exec.Command("sh", "-c", "chown() { :; }\nflock() { :; }\n"+strings.ReplaceAll(script, hostRoot, w.host)).CombinedOutput()
	if err != nil {
		w.t.Errorf("a helper on the machine: %v: %s", err, out)
		return 1
	}
	now, err := os.Stat(at)
	if err != nil {
		w.t.Error(err)
		return 1
	}
	if before != nil {
		if was, err := before.Stat(); err != nil || !os.SameFile(was, now) {
			w.d.ReplaceDirectory(directory)
		}
	} else {
		w.d.SetPath(directory, fs.ModeDir)
	}
	return 0
}

// onMirrorHost runs a helper script on mirrorRoot (/srv/qits/qits-mirror) and registers the created directories in the fake engine.
func (w *world) onMirrorHost(script string) int {
	out, err := exec.Command("sh", "-c", "chown() { :; }\n"+strings.ReplaceAll(script, mirrorRoot, w.mirrorHost)).CombinedOutput()
	if err != nil {
		w.t.Errorf("a mirrorRoot helper on the machine: %v: %s", err, out)
		return 1
	}
	for _, p := range []string{packagesDirectory, imagesDirectory, toldDirectory} {
		w.d.SetPath(p, fs.ModeDir)
	}
	return 0
}

// ready is the mirror's answer: that of the container that has its name.
func (w *world) ready(_ context.Context, url string) (bool, string) {
	c, ok := w.d.Container(base)
	w.mu.Lock()
	defer w.mu.Unlock()
	if !ok || !c.State.Running || w.sick[c.Config.Image] || !strings.HasPrefix(url, "http://"+w.at+":47380/ready/") {
		return false, "it does not answer"
	}
	if w.lacks > 0 && strings.HasSuffix(url, "/git") {
		return false, fmt.Sprintf("initial sync: %d of 79 repositories held", 79-w.lacks)
	}
	return true, ""
}

func (w *world) start() {
	w.l = newLoop(w, Options{Docker: engine.New(w.d.Socket), Tick: time.Millisecond, Poll: time.Millisecond, Ready: w.ready, Readers: w.readers, Stale: w.stale, SrvRoot: w.srvRoot, Fchown: w.fchown})
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func(l *Loop) { defer close(ended); _ = l.Run(ctx) }(w.l)
	w.end = sync.OnceFunc(func() { cancel(); <-ended })
}

func (w *world) restart() { w.end(); w.start() }

func wanted(manager, image string) *control.WantedMirror {
	sealed := "c2VhbGVk"
	return &control.WantedMirror{Manager: manager, Image: image, Environment: map[string]string{"QITS_MIRROR_NODE_GITHOST_URL": "https://githost.example/git", "QITS_MIRROR_NODE_CLIENT_ID": "me", "QITS_MIRROR_NODE_PORT": "1"},
		SecretNames: []string{"QITS_MIRROR_NODE_CLIENT_SECRET"}, Sealed: &sealed, SealedFor: &sealed}
}

func (w *world) want(m *control.WantedMirror) {
	w.l.Take(&control.WantedList{Network: control.ContainerNetwork{ID: node}, Mirror: m})
}

// answers is the runner of qits-system, which leaves the mirror to the claim.
func (w *world) answers(version string) {
	w.t.Helper()
	w.eventually("the claim", func() bool { _, ok := w.d.Container(base + "-next"); return ok })
	c, _ := w.d.Container(base + "-next")
	_ = w.c.RemoveVolume(w.t.Context(), "qits-system-runner-mirror-guest-a1b2c3d4")
	_, err := w.c.CreateVolume(w.t.Context(), "qits-system-runner-mirror-guest-a1b2c3d4", map[string]string{labelRunnerVersion: version, labelClaim: c.ID[:12]})
	w.must(err)
}

// hangs is the real time after which a test gives up. It is only for a loop that hangs: what a test says about time, it says by the clock of the world.
const hangs = time.Minute

// steps lets the clock go on by d once the loop has asked for the time since the last step. So the clock is never faster than the loop, however slow the machine is.
func (w *world) steps(d time.Duration) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.asked == 0 {
		return false
	}
	w.asked = 0
	w.ahead += d
	return true
}

func (w *world) eventually(what string, ok func() bool) {
	w.t.Helper()
	w.waits(what, 200*time.Millisecond, ok)
}

func (w *world) waits(what string, step time.Duration, ok func() bool) {
	w.t.Helper()
	for end := time.Now().Add(hangs); !ok(); time.Sleep(time.Millisecond) {
		w.steps(step)
		if time.Now().After(end) {
			w.mu.Lock()
			defer w.mu.Unlock()
			var there []string
			for _, c := range w.d.Containers() {
				there = append(there, c.Name+" "+c.Config.Image+" "+c.State.Status)
			}
			w.t.Fatalf("never: %s\n%s\n%+v\n%s", what, strings.Join(there, "\n"), w.l.report, w.log.String())
		}
	}
}

// within is eventually, but before the clock has gone on for so long. It may be long: the steps grow with it.
func (w *world) within(most time.Duration, what string, ok func() bool) {
	w.t.Helper()
	w.mu.Lock()
	from := w.ahead
	w.mu.Unlock()
	w.waits(what, min(most/600, 5*time.Second), func() bool {
		if ok() {
			return true
		}
		w.mu.Lock()
		gone := w.ahead - from
		w.mu.Unlock()
		if gone > most {
			w.t.Fatalf("not within %s: %s", most, what)
		}
		return false
	})
}

// goesOn lets looks pass.
func (w *world) goesOn(d time.Duration) {
	w.t.Helper()
	for end := time.Now().Add(hangs); d > 0; time.Sleep(time.Millisecond) {
		if w.steps(5 * time.Second) {
			d -= 5 * time.Second
			end = time.Now().Add(hangs)
		} else if time.Now().After(end) {
			w.t.Fatal("the loop does not go on")
		}
	}
}

func (w *world) report() control.ReportedMirror {
	var r control.ContainersReport
	w.l.Add(&r)
	if r.Mirror == nil {
		return control.ReportedMirror{}
	}
	return *r.Mirror
}

func (w *world) runsAs(manager, image string) func() bool {
	return func() bool {
		r := w.report()
		return r.Manager == manager && r.State == control.MirrorServes && r.Image != nil && *r.Image == image && r.Replacement == nil
	}
}

func (w *world) last() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.told) == 0 {
		return "nothing"
	}
	return w.told[len(w.told)-1]
}

// taken is a node whose mirror the agent has.
func taken(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	w.want(wanted(control.MirrorAgent, two))
	w.answers("v1")
	w.eventually("the mirror of the agent", w.runsAs(control.MirrorAgent, two))
	return w
}

func (w *world) onlyOne() {
	w.t.Helper()
	for _, name := range []string{base + "-next", base + "-before"} {
		w.eventually("no "+name, func() bool { _, ok := w.d.Container(name); return !ok })
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.most > 1 {
		w.t.Errorf("%d mirrors ran at once", w.most)
	}
}

func TestANodeThatWasNeverSwitchedIsOnlyLookedAt(t *testing.T) {
	w := newWorld(t)
	before, _ := w.d.Container(base)
	w.want(nil)
	w.eventually("the report", w.runsAs(control.MirrorRunner, one))
	w.goesOn(time.Minute)
	r := w.report()
	if r.Addresses == nil || *r.Addresses != (control.MirrorAddresses{Git: "http://172.30.0.1:47380/git/", Packages: "http://172.30.0.1:47380/artifacts/registry/", Images: "http://172.31.0.1:47381"}) ||
		!r.Serves.All() || r.StatusVolume != "qits-system-runner-node-git-a1b2c3d4" || r.Directory != directory || r.Problem != nil {
		t.Errorf("%+v", r)
	}
	for _, call := range w.d.Calls() {
		if strings.HasPrefix(call, "POST /containers/") && strings.HasSuffix(call, "/stop") || strings.HasPrefix(call, "DELETE") {
			t.Errorf("it was only to look: %s", call)
		}
	}
	if now, _ := w.d.Container(base); now.ID != before.ID || w.last() != "nothing" {
		t.Error("something was changed")
	}

	w.want(wanted(control.MirrorRunner, two)) // switched back before it ever was the agent's
	w.goesOn(time.Minute)
	if now, _ := w.d.Container(base); now.ID != before.ID || len(w.d.Containers()) != 2 {
		t.Error("something was changed")
	}
}

func TestTheAgentTakesTheMirrorOnceTheRunnerLeavesIt(t *testing.T) {
	w := newWorld(t)
	old, _ := w.d.Container(base)
	w.want(wanted(control.MirrorAgent, two))
	w.eventually("the claim", func() bool { _, ok := w.d.Container(base + "-next"); return ok })
	w.answers("v0") // the answer of another version than the one that runs
	w.goesOn(time.Minute)
	if now, _ := w.d.Container(base); now.ID != old.ID || !now.State.Running {
		t.Fatal("the mirror was taken without an answer")
	}
	if r := w.report(); r.Replacement == nil || !strings.Contains(r.Replacement.Waits, "another version") {
		t.Errorf("%+v", r.Replacement)
	}

	w.answers("v1")
	w.eventually("the mirror of the agent", w.runsAs(control.MirrorAgent, two))
	w.onlyOne()
	c, _ := w.d.Container(base)
	h := c.Config.HostConfig
	if c.Config.User != mirrorUser || h.NetworkMode != "host" || h.Memory != 512<<20 || h.RestartPolicy.Name != "unless-stopped" || len(h.Mounts) != 3 ||
		h.Mounts[0].Type != "bind" || h.Mounts[0].Source != directory || h.Mounts[0].Target != gitTarget ||
		h.Mounts[1].Type != "bind" || h.Mounts[1].Source != packagesDirectory || h.Mounts[1].Target != packagesTarget ||
		h.Mounts[2].Type != "bind" || h.Mounts[2].Source != imagesDirectory || h.Mounts[2].Target != imagesTarget {
		t.Errorf("user=%q %+v", c.Config.User, h)
	}
	for _, e := range []string{"QITS_MIRROR_NODE_BIND_ADDRESS=172.30.0.1", "QITS_MIRROR_NODE_PORT=47380", "QITS_MIRROR_NODE_IMAGES_BIND_ADDRESS=172.31.0.1", "QITS_MIRROR_NODE_IMAGES_PORT=47381",
		"QITS_MIRROR_NODE_GIT=true", "QITS_MIRROR_NODE_ARTIFACTS=true", "QITS_MIRROR_NODE_IMAGES=true", "QITS_MIRROR_NODE_CLIENT_SECRET=hush-hush"} {
		if !slices.Contains(c.Config.Env, e) {
			t.Errorf("no %s", e)
		}
	}
	for _, tagPath := range []string{
		filepath.Join(w.host, "mirror/githost/CACHEDIR.TAG"),
		filepath.Join(w.mirrorHost, "artifacts/CACHEDIR.TAG"),
		filepath.Join(w.mirrorHost, "images/CACHEDIR.TAG"),
		filepath.Join(w.mirrorHost, "node-git/CACHEDIR.TAG"),
	} {
		raw, err := os.ReadFile(tagPath)
		if err != nil || !strings.HasPrefix(string(raw), "Signature: 8a477f597d28d172789f06886806bc55\n") {
			t.Errorf("cache tag at %s: %v %q", tagPath, err, raw)
		}
	}
	if login, _ := w.d.PulledWith(two); login.Username != "me" {
		t.Error("it was pulled without the login")
	}
	w.eventually("the steps go on", func() bool { return w.last() == "" })
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped != 1 || !strings.Contains(w.told[0], holdReason) {
		t.Errorf("%d stops were told, and %q", w.stopped, w.told)
	}
	if strings.Contains(w.log.String(), "hush") {
		t.Error("the log has a secret")
	}
}

func TestNoStepLosesItsMirror(t *testing.T) {
	daemon := []string{"10", "1", "S", stepDaemon}
	for name, labels := range map[string]map[string]string{
		"a lease":                  {labelLease: "l1", labelSlotType: slotRelease},
		"a container of the agent": {labelNode: "c1"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.runs("release", "app:1", labels)
			w.d.SetProcesses("release", daemon, []string{"11", "10", "S", "sh -c build"})
			old, _ := w.d.Container(base)
			w.want(wanted(control.MirrorAgent, two))
			w.answers("v1")
			w.goesOn(30 * time.Minute)
			if now, _ := w.d.Container(base); now.ID != old.ID {
				t.Fatal("the mirror went under a step")
			}
			if r := w.report(); r.Replacement == nil || r.Replacement.Waits != "a step runs in release" || r.Replacement.Until == nil {
				t.Errorf("%+v", r.Replacement)
			}
			if last := w.last(); last != "nothing" && last != "" {
				t.Errorf("steps were held up: %s", last)
			}
			w.d.SetProcesses("release", daemon)
			w.eventually("the swap", w.runsAs(control.MirrorAgent, two))
			w.onlyOne()
		})
	}
}

func TestANodeWithoutAnIdleMomentIsDrained(t *testing.T) {
	w := newWorld(t)
	w.runs("lease", "app:1", map[string]string{labelLease: "l1", labelSlotType: slotImageBuild})
	w.want(wanted(control.MirrorAgent, two))
	w.answers("v1")
	w.eventually("the wait", func() bool { r := w.report(); return r.Replacement != nil && r.Replacement.Until != nil })
	w.goesOn(time.Minute)
	w.later(idleWait)
	w.eventually("the hold", func() bool { return strings.Contains(w.last(), holdReason) })
	w.eventually("the volume", func() bool { return slices.Contains(w.d.VolumeNames(), "qits-system-runner-mirror-hold-a1b2c3d4") })
	hold, err := w.c.Volume(t.Context(), "qits-system-runner-mirror-hold-a1b2c3d4")
	if until, bad := time.Parse(time.RFC3339, hold.Labels[labelUntil]); err != nil || bad != nil || until.Before(w.Now()) {
		t.Errorf("%+v, %v", hold, err)
	}
	w.d.Exit("lease", 0)
	w.eventually("the swap", w.runsAs(control.MirrorAgent, two))
	w.onlyOne()
	w.eventually("no hold", func() bool { return !slices.Contains(w.d.VolumeNames(), "qits-system-runner-mirror-hold-a1b2c3d4") })
}

func TestAnImageThatDoesNotServeGoesAndTheOneBeforeComesBack(t *testing.T) {
	w := taken(t)
	good, _ := w.d.Container(base)
	w.want(wanted(control.MirrorAgent, bad))
	w.eventually("the way back", func() bool { r := w.report(); return r.Failed != nil && r.State == control.MirrorServes })
	w.onlyOne()
	now, _ := w.d.Container(base)
	if r := w.report(); now.ID != good.ID || !now.State.Running || r.Failed.Image != bad || r.Problem == nil {
		t.Errorf("%+v", r)
	}
	w.eventually("the steps go on", func() bool { return w.last() == "" })
	w.restart()
	w.want(wanted(control.MirrorAgent, bad))
	w.goesOn(10 * time.Minute)
	if again, _ := w.d.Container(base); again.ID != good.ID || again.State.StartedAt != now.State.StartedAt {
		t.Error("it was tried again at once")
	}
	w.want(wanted(control.MirrorAgent, one)) // another image is not held up by it
	w.eventually("another image", w.runsAs(control.MirrorAgent, one))
	w.onlyOne()
}

func TestAFirstMirrorThatDoesNotServeLeavesThatOfTheRunner(t *testing.T) {
	w := newWorld(t)
	old, _ := w.d.Container(base)
	w.want(wanted(control.MirrorAgent, bad))
	w.answers("v1")
	w.eventually("the way back", func() bool {
		r := w.report()
		return r.Failed != nil && r.Manager == control.MirrorRunner && r.State == control.MirrorServes
	})
	w.onlyOne() // no claim is there any more, so the runner has its mirror again
	if now, _ := w.d.Container(base); now.ID != old.ID {
		t.Error("it is another one")
	}
}

func TestTheWayBackToTheRunner(t *testing.T) {
	w := taken(t)
	volumes := w.d.VolumeNames()
	w.d.Crash() // Docker is away for a moment, which changes nothing
	w.goesOn(time.Minute)
	w.d.Up()
	w.eventually("the mirror again", w.runsAs(control.MirrorAgent, two))

	_, err := w.c.Stop(t.Context(), "runner", 0)
	w.must(err)
	w.want(wanted(control.MirrorRunner, two))
	w.eventually("the refusal", func() bool {
		r := w.report()
		return r.Problem != nil && strings.Contains(*r.Problem, "the runner of qits-system does not run here")
	})
	if !w.runsAs(control.MirrorAgent, two)() {
		t.Errorf("%+v", w.report())
	}
	_, err = w.c.Start(t.Context(), "runner")
	w.must(err)
	w.eventually("no container of the agent", func() bool { return w.report().State == control.MirrorAbsent })
	w.onlyOne()
	if !strings.Contains(w.last(), notServedText) {
		t.Errorf("the steps were told %q", w.last())
	}
	for _, v := range volumes {
		if strings.Contains(v, "mirror-git") || strings.Contains(v, "artifacts") || strings.Contains(v, "images") {
			if !slices.Contains(w.d.VolumeNames(), v) {
				t.Errorf("%s is gone", v)
			}
		}
	}
	w.goesOn(5 * time.Minute)
	if len(w.d.Containers()) != 1 {
		t.Error("the agent made something again")
	}
}

// A service of before says nothing of the mirror: that is no word to give it back.
func TestWithoutAWordTheMirrorStays(t *testing.T) {
	w := taken(t)
	c, _ := w.d.Container(base)
	w.restart()
	w.want(nil)
	w.eventually("the look", func() bool { return w.report().Problem != nil })
	_, err := w.c.Stop(t.Context(), base, 0)
	w.must(err)
	w.eventually("it runs again", w.runsAs(control.MirrorAgent, two))
	if now, _ := w.d.Container(base); now.ID != c.ID {
		t.Error("it is another one")
	}
}

// The process may end after each step of a swap, and the next one has one mirror again.
func TestASwapThatWasBrokenOff(t *testing.T) {
	stop := func(w *world) { _, err := w.c.Stop(w.t.Context(), base, 0); w.must(err) }
	away := func(w *world) { stop(w); w.must(w.c.Rename(w.t.Context(), base, base+"-before")) }
	for name, breaks := range map[string]func(w *world){
		"stopped": stop,
		"away":    away,
		"renamed": func(w *world) { away(w); w.must(w.c.Rename(w.t.Context(), base+"-next", base)) },
		"no next": func(w *world) { away(w); w.must(w.c.Remove(w.t.Context(), base+"-next", engine.Removal{})) },
	} {
		t.Run(name, func(t *testing.T) {
			w := taken(t)
			w.runs("lease", "app:1", map[string]string{labelLease: "l1", labelSlotType: slotImageBuild}) // so the next one only waits
			w.want(wanted(control.MirrorAgent, one))
			w.eventually("the next one", func() bool { _, ok := w.d.Container(base + "-next"); return ok })
			w.end()
			breaks(w)
			w.start()
			w.want(wanted(control.MirrorAgent, one))
			if name == "no next" || name == "stopped" { // the one that was there runs again until the build has ended
				w.goesOn(time.Minute)
				w.d.Exit("lease", 0)
			}
			w.eventually("the wanted one", w.runsAs(control.MirrorAgent, one))
			w.onlyOne()
		})
	}
}

func TestAResetWaitsForWhoMountsThePart(t *testing.T) {
	w := taken(t)
	w.runs("work", "app:1", nil, engine.Mount{Volume: "qits-system-runner-mirror-git-a1b2c3d4", Target: "/git"})
	m := wanted(control.MirrorAgent, two)
	m.Resets = control.MirrorResets{Git: 1, Images: 2}
	w.want(m)
	w.eventually("the wait", func() bool { r := w.report(); return r.ResetWaits != nil && strings.Contains(*r.ResetWaits, "work") })
	w.must(w.c.Remove(t.Context(), "work", engine.Removal{Force: true}))
	w.eventually("the resets", func() bool { return w.report().Resets == m.Resets && w.runsAs(control.MirrorAgent, two)() })
	w.mu.Lock()
	defer w.mu.Unlock()
	if !slices.Contains(w.scripts, emptyGitScript) || !slices.Contains(w.scripts, emptyScript) || w.most > 1 {
		t.Errorf("%d mirrors at once, %d scripts", w.most, len(w.scripts))
	}
}

func TestAContainerOfSomebodyElseStays(t *testing.T) {
	w := newWorld(t)
	w.must(w.c.Remove(t.Context(), base, engine.Removal{Force: true}))
	id := w.runs(base, "app:1", nil)
	w.want(wanted(control.MirrorAgent, two))
	w.eventually("the report", func() bool { r := w.report(); return r.Manager == control.MirrorForeign && r.Problem != nil })
	w.goesOn(time.Minute)
	if now, _ := w.d.Container(base); now.ID != id || len(w.d.Containers()) != 2 {
		t.Error("it was touched")
	}
}

func TestSteps(t *testing.T) {
	daemon := []string{"7", "1", "Sl", stepDaemon}
	shell := []string{"1", "0", "Ss", "/sbin/docker-init -- sh -c x"}
	for name, c := range map[string]struct {
		rows         [][]string
		strict, open string
	}{
		"idle":             {[][]string{shell, daemon}, "", ""},
		"a step":           {[][]string{daemon, {"9", "7", "R", "git fetch"}}, "a step", "a step"},
		"a zombie":         {[][]string{daemon, {"9", "7", "Z", "git"}}, "", ""},
		"left by a step":   {[][]string{daemon, {"9", "1", "S", "gradle"}}, "", ""},
		"kept open":        {[][]string{{"5", "1", "S", keepsOpen}}, "", ""},
		"without a daemon": {[][]string{shell, {"9", "1", "S", "make"}}, "a process without a step daemon", ""},
		"threads are left": {[][]string{daemon, {"9", "7", "Zl", "git"}}, "a step", "a step"},
	} {
		if strict, open := step(c.rows, true), step(c.rows, false); strict != c.strict || open != c.open {
			t.Errorf("%s: %q and %q", name, strict, open)
		}
	}
}

func TestReady(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ready/git" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		if r.URL.Path == "/ready/images" {
			_, _ = w.Write([]byte("not ready: initial sync: 40 of 79 repositories held\n"))
		}
	}))
	defer s.Close()
	got := map[string]string{}
	for _, url := range []string{s.URL + "/ready/git", s.URL + "/ready/images", s.URL + "/ready/artifacts", "http://127.0.0.1:1/"} {
		ok, why := ready(t.Context(), url)
		got[strings.TrimPrefix(url, s.URL)] = fmt.Sprint(ok, " ", why)
	}
	if !maps.Equal(got, map[string]string{"/ready/git": "true ", "/ready/images": "false initial sync: 40 of 79 repositories held", "/ready/artifacts": "false 503 Service Unavailable",
		"http://127.0.0.1:1/": "false it does not answer"}) {
		t.Error(got)
	}
}

const gitVolume = "qits-system-runner-mirror-git-a1b2c3d4"

// The preparer of qits-release mounts all repositories for as long as its lease runs (nodes-89).
func TestAResetOfGitDoesNotWaitForAnIdleReleaseContainer(t *testing.T) {
	daemon := []string{"10", "1", "S", stepDaemon}
	w := taken(t)
	git := engine.Mount{Volume: gitVolume, Target: "/qits-node-git", ReadOnly: true}
	lease := map[string]string{labelLease: "l1", labelSlotType: slotRelease}
	preparer := w.runs("preparer", "app:1", lease, git)
	other := w.runs("other", "app:1", map[string]string{labelLease: "l2", labelSlotType: slotRelease})
	w.d.SetProcesses("preparer", daemon, []string{"11", "10", "S", "sh -c prepare"})
	w.d.SetProcesses("other", daemon)
	m := wanted(control.MirrorAgent, two)
	m.Resets.Git = 1
	w.want(m)
	w.eventually("the wait", func() bool {
		r := w.report()
		return r.ResetWaits != nil && strings.Contains(*r.ResetWaits, "a step runs in")
	})
	w.goesOn(30 * time.Minute) // longer than a change waits
	if _, there := w.d.Container(preparer); !there || w.report().Resets.Git != 0 {
		t.Fatal("a running step was cut off")
	}

	repository, linked := filepath.Join(w.host, "mirror/githost/p1/demo.git"), filepath.Join(w.host, "workspaces/pack")
	w.must(os.MkdirAll(repository, 0o755))
	w.must(os.WriteFile(filepath.Join(repository, "pack"), []byte("objects"), 0o600))
	w.must(os.Link(filepath.Join(repository, "pack"), linked))
	served := false
	w.d.Meanwhile("DELETE", "/containers/"+preparer, func() { served = w.report().Serves.All() })
	stops := w.stops()

	w.d.SetProcesses("preparer", daemon)
	w.eventually("the reset", func() bool { return w.report().Resets.Git == 1 && w.runsAs(control.MirrorAgent, two)() })
	if _, there := w.d.Container(preparer); there {
		t.Error("the preparer goes on with repositories that are gone")
	}
	if !served {
		t.Error("the preparer was removed before the mirror served: the next one would be without the repositories")
	}
	if n := w.stops() - stops; n != 1 || w.emptied(emptyGitScript) != 1 {
		t.Errorf("it took %d stops, and the repositories were emptied %d times", n, w.emptied(emptyGitScript))
	}
	if _, err := os.Stat(repository); !os.IsNotExist(err) {
		t.Errorf("the repository is still there: %v", err)
	}
	if raw, err := os.ReadFile(linked); err != nil || string(raw) != "objects" {
		t.Errorf("a workspace lost what it has linked: %q, %v", raw, err)
	}
	if c, _ := w.d.Container(other); !c.State.Running {
		t.Error("a container that mounts nothing of it was ended")
	}
	w.eventually("the steps go on", func() bool { return w.last() == "" })
}

// The wait of a reset has an end, too, although every look finds the mirror as it is to be.
func TestAResetOnANodeWithoutAnIdleMoment(t *testing.T) {
	w := taken(t)
	w.runs("lease", "app:1", map[string]string{labelLease: "l1", labelSlotType: slotImageBuild})
	m := wanted(control.MirrorAgent, two)
	m.Resets.Packages = 1
	w.want(m)
	w.eventually("the wait", func() bool { return w.report().ResetWaits != nil })
	w.later(resetWait)
	w.eventually("the hold", func() bool { return strings.Contains(w.last(), holdReason) })
	w.later(drainMax)
	w.eventually("the reset", func() bool { return w.report().Resets.Packages == 1 })
}

// Without the runner nobody makes the container of a lease anew.
func TestAResetEndsNoReleaseContainerThatNobodyMakesAnew(t *testing.T) {
	w := taken(t)
	id := w.runs("preparer", "app:1", map[string]string{labelLease: "l1", labelSlotType: slotRelease}, engine.Mount{Volume: gitVolume, Target: "/qits-node-git"})
	w.d.SetProcesses("preparer", []string{"10", "1", "S", stepDaemon})
	_, err := w.c.Stop(t.Context(), "runner", 0)
	w.must(err)
	m := wanted(control.MirrorAgent, two)
	m.Resets.Git = 1
	w.want(m)
	w.eventually("the wait", func() bool {
		r := w.report()
		return r.ResetWaits != nil && strings.Contains(*r.ResetWaits, "preparer")
	})
	w.goesOn(5 * time.Minute)
	if c, _ := w.d.Container(id); !c.State.Running || w.report().Resets.Git != 0 {
		t.Error("it was ended")
	}
}

// requested is a container that consumer has requested of the control service, with all repositories. Its processes are below Docker's own first one.
func (w *world) requested(name, consumer string, processes ...[]string) string {
	w.t.Helper()
	id := w.runs(name, "app:1", map[string]string{labelNode: "c-" + name, labelConsumer: consumer}, engine.Mount{Directory: directory, Target: "/qits-node-git", ReadOnly: true, Create: true})
	w.processes(name, processes...)
	return id
}

func (w *world) processes(name string, rows ...[]string) {
	w.d.SetProcesses(name, append([][]string{{"9", "1", "Ss", "/sbin/docker-init -- /bin/sh -c cd /work"}}, rows...)...)
}

// daemon is a step daemon that is the command of its container.
var daemon = []string{"10", "9", "Sl", stepDaemon}

func (w *world) there(id string) bool { c, ok := w.d.Container(id); return ok && c.State.Running }

// Those that qits-release has requested of the control service go as well, and it needs no runner for that (nodes-114).
func TestAResetOfGitEndsAnIdleReleaseContainerOfTheControlService(t *testing.T) {
	w := taken(t)
	preparer, idle := w.requested("nodes-preparer", releases, daemon, []string{"11", "10", "S", "sh -c prepare"}), w.requested("nodes-request", releases, daemon)
	_, err := w.c.Stop(t.Context(), "runner", 0)
	w.must(err)
	w.want(resetting(1))
	w.eventually("the wait", w.waitsFor("a step runs in nodes-preparer"))
	w.goesOn(30 * time.Minute)
	if !w.there(preparer) || !w.there(idle) || w.report().Resets.Git != 0 {
		t.Fatal("a running step was cut off")
	}
	served := false
	w.d.Meanwhile("DELETE", "/containers/"+preparer, func() { served = w.report().Serves.All() })
	w.processes("nodes-preparer", daemon)
	w.eventually("the reset", func() bool { return w.report().Resets.Git == 1 && w.runsAs(control.MirrorAgent, two)() })
	if w.there(preparer) || w.there(idle) {
		t.Error("it goes on with repositories that are gone")
	}
	if !served {
		t.Error("it was removed before the mirror served")
	}
	w.eventually("the steps go on", func() bool { return w.last() == "" })
}

// Nothing else is ever removed: the reset waits, and says for what.
func TestAResetEndsNoOtherContainerOfTheControlService(t *testing.T) {
	for name, one := range map[string]struct {
		consumer  string
		processes [][]string
	}{
		"a workspace":                             {"qits-workspaces", [][]string{{"10", "9", "Ss", "/usr/local/bin/qits-workspace-daemon"}}},
		"a workspace with a step daemon":          {"qits-workspaces", [][]string{daemon}},
		"one of somebody else with a step daemon": {"qits-release-2", [][]string{daemon}},
		"one without a step daemon":               {releases, [][]string{{"10", "9", "S", "sleep infinity"}}},
		"one whose step daemon has ended":         {releases, [][]string{{"10", "9", "Z", stepDaemon}}},
		"an image builder":                        {releases, [][]string{{"10", "9", "Ss", "/bin/bash -c builder"}, {"11", "10", "S", "/bin/bash -c builder"}, {"12", "11", "Sl", stepDaemon}, {"13", "10", "Sl", "buildkitd"}}},
	} {
		t.Run(name, func(t *testing.T) {
			w := taken(t)
			id, stops := w.requested("nodes-other", one.consumer, one.processes...), w.stops()
			w.want(resetting(1))
			w.eventually("the wait", w.waitsFor("it waits for the end of nodes-other"))
			w.goesOn(3 * time.Hour)
			if !w.there(id) || w.stops() != stops || w.report().Resets.Git != 0 {
				t.Fatalf("it goes on: %d stops, %+v", w.stops()-stops, w.report().Resets)
			}
			w.must(w.c.Remove(t.Context(), id, engine.Removal{Force: true}))
			w.eventually("the reset", func() bool { return w.report().Resets.Git == 1 })
		})
	}
	t.Run("a deployed service", func(t *testing.T) { // its tasks have none of the labels
		w := taken(t)
		id := w.runs("dev-one.1", "app:1", map[string]string{engine.LabelTaskID: "t1"}, engine.Mount{Directory: directory, Target: "/git", ReadOnly: true, Create: true})
		w.processes("dev-one.1", daemon)
		w.want(resetting(1))
		w.eventually("the wait", w.waitsFor("it waits for the end of dev-one.1"))
		w.goesOn(3 * time.Hour)
		if !w.there(id) || w.report().Resets.Git != 0 {
			t.Error("it was ended")
		}
	})
	t.Run("one whose image is gone", func(t *testing.T) {
		w := taken(t)
		w.d.Load("tools:1", enginetest.Image{})
		id := w.runs("nodes-other", "tools:1", map[string]string{labelNode: "c1", labelConsumer: releases}, engine.Mount{Directory: directory, Target: "/git", ReadOnly: true, Create: true})
		w.processes("nodes-other", daemon)
		w.d.Meanwhile("GET", "/images/tools:1", func() { w.d.Fail("GET", "/images/tools:1", http.StatusNotFound, "No such image: tools:1") })
		w.want(resetting(1))
		w.eventually("the wait", w.waitsFor("it waits for the end of nodes-other"))
		if !w.there(id) {
			t.Error("it was ended")
		}
	})
}

// While Docker does not say what runs in it, it may be anything.
func TestAResetEndsNothingOfWhichDockerDoesNotSayWhatRuns(t *testing.T) {
	const denied = http.StatusInternalServerError
	t.Run("before", func(t *testing.T) {
		w := taken(t)
		id, stops := w.requested("nodes-request", releases, daemon), w.stops()
		silent := true
		var fails func()
		fails = func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			if silent {
				w.d.Fail("GET", "/containers/"+id+"/top", denied, "context deadline exceeded")
				w.d.Meanwhile("GET", "/containers/"+id+"/top", fails)
			}
		}
		w.d.Meanwhile("GET", "/containers/"+id+"/top", fails)
		w.want(resetting(1))
		w.eventually("the wait", w.waitsFor("it is not known what runs in nodes-request, which mounts it"))
		w.goesOn(3 * time.Hour)
		if !w.there(id) || w.stops() != stops || w.report().Resets.Git != 0 {
			t.Fatalf("it goes on: %d stops, %+v", w.stops()-stops, w.report().Resets)
		}
		w.mu.Lock()
		silent = false
		w.mu.Unlock()
		w.eventually("the reset", func() bool { return w.report().Resets.Git == 1 })
		if w.there(id) {
			t.Error("it goes on with repositories that are gone")
		}
	})
	t.Run("once the part is empty", func(t *testing.T) { // that it is one for releases is known from before
		w := taken(t)
		id := w.requested("nodes-request", releases, daemon)
		w.mu.Lock()
		w.onStopTold = func() { w.processes("nodes-request", []string{"10", "9", "S", "bash -c starts"}) }
		w.mu.Unlock()
		w.want(resetting(1))
		w.eventually("the reset", func() bool { return w.report().Resets.Git == 1 })
		if w.there(id) {
			t.Error("it goes on with repositories that are gone")
		}
	})
}

// The agent ends while the mirror fills: which containers go is in its notes.
func TestAReleaseContainerOfTheControlServiceGoesAfterARestartOfTheAgent(t *testing.T) {
	w := taken(t)
	id := w.runs("nodes-request", "app:1", map[string]string{labelNode: "c1", labelConsumer: releases}, // the objects of one repository
		engine.Mount{Directory: directory + "/p1/demo.git/objects", Target: "/objects", ReadOnly: true, Create: true})
	w.processes("nodes-request", daemon)
	other := w.runs("nodes-workspace", "app:1", map[string]string{labelNode: "c2", labelConsumer: "qits-workspaces"})
	w.mu.Lock()
	w.onStopTold = func() { w.lacking(30) }
	w.mu.Unlock()
	w.want(resetting(1))
	w.eventually("the mirror fills", w.waitsFor("49 of 79 repositories held"))
	w.restart()
	w.want(resetting(1))
	w.goesOn(time.Minute)
	if !w.there(id) {
		t.Fatal("it was removed before the mirror served")
	}
	w.lacking(0)
	w.eventually("the reset", func() bool { return w.report().Resets.Git == 1 && w.runsAs(control.MirrorAgent, two)() })
	if w.there(id) || !w.there(other) || w.emptied(emptyGitScript) != 1 {
		t.Errorf("it is there: %t, the workspace: %t, emptied %d times", w.there(id), w.there(other), w.emptied(emptyGitScript))
	}
}

// A reset that fails stops the mirror and ends releases each time, so it is not tried at every look.
func TestAResetThatFailsPauses(t *testing.T) {
	w := taken(t)
	w.mu.Lock()
	w.fails = emptyScript
	before := w.stopped
	w.mu.Unlock()
	m := wanted(control.MirrorAgent, two)
	m.Resets.Images = 1
	w.want(m)
	w.eventually("the failure", func() bool {
		r := w.report()
		return r.ResetWaits != nil && strings.Contains(*r.ResetWaits, "it failed")
	})
	w.goesOn(10 * time.Minute)
	w.restart()
	w.want(m)
	w.goesOn(10 * time.Minute)
	w.mu.Lock()
	if n := w.stopped - before; n < 2 || n > 6 {
		t.Errorf("the mirror was stopped %d times in 20 minutes", n)
	}
	w.mu.Unlock()

	// The clock jumps in the middle of a try that fails: the pause counts from then on, and the next try comes all the same.
	tried := make(chan int, 1)
	w.d.Meanwhile("POST", "/containers/"+id(w)+"/stop", func() { tried <- w.emptied(emptyScript); w.later(time.Hour) })
	w.waits("one more try", 5*time.Second, func() bool { return len(tried) == 1 })
	before = <-tried
	w.eventually("its failure", func() bool { return w.emptied(emptyScript) > before })
	w.mu.Lock()
	w.fails = ""
	w.mu.Unlock()
	w.within(trialPause+time.Minute, "the reset", func() bool { return w.report().Resets.Images == 1 })
}

// Whoever reads the report must not send a container to a mirror that is stopped (nodes-89).
func TestTheReportDuringASwap(t *testing.T) {
	w := taken(t)
	w.want(wanted(control.MirrorAgent, bad))
	w.eventually("the new one", func() bool { c, _ := w.d.Container(base); return c.Config.Image == bad && c.State.Running })
	if r := w.report(); r.Serves.Any() || r.State == control.MirrorServes {
		t.Errorf("a stopped mirror serves: %+v", r)
	}
	w.eventually("the report of the new one", func() bool {
		r := w.report()
		return r.Image != nil && *r.Image == bad && r.State == control.MirrorStarting && r.Manager == control.MirrorAgent && r.Replacement != nil
	})
	w.mu.Lock()
	w.sick[bad] = false
	w.mu.Unlock()
	w.eventually("it serves", w.runsAs(control.MirrorAgent, bad))
}

func TestTheReportBeforeEachStop(t *testing.T) {
	w := taken(t)
	var told []bool
	stops := func() {
		w.d.Meanwhile("POST", "/containers/"+id(w)+"/stop", func() { told = append(told, w.report().Serves.Any()) })
	}
	stops()
	m := wanted(control.MirrorAgent, two)
	m.Resets.Images = 1
	w.want(m)
	w.eventually("the reset", func() bool { return w.report().Resets.Images == 1 && w.runsAs(control.MirrorAgent, two)() })
	stops()
	w.want(wanted(control.MirrorAgent, one))
	w.eventually("the swap", w.runsAs(control.MirrorAgent, one))
	stops()
	w.want(wanted(control.MirrorRunner, one))
	w.eventually("the way back", func() bool { return w.report().State == control.MirrorAbsent })
	if !slices.Equal(told, []bool{false, false, false}) {
		t.Errorf("it was said to serve at its stops: %v", told)
	}
}

func id(w *world) string { c, _ := w.d.Container(base); return c.ID }

// A mirror that ends by itself is seen while the agent waits for the steps, and between two looks.
func TestTheReportOfAMirrorThatStopsAnswering(t *testing.T) {
	w := taken(t)
	w.runs("lease", "app:1", map[string]string{labelLease: "l1", labelSlotType: slotImageBuild})
	w.want(wanted(control.MirrorAgent, one))
	w.eventually("the wait", func() bool { return w.report().Replacement != nil })
	w.later(idleWait)
	w.eventually("the drain", func() bool { return strings.Contains(w.last(), holdReason) })
	w.mu.Lock()
	w.sick[two] = true
	w.mu.Unlock()
	w.later(watchEvery)
	w.eventually("the report", func() bool { return !w.report().Serves.Any() })
	if !strings.Contains(w.last(), holdReason) {
		t.Error("the drain was over: this test shows nothing")
	}
}

// A Docker that does not answer keeps the loop, but nobody hears for long that the mirror serves.
func TestAnOldReportSaysNotThatTheMirrorServes(t *testing.T) {
	w := taken(t)
	w.end()
	w.stale = 50 * time.Millisecond
	w.start()
	w.want(wanted(control.MirrorAgent, two))
	w.eventually("the report", w.runsAs(control.MirrorAgent, two))
	w.d.Hang()
	w.later(lookEvery)
	changes := w.changes()
	w.eventually("the doubt", func() bool { r := w.report(); return r.State == control.MirrorUnknown && !r.Serves.Any() })
	w.eventually("the word that there is news", func() bool { return w.changes() > changes })
	w.d.Resume()
	w.eventually("the report again", w.runsAs(control.MirrorAgent, two))
}

func TestAChangeOfMindEndsTheDrain(t *testing.T) {
	for name, back := range map[string]string{"the runner": control.MirrorRunner, "the image before": control.MirrorAgent} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			image := one
			if back == control.MirrorAgent {
				w.want(wanted(control.MirrorAgent, two))
				w.answers("v1")
				w.eventually("the mirror of the agent", w.runsAs(control.MirrorAgent, two))
				image = two
			}
			w.runs("lease", "app:1", map[string]string{labelLease: "l1", labelSlotType: slotImageBuild})
			old := id(w)
			next := map[string]string{one: two, two: one}[image]
			w.want(wanted(control.MirrorAgent, next))
			if back == control.MirrorRunner {
				w.answers("v1")
			}
			w.eventually("the wait", func() bool { r := w.report(); return r.Replacement != nil && r.Replacement.Until != nil })
			w.later(idleWait)
			w.eventually("the drain", func() bool { return strings.Contains(w.last(), holdReason) })
			w.want(wanted(back, image))
			w.within(drainMax/2, "the steps go on", func() bool { return w.last() == "" })
			w.d.Exit("lease", 0)
			w.goesOn(time.Minute)
			w.eventually("the mirror as before", w.runsAs(back, image))
			w.onlyOne()
			if c, _ := w.d.Container(base); c.ID != old || !c.State.Running {
				t.Error("it was replaced all the same")
			}
		})
	}
}

// The last moment: what runs has ended, and the steps are being told of the stop.
func TestAChangeOfMindRightBeforeTheStop(t *testing.T) {
	w := taken(t)
	old := id(w)
	w.mu.Lock()
	w.onStopTold = func() { w.want(wanted(control.MirrorAgent, two)) }
	w.mu.Unlock()
	w.want(wanted(control.MirrorAgent, one))
	w.eventually("the word of the stop", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.onStopTold == nil })
	w.eventually("the steps go on", func() bool { return w.last() == "" })
	w.goesOn(time.Minute)
	w.onlyOne()
	if c, _ := w.d.Container(base); c.ID != old || !w.runsAs(control.MirrorAgent, two)() {
		t.Error("it was replaced all the same")
	}
}

func TestAnUpdateOfTheAgentDoesNotBeginTheWaitAgain(t *testing.T) {
	w := taken(t)
	w.runs("lease", "app:1", map[string]string{labelLease: "l1", labelSlotType: slotImageBuild})
	w.want(wanted(control.MirrorAgent, one))
	waiting := func() bool { return w.report().Replacement != nil }
	w.eventually("the wait", waiting)
	since := w.report().Replacement.Since
	w.later(idleWait - 20*time.Minute)
	w.restart()
	w.want(wanted(control.MirrorAgent, one))
	w.eventually("the wait again", waiting)
	if r := w.report().Replacement; !r.Since.Equal(since) {
		t.Errorf("it waits since %s, not since %s", r.Since, since)
	}
	if strings.Contains(w.last(), holdReason) {
		t.Fatal("the drain began too early")
	}

	// It belongs to this image: another one has its whole time.
	w.d.Load("registry.example/qits/qits-mirror-node-go:3", enginetest.Image{})
	w.want(wanted(control.MirrorAgent, "registry.example/qits/qits-mirror-node-go:3"))
	w.eventually("the wait of another image", func() bool { r := w.report().Replacement; return r != nil && strings.HasSuffix(r.Image, ":3") })
	if r := w.report().Replacement; !r.Since.After(since) {
		t.Errorf("another image waits since %s", r.Since)
	}
	w.later(idleWait - 20*time.Minute)
	w.restart()
	w.want(wanted(control.MirrorAgent, "registry.example/qits/qits-mirror-node-go:3"))
	w.eventually("the wait once more", waiting)
	w.later(21 * time.Minute)
	w.eventually("the drain", func() bool { return strings.Contains(w.last(), holdReason) })
}

func (w *world) stops() int { w.mu.Lock(); defer w.mu.Unlock(); return w.stopped }

// emptied is how often a script that empties a part was run.
func (w *world) emptied(script string) (n int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, s := range w.scripts {
		if s == script {
			n++
		}
	}
	return n
}

func (w *world) sickens(image string, sick bool) { w.mu.Lock(); w.sick[image] = sick; w.mu.Unlock() }

func (w *world) waitsFor(what string) func() bool {
	return func() bool { r := w.report(); return r.ResetWaits != nil && strings.Contains(*r.ResetWaits, what) }
}

func resetting(git int64) *control.WantedMirror {
	m := wanted(control.MirrorAgent, two)
	m.Resets.Git = git
	return m
}

// preparer is an idle one, which mounts all repositories.
func (w *world) preparer() string {
	id := w.runs("preparer", "app:1", map[string]string{labelLease: "l1", labelSlotType: slotRelease}, engine.Mount{Volume: gitVolume, Target: "/qits-node-git", ReadOnly: true})
	w.d.SetProcesses("preparer", []string{"10", "1", "S", stepDaemon})
	return id
}

// What a reset has emptied is not emptied again, whatever goes wrong then (nodes-96).
func TestAResetEmptiesTheRepositoriesOnce(t *testing.T) {
	w := taken(t)
	id := w.preparer()
	stops := w.stops()
	w.mu.Lock()
	w.onStopTold = func() { w.sickens(two, true) }
	w.mu.Unlock()
	w.want(resetting(1))
	w.eventually("the mirror starts again", func() bool { return w.emptied(emptyGitScript) == 1 && w.report().State == control.MirrorStarting })
	w.restart() // an update of the agent in the middle of it
	w.want(resetting(1))
	w.eventually("the rest", w.waitsFor("it is empty, and waits until the mirror serves"))
	w.eventually("the steps wait", func() bool { return strings.Contains(w.last(), notServedText) })
	if _, there := w.d.Container(id); !there {
		t.Error("the preparer was removed, although the mirror does not serve")
	}
	w.later(stallMax) // from now on it is not waited for any longer
	w.eventually("the end of the reset", func() bool { return w.report().Resets.Git == 1 })
	if _, there := w.d.Container(id); there {
		t.Error("the preparer goes on with repositories that are gone")
	}
	w.goesOn(2 * time.Hour)
	if n := w.stops() - stops; n != 1 || w.emptied(emptyGitScript) != 1 {
		t.Errorf("%d stops, emptied %d times", n, w.emptied(emptyGitScript))
	}
	w.sickens(two, false)
	w.eventually("the mirror again", w.runsAs(control.MirrorAgent, two))
	w.eventually("the steps go on", func() bool { return w.last() == "" })
}

func TestAResetThatWaitsOrFailedIsTakenBack(t *testing.T) {
	open := func(w *world, m *control.WantedMirror) {
		w.t.Helper()
		w.want(m)
		w.eventually("no reset waits", func() bool {
			r := w.report()
			return r.ResetWaits == nil && w.runsAs(control.MirrorAgent, two)() && w.last() == ""
		})
		stops := w.stops()
		w.goesOn(3 * time.Hour)
		if w.stops() != stops || w.report().Resets.Git != 0 {
			w.t.Errorf("it goes on: %d stops, %+v", w.stops()-stops, w.report().Resets)
		}
	}
	again := func(w *world) { // has the number of the one before, and is a new one
		w.t.Helper()
		w.want(resetting(1))
		w.within(5*time.Minute, "a new reset", func() bool { return w.report().Resets.Git == 1 })
	}
	t.Run("it waits", func(t *testing.T) {
		w := taken(t)
		w.runs("work", "app:1", nil, engine.Mount{Volume: gitVolume, Target: "/git"})
		w.want(resetting(1))
		w.eventually("the wait", w.waitsFor("work"))
		open(w, resetting(0))
		w.must(w.c.Remove(t.Context(), "work", engine.Removal{Force: true}))
		w.goesOn(time.Minute)
		again(w)
	})
	t.Run("no step begins", func(t *testing.T) {
		w := taken(t)
		w.runs("lease", "app:1", map[string]string{labelLease: "l1", labelSlotType: slotImageBuild})
		w.want(resetting(1))
		w.eventually("the wait", w.waitsFor("lease"))
		w.later(resetWait)
		w.eventually("the drain", func() bool { return strings.Contains(w.last(), holdReason) })
		w.want(resetting(0))
		w.within(drainMax/2, "the steps go on", func() bool { return w.last() == "" })
		w.d.Exit("lease", 0)
		open(w, resetting(0))
	})
	t.Run("it failed", func(t *testing.T) {
		w := taken(t)
		w.mu.Lock()
		w.fails = emptyGitScript
		w.mu.Unlock()
		w.want(resetting(1))
		w.eventually("the failure", w.waitsFor("it failed"))
		open(w, resetting(0))
		w.mu.Lock()
		w.fails = ""
		w.mu.Unlock()
		again(w)
	})
}

// An image that ends at once is no reason to wait for 90 seconds. The clock of this test does not go on by itself.
func TestAnImageThatEndsAtOnceIsGivenUpSoon(t *testing.T) {
	w := taken(t)
	good, from := id(w), w.Now()
	w.want(wanted(control.MirrorAgent, ends))
	for end := time.Now().Add(trialMax / 2); w.report().Failed == nil; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("it is still tried after %s", w.Now().Sub(from))
		}
	}
	w.eventually("the way back", w.runsAs(control.MirrorAgent, two))
	w.onlyOne()
	if r := w.report(); id(w) != good || !strings.Contains(r.Failed.Why, "it ended 3 times") {
		t.Errorf("%+v", r.Failed)
	}
}

func (w *world) lacking(n int) { w.mu.Lock(); w.lacks = n; w.mu.Unlock() }

// emptiedOf is a node whose mirror was just emptied and lacks so many repositories. The words that steps get from here on are those after from.
func emptiedOf(t *testing.T, lacks int) (w *world, preparer string, from int) {
	t.Helper()
	w = taken(t)
	preparer = w.preparer()
	w.mu.Lock()
	w.onStopTold = func() { w.lacking(lacks) }
	w.mu.Unlock()
	w.want(resetting(1))
	w.eventually("the mirror fills", w.waitsFor(fmt.Sprintf("%d of 79 repositories held", 79-lacks)))
	w.mu.Lock()
	defer w.mu.Unlock()
	return w, preparer, len(w.told)
}

// held fails when a step or an image build could begin now, or could have since from.
func (w *world) held(from int) {
	w.t.Helper()
	w.mu.Lock()
	told := slices.Clone(w.told[from-1:])
	w.mu.Unlock()
	if slices.Contains(told, "") {
		w.t.Fatalf("the steps were told to go on: %q", told)
	}
	ahead := func(until string) bool {
		at, err := time.Parse(time.RFC3339, until)
		return err == nil && at.After(w.Now())
	}
	w.eventually("the steps wait", func() bool {
		var waits struct{ Reason, Until string }
		return json.Unmarshal([]byte(w.last()), &waits) == nil && waits.Reason != "" && ahead(waits.Until)
	})
	w.eventually("the image builds wait", func() bool {
		v, err := w.c.Volume(w.t.Context(), "qits-system-runner-mirror-hold-a1b2c3d4")
		return err == nil && ahead(v.Labels[labelUntil])
	})
	if r := w.report(); r.Resets.Git != 0 || r.ResetWaits == nil {
		w.t.Fatalf("the reset has ended: %+v", r)
	}
}

// waitLeft is for how long the steps still wait by what they were told last, when nobody tells them anything any more.
func (w *world) waitLeft() time.Duration {
	w.t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	var waits struct {
		Reason string
		Until  time.Time
	}
	if len(w.told) == 0 || json.Unmarshal([]byte(w.told[len(w.told)-1]), &waits) != nil || waits.Reason == "" {
		return 0
	}
	return waits.Until.Sub(w.time())
}

func TestSuspended(t *testing.T) {
	was := time.Now()
	now := suspended(was, 10*time.Minute)
	if now.Sub(was) != 0 || now.Round(0).Sub(was.Round(0)) != 10*time.Minute {
		t.Fatalf("time.Time is another one by now: %s, %s", now.Sub(was), now.Round(0).Sub(was.Round(0)))
	}
}

// The step daemon goes by the clock on the wall, and may look before the agent does (nodes-110).
func TestNoStepBeginsOnAHalfFilledMirrorAfterASuspend(t *testing.T) {
	w, _, from := emptiedOf(t, 30)
	for n := range 15 { // together longer than any wait, while the monotonic clock goes on for less than 4 minutes
		w.suspends(10 * time.Minute)
		if left := w.waitLeft(); left <= 0 {
			t.Fatalf("suspend %d: steps can begin since %s", n+1, -left)
		}
		w.goesOn(15 * time.Second)
		w.held(from)
	}
	w.lacking(0)
	w.eventually("the reset", func() bool { return w.report().Resets.Git == 1 && w.runsAs(control.MirrorAgent, two)() })
	w.eventually("the steps go on", func() bool { return w.last() == "" })
}

// Docker starts the containers for releases before the agent runs again (nodes-110).
func TestNoStepBeginsOnAHalfFilledMirrorAfterTheMachineWasOff(t *testing.T) {
	const off, boots = time.Hour, 5 * time.Minute
	outlasts := func(w *world, when string) {
		w.t.Helper()
		if left := w.waitLeft(); left < off+boots || left > refillHold {
			w.t.Errorf("%s: the steps wait for %s when nobody goes on", when, left)
		}
	}
	comesBack := func(w *world, from int) {
		w.t.Helper()
		w.end()
		w.later(off + boots)
		if left := w.waitLeft(); left <= 0 {
			w.t.Errorf("steps can begin since %s", -left)
		}
		w.start()
		w.want(resetting(1))
		w.goesOn(time.Minute)
		w.held(from)
		outlasts(w, "after the start")
	}
	t.Run("at any time while it fills", func(t *testing.T) {
		w, _, from := emptiedOf(t, 79)
		for lacks := 78; lacks > 28; lacks-- { // 50 minutes
			w.goesOn(time.Minute)
			outlasts(w, fmt.Sprintf("%d are missing", lacks))
			w.lacking(lacks)
		}
		comesBack(w, from)
	})
	t.Run("when it was just stopped", func(t *testing.T) {
		w := taken(t)
		var left time.Duration
		w.mu.Lock()
		w.onStopTold = func() { w.lacking(79); left = w.waitLeft() }
		w.mu.Unlock()
		w.want(resetting(1))
		w.eventually("the mirror fills", w.waitsFor("0 of 79 repositories held"))
		if left < off+boots {
			t.Errorf("the steps wait for %s when nobody goes on", left)
		}
	})
	t.Run("while another mirror takes the place of one that is gone", func(t *testing.T) {
		w, _, from := emptiedOf(t, 30)
		w.must(w.c.Remove(t.Context(), base, engine.Removal{Force: true}))
		w.answers("v1")
		w.eventually("the swap", func() bool { return strings.Contains(w.last(), holdReason) })
		outlasts(w, "in the swap")
		w.eventually("another one", w.waitsFor("49 of 79 repositories held"))
		comesBack(w, from)
	})
}

// The mirror of a node takes minutes to have all repositories again, and a step that begins before finds none (nodes-105).
func TestNoStepBeginsBeforeTheMirrorIsFilled(t *testing.T) {
	w, preparer, from := emptiedOf(t, 79)
	stops := w.stops()
	for lacks := 70; lacks > 0; lacks -= 10 {
		w.goesOn(time.Minute)
		w.held(from)
		w.lacking(lacks)
		w.eventually("how far it is", w.waitsFor(fmt.Sprintf("%d of 79 repositories held", 79-lacks)))
		if lacks == 40 { // an agent that is killed goes on
			w.restart()
			w.want(resetting(1))
		}
	}
	w.goesOn(stallMax - 2*time.Minute) // a large one
	w.held(from)
	if _, there := w.d.Container(preparer); !there {
		t.Error("the preparer was removed before the mirror served: the next one would be without the repositories")
	}
	w.lacking(0)
	w.eventually("the reset", func() bool { return w.report().Resets.Git == 1 && w.runsAs(control.MirrorAgent, two)() })
	w.eventually("the steps go on", func() bool { return w.last() == "" })
	w.eventually("the image builds go on", func() bool { return !slices.Contains(w.d.VolumeNames(), "qits-system-runner-mirror-hold-a1b2c3d4") })
	if _, there := w.d.Container(preparer); there {
		t.Error("the preparer is the one from before")
	}
	if r := w.report(); r.Problem != nil || r.ResetWaits != nil || w.stops() != stops || w.emptied(emptyGitScript) != 1 {
		t.Errorf("%d more stops, emptied %d times, %+v", w.stops()-stops, w.emptied(emptyGitScript), r)
	}
}

func TestAMirrorThatIsNotFilledHoldsNoNodeForEver(t *testing.T) {
	ends := func(w *world, most time.Duration, why string) {
		w.t.Helper()
		w.within(most, "the end of the reset", func() bool { return w.report().Resets.Git == 1 })
		w.within(time.Minute, "the steps go on", func() bool { return w.last() == "" })
		w.eventually("the reason", func() bool {
			p := w.report().Problem
			return p != nil && strings.Contains(*p, why) && strings.Contains(*p, "of 79 repositories held")
		})
		w.restart()
		w.want(resetting(1))
		w.goesOn(time.Hour)
		if p := w.report().Problem; p == nil || !strings.Contains(*p, why) || w.last() != "" || w.emptied(emptyGitScript) != 1 {
			w.t.Errorf("an hour later: %v, %q", p, w.last())
		}
		w.lacking(0)
		w.eventually("no problem any more", func() bool { return w.report().Problem == nil && w.runsAs(control.MirrorAgent, two)() })
	}
	t.Run("one never comes", func(t *testing.T) {
		w, _, from := emptiedOf(t, 1)
		w.goesOn(stallMax - 2*time.Minute)
		w.held(from)
		ends(w, 4*time.Minute, "it made no progress for 10m0s")
	})
	t.Run("they come too slowly", func(t *testing.T) {
		w, _, from := emptiedOf(t, 79)
		for lacks := 78; w.report().Resets.Git == 0; lacks-- {
			if lacks > 70 {
				w.held(from)
			}
			if lacks < 60 {
				t.Fatal("it is waited for without an end")
			}
			w.lacking(lacks)
			w.goesOn(4 * time.Minute)
		}
		ends(w, time.Minute, "it did not serve within 1h0m0s")
	})
}

// Somebody removes the mirror while it fills: another one is made at once, and the reset goes on with that.
func TestAMirrorThatIsGoneWhileItFills(t *testing.T) {
	w, _, from := emptiedOf(t, 30)
	old := id(w)
	w.must(w.c.Remove(t.Context(), base, engine.Removal{Force: true}))
	w.answers("v1")
	w.within(stallMax/2, "another one", func() bool { c, ok := w.d.Container(base); return ok && c.ID != old && c.State.Running })
	w.goesOn(3 * time.Minute)
	w.held(from)
	w.lacking(0)
	w.eventually("the reset", func() bool { return w.report().Resets.Git == 1 && w.runsAs(control.MirrorAgent, two)() })
	w.eventually("the steps go on", func() bool { return w.last() == "" })
}

// The repositories are put aside at once, and only then deleted: that they are not all deleted in time is no reason to stop the mirror again.
func TestADeletionThatDoesNotEndIsNoFailedReset(t *testing.T) {
	w := taken(t)
	w.mu.Lock()
	w.fails = deleteGitScript
	w.mu.Unlock()
	stops := w.stops()
	w.want(resetting(1))
	w.eventually("the reset", func() bool { return w.report().Resets.Git == 1 && w.runsAs(control.MirrorAgent, two)() })
	w.goesOn(10 * time.Minute)
	if n := w.stops() - stops; n != 1 || w.emptied(emptyGitScript) != 1 || w.emptied(deleteGitScript) != 1 {
		t.Errorf("%d stops, emptied %d times, deleted %d times", n, w.emptied(emptyGitScript), w.emptied(deleteGitScript))
	}
}

func TestEnsureDirectories(t *testing.T) {
	srvRoot := filepath.Join(t.TempDir(), "srv")
	if err := os.Mkdir(srvRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	var chowned [][2]int
	l := &Loop{o: Options{
		SrvRoot: srvRoot,
		Fchown: func(_, uid, gid int) error {
			chowned = append(chowned, [2]int{uid, gid})
			return nil
		},
	}}
	if err := l.ensureDirectories(); err != nil {
		t.Fatal(err)
	}
	// Each newly created cache directory chowns CACHEDIR.TAG and the directory itself to 1000:1000,
	// plus ReconcileDirectory reconciles workspacesDirectory and its CACHEDIR.TAG (2 additional calls).
	wantFirst := 2*len(mirrorDirectories) + 2
	if len(chowned) != wantFirst {
		t.Fatalf("got %d chown calls, want %d", len(chowned), wantFirst)
	}
	for i, pair := range chowned {
		if pair != [2]int{1000, 1000} {
			t.Errorf("chown[%d] = %v, want [1000 1000]", i, pair)
		}
	}
	for _, dir := range mirrorDirectories {
		rel := strings.TrimPrefix(dir, "/srv/")
		tagPath := filepath.Join(srvRoot, rel, containers.CacheDirTagName)
		raw, err := os.ReadFile(tagPath)
		if err != nil || !strings.HasPrefix(string(raw), "Signature: 8a477f597d28d172789f06886806bc55\n") {
			t.Errorf("missing or invalid CACHEDIR.TAG at %s: %v %q", tagPath, err, raw)
		}
	}
	wsPath := filepath.Join(srvRoot, strings.TrimPrefix(workspacesDirectory, "/srv/"))
	if fi, err := os.Stat(wsPath); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("workspaces dir perm = %v, err = %v, want 0755", fi.Mode().Perm(), err)
	}

	// Second call does not re-chown other mirror directories, but reconciles workspaces/ and its existing files.
	if err := os.Chmod(wsPath, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(wsPath, ".lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	chowned = nil
	if err := l.ensureDirectories(); err != nil {
		t.Fatal(err)
	}
	// ReconcileDirectory chowns workspaces/, .lock, and CACHEDIR.TAG.
	if len(chowned) != 3 {
		t.Errorf("expected 3 reconcile chown calls on existing workspaces dir, got %v", chowned)
	}
	if fi, err := os.Stat(wsPath); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("reconciled workspaces dir perm = %v, err = %v, want 0755", fi.Mode().Perm(), err)
	}
	if fi, err := os.Stat(lockPath); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("reconciled .lock perm = %v, err = %v, want 0644", fi.Mode().Perm(), err)
	}

	// Symlink traversal is refused via O_NOFOLLOW.
	symRoot := filepath.Join(t.TempDir(), "srv")
	if err := os.MkdirAll(filepath.Join(symRoot, "qits"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(symRoot, "qits", "qits-mirror")); err != nil {
		t.Fatal(err)
	}
	lSym := &Loop{o: Options{SrvRoot: symRoot, Fchown: func(int, int, int) error { return nil }}}
	if err := lSym.ensureDirectories(); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("expected symlink refusal, got %v", err)
	}
}

func TestStartupReconcilesWorkspacesWhenMirrorStampMatches(t *testing.T) {
	w := taken(t)
	before, ok := w.d.Container(base)
	if !ok {
		t.Fatal("mirror container missing")
	}
	wsPath := filepath.Join(w.srvRoot, strings.TrimPrefix(workspacesDirectory, "/srv/"))
	if err := os.Chmod(wsPath, 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(wsPath, ".lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var chowned int
	w.fchown = func(_, uid, gid int) error {
		if uid == 1000 && gid == 1000 {
			mu.Lock()
			chowned++
			mu.Unlock()
		}
		return nil
	}

	// Restart the agent loop with the same wanted mirror (stamp already matches v.main).
	w.restart()
	w.want(wanted(control.MirrorAgent, two))
	w.eventually("workspaces reconciled on startup", func() bool {
		fiDir, err1 := os.Stat(wsPath)
		fiLock, err2 := os.Stat(lockPath)
		return err1 == nil && fiDir.Mode().Perm() == 0o755 && err2 == nil && fiLock.Mode().Perm() == 0o644
	})
	after, ok := w.d.Container(base)
	if !ok || after.ID != before.ID {
		t.Fatalf("mirror was replaced during startup reconciliation: before=%s after=%s", before.ID, after.ID)
	}
	mu.Lock()
	firstCount := chowned
	mu.Unlock()
	if firstCount < 3 {
		t.Fatalf("expected at least 3 chown(1000,1000) calls on startup reconciliation, got %d", firstCount)
	}

	// Subsequent looks do not re-run ensureDirectories().
	w.goesOn(time.Minute)
	mu.Lock()
	afterCount := chowned
	mu.Unlock()
	if afterCount != firstCount {
		t.Fatalf("expected ensureDirectories to run once per startup, chown calls grew from %d to %d", firstCount, afterCount)
	}
}
