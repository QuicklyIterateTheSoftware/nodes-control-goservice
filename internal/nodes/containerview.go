package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// containersRead is what the views of containers are made of.
type containersRead struct {
	containers []store.Container
	reported   map[string]store.ReportedContainer // by container, only from its own node
	volumes    map[string][]store.ContainerVolume // by container
	sizes      map[string]*int64                  // by volume
	rooms      map[string]store.ListRoomsRow
	agents     map[string]store.DockerAgent
	maintained []store.ListMaintenanceStopsRow
}

// readContainersOf reads one container, or all with nil.
func readContainersOf(ctx context.Context, q *store.Queries, id *string) (out containersRead, err error) {
	out = containersRead{nil, map[string]store.ReportedContainer{}, map[string][]store.ContainerVolume{}, map[string]*int64{},
		map[string]store.ListRoomsRow{}, map[string]store.DockerAgent{}, nil}
	if out.containers, err = q.ListContainers(ctx, id); err != nil {
		return out, err
	}
	if slices.ContainsFunc(out.containers, func(c store.Container) bool { return c.Wanted == apigen.ContainerWantedStopped.String() }) {
		if out.maintained, err = q.ListMaintenanceStops(ctx); err != nil {
			return out, err
		}
	}
	home := map[string]string{}
	for _, c := range out.containers {
		home[c.ID] = c.NodeID
	}
	reported, err := q.ListReportedContainers(ctx, id)
	if err != nil {
		return out, err
	}
	for _, r := range reported {
		if home[r.ID] == r.NodeID {
			out.reported[r.ID] = r
		}
	}
	volumes, err := q.ListContainerVolumes(ctx, id)
	if err != nil {
		return out, err
	}
	for _, v := range volumes {
		if !v.Remove {
			out.volumes[v.ContainerID] = append(out.volumes[v.ContainerID], v)
		}
	}
	sizes, err := q.ListReportedVolumes(ctx, nil)
	if err != nil {
		return out, err
	}
	for _, v := range sizes {
		out.sizes[v.ID] = v.SizeBytes
	}
	rooms, err := q.ListRooms(ctx)
	if err != nil {
		return out, err
	}
	for _, r := range rooms {
		out.rooms[r.ID] = r
	}
	agents, err := q.ListDockerAgents(ctx)
	for _, a := range agents {
		out.agents[a.NodeID] = a
	}
	return out, err
}

// stateOf is the state of a container and since when it has it: what is wanted, and what its node says of this very
// generation. What it says of an older one says nothing of this.
func (d containersRead) stateOf(c store.Container) (string, time.Time) {
	r, ok := d.reported[c.ID]
	ok = ok && r.Generation == c.Generation
	switch {
	case c.Wanted == apigen.ContainerWantedEnded.String():
		return "ending", c.ChangedAt
	case c.Wanted == apigen.ContainerWantedStopped.String() && ok && busy(r.State):
		return "stopping", c.ChangedAt
	case ok:
		return r.State, r.StateSince
	case c.Wanted == apigen.ContainerWantedStopped.String() && !d.stillThere(c) && d.agents[c.NodeID].AppliedRevision >= c.ChangedRevision:
		return "stopped", c.ChangedAt // before it was ever made
	}
	return "waiting", c.ChangedAt
}

// stillThere reports whether an older generation of a container is running.
func (d containersRead) stillThere(c store.Container) bool {
	r, ok := d.reported[c.ID]
	return ok && busy(r.State)
}

func (n *Nodes) viewContainer(c store.Container, d containersRead) (none apigen.Container, _ error) {
	request, err := requestOf(c)
	if err != nil {
		return none, err
	}
	wanted, err := apigen.ParseContainerWanted(c.Wanted)
	if err != nil {
		return none, err
	}
	word, since := d.stateOf(c)
	state, err := apigen.ParseContainerState(word)
	if err != nil {
		return none, err
	}
	room := d.rooms[c.NodeID]
	out := apigen.Container{
		ID: c.ID, Consumer: c.Consumer, Reference: c.Reference, Job: request.Job, Node: apigen.NodeRef{ID: c.NodeID, Target: room.TargetName}, MemoryMb: c.MemoryMb,
		Generation: c.Generation, Image: request.Image, Environment: request.Environment, SecretNames: c.SecretNames, Volumes: []apigen.ContainerVolume{},
		RequestedAt: c.RequestedAt, RequestedBy: c.RequestedBy, Wanted: wanted, State: state, LastState: nil, StateSince: since,
		StartedAt: nil, FinishedAt: nil, ExitCode: nil, OutOfMemory: false, Health: apigen.ContainerHealthNone, Problem: nil, Pull: nil,
		ImageDigest: nil, MemoryUsedBytes: nil, ReportedAt: nil, MemoryChange: c.MemoryChange, MemoryInForce: nil, MemoryWaits: nil, Inspect: nil,
	}
	if slices.ContainsFunc(d.maintained, func(m store.ListMaintenanceStopsRow) bool { return m.ID == c.ID }) {
		yes := true
		out.StoppedByMaintenance = &yes
	}
	if out.Environment == nil {
		out.Environment = map[string]string{}
	}
	for _, v := range d.volumes[c.ID] {
		out.Volumes = append(out.Volumes, apigen.ContainerVolume{ID: v.ID, Name: v.Name, DockerName: v.DockerName, Mounted: mounts(request, v.Name), SizeBytes: d.sizes[v.ID]})
	}
	if r, ok := d.reported[c.ID]; ok && r.Generation == c.Generation {
		out.StartedAt, out.FinishedAt, out.ExitCode, out.OutOfMemory = r.StartedAt, r.FinishedAt, r.ExitCode, r.OutOfMemory
		out.Problem, out.ImageDigest, out.MemoryUsedBytes, out.ReportedAt = r.Problem, r.ImageDigest, r.MemoryUsedBytes, d.agents[c.NodeID].ReportedAt
		if r.PullFailed {
			yes := true
			out.PullFailed = &yes
		}
		if out.Health, err = apigen.ParseContainerHealth(r.Health); err != nil {
			return none, err
		}
		out.MemoryWaits = memoryWaits(c, r)
		if r.LimitMb != nil && !isHeld(r) {
			out.MemoryInForce = &apigen.MemoryInForce{MemoryMb: *r.LimitMb, Change: r.LimitChange}
			if r.LimitChange != nil && *r.LimitChange > c.MemoryChange {
				out.MemoryInForce.Change = nil // of a database that was newer than this one
			}
		}
		if r.Pull != nil {
			if err := json.Unmarshal(r.Pull, &out.Pull); err != nil {
				return none, err
			}
		}
	}
	// What was given up is ending wherever its node is.
	if isAway(room, n.now()) && wanted != apigen.ContainerWantedEnded {
		last := out.State
		out.LastState, out.State = &last, apigen.ContainerStateNodeAway
		if room.LastCallAt != nil {
			out.StateSince = *room.LastCallAt
		}
	}
	return out, nil
}

// containerView is one container, without its inspect document.
func (n *Nodes) containerView(ctx context.Context, q *store.Queries, id string) (none apigen.Container, _ error) {
	d, err := readContainersOf(ctx, q, &id)
	if err != nil {
		return none, err
	}
	if len(d.containers) == 0 {
		return none, ErrUnknownContainer
	}
	return n.viewContainer(d.containers[0], d)
}

// Containers are those of a node and of a consumer, or all with "".
func (n *Nodes) Containers(ctx context.Context, node, consumer string) ([]apigen.Container, error) {
	out := []apigen.Container{}
	err := n.read(ctx, func(q *store.Queries) error {
		if node != "" {
			found, err := find(ctx, q, node)
			if err != nil {
				return err
			}
			node = found.ID
		}
		d, err := readContainersOf(ctx, q, nil)
		if err != nil {
			return err
		}
		for _, c := range d.containers {
			if node != "" && c.NodeID != node || consumer != "" && c.Consumer != consumer {
				continue
			}
			v, err := n.viewContainer(c, d)
			if err != nil {
				return err
			}
			out = append(out, v)
		}
		return nil
	})
	return out, err
}

// Container is one container with the inspect document of its present generation, or null.
func (n *Nodes) Container(ctx context.Context, rawID string) (out apigen.Container, err error) {
	id, ok := containerID(rawID)
	if !ok {
		return out, ErrUnknownContainer
	}
	err = n.read(ctx, func(q *store.Queries) error {
		if out, err = n.containerView(ctx, q, id); err != nil {
			return err
		}
		out.Inspect = json.RawMessage("null")
		document, err := q.GetInspect(ctx, store.GetInspectParams{NodeID: out.Node.ID, ID: id, Generation: out.Generation})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err == nil {
			out.Inspect = document
		}
		return err
	})
	return out, err
}
