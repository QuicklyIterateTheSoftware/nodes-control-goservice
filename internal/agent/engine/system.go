package engine

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
)

// Version is what a Docker says of itself.
type Version struct {
	// Version is that of the program, "29.1.0".
	Version string
	// APIVersion is the newest that it speaks, MinAPIVersion the oldest.
	APIVersion    string `json:"ApiVersion"`
	MinAPIVersion string
	Os            string
	// Arch is as Go names it: "amd64".
	Arch string
}

// Version asks Docker, and settles which version of the API the next calls use. An engine that is too old is an error, and its version
// is given beside it.
func (c *Client) Version(ctx context.Context) (Version, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, c.within(callTimeout), errTimeout)
	defer cancel()
	v, _, err := c.negotiate(ctx)
	return v, err
}

func (c *Client) negotiated(ctx context.Context) (apiVersion, error) {
	c.mu.Lock()
	v := c.version
	c.mu.Unlock()
	if v != (apiVersion{}) {
		return v, nil
	}
	_, v, err := c.negotiate(ctx)
	return v, err
}

func (c *Client) negotiate(ctx context.Context) (Version, apiVersion, error) {
	const op = "ask for the version"
	var v Version
	res, err := c.exchange(ctx, "/version", request{op: op, method: http.MethodGet})
	if err != nil {
		return v, apiVersion{}, err
	}
	defer res.Body.Close()
	if err := c.read(ctx, op, res.Body, maxInspect, &v); err != nil {
		return v, apiVersion{}, err
	}
	use, ok := parseVersion(v.APIVersion)
	if !ok {
		return v, apiVersion{}, &Error{Op: op, Message: "the answer has no version of the API"}
	}
	if use.less(oldest) {
		return v, apiVersion{}, &Error{Op: op, Message: fmt.Sprintf("Docker %s speaks API %s; %s (Docker 25) or later is needed", v.Version, use, oldest)}
	}
	if written.less(use) {
		use = written
	}
	if least, ok := parseVersion(v.MinAPIVersion); ok && use.less(least) {
		return v, apiVersion{}, &Error{Op: op, Message: fmt.Sprintf("Docker %s wants API %s or later; this program speaks %s", v.Version, least, use)}
	}
	c.mu.Lock()
	c.version = use
	c.mu.Unlock()
	return v, use, nil
}

// Info is the state of a Docker and its machine.
type Info struct {
	ID            string
	ServerVersion string
	// Architecture is as uname names it, "x86_64"; that of Version is "amd64".
	Architecture  string
	CgroupVersion string
	// DockerRootDir is where Docker keeps its files, "/var/lib/docker".
	DockerRootDir string
	// LiveRestoreEnabled: containers go on while the daemon restarts.
	LiveRestoreEnabled bool
	// SecurityOptions are like "name=apparmor" and "name=seccomp,profile=builtin".
	SecurityOptions []string
	Swarm           struct {
		// LocalNodeState is inactive, pending, active, error or locked.
		LocalNodeState   string
		ControlAvailable bool
		// NodeID is that of this node in its swarm; "" outside of one.
		NodeID string
		// Managers is how many the swarm has, and Cluster.ID the swarm's id. Only a manager knows them, and only while the swarm has a leader:
		// else they are 0 and "", with ControlAvailable still true and the reason in Error.
		Managers int
		Cluster  struct {
			ID string
			// DefaultAddrPool is what the swarm's networks get their subnets from, and SubnetSize the length of the prefix that each gets. Empty and 0 are Docker's default: see SwarmRange.
			DefaultAddrPool []string
			SubnetSize      int
		}
		Error string
	}
}

// SwarmRange is what the networks of a swarm get their subnets from: each one a part with this length of its prefix.
type SwarmRange struct {
	Pools []netip.Prefix
	Size  int
}

// SwarmRange is that of the swarm that this node is a manager of. It is false where only another node knows it, or nobody at the moment.
func (i Info) SwarmRange() (SwarmRange, bool) {
	if i.SwarmRole() != "manager" || i.Swarm.Cluster.ID == "" {
		return SwarmRange{}, false
	}
	r := SwarmRange{Size: cmp.Or(i.Swarm.Cluster.SubnetSize, 24)}
	for _, text := range i.Swarm.Cluster.DefaultAddrPool {
		p, err := netip.ParsePrefix(text)
		if err != nil {
			return SwarmRange{}, false
		}
		r.Pools = append(r.Pools, p.Masked())
	}
	if len(r.Pools) == 0 {
		r.Pools = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	}
	return r, true
}

// SwarmRole is none, manager or worker. A node whose part in a swarm does not work (pending, error, locked) has none.
func (i Info) SwarmRole() string {
	switch {
	case i.Swarm.LocalNodeState != "active":
		return "none"
	case i.Swarm.ControlAvailable:
		return "manager"
	}
	return "worker"
}

// AppArmor says whether Docker confines containers with it.
func (i Info) AppArmor() bool {
	return slices.ContainsFunc(i.SecurityOptions, func(o string) bool {
		return o == "name=apparmor" || strings.HasPrefix(o, "name=apparmor,")
	})
}

// Info asks for it.
func (c *Client) Info(ctx context.Context) (Info, error) {
	const op = "ask for the state of Docker"
	var info *Info
	if _, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodGet, path: "/info"}, maxInspect, &info); err != nil {
		return Info{}, err
	}
	if info == nil {
		// v29 answers 200 with null when it failed to collect it.
		return Info{}, &Error{Op: op, Message: "the answer is empty"}
	}
	return *info, nil
}
