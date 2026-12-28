package control

import "time"

// Report is what an agent says of its machine and of its ways to the peers (section 4.5 of the contract).
type Report struct {
	// AgentVersion is the version that this program was built with: that of a release, or "dev".
	AgentVersion string            `json:"agentVersion"`
	Port         int               `json:"port"`
	WSL2NAT      bool              `json:"wsl2Nat"`
	Addresses    []ReportedAddress `json:"addresses"`
	Paths        []Path            `json:"paths"`
	Tests        []TestResult      `json:"tests,omitempty"`
	Shares       []ReportedShare   `json:"shares,omitempty"`
	Uses         []ReportedUse     `json:"uses,omitempty"`
	Devices      []ReportedDevice  `json:"devices,omitempty"`
	Proxy        *ReportedProxy    `json:"proxy,omitempty"` // nil while it is off
}

// ReportedProxy says why the proxy for the programs of this machine does not serve. Nil: it does.
type ReportedProxy struct {
	Problem *string `json:"problem"`
}

// ReportedDevice says when a device last made a session with this node.
type ReportedDevice struct {
	ID     string    `json:"id"`
	SeenAt time.Time `json:"seenAt"`
}

// The states of a share.
const (
	ShareWaiting = "waiting"
	ShareWorking = "working"
	ShareFailed  = "failed"
)

// ReportedShare is how a network that this node shares does.
type ReportedShare struct {
	Subnet   string  `json:"subnet"`
	State    string  `json:"state"`
	Services int     `json:"services"`
	Check    *string `json:"check"` // a service that was reached
	Problem  *string `json:"problem"`
}

// The states of a use, as section 19.4 of the contract has them.
const (
	UseWaiting   = "waiting"
	UseTesting   = "testing"
	UsePassed    = "passed"
	UseOn        = "on"
	UseWithdrawn = "withdrawn"
	UseFailed    = "failed"
	UseExpired   = "expired"
	UseStopped   = "stopped"
)

// ReportedUse is how this node gets along with a share that it is to use.
type ReportedUse struct {
	Subnet  string  `json:"subnet"`
	ID      string  `json:"id"`
	State   string  `json:"state"`
	Problem *string `json:"problem"`
}

// ReportedAddress is an address of this machine.
type ReportedAddress struct {
	Address   string `json:"address"`
	Interface string `json:"interface"`
	Kind      string `json:"kind"` // lan, public or other
}

// The ways.
const (
	WayDirect  = "direct"
	WayGateway = "gateway"
	WayNone    = "none"
)

// Path is the way to a peer.
type Path struct {
	Peer    string    `json:"peer"`
	Way     string    `json:"way"`
	Gateway string    `json:"gateway,omitempty"`
	Since   time.Time `json:"since"`
	Problem string    `json:"problem,omitempty"`
	SeenAt  string    `json:"seenAt,omitempty"`
}

// TestResult is the last result of a test that the list asked for.
type TestResult struct {
	Peer            string    `json:"peer"`
	Address         string    `json:"address"`
	Port            int       `json:"port"`
	RoundTripMicros int64     `json:"roundTripMicros,omitempty"` // 0 when no answer came
	TestedAt        time.Time `json:"testedAt"`
}

// fitted has only times that the control service takes. A machine without a clock of its own begins at 1970, and
// what it noted then is reported as now, as is what lies ahead after a correction.
func (r Report) fitted(now time.Time) Report {
	fit := func(t time.Time) time.Time {
		if t = t.UTC(); t.Year() < 2000 || t.After(now) {
			t = now.UTC()
		}
		return t.Truncate(time.Second)
	}
	if r.AgentVersion == "" {
		r.AgentVersion = "dev"
	}
	r.Paths, r.Tests = append([]Path{}, r.Paths...), append([]TestResult(nil), r.Tests...)
	for i := range r.Paths {
		r.Paths[i].Since = fit(r.Paths[i].Since)
	}
	r.Devices = append([]ReportedDevice(nil), r.Devices...)
	for i := range r.Devices {
		r.Devices[i].SeenAt = fit(r.Devices[i].SeenAt)
	}
	for i := range r.Tests {
		r.Tests[i].TestedAt = fit(r.Tests[i].TestedAt)
	}
	return r
}
