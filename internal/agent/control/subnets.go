package control

import (
	"fmt"
	"net/netip"
)

// WantedSwarm is the swarm that a node is to make. It is tried once.
type WantedSwarm struct {
	ID string `json:"id"`
	// Subnet is what the networks of the swarm get theirs from, each one with the length NetworkSize.
	Subnet      string `json:"subnet"`
	NetworkSize int    `json:"networkSize"`
}

func (s *WantedSwarm) check() error {
	if !uuidForm.MatchString(s.ID) {
		return fmt.Errorf("the new swarm has the id %.80q", s.ID)
	}
	// 29 is Docker's own limit.
	if p, err := netip.ParsePrefix(s.Subnet); err != nil || !p.Addr().Is4() || p.Masked().String() != s.Subnet || s.NetworkSize <= p.Bits() || s.NetworkSize > 29 {
		return fmt.Errorf("the new swarm has the subnet %.80q, and its networks the size %d", s.Subnet, s.NetworkSize)
	}
	return nil
}

// ReportedSubnets are the ranges of addresses that a node knows. A nil field could not be read, or does not apply.
type ReportedSubnets struct {
	// SwarmState is Docker's LocalNodeState: inactive, pending, active, error or locked.
	SwarmState *string `json:"swarmState"`
	// SwarmRange is only known to a manager.
	SwarmRange *ReportedRange `json:"swarmRange"`
	// Networks are all of Docker's, and empty on a machine without a Docker. LocalNetworks are those that the machine itself is in, only IPv4.
	Networks      []ReportedNetwork      `json:"networks"`
	LocalNetworks []ReportedLocalNetwork `json:"localNetworks"`
	// NewSwarm is the last one that the agent took up.
	NewSwarm *ReportedNewSwarm `json:"newSwarm"`
}

// ReportedRange is what the networks of a swarm get their subnets from.
type ReportedRange struct {
	Subnets     []string `json:"subnets"`
	NetworkSize int      `json:"networkSize"`
}

// ReportedNetwork is one of Docker's.
type ReportedNetwork struct {
	Name    string   `json:"name"`
	Driver  string   `json:"driver"`
	Scope   string   `json:"scope"`   // local or swarm
	Subnets []string `json:"subnets"` // empty for one without, never nil
}

// ReportedLocalNetwork is a network that an interface of the machine is in.
type ReportedLocalNetwork struct {
	Interface string `json:"interface"`
	Subnet    string `json:"subnet"`
}

// What became of a new swarm.
const (
	SwarmRunning = "running"
	SwarmDone    = "done"
	SwarmFailed  = "failed"
)

// ReportedNewSwarm is what became of a WantedSwarm. Problem is for people.
type ReportedNewSwarm struct {
	ID      string  `json:"id"`
	State   string  `json:"state"`
	Problem *string `json:"problem"`
}

// The largest of ReportedSubnets that the service takes; the lengths are in characters.
const (
	MaxNetworks       = 1000
	MaxNetworkSubnets = 32
	MaxLocalNetworks  = 256
	MaxRangeSubnets   = 16
	MaxSwarmProblem   = 1000
)
