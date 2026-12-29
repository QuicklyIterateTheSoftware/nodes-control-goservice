package engine

import (
	"context"
	"maps"
	"net/http"
	"net/netip"
	"strings"
)

// Network is one of Docker's.
type Network struct {
	ID              string `json:"Id"`
	Name, Driver    string
	Labels, Options map[string]string
	// Scope is local or swarm. The driver of a swarm's network is "" for a moment, until the swarm has set it up.
	Scope string
	// Attachable: containers that are no tasks may use it too. It only means something for a swarm's network.
	Attachable bool
	IPAM       struct {
		Config []struct{ Subnet, Gateway string }
	}
}

// Subnets are those that its addresses are of.
func (n Network) Subnets() (all []netip.Prefix) {
	for _, c := range n.IPAM.Config {
		if p, err := netip.ParsePrefix(c.Subnet); err == nil {
			all = append(all, p)
		}
	}
	return all
}

// Gateway is the first IPv4 address of this machine in the network, false when it names none.
func (n Network) Gateway() (netip.Addr, bool) {
	for _, c := range n.IPAM.Config {
		text, _, _ := strings.Cut(c.Gateway, "/")
		if at, err := netip.ParseAddr(text); err == nil && at.Is4() {
			return at, true
		}
	}
	return netip.Addr{}, false
}

// Network reads one by its ID or name.
//
// Docker leaves out what the swarm did not tell: on a worker, or while the swarm has no leader, a 404 of a swarm's network does not say that it is not there.
func (c *Client) Network(ctx context.Context, name string) (Network, error) {
	const op = "inspect network"
	if err := checkWhole(op, name); err != nil {
		return Network{}, err
	}
	var n Network
	_, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodGet, path: "/networks/" + name}, maxInspect, &n)
	if err == nil && n.ID != name && n.Name != name {
		// Docker also takes the beginning of an ID.
		return Network{}, &Error{Op: op, Status: http.StatusNotFound, Message: "network " + name + " not found"}
	}
	return n, err
}

// Networks lists all.
//
// Docker leaves out what the swarm did not tell, without a word: while a manager's swarm has no leader, its networks are missing.
func (c *Client) Networks(ctx context.Context) ([]Network, error) {
	var list []Network
	_, err := c.call(ctx, c.within(callTimeout), request{op: "list networks", method: http.MethodGet, path: "/networks"}, maxList, &list)
	return list, err
}

// NetworkSpec is what a network is created with.
type NetworkSpec struct {
	Name string
	// Driver is bridge when it is empty.
	Driver string `json:",omitempty"`
	// Options are the driver's: com.docker.network.bridge.enable_icc=false keeps the containers of a bridge apart.
	Options map[string]string `json:",omitempty"`
	Labels  map[string]string `json:",omitempty"`
	// Attachable is for an overlay.
	Attachable bool `json:",omitempty"`
	// Encrypted lets an overlay encrypt what goes between the nodes.
	Encrypted bool `json:"-"`
	// Subnet is like "10.231.0.0/20"; "" lets Docker choose one. Gateway is the address of this machine in it; "" lets Docker choose that.
	Subnet, Gateway string `json:"-"`
}

// RemoveSwarmNetwork removes a network of the swarm, by its whole ID: a local one has another form, and is refused here. Nothing is forced: Docker refuses it while a service or a container that runs
// has it. It does not say a word of a container that is stopped, which cannot start any more then.
func (c *Client) RemoveSwarmNetwork(ctx context.Context, id string) error {
	const op = "remove network"
	if err := checkSwarmID(op, id); err != nil {
		return err
	}
	_, err := c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodDelete, path: "/networks/" + id}, 0, nil)
	return err
}

type networkBody struct {
	NetworkSpec
	IPAM *ipam `json:",omitempty"`
}

type ipam struct{ Config []ipamConfig }

type ipamConfig struct {
	Subnet  string
	Gateway string `json:",omitempty"`
}

func (s NetworkSpec) body() networkBody {
	if s.Driver == "" {
		s.Driver = "bridge"
	}
	if s.Encrypted {
		s.Options = maps.Clone(s.Options)
		if s.Options == nil {
			s.Options = map[string]string{}
		}
		// Its presence counts, not its value.
		s.Options["encrypted"] = ""
	}
	b := networkBody{NetworkSpec: s}
	if s.Subnet != "" {
		b.IPAM = &ipam{Config: []ipamConfig{{Subnet: s.Subnet, Gateway: s.Gateway}}}
	}
	return b
}

// CreateNetwork makes one. 409: there is one of that name. An overlay needs a manager of a swarm (503), which makes it for all nodes.
func (c *Client) CreateNetwork(ctx context.Context, spec NetworkSpec) (id string, err error) {
	const op = "create network"
	if err := checkName(op, spec.Name); err != nil {
		return "", err
	}
	var out struct {
		ID string `json:"Id"`
	}
	_, err = c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodPost, path: "/networks/create", body: spec.body()}, maxInspect, &out)
	return out.ID, err
}
