package endtoend

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// The start line of the network unit, which installs the updater where it is missing or does not work: how long it holds up the network, at a restart and at a
// real start of the machine. And the updater that does not work: who replaces it, and who leaves it alone.

// put installs a program of /seed by hand, without an updater: the next start of the network brings that.
func (r *trial) put(name string) {
	r.t.Helper()
	r.must(fmt.Sprintf(`test -f /seed/%[1]s || { echo "no /seed/%[1]s"; exit 1; }
systemctl stop nodes-agent-update nodes-agent nodes-agent-docker
cp /seed/%[1]s /usr/local/bin/nodes-agent.tmp && chmod 755 /usr/local/bin/nodes-agent.tmp && mv /usr/local/bin/nodes-agent.tmp /usr/local/bin/nodes-agent
nodes-agent unit > /etc/systemd/system/nodes-agent.service; nodes-agent unit docker > /etc/systemd/system/nodes-agent-docker.service
`, name) + noUpdater)
	r.inside = r.programs[name]
}

const (
	noUpdater = `systemctl stop nodes-agent-update 2>/dev/null
rm -f /etc/systemd/system/nodes-agent-update.service /etc/systemd/system/multi-user.target.wants/nodes-agent-update.service
rm -f /var/lib/nodes-agent-update/nodes-agent /var/lib/nodes-agent-update/state.json /var/lib/nodes-agent-update/life.json /var/lib/nodes-agent-update/new
systemctl daemon-reload
`
	// A keeper that is no program; systemd tries it every five seconds.
	deadKeeper = `printf broken > /var/lib/nodes-agent-update/x && chmod 755 /var/lib/nodes-agent-update/x && mv /var/lib/nodes-agent-update/x /var/lib/nodes-agent-update/nodes-agent
systemctl restart nodes-agent-update
`
	brokenUnit = `printf '[Unit]\nDescription=broken\n[Service]\nExecStart=/nonexistent update\nRestart=always\nRestartSec=5\n[Install]\nWantedBy=multi-user.target\n' > /etc/systemd/system/nodes-agent-update.service
systemctl daemon-reload; systemctl restart nodes-agent-update
`
	// A keeper that starts, notes that, and ends: again and again.
	endingKeeper = `cp /seed/updends /var/lib/nodes-agent-update/x && chmod 755 /var/lib/nodes-agent-update/x && mv /var/lib/nodes-agent-update/x /var/lib/nodes-agent-update/nodes-agent
systemctl restart nodes-agent-update
`
	trialDropIn = `mkdir -p /etc/systemd/system/nodes-agent-update-trial.service.d
printf '[Service]\nExecStartPre=%s\n' > /etc/systemd/system/nodes-agent-update-trial.service.d/trial.conf; systemctl daemon-reload
`
	noTrialDropIn = `rm -rf /etc/systemd/system/nodes-agent-update-trial.service.d; /usr/bin/systemctl daemon-reload
systemctl stop nodes-agent-update-trial 2>/dev/null; systemctl reset-failed nodes-agent-update-trial 2>/dev/null
`
	hangingSystemctl = `cat > /usr/local/sbin/systemctl <<'S'
#!/bin/bash
case "$1" in daemon-reload|start|stop|restart) exec sleep 1000 ;; esac
exec /usr/bin/systemctl "$@"
S
chmod +x /usr/local/sbin/systemctl
`
	busy = `for i in $(seq 150); do printf '[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=/bin/sh -c "for i in 1 2 3; do /bin/true; done"\n[Install]\nWantedBy=multi-user.target\n' > /etc/systemd/system/busy-$i.service; done
printf '[Service]\nType=oneshot\nExecStart=/bin/sleep 100\n[Install]\nWantedBy=multi-user.target\n' > /etc/systemd/system/busy-long.service
printf '[Service]\nExecStart=/usr/bin/timeout 90 /bin/sh -c "while :; do :; done"\n[Install]\nWantedBy=multi-user.target\n' > /etc/systemd/system/busy-cpu1.service
cp /etc/systemd/system/busy-cpu1.service /etc/systemd/system/busy-cpu2.service
systemctl daemon-reload; systemctl enable -q $(cd /etc/systemd/system && ls busy-*.service)
`
	notBusy = `cd /etc/systemd/system; systemctl disable -q --now $(ls busy-*.service); rm -f busy-*.service; systemctl daemon-reload
`
)

func startWith(command string) string { return fmt.Sprintf(dropIn, command, "") + "\n" }

// way is a machine as the start of the network can find it, and how that is ended.
type way struct{ begin, end string }

const noLine = `rm -rf /etc/systemd/system/nodes-agent.service.d; systemctl daemon-reload
`

var ways = map[string]way{
	"works":           {},
	"first":           {noUpdater, ""},
	"dead":            {deadKeeper, ""},
	"nocontrol":       {noUpdater + "rm -rf /etc/nodes-agent\n", ""}, // the first start with this agent on a node of before
	"line-missing":    {startWith("/nonexistent/nodes-agent update --install"), noLine},
	"line-fails":      {startWith("/bin/false"), noLine},
	"systemctl-hangs": {noUpdater + hangingSystemctl, "rm /usr/local/sbin/systemctl; hash -r\n"},
	"trial-hangs":     {noUpdater + fmt.Sprintf(trialDropIn, "/bin/sleep 1000"), noTrialDropIn},
	"trial-fails":     {noUpdater + fmt.Sprintf(trialDropIn, "/bin/false"), noTrialDropIn},
	"busy":            {noUpdater + busy, notBusy},
	"slow":            {noUpdater + slowSystemctl, fastSystemctl},
	"slow-dead":       {deadKeeper + slowSystemctl, fastSystemctl},
	"run-hangs":       {noUpdater + fake("systemd-run", "exec sleep 1000"), "rm /usr/local/sbin/systemd-run\n"},
	"run-fails":       {noUpdater + fake("systemd-run", "echo no; exit 1"), "rm /usr/local/sbin/systemd-run\n"},
	"run-missing":     {noUpdater + "mv /usr/bin/systemd-run /usr/bin/systemd-run.not\n", "mv /usr/bin/systemd-run.not /usr/bin/systemd-run\n"},
}

// watch starts the watcher of the trial, when it does not run. A case can have put a systemd-run in front that hangs, or have moved the real one away.
const watch = `systemctl is-active trial-watch || { run=/usr/bin/systemd-run; [ -e $run ] || run=$run.not; $run -q --unit=trial-watch /seed/guest watch /root/watch.txt; }`

// held says how long the last start of the network took: from the first command of its unit to the running program.
const held = `/usr/bin/systemctl show nodes-agent -p ActiveState -p SubState -p NRestarts -p InactiveExitTimestampMonotonic -p ActiveEnterTimestampMonotonic | tr '\n' ' '`

// heldFor reads that, in milliseconds, and since the start of the machine.
func heldFor(said string) (held, at int, ok bool) {
	is := map[string]string{}
	for _, f := range strings.Fields(said) {
		k, v, _ := strings.Cut(f, "=")
		is[k] = v
	}
	from, _ := strconv.Atoi(is["InactiveExitTimestampMonotonic"])
	to, _ := strconv.Atoi(is["ActiveEnterTimestampMonotonic"])
	return (to - from) / 1000, to / 1000, is["ActiveState"] == "active" && to >= from && from > 0
}

func (r *trial) held(what string) {
	r.t.Helper()
	said := ""
	r.until("the network starts ("+what+")", 3*time.Minute, func() bool {
		var err error
		said, err = r.sh(held)
		_, _, ok := heldFor(said)
		return err == nil && ok
	})
	took, at, _ := heldFor(said)
	r.say("MEASURED: %s: the start of the network took %d ms, and it ran %d ms after the kernel began (%s)", what, took, at, said)
	r.say("its commands: %s", r.must(`/usr/bin/systemctl show nodes-agent -p ExecStartPre --value | grep -oE 'argv\[\]=[^;]*|(start|stop)_time=\[[^]]*' | sed -E 's/argv\[\]=|_time=\[[A-Za-z]* [0-9-]*//g; s/ UTC//' | paste -s -d ' '`))
	r.say("the start line and the trial said: %s", r.must(`journalctl --no-pager -b -o short-monotonic -u nodes-agent -u nodes-agent-update-trial -u nodes-agent-update -u "nodes-agent-update-install*" | grep -E 'nodes-agent: |Consumed|Start|Finished|Failed|timed out|retrying' | awk '/Starting nodes-agent.service/ { all = "" } { all = all $0 "\n" } END { printf "%s", all }' | tail -n 24; true`))
}

// nothingRuns looks that a trial that hung is over with the start line.
func (r *trial) nothingRuns(name string) {
	r.t.Helper()
	if name != "trial-hangs" || r.inside.Name == "before" {
		return
	}
	time.Sleep(45 * time.Second)
	out := r.must("ps -eo etimes,args | grep -E '[s]leep 1000|update --[t]ry'; systemctl list-units --all --no-legend 'nodes-agent-update*'; true")
	r.say("the trial that hangs, with the seconds that each try is old: %q", out)
	if old := r.must("ps -eo etimes,args | awk '/[s]leep 1000|update --[t]ry/ && $1 > 45'"); old != "" { // the helper tries again, but a try ends after 30 s
		r.t.Errorf("a try hangs for too long: %s", old)
	}
}

// restarts measures a restart of the network for each program in each way.
func restarts(names ...string) func(*trial) {
	return func(r *trial) {
		for _, name := range names {
			w := ways[name]
			r.must(w.begin + "true")
			r.as(name)
			r.must("/usr/bin/systemctl restart nodes-agent")
			r.held("restart, " + r.inside.Name + ", " + name)
			r.nothingRuns(name)
			r.must(w.end + "true")
			if name != "works" {
				r.must("systemctl restart nodes-agent")
			}
			r.settles(r.inside, 4*time.Minute)
		}
	}
}

// boots starts the machine anew, once for each way.
func boots(names ...string) func(*trial) {
	return func(r *trial) {
		for _, name := range names {
			w := ways[name]
			r.must(w.begin + "true")
			r.as(name)
			r.down()
			r.boot()
			r.held("boot, " + r.inside.Name + ", " + name)
			r.nothingRuns(name)
			r.must(w.end + "true")
			if w.end != "" {
				r.must("systemctl restart nodes-agent")
			}
			r.settles(r.inside, 4*time.Minute)
		}
	}
}

// with runs a case with another program, and leaves the machine with that of this clone.
func with(name string, run func(*trial)) func(*trial) {
	return func(r *trial) {
		was := r.inside.Name
		r.put(name)
		r.must("systemctl restart nodes-agent nodes-agent-docker")
		r.settles(r.inside, 4*time.Minute)
		run(r)
		r.put(was)
		r.must("systemctl restart nodes-agent nodes-agent-docker")
		r.settles(r.inside, 4*time.Minute)
	}
}

// down is a regular end of the machine.
func (r *trial) down() {
	r.t.Helper()
	_, _ = r.sh("sync; /usr/bin/systemctl poweroff")
	select {
	case <-r.gone:
	case <-time.After(4 * time.Minute):
		r.t.Fatal("the machine does not end")
	}
}

// bootWithoutCard starts the machine without any network card, and without an updater. It tells on its console how that went, and ends.
func bootWithoutCard(r *trial) {
	r.must(noUpdater + `cat > /root/tell <<'S'
for i in $(seq 120); do [ "$(systemctl is-active nodes-agent)" = active ] && break; sleep 1; done
sleep 25
echo "TELL $(` + held + `) updater $(systemctl is-active nodes-agent-update), cards $(ls /sys/class/net | tr '\n' ' ')" > /dev/ttyS0
systemctl poweroff
S
printf '[Service]\nExecStart=/bin/bash /root/tell\n[Install]\nWantedBy=multi-user.target\n' > /etc/systemd/system/trial-tell.service
systemctl daemon-reload; systemctl enable -q trial-tell; systemctl mask -q systemd-networkd-wait-online`)
	r.down()
	from := r.on(false)
	select {
	case <-r.gone:
	case <-time.After(8 * time.Minute):
		r.t.Fatalf("the machine without a card does not end: %s", r.console(from))
	}
	_, said, _ := strings.Cut(r.console(from), "TELL ")
	said, _, _ = strings.Cut(said, "\n")
	took, at, ok := heldFor(said)
	r.proof(said != "" && !strings.Contains(said, " en") && !strings.Contains(said, " eth"), "the machine had no card: %s", said)
	r.say("MEASURED: boot without a network card, %s, first: the start took %d ms, and it ran %d ms after the kernel began (%s)", r.inside.Name, took, at, strings.TrimSpace(said))
	if !ok || !strings.Contains(said, "updater active") {
		r.t.Error("THE AGENT OR ITS UPDATER DID NOT START without a network card")
	}
	// Until the unit that tells is off, it would end the machine again.
	r.on(true)
	r.until("the machine starts with its card", 4*time.Minute, func() bool {
		_, err := r.sh("systemctl disable --now trial-tell")
		return err == nil
	})
	r.must("rm /etc/systemd/system/trial-tell.service; systemctl unmask -q systemd-networkd-wait-online; systemctl daemon-reload")
	r.must(watch)
	r.settles(r.inside, 4*time.Minute)
}

const trouble = `systemctl show nodes-agent-update -p ActiveState -p SubState -p Result -p NRestarts | tr '\n' ' '; sha256sum /var/lib/nodes-agent-update/nodes-agent /etc/systemd/system/nodes-agent-update.service | cut -c1-12 | tr '\n' ' '; cat /var/lib/nodes-agent-update/life.json`

// repaired is an updater that does not work: a start of the network replaces it.
func repaired(damage string) func(*trial) {
	return func(r *trial) {
		r.must(damage + "true")
		time.Sleep(12 * time.Second)
		r.say("the updater that does not work: %s", r.must(trouble))
		r.must("systemctl restart nodes-agent")
		r.held("restart, an updater that does not work")
		r.settles(r.inside, 4*time.Minute)
	}
}

// enders is a keeper that ends at each start. The first starts can have another reason, so it is replaced only after five of them.
func enders(r *trial) {
	r.must(endingKeeper + "true")
	r.until("it has started twice", time.Minute, func() bool { l, err := r.look(); return err == nil && l.Life.Starts >= 2 })
	r.must("systemctl restart nodes-agent")
	l, err := r.look()
	if err != nil || r.name(l.Keeper) != "updends" {
		r.t.Fatalf("it was replaced too early: %+v %v", l, err)
	}
	r.say("after %d starts it is left alone", l.Life.Starts)
	r.until("it has started five times", 3*time.Minute, func() bool { l, err = r.look(); return err == nil && l.Life.Starts >= 5 })
	r.must("systemctl restart nodes-agent")
	r.held(fmt.Sprintf("restart, an updater that has ended %d times", l.Life.Starts))
	r.settles(r.inside, 4*time.Minute)
}

// byHand repairs the updater with the two commands of a person.
func byHand(r *trial) {
	r.must(deadKeeper + "true")
	r.say("install: %s", r.must("nodes-agent install 2>&1"))
	r.settles(r.inside, 4*time.Minute)
	r.must(brokenUnit + "true")
	r.rejoin("/seed/" + r.inside.Name)
	r.settles(r.inside, 5*time.Minute)
}

// leftOff is each of these updaters when a person has switched it off: nobody touches it, and it does not run. Switched on again, it is repaired.
func leftOff(r *trial) {
	for _, damage := range []string{deadKeeper, brokenUnit, endingKeeper} {
		r.must(damage + "true")
		if damage == endingKeeper {
			r.until("it has started five times", 3*time.Minute, func() bool { l, err := r.look(); return err == nil && l.Life.Starts >= 5 })
		}
		r.must("systemctl disable --now nodes-agent-update 2>&1")
		was := r.must(trouble)
		r.proof(r.must("systemctl is-enabled nodes-agent-update || true") == "disabled", "it is off: %s", was)
		r.must("systemctl restart nodes-agent")
		r.held("restart, an updater that does not work and is off")
		r.must("nodes-agent install 2>&1")
		time.Sleep(10 * time.Second)
		now := r.must(trouble)
		r.say("switched off, before and after a start and an install:\n%s\n%s", was, now)
		_, was, _ = strings.Cut(was, "NRestarts=")
		_, now, _ = strings.Cut(now, "NRestarts=")
		if l, err := r.look(); err != nil || was != now || l.Active["nodes-agent-update"] == "active" || l.Active["nodes-agent"] != "active" {
			r.t.Errorf("it was not left alone: %+v %v", l, err)
		}
		r.must("systemctl enable nodes-agent-update 2>&1; systemctl restart nodes-agent")
		r.settles(r.inside, 4*time.Minute)
	}
}

// userLock is somebody without rights, who takes all that can be taken while a bad agent is being proven.
func userLock(r *trial) {
	did := r.must(`for f in /var/lib/nodes-agent-update/lock /var/lib/nodes-agent-update /usr/local/bin /etc/systemd/system /usr/local/bin/nodes-agent /etc/systemd/system/nodes-agent.service; do
runuser -u nobody -- flock -n $f true 2>/dev/null && echo "can lock $f" || echo "CANNOT lock $f"; done
runuser -u nobody -- sh -c 'mv /var/lib/nodes-agent-update/lock /tmp/x; rm -f /var/lib/nodes-agent-update/lock; ls /var/lib/nodes-agent-update' 2>&1; ls -ld /var/lib/nodes-agent-update /var/lib/nodes-agent-update/lock`)
	r.say("an ordinary user: %s", did)
	if strings.Count(did, "CANNOT lock /var/lib/nodes-agent-update") != 2 {
		r.t.Error("AN ORDINARY USER CAN HAVE THE LOCK")
	}
	r.must(`i=0; for f in /usr/local/bin /etc/systemd/system /usr/local/bin/nodes-agent; do i=$((i+1)); systemd-run -q --unit=trial-user$i --uid=nobody flock $f sleep 900; done`)
	bad("ends", "ended by itself")(r)
	r.must("systemctl stop trial-user1 trial-user2 trial-user3")
}

// rootLock is a program of root that has the lock and does not give it back while a bad agent is there.
func rootLock(r *trial) {
	old := r.inside
	r.offering("late")
	started := time.Now()
	r.must("systemd-run -q --unit=trial-lock flock /var/lib/nodes-agent-update/lock sleep 1200; for i in $(seq 40); do pgrep -f 'sleep 1200' >/dev/null && exit 0; sleep 0.5; done; flock -n /var/lib/nodes-agent-update/lock true && exit 1; exit 0")
	r.says("the old one is put back", 6*time.Minute)
	r.say("it was found to be bad after %d s", int(time.Since(started).Seconds()))
	r.until("the old one is there", 3*time.Minute, func() bool { l, err := r.look(); return err == nil && l.Installed == old.Build && l.Units == "" })
	r.say("MEASURED: with the lock held by root the old one is back after %d s", int(time.Since(started).Seconds()))
	r.until("the control service is told", 7*time.Minute, func() bool { return r.toldFailure() != "" })
	r.say("told: %s; the lock is held still: %s", r.toldFailure(), r.must("flock -n /var/lib/nodes-agent-update/lock true && echo no || echo yes"))
	l, _ := r.look()
	r.say("left while it is held: %v", l.Left)
	r.must("systemctl stop trial-lock")
	r.offer("")
	r.ask()
	r.settles(old, 3*time.Minute)
}

// cutTrial cuts the power while the new program shows that it can be the updater.
func cutTrial(r *trial) {
	r.must(fmt.Sprintf(trialDropIn, "/bin/sleep 12") + "true")
	p := r.offering("good")
	r.until("the trial runs", 6*time.Minute, func() bool {
		out, _ := r.sh("systemctl is-active nodes-agent-update-trial")
		return strings.HasPrefix(out, "activating")
	})
	time.Sleep(3 * time.Second)
	r.off()
	r.again()
	r.must(noTrialDropIn + "true")
	r.settles(p, 8*time.Minute)
	r.offer("")
}

// cutRepair cuts the power while the start of the network replaces an updater, or brings the first one, when a file gets its name. The next start ends it.
func cutRepair(damage, dir, file string) func(*trial) {
	return func(r *trial) {
		r.must(damage + "true")
		r.cutter(1, dir, file)
		_, _ = r.sh("systemctl restart --no-block nodes-agent")
		r.dark(3 * time.Minute)
		r.again()
		r.held("boot after a cut in the replacement")
		r.settles(r.inside, 4*time.Minute)
	}
}

// crashInProof is a bad agent that ends in its proof, while the notes of the updater say that this one does not work. The start line of the bad one, which
// runs at each of its starts, must leave the updater alone: nobody else would put the old agent back.
func crashInProof(notes string) func(*trial) {
	return func(r *trial) {
		old := r.inside
		r.begins("ends")
		if notes != "" {
			time.Sleep(5 * time.Second) // it has noted its start, and asks after ten seconds
			r.say("the notes of the updater: %s", r.must(notes+"; cat /var/lib/nodes-agent-update/life.json 2>/dev/null; true"))
		}
		r.says("the new agent is installed", 3*time.Minute)
		if notes == "" { // the program of the updater is damaged, and the updater ends hard. Before the proof the new program does not run yet, and nobody would see it.
			r.until("the proof has begun", time.Minute, func() bool { l, err := r.look(); return err == nil && l.Journal.Step == "proof" })
			kept := r.must("printf broken > /var/lib/nodes-agent-update/x && chmod 755 /var/lib/nodes-agent-update/x && mv /var/lib/nodes-agent-update/x /var/lib/nodes-agent-update/nodes-agent; head -c 6 /var/lib/nodes-agent-update/nodes-agent; systemctl kill -s KILL nodes-agent-update")
			l, err := r.look()
			r.proof(kept == "broken" && err == nil && r.name(l.Installed) == "ends" && l.Journal.Step == "proof", "in the proof of the bad agent the kept program is %q; installed %s, step %q, %s", kept, r.name(l.Installed), l.Journal.Step,
				r.must("systemctl show -p NRestarts nodes-agent"))
			r.say("the updater is damaged and killed while %s is installed and the journal says %q %v", r.name(l.Installed), l.Journal.Step, err)
		}
		r.until("the old one is back", 5*time.Minute, func() bool { l, err := r.look(); return err == nil && l.Installed == old.Build && l.Units == "" })
		r.until("the control service is told", 7*time.Minute, func() bool { return r.toldFailure() != "" })
		r.say("told: %s", r.toldFailure())
		r.settles(old, 3*time.Minute)
		r.offer("")
	}
}

// cutThenLate is a power cut in the proof, and a start of the machine at which something else holds the network up. The updater may look before systemd has
// begun to start the agent, and must not take that for one that somebody has stopped.
func cutThenLate(late string) func(*trial) {
	return func(r *trial) {
		r.must(`printf '[Unit]\nBefore=` + late + `.service\n[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=/bin/sleep 60\n[Install]\nWantedBy=multi-user.target\n' > /etc/systemd/system/trial-late.service
cat > /root/jobs <<'S'
for i in $(seq 200); do echo "$(cut -d' ' -f1 /proc/uptime) $(systemctl show ` + late + ` -p ActiveState -p Job | tr '\n' ' ') updater $(systemctl is-active nodes-agent-update)" >> /run/jobs; sleep 1; done
S
printf '[Service]\nExecStart=/bin/bash /root/jobs\n[Install]\nWantedBy=multi-user.target\n' > /etc/systemd/system/trial-jobs.service
systemctl daemon-reload; systemctl enable -q trial-late trial-jobs`)
		p := r.offering("good")
		time.Sleep(30 * time.Second)
		r.off()
		r.again()
		r.settles(p, 9*time.Minute)
		seen := r.must("uniq -f 1 /run/jobs | head -n 12")
		r.say("what systemd says of %s while it waits:\n%s", late, seen)
		if !jobSeen(seen) {
			r.t.Error("no waiting job is named")
		}
		r.held("boot after a cut in the proof, with a late " + late)
		r.say("the updater: %s", r.must("journalctl --no-pager -b -o short-monotonic -u nodes-agent-update | tail -n 12"))
		r.must("systemctl disable -q --now trial-late trial-jobs; rm /etc/systemd/system/trial-late.service /etc/systemd/system/trial-jobs.service; systemctl daemon-reload")
		r.offer("")
	}
}

// jobSeen reports whether a line names a job of an inactive unit, in either order.
func jobSeen(lines string) bool {
	for l := range strings.Lines(lines) {
		if _, job, ok := strings.Cut(l, "Job="); ok && strings.Contains(l, "ActiveState=inactive") && job[0] > '0' && job[0] <= '9' {
			return true
		}
	}
	return false
}

// trialFull is a disk that is full when the new program has proven itself, and is to show that it can be the updater. That is not its fault.
func trialFull(r *trial) {
	old := r.inside
	p := r.offering("good")
	time.Sleep(20 * time.Second)
	r.say("a full disk during the proof: %s", r.must(fill))
	r.says("is tried again later", 6*time.Minute)
	l, err := r.look()
	if err != nil || l.Installed != old.Build || l.Units != "" || r.toldFailure() != "" {
		r.t.Errorf("not at rest with the old one: %+v %v, told %q", l, err, r.toldFailure())
	}
	r.must("rm -f /fill /fill2")
	r.mark()
	r.ask()
	r.settles(p, 10*time.Minute)
	if told := r.toldFailure(); told != "" {
		r.t.Errorf("a failure was told: %s", told)
	}
	r.offer("")
}

// failedThenRepaired is an offer that has failed, before the updater is replaced: the control service offers the same again, and it must not be installed.
func failedThenRepaired(r *trial) {
	old := r.inside
	r.offering("ends")
	r.until("the control service is told", 9*time.Minute, func() bool { return r.toldFailure() != "" })
	r.settles(old, 3*time.Minute)
	r.mu.Lock()
	r.insists, r.asked = true, nil
	r.mu.Unlock()
	defer func() { r.mu.Lock(); r.insists = false; r.mu.Unlock() }()
	r.mark()
	r.must(deadKeeper + "true")
	time.Sleep(6 * time.Second)
	r.must("systemctl restart nodes-agent")
	r.until("the new updater asks", 3*time.Minute, func() bool { r.mu.Lock(); defer r.mu.Unlock(); return len(r.asked) > 0 })
	time.Sleep(40 * time.Second)
	r.mu.Lock()
	first := r.asked[0]
	r.mu.Unlock()
	r.say("the first question of the new updater tells %q", first.failed)
	if out := r.must(`journalctl --no-pager -u nodes-agent-update --since "$(cat /run/trial/since)" | grep -F 'the new agent is installed' || true`); out != "" {
		r.t.Errorf("THE OFFER THAT HAS FAILED WAS INSTALLED AGAIN: %s", out)
	}
	if first.failed == "" {
		r.t.Error("the failure is forgotten")
	}
	r.offer("")
	r.settles(old, 9*time.Minute)
}

// lateDocker holds Docker up at each start of the machine, for so many seconds.
const lateDocker = `printf '[Unit]\nBefore=docker.service nodes-agent-docker.service\n[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=/bin/sleep %d\n[Install]\nWantedBy=multi-user.target\n' > /etc/systemd/system/trial-late.service
systemctl daemon-reload; systemctl enable -q trial-late
`

const soonDocker = `systemctl disable -q trial-late; pkill -f '^/bin/sleep [0-9]*$'; rm /etc/systemd/system/trial-late.service; systemctl daemon-reload
`

// dockerLate is a start of the machine with an offer waiting, while Docker takes two minutes and more. Nothing is installed before the process for containers runs.
func dockerLate(name string) func(*trial) {
	return func(r *trial) {
		old := r.inside
		r.must(fmt.Sprintf(lateDocker, 150))
		r.down()
		p := r.programs[name]
		if name == "good" {
			p = r.programs[r.next()]
		}
		r.offer(p.Name)
		r.boot()
		r.mark()
		r.says("waits for the start of the process for containers", 2*time.Minute)
		r.say("meanwhile systemd says: %s", r.must("systemctl show nodes-agent-docker -p ActiveState -p Job | tr '\n' ' '"))
		if l, err := r.look(); err != nil || l.Installed != old.Build {
			r.t.Fatalf("something was installed already: %+v %v", l, err)
		}
		r.until("the process for containers runs", 5*time.Minute, func() bool { l, err := r.look(); return err == nil && l.Active["nodes-agent-docker"] == "active" })
		r.must(soonDocker + "true")
		if name == "good" {
			r.settles(p, 12*time.Minute)
		} else {
			r.until("the control service is told", 14*time.Minute, func() bool { return r.toldFailure() != "" })
			r.say("told: %s", r.toldFailure())
			if !strings.Contains(r.toldFailure(), "process for containers") {
				r.t.Error("another reason than the process for containers")
			}
			r.settles(old, 3*time.Minute)
		}
		r.offer("")
	}
}

// dockerNever is one whose Docker does not come at all. After the time that the updater waits, which is two minutes here, the update goes on without it.
func dockerNever(r *trial) {
	r.put("impatient")
	r.must("systemctl restart nodes-agent nodes-agent-docker")
	r.settles(r.inside, 4*time.Minute)
	r.must(fmt.Sprintf(lateDocker, 100000))
	r.down()
	p := r.offer("good")
	since := time.Now()
	r.boot()
	r.mark()
	r.says("waits for the start of the process for containers", 2*time.Minute)
	r.says("the new agent is installed", 14*time.Minute)
	r.say("MEASURED: without Docker it was installed %d s after the start of the machine", int(time.Since(since).Seconds()))
	r.until("the new one is kept", 12*time.Minute, func() bool { l, err := r.look(); return err == nil && l.Installed == p.Build && l.Keeper == p.Build })
	l, _ := r.look()
	r.say("MEASURED: and kept after %d s; the process for containers is %s", int(time.Since(since).Seconds()), l.Active["nodes-agent-docker"])
	r.must(soonDocker + "true")
	r.settles(p, 5*time.Minute)
	r.offer("")
}

// leftFiles are those of an update that was cut off long ago, while the updater runs: other programs and units than those of now. A bad agent is put back to
// the right one, and a good one is installed.
func leftFiles(r *trial) {
	const leave = `head -c 5000000 /seed/ends > /usr/local/bin/nodes-agent.back; head -c 3000000 /seed/ends > /var/lib/nodes-agent-update/new
for u in nodes-agent nodes-agent-docker; do printf '[Service]\nExecStart=/bin/false\n' > /etc/systemd/system/$u.service.back; done; ls /usr/local/bin /etc/systemd/system /var/lib/nodes-agent-update | grep -E 'back|new' | tr '\n' ' '`
	old := r.inside
	r.must(leave)
	r.mark()
	r.offer("ends") // no new start of the updater: that would remove them
	r.says("the new agent is installed", 8*time.Minute)
	r.until("the control service is told", 9*time.Minute, func() bool { return r.toldFailure() != "" })
	r.say("told: %s", r.toldFailure())
	r.settles(old, 3*time.Minute)
	r.say("left again: %s", r.must(leave))
	r.mark()
	p := r.offer(r.next())
	r.says("the new agent works, and is kept", 14*time.Minute)
	r.settles(p, 3*time.Minute)
	r.offer("")
}

// now is the updater, and which commands the start line finds.
const now = `u=/etc/systemd/system/nodes-agent-update.service; k=/var/lib/nodes-agent-update/nodes-agent
echo "unit=$([ -e $u ] && echo there || echo none) kept=$([ -e $k ] && head -c 6 $k | tr -c 'a-z\n' . || echo none) active=$(/usr/bin/systemctl is-active nodes-agent-update) systemctl=$(command -v systemctl) systemd-run=$(command -v systemd-run || echo none) trial=$(grep -h ExecStartPre /etc/systemd/system/nodes-agent-update-trial.service.d/* 2>/dev/null | tr ' ' _) line=$(grep -h ExecStartPre=-+ /etc/systemd/system/nodes-agent.service.d/* 2>/dev/null | tr ' ' _) busy=$(ls /etc/systemd/system/busy-* 2>/dev/null | wc -l)"`

// as proves that the machine is what the way of that name says, before the start.
func (r *trial) as(name string) {
	r.t.Helper()
	is, w := r.must("hash -r; "+now), ways[name]
	ok := true
	need := func(when bool, what string) { ok = ok && (!when || strings.Contains(is, what)) }
	need(strings.Contains(w.begin, noUpdater), "unit=none kept=none active=inactive")
	need(strings.Contains(w.begin, deadKeeper), "unit=there kept=broken")
	need(strings.HasPrefix(name, "slow") || name == "systemctl-hangs", "systemctl=/usr/local/sbin/systemctl")
	need(name == "run-hangs" || name == "run-fails", "systemd-run=/usr/local/sbin/systemd-run")
	need(name == "run-missing", "systemd-run=none")
	need(name == "trial-hangs", "trial=ExecStartPre=/bin/sleep_1000")
	need(name == "trial-fails", "trial=ExecStartPre=/bin/false")
	need(name == "line-fails", "line=ExecStartPre=-+/bin/false")
	need(name == "line-missing", "line=ExecStartPre=-+/nonexistent")
	need(name == "busy", "busy=153")
	r.proof(ok, "%s, before the start: %s", name, is)
}

// cutRepairSlow is cutRepair with a next start on a machine that gets only a part of the time.
func cutRepairSlow(damage, dir, file string, part float64) func(*trial) {
	return func(r *trial) {
		r.must(damage + "true")
		r.cutter(1, dir, file)
		_, _ = r.sh("systemctl restart --no-block nodes-agent")
		r.dark(3 * time.Minute)
		r.slowStart(part)
	}
}
