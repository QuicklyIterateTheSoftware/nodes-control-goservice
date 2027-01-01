package nodes

import (
	"context"
	"errors"

	"github.com/google/uuid"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// work is one write of the containers. The workload's row is locked, so there is no other: two requests cannot take the same
// memory. It never locks the network's row. A write of the network that needs both locks that one first.
type work struct {
	*store.Queries
	revision int64                 // 0 before change
	keep     bool                  // what a refusal has written is kept: whose turn it is. Nothing else is written before one
	tell     bool                  // wake waiting Wanted calls without bumping wanted_revision (e.g. cleanup networks)
	happened bool                  // it wrote events, told after the commit
	killed   []store.TaskContainer // for memory, as this report says
}

// bump is the revision of this write.
func (w *work) bump(ctx context.Context) (_ int64, err error) {
	if w.revision == 0 {
		w.revision, err = w.BumpWorkload(ctx)
	}
	return w.revision, err
}

// change is the revision of this write, for the wanted list of a node.
func (w *work) change(ctx context.Context, node string) (int64, error) {
	if _, err := w.bump(ctx); err != nil {
		return 0, err
	}
	return w.revision, w.SetWantedRevision(ctx, store.SetWantedRevisionParams{NodeID: node, WantedRevision: w.revision})
}

func (n *Nodes) work(ctx context.Context, do func(*work) error) error {
	dbtx, err := n.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer dbtx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // after a commit there is nothing to roll back
	w := &work{Queries: store.New(dbtx)}
	if _, err := w.LockWorkload(ctx); err != nil {
		return err
	}
	refused := do(w)
	if as := new(Refusal); refused != nil && !(w.keep && errors.As(refused, &as)) {
		return refused
	}
	if err := w.NoteWrite(ctx); err != nil {
		return err
	}
	if err := dbtx.Commit(ctx); err != nil {
		return err
	}
	if w.revision != 0 || w.tell {
		n.workload.tell()
	}
	n.tellLive()
	if w.happened {
		n.tellHappened(ctx)
	}
	return refused
}

// WakeWorkload wakes waiting Wanted long-polls so agents fetch the latest wanted list.
func (n *Nodes) WakeWorkload() { n.workload.tell() }

// signedBy runs do in a transaction in which the node keeps the signer's key: a call of a signer from before a removal or a
// new join stores nothing.
func (n *Nodes) signedBy(ctx context.Context, agent Agent, do func(*store.Queries) error) error {
	dbtx, err := n.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer dbtx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // after a commit there is nothing to roll back
	q := store.New(dbtx)
	if err := hold(ctx, q, agent); err != nil {
		return err
	}
	if err := do(q); err != nil {
		return err
	}
	return dbtx.Commit(ctx)
}

// hold keeps the signer's key at its node until the transaction ends, or refuses.
func hold(ctx context.Context, q *store.Queries, agent Agent) error {
	held, err := q.HoldAgent(ctx, store.HoldAgentParams{ID: agent.id, SigningKey: agent.keys.Signing})
	if err == nil && held == 0 {
		return ErrAgentRefused
	}
	return err
}

// lockWorkload is for a write of the network that changes what the containers depend on. It comes before the write touches
// the node: whoever has the workload's lock may wait for a node.
func (t *tx) lockWorkload(ctx context.Context) error {
	_, err := t.LockWorkload(ctx)
	return err
}

// dockerAway notes that another machine has the node's keys now, or none. Its containers stay: they are the target's, and the
// Docker that runs them mostly is still there. The node is away until its second process calls with the new keys.
//
// What it said of its subnets, its mirror and of what is unused goes too, and a switch to a swarm or a clean-up that has not ended: that was for the machine from before.
// What its agent has removed stays, as history, and its images are kept for a day for the clean-up of the registry.
func (n *Nodes) dockerAway(ctx context.Context, t *tx, node string) error {
	// Its machine may run on with its images. The time of the list needs what goes next.
	if err := t.KeepRemovedImages(ctx, store.KeepRemovedImagesParams{NodeID: node, Now: n.now()}); err != nil {
		return err
	}
	if err := t.DockerAway(ctx, node); err != nil {
		return err
	}
	if _, err := t.DeleteNodeSubnets(ctx, node); err != nil {
		return err
	}
	if err := t.DeleteNodeCleanup(ctx, node); err != nil {
		return err
	}
	if err := t.ForgetMirrorReport(ctx, node); err != nil {
		return err
	}
	if err := t.ClearBackupStoreReport(ctx, node); err != nil {
		return err
	}
	if err := t.DeleteNodeManaged(ctx, node); err != nil {
		return err
	}
	runs, err := t.ListOpenCleanupRuns(ctx, &node)
	if err != nil {
		return err
	}
	for _, r := range runs {
		if err := n.stopRun(ctx, t.Queries, r, "the node was removed, or joined again"); err != nil {
			return err
		}
	}
	switches, err := t.ListOpenSwitchesOf(ctx, node)
	if err != nil {
		return err
	}
	for _, s := range switches {
		problem := "the node was removed, or joined again, before its agent said how it ended"
		if err := n.endSwitch(ctx, &work{Queries: t.Queries}, s, apigen.SwarmSwitchStateFailed, problem); err != nil {
			return err
		}
	}
	t.workload = true // a call of the old keys that waits ends
	_, err = t.BumpWorkload(ctx)
	return err
}

func (n *Nodes) newID() (string, error) {
	id, err := uuid.NewRandomFromReader(n.Random)
	return id.String(), err
}
