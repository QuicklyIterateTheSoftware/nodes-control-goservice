package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// The refusals of containers. Those of the memory and of nodes are made in placement.go.
var (
	ErrUnknownContainer = refusal("unknown-container", "no such container: nobody requested it, or it was given up and is gone")
	ErrEnded            = refusal("ended", "a container with this id was given up: request another one with a new id")
	ErrSecretsLost      = refusal("secrets-lost", "the node cannot open the secrets of this container any more: request it again, with its secrets")
	ErrUnknownVolume    = refusal("unknown-volume", "the container has no volume of this name")
	ErrVolumeInUse      = refusal("volume-in-use", "the container mounts this volume: stop it first")
)

// containerID reads the id of a container. Only the usual form counts, so that one container has one id.
func containerID(raw string) (string, bool) {
	id, err := uuid.Parse(raw)
	return id.String(), err == nil && id.String() == strings.ToLower(raw)
}

func (w *work) container(ctx context.Context, raw string) (store.Container, error) {
	id, ok := containerID(raw)
	if !ok {
		return store.Container{}, ErrUnknownContainer
	}
	c, err := w.GetContainer(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrUnknownContainer
	}
	return c, err
}

// load is a container's part of loads.
func (w *work) load(ctx context.Context, id string) (store.ListLoadsRow, error) {
	all, err := w.ListLoads(ctx)
	if err != nil {
		return store.ListLoadsRow{}, err
	}
	return loads(all).of(id), nil
}

// onItsWay reports whether a container that is to run does so, or will without anybody doing anything.
func onItsWay(l store.ListLoadsRow) bool {
	return l.Wanted == apigen.ContainerWantedRunning.String() && takes(l)
}

// pullFailedNow reports whether the agent reported a pull failure for the container's current generation.
func pullFailedNow(l store.ListLoadsRow) bool {
	return l.PullFailed && l.ReportedGeneration != nil && *l.ReportedGeneration == l.Generation
}

func requestOf(c store.Container) (r apigen.ContainerRequest, err error) {
	return r, json.Unmarshal(c.Spec, &r)
}

// changeContainer is a write that ends with the container as it is then.
func (n *Nodes) changeContainer(ctx context.Context, id string, do func(*work, store.Container) error) (out apigen.Container, err error) {
	err = n.work(ctx, func(w *work) error {
		c, err := w.container(ctx, id)
		if err != nil {
			return err
		}
		if c.Wanted == apigen.ContainerWantedEnded.String() {
			return ErrEnded
		}
		if err := do(w, c); err != nil {
			return err
		}
		out, err = n.containerView(ctx, w.Queries, c.ID)
		return err
	})
	return out, err
}

// PutContainer takes a request for the container id. A new one gets a node, a known one stays where it is. created says
// which it was. Two calls at once go one after the other, so the second finds what the first has made. project is the caller's,
// "" for none: every request with directories is checked against it, also one that is repeated. service is the caller when it
// is one, else "": the container is that service's then.
func (n *Nodes) PutContainer(ctx context.Context, rawID string, r apigen.ContainerRequest, project, service, by string) (out apigen.Container, created bool, err error) {
	id, ok := containerID(rawID)
	if !ok {
		return out, false, Invalid("the id of a container is a UUID, which the caller chooses")
	}
	if !is(r.Job) {
		r.Job = nil // the same request
	}
	if !is(r.KeepOnPullFailure) {
		r.KeepOnPullFailure = nil // the same request
	}
	if err := validRequest(r); err != nil {
		return out, false, err
	}
	if err := n.containerDirectoryAccess(&r, project, service); err != nil {
		return out, false, err
	}
	err = n.work(ctx, func(w *work) error {
		named := ""
		if r.Node != "" {
			node, err := find(ctx, w.Queries, r.Node)
			if err != nil {
				return err
			}
			if err := requireOrdinaryNode(node); err != nil {
				return err
			}
			named = node.ID
		}
		c, err := w.GetContainer(ctx, id)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			created = true
			err = n.create(ctx, w, id, r, named, service, by)
		case err == nil:
			err = n.replace(ctx, w, c, r, named, service, by)
		}
		if err != nil {
			return err
		}
		out, err = n.containerView(ctx, w.Queries, id)
		return err
	})
	return out, created && err == nil, err
}

// create gives a new container its place.
func (n *Nodes) create(ctx context.Context, w *work, id string, r apigen.ContainerRequest, named, service, by string) error {
	was, err := w.before(ctx, id)
	if err != nil {
		return err
	}
	if was.node != "" {
		if named != "" && named != was.node {
			return refusal("node-unfit", "another node still has this container, or its volumes")
		}
		named = was.node
	}
	spec, err := withoutSecrets(r)
	if err != nil {
		return err
	}
	room, err := w.place(ctx, r, askerOf(id, service, r), named, len(spec)+sizeOfSecrets(r), was.used, n.now())
	if err != nil {
		return err
	}
	closed, err := seal(n.Random, *room.SealingKey, r)
	if err != nil {
		return err
	}
	salt, sum, err := newMark(n.Random, r)
	if err != nil {
		return err
	}
	revision, err := w.change(ctx, room.ID)
	if err != nil {
		return err
	}
	n.Log.InfoContext(ctx, "a container is requested", "container", id, "node", room.ID, "target", room.TargetName, "consumer", r.Consumer,
		"memoryMb", r.MemoryMb, "generation", was.generation+1, "by", by)
	if err := w.InsertContainer(ctx, store.InsertContainerParams{
		ID: id, NodeID: room.ID, Consumer: r.Consumer, Reference: orNil(r.Reference), MemoryMb: r.MemoryMb, RequestedMemoryMb: r.MemoryMb,
		Generation: was.generation + 1, Wanted: apigen.ContainerWantedRunning.String(), Spec: spec, SecretNames: secretNames(r.Secrets),
		Sealed: closed.box, SealedFor: closed.key, Salt: salt, RequestMac: sum, RequestedAt: n.now(), RequestedBy: by, ChangedAt: n.now(),
		CreatedRevision: revision, ChangedRevision: revision, Owner: orNil(service),
	}); err != nil {
		return err
	}
	return n.ownVolumes(ctx, w, room.ID, id, r, revision)
}

// before is what the nodes still have of a container that is unknown here.
type before struct {
	node       string
	generation int64
	used       int64 // bytes of memory
}

// before looks for what a lost database has left of a container: a new request for it goes where its container and volumes
// are, or there would be two of it. One that was given up is refused as long as anything of it is known.
func (w *work) before(ctx context.Context, id string) (out before, err error) {
	volumes, err := w.ListContainerVolumes(ctx, &id)
	if err != nil {
		return out, err
	}
	removals, err := w.ListOrphanRemovals(ctx)
	if err != nil {
		return out, err
	}
	if len(volumes) > 0 || slices.ContainsFunc(removals, func(r store.OrphanRemoval) bool { return r.ID == id }) {
		return out, ErrEnded
	}
	found, err := w.ListReportedVolumes(ctx, nil)
	if err != nil {
		return out, err
	}
	for _, v := range found {
		if !v.Shared && strings.HasPrefix(v.DockerName, ownVolumes+id+"-") {
			out.node = v.NodeID
		}
	}
	reported, err := w.ListReportedContainers(ctx, &id)
	for _, c := range reported {
		out.generation = max(out.generation, c.Generation)
		if c.State != apigen.ReportedContainerStateGone.String() {
			out.node = c.NodeID
		}
		if busy(c.State) && c.MemoryUsedBytes != nil {
			out.used = *c.MemoryUsedBytes
		}
	}
	return out, err
}

// replace is a request for a container that has its place.
func (n *Nodes) replace(ctx context.Context, w *work, c store.Container, r apigen.ContainerRequest, named, service, by string) error {
	if c.Wanted == apigen.ContainerWantedEnded.String() {
		return ErrEnded
	}
	if named != "" && named != c.NodeID {
		return refusal("node-unfit", "the container has its place on another node, and a place never moves")
	}
	same, err := sameMark(c.Salt, c.RequestMac, r)
	if err != nil {
		return err
	}
	own, err := w.load(ctx, c.ID)
	if err != nil {
		return err
	}
	if same && onItsWay(own) && !pullFailedNow(own) && (r.MemoryMb == c.MemoryMb || r.MemoryMb == c.RequestedMemoryMb) {
		return nil
	}
	owner := c.Owner // which stays when a person requests it anew
	if service != "" {
		owner = &service
	}
	need := needsOf(r)
	need.asker = askerOf(c.ID, deref(owner), r)
	room, err := w.stays(ctx, c, r.MemoryMb, need, n.now())
	if err != nil {
		return err
	}
	spec, err := withoutSecrets(r)
	if err != nil {
		return err
	}
	if full, err := w.listFull(ctx, c.NodeID, c.ID, len(spec)+sizeOfSecrets(r)); err != nil {
		return err
	} else if full {
		return errListFull
	}
	if room.SealingKey == nil && (len(r.Secrets) > 0 || r.RegistryLogin != nil) { // another machine has joined, and has not reported yet
		return nodeUnfit(room.TargetName, "its agent has no key for secrets")
	}
	closed, err := seal(n.Random, deref(room.SealingKey), r)
	if err != nil {
		return err
	}
	salt, sum, err := newMark(n.Random, r)
	if err != nil {
		return err
	}
	revision, err := w.change(ctx, c.NodeID)
	if err != nil {
		return err
	}
	if err := w.holdLimit(ctx, c, r.MemoryMb); err != nil {
		return err
	}
	n.Log.InfoContext(ctx, "a container is requested anew", "container", c.ID, "node", c.NodeID, "consumer", r.Consumer, "memoryMb", r.MemoryMb,
		"generation", c.Generation+1, "by", by)
	if err := w.ReplaceContainer(ctx, store.ReplaceContainerParams{
		ID: c.ID, Consumer: r.Consumer, Reference: orNil(r.Reference), MemoryMb: r.MemoryMb, RequestedMemoryMb: r.MemoryMb, Generation: c.Generation + 1,
		Spec: spec, SecretNames: secretNames(r.Secrets), Sealed: closed.box, SealedFor: closed.key, Salt: salt, RequestMac: sum,
		RequestedAt: n.now(), RequestedBy: by, ChangedAt: n.now(), ChangedRevision: revision, Owner: owner,
	}); err != nil {
		return err
	}
	return n.ownVolumes(ctx, w, c.NodeID, c.ID, r, revision)
}

// ownVolumes gives each volume that a request mounts its id, if it has none yet. A volume that is on the node already under
// the container's own Docker name, but unknown here, is taken back.
func (n *Nodes) ownVolumes(ctx context.Context, w *work, node, container string, r apigen.ContainerRequest, revision int64) error {
	for _, m := range r.SharedVolumes {
		id, err := n.newID()
		if err != nil {
			return err
		}
		if err := w.PutSharedVolume(ctx, store.PutSharedVolumeParams{ID: id, NodeID: node, Name: m.Name}); err != nil {
			return err
		}
	}
	if len(r.Volumes) == 0 {
		return nil
	}
	known, err := w.ListContainerVolumes(ctx, &container)
	if err != nil {
		return err
	}
	reported, err := w.ListReportedVolumes(ctx, &node)
	if err != nil {
		return err
	}
	removals, err := w.ListOrphanRemovalsOf(ctx, node)
	if err != nil {
		return err
	}
	has, leaves := map[string]bool{}, map[string]bool{}
	for _, v := range known {
		if v.Remove {
			leaves[v.ID] = true
		} else {
			has[v.Name] = true
		}
	}
	for _, r := range removals {
		leaves[r.ID] = true
	}
	for _, m := range r.Volumes {
		if has[m.Name] {
			continue
		}
		has[m.Name] = true
		name := ownVolumes + container + "-" + m.Name
		id, err := n.newID()
		if err != nil {
			return err
		}
		for _, v := range reported {
			if v.DockerName == name && !v.Shared && !leaves[v.ID] {
				id = v.ID
			}
		}
		if err := w.InsertContainerVolume(ctx, store.InsertContainerVolumeParams{
			ID: id, NodeID: node, ContainerID: container, Name: m.Name, DockerName: name, Consumer: r.Consumer, ChangedRevision: revision,
		}); err != nil {
			return err
		}
	}
	return nil
}

// StartContainer makes a container again that was stopped or has ended, of the same request.
func (n *Nodes) StartContainer(ctx context.Context, id, by string) (apigen.Container, error) {
	return n.changeContainer(ctx, id, func(w *work, c store.Container) error {
		own, err := w.load(ctx, c.ID)
		if err != nil || (onItsWay(own) && !pullFailedNow(own)) {
			return err
		}
		r, err := requestOf(c)
		if err != nil {
			return err
		}
		need := needsOf(r)
		need.asker = askerOf(c.ID, deref(c.Owner), r)
		room, err := w.stays(ctx, c, c.MemoryMb, need, n.now())
		if err != nil {
			return err
		}
		if c.SealedFor != nil && *c.SealedFor != deref(room.SealingKey) {
			return ErrSecretsLost
		}
		n.Log.InfoContext(ctx, "a container is started again", "container", c.ID, "node", c.NodeID, "generation", c.Generation+1, "by", by)
		c.Generation++
		return n.runAgain(ctx, w, c, n.now())
	})
}

// runAgain has a stopped or ended container run, of the same request, with the generation that c has.
func (n *Nodes) runAgain(ctx context.Context, w *work, c store.Container, now time.Time) error {
	r, err := requestOf(c)
	if err != nil {
		return err
	}
	revision, err := w.change(ctx, c.NodeID)
	if err != nil {
		return err
	}
	if err := w.Queries.StartContainer(ctx, store.StartContainerParams{ID: c.ID, Generation: c.Generation, ChangedAt: now, ChangedRevision: revision}); err != nil {
		return err
	}
	return n.ownVolumes(ctx, w, c.NodeID, c.ID, r, revision)
}

// StopContainer stops a container. It keeps its place and its volumes.
func (n *Nodes) StopContainer(ctx context.Context, id, by string) (apigen.Container, error) {
	return n.changeContainer(ctx, id, func(w *work, c store.Container) error {
		if c.Wanted == apigen.ContainerWantedStopped.String() {
			ours, err := w.DeleteMaintenanceStop(ctx, c.ID)
			if ours > 0 {
				n.Log.InfoContext(ctx, "a container that a maintenance has stopped stays stopped", "container", c.ID, "node", c.NodeID, "by", by)
			}
			return err
		}
		revision, err := w.change(ctx, c.NodeID)
		if err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a container is stopped", "container", c.ID, "node", c.NodeID, "by", by)
		return w.Queries.StopContainer(ctx, store.StopContainerParams{ID: c.ID, ChangedAt: n.now(), ChangedRevision: revision})
	})
}

// PutContainerMemory changes the memory of a container, also while it runs. One that takes none now is checked when it starts.
func (n *Nodes) PutContainerMemory(ctx context.Context, id string, memoryMb int32, by string) (apigen.Container, error) {
	if memoryMb < minContainerMemory || memoryMb > maxContainerMemory {
		return apigen.Container{}, Invalid("memoryMb is %d, not %d to %d", memoryMb, minContainerMemory, maxContainerMemory)
	}
	return n.changeContainer(ctx, id, func(w *work, c store.Container) error {
		if memoryMb == c.MemoryMb {
			return nil
		}
		own, err := w.load(ctx, c.ID)
		if err != nil {
			return err
		}
		if takes(own) {
			r, err := requestOf(c)
			if err != nil {
				return err
			}
			if _, err := w.stays(ctx, c, memoryMb, needs{memoryOnly: true, asker: askerOf(c.ID, deref(c.Owner), r)}, n.now()); err != nil {
				return err
			}
		}
		revision, err := w.change(ctx, c.NodeID)
		if err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "the memory of a container is changed", "container", c.ID, "node", c.NodeID, "memoryMb", memoryMb, "before", c.MemoryMb, "by", by)
		if err := w.holdLimit(ctx, c, memoryMb); err != nil {
			return err
		}
		return w.SetContainerMemory(ctx, store.SetContainerMemoryParams{ID: c.ID, MemoryMb: memoryMb, Revision: revision})
	})
}

// GiveUpContainer ends a container and its place. The answer is nil when its node never heard of it: then nothing is left.
func (n *Nodes) GiveUpContainer(ctx context.Context, id, by string) (out *apigen.Container, err error) {
	err = n.work(ctx, func(w *work) error {
		c, err := w.container(ctx, id)
		if err != nil {
			return err
		}
		if c.Wanted != apigen.ContainerWantedEnded.String() {
			gone, err := n.giveUp(ctx, w, c, by)
			if err != nil || gone {
				return err
			}
		}
		view, err := n.containerView(ctx, w.Queries, c.ID)
		out = &view
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (n *Nodes) giveUp(ctx context.Context, w *work, c store.Container, by string) (gone bool, err error) {
	unheard, err := w.unheard(ctx, c)
	if err != nil {
		return false, err
	}
	revision, err := w.change(ctx, c.NodeID)
	if err != nil {
		return false, err
	}
	n.Log.InfoContext(ctx, "a container is given up", "container", c.ID, "node", c.NodeID, "consumer", c.Consumer, "by", by)
	if unheard {
		if err := w.DeleteVolumesOfContainer(ctx, c.ID); err != nil {
			return false, err
		}
		return true, w.DeleteContainer(ctx, c.ID)
	}
	if err := w.EndContainer(ctx, store.EndContainerParams{ID: c.ID, ChangedAt: n.now(), ChangedRevision: revision}); err != nil {
		return false, err
	}
	keep := n.OrphanVolumesFor
	if keep == 0 {
		keep = DefaultOrphanVolumesFor
	}
	return false, w.OrphanVolumes(ctx, store.OrphanVolumesParams{ContainerID: c.ID, ChangedRevision: revision, Now: n.now(), DeleteAt: n.now().Add(keep)})
}

// unheard reports whether no wanted list with the container was ever given to its node, nor anything of it reported from there.
func (w *work) unheard(ctx context.Context, c store.Container) (bool, error) {
	agent, err := w.GetDockerAgent(ctx, c.NodeID)
	if err != nil || agent.ServedRevision >= c.CreatedRevision {
		return false, err
	}
	was, err := w.ListReportedContainers(ctx, &c.ID)
	if err != nil || len(was) > 0 {
		return false, err
	}
	volumes, err := w.ListContainerVolumes(ctx, &c.ID)
	if err != nil {
		return false, err
	}
	reported, err := w.ListReportedVolumes(ctx, &c.NodeID)
	return !slices.ContainsFunc(reported, func(r store.ReportedVolume) bool {
		return slices.ContainsFunc(volumes, func(v store.ContainerVolume) bool { return v.ID == r.ID })
	}), err
}

// RemoveContainerVolume removes a volume of a container that does not need it now.
func (n *Nodes) RemoveContainerVolume(ctx context.Context, id, volume, by string) (apigen.Container, error) {
	return n.changeContainer(ctx, id, func(w *work, c store.Container) error {
		volumes, err := w.ListContainerVolumes(ctx, &c.ID)
		if err != nil {
			return err
		}
		at := slices.IndexFunc(volumes, func(v store.ContainerVolume) bool { return v.Name == volume && !v.Remove })
		if at < 0 {
			return ErrUnknownVolume
		}
		r, err := requestOf(c)
		if err != nil {
			return err
		}
		if c.Wanted == apigen.ContainerWantedRunning.String() && mounts(r, volume) {
			return ErrVolumeInUse
		}
		revision, err := w.change(ctx, c.NodeID)
		if err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a volume of a container is removed", "container", c.ID, "node", c.NodeID, "volume", volume, "id", volumes[at].ID, "by", by)
		return w.RemoveVolume(ctx, store.RemoveVolumeParams{ID: volumes[at].ID, ChangedRevision: revision})
	})
}

func mounts(r apigen.ContainerRequest, volume string) bool {
	return slices.ContainsFunc(r.Volumes, func(m apigen.ContainerMount) bool { return m.Name == volume })
}

// sizeOfSecrets is about what the secrets of a request add to the wanted list, which has them sealed and in base64.
func sizeOfSecrets(r apigen.ContainerRequest) (sum int) {
	for name, value := range r.Secrets {
		sum += len(name) + len(value) + 8
	}
	return sum * 4 / 3
}

func orNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// DefaultOrphanVolumesFor is how long the volumes of a container that was given up are kept.
const DefaultOrphanVolumesFor = 7 * 24 * time.Hour
