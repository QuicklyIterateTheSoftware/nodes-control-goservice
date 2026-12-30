package nodes

import (
	"context"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// change is what is new about a node, for whoever shows it. The names are in the table untold and go nowhere else.
type change string

const (
	changeName        change = "name" // the target is new or has another name, or the node has
	changeInvitation  change = "invitation"
	changeJoined      change = "joined"
	changeRemoved     change = "removed"
	changeDeleted     change = "deleted"
	changeSettings    change = "settings"
	changeReport      change = "report"
	changePaths       change = "paths"
	changeConnections change = "direct-connections"
	changeSuggestions change = "suggestions"
	changeMaintenance change = "maintenance"
)

// Changes are what is new about one node.
type Changes struct {
	Node string
	What []string
}

// The whole network is told of at most once within hurryEvery, and of what only agents reported at most once
// within reportEvery. What happens in between is told together at its end.
const (
	hurryEvery  = 5 * time.Second
	reportEvery = time.Minute
)

// tell notes a change of nodes, which the live stream says once this write is done and the last telling is old enough.
func (t *tx) tell(ctx context.Context, what change, nodes ...string) error {
	for _, id := range nodes {
		if err := t.PutUntold(ctx, store.PutUntoldParams{NodeID: id, Change: string(what), Hurry: !t.reported}); err != nil {
			return err
		}
	}
	return nil
}

// due reports whether something is to be told now.
func (n *Nodes) due(ctx context.Context, q *store.Queries, network store.Network) (bool, error) {
	count, err := q.CountUntold(ctx)
	if err != nil || count.Untold == 0 || network.ToldAt == nil {
		return count.Untold > 0, err
	}
	every := reportEvery
	if count.Hurried > 0 {
		every = hurryEvery
	}
	since := n.now().Sub(*network.ToldAt)
	return since >= every || since < 0, nil // the clock was set back
}

// takeUntold is what to tell after this write, by node.
func (n *Nodes) takeUntold(ctx context.Context, q *store.Queries, network store.Network) (telling, error) {
	if due, err := n.due(ctx, q, network); err != nil || !due {
		return telling{}, err
	}
	rows, err := q.TakeUntold(ctx)
	if err != nil {
		return telling{}, err
	}
	slices.SortFunc(rows, func(a, b store.TakeUntoldRow) int {
		return strings.Compare(a.NodeID+a.Change, b.NodeID+b.Change)
	})
	var out []Changes
	for _, row := range rows {
		if last := len(out) - 1; last < 0 || out[last].Node != row.NodeID {
			out = append(out, Changes{Node: row.NodeID})
		}
		last := &out[len(out)-1]
		last.What = append(last.What, row.Change)
	}
	at := n.now().Truncate(time.Microsecond) // as the database keeps it
	return telling{changes: out, was: network.ToldAt, at: &at}, q.SetToldAt(ctx, at)
}

// TellRest tells what had to wait, if its time has come.
func (n *Nodes) TellRest(ctx context.Context) error {
	q := store.New(n.Pool)
	network, err := q.GetNetwork(ctx)
	if err != nil {
		return err
	}
	if due, err := n.due(ctx, q, network); err != nil || !due {
		return err
	}
	dbtx, err := n.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer dbtx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // after a commit there is nothing to roll back
	q = store.New(dbtx)
	if network, err = q.LockNetwork(ctx); err != nil { // another task may have told it meanwhile
		return err
	}
	changed, err := n.takeUntold(ctx, q, network)
	if err != nil {
		return err
	}
	if err := dbtx.Commit(ctx); err != nil {
		return err
	}
	n.tellOut(ctx, changed)
	return nil
}

// KeepTelling does TellRest, TellRemovals and TellHappenings every so often, until ctx ends.
func (n *Nodes) KeepTelling(ctx context.Context, every time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		if err := n.TellRest(ctx); err != nil && ctx.Err() == nil {
			n.Log.WarnContext(ctx, "the changes cannot be told now", "error", err)
		}
		if err := n.TellRemovals(ctx); err != nil && ctx.Err() == nil {
			n.Log.WarnContext(ctx, "the removal of a device cannot be told now", "error", err)
		}
		if err := n.TellHappenings(ctx); err != nil && ctx.Err() == nil {
			n.Log.WarnContext(ctx, "what happened to a node cannot be told now", "error", err)
		}
	}
}
