package usage

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// reading is what the files of a cgroup say at one moment. A nil is a file that cannot be read.
type reading struct {
	at                                             time.Time
	current, anon, file, inUse, peak, limit, cpuMs *int64
	waitCpuMs, waitDiskMs, waitMemoryMs            *int64
	disk                                           *control.DiskUse
	events                                         counters
}

// counters are those of memory.events.
type counters struct {
	Kills     int64 `json:"kills,omitempty"`
	LimitHits int64 `json:"limitHits,omitempty"`
	Out       int64 `json:"out,omitempty"`
}

func (c counters) plus(o counters) counters {
	return counters{c.Kills + o.Kills, c.LimitHits + o.LimitHits, c.Out + o.Out}
}

// readCgroup reads seven small files. false when there is no memory.current: the container has ended, or its cgroup moved.
func readCgroup(dir, sys string, disk bool) (reading, bool) {
	r := reading{current: number(filepath.Join(dir, "memory.current"))}
	if r.current == nil {
		return r, false
	}
	stat := keyed(filepath.Join(dir, "memory.stat"), "anon", "file", "active_file", "inactive_file")
	r.anon, r.file = stat["anon"], stat["file"]
	if active, inactive := stat["active_file"], stat["inactive_file"]; active != nil && inactive != nil {
		held := max(*r.current-*active-*inactive, 0)
		r.inUse = &held
	}
	r.peak, r.limit = number(filepath.Join(dir, "memory.peak")), number(filepath.Join(dir, "memory.max"))
	events := keyed(filepath.Join(dir, "memory.events"), "oom_kill", "max", "oom")
	r.events = counters{Kills: value(events["oom_kill"]), LimitHits: value(events["max"]), Out: value(events["oom"])}
	if usec := keyed(filepath.Join(dir, "cpu.stat"), "usage_usec")["usage_usec"]; usec != nil {
		ms := *usec / 1000
		r.cpuMs = &ms
	}
	if disk {
		if raw, err := os.ReadFile(filepath.Join(dir, "io.stat")); err == nil {
			r.disk = diskUse(string(raw), sys)
		}
	}
	r.waitCpuMs = pressure(filepath.Join(dir, "cpu.pressure"))
	r.waitDiskMs = pressure(filepath.Join(dir, "io.pressure"))
	r.waitMemoryMs = pressure(filepath.Join(dir, "memory.pressure"))
	return r, true
}

// pressure reads the Linux PSI "some" line total= (microseconds) and returns milliseconds, or nil when absent/unreadable.
func pressure(path string) *int64 {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	for line := range strings.Lines(string(raw)) {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "some" {
			continue
		}
		for _, field := range f[1:] {
			if text, ok := strings.CutPrefix(field, "total="); ok {
				if usec, err := strconv.ParseInt(text, 10, 64); err == nil && usec >= 0 {
					ms := usec / 1000
					return &ms
				}
			}
		}
	}
	return nil
}

func value(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// number reads a file with one number. "max" is none.
func number(path string) *int64 {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

// keyed reads the lines "name number" of a file, of these names.
func keyed(path string, names ...string) map[string]*int64 {
	out := make(map[string]*int64, len(names))
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for line := range strings.Lines(string(raw)) {
		name, text, _ := strings.Cut(strings.TrimSpace(line), " ")
		for _, wanted := range names {
			if name == wanted {
				if n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64); err == nil {
					out[name] = &n
				}
			}
		}
	}
	return out
}

// diskUse adds up io.stat over the whole disks, as disks does for the machine: what goes through LVM, dm-crypt or md is counted for that device and once
// more for the disk below it. nil when only such devices are listed: their work reached the disks outside of the cgroup (md with parity).
func diskUse(stat, sys string) *control.DiskUse {
	use, listed, counted := control.DiskUse{}, false, false
	for line := range strings.Lines(stat) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue // a device without a figure
		}
		listed = true
		if !wholeDisk(filepath.Join(sys, "dev", "block", f[0])) {
			continue
		}
		counted = true
		for _, field := range f[1:] {
			key, text, _ := strings.Cut(field, "=")
			n, _ := strconv.ParseInt(text, 10, 64)
			switch key {
			case "rbytes":
				use.ReadBytes += n
			case "wbytes":
				use.WriteBytes += n
			}
		}
	}
	if listed && !counted {
		return nil
	}
	return &use
}

// wholeDisk says whether a block device of /sys is a disk, and not a part of one or something on top of one (loop, dm, md).
func wholeDisk(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "device"))
	return err == nil
}

// countsDisk says whether the kernel counts for a cgroup what is read and written below dir. ZFS does its work in threads of its own, outside of every
// cgroup: io.stat has too little then, which would look like a figure.
func countsDisk(dir string) bool {
	const zfs = 0x2fc12fc1
	for ; ; dir = filepath.Dir(dir) {
		var s unix.Statfs_t
		if err := unix.Statfs(dir, &s); err == nil {
			return s.Type != zfs
		}
		if dir == "/" || dir == "." {
			return false
		}
	}
}

// machine reads the totals of the whole machine. On ZFS its disks are left out as well: the figures would be of the machine below this one.
func (l *Loop) machine(at time.Time) *control.MachineUsage {
	m := &control.MachineUsage{At: at}
	if raw, err := os.ReadFile(filepath.Join(l.o.Proc, "stat")); err == nil {
		if ms, cores := busy(string(raw)); cores > 0 {
			m.CPUMs, m.Cores = &ms, &cores
		}
	}
	mem := kilobytes(filepath.Join(l.o.Proc, "meminfo"))
	if total, free := mem["MemTotal:"], mem["MemAvailable:"]; total != nil && free != nil {
		all, used := *total<<10, max(*total-*free, 0)<<10
		m.MemoryBytes, m.UsedBytes = &all, &used
	}
	if l.disk {
		m.ReadBytes, m.WriteBytes = l.disks()
	}
	m.WaitCPUMs = pressure(filepath.Join(l.o.Proc, "pressure", "cpu"))
	m.WaitDiskMs = pressure(filepath.Join(l.o.Proc, "pressure", "io"))
	m.WaitMemoryMs = pressure(filepath.Join(l.o.Proc, "pressure", "memory"))
	return m
}

func kilobytes(path string) map[string]*int64 {
	out := map[string]*int64{}
	raw, _ := os.ReadFile(path)
	for line := range strings.Lines(string(raw)) {
		if f := strings.Fields(line); len(f) == 3 && f[2] == "kB" {
			if n, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				out[f[0]] = &n
			}
		}
	}
	return out
}

// busy is the time in which processors worked, of /proc/stat, which counts in hundredths of a second. A guest's is in user and nice already.
func busy(stat string) (ms int64, cores int) {
	for line := range strings.Lines(stat) {
		f := strings.Fields(line)
		if len(f) < 9 || !strings.HasPrefix(f[0], "cpu") {
			continue
		}
		if f[0] != "cpu" {
			cores++
			continue
		}
		for i, text := range f[1:9] {
			if i == 3 || i == 4 { // idle, and waiting for a disk
				continue
			}
			n, _ := strconv.ParseInt(text, 10, 64)
			ms += n * 10
		}
	}
	return ms, cores
}

// disks adds up the whole disks: a partition is part of one, and what has no device of its own (loop, dm, md) writes to them.
func (l *Loop) disks() (read, written *int64) {
	raw, err := os.ReadFile(filepath.Join(l.o.Proc, "diskstats"))
	if err != nil {
		return nil, nil
	}
	var r, w int64
	seen := false
	for line := range strings.Lines(string(raw)) {
		f := strings.Fields(line)
		if len(f) < 10 {
			continue
		}
		if !wholeDisk(filepath.Join(l.o.Sys, "block", f[2])) {
			continue
		}
		seen = true
		n, _ := strconv.ParseInt(f[5], 10, 64)
		r += n * 512
		n, _ = strconv.ParseInt(f[9], 10, 64)
		w += n * 512
	}
	if !seen {
		return nil, nil
	}
	return &r, &w
}
