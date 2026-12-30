package nodes

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	maxFound       = 1000
	maxRemovals    = 200
	maxCleanupName = 512
	// removalsFor is how long the removals of the agents are kept.
	removalsFor = 30 * 24 * time.Hour
	// aheadMost is how far the clock of a machine may be ahead. A removal of a later time was noted while that clock was wrong.
	aheadMost = 5 * time.Minute
)

// DefaultUnusedImagesFor is how long something has to be unused before it is due.
const DefaultUnusedImagesFor = 24 * time.Hour

func (n *Nodes) unusedForSeconds() int64 {
	if n.UnusedImagesFor == 0 {
		return int64(DefaultUnusedImagesFor / time.Second)
	}
	return int64(n.UnusedImagesFor / time.Second)
}

func (n *Nodes) removalsSince() time.Time { return n.now().Add(-removalsFor) }

// wantedCleanup is the same for every node, but for the networks of a swarm that it acts for. It has no revision: a change of the settings changes only the tag of the list.
func (n *Nodes) wantedCleanup() apigen.WantedCleanup {
	registry := "registry.qits." + n.Domain + "/"
	return apigen.WantedCleanup{Remove: n.RemoveUnused, UnusedForSeconds: n.unusedForSeconds(), ImagePrefixes: []string{registry + "qits/"}, RegistryPrefix: registry, Networks: nil}
}

func negative(n *int64) bool { return n != nil && *n < 0 }

// cleanCleanup checks what a report says of the unused things, as cleanReport does with the rest.
func cleanCleanup(c *apigen.ReportedCleanup) error {
	if c == nil {
		return nil
	}
	if len(c.Found) > maxFound || len(c.Removals) > maxRemovals {
		return Invalid("more than %d found or %d removals in cleanup", maxFound, maxRemovals)
	}
	c.LookedAt, c.Found, c.Removals = moment(c.LookedAt), list(c.Found), list(c.Removals)
	if o := c.Others; o != nil && min(o.Mirrored.Count, o.Mirrored.SizeBytes, o.Foreign.Count, o.Foreign.SizeBytes) < 0 {
		return Invalid("others of cleanup has a negative number")
	}
	type key struct {
		kind apigen.CleanupKind
		id   string
	}
	things := map[key]bool{}
	for i := range c.Found {
		f := &c.Found[i]
		f.ID, f.Name = shortened(f.ID, 128), shortened(f.Name, maxCleanupName)
		at := key{f.Kind, f.ID}
		switch {
		case f.Kind.IsZero() || f.State.IsZero() || f.ID == "":
			return Invalid("a found thing of cleanup lacks its kind, state or id")
		case things[at]:
			return Invalid("the %s %s is found twice", f.Kind, f.ID)
		case negative(f.SizeBytes) || negative(f.OwnBytes) || f.UnusedForSeconds < 0:
			return Invalid("the found %s %s has a negative number", f.Kind, f.ID)
		}
		things[at] = true
	}
	seen := map[string]bool{}
	for i := range c.Removals {
		r := &c.Removals[i]
		switch {
		case !isUUID(r.ID):
			return Invalid("the id of a removal is %.80q, and no UUID", r.ID)
		case seen[r.ID]:
			return Invalid("the removal %s is listed twice", r.ID)
		case r.Kind.IsZero():
			return Invalid("the removal %s has no kind", r.ID)
		case negative(r.FreedBytes):
			return Invalid("the removal %s has a negative number", r.ID)
		}
		seen[r.ID] = true
		r.Name = shortened(r.Name, maxCleanupName)
		if r.Problem == nil {
			continue
		}
		if r.Problem, r.FreedBytes = oneLine(r.Problem, maxContainerProblem), nil; r.Problem == nil { // it is a failure all the same
			none := "the agent of the node gave no reason"
			r.Problem = &none
		}
	}
	return cleanCleanupRun(c.Run)
}

// takeCleanup takes over what a report says of the unused things. The removals add to those that are known: the agent forgets, and may
// be on another machine by now. Nobody is told, as with the resources: the time of the last look changes all the time.
func (n *Nodes) takeCleanup(ctx context.Context, w *work, node string, c *apigen.ReportedCleanup) error {
	if c == nil { // an agent from before, as after a way back
		return w.DeleteNodeCleanup(ctx, node)
	}
	to := store.PutNodeCleanupParams{NodeID: node, LookedAt: c.LookedAt}
	var err error
	found, networks := []apigen.CleanupThing{}, []apigen.CleanupThing{}
	for _, f := range c.Found {
		if f.Kind == apigen.CleanupKindNetwork {
			networks = append(networks, f)
		} else {
			found = append(found, f)
		}
	}
	if to.Found, err = json.Marshal(found); err != nil {
		return err
	}
	if len(networks) > 0 {
		if to.Networks, err = json.Marshal(networks); err != nil {
			return err
		}
	}
	if c.Others != nil {
		if to.Others, err = json.Marshal(c.Others); err != nil {
			return err
		}
	}
	if err := w.PutNodeCleanup(ctx, to); err != nil {
		return err
	}
	if len(c.Removals) == 0 {
		return nil
	}
	since, until := n.removalsSince(), n.now().Add(aheadMost)
	rows, err := removalsOf(ctx, w.Queries, node, since)
	if err != nil {
		return err
	}
	before := map[string]store.CleanupRemoval{}
	for _, row := range rows {
		before[row.ID] = row
	}
	for _, r := range c.Removals {
		row := store.CleanupRemoval{NodeID: node, ID: r.ID, Kind: r.Kind.String(), Name: r.Name, At: r.At.UTC().Truncate(time.Microsecond),
			FreedBytes: r.FreedBytes, Problem: r.Problem}
		if r.Kind == apigen.CleanupKindNetwork {
			row.FreedBytes = nil // it is no memory of a disk
		}
		if was, known := before[r.ID]; row.At.Before(since) || row.At.After(until) || known && sameRemoval(was, row) {
			continue
		}
		if r.Kind == apigen.CleanupKindNetwork {
			err = w.PutCleanupNetworkRemoval(ctx, store.PutCleanupNetworkRemovalParams{NodeID: node, ID: row.ID, Name: row.Name, At: row.At, Problem: row.Problem})
		} else {
			err = w.PutCleanupRemoval(ctx, store.PutCleanupRemovalParams(row))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// removalsOf are all removals of a node, the newest first. Those of networks are in a table of their own: see migration V0027.
func removalsOf(ctx context.Context, q *store.Queries, node string, since time.Time) ([]store.CleanupRemoval, error) {
	out, err := q.ListCleanupRemovalsOf(ctx, store.ListCleanupRemovalsOfParams{NodeID: node, Since: since})
	if err != nil {
		return nil, err
	}
	networks, err := q.ListCleanupNetworkRemovalsOf(ctx, store.ListCleanupNetworkRemovalsOfParams{NodeID: node, Since: since})
	if err != nil {
		return nil, err
	}
	for _, r := range networks {
		out = append(out, store.CleanupRemoval{NodeID: r.NodeID, ID: r.ID, Kind: apigen.CleanupKindNetwork.String(), Name: r.Name, At: r.At, FreedBytes: nil, Problem: r.Problem})
	}
	slices.SortStableFunc(out, func(a, b store.CleanupRemoval) int { return cmp.Or(b.At.Compare(a.At), cmp.Compare(a.ID, b.ID)) })
	return out, nil
}

func sameRemoval(a, b store.CleanupRemoval) bool {
	return a.Kind == b.Kind && a.Name == b.Name && a.At.Equal(b.At) && same(a.FreedBytes, b.FreedBytes) && same(a.Problem, b.Problem)
}

// cleanups are the last reports and the sums of the removals, by node id.
type cleanups struct {
	last map[string]store.NodeCleanup
	sums map[string]store.SumCleanupRemovalsRow
}

// readCleanups reads those of one node, or of all with nil.
func (n *Nodes) readCleanups(ctx context.Context, q *store.Queries, node *string) (cleanups, error) {
	out := cleanups{map[string]store.NodeCleanup{}, map[string]store.SumCleanupRemovalsRow{}}
	last, err := q.ListNodeCleanups(ctx, node)
	if err != nil {
		return out, err
	}
	for _, row := range last {
		out.last[row.NodeID] = row
	}
	sums, err := q.SumCleanupRemovals(ctx, store.SumCleanupRemovalsParams{Since: n.removalsSince(), NodeID: node})
	if err != nil {
		return out, err
	}
	for _, row := range sums {
		out.sums[row.NodeID] = row
	}
	networks, err := q.SumCleanupNetworkRemovals(ctx, store.SumCleanupNetworkRemovalsParams{Since: n.removalsSince(), NodeID: node})
	for _, row := range networks {
		sum := out.sums[row.NodeID]
		sum.NodeID, sum.Removed, sum.Failed = row.NodeID, sum.Removed+row.Removed, sum.Failed+row.Failed
		if row.LastRemovedAt.After(sum.LastRemovedAt) {
			sum.LastRemovedAt = row.LastRemovedAt
		}
		out.sums[row.NodeID] = sum
	}
	return out, err
}

// view is a node with its sums, and the things that its agent found.
func (c cleanups) view(node store.Node) (out apigen.NodeCleanup, found []apigen.CleanupThing, err error) {
	sums := c.sums[node.ID]
	out = apigen.NodeCleanup{Node: apigen.NodeRef{ID: node.ID, Target: node.TargetName}, LookedAt: nil, DueCount: 0, DueBytes: 0, KeptBytes: 0, Others: nil,
		Removed: sums.Removed, FreedBytes: sums.FreedBytes, Failed: sums.Failed, LastRemovedAt: nil}
	found = []apigen.CleanupThing{}
	if row, ok := c.last[node.ID]; ok {
		out.LookedAt = row.LookedAt
		if err := json.Unmarshal(row.Found, &found); err != nil {
			return out, nil, err
		}
		if row.Networks != nil {
			var networks []apigen.CleanupThing
			if err := json.Unmarshal(row.Networks, &networks); err != nil {
				return out, nil, err
			}
			found = append(found, networks...)
		}
		if row.Others != nil {
			if err := json.Unmarshal(row.Others, &out.Others); err != nil {
				return out, nil, err
			}
		}
	}
	for _, f := range found {
		sum := &out.KeptBytes
		if f.State == apigen.CleanupStateDue {
			out.DueCount++
			sum = &out.DueBytes
		}
		if f.OwnBytes != nil {
			*sum += *f.OwnBytes
		}
	}
	if sums.Removed > 0 {
		out.LastRemovedAt = &sums.LastRemovedAt
	}
	return out, found, nil
}

// Cleanups are the sums of every node, in the order of List.
func (n *Nodes) Cleanups(ctx context.Context) (apigen.CleanupOverview, error) {
	out := apigen.CleanupOverview{Remove: n.RemoveUnused, UnusedForSeconds: n.unusedForSeconds(), Nodes: []apigen.NodeCleanup{}}
	err := n.read(ctx, func(q *store.Queries) error {
		nodes, err := q.ListNodes(ctx)
		if err != nil {
			return err
		}
		all, err := n.readCleanups(ctx, q, nil)
		if err != nil {
			return err
		}
		for _, node := range nodes {
			if isPublicEndpoint(node) {
				continue
			}
			v, _, err := all.view(node)
			if err != nil {
				return err
			}
			out.Nodes = append(out.Nodes, v)
		}
		return nil
	})
	return out, err
}

// Cleanup is what the agent of one node found, and what it has removed.
func (n *Nodes) Cleanup(ctx context.Context, target string) (out apigen.NodeCleanupDetails, err error) {
	err = n.read(ctx, func(q *store.Queries) error {
		node, err := find(ctx, q, target)
		if err != nil {
			return err
		}
		all, err := n.readCleanups(ctx, q, &node.ID)
		if err != nil {
			return err
		}
		v, found, err := all.view(node)
		if err != nil {
			return err
		}
		rows, err := removalsOf(ctx, q, node.ID, n.removalsSince())
		if err != nil {
			return err
		}
		out = apigen.NodeCleanupDetails{Remove: n.RemoveUnused, UnusedForSeconds: n.unusedForSeconds(), Node: v.Node, LookedAt: v.LookedAt,
			DueCount: v.DueCount, DueBytes: v.DueBytes, KeptBytes: v.KeptBytes, Others: v.Others, Removed: v.Removed, FreedBytes: v.FreedBytes,
			Failed: v.Failed, LastRemovedAt: v.LastRemovedAt, Found: found, Removals: make([]apigen.CleanupRemoval, 0, len(rows))}
		for _, row := range rows {
			kind, err := apigen.ParseCleanupKind(row.Kind)
			if err != nil {
				return err
			}
			out.Removals = append(out.Removals, apigen.CleanupRemoval{ID: row.ID, Kind: kind, Name: row.Name, At: row.At, FreedBytes: row.FreedBytes, Problem: row.Problem})
		}
		return nil
	})
	return out, err
}
