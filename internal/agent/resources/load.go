package resources

import (
	"bufio"
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

const (
	// loadWindow is over how long the shares of a Load are averaged, and loadSlack how much longer a late sample may make it.
	loadWindow = 30 * time.Second
	loadSlack  = 2500 * time.Millisecond
	// loadShortest is the shortest time that shares are worked out of.
	loadShortest = time.Second
	// loadSamples bounds what is kept, also when somebody samples very often.
	loadSamples = 16
)

// loadSample are counters that only grow, at one moment.
type loadSample struct {
	at      time.Time
	cpu     cpuTimes
	cpuWait stall
	ioWait  stall
}

// stall is a pressure file: for how many microseconds some of the work waited, and all of it at once.
type stall struct {
	some, full *uint64
	of         control.Scope
}

// Load is how loaded the machine is. Call it right after CPU, whose sample it takes: so /proc/stat is read once.
// What cannot be read is nil.
//
// Which file speaks of what, in a container such as an LXC's:
//   - The kernel has one load average, of everything that it runs. sysinfo(2) gives it as it is. /proc/loadavg is not
//     read: lxcfs can put a file over it, and nothing in that says whether it has the container's or the host's number.
//   - /proc/stat is of the host. With cgroup v2, lxcfs only leaves out the processors that the container may not use.
//   - The pressure files of a cgroup are of what runs in it. Those of the root cgroup are of the whole machine.
func (r *Reader) Load() control.Load {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	own := r.scope()
	whole := own // of what the kernel counts for everything that it runs
	if own == control.OfContainer {
		whole = control.OfHost
	}
	out := control.Load{Average: r.average(whole)}
	if r.last == nil {
		return out
	}
	s := loadSample{at: now(), cpu: *r.last, cpuWait: r.stall("cpu", own, whole), ioWait: r.stall("io", own, whole)}
	kept := r.samples[:0]
	for _, old := range r.samples {
		if age := s.at.Sub(old.at); age >= 0 && age <= loadWindow+loadSlack {
			kept = append(kept, old)
		}
	}
	if len(kept) == loadSamples { // keep the oldest, which the average starts from
		kept = kept[:loadSamples-1]
	}
	r.samples = append(kept, s)
	first := r.samples[0]
	elapsed := s.at.Sub(first.at)
	if elapsed < loadShortest {
		return out
	}
	seconds := int(math.Round(elapsed.Seconds()))
	out.Seconds = &seconds
	if percent := busyShare(first.cpu, s.cpu); percent != nil {
		out.Busy = &control.BusyLoad{Percent: *percent, CPUs: r.cores, Of: whole}
	}
	// Both files come from the same place, unless one appeared in between: then the next window has them.
	if s.cpuWait.of == s.ioWait.of && first.cpuWait.of == s.cpuWait.of && first.ioWait.of == s.ioWait.of {
		w := control.WaitingLoad{
			CPUPercent: waitShare(first.cpuWait.some, s.cpuWait.some, elapsed),
			IOPercent:  waitShare(first.ioWait.some, s.ioWait.some, elapsed), AllIOPercent: waitShare(first.ioWait.full, s.ioWait.full, elapsed),
			Of: s.ioWait.of,
		}
		if w.CPUPercent != nil || w.IOPercent != nil || w.AllIOPercent != nil {
			out.Waiting = &w
		}
	}
	return out
}

func (r *Reader) cgroup(name string) string {
	dir := r.Cgroup
	if dir == "" {
		dir = "/sys/fs/cgroup"
	}
	return filepath.Join(dir, name)
}

// scope says whether this is a container, by the topmost cgroup that can be seen: cgroup.events is in every cgroup but
// the real root. Without cgroup v2 it is not known.
func (r *Reader) scope() control.Scope {
	if _, err := os.Stat(r.cgroup("cgroup.controllers")); err != nil {
		return control.OfUnknown
	}
	switch _, err := os.Stat(r.cgroup("cgroup.events")); {
	case err == nil:
		return control.OfContainer
	case os.IsNotExist(err):
		return control.OfMachine
	default:
		return control.OfUnknown
	}
}

// average is the load average of the last minute, and the processors that it is of.
func (r *Reader) average(of control.Scope) *control.AverageLoad {
	sysinfo := r.Sysinfo
	if sysinfo == nil {
		sysinfo = unix.Sysinfo
	}
	var info unix.Sysinfo_t
	if err := sysinfo(&info); err != nil {
		return nil
	}
	out := control.AverageLoad{OneMinute: math.Round(100*float64(info.Loads[0])/(1<<16)) / 100, Of: of}
	n := r.online()
	if n == 0 && of == control.OfMachine {
		n = r.cores
	}
	if n == 0 {
		n = r.present()
	}
	if n > 0 {
		out.CPUs = &n
	}
	return &out
}

// online counts the processors that the kernel runs on, by the head line of /proc/interrupts, which has a column for each.
// lxcfs does not cover that file, as it does /proc/stat and /sys/devices/system/cpu/online. 0 when it cannot be read.
func (r *Reader) online() int {
	f, err := os.Open(r.path("interrupts"))
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	line, err := bufio.NewReader(f).ReadString('\n')
	if err != nil {
		return 0
	}
	n := 0
	for _, field := range strings.Fields(line) {
		if !strings.HasPrefix(field, "CPU") {
			return 0
		}
		n++
	}
	return n
}

// present counts the processors that the kernel found, as "0-3,8-11", also those that are switched off. lxcfs does not
// change that file either. 0 when it cannot be read.
func (r *Reader) present() int {
	path := r.Present
	if path == "" {
		path = "/sys/devices/system/cpu/present"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n := 0
	for part := range strings.SplitSeq(strings.TrimSpace(string(raw)), ",") {
		first, last, ok := strings.Cut(part, "-")
		if !ok {
			last = first
		}
		from, err1 := strconv.Atoi(first)
		to, err2 := strconv.Atoi(last)
		if err1 != nil || err2 != nil || to < from {
			return 0
		}
		n += to - from + 1
	}
	return n
}

// stall reads the pressure of "cpu" or "io", of the own cgroup, or where that has none, of everything.
func (r *Reader) stall(what string, own, whole control.Scope) stall {
	if own != control.OfUnknown {
		if raw, err := os.ReadFile(r.cgroup(what + ".pressure")); err == nil {
			if s := parsePressure(raw); s.some != nil {
				s.of = own
				return s
			}
		}
	}
	raw, err := os.ReadFile(r.path("pressure/" + what))
	if err != nil {
		return stall{of: whole}
	}
	s := parsePressure(raw)
	s.of = whole
	return s
}

// parsePressure reads the totals of "some avg10=0.00 avg60=0.00 avg300=0.00 total=0" and of the same line with "full".
func parsePressure(raw []byte) (out stall) {
	for line := range bytes.Lines(raw) {
		fields := strings.Fields(string(line))
		if len(fields) == 0 {
			continue
		}
		text, ok := strings.CutPrefix(fields[len(fields)-1], "total=")
		n, err := strconv.ParseUint(text, 10, 64)
		if !ok || err != nil {
			continue
		}
		switch fields[0] {
		case "some":
			out.some = &n
		case "full":
			out.full = &n
		}
	}
	return out
}

// waitShare is the share of the time between two totals of microseconds in percent, with one decimal.
func waitShare(before, now *uint64, elapsed time.Duration) *float64 {
	if before == nil || now == nil || *now < *before {
		return nil
	}
	share := min(100, math.Round(1000*float64(*now-*before)/float64(elapsed.Microseconds()))/10)
	return &share
}
