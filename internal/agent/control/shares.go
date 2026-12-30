package control

import (
	"encoding/json"
	"net/netip"
	"slices"
	"time"
)

const (
	minShareBits = 16
	maxShareBits = 28
	// maxTrial is the longest one that the service gives.
	maxTrial = time.Hour
	maxUses  = 253
)

// shareable are the private ranges without that of the VPNs, 100.64.0.0/10.
var shareable = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"), netip.MustParsePrefix("192.168.0.0/16")}

// Shareable reports whether a subnet can be one that is shared. The service checks the same: with a fault there, a list could else take
// all of a machine's traffic.
func Shareable(p netip.Prefix) bool {
	return p.IsValid() && p.Addr().Is4() && p == p.Masked() && p.Bits() >= minShareBits && p.Bits() <= maxShareBits &&
		slices.ContainsFunc(shareable, func(in netip.Prefix) bool { return in.Bits() <= p.Bits() && in.Contains(p.Addr()) })
}

const maxUploadMbit = 100_000 // more is no limit, and a mistake

// uploads reads an upload limit. One that cannot be is none: it is no reason to close the network.
func uploads(raw json.RawMessage) UploadLimit {
	var w struct {
		Mbit  int        `json:"mbit"`
		Until *time.Time `json:"until"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &w) != nil || w.Mbit <= 0 || w.Mbit > maxUploadMbit {
		return UploadLimit{}
	}
	l := UploadLimit{Mbit: w.Mbit}
	if w.Until != nil {
		l.Until = *w.Until
	}
	return l
}

// parseRestrictedPorts reads restrictedPorts of an own share. Anything malformed returns false so the caller skips the share fail-closed.
func parseRestrictedPorts(raw json.RawMessage) ([]RestrictedPort, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, true
	}
	var entries []struct {
		Port  int      `json:"port"`
		Nodes []string `json:"nodes"`
	}
	if json.Unmarshal(raw, &entries) != nil {
		return nil, false
	}
	if len(entries) == 0 {
		return nil, true
	}
	out := make([]RestrictedPort, 0, len(entries))
	seen := map[uint16]bool{}
	for _, e := range entries {
		if e.Port < 1 || e.Port > 65535 || seen[uint16(e.Port)] {
			return nil, false
		}
		seen[uint16(e.Port)] = true
		nodes := make([]netip.Addr, 0, len(e.Nodes))
		for _, text := range e.Nodes {
			a, err := netip.ParseAddr(text)
			if err != nil || !a.Is4() {
				return nil, false
			}
			nodes = append(nodes, a)
		}
		out = append(out, RestrictedPort{Port: uint16(e.Port), Nodes: nodes})
	}
	return out, true
}

// share reads the shares and the uses. One that cannot be is left out, and nothing else changes.
func (l *List) share(self wireNode, peers []wireNode) {
	var all []netip.Prefix
	read := func(entries []json.RawMessage) (out []Share) {
		for _, raw := range entries {
			var w struct {
				Network         string          `json:"network"`
				Subnet          string          `json:"subnet"`
				Check           *string         `json:"check"`
				Users           []netip.Addr    `json:"users"`
				RestrictedPorts json.RawMessage `json:"restrictedPorts"`
				Uploads         json.RawMessage `json:"uploadLimit"`
			}
			if json.Unmarshal(raw, &w) != nil {
				continue
			}
			p, err := netip.ParsePrefix(w.Subnet)
			if err != nil || !Shareable(p) || slices.ContainsFunc(all, p.Overlaps) {
				continue
			}
			rp, ok := parseRestrictedPorts(w.RestrictedPorts)
			if !ok {
				continue
			}
			s := Share{Network: w.Network, Subnet: p, Users: w.Users, RestrictedPorts: rp, Uploads: uploads(w.Uploads)}
			if w.Check != nil {
				if at, err := netip.ParseAddrPort(*w.Check); err == nil && p.Contains(at.Addr()) && at.Port() != 0 {
					s.Check = at
				}
			}
			all, out = append(all, p), append(out, s)
		}
		return out
	}
	l.Self.Shares = read(self.Shares)
	shares := map[string][]json.RawMessage{}
	for _, p := range peers {
		shares[p.ID] = p.Shares
	}
	for i := range l.Peers {
		l.Peers[i].Shares = read(shares[l.Peers[i].ID])
	}
	for _, raw := range self.Uses {
		var w struct {
			Subnet  string `json:"subnet"`
			State   string `json:"state"`
			ID      string `json:"id"`
			Seconds int    `json:"seconds"`
		}
		if json.Unmarshal(raw, &w) != nil || w.State != "trial" && w.State != "on" || !idForm.MatchString(w.ID) || len(l.Self.Uses) == maxUses {
			continue
		}
		u := Use{ID: w.ID, On: w.State == "on", Time: time.Duration(w.Seconds) * time.Second}
		if u.Subnet, _ = netip.ParsePrefix(w.Subnet); !slices.Contains(all, u.Subnet) || u.Time <= 0 || u.Time > maxTrial ||
			slices.ContainsFunc(l.Self.Uses, func(o Use) bool { return o.Subnet == u.Subnet || o.ID == u.ID }) {
			continue
		}
		l.Self.Uses = append(l.Self.Uses, u)
	}
}

// SharedNetwork is a network of the swarm that this node shares, for the process that makes its relay.
type SharedNetwork struct {
	Network    string
	Subnet     netip.Prefix
	Ports      []uint16 // at least one (open and restricted merged)
	CheckPorts []uint16 // open-to-all ports when restricted ports also exist; nil probes Ports
	DNS        string   // a service with its port, or ""
}

func sharedNetworks(entries []json.RawMessage) (out []SharedNetwork) {
	for _, raw := range entries {
		var w struct {
			Network         string   `json:"network"`
			Subnet          string   `json:"subnet"`
			Ports           []uint16 `json:"ports"`
			RestrictedPorts []uint16 `json:"restrictedPorts"`
			DNS             *string  `json:"dns"`
		}
		if json.Unmarshal(raw, &w) != nil || !dockerNameForm.MatchString(w.Network) || hostNetwork(w.Network) ||
			len(w.Ports)+len(w.RestrictedPorts) == 0 || slices.Contains(w.Ports, 0) || slices.Contains(w.RestrictedPorts, 0) {
			continue
		}
		var ports, checkPorts []uint16
		if len(w.RestrictedPorts) == 0 {
			ports = w.Ports
		} else {
			ports = make([]uint16, 0, len(w.Ports)+len(w.RestrictedPorts))
			ports = append(ports, w.Ports...)
			ports = append(ports, w.RestrictedPorts...)
			slices.Sort(ports)
			ports = slices.Compact(ports)
			if len(w.Ports) > 0 {
				checkPorts = slices.Clone(w.Ports)
				slices.Sort(checkPorts)
				checkPorts = slices.Compact(checkPorts)
			}
		}
		s := SharedNetwork{Network: w.Network, Ports: ports, CheckPorts: checkPorts}
		if s.Subnet, _ = netip.ParsePrefix(w.Subnet); !Shareable(s.Subnet) {
			continue
		}
		if w.DNS != nil {
			s.DNS = *w.DNS
		}
		out = append(out, s)
	}
	return out
}

// Sharer is the node that shares a subnet, and what it shares; nil when nobody does.
func (l *List) Sharer(subnet netip.Prefix) (*Node, *Share) {
	for i := range l.Self.Shares {
		if l.Self.Shares[i].Subnet == subnet {
			return &l.Self.Node, &l.Self.Shares[i]
		}
	}
	for i := range l.Peers {
		for j := range l.Peers[i].Shares {
			if l.Peers[i].Shares[j].Subnet == subnet {
				return &l.Peers[i].Node, &l.Peers[i].Shares[j]
			}
		}
	}
	return nil, nil
}

// Uses reports whether this node is to use a subnet.
func (l *List) Uses(subnet netip.Prefix) bool {
	return slices.ContainsFunc(l.Self.Uses, func(u Use) bool { return u.Subnet == subnet })
}
