package nodes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	maxReportedThings   = 10000 // containers, and volumes
	maxAgentAbilities   = 100
	maxContainerProblem = 1000
)

var hashForm = regexp.MustCompile(`^[0-9a-f]{64}$`)

// oneLine makes a text of a machine fit for an answer: Docker's errors have several lines. It is nil for an empty one.
func oneLine(s *string, most int) *string {
	if s == nil {
		return nil
	}
	clean := []rune(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return ' '
	}, strings.TrimSpace(strings.ToValidUTF8(*s, ""))))
	return orNil(string(clean[:min(len(clean), most)]))
}

// moment is a time of a machine as it is stored, nil when it cannot be real: Docker has the year 1 for never.
func moment(t *time.Time) *time.Time {
	if t == nil || !sane(*t) {
		return nil
	}
	at := t.UTC().Truncate(time.Microsecond)
	return &at
}

func isUUID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

// cleanReport checks a report, and leaves out what has a label that nobody here made.
func cleanReport(r *apigen.AgentContainerReport) error {
	switch {
	case !agentVersion.MatchString(r.AgentVersion):
		return Invalid("agentVersion is %.20q, and neither a release such as 2026.1224.93000 nor dev", r.AgentVersion)
	case !validKey(r.SealingKey):
		return Invalid("sealingKey is not 44 characters of base64")
	case r.Revision < 0:
		return Invalid("revision is %d", r.Revision)
	case r.Docker != nil && (r.Docker.Swarm.IsZero() || !printable(r.Docker.Version, 64) || !printable(r.Docker.Architecture, 64)):
		return Invalid("docker lacks its version, swarm or architecture")
	case r.Memory != nil && (r.Memory.UsedBytes < 0 || r.Memory.OwnBytes < 0):
		return Invalid("memory has a negative number")
	case r.Containers == nil || r.Volumes == nil:
		return Invalid("containers or volumes is missing; [] is none")
	case len(r.Containers) > maxReportedThings || len(r.Volumes) > maxReportedThings:
		return Invalid("more than %d containers or volumes", maxReportedThings)
	}
	health, err := cleanHealth(r.Health)
	if err != nil {
		return err
	}
	r.Health = health
	r.Abilities = slices.DeleteFunc(r.Abilities, func(word string) bool { return !printable(word, 64) })
	slices.Sort(r.Abilities)
	r.Abilities = slices.Compact(r.Abilities)
	r.Abilities = r.Abilities[:min(len(r.Abilities), maxAgentAbilities)]
	r.Containers = slices.DeleteFunc(r.Containers, func(c apigen.ReportedContainer) bool { return !isUUID(c.ID) })
	r.Volumes = slices.DeleteFunc(r.Volumes, func(v apigen.ReportedVolume) bool { return !isUUID(v.ID) })
	seen := map[string]bool{}
	for i := range r.Containers {
		c := &r.Containers[i]
		switch {
		case seen[c.ID]:
			return Invalid("the container %s is listed twice", c.ID)
		case c.State.IsZero():
			return Invalid("the container %s has no state", c.ID)
		case c.Generation < 0 || c.MemoryUsedBytes != nil && *c.MemoryUsedBytes < 0:
			return Invalid("the container %s has a negative number", c.ID)
		case c.Pull != nil && (c.Pull.Layers < 0 || c.Pull.LayersDone < 0 || c.Pull.Bytes < 0 || c.Pull.BytesDone < 0):
			return Invalid("the pull of the container %s has a negative number", c.ID)
		case c.LimitMb != nil && *c.LimitMb < 1 || c.LimitChange != nil && (*c.LimitChange < 1 || c.LimitMb == nil):
			return Invalid("the container %s has a memory limit that cannot be", c.ID)
		case c.InspectHash != nil && !hashForm.MatchString(*c.InspectHash):
			return Invalid("the inspectHash of the container %s is not 64 hexadecimal digits", c.ID)
		}
		seen[c.ID] = true
		if c.Health.IsZero() {
			c.Health = apigen.ContainerHealthNone
		}
		c.Consumer, c.Problem, c.ImageDigest = oneLine(c.Consumer, 128), oneLine(c.Problem, maxContainerProblem), oneLine(c.ImageDigest, 512)
		c.StartedAt, c.FinishedAt = moment(c.StartedAt), moment(c.FinishedAt)
	}
	seen = map[string]bool{}
	for i := range r.Volumes {
		v := &r.Volumes[i]
		if seen[v.ID] {
			return Invalid("the volume %s is listed twice", v.ID)
		}
		if v.SizeBytes != nil && *v.SizeBytes < 0 {
			return Invalid("the volume %s has a negative size", v.ID)
		}
		seen[v.ID] = true
		v.Name, v.DockerName, v.Consumer = deref(oneLine(&v.Name, 255)), deref(oneLine(&v.DockerName, 255)), oneLine(v.Consumer, 128)
	}
	return nil
}

// ReportContainers takes over what the second process of a node's agent says of its Docker. The answer are the containers
// and services whose inspect document is missing here. A report that repeats the last one notes the call and nothing else,
// unless another manager has to act now.
func (n *Nodes) ReportContainers(ctx context.Context, agent Agent, r apigen.AgentContainerReport) (missing apigen.AgentContainerReportAnswer, _ error) {
	missing = apigen.AgentContainerReportAnswer{Inspect: []string{}, InspectServices: []string{}}
	if err := cleanReport(&r); err != nil {
		return missing, err
	}
	if err := cleanSwarm(&r); err != nil {
		return missing, err
	}
	if err := cleanSubnets(r.Subnets); err != nil {
		return missing, err
	}
	if err := cleanCleanup(r.Cleanup); err != nil {
		return missing, err
	}
	if err := cleanMirror(r.Mirror); err != nil {
		return missing, err
	}
	if err := cleanManaged(r.Managed); err != nil {
		return missing, err
	}
	if err := cleanBackupStore(r.BackupStore); err != nil {
		return missing, err
	}
	looked := n.looked(r.Managed)
	raw, err := json.Marshal(r)
	if err != nil {
		return missing, err
	}
	if r.ContainerNetworks != nil && len(r.ContainerNetworks) == 0 {
		// json.Marshal omits both nil and [] because of omitempty, but nil (pre-nodes-106 agent) and [] (upgraded agent) differ in DB.
		raw = append(raw, 1)
	}
	sum := sha256.Sum256(raw)
	same, due := false, false
	inspects := func(q *store.Queries) error {
		if r.Docker == nil {
			return nil
		}
		ids, err := q.ListMissingInspects(ctx, agent.id)
		if err != nil {
			return err
		}
		missing.Inspect = append(missing.Inspect, ids...)
		if r.Swarm == nil {
			return nil
		}
		ids, err = q.ListMissingServiceInspects(ctx, &agent.id)
		missing.InspectServices = append(missing.InspectServices, ids...)
		return err
	}
	if err := n.dockerCalled(ctx, agent); err != nil { // and its row is there from now on
		return missing, err
	}
	err = n.signedBy(ctx, agent, func(q *store.Queries) error {
		was, err := q.GetDockerAgent(ctx, agent.id)
		if same = err == nil && bytes.Equal(was.ReportHash, sum[:]); !same {
			return err
		}
		if err := q.SetDockerSame(ctx, store.SetDockerSameParams{NodeID: agent.id, Now: n.now()}); err != nil {
			return err
		}
		if looked != nil && r.Docker != nil { // else the list was not taken over
			if err := q.SetManagedLooked(ctx, store.SetManagedLookedParams{NodeID: agent.id, Looked: *looked}); err != nil {
				return err
			}
		}
		if due, err = n.switchDue(ctx, q, agent.id); err != nil {
			return err
		}
		return inspects(q)
	})
	if err == nil && due {
		err = n.work(ctx, func(w *work) error { return n.decideFor(ctx, w, agent.id) })
	}
	if err == nil && same && r.Docker != nil && r.Swarm != nil {
		err = n.setLive(ctx, store.New(n.Pool), agent.id, *r.Swarm) // not in the transaction above, which has the row of the node: others take the two in another order
	}
	if err != nil || same {
		return missing, err
	}
	err = n.work(ctx, func(w *work) error {
		if err := hold(ctx, w.Queries, agent); err != nil {
			return err
		}
		if err := n.takeReport(ctx, w, agent.id, r, looked, sum[:]); err != nil {
			return err
		}
		if err := n.takeCleanup(ctx, w, agent.id, r.Cleanup); err != nil { // also while Docker is silent
			return err
		}
		if err := n.takeCleanupRun(ctx, w, agent.id, r.Cleanup); err != nil {
			return err
		}
		if err := n.takeMirror(ctx, w, agent.id, r.Mirror); err != nil {
			return err
		}
		if err := n.takeBackupStore(ctx, w, agent.id, r.BackupStore); err != nil {
			return err
		}
		return inspects(w.Queries)
	})
	return missing, err
}

func (n *Nodes) takeReport(ctx context.Context, w *work, node string, r apigen.AgentContainerReport, looked *time.Time, hash []byte) error {
	was, err := w.GetDockerAgent(ctx, node)
	if err != nil {
		return err
	}
	swarm := apigen.DockerSwarmNone
	if r.Docker != nil {
		swarm = r.Docker.Swarm
	}
	changed := was.ReportedAt == nil || (was.DockerVersion != nil) != (r.Docker != nil) || was.Swarm != swarm.String()
	if r.Docker != nil && !changed { // kvm and architecture are what it last knew while Docker is away
		changed = was.Kvm != r.Docker.Kvm || ptrOr(was.Architecture) != r.Docker.Architecture
	}
	news, err := n.takeHealth(ctx, w, was, r)
	if err != nil {
		return err
	}
	if changed || news {
		// The node shows other capabilities. Only an agent said so, so it is told with the next event.
		if err := w.PutUntold(ctx, store.PutUntoldParams{NodeID: node, Change: string(changeReport), Hurry: false}); err != nil {
			return err
		}
	}
	if r.Docker == nil { // what it says of the rest is what it last knew, so nothing can be gone
		if was.SwarmNodeID != nil && was.DockerVersion != nil {
			w.tell = true
		}
		if err := w.SetDockerSilent(ctx, store.SetDockerSilentParams{NodeID: node, ReportHash: hash, Now: n.now()}); err != nil {
			return err
		}
		if err := w.SetSwarmSilent(ctx, node); err != nil {
			return err
		}
		if err := n.takeManaged(ctx, w, node, nil, nil, was.ReportedAt); err != nil { // the list is not of now either
			return err
		}
		if err := n.takeSubnets(ctx, w, was, r); err != nil {
			return err
		}
		return n.decideFor(ctx, w, node)
	}
	applied := r.Revision
	if applied > was.WantedRevision {
		applied = 0 // of a list that this database never made: it is an older one that was restored
	}
	if err := w.SetDockerReport(ctx, store.SetDockerReportParams{NodeID: node, ReportHash: hash, AgentVersion: &r.AgentVersion, SealingKey: &r.SealingKey,
		DockerVersion: &r.Docker.Version, Swarm: swarm.String(), Kvm: r.Docker.Kvm, Architecture: &r.Docker.Architecture, AppliedRevision: applied,
		Directories: is(r.Directories), Abilities: append([]string{}, r.Abilities...), MemoryOthersBytes: othersOf(r.Memory), Now: n.now()}); err != nil {
		return err
	}
	if err := n.takeContainers(ctx, w, node, r.Containers, applied); err != nil {
		return err
	}
	if err := n.takeVolumes(ctx, w, node, r.Volumes); err != nil {
		return err
	}
	if err := n.forgetGone(ctx, w, node, r, applied); err != nil {
		return err
	}
	if err := n.takeSwarm(ctx, w, was, r); err != nil {
		return err
	}
	if err := n.takeManaged(ctx, w, node, r.Managed, looked, was.ReportedAt); err != nil {
		return err
	}
	return n.takeSubnets(ctx, w, was, r) // after the swarm, whose range it may have
}

// othersOf is what uses memory beside the containers of the wanted list, nil when the agent has not measured it.
func othersOf(m *apigen.ReportedMemory) *int64 {
	if m == nil {
		return nil
	}
	others := max(m.UsedBytes-m.OwnBytes, 0)
	return &others
}

// takeContainers writes what is new only: most of a report repeats the last one.
func (n *Nodes) takeContainers(ctx context.Context, w *work, node string, reported []apigen.ReportedContainer, applied int64) error {
	rows, err := w.ListReportedContainersOf(ctx, node)
	if err != nil {
		return err
	}
	before := map[string]store.ReportedContainer{}
	for _, row := range rows {
		before[row.ID] = row
	}
	late, err := w.beforeTheChange(ctx, node, rows, applied)
	if err != nil {
		return err
	}
	keep := []string{}
	for _, c := range reported {
		keep = append(keep, c.ID)
		row := store.ReportedContainer{NodeID: node, ID: c.ID, Generation: c.Generation, Consumer: c.Consumer, State: c.State.String(), StateSince: n.now(),
			Health: c.Health.String(), StartedAt: c.StartedAt, FinishedAt: c.FinishedAt, ExitCode: c.ExitCode, OutOfMemory: c.OutOfMemory,
			ImageDigest: c.ImageDigest, MemoryUsedBytes: c.MemoryUsedBytes, Problem: c.Problem, InspectHash: c.InspectHash, FirstSeenAt: n.now(),
			LimitMb: c.LimitMb, LimitChange: c.LimitChange, PullFailed: is(c.PullFailed)}
		if c.Pull != nil {
			if row.Pull, err = json.Marshal(c.Pull); err != nil {
				return err
			}
		}
		was, ok := before[c.ID]
		if ok {
			row.FirstSeenAt = was.FirstSeenAt
			keepLimit(was, &row, late[c.ID])
			if was.State == row.State && was.Generation == row.Generation {
				row.StateSince = was.StateSince
			}
			if same, err := sameContainer(was, row, c.Pull); err != nil {
				return err
			} else if same {
				continue
			}
			err = n.containerKilled(ctx, w, &was, row)
		} else {
			err = n.containerKilled(ctx, w, nil, row)
		}
		if err != nil {
			return err
		}
		if c.State == apigen.ReportedContainerStateExited || c.State == apigen.ReportedContainerStateFailed {
			// Once its agent has heard of a stop, it says stopped of every container. So this one had ended before that.
			if err := w.ForgetMaintenanceStop(ctx, store.ForgetMaintenanceStopParams{ID: c.ID, NodeID: node, Generation: c.Generation}); err != nil {
				return err
			}
		}
		if err := w.PutReportedContainer(ctx, store.PutReportedContainerParams(row)); err != nil {
			return err
		}
	}
	return w.DeleteReportedContainers(ctx, store.DeleteReportedContainersParams{NodeID: node, Keep: keep})
}

func sameContainer(a, b store.ReportedContainer, pull *apigen.ContainerPull) (bool, error) {
	var was *apigen.ContainerPull // Postgres writes the JSON in its own way
	if a.Pull != nil {
		if err := json.Unmarshal(a.Pull, &was); err != nil {
			return false, err
		}
	}
	return a.Generation == b.Generation && a.State == b.State && a.Health == b.Health && a.OutOfMemory == b.OutOfMemory && a.PullFailed == b.PullFailed && same(a.Consumer, b.Consumer) &&
		sameTime(a.StartedAt, b.StartedAt) && sameTime(a.FinishedAt, b.FinishedAt) && same(a.ExitCode, b.ExitCode) && same(a.ImageDigest, b.ImageDigest) &&
		same(a.MemoryUsedBytes, b.MemoryUsedBytes) && same(a.Problem, b.Problem) && same(a.InspectHash, b.InspectHash) && same(a.LimitMb, b.LimitMb) &&
		same(a.LimitChange, b.LimitChange) && same(was, pull), nil
}

func same[T comparable](a, b *T) bool { return a == b || a != nil && b != nil && *a == *b }

func sameTime(a, b *time.Time) bool { return a == b || a != nil && b != nil && a.Equal(*b) }

func (n *Nodes) takeVolumes(ctx context.Context, w *work, node string, reported []apigen.ReportedVolume) error {
	rows, err := w.ListReportedVolumes(ctx, &node)
	if err != nil {
		return err
	}
	before := map[string]store.ReportedVolume{}
	for _, row := range rows {
		before[row.ID] = row
	}
	keep := []string{}
	for _, v := range reported {
		keep = append(keep, v.ID)
		if b, ok := before[v.ID]; ok && b.Name == v.Name && b.DockerName == v.DockerName && b.Shared == v.Shared && same(b.Consumer, v.Consumer) && same(b.SizeBytes, v.SizeBytes) {
			continue
		}
		if err := w.PutReportedVolume(ctx, store.PutReportedVolumeParams{NodeID: node, ID: v.ID, Name: v.Name, DockerName: v.DockerName,
			Consumer: v.Consumer, Shared: v.Shared, SizeBytes: v.SizeBytes, FirstSeenAt: n.now()}); err != nil {
			return err
		}
	}
	return w.DeleteReportedVolumes(ctx, store.DeleteReportedVolumesParams{NodeID: node, Keep: keep})
}

// forgetGone deletes what was to go and is gone: the node has carried out a list with that change, and does not report the
// thing any more. A report of an older list says nothing, as the thing may still come from that one.
func (n *Nodes) forgetGone(ctx context.Context, w *work, node string, r apigen.AgentContainerReport, applied int64) error {
	there := map[string]bool{}
	for _, c := range r.Containers {
		there[c.ID] = c.State != apigen.ReportedContainerStateGone
	}
	for _, v := range r.Volumes {
		there[v.ID] = true
	}
	shorter := false // the wanted list
	containers, err := w.ListContainersOf(ctx, node)
	if err != nil {
		return err
	}
	for _, c := range containers {
		if c.Wanted == apigen.ContainerWantedEnded.String() && c.ChangedRevision <= applied && !there[c.ID] {
			n.Log.InfoContext(ctx, "a container is gone", "container", c.ID, "node", node)
			if err := w.DeleteContainer(ctx, c.ID); err != nil {
				return err
			}
			shorter = true
		}
	}
	volumes, err := w.ListContainerVolumesOf(ctx, node)
	if err != nil {
		return err
	}
	var gone []string
	for _, v := range volumes {
		if (v.Remove || v.OrphanedAt != nil) && v.ChangedRevision <= applied && !there[v.ID] {
			gone = append(gone, v.ID)
			shorter = shorter || v.Remove
		}
	}
	if gone != nil {
		if err := w.DeleteVolumes(ctx, gone); err != nil {
			return err
		}
	}
	removals, err := w.ListOrphanRemovalsOf(ctx, node)
	if err != nil {
		return err
	}
	for _, o := range removals {
		if o.Kind == apigen.OrphanKindService.String() { // those have a revision of their own
			continue
		}
		if o.Revision <= applied && !there[o.ID] {
			if err := w.DeleteOrphanRemoval(ctx, store.DeleteOrphanRemovalParams{NodeID: node, Kind: o.Kind, ID: o.ID}); err != nil {
				return err
			}
			shorter = true
		}
	}
	if shorter {
		_, err = w.change(ctx, node)
	}
	return err
}

// PutInspect keeps the inspect document of a container that its node reports. hash is the one of the report, or "".
func (n *Nodes) PutInspect(ctx context.Context, agent Agent, rawID, hash string, document []byte) error {
	id, ok := containerID(rawID)
	if !ok {
		return ErrUnknownContainer
	}
	document, hash, err := inspected(document, hash)
	if err != nil {
		return err
	}
	return n.signedBy(ctx, agent, func(q *store.Queries) error {
		if err := q.DockerCalled(ctx, store.DockerCalledParams{NodeID: agent.id, Now: n.now()}); err != nil {
			return err
		}
		stored, err := q.PutInspect(ctx, store.PutInspectParams{NodeID: agent.id, ID: id, Hash: hash, Document: document})
		if err == nil && stored == 0 {
			return ErrUnknownContainer
		}
		return err
	})
}

// inspected checks an inspect document, and gives it the hash that the call did not have.
func inspected(document []byte, hash string) ([]byte, string, error) {
	document = bytes.TrimSpace(document)
	if !bytes.HasPrefix(document, []byte("{")) {
		return nil, "", Invalid("the inspect document is no JSON object")
	}
	if hash == "" {
		sum := sha256.Sum256(document)
		hash = hex.EncodeToString(sum[:])
	}
	if !hashForm.MatchString(hash) {
		return nil, "", Invalid("Inspect-Hash is not 64 hexadecimal digits")
	}
	return document, hash, nil
}

func ptrOr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
