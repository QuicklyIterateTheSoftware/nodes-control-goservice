package engine

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// DaemonStart tells when the Docker daemon that runs now started, and with that whether it is still the same one: zero when that is
// not known.
func DaemonStart() func() time.Time { return daemonStart("/run/docker.pid", "/proc/stat") }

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
