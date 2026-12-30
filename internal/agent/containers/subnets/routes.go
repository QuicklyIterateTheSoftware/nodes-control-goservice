package subnets

import (
	"cmp"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/machine"
)

// oldInterface is the WireGuard interface of qits-node-tunnel, excluded from reported local networks until qits-4989 Phase 3 removes it from all hosts.
const oldInterface = "qits0"

// Flags of a route (include/uapi/linux/route.h).
const (
	routeUp     = 0x1
	routeReject = 0x200
)

var linkLocal = netip.MustParsePrefix("169.254.0.0/16")

// localNetworks reads a /proc/net/route: the unit of this process allows no netlink. A network that the machine is in has a route without a gateway. Those of docker, of this network and of the
// VPN before it are left out: docker are the subnets of Docker's own bridges, whose names can be anything.
func localNetworks(text string, docker map[netip.Prefix]bool) ([]control.ReportedLocalNetwork, error) {
	header, rows, _ := strings.Cut(text, "\n")
	if columns := strings.Fields(header); len(columns) < 8 || columns[0] != "Iface" || columns[1] != "Destination" || columns[2] != "Gateway" || columns[3] != "Flags" || columns[7] != "Mask" {
		return nil, errors.New("the routes of the machine have another form")
	}
	type local struct {
		device string
		subnet netip.Prefix
	}
	var found []local
	for row := range strings.Lines(rows) {
		f := strings.Fields(row)
		if len(f) == 0 {
			continue
		}
		if len(f) < 8 {
			return nil, fmt.Errorf("a route of the machine cannot be understood: %.200q", row)
		}
		to, err1 := number(f[1])
		gateway, err2 := number(f[2])
		mask, err3 := number(f[7])
		flags, err4 := strconv.ParseUint(f[3], 16, 32)
		ones := bits.LeadingZeros32(^mask)
		if errors.Join(err1, err2, err3, err4) != nil || mask<<ones != 0 {
			return nil, fmt.Errorf("a route of the machine cannot be understood: %.200q", row)
		}
		name := f[0]
		if flags&routeUp == 0 || flags&routeReject != 0 || gateway != 0 || mask == 0 || name == "lo" || name == machine.Interface || name == oldInterface || machine.DockerDevice(name) {
			continue
		}
		subnet := netip.PrefixFrom(netip.AddrFrom4([4]byte(binary.BigEndian.AppendUint32(nil, to))), ones).Masked()
		if linkLocal.Overlaps(subnet) && subnet.Bits() >= linkLocal.Bits() || docker[subnet] {
			continue
		}
		found = append(found, local{name, subnet})
	}
	slices.SortFunc(found, func(a, b local) int { return cmp.Or(strings.Compare(a.device, b.device), a.subnet.Compare(b.subnet)) })
	found = slices.Compact(found) // the same one with another metric
	if len(found) > control.MaxLocalNetworks {
		return nil, fmt.Errorf("the machine is in %d networks, which is more than can be reported", len(found))
	}
	out := []control.ReportedLocalNetwork{}
	for _, l := range found {
		out = append(out, control.ReportedLocalNetwork{Interface: l.device, Subnet: l.subnet.String()})
	}
	return out, nil
}

// number reads an address or a mask, which the kernel writes as a number of this machine: all that this agent is built for are little-endian.
func number(text string) (uint32, error) {
	raw, err := hex.DecodeString(text)
	if err != nil || len(raw) != 4 {
		return 0, errors.New("no address")
	}
	return binary.LittleEndian.Uint32(raw), nil
}
