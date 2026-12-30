package nodes

import (
	"context"
	"net/http"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/store"
	"qits.wohlben.eu/qits-integrations-golib/live"
)

// liveNodes is the kind of the frames of GET /nodes/api/live?of=nodes.
const liveNodes = "nodes"

// changesStream tells the open streams of GET /nodes/api/live?of=nodes which nodes changed (nodes-104). It has a hub of its own,
// so that a page that shows the nodes causes no read of the containers and the services.
//
// Two tasks run at once during a deployment, and what one tells reaches only its own streams. So each look compares
// network.told_at with the last telling that the streams of this task know of.
type changesStream struct {
	n   *Nodes
	hub *live.Hub

	mu    sync.Mutex
	known *time.Time // told_at, as the open streams know it. It is compared without an order: the clocks of two tasks can differ

	opening sync.Mutex // held while a stream reads its state
	ready   int        // the streams that have read it
}

func newChangesStream(ctx context.Context, n *Nodes) *changesStream {
	c := &changesStream{n: n}
	c.hub = live.NewHub(ctx, live.Options{Log: n.Log, Look: func(ctx context.Context, _ time.Time) error { return c.look(ctx) }})
	return c
}

// telling is what is told after a commit. It is empty when nothing is due.
type telling struct {
	changes []Changes
	was, at *time.Time // told_at before and after it
}

// tellOut tells it, after the commit.
func (n *Nodes) tellOut(ctx context.Context, t telling) {
	if len(t.changes) == 0 {
		return
	}
	if l := n.live.Load(); l != nil {
		l.changes.tell(t)
	}
	if n.Changed != nil {
		n.Changed(ctx, t.changes)
	}
}

func (c *changesStream) tell(t telling) {
	ids := make([]string, 0, len(t.changes))
	for _, one := range t.changes {
		ids = append(ids, one.Node)
	}
	c.hub.Touch(liveNodes, nil, ids...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if sameTime(c.known, t.was) {
		c.known = t.at
	} // else the other task told something in between, which the next look sees
}

// look names every node when the other task has told something. Which nodes that was is not kept.
func (c *changesStream) look(ctx context.Context) error {
	before := c.last()
	var told *time.Time
	var ids []string
	err := c.n.read(ctx, func(q *store.Queries) error {
		network, err := q.GetNetwork(ctx)
		if err != nil || sameTime(network.ToldAt, before) {
			told = before
			return err
		}
		told = network.ToldAt
		all, err := q.ListNodes(ctx)
		for _, node := range all {
			ids = append(ids, node.ID)
		}
		return err
	})
	if err != nil {
		return err
	}
	if !sameTime(told, before) && c.learn(before, told) {
		c.hub.Touch(liveNodes, nil, ids...)
	}
	return nil
}

// open is the state of a new stream: there are no rows. The first one after a time without any starts from now, as nobody has
// missed anything.
func (c *changesStream) open(ctx context.Context) error {
	c.opening.Lock()
	defer c.opening.Unlock()
	before := c.last()
	network, err := store.New(c.n.Pool).GetNetwork(ctx)
	if err != nil {
		return err
	}
	if c.ready == 0 {
		c.learn(before, network.ToldAt)
	}
	c.ready++
	return nil
}

func (c *changesStream) closed() {
	c.opening.Lock()
	defer c.opening.Unlock()
	c.ready--
}

func (c *changesStream) last() *time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.known
}

// learn takes over what was read, unless something was told during the read: then the next look compares again.
func (c *changesStream) learn(before, told *time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !sameTime(c.known, before) {
		return false
	}
	c.known = told
	return true
}

// ServeChanges answers r with "ready", and then with the ids of the nodes that change, until the caller leaves or until, the
// expiry of its token. An error means that nothing is written yet.
func (n *Nodes) ServeChanges(w http.ResponseWriter, r *http.Request, until time.Time) error {
	l := n.live.Load()
	if l == nil {
		return live.ErrClosed
	}
	opened := false
	defer func() {
		if opened {
			l.changes.closed()
		}
	}()
	return l.changes.hub.Serve(w, r, live.Subscription{
		Until: until,
		Sees:  func(live.Frame) bool { return true },
		State: func(ctx context.Context) ([]live.Frame, error) {
			ctx, cancel := context.WithTimeout(ctx, liveReadTimeout)
			defer cancel()
			err := l.changes.open(ctx)
			opened = err == nil
			return nil, err
		},
	})
}
