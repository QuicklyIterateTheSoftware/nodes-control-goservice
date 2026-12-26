package services

import (
	"net/netip"
	"os"
	"slices"
	"strings"
	"syscall"
)

const dockerSocket = "/var/run/docker.sock"

// servers reads the DNS servers of the machine. A local resolver such as that of systemd is of no use to a container, so where only that is in the first file, the servers behind it
// are in another one.
func servers(files ...string) func() []string {
	return func() []string {
		for _, file := range files {
			raw, _ := os.ReadFile(file)
			if found := parseServers(string(raw)); len(found) > 0 {
				return found
			}
		}
		return []string{}
	}
}

// parseServers gives the addresses of a resolv.conf, each once and without the loopback ones.
func parseServers(text string) (out []string) {
	for line := range strings.Lines(text) {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		a, err := netip.ParseAddr(fields[1])
		if err != nil || a.IsLoopback() || a.IsUnspecified() || a.Zone() != "" { // a zone is a number of this machine
			continue
		}
		if s := a.Unmap().String(); !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func groupOf(path string) func() (int, bool) {
	return func() (int, bool) {
		info, err := os.Stat(path)
		if err != nil {
			return 0, false
		}
		owner, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return 0, false
		}
		return int(owner.Gid), true
	}
}
