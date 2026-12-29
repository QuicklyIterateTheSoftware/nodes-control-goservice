package mirror

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// noted is what a network of the mirror was made with: one that is gone is made again as it was, so that the addresses stay which containers have in their environment.
type noted struct {
	Subnet  string `json:"subnet"`
	Gateway string `json:"gateway"`
}

// errAddress is that a network has another address than the one that its mirror listens on.
var errAddress = errors.New("nothing is changed. To take the network as it is, remove the container of the mirror; to have the address back, end what is on the network and remove that")

// networks has both networks there whose gateways the mirror listens on, and is those gateways. One that is there stays as it is, whoever made it. The options and names are those of
// the runner of qits-system, which looks for the names alone.
func (l *Loop) networks(ctx context.Context, o objects, main *engine.Container) (g gateways, err error) {
	var bound gateways // where the mirror that is there listens
	if main != nil {
		env, err := l.environment(ctx, main)
		if err != nil {
			return g, err
		}
		bound.main, _ = netip.ParseAddr(env["QITS_MIRROR_NODE_BIND_ADDRESS"])
		bound.images, _ = netip.ParseAddr(env["QITS_MIRROR_NODE_IMAGES_BIND_ADDRESS"])
	}
	now := map[string]noted{}
	var wrong error
	for _, one := range []struct {
		name    string
		options map[string]string
		into    *netip.Addr
		bound   netip.Addr
	}{{o.leases, map[string]string{"com.docker.network.bridge.enable_icc": "false"}, &g.main, bound.main}, {o.build, nil, &g.images, bound.images}} {
		n, err := l.network(ctx, o, one.name, one.options)
		if err != nil {
			return gateways{}, err
		}
		at, ok := n.Gateway()
		if n.Driver != "bridge" || !ok {
			return gateways{}, fmt.Errorf("the network %s is no bridge with an IPv4 gateway, on which the mirror could listen: it is left as it is", one.name)
		}
		*one.into = at
		if one.bound.IsValid() && one.bound != at {
			wrong = errors.Join(wrong, fmt.Errorf("the network %s has the address %s, and the mirror of this node listens on %s, which containers may have: %w", one.name, at, one.bound, errAddress))
		}
		for _, p := range n.Subnets() {
			if p.Contains(at) {
				now[one.name] = noted{Subnet: p.Masked().String(), Gateway: at.String()}
			}
		}
	}
	if wrong != nil {
		return gateways{}, wrong
	}
	if !maps.Equal(l.notes.Networks, now) {
		return g, l.write(func(n *notes) { n.Networks = now })
	}
	return g, nil
}

// network is one of the two, made when Docker says that it is not there.
func (l *Loop) network(ctx context.Context, o objects, name string, options map[string]string) (engine.Network, error) {
	n, err := l.docker.Network(ctx, name)
	if !engine.IsNotFound(err) {
		return n, err
	}
	was := l.notes.Networks[name]
	_, err = l.docker.CreateNetwork(ctx, engine.NetworkSpec{Name: name, Driver: "bridge", Options: options, Labels: map[string]string{labelData: o.base}, Subnet: was.Subnet, Gateway: was.Gateway})
	switch {
	case err == nil:
		l.log.Info("a network of the mirror is made", "network", name, "subnet", cmp.Or(was.Subnet, "chosen by Docker"))
	case !engine.IsConflict(err): // else the runner of qits-system was sooner
		if was.Subnet != "" {
			return n, fmt.Errorf("the network %s is gone and cannot be made again with its subnet %s: %w", name, was.Subnet, err)
		}
		return n, fmt.Errorf("the network %s cannot be made: %w", name, err)
	}
	return l.docker.Network(ctx, name)
}
