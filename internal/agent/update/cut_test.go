package update

import (
	"fmt"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/service"
)

// changes is of what is cut in more than one place; of the rest nothing stays.
func changes(op string) bool {
	return strings.HasPrefix(op, "write") || strings.HasPrefix(op, "rename") || strings.HasPrefix(op, "remove") || op == "systemctl daemon-reload" ||
		strings.HasPrefix(op, "systemctl re") || strings.HasPrefix(op, "systemctl start")
}

// Every row of the table in nodes-17: the updater is ended at each thing that it does, before it, in the middle of it and after it, alone or with the
// machine. Then it starts anew. At every moment a whole program is installed and has a unit that it can run with (world.fits), and in the end all is of
// one version: the new one when it works, else the old one with the failure told.
func TestCutOffAnywhere(t *testing.T) {
	for _, kind := range []string{"", "silent", "ends", "docker ends", "check", "updater"} {
		t.Run("kind "+kind, func(t *testing.T) {
			t.Parallel()
			start := func() *world {
				w := newWorld(t)
				w.offers, w.kind[3] = 3, kind
				return w
			}
			whole := start()
			whole.live(3)
			rows := map[string]bool{}
			for n, op := range whole.did {
				for _, when := range []string{"before", "in", "after"} {
					if when == "in" && !strings.HasPrefix(op, "write") || when != "before" && !changes(op) {
						continue
					}
					for _, power := range []bool{false, true} {
						w := start()
						w.cut, w.when, w.power = n, when, power
						w.live(4)
						name := fmt.Sprintf("%q, cut off %s op %d, %s, power %v", kind, when, n, op, power)
						ok := false
						if kind == "" {
							ok = w.rests(3) && w.failure() == ""
						} else {
							ok = w.rests(2) && w.failure() != ""
						}
						if !ok || t.Failed() {
							t.Fatalf("%s: %q\n%s", name, w.failure(), w.log.String())
						}
						for _, step := range []string{exchanging, proving, restoring, judging} {
							rows[step] = rows[step] || strings.Contains(w.log.String(), "during="+step)
						}
					}
				}
			}
			if !rows[exchanging] || !rows[proving] || kind != "" && (!rows[restoring] || !rows[judging]) {
				t.Errorf("%q: not every step was cut: %v", kind, rows)
			}
		})
	}
}

// Cut off again and again: at the third time the offer has failed, and the old program is there.
func TestCutOffEachTime(t *testing.T) {
	for _, step := range []string{"write /etc/systemd/system/nodes-agent.service", "systemctl restart nodes-agent.service", "sleep"} {
		w := newWorld(t)
		w.offers = 3
		cuts := 0
		for ; cuts < 10 && w.failure() == ""; cuts++ {
			w.when, w.power = "before", true
			// The next time that it comes to this step with the new program there.
			w.cutWhen = func(op string) bool { return op == step && versionIn(w.read(w.s.Binary())) == 3 }
			w.idle = 3
			if !w.once() {
				break
			}
			w.reload()
			w.start(service.Unit)
			w.start(service.DockerUnit)
			if cuts == 2 { // now it is left alone
				w.cutWhen = nil
				w.live(3)
			}
		}
		if cuts != 3 || !w.rests(2) || !strings.Contains(w.failure(), "cut off 3 times") {
			t.Errorf("%s: %d cuts, %q\n%s", step, cuts, w.failure(), w.log.String())
		}
	}
}

// The updater that takes a program over that somebody installed, and the one that takes itself off, cut off anywhere.
func TestCutOffWhileItTakesOver(t *testing.T) {
	for _, v := range []int{1, 5} {
		start := func() *world {
			w := newWorld(t)
			w.install(v)
			return w
		}
		whole := start()
		whole.live(3)
		for n, op := range whole.did {
			for _, when := range []string{"before", "in", "after"} {
				w := start()
				w.cut, w.when, w.power = n, when, true
				w.live(4)
				is := versionIn(w.read(w.s.Binary()))
				if is != v || v == 5 && !w.rests(5) || v == 1 && w.s.UpdaterInstalled() || t.Failed() {
					t.Fatalf("version %d, cut off %s op %d, %s: %d\n%s", v, when, n, op, is, w.log.String())
				}
			}
		}
	}
}

// A damaged journal: what is on the disk still says what to do.
func TestADamagedJournal(t *testing.T) {
	whole := newWorld(t)
	whole.offers, whole.kind[3] = 3, "silent"
	whole.live(3)
	for n, op := range whole.did {
		w := newWorld(t)
		w.offers, w.kind[3] = 3, "silent"
		w.cut, w.when, w.idle = n, "before", 3
		if !w.once() {
			t.Fatal("not cut")
		}
		w.write(w.s.Journal(), "{")
		w.live(4)
		if !w.rests(2) || w.failure() == "" {
			t.Fatalf("op %d, %s: %s", n, op, w.log.String())
		}
	}
}
