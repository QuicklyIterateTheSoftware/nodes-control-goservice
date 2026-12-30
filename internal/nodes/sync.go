package nodes

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
	"qits.wohlben.eu/nodes-control-goservice/internal/system"
)

// label is a DNS label.
var label = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// Poke asks for a Sync soon: an event says that qits-system has news.
func (n *Nodes) Poke() {
	select {
	case n.pokes <- struct{}{}:
	default:
	}
}

// syncWarnAfter is how long Sync has to fail before KeepSynced warns: brief outages during a restart of
// qits-system stay at INFO.
const syncWarnAfter = 90 * time.Second

// KeepSynced syncs at once, on every Poke and every interval, until ctx ends. After a failure it tries
// again sooner.
func (n *Nodes) KeepSynced(ctx context.Context, interval, retry time.Duration) {
	var failingSince time.Time
	var warned bool
	for {
		pause := interval
		err := n.Sync(ctx)
		switch {
		case err == nil:
			failingSince, warned = time.Time{}, false
		case ctx.Err() == nil:
			now := n.now()
			if failingSince.IsZero() {
				failingSince = now
			}
			switch {
			case now.Sub(failingSince) < syncWarnAfter:
				n.Log.InfoContext(ctx, "the targets cannot be read; the nodes keep their names", "error", err)
			case !warned:
				n.Log.WarnContext(ctx, "the targets have not been readable from qits-system; check qits-system health — the nodes keep their names until it answers", "error", err)
				warned = true
			}
			pause = min(retry, interval)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		case <-n.pokes:
		}
	}
}

// Sync takes the targets and their names over from qits-system. When it cannot be read, nothing changes.
func (n *Nodes) Sync(ctx context.Context) error {
	n.syncing.Lock()
	defer n.syncing.Unlock()
	targets, err := n.Targets.Targets(ctx)
	if err != nil {
		return err
	}
	targets = slices.DeleteFunc(targets, func(t system.Target) bool {
		id, err := uuid.Parse(t.ID)
		if err != nil || id.String() != t.ID {
			n.Log.WarnContext(ctx, "a target has no UUID and is left out", "target", t.Name)
		}
		return err != nil || id.String() != t.ID
	})
	gone, err := n.gone(ctx, targets)
	if err != nil {
		return err
	}
	return n.write(ctx, func(t *tx) error {
		for _, id := range gone {
			if err := n.drop(ctx, t, id); err != nil {
				return err
			}
		}
		nodes, err := t.ListNodes(ctx)
		if err != nil {
			return err
		}
		known := map[string]string{}
		for _, node := range nodes {
			known[node.ID] = node.TargetName
		}
		for _, target := range targets {
			if name, ok := known[target.ID]; !ok || name != target.Name {
				if err := t.tell(ctx, changeName, target.ID); err != nil {
					return err
				}
			}
			if err := t.PutTarget(ctx, store.PutTargetParams{ID: target.ID, TargetName: target.Name}); err != nil {
				return err
			}
		}
		return n.rename(ctx, t)
	})
}

// gone are the nodes whose target was deleted and whose event was lost. Taking a node out cuts it off,
// so a list without the target is not enough: qits-system has to say it of the target itself. An empty
// list says nothing at all.
func (n *Nodes) gone(ctx context.Context, targets []system.Target) (out []string, err error) {
	if len(targets) == 0 {
		return nil, nil
	}
	nodes, err := store.New(n.Pool).ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, node := range nodes {
		if slices.ContainsFunc(targets, func(t system.Target) bool { return t.ID == node.ID }) {
			continue
		}
		exists, err := n.Targets.Exists(ctx, node.ID)
		if err != nil {
			n.Log.WarnContext(ctx, "a target is missing in the list, and it cannot be read alone; its node stays", "node", node.ID, "target", node.TargetName, "error", err)
		} else if !exists {
			out = append(out, node.ID)
		}
	}
	return out, nil
}

// drop deletes a node whose target is gone.
func (n *Nodes) drop(ctx context.Context, t *tx, id string) error {
	if err := t.lockWorkload(ctx); err != nil {
		return err
	}
	if err := n.endKey(ctx, t, id, 0); err != nil {
		return err
	}
	node, err := t.GetNode(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	if err := n.loseEntrance(ctx, t, node, lostDeleted); err != nil {
		return err
	}
	sharers, err := t.SharersAllowingNode(ctx, id)
	if err != nil {
		return err
	}
	deleted, err := t.DeleteNode(ctx, id) // its containers here too
	if err != nil || deleted == 0 {
		return err
	}
	for _, sharer := range sharers {
		if sharer != id {
			if err := n.shareChanged(ctx, t, sharer); err != nil {
				return err
			}
		}
	}
	n.Log.InfoContext(ctx, "a node is deleted with its target", "node", id)
	if err := t.tell(ctx, changeDeleted, id); err != nil {
		return err
	}
	if err := n.dockerAway(ctx, t, id); err != nil {
		return err
	}
	_, err = t.change(ctx)
	return err
}

// TargetDeleted deletes the node of a deleted target.
func (n *Nodes) TargetDeleted(ctx context.Context, id string) error {
	return n.write(ctx, func(t *tx) error {
		if err := n.drop(ctx, t, id); err != nil {
			return err
		}
		return n.rename(ctx, t) // its name is free
	})
}

// rename gives every node its target's name, if that is a DNS label and no other node has it. A node
// that has a name already keeps it against one that wants it.
func (n *Nodes) rename(ctx context.Context, t *tx) error {
	nodes, err := t.ListNodes(ctx)
	if err != nil {
		return err
	}
	owner := map[string]string{}
	for _, node := range nodes {
		if node.Name != nil && *node.Name == node.TargetName {
			owner[*node.Name] = node.ID
		}
	}
	type naming struct {
		node store.Node
		to   store.SetNameParams
	}
	var changed []naming
	for _, node := range nodes {
		name, problem := &node.TargetName, (*string)(nil)
		if !label.MatchString(node.TargetName) {
			name, problem = nil, text(apigen.NameProblemNotADnsLabel)
		} else if id, taken := owner[node.TargetName]; taken && id != node.ID {
			name, problem = nil, text(apigen.NameProblemInUse)
		} else {
			owner[node.TargetName] = node.ID
		}
		if deref(name) == deref(node.Name) && deref(problem) == deref(node.NameProblem) {
			continue
		}
		changed = append(changed, naming{node, store.SetNameParams{ID: node.ID, Name: name, NameProblem: problem}})
	}
	if len(changed) == 0 {
		return nil
	}
	revision, err := t.change(ctx)
	if err != nil {
		return err
	}
	for _, c := range changed { // two nodes can swap their names, so all are given up first
		if err := t.SetName(ctx, store.SetNameParams{ID: c.node.ID, Name: nil, NameProblem: text(apigen.NameProblemInUse), Revision: revision}); err != nil {
			return err
		}
	}
	for _, c := range changed {
		c.to.Revision = revision
		if err := t.SetName(ctx, c.to); err != nil {
			return err
		}
		if err := t.tell(ctx, changeName, c.node.ID); err != nil {
			return err
		}
		if c.to.NameProblem != nil {
			n.Log.WarnContext(ctx, "a node has no name, because its target's name cannot be one", "node", c.node.ID,
				"target", strings.ToValidUTF8(c.node.TargetName, ""), "problem", *c.to.NameProblem, "before", orNone(c.node.Name))
		} else {
			n.Log.InfoContext(ctx, "a node has a new name", "node", c.node.ID, "name", *c.to.Name, "before", orNone(c.node.Name))
		}
	}
	return nil
}

func text(p apigen.NameProblem) *string {
	s := p.String()
	return &s
}
