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
