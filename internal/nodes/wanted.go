package nodes

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const wantedVersion = 1

// containerNetwork is the Docker network that each node has for its containers.
const containerNetwork = "nodes-containers"

// TaggedWanted is a wanted list and the tag of its content.
type TaggedWanted struct {
	List apigen.WantedList
	Tag  string
	// swarm is the one that the node acts for, "" for none.
	swarm string
}

// wantedList is what the Docker of the agent's node is to run.
func (n *Nodes) wantedList(ctx context.Context, q *store.Queries, node string) (out TaggedWanted, err error) {
	list := apigen.WantedList{Version: wantedVersion, Revision: 0, Network: apigen.WantedNetwork{ID: node, Name: containerNetwork},
		Containers: []apigen.WantedContainer{}, Services: []apigen.WantedService{}, Removals: []apigen.WantedRemoval{}, Logs: []apigen.LogQuestion{}, NewSwarm: nil, Cleanup: n.wantedCleanup()}
	agent, err := q.GetDockerAgent(ctx, node) // there is one: it has called
	if err != nil {
		return out, err
	}
	list.Revision = agent.WantedRevision
	volumes, err := q.ListContainerVolumesOf(ctx, node)
	if err != nil {
		return out, err
	}
	shared, err := q.ListSharedVolumes(ctx, node)
	if err != nil {
		return out, err
	}
	containers, err := q.ListContainersOf(ctx, node)
	if err != nil {
		return out, err
	}
	for _, c := range containers {
		v, err := wantedContainer(c, volumes, shared)
		if err != nil {
			return out, err
		}
		list.Containers = append(list.Containers, v)
	}
	if out.swarm, err = actsFor(ctx, q, node); err != nil {
		return out, err
	}
	if list.Services, err = wantedServices(ctx, q, out.swarm, node); err != nil {
		return out, err
	}
	if out.swarm != "" {
		networks, keep, err := neededNetworks(ctx, q, out.swarm, node, n.now())
		if err != nil {
			return out, err
		}
		if keep && agent.ContainerNetworks == nil {
			// An agent from before nodes-106 does not know keepNetworks: leaving networks nil keeps all of them.
			list.Cleanup.Networks = nil
		} else {
			list.Cleanup.Networks = networks
			if keep {
				yes := true
				list.Cleanup.KeepNetworks = &yes
			}
		}
	}
	if list.Cleanup.Run, err = wantedRun(ctx, q, agent, n.now()); err != nil {
		return out, err
	}
	for _, v := range volumes {
		if v.Remove {
			list.Removals = append(list.Removals, apigen.WantedRemoval{Kind: apigen.OrphanKindVolume, ID: v.ID})
		}
	}
	removals, err := q.ListOrphanRemovalsOf(ctx, node)
	if err != nil {
		return out, err
	}
	for _, r := range removals {
		kind, err := apigen.ParseOrphanKind(r.Kind)
		if err != nil {
			return out, err
		}
		list.Removals = append(list.Removals, apigen.WantedRemoval{Kind: kind, ID: r.ID})
	}
	questions, err := q.ListLogQuestionsOf(ctx, node)
	if err != nil {
		return out, err
	}
	for _, l := range questions {
		list.Logs = append(list.Logs, apigen.LogQuestion{ID: l.ID, Container: l.ContainerID, Cursor: l.Cursor, Limit: l.Lines})
	}
	if list.ServiceLogs, err = serviceLogQuestions(ctx, q, node); err != nil {
		return out, err
	}
	if list.Comparisons, err = serviceQuestions(ctx, q, node); err != nil {
		return out, err
	}
	if list.NewSwarm, err = wantedSwarm(ctx, q, node); err != nil {
		return out, err
	}
	shares, err := q.ListShares(ctx)
	if err != nil {
		return out, err
	}
	if s := shareOf(shares, node); s != nil {
		sharePorts, err := q.ListSharePortsOf(ctx, node)
		if err != nil {
			return out, err
		}
		list.Shares = wantedShares(*s, restrictedPortNumsOf(sharePorts, node))
	}
	if list.Mirror, err = n.wantedMirror(ctx, q, node); err != nil {
		return out, err
	}
	if list.BackupStore, err = n.wantedBackupStore(ctx, q, node); err != nil {
		return out, err
	}
	if n.Terminals != nil && slices.Contains(agent.Abilities, "terminal") {
		if terms := n.Terminals.WantedFor(node); len(terms) > 0 {
			list.Terminals = terms
		}
	}
	list.WatchUntil = n.use.watched(n.now())
	raw, err := json.Marshal(list)
	sum := sha256.Sum256(raw)
	out.List, out.Tag = list, `"`+hex.EncodeToString(sum[:16])+`"`
	return out, err
}

func wantedContainer(c store.Container, volumes []store.ContainerVolume, shared []store.SharedVolume) (out apigen.WantedContainer, err error) {
	r, err := requestOf(c)
	if err != nil {
		return out, err
	}
	wanted, err := apigen.ParseContainerWanted(c.Wanted)
	if err != nil {
		return out, err
	}
	restart := apigen.WantedRestart{Policy: apigen.ContainerRestartPolicyNo, MaximumRetries: 0}
	if r.Restart != nil {
		restart.Policy = r.Restart.Policy
		if r.Restart.MaximumRetries != nil {
			restart.MaximumRetries = *r.Restart.MaximumRetries
		}
	}
	timeout := int32(defaultStopTimeout)
	if r.StopTimeoutSeconds != nil {
		timeout = *r.StopTimeoutSeconds
	}
	out = apigen.WantedContainer{ID: c.ID, Generation: c.Generation, Wanted: wanted, Consumer: c.Consumer, MemoryMb: c.MemoryMb, MemoryChange: c.MemoryChange,
		SecretNames: c.SecretNames, Sealed: nil, SealedFor: c.SealedFor,
		Spec: apigen.WantedSpec{Image: r.Image, Entrypoint: r.Entrypoint, Command: r.Command, WorkingDirectory: orNil(r.WorkingDirectory), User: orNil(r.User),
			Groups: append([]string{}, r.Groups...), Environment: r.Environment, Network: orNil(r.Network), Devices: append([]apigen.ContainerDevice{}, r.Devices...),
			Restart: restart, Init: is(r.Init), SharedMemoryMb: r.SharedMemoryMb, StopTimeoutSeconds: timeout, DropCapabilities: is(r.DropCapabilities),
			NoNewPrivileges: is(r.NoNewPrivileges), ImageBuilds: is(r.ImageBuilds), Volumes: []apigen.WantedMount{}, SharedVolumes: []apigen.WantedMount{},
			Directories: []apigen.WantedDirectory{}},
	}
	if out.Spec.Environment == nil {
		out.Spec.Environment = map[string]string{}
	}
	if c.Sealed != nil {
		text := base64.StdEncoding.EncodeToString(c.Sealed)
		out.Sealed = &text
	}
	for _, m := range r.Volumes {
		for _, v := range volumes { // of a container that does not run, one may be removed already
			if v.ContainerID == c.ID && v.Name == m.Name && !v.Remove {
				out.Spec.Volumes = append(out.Spec.Volumes, wantedMount(v.ID, v.DockerName, m))
			}
		}
	}
	for _, m := range r.SharedVolumes {
		for _, v := range shared {
			if v.Name == m.Name {
				out.Spec.SharedVolumes = append(out.Spec.SharedVolumes, wantedMount(v.ID, v.Name, m))
			}
		}
	}
	// Left out without them, so the list of such a container is as it always was.
	out.Spec.Tmpfs = r.Tmpfs
	if r.SwapMb != nil && *r.SwapMb > 0 {
		out.Spec.SwapMb = r.SwapMb
	}
	if is(r.ProcessSandbox) {
		out.Spec.ProcessSandbox = r.ProcessSandbox
	}
	if is(r.KeepOnPullFailure) {
		out.Spec.KeepOnPullFailure = r.KeepOnPullFailure
	}
	for _, d := range r.Directories {
		var wd apigen.WantedDirectory
		if d.Name != "" {
			managed := true
			wd = apigen.WantedDirectory{
				Source:   "/srv/" + r.Project + "/" + r.Component + "/" + d.Name,
				Path:     d.Path,
				ReadOnly: is(d.ReadOnly),
				Create:   true,
				Managed:  &managed,
			}
		} else {
			wd = apigen.WantedDirectory{Source: d.Source, Path: d.Path, ReadOnly: is(d.ReadOnly), Create: is(d.Create)}
		}
		if is(d.Cache) {
			cache := true
			wd.Cache = &cache
		}
		out.Spec.Directories = append(out.Spec.Directories, wd)
	}
	return out, nil
}

func wantedMount(id, dockerName string, m apigen.ContainerMount) apigen.WantedMount {
	return apigen.WantedMount{ID: id, Name: m.Name, DockerName: dockerName, Path: m.Path, ReadOnly: is(m.ReadOnly), Subpath: orNil(m.Subpath)}
}

// Wanted is the wanted list for the second process of an agent. Like Peers it waits up to wait for one with another tag than
// known, and is nil when there is none.
func (n *Nodes) Wanted(ctx context.Context, agent Agent, known string, wait time.Duration) (*TaggedWanted, error) {
	if err := n.dockerCalled(ctx, agent); err != nil {
		return nil, err
	}
	timer := time.NewTimer(min(wait, MaxWait))
	defer timer.Stop()
	for {
		changed, stopping := n.workload.wait()
		var found TaggedWanted
		err := n.read(ctx, func(q *store.Queries) error {
			node, err := q.GetNode(ctx, agent.id)
			if errors.Is(err, pgx.ErrNoRows) || err == nil && keysOf(node) != agent.keys {
				return ErrAgentRefused // removed, or replaced by another machine
			}
			if err == nil {
				found, err = n.wantedList(ctx, q, agent.id)
			}
			return err
		})
		if err != nil {
			return nil, err
		}
		if found.Tag != known {
			return n.serve(ctx, agent)
		}
		if stopping {
			return nil, nil
		}
		select {
		case <-changed:
		case <-timer.C:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// serve reads the list that goes out, and notes that the node knows it, in one step: whoever gives a container up at the same
// time either comes first, and the list does not have it, or sees that the node has heard of it.
func (n *Nodes) serve(ctx context.Context, agent Agent) (*TaggedWanted, error) {
	dbtx, err := n.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer dbtx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // after a commit there is nothing to roll back
	q := store.New(dbtx)
	if _, err := q.ShareWorkload(ctx); err != nil {
		return nil, err
	}
	if err := hold(ctx, q, agent); err != nil {
		return nil, err
	}
	out, err := n.wantedList(ctx, q, agent.id)
	if err != nil {
		return nil, err
	}
	if err := q.SetServedRevision(ctx, agent.id); err != nil {
		return nil, err
	}
	if len(out.List.Services) > 0 {
		if err := q.SetServicesServed(ctx, out.swarm); err != nil {
			return nil, err
		}
	}
	return &out, dbtx.Commit(ctx)
}

// dockerCalled notes that the second process of a node was here. It is not the node's last contact, which is that of the
// process that has the tunnels.
func (n *Nodes) dockerCalled(ctx context.Context, agent Agent) error {
	return n.signedBy(ctx, agent, func(q *store.Queries) error {
		return q.DockerCalled(ctx, store.DockerCalledParams{NodeID: agent.id, Now: n.now()})
	})
}
