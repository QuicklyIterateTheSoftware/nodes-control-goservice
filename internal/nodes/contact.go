package nodes

import (
	"context"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// Which nodes are lost, and back (nodes-144, docs/contract.md section 11.2).

const (
	// lostAfter is how long no process of a node's agent has to call before the node is lost. Each call waits up to 50 s, and an agent that cannot reach
	// this service tries at least once a minute.
	lostAfter = 5 * time.Minute
	// deaf is how long nobody at all has to call, or this loop not to run, before the fault is on this side.
	deaf = 2 * time.Minute
)

// listening is since when this task could have heard of every node. Before that a silence says nothing: the service was down, or its database, or the
// way to it, or its machine slept.
type listening struct {
	since, last time.Time
	alone       bool // nobody calls
}

// hear notes a look at a time, with the last call of any node. It is by the clock on the wall, as the calls are.
func (l *listening) hear(now, newest time.Time) {
	if l.last.IsZero() || now.Before(l.last) || now.Sub(l.last) >= deaf {
		l.since = now
	}
	if l.alone = now.Sub(newest) >= deaf; l.alone {
		l.since = now
	}
	l.last = now
}

// WatchContacts finds out which nodes are lost and which are back, and tells it. A node that is alone in the network is never lost: that nobody calls is taken
// for a fault of this side.
func (n *Nodes) WatchContacts(ctx context.Context) error {
	q := store.New(n.Pool)
	all, err := q.ListContacts(ctx)
	if err != nil {
		return err
	}
	now := n.now().UTC().Round(0)
	var newest time.Time
	for _, c := range all {
		if at := lastOf(c); at != nil && at.After(newest) {
			newest = *at
		}
	}
	was := n.heard.alone
	if n.heard.hear(now, newest); n.heard.alone && !was && len(all) > 0 {
		n.Log.WarnContext(ctx, "no agent of any node calls, so no node counts as lost", "since", newest)
	}
	var lost, back []store.ListContactsRow
	for _, c := range all {
		at := lastOf(c)
		switch {
		case at == nil:
		case c.LostSince != nil:
			if at.After(*c.LostSince) && now.Sub(*at) < lostAfter {
				back = append(back, c)
			}
		case now.Sub(*at) >= lostAfter && now.Sub(n.heard.since) >= lostAfter:
			lost = append(lost, c)
		}
	}
	if len(lost) > 0 {
		if lost, err = n.notUpdating(ctx, q, lost, now); err != nil {
			return err
		}
	}
	if len(lost)+len(back) == 0 {
		return q.ForgetHappenings(ctx, now.Add(-happeningsFor))
	}
	return n.tellContacts(ctx, lost, back, now)
}

func lastOf(c store.ListContactsRow) *time.Time {
	if c.LastContactAt == nil || c.LastCallAt != nil && c.LastCallAt.After(*c.LastContactAt) {
		return c.LastCallAt
	}
	return c.LastContactAt
}

// notUpdating leaves out the nodes that were told to install an agent and may still be at it.
func (n *Nodes) notUpdating(ctx context.Context, q *store.Queries, of []store.ListContactsRow, now time.Time) (out []store.ListContactsRow, _ error) {
	rows, err := q.ListAgentUpdates(ctx)
	if err != nil {
		return nil, err
	}
	at := map[string]bool{}
	for _, row := range rows {
		at[row.NodeID] = row.OfferedAt != nil && now.Sub(*row.OfferedAt) < stalled
	}
	for _, c := range of {
		if !at[c.ID] {
			out = append(out, c)
		}
	}
	return out, nil
}

// tellContacts writes the news, each once: another task may have been faster.
func (n *Nodes) tellContacts(ctx context.Context, lost, back []store.ListContactsRow, now time.Time) error {
	dbtx, err := n.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer dbtx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // after a commit there is nothing to roll back
	q := store.New(dbtx)
	windows, err := readWindows(ctx, q)
	if err != nil {
		return err
	}
	for _, c := range lost {
		at := *lastOf(c)
		if news, err := q.PutNodeLost(ctx, store.PutNodeLostParams{NodeID: c.ID, Since: at}); err != nil {
			return err
		} else if news == 0 {
			continue
		}
		if err := n.happens(ctx, q, NodeLost, c.ID, now, nodeLost{nodeNamed{c.ID, c.TargetName}, at, windows[c.ID].at(now).heldNow()},
			"%s has not called since %s", c.TargetName, at.UTC().Format(time.RFC3339)); err != nil {
			return err
		}
	}
	for _, c := range back {
		if news, err := q.DeleteNodeLost(ctx, c.ID); err != nil {
			return err
		} else if news == 0 {
			continue
		}
		at := *lastOf(c)
		if err := n.happens(ctx, q, NodeBack, c.ID, now, nodeBack{nodeNamed{c.ID, c.TargetName}, *c.LostSince, at, windows[c.ID].at(now).heldNow()},
			"%s calls again", c.TargetName); err != nil {
			return err
		}
	}
	if err := dbtx.Commit(ctx); err != nil {
		return err
	}
	n.tellHappened(ctx)
	return nil
}

// KeepWatchingContacts does WatchContacts every so often, until ctx ends.
func (n *Nodes) KeepWatchingContacts(ctx context.Context, every time.Duration) {
	failing := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		err := n.WatchContacts(ctx)
		if err != nil && !failing && ctx.Err() == nil {
			n.Log.WarnContext(ctx, "it cannot be told now which nodes are lost, and is tried again", "error", err)
		}
		failing = err != nil
	}
}
