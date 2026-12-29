// Package resources measures the machine from Linux itself: memory from /proc/meminfo, the processors from /proc/stat,
// the file systems from /proc/self/mountinfo with statfs, and the load from sysinfo(2) and the pressure files. It needs
// neither Docker nor the control service, and keeps nothing but the samples of the last half minute of the processors and
// the load.
package resources

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// Reader reads one machine. Its zero value reads this one. It is not safe for concurrent use.
type Reader struct {
	// Proc is where proc is mounted; "" is /proc.
	Proc string
	// Statfs is unix.Statfs when nil.
	Statfs func(path string, st *unix.Statfs_t) error
	// Cgroup is where cgroup v2 is mounted; "" is /sys/fs/cgroup.
	Cgroup string
	// Present lists the processors that the kernel found; "" is /sys/devices/system/cpu/present.
	Present string
	// Sysinfo is unix.Sysinfo when nil.
	Sysinfo func(*unix.Sysinfo_t) error
	// Now is time.Now when nil.
	Now func() time.Time

	last    *cpuTimes // the last sample
	cores   int       // of the last sample
	busy    *float64
	samples []loadSample // of the last half minute, the oldest first
}

func (r *Reader) path(name string) string {
	proc := r.Proc
	if proc == "" {
		proc = "/proc"
	}
	return filepath.Join(proc, name)
}

// Memory is MemTotal and MemAvailable of /proc/meminfo, and what is used of it. A kernel without MemAvailable
// (before 3.14) gives MemFree.
func (r *Reader) Memory() (control.Memory, error) {
	raw, err := os.ReadFile(r.path("meminfo"))
	if err != nil {
		return control.Memory{}, err
	}
	return parseMeminfo(raw)
}

func parseMeminfo(raw []byte) (control.Memory, error) {
	values := map[string]int64{}
	for line := range bytes.Lines(raw) {
		name, rest, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			continue
		}
		fields := strings.Fields(string(rest))
		if len(fields) == 0 {
			continue
		}
		n, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || n < 0 {
			continue
		}
		if len(fields) > 1 && fields[1] == "kB" {
			n *= 1024
		}
		values[string(name)] = n
	}
	total, ok := values["MemTotal"]
	if !ok {
		return control.Memory{}, errors.New("meminfo has no MemTotal")
	}
	available, ok := values["MemAvailable"]
	if !ok {
		available = values["MemFree"]
	}
	available = min(available, total)
	return control.Memory{TotalBytes: total, AvailableBytes: available, UsedBytes: total - available}, nil
}

// cpuTimes are the jiffies of the first line of /proc/stat.
type cpuTimes struct{ total, idle uint64 }

// CPU counts the processors and says how busy they were since the last call: nil at the first.
func (r *Reader) CPU() (control.CPU, error) {
	raw, err := os.ReadFile(r.path("stat"))
	if err != nil {
		return control.CPU{}, err
	}
	cores, now, err := parseStat(raw)
	if err != nil {
		return control.CPU{}, err
	}
	if r.last != nil {
		if busy := busyShare(*r.last, now); busy != nil {
			r.busy = busy
		}
	}
	r.last, r.cores = &now, cores
	out := control.CPU{Cores: cores}
	if r.busy != nil {
		busy := *r.busy
		out.BusyPercent = &busy
	}
	return out, nil
}

// busyShare is the busy share between two samples in percent, with one decimal: nil when no time has passed.
func busyShare(before, now cpuTimes) *float64 {
	if now.total <= before.total || now.idle < before.idle {
		return nil
	}
	total, idle := float64(now.total-before.total), float64(min(now.idle-before.idle, now.total-before.total))
	busy := math.Round(1000*(total-idle)/total) / 10
	return &busy
}

// parseStat is the number of cpuN lines and the times of the "cpu" line: user, nice, system, idle, iowait, irq, softirq
// and steal. guest and guest_nice are in user and nice already. Idle is idle and iowait.
func parseStat(raw []byte) (int, cpuTimes, error) {
	cores, times, found := 0, cpuTimes{}, false
	for line := range bytes.Lines(raw) {
		fields := strings.Fields(string(line))
		if len(fields) == 0 || !strings.HasPrefix(fields[0], "cpu") {
			continue
		}
		if fields[0] != "cpu" {
			if _, err := strconv.Atoi(fields[0][3:]); err == nil {
				cores++
			}
			continue
		}
		if len(fields) < 5 {
			return 0, cpuTimes{}, errors.New("stat: the cpu line has fewer than 4 numbers")
		}
		found = true
		for i, f := range fields[1:min(len(fields), 9)] {
			n, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				return 0, cpuTimes{}, fmt.Errorf("stat: %q is no number", f)
			}
			times.total += n
			if i == 3 || i == 4 {
				times.idle += n
			}
		}
	}
	if !found || cores == 0 {
		return 0, cpuTimes{}, errors.New("stat has no cpu lines")
	}
	return cores, times, nil
}

// MaxFileSystems is the most file systems, and the most unmeasurable ones, that the control service takes in one call.
const MaxFileSystems = 64

// Storage are the file systems that are measured, and those that cannot be.
type Storage struct {
	FileSystems []control.FileSystem
	// Hidden are covered by a later mount where this program runs, as systemd's ProtectHome=yes covers /home: statfs
	// would measure the cover.
	Hidden []string
	// Failed could not be measured, by their mount point.
	Failed map[string]error
}

// Unmeasurable are Hidden and Failed together, each once, in order.
func (s Storage) Unmeasurable() []string {
	out := slices.Clone(s.Hidden)
	for p := range s.Failed {
		out = append(out, p)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > MaxFileSystems {
		out = out[:MaxFileSystems]
	}
	return out
}

// Storage measures the writable file systems on block devices, each device once, as df counts them.
func (r *Reader) Storage() (Storage, error) {
	raw, err := os.ReadFile(r.path("self/mountinfo"))
	if err != nil {
		return Storage{}, err
	}
	measure, hidden := choose(parseMountinfo(raw))
	statfs := r.Statfs
	if statfs == nil {
		statfs = unix.Statfs
	}
	out := Storage{FileSystems: []control.FileSystem{}, Hidden: hidden, Failed: map[string]error{}}
	for _, m := range measure {
		var st unix.Statfs_t
		if err := statfs(m.mountPoint, &st); err != nil {
			out.Failed[m.mountPoint] = err
			continue
		}
		out.FileSystems = append(out.FileSystems, sizes(m.mountPoint, &st))
	}
	if len(out.FileSystems) > MaxFileSystems { // the service takes no more; the first are those mounted first
		out.FileSystems = out.FileSystems[:MaxFileSystems]
	}
	if len(out.Hidden) > MaxFileSystems {
		out.Hidden = out.Hidden[:MaxFileSystems]
	}
	return out, nil
}

// sizes are as df counts them: in fragments, of which the blocks that only root may use are not available.
func sizes(mountPoint string, st *unix.Statfs_t) control.FileSystem {
	unit := int64(st.Frsize) // the types differ by architecture
	if unit <= 0 {
		unit = int64(st.Bsize)
	}
	blocks, free, available := int64(st.Blocks), int64(st.Bfree), int64(st.Bavail)
	return control.FileSystem{
		MountPoint: mountPoint, SizeBytes: blocks * unit, UsedBytes: max(blocks-free, 0) * unit, AvailableBytes: max(available, 0) * unit,
	}
}

// mount is a line of mountinfo (proc(5)).
type mount struct {
	device     string // major:minor
	major      int
	mountPoint string
	fsType     string
	source     string
	writable   bool // by the options of the super block: the read-only mounts of systemd's ProtectSystem= are of one mount only
}

func parseMountinfo(raw []byte) []mount {
	var out []mount
	s := bufio.NewScanner(bytes.NewReader(raw))
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		before, after, ok := strings.Cut(s.Text(), " - ")
		fields, super := strings.Fields(before), strings.Fields(after)
		if !ok || len(fields) < 6 || len(super) < 3 {
			continue
		}
		majorText, _, _ := strings.Cut(fields[2], ":")
		major, err := strconv.Atoi(majorText)
		if err != nil {
			continue
		}
		out = append(out, mount{
			device: fields[2], major: major, mountPoint: unescape(fields[4]), fsType: super[0], source: unescape(super[1]),
			writable: slices.Contains(strings.Split(super[2], ","), "rw"),
		})
	}
	return out
}

// unescape undoes the octal escapes of mountinfo: \040 for a space, \011, \012 and \134.
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// skipped are file systems that are never counted, also when a block device is behind them.
var skipped = map[string]bool{"tmpfs": true, "overlay": true, "squashfs": true, "swap": true}

// counted reports whether m is a file system of its own that can fill up: writable, on a block device. A ZFS dataset
// counts too, as df lists it, although its device is a number of the kernel's; but not the layers that Docker or
// containerd keep as datasets of their own.
func (m mount) counted() bool {
	if skipped[m.fsType] || !m.writable {
		return false
	}
	if m.fsType == "zfs" {
		return !strings.HasPrefix(m.mountPoint, "/var/lib/docker/") && !strings.HasPrefix(m.mountPoint, "/var/lib/containerd/")
	}
	return m.major != 0 || strings.HasPrefix(m.source, "/dev/")
}

// choose is the mount to measure of each counted device, by its shortest mount point that no later mount of another
// device covers, and the shortest mount point of each device whose mounts are all covered.
func choose(mounts []mount) (measure []mount, hidden []string) {
	covered := func(i int) bool {
		for _, later := range mounts[i+1:] {
			if later.device != mounts[i].device && later.mountPoint == mounts[i].mountPoint {
				return true
			}
		}
		return false
	}
	type candidate struct {
		mount
		covered bool
	}
	var devices []string
	byDevice := map[string][]candidate{}
	for i, m := range mounts {
		if !m.counted() {
			continue
		}
		if _, ok := byDevice[m.device]; !ok {
			devices = append(devices, m.device)
		}
		byDevice[m.device] = append(byDevice[m.device], candidate{m, covered(i)})
	}
	for _, device := range devices {
		list := byDevice[device]
		slices.SortStableFunc(list, func(a, b candidate) int { return len(a.mountPoint) - len(b.mountPoint) })
		if i := slices.IndexFunc(list, func(c candidate) bool { return !c.covered }); i >= 0 {
			measure = append(measure, list[i].mount)
		} else {
			hidden = append(hidden, list[0].mountPoint)
		}
	}
	return measure, hidden
}
