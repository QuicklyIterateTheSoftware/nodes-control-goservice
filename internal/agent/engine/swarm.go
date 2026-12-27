package engine

import (
	"context"
	"net/http"
)

// SwarmSpec is a new swarm. There is no field to force one where there is one already: Docker refuses that then, and it must.
type SwarmSpec struct {
	// ListenAddr is an address with a port. AdvertiseAddr is the one that other nodes are told; Docker only chooses it itself on a machine with a single one.
	ListenAddr, AdvertiseAddr string
	// DefaultAddrPool and SubnetSize are those of Info.
	DefaultAddrPool []string
	SubnetSize      int
}

// SwarmInit makes this node the only manager of a new swarm. 503: it is part of one already, also of one that does not work. 400: an address or a pool is none. An error of the network, or one after
// which the swarm did not begin in time, does not say that there is none: Info does.
func (c *Client) SwarmInit(ctx context.Context, spec SwarmSpec) error {
	_, err := c.call(ctx, c.within(initTimeout), request{op: "make a swarm", method: http.MethodPost, path: "/swarm/init", body: spec}, maxInspect, nil)
	return err
}
