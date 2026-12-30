package nodes

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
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
				n.Log.WarnContext(ctx, "the targets have not been readable from qits-system; check qits-system health — until it answers, a new target gives no node, and everything else works", "error", err)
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

// Sync gives each new target of qits-system a node, and has a node follow the new name of its target. It never deletes one: the
// list of nodes is this service's own. When qits-system cannot be read, nothing changes.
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
	return n.write(ctx, func(t *tx) error {
		nodes, err := t.ListNodes(ctx)
		if err != nil {
			return err
		}
		rows, err := t.ListSystemTargets(ctx)
		if err != nil {
			return err
		}
		byID, seen, taken := map[string]store.Node{}, map[string]store.SystemTarget{}, map[string]bool{}
		for _, node := range nodes {
			byID[node.ID] = node
		}
		for _, row := range rows {
			seen[row.ID] = row
		}
		// The node of a target that is there. A task from before this makes nodes without a row, with the id of their target.
		nodeOf := func(target system.Target) *string {
			if row := seen[target.ID]; row.NodeID != nil {
				return row.NodeID
			}
			if node, ok := byID[target.ID]; ok && !isPublicEndpoint(node) {
				return &target.ID
			}
			return nil
		}
		for _, target := range targets {
			if id := nodeOf(target); id != nil {
				taken[*id] = true
			}
		}
		held := n.heldNames(ctx, targets, nodes, func(target system.Target) (id, before string, ok bool) {
			node := nodeOf(target)
			if node == nil {
				return "", "", false
			}
			row, known := seen[target.ID]
			// Only while the node has the name of its target: one that was renamed here keeps its own.
			return *node, row.Name, known && target.Name != row.Name && byID[*node].TargetName == row.Name
		})
		for _, target := range targets {
			if held[target.ID] {
				continue // with its name of before in system_target, so that the next sync tries again
			}
			row, known := seen[target.ID]
			id := nodeOf(target)
			if id == nil { // the machine can be here already: made here, or with a target that was deleted since
				if i := slices.IndexFunc(nodes, func(m store.Node) bool { return !isPublicEndpoint(m) && m.TargetName == target.Name && !taken[m.ID] }); i >= 0 {
					id, taken[nodes[i].ID] = &nodes[i].ID, true
					n.Log.InfoContext(ctx, "a target has the name of a node, and is that node", "node", *id, "target", target.ID, "name", target.Name)
				}
			}
			switch {
			case id == nil && !known:
				if err := t.addNode(ctx, target.ID, target.Name); err != nil {
					return err
				}
				id = &target.ID
			case id != nil && known && target.Name != row.Name && byID[*id].TargetName == row.Name:
				if err := t.tell(ctx, changeName, *id); err != nil {
					return err
				}
				if err := t.SetTargetName(ctx, store.SetTargetNameParams{ID: *id, TargetName: target.Name}); err != nil {
					return err
				}
			}
			if known && row.Name == target.Name && deref(row.NodeID) == deref(id) {
				continue
			}
			if err := t.PutSystemTarget(ctx, store.PutSystemTargetParams{ID: target.ID, Name: target.Name, NodeID: id}); err != nil {
				return err
			}
		}
		return n.rename(ctx, t)
	})
}

// heldNames are the targets whose new name another node has, or gets now. Their nodes keep the name that they have, as they would have
// none in the DNS otherwise. follows says of a target which node has its name of before, if one follows it.
func (n *Nodes) heldNames(ctx context.Context, targets []system.Target, nodes []store.Node, follows func(system.Target) (id, before string, ok bool)) map[string]bool {
	wanted, count := map[string]string{}, map[string]int{} // the name of each node after this sync, and how many want a name
	want := func(id, name string) {
		if was, ok := wanted[id]; ok {
			count[was]--
		}
		wanted[id] = name
		count[name]++
	}
	for _, node := range nodes {
		want(node.ID, node.TargetName)
	}
	for _, target := range targets {
		if id, _, ok := follows(target); ok {
			want(id, target.Name)
		}
	}
	held := map[string]bool{}
	for again := true; again; { // a name that is kept can be what another one was to get
		again = false
		for _, target := range targets {
			id, before, ok := follows(target)
			if !ok || held[target.ID] || count[target.Name] < 2 {
				continue
			}
			want(id, before)
			held[target.ID], again = true, true
			n.Log.WarnContext(ctx, "a node keeps its name, because another node has the new name of its target", "node", id, "name", before, "target", target.Name)
		}
	}
	return held
}

// rename gives every node the name that it is to have (target_name) as its DNS name, if that is a DNS label and no other node has it. A node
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
