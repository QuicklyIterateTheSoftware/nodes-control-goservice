package endtoend

import (
	"fmt"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// cases are those of docs/trials/update-trial.sh. Each begins and ends with an agent that works.
var cases = map[string]func(*trial){
	// What the unit may do, and the start line of the network unit.
	"rights":            rights,
	"startline-missing": startLine("/nonexistent/nodes-agent update --install"),
	"startline-fails":   startLine("/bin/false"),
	"startline-hangs":   startLineHangs,
	// How long the start of the network is held up, at a restart and at a start of the machine (update_start_test.go).
	"start-restarts":           restarts("works", "first", "line-missing", "line-fails", "systemctl-hangs"),
	"start-trial":              restarts("trial-hangs", "trial-fails"),
	"before-restarts":          with("before", restarts("works", "first", "line-missing", "line-fails", "systemctl-hangs")),
	"start-boot":               boots("works", "nocontrol"),
	"start-boot-line":          boots("line-missing", "line-fails"),
	"start-boot-hangs":         boots("systemctl-hangs"),
	"start-boot-trial":         boots("trial-hangs", "trial-fails"),
	"start-boot-dead":          boots("dead"),
	"start-boot-busy":          boots("busy"),
	"start-boot-first":         boots("first"),
	"start-run":                restarts("run-hangs", "run-fails", "run-missing"),
	"before-run":               with("before", restarts("run-hangs")),
	"start-boot-run":           boots("run-hangs", "run-missing"),
	"slow-restart":             slowly(false, "slow", "slow-dead"),
	"slow-boot":                slowly(true, "slow", "slow-dead"),
	"slow-boot-cpu":            slowMachine(noUpdater, 0.3),
	"slow-boot-cpu-dead":       slowMachine(deadKeeper, 0.3),
	"before-slow-cpu":          with("before", slowMachine(noUpdater, 0.3)),
	"retry-uninstall":          retryUninstall(false),
	"retry-uninstall-in":       retryUninstall(true),
	"uninstall-loop":           uninstallLoop,
	"retry-cut":                retryCut(false),
	"retry-cut-in":             retryCut(true),
	"retry-disable":            retryDisable(false),
	"retry-disable-in":         retryDisable(true),
	"retry-replaced":           retryReplaced,
	"retry-stop":               retryStop,
	"retry-update":             retryUpdate,
	"crash-loop":               crashLoop,
	"crash-loop-fails":         crashLoopFails,
	"crash-loop-fails-in":      anotherInTry("tryfails", ""),
	"crash-loop-fails-in-ok":   anotherInTry("tryslow", ""),
	"crash-loop-killed":        anotherInTry("tryfails", "killed"),
	"crash-loop-killed-ok":     anotherInTry("tryslow", "killed"),
	"crash-loop-after":         anotherInTry("trylate", "after"),
	"crash-loop-slow-stop":     anotherInTry("tryfails", "slow"),
	"crash-loop-slow-stop-10":  anotherInTry("tryfails", "slow10"),
	"crash-loop-slow-calls":    anotherInTry("tryfails", "calls"),
	"crash-loop-person":        personInstalls,
	"crash-keeper-slow":        crashKeeperSlow("ends", 0.3),
	"before-crash-keeper-slow": crashKeeperSlow("beforeends", 0.3),
	"before-crash-loop":        beforeCrashLoop,
	"lock-boot":                lockBoot,
	"lock-boot-long":           lockBootLong,
	"lock-proof":               lockProof,
	"live-and-back":            liveAndBack,
	"live-bad":                 liveBad,
	"start-boot-nocard":        bootWithoutCard,
	"before-boot":              with("before", boots("works", "first", "systemctl-hangs")),
	"before-boot-busy":         with("before", boots("busy")),
	"before-boot-nocard":       with("before", bootWithoutCard),
	// Good ones.
	"good": good,
	// The same against the control service itself: a run with one of these uses its door and its download.
	"real-good": good,
	"real-bad":  bad("nocontact", "no contact"),
	// Bad ones: the old one is back and works, and the control service is told why.
	"bad-ends":       bad("ends", "ended by itself"),
	"bad-hangs":      bad("hangs", "within 3 minutes"),
	"bad-hangslate":  bad("hangslate", "within 3 minutes"),
	"bad-mute":       bad("mute", ""),
	"bad-late":       bad("late", "ended by itself"),
	"bad-nocontact":  bad("nocontact", "no contact"),
	"bad-noreach":    bad("noreach", "reached no other node"),
	"bad-dockerends": bad("dockerends", "process for containers"),
	"bad-check":      bad("checkbad", "could not ask"),
	// Its updater, or the unit of that, does not work.
	"bad-updater":      bad("updbad", "next to update the agent"),
	"bad-updater-unit": bad("updunit", "next to update the agent"),
	"bad-updater-slow": bad("updhangs", "next to update the agent"),
	// An updater that does not work here: replaced, but not when it is off.
	"updater-dead":    repaired(deadKeeper),
	"updater-unit":    repaired(brokenUnit),
	"updater-ends":    enders,
	"updater-by-hand": byHand,
	"updater-off":     leftOff,
	"updater-failed":  failedThenRepaired,
	"crash-starts":    crashInProof(`sed -i 's/"starts":[0-9]*/"starts":5/' /var/lib/nodes-agent-update/life.json`),
	"crash-keeper":    crashInProof(""),
	"trial-full":      trialFull,
	"crash-nolife":    crashInProof("rm /var/lib/nodes-agent-update/life.json"),
	"lock-user":       userLock,
	"lock-root":       rootLock,
	// Power cuts, in the order of an update. The names say after what.
	"cut-in-download":       cutInDownload,
	"cut-downloaded":        cutAt("good", 1, kept, "new", false, false),
	"cut-copied":            cutAt("good", 1, bin, "nodes-agent.back", false, false),
	"left-files":            leftFiles,
	"cut-exchanged":         cutAt("good", 1, bin, "nodes-agent", true, true),
	"cut-program":           cutAt("good", 1, units, "nodes-agent.service.tmp", false, false), // the new program is on the disk, with the old units
	"cut-unit":              cutAt("good", 1, units, "nodes-agent.service", false, false),
	"cut-docker-unit":       cutAt("good", 1, units, "nodes-agent-docker.service", false, false),
	"cut-proof":             cutInProof,
	"cut-check":             cutInCheck,
	"cut-trial-unit":        cutAt("good", 1, units, "nodes-agent-update-trial.service", true, true),
	"cut-trial":             cutTrial,
	"cut-kept":              cutAt("good", 1, kept, "nodes-agent", true, true),
	"cut-kept-noted":        cutAt("good", 1, kept, "nodes-agent>state.json.tmp", true, true), // the keeper is on the disk, and the journal is still the old one
	"cut-back-begun":        cutAt("ends", 2, units, "nodes-agent.service", true, false),
	"cut-back-unit":         cutAt("ends", 2, units, "nodes-agent-docker.service", true, false), // one old unit is on the disk, and the new program
	"cut-back":              cutAt("ends", 2, bin, "nodes-agent", true, false),
	"cut-judge":             cutInJudge,
	"cut-proof-late":        cutThenLate("nodes-agent"),
	"cut-proof-late-docker": cutThenLate("nodes-agent-docker"),
	"cut-three-times":       cutThreeTimes,
	// Power cuts in the replacement of an updater that does not work, and in the installation of the first one.
	"cut-repair-copied":      cutRepair(deadKeeper, kept, "new"),
	"cut-repair-copied-slow": cutRepairSlow(deadKeeper, kept, "new", 0.3),
	"cut-repair-trial":       cutRepair(deadKeeper, units, "nodes-agent-update-trial.service"),
	"cut-repair-kept":        cutRepair(deadKeeper+brokenUnit, kept, "nodes-agent"),
	"cut-repair-unit":        cutRepair(deadKeeper+brokenUnit, units, "nodes-agent-update.service"),
	"cut-first-link":         cutRepair(noUpdater, units+"/multi-user.target.wants", "nodes-agent-update.service"),
	"cut-first-unit":         cutRepair(noUpdater, units, "nodes-agent-update.service"),
	// The rest of section 7 of nodes-17.
	"off-two-builds":      offTwoBuilds,
	"service-away":        serviceAway,
	"disk-full-before":    diskFullBefore,
	"disk-full-back":      diskFullBack,
	"download-cut":        downloadCut,
	"stopped-before":      stoppedBefore,
	"stopped-in-proof":    stoppedInProof,
	"disabled-in-proof":   disabledInProof,
	"uninstall":           uninstallInProof,
	"runner-installs":     runnerInstalls,
	"today-and-back":      andBack("today", 2),
	"today-bad":           todayBad,
	"next-and-back":       andBack("next", 1),
	"old-and-back":        andBack("old", 1),
	"old-control-damaged": controlDamaged,
	// Docker comes late, or never, while an offer waits.
	"docker-late":     dockerLate("good"),
	"docker-late-bad": dockerLate("dockerends"),
	"docker-never":    dockerNever,
}

const (
	kept  = "/var/lib/nodes-agent-update"
	bin   = "/usr/local/bin"
	units = "/etc/systemd/system"
)

func rights(r *trial) {
	r.say("the unit's rights: %s", r.must(`systemctl show nodes-agent-update -p CapabilityBoundingSet -p ProtectSystem -p User -p NoNewPrivileges | tr '\n' ' '; grep Cap /proc/$(systemctl show -p MainPID --value nodes-agent-update)/status | tr '\n' ' '`))
	// The same sandbox, with the commands that the updater needs, one by one.
	did := r.must(`
p=$(sed -n '/^\[Service\]/,/^\[Install\]/p' /etc/systemd/system/nodes-agent-update.service | grep -E '^(Cap|NoNew|Device|Protect|Private|ReadWrite|Lock|MemoryDeny|Restrict|SystemCall|UMask)' | grep -v '^Restart' | sed "s/.*/-p '&'/" | tr '\n' ' ')
cat > /run/trial/in.sh <<'S'
export SYSTEMD_IGNORE_CHROOT=1
try() { if out=$("$@" 2>&1); then echo "ok: $*"; else echo "FAILS: $*: $out"; fi; }
try systemctl daemon-reload
try systemctl reset-failed nodes-agent.service
try systemctl show -p MainPID nodes-agent.service
try systemctl restart nodes-agent-docker.service
try cat /var/lib/private/nodes-agent/state.json
try cat /run/nodes-agent/status.json
try sh -c 'echo x > /usr/local/bin/trial.tmp && mv /usr/local/bin/trial.tmp /usr/local/bin/trial && rm /usr/local/bin/trial'
try sh -c 'echo x > /etc/systemd/system/trial.tmp && rm /etc/systemd/system/trial.tmp'
if sh -c 'echo x > /etc/trial' 2>/dev/null; then echo "FAILS: /etc can be written"; fi
S
eval "systemd-run -q --wait --pipe $p /bin/bash /run/trial/in.sh" 2>&1 | cut -c1-200`)
	r.say("in its sandbox: %s", did)
	if strings.Contains(did, "FAILS") || strings.Count(did, "ok: ") != 8 {
		r.t.Fatal("not all of it is allowed")
	}
	r.say("PROOF: all eight commands were tried in the sandbox of the unit")
	if out := r.must(`journalctl --no-pager -b -u nodes-agent-update | grep -iE 'denied|not permitted|read-only' || true`); out != "" {
		r.t.Fatalf("the updater was refused something: %s", out)
	}
	r.settles(r.inside, 3*time.Minute)
}

const dropIn = `mkdir -p /etc/systemd/system/nodes-agent.service.d
printf '[Service]\nExecStartPre=\nExecStartPre=+/usr/local/bin/nodes-agent limit\nExecStartPre=-+%%s\n%%s' '%s' '%s' > /etc/systemd/system/nodes-agent.service.d/trial.conf
systemctl daemon-reload`

const noDropIn = `rm -r /etc/systemd/system/nodes-agent.service.d; systemctl daemon-reload; systemctl restart nodes-agent`

// startLine is one that cannot be started, or fails: the network starts all the same.
func startLine(command string) func(*trial) {
	return func(r *trial) {
		r.must(fmt.Sprintf(dropIn, command, ""))
		r.say("the start with `-%s`: %s", command, r.must(`t=$(date +%s); systemctl restart nodes-agent; echo "exit $?, $(systemctl is-active nodes-agent) after $(($(date +%s) - t)) s"`))
		r.settles(r.inside, 3*time.Minute)
		r.must(noDropIn)
		r.settles(r.inside, 3*time.Minute)
	}
}

// startLineHangs says what systemd does with a line that never ends: that is why the command limits itself. A finding, not a demand.
func startLineHangs(r *trial) {
	r.must(fmt.Sprintf(dropIn, "/bin/sleep 1000", "TimeoutStartSec=20\n"))
	out, _ := r.sh(`t=$(date +%s); timeout 60 systemctl restart nodes-agent 2>&1; echo "exit $?, $(systemctl is-active nodes-agent) after $(($(date +%s) - t)) s"`)
	r.say("the start with a line that hangs for ever, and 20 s for the start: %s", out)
	r.must(noDropIn)
	r.settles(r.inside, 3*time.Minute)
}

// next is a good program that is not installed now.
func (r *trial) next() string {
	if r.inside.Name == "good" {
		return "better"
	}
	return "good"
}

func good(r *trial) {
	old := r.inside
	r.mark()
	p := r.offer(r.next())
	r.ask()
	r.says("the new agent is installed", 3*time.Minute)
	started := time.Now()
	r.says("the new agent works, and is kept", 8*time.Minute)
	r.say("PROOF: MEASURED: %s to %s, proven %d s after the exchange", old.Name, p.Name, int(time.Since(started).Seconds()))
	r.settles(p, 3*time.Minute)
	r.shown()
	r.say("the status since the exchange:\n%s", r.must("tail -n 25 /root/watch.txt"))
	r.offer("")
}

// bad offers a program that must not stay. The control service hears of it only afterwards.
func bad(name, why string) func(*trial) {
	return func(r *trial) {
		old := r.inside
		r.mark()
		r.offer(name)
		r.ask()
		r.says("the new agent is installed", 3*time.Minute)
		started := time.Now()
		r.says("the old one is put back", 6*time.Minute)
		r.say("MEASURED: %s was found to be bad after %d s", name, int(time.Since(started).Seconds()))
		r.until("the control service is told", 7*time.Minute, func() bool { return r.toldFailure() != "" })
		r.say("PROOF: told after %d s: %s", int(time.Since(started).Seconds()), r.toldFailure())
		if !strings.Contains(r.toldFailure(), why) {
			r.t.Errorf("another reason than %q", why)
		}
		r.settles(old, 3*time.Minute)
		r.shown()
		r.offer("")
	}
}

// shown is what the control service itself says of it.
func (r *trial) shown() {
	if r.real != nil {
		_, _, raw := r.e.Call(r.t, testkit.Admin, "GET", "/nodes/api/agent-rollout", nil)
		r.say("the rollout: %s", raw)
	}
}

// offering lets the updater take name, which is a good one of the two when it is "good", up to the moment that both processes run it.
func (r *trial) offering(name string) *program {
	r.t.Helper()
	p := r.begins(name)
	r.says("the new agent is installed", 3*time.Minute)
	return p
}

func (r *trial) begins(name string) *program {
	if name == "good" {
		name = r.next()
	}
	r.mark()
	p := r.offer(name)
	r.ask()
	return p
}

// again starts the machine after a power cut, and says what the cut has left.
func (r *trial) again() {
	r.t.Helper()
	r.boot()
	r.mark()
	r.cutOff = true
	l, err := r.look()
	if err != nil {
		r.t.Fatal(err)
	}
	r.say("PROOF: after the cut: installed %s, kept %s, other units [%s], left %v, step %q, cuts %d", r.name(l.Installed), r.name(l.Keeper), l.Units, l.Left, l.Journal.Step, l.Journal.Cuts)
}

func (r *trial) name(build string) string {
	for _, p := range r.programs {
		if p.Build == build {
			return p.Name
		}
	}
	return build
}

func (r *trial) dark(most time.Duration) {
	r.t.Helper()
	select {
	case <-r.gone:
		r.say("PROOF: the power is cut")
	case <-time.After(most):
		r.broken("the moment of the cut did not come")
	}
}

// cutAt cuts the power when a file gets its name for the n-th time. offered says whether the control service still offers it afterwards, and stays whether
// the new program has to be there in the end.
func cutAt(name string, n int, dir, file string, offered, stays bool) func(*trial) {
	return func(r *trial) {
		old := r.inside
		r.cutter(n, dir, file)
		p := r.begins(name)
		r.dark(10 * time.Minute)
		if !offered {
			r.offer("")
		}
		r.again()
		if stays {
			r.settles(p, 12*time.Minute)
		} else {
			r.settles(old, 8*time.Minute)
		}
		if name != "good" {
			r.until("the control service is told", time.Minute, func() bool { return r.toldFailure() != "" })
			r.say("told: %s", r.toldFailure())
		}
		r.offer("")
	}
}

// cutter has the machine cut its own power when a file gets that name for the n-th time.
func (r *trial) cutter(n int, dir, file string) {
	r.t.Helper()
	r.must(fmt.Sprintf("systemd-run -q --unit=trial-cut /seed/guest cut %d %s '%s'; for i in $(seq 50); do journalctl -b -u trial-cut | grep -q ready && exit 0; sleep 0.2; done; exit 1", n, dir, file))
}

func cutInDownload(r *trial) {
	old := r.inside
	r.mu.Lock()
	r.cutShort = 5 << 20
	r.mu.Unlock()
	cut := make(chan struct{})
	r.mu.Lock()
	r.atShort = func() { close(cut) }
	r.mu.Unlock()
	r.begins("good")
	select {
	case <-cut:
	case <-time.After(3 * time.Minute):
		r.t.Fatal("no download")
	}
	r.off()
	r.mu.Lock()
	r.cutShort, r.atShort = 0, nil
	r.mu.Unlock()
	r.offer("")
	r.again()
	r.settles(old, 5*time.Minute)
}

func cutInProof(r *trial) {
	p := r.offering("good")
	time.Sleep(50 * time.Second)
	r.off()
	r.again()
	r.settles(p, 8*time.Minute)
	r.offer("")
}

func cutInCheck(r *trial) {
	p := r.begins("good")
	asked := make(chan struct{})
	r.mu.Lock()
	r.hold = func() { r.off(); close(asked) }
	r.mu.Unlock()
	select {
	case <-asked:
	case <-time.After(10 * time.Minute):
		r.t.Fatal("the new program did not ask")
	}
	r.again()
	r.settles(p, 8*time.Minute)
	r.offer("")
}

func cutInJudge(r *trial) {
	old := r.inside
	r.offering("ends")
	r.says("the old one is put back", 4*time.Minute)
	r.until("the old one is watched", 2*time.Minute, func() bool { l, err := r.look(); return err == nil && l.Journal.Step == "judge" })
	time.Sleep(20 * time.Second)
	r.off()
	r.again()
	r.until("the control service is told", 7*time.Minute, func() bool { return r.toldFailure() != "" })
	r.say("told: %s", r.toldFailure())
	r.settles(old, 3*time.Minute)
	r.offer("")
}

func cutThreeTimes(r *trial) {
	old := r.inside
	r.offering("good")
	for range 3 {
		time.Sleep(20 * time.Second)
		r.off()
		r.again()
	}
	r.until("the control service is told", 7*time.Minute, func() bool { return r.toldFailure() != "" })
	r.say("told: %s", r.toldFailure())
	r.settles(old, 4*time.Minute)
	r.offer("")
}

func offTwoBuilds(r *trial) {
	r.off()
	r.offer("ends") // nobody asks for it
	p := r.offer(r.next())
	r.again()
	r.settles(p, 8*time.Minute)
	r.offer("")
}

func serviceAway(r *trial) {
	old := r.inside
	p := r.offering("good")
	r.service(true)
	r.say("the control service is away")
	r.says("the old one is put back", 5*time.Minute)
	l, err := r.look()
	if err != nil {
		r.t.Fatal(err)
	}
	r.say("PROOF: put back while the service is away: installed %s", r.name(l.Installed))
	r.says("is tried again later", 7*time.Minute)
	if l, err = r.look(); err != nil || l.Installed != old.Build || l.Journal.Tries != 1 || l.Journal.Failed != nil {
		r.t.Fatalf("not at rest with the old one: %+v %v", l, err)
	}
	r.service(false)
	r.say("the control service is back")
	time.Sleep(70 * time.Second) // the agent finds it again
	r.mark()
	r.ask()
	r.says("the new agent works, and is kept", 9*time.Minute)
	r.settles(p, 3*time.Minute)
	if told := r.toldFailure(); told != "" {
		r.t.Errorf("a failure was told: %s", told)
	}
	r.offer("")
}

const fill = `fallocate -l $(($(df --output=avail -B1 / | tail -n 1) - 1000000)) /fill 2>/dev/null; dd if=/dev/zero of=/fill2 bs=4k 2>/dev/null; df / | tail -n 1`

func diskFullBefore(r *trial) {
	old := r.inside
	r.say("a full disk: %s", r.must(fill))
	r.begins("good")
	r.says("is tried again later", 4*time.Minute)
	l, err := r.look()
	if err != nil || l.Installed != old.Build || l.Units != "" {
		r.t.Fatalf("something has changed: %+v %v", l, err)
	}
	r.must("rm -f /fill /fill2")
	r.ask()
	r.settles(r.programs[r.next()], 9*time.Minute)
	r.offer("")
}

func diskFullBack(r *trial) {
	old := r.inside
	r.offering("mute")
	r.say("a full disk during the proof: %s", r.must(fill))
	r.says("the old one is put back", 5*time.Minute)
	r.until("the old one is there", time.Minute, func() bool { l, err := r.look(); return err == nil && l.Installed == old.Build && l.Units == "" })
	r.until("the control service is told", 6*time.Minute, func() bool { return r.toldFailure() != "" })
	r.say("told, with the disk still full: %s", r.toldFailure())
	r.must("rm -f /fill /fill2")
	r.settles(old, 3*time.Minute)
	r.offer("")
}

func downloadCut(r *trial) {
	old := r.inside
	r.mu.Lock()
	r.cutShort = 5 << 20
	r.mu.Unlock()
	p := r.begins("good")
	r.says("could not be downloaded", 4*time.Minute)
	r.settles(old, 3*time.Minute)
	r.mu.Lock()
	r.cutShort = 0
	r.mu.Unlock()
	r.ask()
	r.settles(p, 9*time.Minute)
	r.offer("")
}

func stoppedBefore(r *trial) {
	old := r.inside
	r.must("systemctl stop nodes-agent")
	r.begins("good")
	r.says("somebody has stopped the agent", time.Minute)
	r.offer("")
	r.must("test $(systemctl is-active nodes-agent) = inactive; systemctl start nodes-agent")
	r.settles(old, 3*time.Minute)
}

func stoppedInProof(r *trial) {
	old := r.inside
	r.offering("good")
	time.Sleep(15 * time.Second)
	r.must("systemctl stop nodes-agent")
	r.says("the old program is put back, and stays stopped", time.Minute)
	r.offer("")
	time.Sleep(20 * time.Second)
	l, err := r.look()
	if err != nil || l.Installed != old.Build || l.Units != "" || l.Active["nodes-agent"] != "inactive" || l.Journal.Step != "" {
		r.t.Fatalf("not the old one, stopped: %+v %v", l, err)
	}
	r.must("systemctl start nodes-agent")
	r.settles(old, 3*time.Minute)
}

// soon runs a command of a person, who does not wait for minutes. The rest of the case goes on all the same.
func (r *trial) soon(command string) {
	r.t.Helper()
	since := time.Now()
	r.say("%s: %s", command, r.must(command+" 2>&1"))
	took := time.Since(since)
	r.say("MEASURED: %s took %d s", command, int(took.Seconds()))
	if took > 45*time.Second {
		r.t.Errorf("%s took %s", command, took.Round(time.Second))
	}
}

func disabledInProof(r *trial) {
	old := r.inside
	r.offering("good")
	time.Sleep(15 * time.Second)
	if l, err := r.look(); err == nil {
		r.proof(l.Journal.Step == "proof", "the updater is switched off in the step %q, while %s is installed", l.Journal.Step, r.name(l.Installed))
	}
	r.soon("systemctl disable --now nodes-agent-update")
	r.offer("")
	r.must("systemctl restart nodes-agent") // its start line leaves the updater off
	time.Sleep(15 * time.Second)
	l, err := r.look()
	if err != nil || l.Installed != old.Build || l.Units != "" || l.Active["nodes-agent"] != "active" || l.Active["nodes-agent-update"] != "inactive" {
		r.t.Fatalf("not the old one, with the updater off: %+v %v", l, err)
	}
	r.must("systemctl enable --now nodes-agent-update 2>&1")
	r.settles(old, 3*time.Minute)
}

const everything = `ls -d /run/systemd/transient/nodes-agent* /run/systemd/system/nodes-agent* /usr/local/bin/nodes-agent* /etc/nodes-agent /etc/systemd/system/nodes-agent* /etc/systemd/system/*/nodes-agent* /var/lib/nodes-agent* /var/lib/private/nodes-agent* /run/nodes-agent* 2>/dev/null; systemctl list-units --all --no-legend 'nodes-agent*' | grep -v not-found; ip link show nodes0 2>/dev/null; true`

func uninstallInProof(r *trial) {
	r.offering("good")
	time.Sleep(15 * time.Second)
	r.soon("nodes-agent uninstall")
	r.offer("")
	time.Sleep(10 * time.Second)
	if left := r.must(everything); left != "" {
		r.t.Errorf("left after it: %s", left)
	}
	r.rejoin("/seed/base")
	r.settles(r.programs["base"], 5*time.Minute)
}

// rejoin joins with a program of another version, after an uninstall.
func (r *trial) rejoin(program string) {
	r.t.Helper()
	out, err := r.sh(fmt.Sprintf("umask 077; echo '%s' > /root/token; cp %s /root/joining && /root/joining join --url https://nodes.example.org --token-file /root/token 2>&1", r.e.Token(r.t, "node"), program))
	if err != nil && !strings.Contains(out, "REACHES NO OTHER NODE") {
		r.t.Fatalf("no join: %s", out)
	}
}

// runner runs the script of the runner of qits-system, with a program staged as it does.
func (r *trial) runner(staged string, args ...string) string {
	r.t.Helper()
	out, err := r.runs(staged, args...)
	if err != nil {
		r.t.Fatalf("the runner failed: %v", err)
	}
	return out
}

func (r *trial) runs(staged string, args ...string) (string, error) {
	r.t.Helper()
	if staged != "" {
		r.must("mkdir -p /root/stage/nodes-agent && cp /seed/" + staged + " /root/stage/nodes-agent/nodes-agent")
	}
	out, err := r.sh("QITS_STAGE=/root/stage sh /seed/runner.sh " + strings.Join(args, " ") + " 2>&1")
	r.say("the runner, %s %s: %s", args[0], staged, out)
	return out, err
}

// runnerInstalls is the runner beside an updater that is told to wait: the updater keeps what the runner has installed.
func runnerInstalls(r *trial) {
	name := "base"
	if r.inside.Name == name {
		name = "good"
	}
	p := r.programs[name]
	r.runner(name, "install", p.sum, r.inside.sum)
	r.settles(p, 12*time.Minute)
	r.runner("", "look")
}

// andBack is the first release: the runner brings the agent of this clone to a node that has the one before, and puts that back.
func andBack(name string, times int) func(*trial) {
	return func(r *trial) {
		base, today := r.programs["base"], r.programs[name]
		r.toToday(name)
		if name == "old" {
			r.must("test ! -e /etc/nodes-agent") // nobody there knows that file
		}
		for range times {
			r.runner("base", "install", base.sum, today.sum)
			r.settles(base, 5*time.Minute)
			r.held("the first start by the runner, over " + name)
			r.say("the address: %s", r.must("ls -ld /etc/nodes-agent; ls -l /etc/nodes-agent; cat /etc/nodes-agent/control.json"))
			r.runner("", "restore", base.sum)
			r.until("the agent before works again", 3*time.Minute, func() bool { return r.running(today) })
			r.withoutUpdater(today)
		}
		r.runner("base", "install", base.sum, today.sum)
		r.settles(base, 5*time.Minute)
	}
}

// controlDamaged is the same with a file of the address that cannot be read: there is no updater then, but the network starts, at a start of the machine, too.
func controlDamaged(r *trial) {
	base, old := r.programs["base"], r.programs["old"]
	r.toToday("old")
	r.must("mkdir -m 700 -p /etc/nodes-agent; printf '{\"version\":1,\"ur' > /etc/nodes-agent/control.json; chmod 600 /etc/nodes-agent/control.json")
	_, err := r.runs("base", "install", base.sum, old.sum)
	r.say("the runner ended with %v", err)
	network := func() {
		r.t.Helper()
		since := time.Now()
		r.until("the network of the new agent has contact", 3*time.Minute, func() bool {
			l, err := r.look()
			return err == nil && l.Installed == base.Build && l.Active["nodes-agent"] == "active" && l.Network.Version == base.Version && l.Network.Service == "ok" && l.Network.LastContact.After(since)
		})
		l, _ := r.look()
		r.say("with a damaged file: the network has contact; docker %s, updater %s, left %v", l.Active["nodes-agent-docker"], l.Active["nodes-agent-update"], l.Left)
	}
	r.held("the first start by the runner, with a damaged control.json")
	network()
	r.down()
	r.boot()
	r.held("boot, with a damaged control.json")
	network()
	r.must("rm /etc/nodes-agent/control.json; nodes-agent install 2>&1")
	r.settles(base, 4*time.Minute)
}

// todayBad is a first release that is bad: the runner puts today's agent back. And one whose updater alone is bad: the network runs, and no updater is there.
func todayBad(r *trial) {
	base, today := r.programs["base"], r.programs["today"]
	r.toToday("today")
	if out, err := r.runs("ends", "install", r.programs["ends"].sum, today.sum); err == nil || !strings.Contains(out, "rolled back") {
		r.t.Fatalf("the runner did not put the old one back: %v", err)
	}
	r.until("today's agent works after the bad one", 3*time.Minute, func() bool { return r.running(today) })
	r.withoutUpdater(today)
	p := r.programs["updbad"]
	r.runner("updbad", "install", p.sum, today.sum)
	r.until("the one with the bad updater works", 3*time.Minute, func() bool { return r.running(p) })
	l, err := r.look()
	r.say("with a bad updater: the updater is %q, left %v, %v: %s", l.Active["nodes-agent-update"], l.Left, err, r.must("ls /etc/systemd/system/ | grep nodes-agent; journalctl --no-pager -b -o cat -u nodes-agent | grep 'nodes-agent: ' | tail -n 2"))
	if l.Active["nodes-agent-update"] == "active" {
		r.t.Error("an updater that does not work was installed")
	}
	r.runner("base", "install", base.sum, p.sum)
	r.settles(base, 5*time.Minute)
}

// toToday makes the machine a node with an agent of before, which knows no updater.
func (r *trial) toToday(name string) {
	r.t.Helper()
	r.must("nodes-agent uninstall 2>&1")
	if left := r.must(everything); left != "" {
		r.t.Errorf("left after the uninstall: %s", left)
	}
	r.rejoin("/seed/" + name)
	r.until(name+" works", 3*time.Minute, func() bool { return r.running(r.programs[name]) })
}

func (r *trial) running(p *program) bool {
	l, err := r.look()
	return err == nil && l.Installed == p.Build && l.Network.Version == p.Version && l.Network.Service == "ok" && l.Active["nodes-agent"] == "active" &&
		l.Active["nodes-agent-docker"] == "active" && l.Docker.Version == p.Version
}

func (r *trial) withoutUpdater(today *program) {
	r.t.Helper()
	took := r.until("the updater has taken itself off", 7*time.Minute, func() bool {
		return r.must("ls /etc/systemd/system/nodes-agent-update.service /var/lib/nodes-agent-update/nodes-agent 2>/dev/null; systemctl is-active nodes-agent-update || true") == "inactive"
	})
	r.say("the updater has taken itself off after %d s; left: %s", int(took.Seconds()), r.must("ls -A /var/lib/nodes-agent-update 2>/dev/null; ls /etc/systemd/system | grep update; true"))
	r.until("the agent before works still", time.Minute, func() bool { return r.running(today) })
}
