package update

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
)

// A bad agent crashes in its proof, and with each start it runs the start line, which finds an updater that seems to be broken. It does not become the
// updater: the old one comes back, and the failure is told. A program of the updater that is really broken comes back from the copy of the old one.
func TestTheStartLineInTheProof(t *testing.T) {
	for name, breaks := range map[string]func(*world){
		"nothing": func(*world) {},
		"5 hard ends before": func(w *world) {
			is, _ := w.s.Lives()
			is.Starts = 5
			raw, _ := json.Marshal(is)
			w.write(w.s.LifeFile(), string(raw))
		},
		"no life.json":          func(w *world) { _ = os.Remove(w.s.LifeFile()) },
		"the keeper is damaged": func(w *world) { w.write(w.s.Keeper(), "x") },
		"the keeper is gone":    func(w *world) { _ = os.Remove(w.s.Keeper()) },
		"the copy of the old one is damaged, and no life.json": func(w *world) {
			w.write(service.Back(w.s.Binary()), "x")
			_ = os.Remove(w.s.LifeFile())
		},
	} {
		w := newWorld(t)
		if err := os.MkdirAll(filepath.Join(w.s.Root, "run/systemd/system"), 0o755); err != nil {
			t.Fatal(err)
		}
		w.offers, w.kind[3] = 3, "silent"
		lines := 0
		line := func() {
			if versionIn(w.read(w.s.Binary())) != 3 {
				return
			}
			lines++
			breaks(w)
			s := w.s
			s.Systemctl = func(args ...string) error {
				if args[0] == "restart" {
					w.cancel()
				}
				return nil
			}
			unlock, err := s.Lock(t.Context(), 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			if err := s.InstallUpdater(s.Binary()); err != nil || versionIn(w.read(s.Keeper())) != 2 || !exists(s.Staged()) {
				t.Errorf("%s: %v, the keeper is version %d", name, err, versionIn(w.read(s.Keeper())))
			}
		}
		w.events[11*time.Minute], w.events[11*time.Minute+20*time.Second] = line, line
		w.live(6)
		if lines != 2 || !w.rests(2) || !strings.Contains(w.failure(), "had no contact") {
			t.Errorf("%s: %d starts, %q\n%s", name, lines, w.failure(), w.log.String())
		}
	}
}

// The machine starts in the middle of a proof, and its network is slow: until systemd starts the agent nobody has stopped it, and no time goes by.
func TestASlowStartOfTheMachineInTheProof(t *testing.T) {
	for kind, v := range map[string]int{"": 3, "silent": 2} {
		w := newWorld(t)
		w.offers, w.kind[3] = 3, kind
		w.events[11*time.Minute] = func() {
			for _, p := range w.procs {
				p.active, p.job, p.pid, p.restarts = "inactive", 7, 0, 0
			}
			w.cancel()
		}
		w.events[17*time.Minute] = func() {
			if versionIn(w.read(w.s.Binary())) != 3 {
				t.Errorf("%q: the proof has ended before the agent started", kind)
			}
			w.start(service.Unit)
			w.start(service.DockerUnit)
		}
		w.live(4)
		if !w.rests(v) || (w.failure() != "") != (v == 2) {
			t.Errorf("%q: %q\n%s", kind, w.failure(), w.log.String())
		}
	}
	w := newWorld(t) // and with nothing going on
	w.offers = 3
	w.procs[service.Unit].active, w.procs[service.Unit].job = "inactive", 7
	w.live(3)
	if len(w.asked) != 0 {
		t.Error("it asks for an agent that has not started")
	}
}

// The trial is tried three times, and only what the new program does in it is its fault.
func TestTheTriesOfTheTrial(t *testing.T) {
	const start = "start " + service.TrialUnit
	for name, c := range map[string]struct {
		refuses func(line string, starts int) bool
		starts  int
		v       int
	}{
		"twice no":  {func(line string, n int) bool { return line == start && n <= 2 }, 3, 3},
		"always no": {func(line string, n int) bool { return line == start }, 3, 2},
	} {
		w := newWorld(t)
		w.offers = 3
		starts := 0
		w.refuses = func(line string) bool {
			if line == start {
				starts++
			}
			return c.refuses(line, starts)
		}
		w.live(4)
		stops := strings.Count(strings.Join(w.did, "\n"), "systemctl stop "+service.TrialUnit)
		if !w.rests(c.v) || starts != c.starts || stops != 5-c.v || // each one that failed, as it may hang
			(w.failure() != "") != (c.v == 2) {
			t.Errorf("%s: %d starts, %d stops, %q\n%s", name, starts, stops, w.failure(), w.log.String())
		}
	}

	// No space for the unit of the trial: the old one comes back, nobody is blamed, and the offer is tried again.
	w := newWorld(t)
	w.offers = 3
	w.refuses = func(line string) bool { // the last thing before it
		w.full = w.loads == 1 && w.now.Sub(w.begin) > 11*time.Minute+20*time.Second && versionIn(w.read(w.s.Binary())) == 3
		return false
	}
	w.live(6)
	for _, q := range w.asked {
		if q.Failed != nil {
			t.Errorf("a failure is told: %s", q.Failed.Reason)
		}
	}
	if !w.rests(3) || w.loads != 2 || !strings.Contains(w.log.String(), "could not be the next to update the agent: no space") {
		t.Errorf("%d downloads\n%s", w.loads, w.log.String())
	}
}

// Nor is a program that somebody has installed by hand kept before it has shown that it can be the updater.
func TestAProgramByHandIsTriedBeforeItIsKept(t *testing.T) {
	w := newWorld(t)
	w.kind[5] = "updater"
	w.install(5)
	w.live(6)
	if versionIn(w.read(w.s.Binary())) != 5 || versionIn(w.read(w.s.Keeper())) != 2 {
		t.Errorf("version %d is kept\n%s", versionIn(w.read(w.s.Keeper())), w.log.String())
	}
	w.kind[5] = ""
	w.live(6)
	w.rests(5)
}

// The failure that the updater before has noted holds for the one that replaces it.
func TestAFailedOfferStaysAfterAReplacement(t *testing.T) {
	w := newWorld(t)
	_ = os.MkdirAll(filepath.Join(w.s.Root, "run/systemd/system"), 0o755)
	w.offers, w.kind[3] = 3, "silent"
	w.live(4)
	loads := w.loads
	_ = os.Remove(w.s.LifeFile())
	s := w.s
	s.Systemctl = func(...string) error { return nil }
	if err := s.InstallUpdater(s.Binary()); err != nil {
		t.Fatal(err)
	}
	w.write(w.s.UnitPath(service.UpdateUnit), unitOf(service.UpdateUnit, 2))
	w.live(4)
	if !w.rests(2) || w.loads != loads || w.failure() == "" {
		t.Errorf("%d downloads, %q\n%s", w.loads-loads, w.failure(), w.log.String())
	}
}

// lateDocker is a machine that has just started: systemd starts the process for containers only when Docker is there, after so long, or never with 0. The
// network has contact.
func lateDocker(t *testing.T, w *world, after time.Duration) {
	t.Helper()
	w.start(service.Unit)
	p := w.procs[service.DockerUnit]
	p.active, p.job, p.pid, p.restarts = "inactive", 7, 0, 0
	_ = os.Remove(filepath.Join(w.s.DockerRuntimeDir(), "status.json"))
	w.pass(time.Minute)
	if after != 0 {
		w.events[w.now.Sub(w.begin)+after] = func() { w.start(service.DockerUnit) }
	}
}

// Before the start of the process for containers nobody can say whether it worked, so no offer is taken: else a new agent whose own does not work is kept.
func TestALateDockerBeforeTheUpdate(t *testing.T) {
	for _, after := range []time.Duration{5 * time.Second, 40 * time.Second, 90 * time.Second, 200 * time.Second, 20 * time.Minute} {
		for kind, v := range map[string]int{"docker ends": 2, "docker silent": 2, "": 3} {
			w := newWorld(t)
			w.offers, w.kind[3] = 3, kind
			lateDocker(t, w, after)
			w.live(12)
			if !w.rests(v) || (w.failure() != "") != (v == 2) {
				t.Errorf("%s, %q: %q\n%s", after, kind, w.failure(), w.log.String())
			}
		}
	}
}

// Without that process the machine updates all the same: at once where systemd has nothing to start, and after half an hour where the start never comes.
func TestAnUpdateWithoutTheProcessForContainers(t *testing.T) {
	for name, c := range map[string]struct {
		do          func(*world)
		least, most time.Duration
	}{
		"no unit": {func(w *world) {
			_ = os.Remove(w.s.UnitPath(service.DockerUnit))
			delete(w.procs, service.DockerUnit)
			w.reload()
		}, 0, 5 * time.Minute},
		"masked": {func(w *world) {
			_ = os.Remove(w.s.UnitPath(service.DockerUnit))
			_ = os.Symlink("/dev/null", w.s.UnitPath(service.DockerUnit))
			w.stop(service.DockerUnit)
			w.reload()
		}, 0, 5 * time.Minute},
		"switched off":  {func(w *world) { w.stop(service.DockerUnit) }, 0, 5 * time.Minute},
		"never started": {func(w *world) { lateDocker(t, w, 0) }, late, late + 15*time.Minute},
		"never started, and the clock is set": {func(w *world) {
			lateDocker(t, w, 0)
			w.events[12*time.Minute] = func() { w.now = w.now.Add(1000 * time.Hour) }
		}, 1000*time.Hour + late - 2*every, 1000*time.Hour + late + 15*time.Minute},
	} {
		w := newWorld(t)
		w.offers = 3
		c.do(w)
		begin, took := w.now, time.Duration(0)
		w.cutWhen = func(string) bool {
			if took == 0 && versionIn(w.read(w.s.Keeper())) == 3 {
				took = w.now.Sub(begin)
			}
			return false
		}
		w.live(14)
		if took == 0 || took < c.least || took > c.most || w.failure() != "" {
			t.Errorf("%s: kept after %s, %q\n%s", name, took, w.failure(), w.log.String())
		}
	}
}

// The machine starts in the proof, and Docker is late or never comes. The network alone has to work then, as fast as ever, and the process for containers has
// its own time once it starts: a good agent is not blamed, and a bad one is not kept.
func TestALateDockerInTheProof(t *testing.T) {
	for _, after := range []time.Duration{100 * time.Second, 200 * time.Second, 300 * time.Second, 500 * time.Second, 20 * time.Minute, 0} {
		for kind, v := range map[string]int{"": 3, "docker ends": 2, "docker silent": 2, "silent": 2} {
			if after == 0 && strings.HasPrefix(kind, "docker") {
				continue // nobody can know
			}
			w := newWorld(t)
			w.offers, w.kind[3] = 3, kind
			w.events[11*time.Minute] = func() {
				lateDocker(t, w, after)
				w.cancel()
			}
			kept := false
			w.cutWhen = func(string) bool {
				if !kept && versionIn(w.read(w.s.Keeper())) == 3 {
					kept = true
					if ran := w.now.Sub(w.procs[service.DockerUnit].since); after != 0 && ran < through {
						t.Errorf("%s: kept %s after the start of its process for containers", after, ran)
					}
				}
				return false
			}
			w.events[17*time.Minute] = func() {
				if kind == "silent" && versionIn(w.read(w.s.Binary())) != 2 {
					t.Errorf("%s: a network that does not work waits for Docker", after)
				}
			}
			w.live(12)
			// Where it never comes, its status and its unit are of nobody.
			if is := versionIn(w.read(w.s.Binary())); is != v || versionIn(w.read(w.s.Keeper())) != v || after != 0 && !w.rests(v) || (w.failure() != "") != (v == 2) || w.loads != 1 {
				t.Errorf("%s, %q: version %d, %q\n%s", after, kind, is, w.failure(), w.log.String())
			}
		}
	}
}
