package engine

import (
	"context"
	"net/http"
)

// Network is one of Docker's.
type Network struct {
	ID              string `json:"Id"`
	Name, Driver    string
	Labels, Options map[string]string
}

// Network reads one by its ID or name.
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

// NetworkSpec is what a network is created with.
type NetworkSpec struct {
	Name string
	// Driver is bridge when it is empty.
	Driver string `json:",omitempty"`
	// Options are the driver's: com.docker.network.bridge.enable_icc=false keeps the containers of a bridge apart.
	Options map[string]string `json:",omitempty"`
	Labels  map[string]string `json:",omitempty"`
}

// CreateNetwork makes one. 409: there is one of that name.
func (c *Client) CreateNetwork(ctx context.Context, spec NetworkSpec) (id string, err error) {
	const op = "create network"
	if err := checkName(op, spec.Name); err != nil {
		return "", err
	}
	if spec.Driver == "" {
		spec.Driver = "bridge"
	}
	var out struct {
		ID string `json:"Id"`
	}
	_, err = c.call(ctx, c.within(callTimeout), request{op: op, method: http.MethodPost, path: "/networks/create", body: spec}, maxInspect, &out)
	return out.ID, err
}
