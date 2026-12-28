package testkit

import (
	"context"
	"fmt"
	"slices"
	"sync"
)

// MirrorVersion is the release of the mirror that the service has.
const MirrorVersion = "2026.1228.125425"

// MirrorSecret is the secret of every client that MirrorClients makes.
const MirrorSecret = "the secret of a mirror" //nolint:gosec // of nothing

// MirrorClients is qits-idp for the clients of the mirrors.
type MirrorClients struct {
	mu   sync.Mutex
	made int
	live []string
	err  error
}

func (c *MirrorClients) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.made, c.live, c.err = 0, nil, nil
}

// Fail has every call fail; nil ends that.
func (c *MirrorClients) Fail(err error) { c.mu.Lock(); defer c.mu.Unlock(); c.err = err }

// Live are the clients that have not ended.
func (c *MirrorClients) Live() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.live)
}

// Commission is of nodes.MirrorClients.
func (c *MirrorClients) Commission(context.Context, string) (id, secret string, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return "", "", c.err
	}
	c.made++
	id = fmt.Sprint("dyn-node-mirror-", c.made)
	c.live = append(c.live, id)
	return id, MirrorSecret, nil
}

// Decommission is of nodes.MirrorClients.
func (c *MirrorClients) Decommission(_ context.Context, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.live = slices.DeleteFunc(c.live, func(one string) bool { return c.err == nil && one == id })
	return c.err
}
