package enginetest

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

// InitFault is what goes wrong with an init. Its zero value is nothing.
type InitFault struct {
	// Before is called when the request is there, before Docker looks at it: what somebody else does at that moment.
	Before func()
	// Hold keeps an init that was accepted from going on until it is closed; LocalNodeState is pending meanwhile. It goes on then also when nobody waits any more.
	Hold <-chan struct{}
	// Status and Message are the answer of an init that breaks off half way. After it LocalNodeState is State, with Error beside it; "" is inactive.
	Status                int
	Message, State, Error string
	// Lose makes the swarm, and breaks the connection off without an answer. LocalNodeState is State then too, unless that is "".
	Lose bool
}

// FailInit is for the next init that has none yet.
func (e *Engine) FailInit(f InitFault) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.faults = append(e.faults, f)
}

// Inits are the bodies of all requests for a swarm, as they came.
func (e *Engine) Inits() []json.RawMessage {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.inits)
}

// SetSwarmState is for a node whose part in a swarm does not work: pending, error or locked. "" ends that.
func (e *Engine) SetSwarmState(state, message string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.state, e.stateError = state, message
}

// SetPool is the range of the swarm. Without a pool Docker names none, and size 0.
func (e *Engine) SetPool(size int, pools ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cluster.size, e.cluster.pools = size, pools
}

// SetAddresses are those of the machine, like "192.0.2.1 on eth0".
func (e *Engine) SetAddresses(all ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.addresses = all
}

// initSwarm refuses in the order and with the words of daemon/cluster/swarm.go; to one of them the command line adds " - specify one with --advertise-addr". A size that does not fit is a 500 there, a pool that is no prefix a 400.
func (e *Engine) initSwarm(c call) error {
	raw, err := io.ReadAll(c.r.Body)
	if err != nil {
		return err
	}
	e.mu.Lock()
	e.inits = append(e.inits, raw)
	var fault InitFault
	if len(e.faults) > 0 {
		fault, e.faults = e.faults[0], e.faults[1:]
	}
	e.mu.Unlock()
	if fault.Before != nil {
		fault.Before()
	}
	var body struct {
		ListenAddr, AdvertiseAddr string
		DefaultAddrPool           []netip.Prefix
		SubnetSize                uint32
		ForceNewCluster           bool
	}
	c.r.Body = io.NopCloser(bytes.NewReader(raw))
	if err := readBody(c.r, &body); err != nil {
		return err
	}
	if body.ForceNewCluster {
		return refuse(501, "the fake forces no new swarm")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.swarm != "none" || e.state != "" {
		return refuse(503, `This node is already part of a swarm. Use "docker swarm leave" to leave this swarm and join another one.`)
	}
	host, _, err := net.SplitHostPort(body.ListenAddr)
	if err != nil {
		return refuse(400, "could not parse listen address %s", body.ListenAddr)
	}
	if _, err := netip.ParseAddr(host); err != nil {
		return refuse(400, "listen address must be an IP address or network interface (with optional port number)")
	}
	if body.AdvertiseAddr == "" {
		switch len(e.addresses) {
		case 0:
			return refuse(400, "could not find the system's IP address")
		case 1:
		default:
			return refuse(400, "could not choose an IP address to advertise since this system has multiple addresses on different interfaces (%s)", strings.Join(e.addresses[:2], " and "))
		}
	} else if a, err := netip.ParseAddr(body.AdvertiseAddr); err != nil || a.IsUnspecified() {
		return refuse(400, "advertise address must be a non-zero IP address or network interface (with optional port number)")
	}
	size := body.SubnetSize
	if size == 0 {
		size = 24
	}
	if body.DefaultAddrPool != nil && size > 29 {
		return refuse(500, "subnet size is out of range: %d", size)
	}
	pools := []string{}
	for _, p := range body.DefaultAddrPool {
		if size < uint32(p.Bits()) {
			return refuse(500, "invalid CIDR: %q. Subnet size is too small for pool: %d", p, size)
		}
		pools = append(pools, p.String())
	}
	if fault.Hold != nil {
		e.state, e.stateError = "pending", ""
		e.mu.Unlock()
		<-fault.Hold
		e.mu.Lock()
		e.state = ""
	}
	if fault.Status != 0 {
		e.state, e.stateError = fault.State, fault.Error
		return refuse(fault.Status, "%s", fault.Message)
	}
	if len(pools) == 0 {
		pools = []string{"10.0.0.0/8"}
	}
	e.cluster.pools, e.cluster.size = pools, int(size)
	e.swarm = "manager"
	e.swarmNetworks()
	e.kick()
	if fault.Lose {
		e.state = fault.State
		if conn, _, err := http.NewResponseController(c.w).Hijack(); err == nil {
			_ = conn.Close()
		}
		return nil
	}
	answer(c.w, 200, e.local)
	return nil
}
