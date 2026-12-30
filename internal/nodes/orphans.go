package nodes

import (
	"cmp"
	"context"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// ErrUnknownOrphan is of a removal of what is no orphan.
var ErrUnknownOrphan = refusal("unknown-orphan", "the node has no such orphan: nothing is there, or it belongs to a container, or somebody requested the service")

// Orphans are the containers, volumes and services with a label of this network that nobody has a place for.
func (n *Nodes) Orphans(ctx context.Context) (out []apigen.Orphan, err error) {
	err = n.read(ctx, func(q *store.Queries) error {
		out, err = orphans(ctx, q)
		return err
	})
	return out, err
}

// thing is a container, a volume or a service. The node of a service is the one that acts for its swarm.
type thing struct{ node, kind, id string }

func orphans(ctx context.Context, q *store.Queries) ([]apigen.Orphan, error) {
	refs, err := references(ctx, q)
	if err != nil {
		return nil, err
	}
	containers, err := q.ListContainers(ctx, nil)
	if err != nil {
		return nil, err
	}
	container, volume := apigen.OrphanKindContainer.String(), apigen.OrphanKindVolume.String()
	known := map[thing]bool{} // what has a row of its own
	for _, c := range containers {
		known[thing{c.NodeID, container, c.ID}] = true
	}
	removals, err := q.ListOrphanRemovals(ctx)
	if err != nil {
		return nil, err
	}
	leaves := map[thing]bool{}
	for _, r := range removals {
		leaves[thing{r.NodeID, r.Kind, r.ID}] = true
	}
	reported, err := q.ListReportedVolumes(ctx, nil)
	if err != nil {
		return nil, err
	}
	sizes := map[string]*int64{}
	for _, v := range reported {
		sizes[v.ID] = v.SizeBytes
	}
	out := []apigen.Orphan{}
	volumes, err := q.ListContainerVolumes(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, v := range volumes {
		known[thing{v.NodeID, volume, v.ID}] = true
		if v.OrphanedAt == nil {
			continue
		}
		state := apigen.OrphanStateKept
		if v.Remove {
			state = apigen.OrphanStateRemoving
		}
		out = append(out, apigen.Orphan{Kind: apigen.OrphanKindVolume, ID: v.ID, Node: refs[v.NodeID], Name: v.Name, SizeBytes: sizes[v.ID],
			Consumer: &v.Consumer, Since: *v.OrphanedAt, DeleteAt: v.DeleteAt, State: state})
	}
	for _, v := range reported {
		at := thing{v.NodeID, volume, v.ID}
		if known[at] || v.Shared {
			continue
		}
		state := apigen.OrphanStateKept
		if leaves[at] {
			state = apigen.OrphanStateRemoving
		}
		out = append(out, apigen.Orphan{Kind: apigen.OrphanKindVolume, ID: v.ID, Node: refs[v.NodeID], Name: v.Name, SizeBytes: v.SizeBytes,
			Consumer: v.Consumer, Since: v.FirstSeenAt, DeleteAt: nil, State: state})
	}
	running, err := q.ListReportedContainers(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, c := range running {
		at := thing{c.NodeID, container, c.ID}
		if known[at] || c.State == apigen.ReportedContainerStateGone.String() {
			continue
		}
		state := apigen.OrphanStateStopped
		if leaves[at] {
			state = apigen.OrphanStateRemoving
		} else if busy(c.State) {
			state = apigen.OrphanStateRunning
		}
		out = append(out, apigen.Orphan{Kind: apigen.OrphanKindContainer, ID: c.ID, Node: refs[c.NodeID], Name: ownVolumes + c.ID, SizeBytes: nil,
			Consumer: c.Consumer, Since: c.FirstSeenAt, DeleteAt: nil, State: state})
	}
	lost, err := lostServices(ctx, q)
	if err != nil {
		return nil, err
	}
	for _, s := range lost {
		state := apigen.OrphanStateRunning
		if leaves[thing{s.node, apigen.OrphanKindService.String(), s.ID}] {
			state = apigen.OrphanStateRemoving
		} else if s.State == apigen.ReportedServiceStateStopped.String() {
			state = apigen.OrphanStateStopped
		}
		out = append(out, apigen.Orphan{Kind: apigen.OrphanKindService, ID: s.ID, Node: refs[s.node], Name: s.Name, SizeBytes: nil,
			Consumer: s.Consumer, Since: s.FirstSeenAt, DeleteAt: nil, State: state})
	}
	slices.SortStableFunc(out, func(a, b apigen.Orphan) int {
		return cmp.Or(cmp.Compare(a.Node.Target, b.Node.Target), cmp.Compare(a.Node.ID, b.Node.ID), cmp.Compare(a.Kind.String(), b.Kind.String()),
			a.Since.Compare(b.Since), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}

// RemoveOrphan tells the node of an orphan to remove it. What belongs to a container is refused.
func (n *Nodes) RemoveOrphan(ctx context.Context, target string, kind apigen.OrphanKind, id, by string) (out apigen.Orphan, err error) {
	err = n.work(ctx, func(w *work) error {
		node, err := find(ctx, w.Queries, target)
		if err != nil {
			return err
		}
		look := func() (*apigen.Orphan, error) {
			all, err := orphans(ctx, w.Queries)
			i := slices.IndexFunc(all, func(o apigen.Orphan) bool { return o.Node.ID == node.ID && o.Kind == kind && o.ID == id })
			if err != nil || i < 0 {
				return nil, cmp.Or[error](err, ErrUnknownOrphan)
			}
			return &all[i], nil
		}
		found, err := look()
		if err != nil {
			return err
		}
		if out = *found; found.State == apigen.OrphanStateRemoving {
			return nil
		}
		revision, err := w.change(ctx, node.ID)
		if err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "an orphan is removed", "kind", kind, "id", id, "node", node.ID, "target", node.TargetName, "name", found.Name, "by", by)
		if found.DeleteAt != nil { // a volume with a row
			err = w.RemoveVolume(ctx, store.RemoveVolumeParams{ID: id, ChangedRevision: revision})
		} else {
			_, err = w.PutOrphanRemoval(ctx, store.PutOrphanRemovalParams{NodeID: node.ID, Kind: kind.String(), ID: id, RequestedBy: by, Revision: revision})
		}
		if err != nil {
			return err
		}
		if found, err = look(); err == nil {
			out = *found
		}
		return err
	})
	return out, err
}

// CleanUp removes the volumes whose time has come, has another manager act for a swarm whose own is away, ends switches to a swarm
// that take too long and clean-ups of agents that are not heard of, and drops old removals of the agents, the images of nodes that were removed a day ago and what is left of questions about logs. Only a volume whose place was
// given up here has a time: one that is unknown here, as after a lost database, stays until somebody removes it.
func (n *Nodes) CleanUp(ctx context.Context) error {
	return n.work(ctx, func(w *work) error {
		due, err := w.ListDueVolumes(ctx, n.now())
		if err != nil {
			return err
		}
		for _, v := range due {
			revision, err := w.change(ctx, v.NodeID)
			if err != nil {
				return err
			}
			n.Log.InfoContext(ctx, "the volume of a container that was given up is removed, as its time is over", "volume", v.ID, "node", v.NodeID)
			if err := w.RemoveVolume(ctx, store.RemoveVolumeParams{ID: v.ID, ChangedRevision: revision}); err != nil {
				return err
			}
		}
		if err := n.tendSwarms(ctx, w); err != nil {
			return err
		}
		if err := n.tendSwitches(ctx, w); err != nil {
			return err
		}
		if err := n.tendRuns(ctx, w); err != nil {
			return err
		}
		if err := w.DeleteOldCleanupRuns(ctx, n.removalsSince()); err != nil {
			return err
		}
		if err := w.DeleteOldCleanupNetworkRemovals(ctx, n.removalsSince()); err != nil {
			return err
		}
		if err := w.DeleteOldCleanupRemovals(ctx, n.removalsSince()); err != nil {
			return err
		}
		if err := n.dropOldComparisons(ctx, w); err != nil {
			return err
		}
		if err := n.dropOldServiceLogQuestions(ctx, w); err != nil {
			return err
		}
		if err := w.DeleteOldRemovedImages(ctx, n.now().Add(-removedImagesFor)); err != nil {
			return err
		}
		now := n.now()
		if err := w.DeleteUnusedJoinScripts(ctx, store.DeleteUnusedJoinScriptsParams{
			Before: now.Add(-joinScriptGrace), Now: now, UsedKeySeconds: UsedKeyLife.Seconds(),
		}); err != nil {
			return err
		}
		return n.dropOldQuestions(ctx, w)
	})
}

// joinScriptGrace is how long an unreferenced join_script row stays before CleanUp prunes it.
const joinScriptGrace = time.Hour

// KeepCleaningUp does CleanUp every so often, until ctx ends.
func (n *Nodes) KeepCleaningUp(ctx context.Context, every time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		if err := n.CleanUp(ctx); err != nil && ctx.Err() == nil {
			n.Log.WarnContext(ctx, "what is due cannot be removed now", "error", err)
		}
	}
}
