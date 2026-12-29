package update

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
)

func TestAGoodUpdate(t *testing.T) {
	w := newWorld(t)
	w.offers = 3
	w.live(3)
	if !w.rests(3) || w.failure() != "" || w.loads != 1 {
		t.Errorf("%q, %d downloads\n%s", w.failure(), w.loads, w.log.String())
	}
	if last := w.asked[len(w.asked)-1]; last.Installed != buildOf(3) || last.Platform != platform() {
		t.Errorf("%+v", last)
	}
	// And the next one, by the new keeper.
	w.offers, w.offeredAt = 4, w.now
	w.live(3)
	w.rests(4)
}

// Whatever is wrong with the new program: the old one is back, and the failure is told, once and with its reason. It is not tried again.
func TestBadPrograms(t *testing.T) {
	for kind, reason := range map[string]string{
		"ends":          "it ended by itself",
		"hangs":         "it did not say how it does",
		"hangs later":   "it did not say how it does",
		"silent":        "it had no contact",
		"alone":         "it reached no other node",
		"docker ends":   "containers ended by itself",
		"docker silent": "containers had no contact",
		"check":         "it could not ask for its next update",
		"updater":       "it could not be the next to update the agent: it finds no disk",
		"hangs at last": "it did not say how it does",
		"other version": "names another version",
		"no updater":    "does not know unit update",
		"runs nowhere":  "does not run on this machine",
		// It has contact after 60 s, and would be good before its end.
		"ends after 85 s": "it ended by itself",
		"old status":      "did not run in the new version",

		"other start of unit":        "prints no nodes-agent.service",
		"other start of unit docker": "prints no nodes-agent-docker.service",
		"other start of unit update": "prints no nodes-agent-update.service",
	} {
		t.Run(kind, func(t *testing.T) {
			w := newWorld(t)
			w.offers, w.kind[3] = 3, kind
			w.live(6)
			if !w.rests(2) || !strings.Contains(w.failure(), reason) {
				t.Errorf("%q\n%s", w.failure(), w.log.String())
			}
			loads := w.loads
			w.live(3)
			if w.loads != loads {
				t.Error("it is tried again")
			}
			w.offeredAt, w.kind[3] = w.now, "" // an admin says to try again
			w.live(3)
			if !w.rests(3) || w.failure() != "" {
				t.Error(w.log.String())
			}
		})
	}
}

// How long a node with a bad agent is without the old one: a crash is acted on at once.
func TestHowSoonTheOldOneIsBack(t *testing.T) {
	for kind, most := range map[string]time.Duration{"ends": 30 * time.Second, "silent": 200 * time.Second} {
		w := newWorld(t)
		w.offers, w.kind[3] = 3, kind
		w.live(1)
		var restarts []int
		for i, op := range w.did {
			if op == "systemctl restart nodes-agent.service" {
				restarts = append(restarts, i)
			}
		}
		if len(restarts) != 2 {
			t.Fatalf("%v", restarts)
		}
		slept := 0
		for _, op := range w.did[restarts[0]:restarts[1]] {
			if op == "sleep" {
				slept++
			}
		}
		if took := time.Duration(slept) * often; took > most {
			t.Errorf("%s: %s", kind, took)
		}
	}
}

// What did not work before is not asked for.
func TestOnlyWhatWorkedBefore(t *testing.T) {
	w := newWorld(t)
	w.offers, w.kind[2], w.kind[3] = 3, "alone", "alone"
	w.live(4)
	w.rests(3)

	w = newWorld(t)
	w.offers, w.kind[3] = 3, "docker silent"
	w.stop(service.DockerUnit) // by a person: it stays stopped, and nothing of it is asked for
	w.live(4)
	w.rests(3)
	if w.procs[service.DockerUnit].active != "inactive" {
		t.Error("it was started")
	}
}

// The control service is away during the proof: the old program comes back, nothing is told, and the offer is tried again when there is contact.
func TestTheServiceIsAwayDuringTheProof(t *testing.T) {
	w := newWorld(t)
	w.offers = 3
	from := w.now.Add(30 * time.Second)
	w.away = func(at time.Time) bool { return at.After(from) && at.Before(from.Add(15*time.Minute)) }
	w.live(8)
	if !w.rests(3) || !strings.Contains(w.log.String(), "had no contact") {
		t.Error(w.log.String())
	}
	for _, q := range w.asked {
		if q.Failed != nil {
			t.Errorf("a failure is told: %s", q.Failed.Reason)
		}
	}
	if w.loads != 2 {
		t.Errorf("%d downloads", w.loads)
	}

	// Each time again: then it counts.
	w = newWorld(t)
	w.offers, w.kind[3] = 3, "silent"
	asked := 0
	w.away = func(at time.Time) bool { // from the exchange on, for ten minutes
		return versionIn(w.read(w.s.Binary())) == 3 || w.procs[service.Unit] != nil && w.now.Sub(w.procs[service.Unit].since) < 4*time.Minute && asked >= 0 && w.loads > 0
	}
	w.live(20)
	if !w.rests(2) || !strings.Contains(w.failure(), "3 tries") || w.loads != 3 {
		t.Errorf("%q, %d\n%s", w.failure(), w.loads, w.log.String())
	}
}

// The connection to the platform's own machine breaks for 15 s at the worst moment, as when its relay is made anew: nobody's update fails for that.
func TestAShortBreakFailsNothing(t *testing.T) {
	for at := time.Duration(0); at < 200*time.Second; at += 5 * time.Second {
		w := newWorld(t)
		w.offers = 3
		from := w.now.Add(at)
		w.away = func(at time.Time) bool { return at.After(from) && at.Before(from.Add(15*time.Second)) }
		w.live(3)
		if !w.rests(3) || w.loads != 1 {
			t.Fatalf("a break after %s: %s", at, w.log.String())
		}
	}
}

// A machine that sleeps during the proof has all of the time again: after it wakes, its network takes a minute to come back.
func TestAMachineThatSleeps(t *testing.T) {
	w := newWorld(t)
	w.offers = 3
	up := time.Time{}
	w.away = func(at time.Time) bool { return !up.IsZero() && !at.Before(up) && at.Before(up.Add(time.Minute)) }
	w.events[80*time.Second+10*time.Minute] = func() {
		w.now = w.now.Add(8 * time.Hour) // it called nobody meanwhile, and nothing was written
		up = w.now
		for _, p := range w.procs {
			p.since = w.now
		}
	}
	w.live(3)
	if !w.rests(3) || up.IsZero() || w.loads != 1 || strings.Contains(w.log.String(), "put back") {
		t.Error(w.log.String())
	}
}

// A person goes first.
func TestAnotherProgramIsNeverPutBack(t *testing.T) {
	// While nothing is going on: it stays, and is the keeper once it works.
	w := newWorld(t)
	w.live(1)
	w.install(5)
	w.live(3)
	w.rests(5)

	// One that does not work stays too, and nothing is asked for it.
	w = newWorld(t)
	w.offers, w.kind[5] = 3, "silent"
	w.install(5)
	w.live(8)
	if versionIn(w.read(w.s.Binary())) != 5 || versionIn(w.read(w.s.Keeper())) != 2 || len(w.asked) != 0 {
		t.Errorf("version %d, kept %d", versionIn(w.read(w.s.Binary())), versionIn(w.read(w.s.Keeper())))
	}

	// In the middle of an update, at whatever moment.
	for at := 5 * time.Second; at < 7*time.Minute; at += 15 * time.Second {
		w := newWorld(t)
		w.offers, w.kind[3] = 3, "silent"
		w.events[10*time.Minute+at] = func() { w.install(5); w.offers = 0 }
		w.live(6)
		if !w.rests(5) {
			t.Fatalf("after %s: %s", at, w.log.String())
		}
	}
}

// Nor is one that somebody installs while the old one cannot be put back yet: that is how a person helps.
func TestAnotherProgramWhilePuttingBack(t *testing.T) {
	w := newWorld(t)
	w.offers, w.kind[3] = 3, "silent"
	restarts, helped := 0, false
	w.refuses = func(line string) bool {
		if line == "restart "+service.Unit {
			restarts++
		}
		return restarts > 1 && !helped && strings.HasPrefix(line, "restart")
	}
	w.events[20*time.Minute] = func() { w.install(5); w.offers, helped = 0, true }
	w.live(20)
	if !helped || restarts < 3 || !w.rests(5) {
		t.Errorf("%d restarts\n%s", restarts, w.log.String())
	}
}

// A person stops the agent, at whatever moment: it is not started, and what is there fits together.
func TestAStoppedAgentIsNotStarted(t *testing.T) {
	for _, kind := range []string{"", "silent"} {
		for at := time.Duration(0); at < 7*time.Minute; at += 15 * time.Second {
			w := newWorld(t)
			w.offers, w.kind[3] = 3, kind
			w.events[10*time.Minute+at+time.Second] = func() { w.stop(service.Unit) }
			w.live(4)
			v := versionIn(w.read(w.s.Binary()))
			if w.procs[service.Unit].active != "inactive" || !w.rests(v) || v != 2 && kind != "" {
				t.Fatalf("stopped after %s: version %d, %s\n%s", at, v, w.procs[service.Unit].active, w.log.String())
			}
			if w.failure() != "" && kind == "" {
				t.Errorf("stopped after %s: %s", at, w.failure())
			}
		}
	}
	w := newWorld(t)
	w.stop(service.Unit)
	w.offers = 3
	w.live(4)
	if len(w.asked) != 0 {
		t.Error("an agent that is stopped takes offers")
	}
}

// Switched off in the middle of it: nobody will watch the new program any more, so the old one comes back.
func TestSwitchedOffDuringTheProof(t *testing.T) {
	w := newWorld(t)
	w.offers = 3
	w.events[11*time.Minute] = func() {
		_ = os.Remove(w.s.UnitPath("multi-user.target.wants/" + service.UpdateUnit))
		w.cancel()
	}
	w.live(3)
	if !w.rests(2) {
		t.Error(w.log.String())
	}
}

// Without an answer, with one that is none, or with "wait" nothing changes, for good, and it costs little.
func TestNothingToDo(t *testing.T) {
	answers := map[string]struct {
		answer func() (control.UpdateAnswer, error)
		asked  int // at most, in a day
	}{
		"wait":        {func() (control.UpdateAnswer, error) { return control.UpdateAnswer{State: "wait", Reason: "x"}, nil }, 290},
		"a new state": {func() (control.UpdateAnswer, error) { return control.UpdateAnswer{State: "dance"}, nil }, 290},
		"404":         {func() (control.UpdateAnswer, error) { return control.UpdateAnswer{}, &control.Refusal{Status: 404} }, 55},
		"garbage":     {func() (control.UpdateAnswer, error) { return control.UpdateAnswer{}, control.ErrNoAnswer }, 55},
		"no answer":   {func() (control.UpdateAnswer, error) { return control.UpdateAnswer{}, errors.New(time.Now().String()) }, 295},
		"it is no agent": {func() (control.UpdateAnswer, error) {
			return control.UpdateAnswer{}, &control.Refusal{Status: 401, Code: control.AgentRefused}
		}, 55},
	}
	for name, c := range answers {
		w := newWorld(t)
		w.answer = c.answer
		w.live(1)
		w.ops, w.did, w.asked = 0, nil, nil
		w.log.Reset()
		begin := w.now
		for w.idle = 1 << 20; w.now.Sub(begin) < 24*time.Hour; {
			w.events[w.now.Sub(w.begin)+24*time.Hour] = func() { w.cancel() }
			w.once()
		}
		if len(w.asked) > c.asked || strings.Count(w.log.String(), "\n") > 2 {
			t.Errorf("%s: %d questions in a day\n%s", name, len(w.asked), w.log.String())
		}
		for _, op := range w.did {
			if op != "ask" && op != "sleep" && op != "write /var/lib/nodes-agent-update/life.json" && !strings.HasPrefix(op, "systemctl show") {
				t.Errorf("%s: it does %s", name, op)
			}
		}
		if n := strings.Count(strings.Join(w.did, "\n"), "life.json"); n > 3 { // at the start, after an hour and at the end
			t.Errorf("%s: %d notes of its life in a day", name, n)
		}
		if !w.rests(2) {
			t.Error(name)
		}
	}
}

func TestDownloads(t *testing.T) {
	// It breaks off twice: nothing is counted.
	w := newWorld(t)
	w.offers = 3
	w.load = func(to io.Writer) error {
		if w.loads < 3 {
			_, _ = io.WriteString(to, programOf(3)[:20])
			return io.ErrUnexpectedEOF
		}
		_, err := io.WriteString(to, programOf(3))
		return err
	}
	w.live(5)
	w.rests(3)

	// It is another program than the offered one.
	w = newWorld(t)
	w.offers = 3
	w.load = func(to io.Writer) error { _, err := io.WriteString(to, programOf(4)); return err }
	w.live(8)
	if !w.rests(2) || !strings.Contains(w.failure(), "not the offered one") || w.loads != 3 {
		t.Errorf("%q, %d", w.failure(), w.loads)
	}
}

// Without space nothing is exchanged. When it ends after the exchange has begun, the old files come back all the same.
func TestAFullDisk(t *testing.T) {
	w := newWorld(t)
	w.offers, w.full = 3, true
	w.live(8)
	if versionIn(w.read(w.s.Binary())) != 2 || !strings.Contains(w.failure(), "cannot be written") {
		t.Errorf("%q\n%s", w.failure(), w.log.String())
	}

	good := newWorld(t)
	good.offers = 3
	good.live(2)
	for n := range good.ops {
		w := newWorld(t)
		w.offers, w.kind[3] = 3, "silent"
		filled := false
		w.refuses = func(string) bool { filled = filled || w.ops > n; w.full = filled; return false }
		w.live(3)
		w.full = false
		if v := versionIn(w.read(w.s.Binary())); v != 2 {
			t.Fatalf("full from %d on (%s): version %d is installed\n%s", n, good.did[n], v, w.log.String())
		}
		for _, p := range w.procs {
			if versionIn(p.program) != 2 || versionIn(p.unit) != 2 {
				t.Fatalf("full from %d on: %s runs version %d", n, p.name, versionIn(p.program))
			}
		}
	}
}

// Where systemd does not do what it is told, nothing is exchanged; and what is begun goes on until it does.
func TestSystemdRefuses(t *testing.T) {
	for _, command := range []string{"daemon-reload", "reset-failed"} {
		w := newWorld(t)
		w.offers = 3
		w.refuses = func(line string) bool { return strings.HasPrefix(line, command) }
		w.live(8)
		if !w.rests(2) || !strings.Contains(w.failure(), "nothing was changed") || slices.Contains(w.did, "write /usr/local/bin/nodes-agent") {
			t.Errorf("%s: %q", command, w.failure())
		}
	}
	w := newWorld(t)
	w.offers = 3
	n := 0
	w.refuses = func(line string) bool { // a while
		if strings.HasPrefix(line, "restart nodes-agent.service") {
			n++
		}
		return n > 0 && n < 5 && strings.HasPrefix(line, "restart")
	}
	w.live(3)
	if !w.rests(2) || !strings.Contains(w.failure(), "could not be started") {
		t.Errorf("%q\n%s", w.failure(), w.log.String())
	}
}

// What else holds an exchange back, for as long as it is there.
func TestWhatComesFirst(t *testing.T) {
	for name, c := range map[string][2]func(*world){
		"a pause of the old VPN": {func(w *world) { w.paused = true }, func(w *world) { w.paused = false }},
		"the runner is at it": {
			func(w *world) {
				w.write(w.s.Binary()+".swap", sumOf([]byte(programOf(3)))+" "+sumOf([]byte(programOf(2))))
				_ = os.Chtimes(w.s.Binary()+".swap", w.now, w.now)
			},
			func(w *world) { _ = os.Remove(w.s.Binary() + ".swap") }},
	} {
		w := newWorld(t)
		w.offers = 3
		c[0](w)
		w.live(4)
		if !w.rests(2) || w.loads != 0 {
			t.Errorf("%s: %s", name, w.log.String())
		}
		c[1](w)
		w.live(3)
		w.rests(3)
	}
	// Somebody has the lock.
	w := newWorld(t)
	w.offers = 3
	unlock, err := w.s.Lock(t.Context(), 0)
	if err != nil {
		t.Fatal(err)
	}
	w.live(3)
	if versionIn(w.read(w.s.Binary())) != 2 || w.failure() != "" {
		t.Error("it did not wait")
	}
	unlock()
	w.live(3)
	w.rests(3)
}

// The runner puts back a program that knows no updates, or somebody takes the agent off with such a program.
func TestItTakesItselfOff(t *testing.T) {
	w := newWorld(t)
	w.install(1)
	w.live(5)
	if w.s.UpdaterInstalled() || versionIn(w.read(w.s.Binary())) != 1 || exists(w.s.Keeper()) || exists(w.s.Journal()) || !w.nothingLeft() {
		t.Error(w.log.String())
	}
	if w.procs[service.Unit].active != "active" {
		t.Error("the agent does not run")
	}
	w = newWorld(t)
	_ = os.Remove(w.s.Binary())
	_ = os.Remove(w.s.UnitPath(service.Unit))
	w.t = quietly{t}
	w.live(5)
	if w.s.UpdaterInstalled() {
		t.Error(w.log.String())
	}
}

// quietly forgives that no program is installed.
type quietly struct{ *testing.T }

func (quietly) Errorf(string, ...any) {}

// The program is the offered one by its SHA-256, but names another build than the offer: the next question would be about that one.
func TestAnotherBuildInTheProgram(t *testing.T) {
	w := newWorld(t)
	w.answer = func() (control.UpdateAnswer, error) {
		return control.UpdateAnswer{State: "install", Offer: &control.UpdateOffer{Version: version(3), Build: buildOf(4), SHA256: sumOf([]byte(programOf(3))), OfferedAt: w.offeredAt}}, nil
	}
	w.offers = 3
	w.live(3)
	if !w.rests(2) || !strings.Contains(w.failure(), "names another build") {
		t.Errorf("%q\n%s", w.failure(), w.log.String())
	}
}

// The old program is back and has contact, but no answer about updates: nobody knows whether the new one was at fault.
func TestNobodyIsBlamedWithoutTheService(t *testing.T) {
	w := newWorld(t)
	w.offers, w.kind[3] = 3, "alone"
	good := func() (control.UpdateAnswer, error) {
		return control.UpdateAnswer{State: "install", Offer: &control.UpdateOffer{Version: version(3), Build: buildOf(3), SHA256: sumOf([]byte(programOf(3))), OfferedAt: w.offeredAt}}, nil
	}
	w.answer = func() (control.UpdateAnswer, error) {
		if strings.Contains(w.log.String(), "the old one is put back") && w.loads == 1 && w.now.Sub(w.begin) < 30*time.Minute {
			return control.UpdateAnswer{}, errors.New("no answer")
		}
		return good()
	}
	w.live(2)
	if !w.rests(2) || w.failure() != "" || !strings.Contains(w.log.String(), "does not answer the old one either") {
		t.Errorf("%q\n%s", w.failure(), w.log.String())
	}
}

// After a try that failed for everybody the next one begins only once the agent has contact again.
func TestTheNextTryWaitsForContact(t *testing.T) {
	w := newWorld(t)
	w.offers = 3
	until := w.now.Add(time.Hour)
	w.unheard = func(at time.Time) bool { return w.loads > 0 && at.Before(until) }
	w.live(5)
	if !w.rests(2) || w.loads != 1 || w.failure() != "" {
		t.Errorf("%d downloads, %q\n%s", w.loads, w.failure(), w.log.String())
	}
	w.live(12)
	if !w.rests(3) || w.loads != 2 {
		t.Errorf("%d downloads\n%s", w.loads, w.log.String())
	}
}

// What is kept is what was proven, also when its copy has become another one meanwhile.
func TestTheCopyIsComparedBeforeItIsKept(t *testing.T) {
	w := newWorld(t)
	w.offers = 3
	w.events[11*time.Minute] = func() { w.write(w.s.Staged(), programOf(5)) }
	w.live(3)
	if !w.rests(3) || w.loads != 2 || !strings.Contains(w.log.String(), "its copy is gone") { // no fault of the program, so it is tried again
		t.Errorf("%q\n%s", w.failure(), w.log.String())
	}
}

// What begins during the download holds the exchange back, too: a pause of the old VPN, or the end of the updater.
func TestTheLastMomentBeforeTheExchange(t *testing.T) {
	w := newWorld(t)
	w.offers = 3
	w.load = func(to io.Writer) error {
		w.paused = true
		_, err := io.WriteString(to, programOf(3))
		return err
	}
	w.live(2)
	if !w.rests(2) || slices.Contains(w.did, "write /usr/local/bin/nodes-agent") {
		t.Error(w.log.String())
	}

	w = newWorld(t)
	w.offers, w.idle = 3, 3
	w.refuses = func(line string) bool {
		if strings.HasPrefix(line, "reset-failed") {
			w.cancel()
		}
		return false
	}
	w.once()
	if !w.rests(2) || slices.Contains(w.did, "write /usr/local/bin/nodes-agent") {
		t.Error(w.log.String())
	}
}

// Somebody has the lock and does not give it back: the old program comes back all the same, a minute later.
func TestPuttingBackDoesNotWaitForTheLock(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		w := newWorld(t)
		w.offers, w.kind[3] = 3, "silent"
		var free func()
		w.events[11*time.Minute] = func() {
			var err error
			if free, err = w.s.Lock(t.Context(), 0); err != nil {
				t.Fatal(err)
			}
			if damaged {
				w.write(w.s.Journal(), "{")
				w.cancel()
			}
		}
		back := time.Time{}
		w.refuses = func(line string) bool {
			if back.IsZero() && line == "restart "+service.Unit && free != nil {
				back = w.now
			}
			return false
		}
		w.live(4)
		if took := back.Sub(w.begin) - 10*time.Minute; back.IsZero() || took > 5*time.Minute || versionIn(w.procs[service.Unit].program) != 2 ||
			!strings.Contains(w.log.String(), "go on without it") {
			t.Fatalf("damaged %v: after %s, version %d\n%s", damaged, took, versionIn(w.procs[service.Unit].program), w.log.String())
		}
		free()
		w.live(3)
		w.once() // a later start takes away what is left
		w.nothingLeft()
	}
}

// What the updater notes of itself, by which the start of the network sees whether it works.
func TestTheLifeOfTheUpdater(t *testing.T) {
	w := newWorld(t)
	if _, ran := w.s.Lives(); ran {
		t.Error("it has not run yet")
	}
	w.live(1)
	if is, ran := w.s.Lives(); !ran || is.Starts != 0 {
		t.Errorf("after a good end: %+v, %v", is, ran)
	}
	w.offers = 3
	for n := 1; n < 7; n++ { // it breaks down with each offer
		w.when, w.idle = "before", 3
		w.cutWhen = func(op string) bool { return op == "download" }
		if !w.once() {
			t.Fatal("not cut")
		}
		if is, ran := w.s.Lives(); !ran || is.Starts != n {
			t.Fatalf("%d starts: %+v, %v", n, is, ran)
		}
	}
	// It runs for more than an hour, and then the machine ends.
	w.offers, w.idle = 0, 100
	w.cutWhen = func(string) bool { return w.log.Len() > 0 && w.now.Sub(w.begin) > 3*time.Hour }
	if !w.once() {
		t.Fatal("not cut")
	}
	if is, ran := w.s.Lives(); !ran || is.Starts != 0 {
		t.Errorf("after three hours: %+v, %v", is, ran)
	}
	w.write(w.s.Keeper(), programOf(4)+"x")
	if _, ran := w.s.Lives(); ran {
		t.Error("another program has not run")
	}
}

// The trial of a new program as the updater: it does all that a round does, and changes nothing.
func TestTry(t *testing.T) {
	for name, c := range map[string]struct {
		breaks func(*world)
		ok     bool
	}{
		"good": {func(w *world) {}, true},
		"the runner is at it": {func(w *world) {
			w.write(w.s.Binary()+".swap", sumOf([]byte(programOf(2))))
			_ = os.Chtimes(w.s.Binary()+".swap", w.now, w.now)
		}, true},
		"in the middle of it":     {func(w *world) { w.write(w.s.Journal(), `{"version":1,"step":"proof","offer":{}}`) }, true},
		"another one":             {func(w *world) { w.write(w.s.Staged(), programOf(3)) }, false},
		"systemd says nothing":    {func(w *world) { w.refuses = func(string) bool { return true } }, false},
		"no state of the network": {func(w *world) { w.away = nil }, false},
		"units are read-only":     {func(w *world) { _ = os.Chmod(filepath.Dir(w.s.UnitPath("x")), 0o500) }, false},
		"programs are read-only":  {func(w *world) { _ = os.Chmod(filepath.Dir(w.s.Binary()), 0o500) }, false},
	} {
		w := newWorld(t)
		w.write(w.s.Staged(), programOf(2))
		unlock, err := w.s.Lock(t.Context(), 0) // whoever tries it has the lock
		if err != nil {
			t.Fatal(err)
		}
		c.breaks(w)
		said := ""
		all := func() string {
			var b strings.Builder
			_ = filepath.WalkDir(w.s.Root, func(p string, d fs.DirEntry, err error) error {
				if err == nil {
					if p == w.s.TrialFile() {
						said = w.read(p)
						return nil
					}
					b.WriteString(p + "\n" + w.read(p) + "\n")
				}
				return nil
			})
			return b.String()
		}
		before := all()
		err = Try(t.Context(), Options{Service: w.s, Log: slog.New(slog.NewTextHandler(&w.log, nil)), Systemctl: w.systemctl, Now: func() time.Time { return w.now },
			Door: func() (Door, func(), error) {
				if w.away == nil {
					return nil, nil, errors.New("no state")
				}
				return w, func() {}, nil
			}})
		unlock()
		if (err == nil) != c.ok || all() != before || len(w.asked) != 0 || err != nil && said != oneLine(err.Error()) || err == nil && said != "" {
			t.Errorf("%s: %v, changed: %v, %d questions, said %q", name, err, all() != before, len(w.asked), said)
		}
		_ = os.Chmod(filepath.Dir(w.s.UnitPath("x")), 0o755)
		_ = os.Chmod(filepath.Dir(w.s.Binary()), 0o755)
	}
}

// When the lock is taken at the start (as by ExecStartPre after a power cut between copying and exchange), the copies stay while locked and are
// cleaned up in a later round without restarting the updater. A stale backup of a masked unit is also removed in exchange before any rollback can use it.
func TestCleanRetriesWhenStartupLockIsBusy(t *testing.T) {
	seed := func(w *world) []string {
		w.write(service.Back(w.s.Binary()), programOf(2))
		w.write(service.Back(w.s.UnitPath(service.Unit)), unitOf(service.Unit, 2))
		w.write(service.Back(w.s.UnitPath(service.DockerUnit)), unitOf(service.DockerUnit, 2))
		w.write(w.s.Staged(), programOf(3))
		return []string{
			service.Back(w.s.Binary()),
			service.Back(w.s.UnitPath(service.Unit)),
			service.Back(w.s.UnitPath(service.DockerUnit)),
			w.s.Staged(),
		}
	}
	assertAllPresent := func(t *testing.T, w *world, paths []string, when string) {
		t.Helper()
		for _, p := range paths {
			if !exists(p) {
				t.Errorf("%s: %s was removed prematurely", when, w.short(p))
			}
		}
	}

	t.Run("released before first round", func(t *testing.T) {
		w := newWorld(t)
		leftovers := seed(w)
		unlock, err := w.s.Lock(t.Context(), 0)
		if err != nil {
			t.Fatal(err)
		}
		unlocked := false
		start := w.now.Sub(w.begin)
		w.events[start+5*time.Second] = func() {
			assertAllPresent(t, w, leftovers, "while locked at start")
			unlock()
			unlocked = true
		}
		w.idle = 0 // single Run, one round at soon (10s), no restart
		w.once()
		if !unlocked {
			t.Fatal("lock was not released")
		}
		if len(w.asked) != 1 || !w.rests(2) {
			t.Errorf("%d questions\n%s", len(w.asked), w.log.String())
		}
	})

	t.Run("held across first round and released before second", func(t *testing.T) {
		w := newWorld(t)
		leftovers := seed(w)
		unlock, err := w.s.Lock(t.Context(), 0)
		if err != nil {
			t.Fatal(err)
		}
		unlocked := false
		start := w.now.Sub(w.begin)
		w.events[start+30*time.Second] = func() {
			if len(w.asked) != 1 {
				t.Errorf("expected round 1 to have run before unlock, got %d questions", len(w.asked))
			}
			assertAllPresent(t, w, leftovers, "while locked across round 1")
			unlock()
			unlocked = true
		}
		w.idle = 1 // single Run, round 1 (locked) then round 2 (unlocked), no restart
		w.once()
		if !unlocked {
			t.Fatal("lock was not released")
		}
		if len(w.asked) != 2 || !w.rests(2) {
			t.Errorf("%d questions\n%s", len(w.asked), w.log.String())
		}
	})

	t.Run("masked docker unit stale backup removed in exchange", func(t *testing.T) {
		w := newWorld(t)
		seed(w)
		dockerUnit := w.s.UnitPath(service.DockerUnit)
		if err := os.Remove(dockerUnit); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/dev/null", dockerUnit); err != nil {
			t.Fatal(err)
		}
		w.stop(service.DockerUnit)
		w.reload()

		unlock, err := w.s.Lock(t.Context(), 0)
		if err != nil {
			t.Fatal(err)
		}
		unlocked := false
		w.offers, w.kind[3] = 3, "silent"
		// Keep the lock held across startup clean() and round()'s clean(), releasing right before exchange().
		w.load = func(to io.Writer) error {
			if !unlocked {
				if !exists(service.Back(dockerUnit)) {
					t.Error("expected stale docker backup to still exist while locked")
				}
				unlock()
				unlocked = true
			}
			_, err := io.WriteString(to, programOf(3))
			return err
		}
		w.idle = 2
		w.once()
		if !unlocked {
			t.Fatal("lock was not released")
		}
		target, err := os.Readlink(dockerUnit)
		if err != nil || target != "/dev/null" {
			t.Errorf("masked docker unit was altered: target=%q err=%v\n%s", target, err, w.log.String())
		}
		if versionIn(w.read(w.s.Binary())) != 2 || versionIn(w.read(w.s.UnitPath(service.Unit))) != 2 || w.failure() == "" || !w.nothingLeft() {
			t.Errorf("version %d, failure %q\n%s", versionIn(w.read(w.s.Binary())), w.failure(), w.log.String())
		}
	})
}

// Nothing is removed while an update is being proven, whether clean() is called directly or after resuming a proof with the lock held and released.
func TestNothingRemovedDuringProof(t *testing.T) {
	t.Run("resumed proof keeps copies intact until proof completes", func(t *testing.T) {
		w := newWorld(t)
		w.offers = 3
		w.when, w.idle = "before", 3
		w.cutWhen = func(op string) bool { return op == "sleep" && versionIn(w.read(w.s.Binary())) == 3 }
		if !w.once() {
			t.Fatal("expected cut off during proving")
		}
		var j journal
		if err := json.Unmarshal([]byte(w.read(w.s.Journal())), &j); err != nil || j.Step != proving {
			t.Fatalf("expected journal step %q, got %q (%v)", proving, j.Step, err)
		}
		copies := []string{
			service.Back(w.s.Binary()),
			service.Back(w.s.UnitPath(service.Unit)),
			service.Back(w.s.UnitPath(service.DockerUnit)),
			w.s.Staged(),
		}
		for _, p := range copies {
			if !exists(p) {
				t.Fatalf("expected %s to exist when cut in proving", w.short(p))
			}
		}

		// Hold the lock across resume, then release it mid-proof while proving is still active.
		w.cutWhen, w.cut = nil, -1
		w.did = nil
		unlock, err := w.s.Lock(t.Context(), 0)
		if err != nil {
			t.Fatal(err)
		}
		checkedLocked, checkedUnlocked := false, false
		resumedAt := w.now.Sub(w.begin)
		w.events[resumedAt+30*time.Second] = func() {
			for _, p := range copies {
				if !exists(p) {
					t.Errorf("during proof (locked): %s was removed", w.short(p))
				}
			}
			unlock()
			checkedLocked = true
		}
		w.events[resumedAt+60*time.Second] = func() {
			var cur journal
			if err := json.Unmarshal([]byte(w.read(w.s.Journal())), &cur); err != nil || cur.Step != proving {
				t.Errorf("expected still in %q at +60s, got %q (%v)", proving, cur.Step, err)
			}
			for _, p := range copies {
				if !exists(p) {
					t.Errorf("during proof (unlocked): %s was removed", w.short(p))
				}
			}
			checkedUnlocked = true
		}

		w.live(3)
		if !checkedLocked || !checkedUnlocked {
			t.Fatalf("proof checks did not run: locked=%v unlocked=%v", checkedLocked, checkedUnlocked)
		}
		// Verify no backup or staged file was removed before keep() renamed staged to keeper.
		keptAt := slices.Index(w.did, "rename "+w.short(w.s.Staged()))
		if keptAt < 0 {
			t.Fatalf("expected staged rename in ops: %v", w.did)
		}
		for _, op := range w.did[:keptAt] {
			for _, p := range copies {
				if op == "remove "+w.short(p) {
					t.Errorf("%s was removed before proof completed (op %q)", w.short(p), op)
				}
			}
		}
		if !w.rests(3) {
			t.Error(w.log.String())
		}
	})

	t.Run("clean is a no-op during proving step", func(t *testing.T) {
		w := newWorld(t)
		copies := []string{
			service.Back(w.s.Binary()),
			service.Back(w.s.UnitPath(service.Unit)),
			service.Back(w.s.UnitPath(service.DockerUnit)),
			w.s.Staged(),
		}
		w.write(copies[0], programOf(2))
		w.write(copies[1], unitOf(service.Unit, 2))
		w.write(copies[2], unitOf(service.DockerUnit, 2))
		w.write(copies[3], programOf(3))

		u := &updater{
			Options: Options{Service: w.s, Log: slog.New(slog.NewTextHandler(&w.log, nil)), Disk: w}.withDefaults(),
			j:       journal{Version: journalVersion, Step: proving},
			dirty:   true,
		}
		u.clean()
		for _, p := range copies {
			if !exists(p) {
				t.Errorf("clean() during proving removed %s", w.short(p))
			}
		}
		// Once the step is cleared, clean() removes all copies and clears dirty.
		u.j.Step = ""
		u.clean()
		if u.dirty || !w.nothingLeft() {
			t.Errorf("expected cleanup after step cleared: dirty=%v\n%s", u.dirty, w.log.String())
		}
	})
}

func TestWaitForReleaseStepsReportsWaitingAndProceedsWhenIdle(t *testing.T) {
	w := newWorld(t)
	w.offers = 3
	start := w.now
	// Busy for 12 minutes from when the offer is first picked up, then idle.
	var busyUntil time.Time
	w.busy = func() string {
		if busyUntil.IsZero() {
			busyUntil = w.now.Add(12 * time.Minute)
		}
		if w.now.Before(busyUntil) {
			return "a step runs in rel-1"
		}
		return ""
	}
	w.live(3)
	if !w.rests(3) || w.failure() != "" || w.loads != 1 {
		t.Fatalf("did not finish cleanly: failure=%q loads=%d\n%s", w.failure(), w.loads, w.log.String())
	}
	// While busy past 5m, round() asked with Waiting populated (reason + since), and cleared it once installed.
	var waited []control.UpdateQuestion
	for _, q := range w.asked {
		if q.Waiting != nil {
			waited = append(waited, q)
		}
	}
	if len(waited) < 2 {
		t.Fatalf("expected at least 2 waiting reports during 12m busy window, got %d (%+v)", len(waited), w.asked)
	}
	for _, q := range waited {
		if q.Waiting.Reason != "a step runs in rel-1" {
			t.Errorf("unexpected wait reason %q", q.Waiting.Reason)
		}
		if q.Waiting.Since.Before(start) || !q.Waiting.Since.Equal(waited[0].Waiting.Since) {
			t.Errorf("inconsistent waitSince: %v vs %v", q.Waiting.Since, waited[0].Waiting.Since)
		}
	}
	if last := w.asked[len(w.asked)-1]; last.Waiting != nil || last.Installed != buildOf(3) {
		t.Errorf("expected waiting cleared after install, got %+v", last)
	}
	// Wait message is logged once, not on every 15s poll.
	if n := strings.Count(w.log.String(), "the update of the agent waits for release steps to end"); n != 1 {
		t.Errorf("expected wait logged once, got %d\n%s", n, w.log.String())
	}
}

func TestWaitForReleaseStepsIsBounded(t *testing.T) {
	w := newWorld(t)
	w.offers = 3
	// Unresponsive Docker error counts as busy inside the same 2h cap and logs once.
	w.busy = func() string { return "it is not known what runs: dial unix /var/run/docker.sock: i/o timeout" }
	before := w.now
	w.live(3)
	if !w.rests(3) || w.failure() != "" || w.loads != 1 {
		t.Fatalf("did not proceed after 2h cap: failure=%q loads=%d\n%s", w.failure(), w.loads, w.log.String())
	}
	if elapsed := w.now.Sub(before); elapsed < busyWait {
		t.Fatalf("proceeded too early: elapsed=%s < %s", elapsed, busyWait)
	}
	if n := strings.Count(w.log.String(), "the update of the agent waits for release steps to end"); n != 1 {
		t.Errorf("expected wait logged once across 2h, got %d", n)
	}
	if !strings.Contains(w.log.String(), "the update of the agent goes on although a release step runs") {
		t.Errorf("expected warning when cap elapsed\n%s", w.log.String())
	}
}

func TestWaitSincePersistsAcrossUpdaterRestart(t *testing.T) {
	w := newWorld(t)
	w.offers = 3
	w.busy = func() string { return "a step runs in rel-long" }
	start := w.now
	// Run for 40 minutes, then kill the updater and restart it.
	w.cutWhen = func(op string) bool { return w.now.Sub(start) >= 40*time.Minute && op == "sleep" }
	w.idle = 3
	if !w.once() {
		t.Fatal("expected cut while waiting")
	}
	var j journal
	if err := json.Unmarshal([]byte(w.read(w.s.Journal())), &j); err != nil || j.WaitSince == nil {
		t.Fatalf("expected waitSince persisted in journal, got %+v (%v)", j, err)
	}
	savedSince := *j.WaitSince
	// Restart without resetting the 2h cap: it should proceed at savedSince + 2h, not restart + 2h.
	w.cutWhen, w.cut = nil, -1
	var downloadedAt time.Time
	w.load = func(to io.Writer) error {
		downloadedAt = w.now
		_, err := io.WriteString(to, programOf(3))
		return err
	}
	w.live(3)
	if !w.rests(3) || downloadedAt.IsZero() {
		t.Fatalf("expected update to finish after persisted cap: downloadedAt=%v\n%s", downloadedAt, w.log.String())
	}
	if delta := downloadedAt.Sub(savedSince); delta < busyWait || delta > busyWait+time.Minute {
		t.Errorf("download happened %s after original waitSince (want ~%s)", delta, busyWait)
	}
}

func TestStepStartingDuringDownloadIsNotCut(t *testing.T) {
	w := newWorld(t)
	w.offers = 3
	stepActive := false
	stepStarted := false
	w.busy = func() string {
		if stepActive {
			return "a step runs in rel-during-download"
		}
		return ""
	}
	w.load = func(to io.Writer) error {
		if !stepStarted {
			stepStarted = true
			stepActive = true
			// Step finishes 2 minutes after download began.
			w.events[w.now.Sub(w.begin)+2*time.Minute] = func() { stepActive = false }
		}
		_, err := io.WriteString(to, programOf(3))
		return err
	}
	w.live(3)
	if !w.rests(3) || w.failure() != "" {
		t.Fatalf("did not finish cleanly: failure=%q\n%s", w.failure(), w.log.String())
	}
	if w.loads < 2 {
		t.Errorf("expected exchange to abort on busy recheck and download again after idle; loads=%d", w.loads)
	}
}

func TestNeverWaitsDuringTryRollbackOrResume(t *testing.T) {
	t.Run("try never calls busy", func(t *testing.T) {
		w := newWorld(t)
		w.write(w.s.Staged(), programOf(2))
		busyCalls := 0
		err := Try(t.Context(), Options{
			Service: w.s, Version: version(2), Log: slog.New(slog.NewTextHandler(&w.log, nil)),
			Disk: w, Systemctl: w.systemctl, Program: w.program,
			Door: func() (Door, func(), error) { return w, func() {}, nil },
			Now:  func() time.Time { return w.now },
			Busy: func(context.Context) string { busyCalls++; return "a step runs" },
		})
		if err != nil {
			t.Fatalf("Try failed: %v", err)
		}
		if busyCalls != 0 {
			t.Errorf("Try called Busy %d times, want 0", busyCalls)
		}
	})

	t.Run("rollback and cut-off resume never wait for busy", func(t *testing.T) {
		w := newWorld(t)
		w.offers, w.kind[3] = 3, "silent"
		busy := false
		w.busy = func() string {
			if busy {
				return "a step runs in rel-never-blocks-rollback"
			}
			return ""
		}
		// Cut right after exchange enters proving, then turn busy ON before resuming!
		w.when, w.idle = "before", 3
		w.cutWhen = func(op string) bool { return op == "sleep" && versionIn(w.read(w.s.Binary())) == 3 }
		if !w.once() {
			t.Fatal("expected cut in proving")
		}
		busy = true
		w.cutWhen, w.cut = nil, -1
		before := w.now
		w.live(2)
		if !w.rests(2) || w.failure() == "" {
			t.Fatalf("expected immediate rollback: failure=%q\n%s", w.failure(), w.log.String())
		}
		// Must not have waited the 2h busyWait cap during resume/rollback.
		if elapsed := w.now.Sub(before); elapsed >= 30*time.Minute {
			t.Errorf("rollback/resume waited %s while busy", elapsed)
		}
	})
}

func TestDefaultBusySkipsSocketWhenDockerServiceInactive(t *testing.T) {
	dir, err := os.MkdirTemp("", "nu-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	dialed := make(chan struct{}, 1)
	go func() {
		conn, err := ln.Accept()
		if err == nil {
			_ = conn.Close()
			dialed <- struct{}{}
		}
	}()

	w := newWorld(t)
	u := &updater{Options: Options{Service: w.s, Systemctl: w.systemctl, Log: slog.New(slog.NewTextHandler(&w.log, nil))}.withDefaults()}
	docker := &engine.Client{Socket: sock, Timeout: time.Second}

	// docker.service is inactive in w.procs: socket must NEVER be touched.
	if got := u.defaultBusy(t.Context(), docker); got != "" {
		t.Fatalf("got %q, want empty when docker.service is inactive", got)
	}
	select {
	case <-dialed:
		t.Fatal("docker.sock was dialed even though docker.service is inactive")
	default:
	}

	// When docker.service is active and Docker does not answer (closed socket), it counts as busy.
	_ = ln.Close()
	w.procs["docker.service"] = &proc{name: "docker.service", active: "active", pid: 42}
	if got := u.defaultBusy(t.Context(), docker); !strings.HasPrefix(got, "it is not known what runs:") {
		t.Fatalf("got %q, want busy error when docker.service is active but unreachable", got)
	}
}
