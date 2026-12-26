package runner

import (
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const kvm = "/dev/kvm"

// daemonStart tells when the Docker daemon started: it writes its pid file then, before it touches a container. Without the
// file it is the start of the machine, and zero without that.
func daemonStart(pid, stat string) func() time.Time {
	boot := bootTime(stat) // once: the kernel computes it from the clock, and it would move with that
	return func() time.Time {
		if info, err := os.Stat(pid); err == nil {
			return info.ModTime().UTC()
		}
		return boot
	}
}

func bootTime(stat string) time.Time {
	raw, _ := os.ReadFile(stat)
	for line := range strings.Lines(string(raw)) {
		if text, ok := strings.CutPrefix(line, "btime "); ok {
			if seconds, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64); err == nil {
				return time.Unix(seconds, 0).UTC()
			}
		}
	}
	return time.Time{}
}

func device(path string) (group int, ok bool) {
	info, err := os.Stat(path)
	if err != nil || info.Mode()&fs.ModeCharDevice == 0 {
		return 0, false
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(owner.Gid), true
}
