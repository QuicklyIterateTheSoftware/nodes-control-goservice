package endtoend

import (
	"fmt"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The cases of nodes-99 (the detached installation of the updater) and nodes-101 (the later cleaning).

func fake(name, does string) string {
	return fmt.Sprintf("printf '#!/bin/bash\\n%%s\\n' '%[2]s' > /usr/local/sbin/%[1]s; chmod +x /usr/local/sbin/%[1]s\n", name, does)
}

const (
	// Each call that changes something takes 9 s, which is more than the 6.7 s of before. The one of this trial's own shell is the real one.
	slowSystemctl = `cat > /usr/local/sbin/systemctl <<'S'
#!/bin/bash
case "$1" in daemon-reload|start|stop|restart) sleep 9 ;; esac
exec /usr/bin/systemctl "$@"
S
chmod +x /usr/local/sbin/systemctl; hash -r
`
	fastSystemctl = `rm -f /usr/local/sbin/systemctl; hash -r
`
	trialFails = `mkdir -p /etc/systemd/system/nodes-agent-update-trial.service.d
printf '[Service]\nExecStartPre=/bin/false\n' > /etc/systemd/system/nodes-agent-update-trial.service.d/trial.conf; /usr/bin/systemctl daemon-reload
`
	trialHangs = `mkdir -p /etc/systemd/system/nodes-agent-update-trial.service.d
printf '[Service]\nExecStartPre=/bin/sleep 1000\n' > /etc/systemd/system/nodes-agent-update-trial.service.d/trial.conf; /usr/bin/systemctl daemon-reload
`
	noDrop = `rm -rf /etc/systemd/system/nodes-agent-update-trial.service.d; /usr/bin/systemctl daemon-reload
`
	helpers  = `/usr/bin/systemctl list-units --all --no-legend --plain 'nodes-agent-update-install*' | awk '{print $1, $3, $4}'`
	netStart = `/usr/bin/systemctl show nodes-agent -p ActiveEnterTimestampMonotonic -p NRestarts -p MainPID | tr '\n' ' '`
	saidBy   = `journalctl --no-pager -b -o short-monotonic -u 'nodes-agent-update-install*' | tail -n 14 | cut -c1-260`
)

// trying lets the start of the network hand over to a helper that cannot do it: it sleeps between two tries, or is in the middle of one.
func (r *trial) trying(damage string, inside bool) {
	r.t.Helper()
	r.mark()
	d := trialFails
	if inside {
		d = trialHangs
	}
	r.must(damage + d + "sync") // else a power cut takes the drop-in, too
	r.must("/usr/bin/systemctl restart nodes-agent")
	r.trysNow(inside)
	is := r.must(now)
	r.proof(strings.Contains(is, "active=inactive") || strings.Contains(is, "active=activating") || strings.Contains(is, "active=failed"), "the updater does not run and the helper is at it: %s; helper %s", is, r.must(helpers))
}

func (r *trial) trysNow(inside bool) {
	r.t.Helper()
	what := `journalctl --no-pager -b -u 'nodes-agent-update-install*' --since "$(cat /run/trial/since)" | grep -q retrying`
	if inside {
		what = `/usr/bin/systemctl is-active nodes-agent-update-trial | grep -q activating`
	}
	r.until("the helper is at it", 2*time.Minute, func() bool { _, err := r.sh(what); return err == nil })
	r.say("the helper is at it (in a try: %v): %s", inside, r.must(helpers))
	if r.must(helpers) == "" {
		r.t.Error("there is no helper")
	}
}

// sameNetwork looks that the updater came without a new start of the network.
func (r *trial) sameNetwork(was string) {
	r.t.Helper()
	if now := r.must(netStart); now != was {
		r.t.Errorf("THE NETWORK WAS STARTED ANEW: %s, before %s", now, was)
	}
}

func (r *trial) noHelper(most time.Duration) {
	r.t.Helper()
	took := r.until("no helper is left", most, func() bool { return r.must(helpers) == "" })
	r.say("no helper is left after %d s", int(took.Seconds()))
}

// slowly is a systemctl that takes longer than the start line gives it.
func slowly(boot bool, names ...string) func(*trial) {
	return func(r *trial) {
		for _, name := range names {
			w := ways[name]
			r.must(w.begin + "true")
			r.as(name)
			what := "restart"
			if boot {
				what = "boot"
				r.down()
				r.boot()
			} else {
				r.must("/usr/bin/systemctl restart nodes-agent")
			}
			r.held(what + ", " + r.inside.Name + ", " + name)
			was := r.must(netStart)
			r.settles(r.inside, 6*time.Minute)
			r.sameNetwork(was)
			r.noHelper(time.Minute)
			r.say("the helper said:\n%s", r.must(saidBy))
			r.must(w.end + "true")
		}
	}
}

// throttle gives the machine only a part of the time, from outside.
func (r *trial) throttle(part float64) (stop func()) {
	p, end, ended := r.qemu.Process, make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		for {
			select {
			case <-end:
				_ = p.Signal(syscall.SIGCONT)
				return
			case <-r.gone:
				return
			default:
			}
			_ = p.Signal(syscall.SIGCONT)
			time.Sleep(time.Duration(100*part) * time.Millisecond)
			_ = p.Signal(syscall.SIGSTOP)
			time.Sleep(time.Duration(100*(1-part)) * time.Millisecond)
		}
	}()
	return func() { close(end); <-ended }
}

// slowMachine is a start of a machine that is several times slower than this one, which is slow already.
func slowMachine(damage string, part float64) func(*trial) {
	return func(r *trial) {
		r.must(damage + "true")
		r.say("before the start: %s", r.must(now))
		r.down()
		r.slowStart(part)
	}
}

// slowStart starts the machine with a part of the time, and looks that the updater comes.
func (r *trial) slowStart(part float64) {
	r.t.Helper()
	console := r.on(true)
	full := r.throttle(part)
	r.untilOr(r.broken, "the slow machine starts", 12*time.Minute, func() bool {
		if strings.Contains(r.console(console), "Kernel panic") {
			r.say("the kernel did not start in the emulator; once more")
			full()
			r.off()
			console = r.on(true)
			full = r.throttle(part)
		}
		_, err := r.sh("systemctl is-active trial-net")
		return err == nil
	})
	r.until("the network runs", 6*time.Minute, func() bool { out, _ := r.sh(held); _, _, ok := heldFor(out); return ok })
	was := r.must(netStart)
	r.held(fmt.Sprintf("boot with %d %% of the time, %s", int(part*100), r.inside.Name))
	_, at, _ := heldFor(r.must(held))
	r.proof(at > 50000, "the machine was slow: the network ran %d s after the kernel began, and about 30 s are usual; %s", at/1000, r.must(now))
	if r.inside.Name == "before" {
		time.Sleep(3 * time.Minute)
		r.say("the updater of before is %s", r.must("systemctl is-active nodes-agent-update || true"))
		full()
		r.must("systemctl restart nodes-agent")
		r.settles(r.inside, 5*time.Minute)
		return
	}
	took := r.until("the updater runs", 11*time.Minute, func() bool { out, _ := r.sh("systemctl is-active nodes-agent-update"); return out == "active" })
	r.say("MEASURED: the updater ran %d s after that, still slow", int(took.Seconds()))
	r.say("the helper said:\n%s", r.must(saidBy))
	full()
	r.settles(r.inside, 6*time.Minute)
	r.sameNetwork(was)
	r.noHelper(time.Minute)
}

func retryUninstall(inside bool) func(*trial) {
	return func(r *trial) {
		r.trying(noUpdater, inside)
		since := time.Now()
		out, err := r.sh("nodes-agent uninstall 2>&1")
		r.say("MEASURED: uninstall took %d s: %s %v", int(time.Since(since).Seconds()), out, err)
		if err != nil { // it may say that it is busy, and then nothing has changed; a second one has to do it
			r.say("the second one: %s", r.must("test -e /usr/local/bin/nodes-agent; sleep 60; nodes-agent uninstall 2>&1"))
		}
		r.must(noDrop + "true")
		for _, wait := range []time.Duration{2 * time.Second, 40 * time.Second, 60 * time.Second} {
			time.Sleep(wait)
			if left := r.must(everything); left != "" {
				r.t.Errorf("LEFT %s after the uninstall: %s", wait, left)
			}
		}
		if out := r.must("pgrep -af 'nodes-agent|sleep 1000' | grep -v pgrep; true"); strings.Contains(out, "update") || strings.Contains(out, "sleep 1000") {
			r.t.Errorf("it still runs: %s", out)
		}
		r.say("the helper said:\n%s", r.must(saidBy))
		r.rejoin("/seed/base")
		r.settles(r.programs["base"], 5*time.Minute)
	}
}

// retryCut is a power cut in that time. The next boot tries again, and once the reason is gone the updater comes without a new start of the network.
func retryCut(inside bool) func(*trial) {
	return func(r *trial) {
		r.trying(noUpdater, inside)
		r.off()
		r.again()
		r.held("boot after a cut while the helper tries")
		was := r.must(netStart)
		r.trysNow(inside)
		r.must(noDrop + "true")
		r.settles(r.inside, 7*time.Minute)
		r.sameNetwork(was)
		r.noHelper(time.Minute)
		r.say("the helper said:\n%s", r.must(saidBy))
	}
}

// retryDisable is a person who switches the updater off while the helper tries to repair it.
func retryDisable(inside bool) func(*trial) {
	return func(r *trial) {
		r.trying(deadKeeper, inside)
		if inside { // the try succeeds after the person has switched it off
			r.must(`printf '[Service]\nExecStartPre=\nExecStartPre=/bin/sleep 20\n' > /etc/systemd/system/nodes-agent-update-trial.service.d/trial.conf`)
			r.noHelperTry()
			r.must("systemctl disable --now nodes-agent-update 2>&1")
			r.say("switched off in a try")
		} else {
			r.must("systemctl disable --now nodes-agent-update 2>&1")
		}
		was := r.must(trouble)
		if !inside {
			r.must(noDrop + "true")
		}
		time.Sleep(100 * time.Second)
		now, active, enabled := r.must(trouble), r.must("systemctl is-active nodes-agent-update || true"), r.must("systemctl is-enabled nodes-agent-update || true")
		r.say("switched off: %s %s\nbefore %s\nafter  %s\nthe helper said:\n%s", active, enabled, was, now, r.must(saidBy))
		if active == "active" || enabled != "disabled" {
			r.t.Errorf("AN UPDATER THAT SOMEBODY HAS SWITCHED OFF RUNS: %s %s", active, enabled)
		}
		r.must(noDrop + "systemctl enable nodes-agent-update 2>&1; systemctl restart nodes-agent")
		r.settles(r.inside, 5*time.Minute)
	}
}

// noHelperTry waits for the next try of the helper, which has the drop-in of now.
func (r *trial) noHelperTry() {
	r.t.Helper()
	r.until("the first try ends", 2*time.Minute, func() bool {
		_, err := r.sh(`journalctl --no-pager -b -u 'nodes-agent-update-install*' --since "$(cat /run/trial/since)" | grep -q retrying`)
		return err == nil
	})
	r.until("the next one runs", 2*time.Minute, func() bool {
		_, err := r.sh(`pgrep -f '^/bin/sleep 20$'`)
		return err == nil
	})
}

// retryReplaced is another program in the place of this one while the helper sleeps: the helper may not make the old one the updater.
func retryReplaced(r *trial) {
	r.trying(noUpdater, false)
	r.must("cp /seed/good /usr/local/bin/nodes-agent.tmp && mv /usr/local/bin/nodes-agent.tmp /usr/local/bin/nodes-agent")
	r.must(noDrop + "true")
	r.noHelper(2 * time.Minute)
	l, err := r.look()
	r.say("replaced: kept %s, updater %s, %v", r.name(l.Keeper), l.Active["nodes-agent-update"], err)
	if l.Keeper != "none" {
		r.t.Errorf("the keeper is %s", r.name(l.Keeper))
	}
	r.put("good")
	r.must("systemctl restart nodes-agent nodes-agent-docker")
	r.settles(r.programs["good"], 5*time.Minute)
}

// retryStop is a person who stops the network while the helper tries. Since 771a1bd the helper goes on then, and may bring the updater; but nobody may start
// the network again, and the next start by the person has everything.
func retryStop(r *trial) {
	for _, inside := range []bool{false, true} {
		r.trying(noUpdater, inside)
		r.must("systemctl stop nodes-agent")
		stays := func(when string, most time.Duration, over func() bool) {
			for since := time.Now(); time.Since(since) < most && !over(); time.Sleep(3 * time.Second) {
				if out := r.must("systemctl is-active nodes-agent || true"); out != "inactive" {
					r.t.Fatalf("THE NETWORK THAT A PERSON HAS STOPPED IS %s, %s", out, when)
				}
			}
			r.say("the network stays stopped, %s; updater %s, helper %q", when, r.must("systemctl is-active nodes-agent-update || true"), r.must(helpers))
		}
		stays("while the helper cannot do it", 65*time.Second, func() bool { return false })
		r.must(noDrop + "systemctl stop nodes-agent-update-trial 2>/dev/null; true")
		stays("until the helper has ended", 6*time.Minute, func() bool { return r.must(helpers) == "" })
		stays("with the updater", 40*time.Second, func() bool { return false })
		r.must("systemctl start nodes-agent")
		r.settles(r.inside, 5*time.Minute)
	}
}

// retryUpdate restarts the network at once while a try is going on: the helper of the first start has the lock when the second one looks.
func retryUpdate(r *trial) {
	r.trying(noUpdater, true)
	r.must(noDrop + "systemctl restart nodes-agent")
	was := r.must(netStart)
	r.settles(r.inside, 7*time.Minute)
	r.sameNetwork(was)
	r.noHelper(time.Minute)
	r.say("the helper said:\n%s", r.must(saidBy))
}

// looping is an agent whose network ends at each start, on a machine without an updater. The updater has to come, as only it could bring a better agent.
func (r *trial) looping(name string, more ...string) {
	r.put(name)
	r.must(strings.Join(more, "") + "true")
	is := r.must(now)
	r.proof(strings.Contains(is, "unit=none kept=none active=inactive"), "before the first start there is no updater: %s", is)
	first := r.must("date '+%Y-%m-%d %H:%M:%S'")
	r.must("systemctl start --no-block nodes-agent; systemctl start --no-block nodes-agent-docker")
	most, came := 0, time.Duration(0)
	for since := time.Now(); time.Since(since) < 4*time.Minute; time.Sleep(5 * time.Second) {
		n := len(strings.Fields(r.must(helpers + ` | cut -d' ' -f1`)))
		most = max(most, n)
		if r.must("systemctl is-active nodes-agent-update || true") == "active" && came == 0 {
			came = time.Since(since)
			break
		}
	}
	r.say("MEASURED: %s in a loop: the updater came after %d s (0: never in 4 minutes), at most %d helpers at once, %s; now %s; programs: %s", name, int(came.Seconds()), most,
		r.must("systemctl show -p NRestarts nodes-agent"), strings.ReplaceAll(r.must(helpers), "\n", ", "), r.must("pgrep -c nodes-agent || true"))
	r.say("the helper said:\n%s", r.must(saidBy))
	r.say("the network said:\n%s", r.must(`journalctl --no-pager -b -o short-monotonic -u nodes-agent | tail -n 14 | cut -c1-200`))
	if came == 0 {
		r.t.Error("THE UPDATER DOES NOT COME while the network ends again and again")
	}
	if most > 1 { // it has one fixed name
		r.t.Errorf("THE HELPERS PILE UP: %d", most)
	}
	// That the network did end again and again, also when the updater came at once; and the updater stays through that.
	restarts := func() int { n, _ := strconv.Atoi(r.must("systemctl show -p NRestarts --value nodes-agent")); return n }
	r.untilOr(r.broken, "no proof: the network has not been started again 6 times", 3*time.Minute, func() bool { return restarts() >= 6 })
	ended := r.must(`journalctl --no-pager -b -u nodes-agent --since '` + first + `' | grep -c 'Main process exited, code=exited, status=3' || true`)
	n, _ := strconv.Atoi(ended)
	r.proof(n >= 6, "the network ended by itself %s times since %s, and systemd has started it again %d times", ended, first, restarts())
	if came > 0 {
		r.until("the helper is gone", time.Minute, func() bool { return r.must(helpers) == "" })
		l, err := r.look()
		r.say("in the loop: updater %s, kept %s, starts %d, its NRestarts %s, %v", l.Active["nodes-agent-update"], r.name(l.Keeper), l.Life.Starts, l.Restarts["nodes-agent-update"], err)
		if l.Active["nodes-agent-update"] != "active" || r.name(l.Keeper) != name {
			r.t.Error("THE UPDATER DOES NOT STAY while the network ends again and again")
		}
	}
}

func crashLoop(r *trial) {
	r.looping("ends")
	r.put("base")
	r.must("systemctl restart nodes-agent nodes-agent-docker")
	r.settles(r.inside, 5*time.Minute)
}

// crashLoopFails is the same where the helper cannot do it: it sleeps between its tries, and each start of the network finds the lock free. Only the helpers count.
func crashLoopFails(r *trial) {
	r.put("ends")
	r.must(trialFails + "systemctl start --no-block nodes-agent; systemctl start --no-block nodes-agent-docker")
	for range 8 {
		time.Sleep(25 * time.Second)
		r.say("MEASURED: %s, %s helpers, %s, memory %s", r.must("systemctl show -p NRestarts nodes-agent"), r.must(helpers+" | wc -l"),
			r.must("uptime | sed 's/.*load/load/'"), r.must("free -m | awk 'NR==2 {print $7}'"))
	}
	n := len(strings.Split(r.must(helpers), "\n"))
	again, _ := strconv.Atoi(r.must("systemctl show -p NRestarts --value nodes-agent"))
	r.proof(again >= 6, "the network ended by itself, and systemd has started it again %d times; %s", again, r.must(now))
	r.say("the helper said:\n%s", r.must(saidBy))
	if n > 3 {
		r.t.Errorf("THE HELPERS PILE UP: %d", n)
	}
	r.must("systemctl stop nodes-agent; " + noDrop)
	r.put("base")
	r.must("systemctl restart nodes-agent nodes-agent-docker")
	r.settles(r.inside, 5*time.Minute)
}

func beforeCrashLoop(r *trial) {
	r.looping("beforeends")
	r.put("base")
	r.must("systemctl restart nodes-agent nodes-agent-docker")
	r.settles(r.inside, 5*time.Minute)
}

const (
	leaves = `cp /usr/local/bin/nodes-agent /usr/local/bin/nodes-agent.back; cp /usr/local/bin/nodes-agent /var/lib/nodes-agent-update/new
for u in nodes-agent nodes-agent-docker; do cp /etc/systemd/system/$u.service /etc/systemd/system/$u.service.back; done
`
	lateLock = `printf '[Unit]\nDefaultDependencies=no\nAfter=local-fs.target\nBefore=nodes-agent.service nodes-agent-update.service\n[Service]\nType=exec\nExecStart=/usr/bin/flock /var/lib/nodes-agent-update/lock /bin/sleep %d\n[Install]\nWantedBy=multi-user.target\n' > /etc/systemd/system/trial-lock.service
systemctl daemon-reload; systemctl enable -q trial-lock
`
	leftNow = `ls /usr/local/bin/*.back /etc/systemd/system/*.back /var/lib/nodes-agent-update/new 2>/dev/null | wc -l`
	noLock  = `systemctl disable -q --now trial-lock; rm /etc/systemd/system/trial-lock.service; systemctl daemon-reload
`
)

// lockAtStart is a start of the machine with files that an update has left, while somebody has the lock for so many seconds after the first look.
func (r *trial) lockAtStart(seconds int, most time.Duration) {
	r.must(leaves + fmt.Sprintf(lateLock, seconds) + "sync")
	r.down()
	r.boot()
	up := `echo $(($(cut -d. -f1 /proc/uptime) - $(systemctl show -p ActiveEnterTimestampMonotonic --value nodes-agent-update) / 1000000))`
	r.until("the updater runs", 2*time.Minute, func() bool { out, _ := r.sh("systemctl is-active nodes-agent-update"); return out == "active" })
	r.say("the updater runs since %s s; files left: %s; the lock is held: %s", r.must(up), r.must(leftNow), r.must("systemctl is-active trial-lock || true"))
	if r.must(leftNow) != "4" {
		r.t.Error("the files went before the lock was free, or were not there")
	}
	r.proof(r.must("systemctl is-active trial-lock || true") == "active", "the updater runs while somebody else has the lock, and %s files of an update are there", r.must(leftNow))
	r.until("the lock is free", time.Duration(seconds)*time.Second+2*time.Minute, func() bool { return r.must("systemctl is-active trial-lock || true") != "active" })
	r.say("the lock is free %s s after the start of the updater; files left: %s", r.must(up), r.must(leftNow))
	r.until("the files are gone", most, func() bool { return r.must(leftNow) == "0" })
	r.say("MEASURED: the files were gone %s s after the start of the updater, which has started %s times", r.must(up), r.must("systemctl show -p NRestarts --value nodes-agent-update"))
	r.must(noLock + "true")
	r.settles(r.inside, 3*time.Minute)
}

func lockBoot(r *trial) { r.lockAtStart(75, 7*time.Minute) }

func lockBootLong(r *trial) { r.lockAtStart(240, 7*time.Minute) }

// lockProof is a cut in the proof, and a boot at which the lock is held and then free: the copies have to stay until the proof is over.
func lockProof(r *trial) {
	p := r.offering("good")
	time.Sleep(40 * time.Second)
	r.must(fmt.Sprintf(lateLock, 70) + "sync")
	r.off()
	r.again()
	looks, locked := 0, 0
	for since := time.Now(); time.Since(since) < 9*time.Minute; time.Sleep(2 * time.Second) {
		// In one look: the step first and last, so that the end of the proof is not taken for a loss.
		out := r.must(`j() { grep -o '"step":"[a-z]*"' /var/lib/nodes-agent-update/state.json; }; a=$(j); n=$(` + leftNow + `); b=$(j); echo "$a $n $b $(systemctl is-active trial-lock)"`)
		if f := strings.Fields(out); len(f) == 4 && f[0] == `"step":"proof"` && f[0] == f[2] {
			looks++
			if f[3] == "active" {
				locked++
			}
			if f[1] != "4" && !strings.Contains(r.must(`journalctl --no-pager -b -u nodes-agent-update | tail -n 3`), "is kept") {
				r.t.Fatalf("COPIES ARE GONE IN THE PROOF: %s", out)
			}
		} else if looks > 0 {
			r.say("after the proof: %s", out)
			break
		}
	}
	r.proof(locked > 0 && looks > locked, "the copies were there at all of %d looks in the proof, at %d of them the lock was held", looks, locked)
	if looks < 10 {
		r.broken("no proof: the proof was hardly seen")
	}
	r.must(noLock + "true")
	r.settles(p, 8*time.Minute)
	r.offer("")
}

// liveAndBack is the agent of the live release: its own updater brings the new one, and the new one's own brings the live one back.
func liveAndBack(r *trial) {
	r.put("before")
	r.must("systemctl restart nodes-agent nodes-agent-docker")
	r.settles(r.inside, 5*time.Minute)
	for _, name := range []string{"good", "before", "base"} {
		old := r.inside
		r.mark()
		p := r.offer(name)
		r.ask()
		r.says("the new agent is installed", 4*time.Minute)
		started := time.Now()
		r.says("the new agent works, and is kept", 9*time.Minute)
		r.say("PROOF: MEASURED: %s to %s by its own updater, proven %d s after the exchange", old.Name, name, int(time.Since(started).Seconds()))
		r.settles(p, 4*time.Minute)
		if told := r.toldFailure(); told != "" {
			r.t.Errorf("a failure was told: %s", told)
		}
		r.say("helpers: %q; the start line said: %s", r.must(helpers), r.must(`journalctl --no-pager -b -u nodes-agent --since "$(cat /run/trial/since)" | grep 'nodes-agent: ' || true`))
	}
	r.offer("")
}

// liveBad is a bad new one offered to the live one: its own updater puts the live one back.
func liveBad(r *trial) {
	r.put("before")
	r.must("systemctl restart nodes-agent nodes-agent-docker")
	r.settles(r.inside, 5*time.Minute)
	bad("ends", "ended by itself")(r)
	r.put("base")
	r.must("systemctl restart nodes-agent nodes-agent-docker")
	r.settles(r.inside, 5*time.Minute)
}

// crashKeeperSlow is crash-keeper on a machine that gets a part of its time from the moment of the damage on. bad ends at each start, and its start line has to
// repair the updater: nobody else puts the old agent back.
func crashKeeperSlow(bad string, part float64) func(*trial) {
	return func(r *trial) {
		old := r.inside
		r.begins(bad)
		r.says("the new agent is installed", 3*time.Minute)
		r.until("the proof has begun", time.Minute, func() bool { l, err := r.look(); return err == nil && l.Journal.Step == "proof" })
		r.must("printf broken > /var/lib/nodes-agent-update/x && chmod 755 /var/lib/nodes-agent-update/x && mv /var/lib/nodes-agent-update/x /var/lib/nodes-agent-update/nodes-agent; systemctl kill -s KILL nodes-agent-update")
		l, err := r.look()
		r.proof(err == nil && r.name(l.Installed) == bad && l.Journal.Step == "proof", "in the proof of the bad agent the kept program is damaged and the updater killed: installed %s, kept %s, step %q; %s", r.name(l.Installed), r.name(l.Keeper), l.Journal.Step,
			r.must("systemctl show -p NRestarts nodes-agent"))
		since, full := time.Now(), r.throttle(part)
		back := false
		for time.Since(since) < 6*time.Minute && !back {
			time.Sleep(3 * time.Second)
			l, err := r.look()
			back = err == nil && l.Installed == old.Build
		}
		full()
		r.say("MEASURED: %s, %d %% of the time, the updater damaged in the proof: the old one is back: %v, after %d s; %s; helpers %q\n%s", bad, int(part*100), back, int(time.Since(since).Seconds()),
			r.must("systemctl show -p NRestarts nodes-agent"), r.must(helpers), r.must(saidBy))
		if !back {
			r.t.Error("THE OLD AGENT DOES NOT COME BACK on a slow machine: the node has no network")
		}
		r.until("the old one is back at full speed", 6*time.Minute, func() bool { l, err := r.look(); return err == nil && l.Installed == old.Build && l.Units == "" })
		r.until("the control service is told", 7*time.Minute, func() bool { return r.toldFailure() != "" })
		r.settles(old, 3*time.Minute)
		r.offer("")
	}
}

// uninstallLoop is an uninstall while the network ends at each start and there is no updater, so that each start brings a new helper: also between the moment
// at which the uninstall ends the helper and that at which it ends the network. Nothing may be left. It is a race, so there are many rounds: some at another
// moment of the loop each, and some in which a systemctl of the uninstall alone is slow, so that a start always falls into the gap.
func uninstallLoop(r *trial) {
	const (
		files = `usr/local/bin/nodes-agent etc/systemd/system/nodes-agent.service etc/systemd/system/nodes-agent-docker.service etc/nodes-agent var/lib/private/nodes-agent var/lib/nodes-agent-docker`
		slow  = `mkdir -p /run/trial/slow; cat > /run/trial/slow/systemctl <<'S'
#!/bin/bash
/usr/bin/systemctl "$@"; e=$?
[ "$*" != "%s" ] || sleep 9
exit $e
S
chmod +x /run/trial/slow/systemctl
`
		started = `journalctl --no-pager -b -o short-monotonic --after-cursor "$(cat /run/trial/cursor)" -u nodes-agent-update-install.service | grep -c 'Started ' || true`
		left    = `pgrep -a nodes-agent; ls -A /etc/systemd/system/*/ 2>/dev/null | grep nodes-agent; systemctl list-units --all --no-legend --plain 'nodes-agent-update-install*'; true`
	)
	// Two gaps are made longer: "lock" is after the first end of the helper and before the uninstall has the lock, so a new helper can have it, and even bring the
	// updater; "network" is with the lock, just before the network is ended: its starts find the lock taken.
	gapLock := "reset-failed nodes-agent-update-install.service"
	r.put("ends")
	r.must("tar -C / -cf /root/node.tar " + files)
	inGap := 0
	round := func(i int, fails bool, wait time.Duration, gap string) {
		r.t.Helper()
		what := fmt.Sprintf("round %d (the helper can do it: %v, after %s, gap %q)", i, !fails, wait, gap)
		script := "tar -C / -xpf /root/node.tar; systemctl daemon-reload; systemctl enable -q nodes-agent nodes-agent-docker 2>&1\n"
		if fails {
			script += trialFails
		}
		r.must(script + "systemctl reset-failed 'nodes-agent*' 2>/dev/null; systemctl start --no-block nodes-agent nodes-agent-docker")
		if fails {
			r.untilOr(r.broken, "no proof: the network is not in its loop", 2*time.Minute, func() bool {
				n, _ := strconv.Atoi(r.must("systemctl show -p NRestarts --value nodes-agent"))
				return n >= 2 && r.must(helpers) != ""
			})
		}
		time.Sleep(wait)
		path := ""
		switch gap {
		case "":
		case "lock":
			r.must(fmt.Sprintf(slow, gapLock))
			path = "PATH=/run/trial/slow:$PATH "
		case "network": // before the network is ended, with the lock
			r.must(strings.Replace(fmt.Sprintf(slow, "never"), "/usr/bin/systemctl", `[ "$*" != "disable --now nodes-agent.service" ] || sleep 9
/usr/bin/systemctl`, 1))
			path = "PATH=/run/trial/slow:$PATH "
		}
		before := r.must("journalctl --no-pager -b -n 0 --show-cursor | sed -n 's/^-- cursor: //p' > /run/trial/cursor; echo \"$(systemctl show -p NRestarts nodes-agent), helper $(" + helpers + "), updater $(systemctl is-active nodes-agent-update)\"")
		since := time.Now()
		out, err := r.sh(path + "nodes-agent uninstall 2>&1")
		took := int(time.Since(since).Seconds())
		n, _ := strconv.Atoi(r.must(started))
		if n > 0 {
			inGap++
		}
		turns, _ := strconv.Atoi(r.must(strings.ReplaceAll(strings.ReplaceAll(started, "nodes-agent-update-install.service", "nodes-agent.service"), "Started ", "Starting ")))
		r.say("%s: before %s; the uninstall took %d s, and in it the network began %d times and %d helpers; %v", what, before, took, turns, n, err)
		if err != nil {
			r.t.Errorf("%s: the uninstall has failed: %s %v", what, out, err)
			r.must("test ! -e /usr/local/bin/nodes-agent || { sleep 60; nodes-agent uninstall 2>&1; }")
		}
		r.must(noDrop + "true")
		for _, wait := range []time.Duration{time.Second, 20 * time.Second, 20 * time.Second} { // a helper that sleeps would come after 15 s
			time.Sleep(wait)
			if out := r.must(everything + "\n" + left); out != "" {
				r.t.Errorf("%s: LEFT %d s after the uninstall: %s", what, int(time.Since(since).Seconds())-took, out)
			}
		}
		if out := r.must("systemctl list-units --all --no-legend --plain 'nodes-agent*'; true"); out != "" {
			r.say("%s: systemd still knows the names: %s", what, out)
		}
		if gap == "lock" && n == 0 || gap == "network" && turns == 0 { // with the lock taken, the start line begins no helper
			r.broken("no proof: %s: nothing began in the gap", what)
		}
		if r.t.Failed() {
			r.t.Fatalf("%s has failed; the journal:\n%s", what, r.must(`journalctl --no-pager -b -o short-monotonic --after-cursor "$(cat /run/trial/cursor)" | grep -E 'nodes-agent' | tail -n 60 | cut -c1-240`))
		}
	}
	i := 0
	for _, ms := range []int{0, 1300, 2600, 3900, 5200} { // a turn of the loop is about 6 s
		i++
		round(i, true, time.Duration(ms)*time.Millisecond, "")
	}
	for _, s := range []int{2, 5, 8, 11} { // in the middle of the first installation
		i++
		round(i, false, time.Duration(s)*time.Second, "")
	}
	for _, gap := range []string{"lock", "network"} {
		for _, fails := range []bool{true, false} {
			i++
			round(i, fails, 4*time.Second, gap)
		}
	}
	r.proof(inGap > 0, "in %d of %d rounds a helper began while the uninstall ran, with the network in its loop", inGap, i)
	r.rejoin("/seed/base")
	r.settles(r.programs["base"], 5*time.Minute)
}
