package endtoend

import (
	"fmt"
	"os"
	"regexp"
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
	// Each call of the agent takes 1 s more, those that only ask, too. /run is mounted noexec, and a program there would be passed over: the calls are noted.
	slowCalls = `for c in systemctl systemd-run; do cat > /usr/local/sbin/$c <<'S'
#!/bin/bash
read -r by < /proc/$PPID/comm
case "$by" in nodes-agent|new)
	read -r at _ < /proc/uptime; echo "$at $PPID ${0##*/} $*" >> /run/trial/calls
	sleep 1 ;;
esac
exec "/usr/bin/${0##*/}" "$@"
S
chmod +x /usr/local/sbin/$c; done; rm -f /run/trial/calls; hash -r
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

// retryStop is a person who stops the network while the helper tries. The helper goes on then, and may bring the updater; but nobody may start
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

// inTry is the helper, its try, and who has the lock, in one look: the PID of the helper, the state and the invocation of the trial unit, the holder of the lock.
const inTry = `echo "$(/usr/bin/systemctl show nodes-agent-update-install.service -p MainPID --value) $(/usr/bin/systemctl show nodes-agent-update-trial.service -p ActiveState --value) $(/usr/bin/systemctl show nodes-agent-update-trial.service -p InvocationID --value) $(awk -v end=":$(stat -c %i /var/lib/nodes-agent-update/lock 2>/dev/null)" '$2 == "FLOCK" && substr($6, length($6) - length(end) + 1) == end {print $5}' /proc/locks)"`

// tries reads that, and whether the helper is in the middle of a try, with the lock.
func (r *trial) tries() (is string, inside bool) {
	is = r.must(inTry)
	f := strings.Fields(is)
	return is, len(f) == 4 && f[0] != "0" && f[1] == "activating" && f[0] == f[3]
}

// anotherInTry puts another program in the place of old and starts its network while the helper of old is in the middle of a try, which has the lock. The try
// of old takes 17 s, and then fails (tryfails) or succeeds (tryslow): neither may count for the new program, which has to have a try of its own before it is the
// updater. Those programs say in the journal which one is tried. With killed the helper has been killed before, and systemd goes on with the try alone.
// With tryfails and its helper alive, the network of the same program starts first: that may not end the helper.
//
// after is the moment when the try of old is over, its program is the kept one, and the unit is not written yet (trylate stays there, until it is stopped).
// With slow each stop of the helper takes 28 s, which is more than the start line has: see slowStopped.
// With slow10 it takes 10 s, which is within the limit: all has to come as with a quick stop.
// With calls each call of systemctl and systemd-run that the agent makes takes 1 s more.
func anotherInTry(old string, how string) func(*trial) {
	killed, after, slowStop := how == "killed", how == "after", how == "slow"
	calls := how == "calls"
	return func(r *trial) {
		r.put(old)
		if slowStop || how == "slow10" {
			r.must("mkdir -p /etc/systemd/system/nodes-agent-update-install.service.d; printf '[Service]\\nExecStop=/bin/sleep " + map[bool]string{true: "28", false: "10"}[slowStop] + "\\n' > /etc/systemd/system/nodes-agent-update-install.service.d/slow.conf; systemctl daemon-reload")
		}
		if calls {
			r.must(slowCalls)
		}
		p := r.programs["trygood"]
		r.must(`cp /seed/trygood /root/trygood; /seed/trygood unit > /root/network.service; /seed/trygood unit docker > /root/docker.service
journalctl --no-pager -b -n 0 --show-cursor | sed -n 's/^-- cursor: //p' > /run/trial/cursor
systemctl start --no-block nodes-agent; systemctl start --no-block nodes-agent-docker`)
		since := `journalctl --no-pager -b -o short-monotonic --after-cursor "$(cat /run/trial/cursor)"`
		slow := func(n int) (is string) { // the n-th try is past its look at the installed program
			r.untilOr(r.broken, "no proof: the helper is in a try", 3*time.Minute, func() bool {
				if r.must(since+` | grep -c 'A TRY WAITS OF ' || true`) != strconv.Itoa(n) {
					return false
				}
				now, inside := r.tries()
				is = now
				if f := strings.Fields(is); after {
					return len(f) == 3 && f[0] != "0" && f[1] == "inactive" && f[2] == f[0]
				}
				return inside
			})
			return is
		}
		is := slow(1)
		if after {
			have := r.must(now + "; ls /etc/systemd/system/multi-user.target.wants/nodes-agent-update.service")
			r.proof(strings.Contains(have, "unit=none kept=......"), "the old helper is between the new keeper and the unit: %s", have)
		}
		if old == "tryfails" && how == "" {
			// A start takes 3 to 10 s here and the try 17 s, so the second one may be too late: one within the try is enough.
			within, seen := 0, []string{is}
			for within < 2 {
				r.must("systemctl restart nodes-agent")
				now, _ := r.tries()
				seen = append(seen, now)
				if strings.Fields(now)[0] != strings.Fields(is)[0] {
					r.t.Errorf("A START OF THE SAME PROGRAM HAS ENDED THE HELPER in its try: %s, then %s", is, now)
				}
				if now != is {
					break
				}
				within++
			}
			r.proof(within > 0, "the same program: its network was started %d times within one try, and the helper and its try were the same: %q", within, seen)
			is = slow(2)
		}
		kill, want := "", is
		f := strings.Fields(is)
		if killed {
			kill = "systemctl kill -s KILL nodes-agent-update-install.service\n"
			want = "0 activating " + f[2]
		}
		// As r.put does it, but what the old helper has staged is left to it.
		said := strings.Split(r.must(kill+`systemctl stop nodes-agent nodes-agent-docker
mv /root/trygood /usr/local/bin/nodes-agent; cp /root/network.service /etc/systemd/system/nodes-agent.service; cp /root/docker.service /etc/systemd/system/nodes-agent-docker.service
systemctl daemon-reload
`+inTry+`
cut -d' ' -f1 /proc/uptime
systemctl start --no-block nodes-agent; systemctl start --no-block nodes-agent-docker
`+inTry), "\n")
		r.inside = p
		r.proof(len(said) == 3 && strings.TrimSpace(said[0]) == want && strings.TrimSpace(said[2]) == want, "another program: its network was started within the try of the old one (PID of the helper, trial unit, its invocation, PID with the lock): %s, before and after the start %q", is, said)
		at, _ := strconv.ParseFloat(said[1], 64)
		r.held("another program, the old one in a try")
		took, _, _ := heldFor(r.must(held))
		if took > 27000 { // 20 s are the limit of the start line, and the line before it takes up to 3 s on this machine
			r.t.Errorf("THE START OF THE NETWORK WAS HELD UP for %d ms", took)
		}
		if calls {
			// Those of the start line itself: its parent is the one that asked first after the start.
			made := r.must(fmt.Sprintf(`awk -v at=%s '$1 >= at && by == "" && / nodes-agent-update-install/ {by = $2} $1 >= at && $2 == by {printf "%%+.2f s", $1 - at; $1 = $2 = ""; print substr($0, 1, 110)}' /run/trial/calls`, said[1]))
			r.say("the calls of the start line, each 1 s longer, in seconds from the start of the other program:\n%s", made)
			r.proof(strings.Contains(made, "systemctl is-active nodes-agent-update-install") && took > 1000, "the start line used the slow systemctl, and the network was up after %d ms", took)
		}
		if slowStop {
			r.slowStopped(took)
			return
		}
		network := r.must(netStart)
		began, most, came, gone := time.Now(), 0, time.Duration(0), time.Duration(0)
		for time.Since(began) < 9*time.Minute && (came == 0 || gone == 0) {
			n, _ := strconv.Atoi(r.must(`pgrep -fc '^[^ ]*nodes-agent update --install --retry' || true`))
			most = max(most, n)
			if gone == 0 && r.must(`test -d /proc/`+f[0]+` && echo yes; [ "$(/usr/bin/systemctl show nodes-agent-update-trial.service -p InvocationID --value)" = '`+f[2]+`' ] && [ "$(/usr/bin/systemctl is-active nodes-agent-update-trial)" = activating ] && echo yes; true`) == "" {
				gone = time.Since(began)
			}
			if came == 0 && r.must(since+` | grep -c 'the updates of the agent start.*`+p.Build+`' || true`) != "0" {
				came = time.Since(began)
			}
			time.Sleep(time.Second)
		}
		// Which program was tried, and which one is the updater, in the order of the journal.
		var lines []string
		tried, refused, installed := 0.0, 0.0, 0.0 // when a try of the new program ended well, its helper was refused without one, and it became the updater
		begun, stopping, stopped := false, 0.0, 0.0
		builds := regexp.MustCompile(`[0-9a-f]{64}`)
		for line := range strings.Lines(r.must(since + ` | grep -E 'nodes-agent|A TRY' | grep -vE 'Consumed|Failed to open'`)) {
			m := journalLine.FindStringSubmatch(strings.TrimSpace(line))
			if m == nil {
				continue
			}
			when, _ := strconv.ParseFloat(m[1], 64)
			text := builds.ReplaceAllStringFunc(m[2], func(b string) string {
				if n := r.name(b); n != "" {
					return "<" + n + ">"
				}
				return b[:8]
			})
			if when > at-25 && len(lines) < 90 && (strings.Contains(text, "TRY") || strings.Contains(text, "update") || strings.Contains(text, "agent.service")) {
				lines = append(lines, fmt.Sprintf("%+.2f s %.230s", when-at, text))
			}
			if when < at {
				continue
			}
			own := strings.Contains(m[2], p.Build)
			switch {
			case strings.Contains(m[2], "Stopping nodes-agent-update-install") && stopping == 0:
				stopping = when
			case strings.Contains(m[2], "Stopped nodes-agent-update-install") && stopping > 0 && stopped == 0:
				stopped = when
			case strings.Contains(m[2], "A TRY BEGINS OF ") && own:
				begun = true
			case strings.Contains(m[2], "A TRY ENDS WELL OF ") && own && tried == 0:
				tried = when
			case strings.Contains(m[2], "could not be installed yet") && !strings.Contains(m[2], "["+f[0]+"]") && !begun && refused == 0:
				refused = when
			case strings.Contains(m[2], "the updates of the agent start") && own && installed == 0:
				installed = when
			}
		}
		r.say("the journal, in seconds from the start of the other program (%s was there, %s is new):\n%s", old, p.Name, strings.Join(lines, "\n"))
		r.say("MEASURED: its network was up after %d ms; the old helper and its try were gone %d s after that, and the updater of the new program ran %d s after that (0: never in 9 minutes); at most %d helpers at once",
			took, int(gone.Seconds()), int(came.Seconds()), most)
		if stopped > 0 {
			r.say("MEASURED: the stop of the old helper began %.2f s after the start of the other program, and took %.2f s", stopping-at, stopped-stopping)
		}
		if how == "slow10" {
			r.proof(stopped-stopping >= 9.5, "the stop of the old helper took %.2f s, and the network was up after %d ms", stopped-stopping, took)
			r.must("rm -r /etc/systemd/system/nodes-agent-update-install.service.d; systemctl daemon-reload")
		}
		if gone == 0 {
			r.t.Error("THE OLD HELPER OR ITS TRY STILL RUNS")
		}
		if refused > 0 {
			r.t.Errorf("THE NEW PROGRAM WAS REFUSED FOR THE TRY OF THE OLD ONE, %.1f s after its start: its helper had no try of its own", refused-at)
		}
		switch {
		case installed == 0:
			r.t.Error("THE UPDATER OF THE NEW PROGRAM DOES NOT COME without a person")
		case tried == 0 || tried > installed:
			r.t.Errorf("THE NEW PROGRAM IS THE UPDATER WITHOUT A TRY OF ITS OWN, %.1f s after its start", installed-at)
		default:
			r.say("PROOF: the new program had a try of its own, which ended well %.1f s after its start, and was the updater after %.1f s", tried-at, installed-at)
		}
		if most > 1 {
			r.t.Errorf("%d HELPERS RUN AT ONCE", most)
		}
		if r.t.Failed() {
			return // the machine is not used again
		}
		r.settles(p, 5*time.Minute) // also that no file of an installation is left
		r.sameNetwork(network)
		r.noHelper(time.Minute)
	}
}

// slowStopped is the end of a start whose line had to stop a helper that takes longer to end than the line has: that the network runs, and whether the updater
// comes without a person. When it does not, the case is red with a cause of its own, and says whether the next start of the network brings the updater.
func (r *trial) slowStopped(took int) {
	r.t.Helper()
	journal := `journalctl --no-pager -b -o short-monotonic --after-cursor "$(cat /run/trial/cursor)" | grep -E 'nodes-agent-update|Start(ing|ed) nodes-agent.service|A TRY|could not' | tail -n 40 | cut -c1-220`
	said := r.must(journal)
	last := said[max(0, strings.LastIndex(said, "Starting nodes-agent.service")):]
	if !strings.Contains(last, "Stopping nodes-agent-update-install") {
		r.say("the journal:\n%s", said)
	}
	r.proof(strings.Contains(last, "Stopping nodes-agent-update-install"), "the start line had to stop a helper that takes 28 s to end, and the network was up after %d ms", took)
	comes := func(most time.Duration) bool {
		for since := time.Now(); time.Since(since) < most; time.Sleep(3 * time.Second) {
			if r.must("/usr/bin/systemctl is-active nodes-agent-update || true") == "active" {
				return true
			}
		}
		return false
	}
	came := comes(5 * time.Minute)
	r.say("the journal:\n%s", r.must(journal))
	r.say("MEASURED: the updater came without another start of the network: %v", came)
	r.must("rm -r /etc/systemd/system/nodes-agent-update-install.service.d; systemctl daemon-reload")
	if !came {
		r.t.Error("STOP LONGER THAN THE LIMIT: the old helper took 28 s to end, and THE UPDATER OF THE NEW PROGRAM DOES NOT COME without a person in 5 minutes")
		r.must("systemctl restart nodes-agent")
		if !comes(5 * time.Minute) {
			r.t.Error("THE NEXT START OF THE NETWORK DOES NOT BRING THE UPDATER EITHER")
			r.say("the journal:\n%s", r.must(journal))
			return
		}
	}
	r.settles(r.inside, 5*time.Minute)
	if !came {
		r.say("PROOF: the next start of the network brought the updater of %s", r.inside.Name)
	}
}

// personInstalls is a person who installs another program while the helper of the old one waits between two tries. The installation has the lock while it
// starts the network, so the start line of that finds it taken: it may end the old helper, and nothing else.
func personInstalls(r *trial) {
	r.put("tryfails")
	r.must(`cat > /run/trial/person <<'S'
#!/bin/bash
holder() { awk -v end=":$(stat -c %i /var/lib/nodes-agent-update/lock 2>/dev/null)" '$2 == "FLOCK" && substr($6, length($6) - length(end) + 1) == end {print $5}' /proc/locks; }
is() { [ "$*" != "restart nodes-agent.service" ] || echo "$PPID $(holder) $(/usr/bin/systemctl show nodes-agent-update-install.service -p MainPID --value)" >> /run/trial/held; }
is "$@"
/usr/bin/systemctl "$@"; e=$?
is "$@"
exit $e
S
mkdir -p /usr/local/lib/trial; mv /run/trial/person /usr/local/lib/trial/systemctl; chmod +x /usr/local/lib/trial/systemctl; rm -f /run/trial/held
journalctl --no-pager -b -n 0 --show-cursor | sed -n 's/^-- cursor: //p' > /run/trial/cursor
systemctl start --no-block nodes-agent; systemctl start --no-block nodes-agent-docker`)
	since := `journalctl --no-pager -b -o short-monotonic --after-cursor "$(cat /run/trial/cursor)"`
	r.untilOr(r.broken, "no proof: the helper waits for its third try", 4*time.Minute, func() bool { return r.must(since+` | grep -c 'retrying.*attempt=2' || true`) != "0" })
	out, err := r.sh("PATH=/usr/local/lib/trial:$PATH /seed/trygood install 2>&1")
	r.inside = r.programs["trygood"]
	r.say("install: %s %v", out, err)
	lines := strings.Split(r.must("cat /run/trial/held"), "\n")
	r.say("the journal:\n%s", r.must(since+` | grep -E 'nodes-agent|A TRY' | grep -vE 'Consumed|Failed to open' | tail -n 60 | cut -c1-200`))
	if err != nil || strings.Contains(out, "could not be") {
		r.t.Errorf("THE INSTALLATION BY A PERSON WAS DISTURBED: %v", err)
	}
	ok := len(lines) == 2
	for i, line := range lines { // the PID of the installation, the one with the lock, and the helper: before the network was started and after it
		f := strings.Fields(line)
		ok = ok && len(f) == 3 && f[0] == f[1] && (i > 0 || f[2] != "0")
	}
	r.proof(ok, "the installation had the lock before and after the start of the network of the other program, and the old helper was there: %q", lines)
	r.settles(r.inside, 5*time.Minute)
	r.noHelper(2 * time.Minute)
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
// moment of the loop each, and four (10 to 13) in which a systemctl of the uninstall alone waits until a start has come into the gap. NODES_UPDATE_ROUNDS
// chooses among them, such as 10-13 or 2,10.
func uninstallLoop(r *trial) {
	const (
		files   = `usr/local/bin/nodes-agent etc/systemd/system/nodes-agent.service etc/systemd/system/nodes-agent-docker.service etc/nodes-agent var/lib/private/nodes-agent var/lib/nodes-agent-docker`
		started = `journalctl --no-pager -b -o short-monotonic --after-cursor "$(cat /run/trial/cursor)" -u nodes-agent-update-install.service | grep -c 'Started ' || true`
		left    = `pgrep -a nodes-agent; ls -A /etc/systemd/system/*/ 2>/dev/null | grep nodes-agent; systemctl list-units --all --no-legend --plain 'nodes-agent-update-install*'; true`
	)
	r.put("ends")
	r.must("tar -C / -cf /root/node.tar " + files)
	chosen := r.rounds(13)
	inside, forced, ran := 0, 0, 0
	round := func(i int, fails bool, wait time.Duration, gap string) {
		r.t.Helper()
		if !chosen(i) {
			return
		}
		ran++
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
		if gap != "" {
			r.must(gapSystemctl)
			path = "GAP=" + gap + " PATH=/usr/local/lib/trial:$PATH "
		}
		before := r.must("journalctl --no-pager -b -n 0 --show-cursor | sed -n 's/^-- cursor: //p' > /run/trial/cursor; echo \"$(systemctl show -p NRestarts nodes-agent), helper $(" + helpers + "), updater $(systemctl is-active nodes-agent-update)\"")
		since := time.Now()
		out, err := r.sh(path + "nodes-agent uninstall 2>&1")
		took := int(time.Since(since).Seconds())
		n, _ := strconv.Atoi(r.must(started))
		if n > 0 {
			inside++
		}
		turns, _ := strconv.Atoi(r.must(strings.ReplaceAll(strings.ReplaceAll(started, "nodes-agent-update-install.service", "nodes-agent.service"), "Started ", "Starting ")))
		r.say("%s: before %s; the uninstall took %d s, and in it the network began %d times and %d helpers; %v", what, before, took, turns, n, err)
		tried := gap == "" || r.triedInGap(what, gap)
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
		if r.t.Failed() {
			r.t.Fatalf("%s has failed; the journal:\n%s", what, r.must(`journalctl --no-pager -b -o short-monotonic --after-cursor "$(cat /run/trial/cursor)" | grep -E 'nodes-agent' | tail -n 60 | cut -c1-240`))
		}
		if !tried { // after the faults of the agent, which count more
			r.broken("no proof: %s: no start was tried in the gap", what)
		}
		if gap != "" {
			forced++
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
	r.proof(inside+forced > 0, "%d rounds ran, with the network in its loop: in %d a helper began while the uninstall ran, and in %d a start was forced into a gap", ran, inside, forced)
	r.rejoin("/seed/base")
	r.settles(r.programs["base"], 5*time.Minute)
}

// gapSystemctl stands before the systemctl of one uninstall (GAP and PATH) and holds it up once, until a start has come into the gap, at most 40 s:
//   - lock: after the first end of the helper and before the uninstall asks for the lock, until a new helper has the lock;
//   - network: with the lock, just before the network is ended, until the network, and not a helper, has begun and its start line has ended. That is the rule of judgeGap, too:
//     "Started" may come into the journal only after the gap.
//
// It notes in the journal when the gap was open, so that one clock says it of the gap and of the starts, and who had the lock. It is not in /run, which is mounted noexec: there the uninstall passes over it without a word.
const gapSystemctl = `rm -f /run/trial/gap; mkdir -p /usr/local/lib/trial; cat > /usr/local/lib/trial/systemctl <<'S'
#!/bin/bash
helper=nodes-agent-update-install.service
now() { cut -d' ' -f1 /proc/uptime; }
holder() { awk -v end=":$(stat -c %i /var/lib/nodes-agent-update/lock 2>/dev/null)" '$2 == "FLOCK" && substr($6, length($6) - length(end) + 1) == end {print $5}' /proc/locks; }
tried() {
  case $GAP in
  lock)
    pid=$(/usr/bin/systemctl show $helper -p MainPID --value)
    [ "${pid:-0}" != 0 ] && [ "$(holder)" = "$pid" ] ;;
  network)
    eval "$(/usr/bin/systemctl show nodes-agent -p InactiveExitTimestampMonotonic -p ExecMainStartTimestampMonotonic)"
    [ "$InactiveExitTimestampMonotonic" -gt "${opened/./}0000" ] && [ "$ExecMainStartTimestampMonotonic" -gt "$InactiveExitTimestampMonotonic" ] ;;
  esac
}
gap() {
  [ ! -e /run/trial/gap ] || return 0
  opened=$(now); pid=
  logger -t trial-gap opened
  { echo "opened $opened"; echo "uninstall $PPID"; echo "before $(holder)"; echo "run $(findmnt -no OPTIONS /run)"; } > /run/trial/gap
  tried=no
  while [ $SECONDS -lt 40 ]; do
    if tried; then tried=yes; break; fi
    sleep 0.2
  done
  { echo "tried $tried"; echo "helper $pid"; echo "after $(holder)"; echo "line $(/usr/bin/systemctl show nodes-agent -p ExecStartPre --value | grep -e --install)"; echo "closed $(now)"; } >> /run/trial/gap
  logger -t trial-gap closed
}
[ "$GAP $*" != "network disable --now nodes-agent.service" ] || gap
/usr/bin/systemctl "$@"; e=$?
[ "$GAP $*" != "lock reset-failed $helper" ] || gap
exit $e
S
chmod +x /usr/local/lib/trial/systemctl
`

var (
	journalLine = regexp.MustCompile(`^\[\s*([0-9.]+)\] \S+ (.*)$`)
	gapMark     = regexp.MustCompile(`^trial-gap\[(\d+)\]: (opened|closed)$`)
	endedLine   = regexp.MustCompile(`stop_time=\[\w+ \d.*pid=(\d+) ; code=\w`) // one that has ended
)

// triedInGap says what was tried in the gap of gapSystemctl, when, and what became of it. It is false when judgeGap finds no proof.
func (r *trial) triedInGap(what, gap string) bool {
	r.t.Helper()
	v := judgeGap(gap, r.must("cat /run/trial/gap 2>/dev/null || true"),
		r.must(`journalctl --no-pager -b -o short-monotonic --after-cursor "$(cat /run/trial/cursor)" | grep -E 'nodes-agent|trial-gap' || true`))
	r.say("%s: the gap: %v", what, v.is)
	if len(v.lines) > 0 {
		r.say("%s: the gap was open for %.2f s; from its begin on:\n%s", what, v.open, strings.Join(v.lines, "\n"))
	}
	if v.late > 0 {
		r.t.Errorf("%s: %d HELPERS BEGAN though the uninstall had the lock", what, v.late)
	}
	if v.proof == "" {
		r.say("%s: no proof: %s", what, v.why)
		return false
	}
	r.say("PROOF: %s: %s", what, v.proof)
	return true
}

// gapVerdict is what judgeGap found: a proof, or why there is none.
type gapVerdict struct {
	is         map[string]string // the notes of gapSystemctl
	open       float64           // seconds
	lines      []string          // the journal from 1 s before the gap on
	late       int               // helpers that began after the network, although the uninstall had the lock
	proof, why string
}

// judgeGap judges a gap by the notes of gapSystemctl and the journal of the uninstall (short-monotonic):
//   - lock: a helper that began after the end of the old one and before the gap closed, did not end in it, and had the lock when it closed. It may have
//     begun before the gap opened: the old one ends before.
//   - network: the network began in the gap, and its start line began and ended in it. The start line is known by its PID, which lies between those of the
//     two marks, and it was noted as ended before the gap closed; its times have only whole seconds.
//
// In the gap "network" it is the network that starts there, NOT the helper: the lock of the uninstall keeps the helper out, on purpose, and that is the
// protection itself. So these rounds show that a start of the network in the gap leaves nothing; they do not show a helper that starts there.
func judgeGap(gap, notes, journal string) (v gapVerdict) {
	v.is = map[string]string{}
	for line := range strings.Lines(notes) {
		k, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		v.is[k] = value
	}
	is := v.is
	// The time of the notes, not of the marks: the uninstall is held up from the one to the other, and gapSystemctl counts from there.
	opened, err1 := strconv.ParseFloat(is["opened"], 64)
	closed, err2 := strconv.ParseFloat(is["closed"], 64)
	if err1 != nil || err2 != nil {
		v.why = "the gap did not open and close"
		return v
	}
	v.open = closed - opened
	oldEnd, helper, begins, networkEnd, helperEnd := 0.0, 0.0, 0.0, 0.0, 0.0
	marks, pids := 0, map[string]int{}
	for line := range strings.Lines(journal) {
		m := journalLine.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		at, _ := strconv.ParseFloat(m[1], 64)
		if at > opened-1 {
			v.lines = append(v.lines, fmt.Sprintf("%+.2f s %.150s", at-opened, m[2]))
		}
		if mark := gapMark.FindStringSubmatch(m[2]); mark != nil {
			marks++
			pids[mark[2]], _ = strconv.Atoi(mark[1])
		}
		switch {
		case strings.Contains(m[2], ": Starting nodes-agent.service"):
			if at > opened && at < closed && begins == 0 {
				begins = at
			}
		case strings.Contains(m[2], ": Started nodes-agent-update-install.service"):
			if at < closed && (oldEnd > 0 || at > opened) {
				helper = at
			}
			if begins > 0 {
				v.late++
			}
		case strings.Contains(m[2], ": Stopped nodes-agent.service"):
			networkEnd = at
		case strings.Contains(m[2], ": nodes-agent-update-install.service: Deactivated"), strings.Contains(m[2], ": nodes-agent-update-install.service: Failed with"):
			helperEnd = at
			if at < closed {
				oldEnd, helper = at, 0
			}
		}
	}
	if gap != "network" {
		v.late = 0 // there the lock is free
	}
	switch {
	case marks != 2 || len(pids) != 2:
		v.why = fmt.Sprintf("the journal has %d marks of the gap, not one of each", marks)
	case is["tried"] == "no":
		v.why = "the gap closed because its time was over"
	case gap == "lock" && helper == 0:
		v.why = "no new helper began between the end of the old one and the end of the gap"
	case gap == "lock" && (is["helper"] == "" || is["helper"] == "0" || is["after"] != is["helper"]):
		v.why = fmt.Sprintf("the new helper (PID %q) did not have the lock, but %q", is["helper"], is["after"])
	case gap == "lock":
		v.proof = fmt.Sprintf("a new helper began %+.2f s from the opening of the gap, after the end of the old one, and %.2f s before the gap closed, and had the lock (PID %s) when the uninstall (PID %s) came to ask for it; the last helper ended %.2f s after the gap",
			helper-opened, closed-helper, is["helper"], is["uninstall"], helperEnd-closed)
	case begins == 0:
		v.why = "the network did not begin in the gap"
	case is["uninstall"] == "" || is["before"] != is["uninstall"] || is["after"] != is["uninstall"]:
		v.why = fmt.Sprintf("the uninstall (PID %q) did not have the lock all the time, but %q and %q", is["uninstall"], is["before"], is["after"])
	default:
		pid := 0
		if m := endedLine.FindStringSubmatch(is["line"]); m != nil {
			pid, _ = strconv.Atoi(m[1])
		}
		if pid <= pids["opened"] || pid >= pids["closed"] {
			v.why = "the start line of the network did not begin and end in the gap: " + is["line"]
			break
		}
		v.proof = fmt.Sprintf("in the gap the NETWORK started, not the helper, which the lock keeps out on purpose: the network began %.2f s after the gap opened, its start line (PID %d) ended before %.2f s, and the uninstall (PID %s) had the lock all the time: %d helpers came of it; the network was stopped %.2f s after the gap; the start line: %s",
			begins-opened, pid, v.open, is["uninstall"], v.late, networkEnd-closed, is["line"])
	}
	return v
}

// rounds reads which rounds of a case are to run: all without NODES_UPDATE_ROUNDS.
func (r *trial) rounds(last int) func(int) bool {
	r.t.Helper()
	text := os.Getenv("NODES_UPDATE_ROUNDS")
	if text == "" {
		return func(int) bool { return true }
	}
	chosen := map[int]bool{}
	for part := range strings.SplitSeq(text, ",") {
		from, to, more := strings.Cut(part, "-")
		if !more {
			to = from
		}
		a, err1 := strconv.Atoi(from)
		b, err2 := strconv.Atoi(to)
		if err1 != nil || err2 != nil || a < 1 || b > last || a > b {
			r.broken("NODES_UPDATE_ROUNDS is %q, and there are the rounds 1 to %d", text, last)
		}
		for ; a <= b; a++ {
			chosen[a] = true
		}
	}
	return func(i int) bool { return chosen[i] }
}
