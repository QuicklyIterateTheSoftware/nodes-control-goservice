// Package machine is what the agent reads of the machine it runs on, and the one thing that it changes there: its
// tunnel device.
package machine

import (
	"bufio"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// maxAddresses is how many a report may have.
const maxAddresses = 32

var (
	// docker's bridges and the ends of its containers' cables. Every machine has the same addresses there.
	docker = regexp.MustCompile(`^(docker[0-9]+|docker_gwbridge|br-[0-9a-f]{12}|veth.*)$`)
	shared = netip.MustParsePrefix("100.64.0.0/10")
)

// Kinds of network interfaces (include/uapi/linux/if_arp.h) that are tunnels.
var tunnels = map[int]bool{65534: true /* TUN, WireGuard */, 768: true, 769: true, 776: true, 778: true, 823: true}

// Temporary and unfinished IPv6 addresses (include/uapi/linux/if_addr.h).
const unwanted = 0x01 | 0x08 | 0x20 | 0x40

// Addresses are those at which others may reach this machine.
func Addresses(network netip.Prefix) []control.ReportedAddress {
	var found []candidate
	interfaces, _ := net.Interfaces()
	flags := ipv6Flags("/proc/net/if_inet6")
	for _, i := range interfaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		kind, _ := strconv.Atoi(read("/sys/class/net/" + i.Name + "/type"))
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if p, err := netip.ParsePrefix(a.String()); err == nil {
				found = append(found, candidate{i.Name, kind, p.Addr().Unmap(), flags[p.Addr()]})
			}
		}
	}
	return pick(found, network)
}

type candidate struct {
	name  string
	kind  int
	addr  netip.Addr
	flags int
}

func pick(found []candidate, network netip.Prefix) []control.ReportedAddress {
	out := []control.ReportedAddress{}
	seen := map[netip.Addr]bool{}
	for _, c := range found {
		if docker.MatchString(c.name) || tunnels[c.kind] || c.flags&unwanted != 0 || !c.addr.IsGlobalUnicast() || network.Contains(c.addr) || seen[c.addr] {
			continue
		}
		seen[c.addr] = true
		kind := "public"
		if c.addr.IsPrivate() {
			kind = "lan"
		} else if shared.Contains(c.addr) {
			kind = "other"
		}
		out = append(out, control.ReportedAddress{Address: c.addr.String(), Interface: c.name, Kind: kind})
	}
	slices.SortFunc(out, func(a, b control.ReportedAddress) int {
		return strings.Compare(a.Interface+" "+a.Address, b.Interface+" "+b.Address)
	})
	return out[:min(len(out), maxAddresses)]
}

func ipv6Flags(file string) map[netip.Addr]int {
	out := map[netip.Addr]int{}
	s := bufio.NewScanner(strings.NewReader(read(file)))
	for s.Scan() {
		f := strings.Fields(s.Text())
		if len(f) != 6 || len(f[0]) != 32 {
			continue
		}
		text := f[0]
		for i := 28; i > 0; i -= 4 {
			text = text[:i] + ":" + text[i:]
		}
		a, err := netip.ParseAddr(text)
		n, bad := strconv.ParseInt(f[4], 16, 32)
		if err == nil && bad == nil {
			out[a] = int(n)
		}
	}
	return out
}

// DockerDevice reports whether an interface is one of Docker's, by its name.
func DockerDevice(name string) bool { return docker.MatchString(name) }

func read(file string) string {
	raw, _ := os.ReadFile(file)
	return strings.TrimSpace(string(raw))
}

// WSL2NAT reports whether this is a WSL2 in its default mode, whose addresses only its own Windows can reach. In
// the mirrored mode there is an interface loopback0.
func WSL2NAT() bool {
	_, err := os.Stat("/sys/class/net/loopback0")
	return wsl2(read("/proc/sys/kernel/osrelease")) && err != nil
}

func wsl2(osrelease string) bool { return strings.Contains(strings.ToLower(osrelease), "microsoft") }

// MemoryLimit is the limit of the cgroup that this process is in, 0 for none.
func MemoryLimit() int64 { return memoryLimit("/sys/fs/cgroup", read("/proc/self/cgroup")) }

func memoryLimit(root, own string) int64 {
	least := int64(0)
	for line := range strings.Lines(own) {
		_, dir, ok := strings.Cut(strings.TrimSpace(line), "0::")
		if !ok {
			continue
		}
		for ; ; dir = filepath.Dir(dir) { // a limit further up holds, too
			if n, err := strconv.ParseInt(read(filepath.Join(root, dir, "memory.max")), 10, 64); err == nil && n > 0 && (least == 0 || n < least) {
				least = n
			}
			if len(dir) <= 1 {
				break
			}
		}
	}
	if n, err := strconv.ParseInt(read(filepath.Join(root, "memory", "memory.limit_in_bytes")), 10, 64); err == nil && least == 0 && n > 0 && n < math.MaxInt64/2 {
		least = n // cgroup v1, which writes a huge number for none
	}
	return least
}
