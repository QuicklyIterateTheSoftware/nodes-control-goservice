package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// label is a DNS label.
var label = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// The list of nodes is this service's own (nodes-143): a node is created, renamed and deleted here.

// ErrNodeNameTaken is of a name that another node has, or is to have once it is free.
var ErrNodeNameTaken = refusal("name-taken", "another node has this name")

// validName refuses what cannot be the name of a node. An id is a DNS label too, and would name another node.
func validName(name string) error {
	if _, err := uuid.Parse(name); err == nil || !label.MatchString(name) {
		return Invalid("name is 1 to 63 characters of a-z, 0-9 and -, begins and ends with none of -, and is no id")
	}
	return nil
}

// freeName refuses a name that a node other than id has.
func (t *tx) freeName(ctx context.Context, name, id string) error {
	node, err := t.GetNodeByTargetName(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && node.ID == id {
		return nil
	}
	if err != nil {
		return err
	}
	return ErrNodeNameTaken
}

// addNode puts a node into the list. It has no DNS name before rename.
func (t *tx) addNode(ctx context.Context, id, name string) error {
	if err := t.InsertNode(ctx, store.InsertNodeParams{ID: id, TargetName: name}); err != nil {
		return err
	}
	return t.tell(ctx, changeName, id)
}

// newNode makes a node, which no machine is yet.
func (n *Nodes) newNode(ctx context.Context, t *tx, name, by string) (id string, err error) {
	if err := t.freeName(ctx, name, ""); err != nil {
		return "", err
	}
	if id, err = n.newID(); err != nil {
		return "", err
	}
	if err := t.addNode(ctx, id, name); err != nil {
		return "", err
	}
	n.Log.InfoContext(ctx, "a node is created", "node", id, "name", name, "by", by)
	return id, n.rename(ctx, t)
}

// Create makes a node, which no machine is before one joins with a token for it.
func (n *Nodes) Create(ctx context.Context, name, by string) (out apigen.Node, err error) {
	if err := validName(name); err != nil {
		return out, err
	}
	err = n.write(ctx, func(t *tx) error {
		id, err := n.newNode(ctx, t, name, by)
		if err != nil {
			return err
		}
		out, err = n.viewOf(ctx, t.Queries, id)
		return err
	})
	return out, err
}

// Rename gives a node another name. From then on it does not follow that of its target.
func (n *Nodes) Rename(ctx context.Context, node, name, by string) (apigen.Node, error) {
	if err := validName(name); err != nil {
		return apigen.Node{}, err
	}
	return n.changeNode(ctx, node, func(t *tx, node store.Node) error {
		if node.TargetName == name {
			return nil
		}
		if err := t.freeName(ctx, name, node.ID); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a node is renamed", "node", node.ID, "before", node.TargetName, "name", name, "by", by)
		if err := t.SetTargetName(ctx, store.SetTargetNameParams{ID: node.ID, TargetName: name}); err != nil {
			return err
		}
		if bs, err := t.GetBackupStore(ctx); err == nil && bs.NodeID == node.ID {
			if err := t.lockWorkload(ctx); err != nil {
				return err
			}
			if err := t.ClearBackupStoreCert(ctx, node.ID); err != nil {
				return err
			}
			rev, err := t.BumpWorkload(ctx)
			if err != nil {
				return err
			}
			if err := t.SetWantedRevision(ctx, store.SetWantedRevisionParams{NodeID: node.ID, WantedRevision: rev}); err != nil {
				return err
			}
			t.workload = true
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return n.rename(ctx, t)
	})
}

// Delete takes a node off the list, joined or not. It is refused while something still counts on the node. Nothing on the machine is
// removed: the answer says what is there as far as is known, and without leaveBehind that is a refusal too.
func (n *Nodes) Delete(ctx context.Context, name string, leaveBehind bool, by string) (out apigen.DeletedNode, err error) {
	err = n.write(ctx, func(t *tx) error {
		node, err := find(ctx, t.Queries, name)
		if err != nil {
			return err
		}
		if err := t.lockWorkload(ctx); err != nil {
			return err
		}
		if isPublicEndpoint(node) {
			out = apigen.DeletedNode{ID: node.ID, Target: node.TargetName, Containers: []string{}, Volumes: []string{}}
			if err := n.drop(ctx, t, node); err != nil {
				return err
			}
			n.Log.InfoContext(ctx, "a public-endpoint node is deleted", "node", node.ID, "target", node.TargetName, "by", by)
			return n.rename(ctx, t)
		}
		if err := n.unused(ctx, t, node); err != nil {
			return err
		}
		known := false
		if out, known, err = leftOn(ctx, t.Queries, node); err != nil {
			return err
		}
		if left := slices.Concat(out.Containers, out.Volumes); len(left) > 0 && !leaveBehind {
			return refusal("has-leftovers", "the machine still has %d volumes and %d ended containers of the platform, as far as is known: %s. Remove them first, or leave them behind on it",
				len(out.Volumes), len(out.Containers), some(left, ", "))
		}
		if !known && !leaveBehind {
			return refusal("has-leftovers", "it is not known which volumes are still on the machine: it left the network, or its agent has not reported them. They can hold data and sign-ins. Look there first, or leave them behind on it")
		}
		if err := n.drop(ctx, t, node); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a node is deleted", "node", node.ID, "target", node.TargetName, "address", node.Address, "volumes", out.Volumes, "containers", out.Containers, "by", by)
		return n.rename(ctx, t) // its name is free
	})
	return out, err
}

// unused refuses while a container, a service, an allotment or another node counts on the node.
func (n *Nodes) unused(ctx context.Context, t *tx, node store.Node) error {
	containers, err := t.ListContainersOf(ctx, node.ID)
	if err != nil {
		return err
	}
	var ids []string
	for _, c := range containers {
		if c.Wanted != apigen.ContainerWantedEnded.String() {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) > 0 {
		return refusal("has-containers", "%d containers have their place on the node: %s. Give them up first", len(ids), some(ids, ", "))
	}
	services, err := t.ListServiceNamesOf(ctx, node.ID)
	if err != nil {
		return err
	}
	if len(services) > 0 {
		return refusal("has-services", "the node is the last manager of the swarm of %d services: %s. Remove them first", len(services), some(services, ", "))
	}
	if node.Address != nil { // else its last word is of before, and nothing can change it
		tasks, err := t.CountRunningTasksOf(ctx, node.ID)
		if err != nil {
			return err
		}
		if tasks > 0 {
			return refusal("has-services", "%d tasks of swarm services run on the node. Move them to another machine first", tasks)
		}
	}
	allotments, err := t.ListAllotmentServicesOf(ctx, node.ID)
	if err != nil {
		return err
	}
	if len(allotments) > 0 {
		return refusal("has-allotments", "the node is still given to services by allotments: %s. Clear them first", some(allotments, ", "))
	}
	uses, err := t.ListShareUses(ctx)
	if err != nil {
		return err
	}
	if used, err := isUsed(ctx, t.Queries, uses, node.ID); err != nil {
		return err
	} else if used {
		return ErrShareInUse
	}
	if bs, err := t.GetBackupStore(ctx); err == nil && bs.NodeID == node.ID {
		return ErrIsBackupHost
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}

// leftOn is what the machine of a node keeps: every volume of the platform, and the containers that were given up and whose end
// it has not confirmed, or that nobody here knows. It is not known when a machine is or was there and there is no list of its volumes: that goes
// with each removal and join (dockerAway).
func leftOn(ctx context.Context, q *store.Queries, node store.Node) (out apigen.DeletedNode, known bool, err error) {
	out = apigen.DeletedNode{ID: node.ID, Target: node.TargetName, Containers: []string{}, Volumes: []string{}}
	volumes, err := q.ListVolumeNamesOf(ctx, node.ID)
	if err != nil {
		return out, false, err
	}
	out.Volumes = append(out.Volumes, volumes...)
	managed, err := q.GetNodeManaged(ctx, node.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := q.GetDockerAgent(ctx, node.ID); errors.Is(err, pgx.ErrNoRows) {
			known = node.Address == nil // no machine, or one whose agent never came to Docker
		} else if err != nil {
			return out, false, err
		}
	} else if err != nil {
		return out, false, err
	} else {
		agent, err := q.GetDockerAgent(ctx, node.ID)
		if err != nil {
			return out, false, err
		}
		// Else it is a list of before: the agent has started again, its Docker is silent, or its looks fail and it repeats the last one. The time is
		// compared with its last report and not with now: of a machine that is away, the last list is all that there is to know.
		known = managed.SilentSince == nil && (managed.LookedAt == nil || agent.ReportedAt == nil || agent.ReportedAt.Sub(*managed.LookedAt) < managedLooksWithin)
		var list []apigen.ManagedVolume
		if err := json.Unmarshal(managed.Volumes, &list); err != nil {
			return out, false, err
		}
		for _, v := range list {
			out.Volumes = append(out.Volumes, v.Name)
		}
	}
	slices.Sort(out.Volumes)
	out.Volumes = slices.Compact(out.Volumes)
	containers, err := q.ListContainersLeftOn(ctx, node.ID)
	out.Containers = append(out.Containers, containers...)
	return out, known, err
}

// drop deletes a node with all that is known of it here. unused has seen that it is not the entrance for devices.
func (n *Nodes) drop(ctx context.Context, t *tx, node store.Node) error {
	if err := n.endKey(ctx, t, node.ID, 0); err != nil {
		return err
	}
	// Its machine may run on with them.
	if err := t.KeepRemovedImages(ctx, store.KeepRemovedImagesParams{NodeID: node.ID, Now: n.now()}); err != nil {
		return err
	}
	sharers, err := t.SharersAllowingNode(ctx, node.ID)
	if err != nil {
		return err
	}
	if err := t.AllowDeletingNodes(ctx); err != nil {
		return err
	}
	if deleted, err := t.DeleteNode(ctx, node.ID); err != nil {
		return err
	} else if deleted == 0 {
		return errors.New("the database keeps the node")
	}
	for _, sharer := range sharers {
		if sharer != node.ID {
			if err := n.shareChanged(ctx, t, sharer); err != nil {
				return err
			}
		}
	}
	if err := t.tell(ctx, changeDeleted, node.ID); err != nil {
		return err
	}
	if err := n.dockerAway(ctx, t, node.ID); err != nil {
		return err
	}
	_, err = t.change(ctx)
	return err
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
