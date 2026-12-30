// Package wire is what the relay of a shared network, the agent and the agent for containers tell each other.
//
//   - The agent for containers writes a Share for the relay (ShareFile), and reads a Status from it (StatusFile).
//   - The relay and the agent have a socket with one message for each packet. A message that begins with { is no packet but a Status,
//     or Uploads when it is the agent's.
//
// A relay stays while the agent beside it is replaced, and the last one can come back: a change here has to go with the ones before it.
package wire

import (
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Where the relay finds these in its container.
const (
	SocketDir = "/run/agent"
	ShareDir  = "/run/share"
	StatusDir = "/run/status"

	Socket     = "relay.sock"
	ShareFile  = "share.json"
	StatusFile = "status.json"
)

const (
	// MTU is that of the tunnels.
	MTU = 1280
	// Every is how often a relay says how it does, at least.
	Every = 10 * time.Second
	// Silent is when one that has said nothing does not count any more.
	Silent = 45 * time.Second

	// MaxUploads is the longest Uploads in bytes, enough for a full network.
	MaxUploads = 64 << 10
	// MaxStatus is the longest Status in bytes.
	MaxStatus = 1024
	// MaxShare is the longest Share.
	MaxShare = 1 << 20
	// maxProblem is in characters.
	maxProblem = 200
)

// Devices is the network of the phones and WireGuard clients of people. It is none of the nodes'.
var Devices = netip.MustParsePrefix("100.99.0.0/24")

// Share is the network, and what of it is open.
type Share struct {
	Subnet netip.Prefix `json:"subnet"`
	Ports  []uint16     `json:"ports"`
	// CheckPorts are the open-to-all ports to probe for health check; empty probes Ports.
	CheckPorts []uint16 `json:"checkPorts,omitempty"`
	// DNS is the name of a service with its port, or "".
	DNS string `json:"dns"`
	// Services are the addresses of the services in the network.
	Services []netip.Addr `json:"services"`
}

// ParseShare reads one.
func ParseShare(raw []byte) (s Share, err error) {
	if err := json.Unmarshal(raw, &s); err != nil {
		return Share{}, err
	}
	if !s.Subnet.IsValid() || !s.Subnet.Addr().Is4() || s.Subnet != s.Subnet.Masked() || len(s.Ports) == 0 {
		return Share{}, errors.New("no subnet, or no ports")
	}
	if slices.ContainsFunc(s.Services, func(a netip.Addr) bool { return !s.Subnet.Contains(a) }) {
		return Share{}, errors.New("a service outside of the subnet")
	}
	return s, nil
}

// Status is how a relay does.
type Status struct {
	// Services is how many it may reach.
	Services int `json:"services"`
	// Check is one that a connection through the relay has just reached, not valid for none.
	Check netip.AddrPort `json:"check"`
	// Connected: the agent takes its packets.
	Connected bool `json:"connected"`
	// Worked is when both were so.
	Worked  time.Time `json:"worked,omitzero"`
	Problem string    `json:"problem"`
}

// Text is the Status as a message or a file.
func (s Status) Text() []byte {
	s.Problem = plain(s.Problem)
	raw, _ := json.Marshal(s)
	return raw
}

// IsStatus says whether a message is one. A packet begins with its version, 4 or 6.
func IsStatus(message []byte) bool { return len(message) > 0 && message[0] == '{' }

// ParseStatus reads one. Whoever is in the relay's place wrote it: nothing in it is believed that does not fit.
func ParseStatus(raw []byte) (s Status, err error) {
	if len(raw) > MaxStatus {
		return Status{}, errors.New("too long")
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return Status{}, err
	}
	s.Services, s.Problem = min(max(s.Services, 0), 1<<16), plain(s.Problem)
	return s, nil
}

func plain(text string) string {
	text = strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, text)
	if all := []rune(text); len(all) > maxProblem {
		return string(all[:maxProblem-1]) + "…"
	}
	return text
}

// Uploads is what the agent tells a relay when its share has an upload limit (nodes-47). Only the agent sees where the packets of a node
// or a device come from. It is not in the Share: that file makes a container, and a relay from before this passes the message by.
type Uploads struct {
	// Mbit is what the nodes and devices behind one internet address may send together, 0 for no limit.
	Mbit int `json:"mbit"`
	// Until is when that ends by itself; zero is not.
	Until time.Time `json:"until,omitzero"`
	// Nodes are those that the agent hears itself, and the Devices with a session.
	Nodes []UploadNode `json:"nodes"`
}

// UploadNode is a node or a device, its address in the tunnel and the one its packets come from.
type UploadNode struct {
	Name string     `json:"name"`
	Addr netip.Addr `json:"addr"`
	At   netip.Addr `json:"at"`
}

// Text is the message. Without the names when it would be too long.
func (u Uploads) Text() []byte {
	raw, _ := json.Marshal(u)
	if len(raw) > MaxUploads {
		u.Nodes = slices.Clone(u.Nodes)
		for i := range u.Nodes {
			u.Nodes[i].Name = ""
		}
		raw, _ = json.Marshal(u)
	}
	return raw
}

// ParseUploads reads one.
func ParseUploads(raw []byte) (u Uploads, err error) {
	if err := json.Unmarshal(raw, &u); err != nil {
		return Uploads{}, err
	}
	if u.Mbit < 0 {
		return Uploads{}, errors.New("a limit below 0")
	}
	return u, nil
}
