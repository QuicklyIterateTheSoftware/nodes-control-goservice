package nodes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	maxSwarmNodes  = 1000
	maxTasks       = 1000 // of a service
	maxFailedTasks = 3
	maxTaskLog     = 6 << 10 // bytes
	maxSwarmWord   = 64      // an id, or one of Docker's words
)

var swarmID = regexp.MustCompile(`^[0-9A-Za-z]{1,64}$`)

func shortened(s string, most int) string { return deref(oneLine(&s, most)) }

// cleanSwarm checks what a report says of a swarm, as cleanReport does with the rest.
func cleanSwarm(r *apigen.AgentContainerReport) error {
	if len(r.VolumeNames) > maxReportedThings || len(r.ContainerNetworks) > maxReportedThings || len(r.TaskContainers) > maxReportedThings {
		return Invalid("more than %d volumeNames, containerNetworks or taskContainers", maxReportedThings)
	}
	if r.VolumeNames != nil { // nil is an agent from before
		r.VolumeNames = slices.DeleteFunc(r.VolumeNames, func(name string) bool { return !printable(name, 255) })
		slices.Sort(r.VolumeNames)
		r.VolumeNames = slices.Compact(r.VolumeNames)
	}
	if r.ContainerNetworks != nil { // nil is an agent from before nodes-106
		r.ContainerNetworks = slices.DeleteFunc(r.ContainerNetworks, func(name string) bool { return !printable(name, 255) })
		slices.Sort(r.ContainerNetworks)
		r.ContainerNetworks = slices.Compact(r.ContainerNetworks)
	}
	if r.Docker != nil {
		r.Docker.SwarmNodeID = oneLine(r.Docker.SwarmNodeID, maxSwarmWord)
	}
	seen := map[string]bool{}
	for i := range r.TaskContainers {
		c := &r.TaskContainers[i]
		c.ID, c.Task, c.State = shortened(c.ID, 128), shortened(c.Task, maxSwarmWord), shortened(c.State, 32)
		if c.ID == "" || seen[c.ID] {
			return Invalid("a container of a task has no id, or is listed twice")
		}
		seen[c.ID] = true
		if c.Health.IsZero() {
			c.Health = apigen.ContainerHealthNone
		}
	}
	s := r.Swarm
	switch {
	case s == nil:
		return nil
	case !swarmID.MatchString(s.ID):
		return Invalid("the id of the swarm is not 1 to 64 letters and digits")
	case s.Managers < 0 || s.Revision < 0:
		return Invalid("the swarm has a negative number")
	case s.Nodes == nil || s.UpstreamDns == nil || s.Unmanaged == nil || s.Services == nil:
		return Invalid("nodes, upstreamDns, unmanaged or services of the swarm is missing; [] is none")
	case len(s.Nodes) > maxSwarmNodes || len(s.UpstreamDns) > 16 || len(s.Unmanaged) > maxReportedThings || len(s.Services) > maxReportedThings:
		return Invalid("the swarm has more than %d nodes, 16 DNS servers or %d services", maxSwarmNodes, maxReportedThings)
	}
	seen = map[string]bool{}
	for i := range s.Nodes {
		m := &s.Nodes[i]
		m.ID, m.Hostname, m.Role = shortened(m.ID, maxSwarmWord), shortened(m.Hostname, 255), shortened(m.Role, 32)
		m.State, m.Availability, m.ChangedAt = shortened(m.State, 32), shortened(m.Availability, 32), moment(m.ChangedAt)
		if m.ID == "" || seen[m.ID] {
			return Invalid("a node of the swarm has no id, or is listed twice")
		}
		seen[m.ID] = true
	}
	s.Abilities = slices.DeleteFunc(s.Abilities, func(word string) bool { return !printable(word, maxSwarmWord) })
	slices.Sort(s.Abilities)
	s.Abilities = slices.Compact(s.Abilities)
	s.Abilities = s.Abilities[:min(len(s.Abilities), maxAbilities)]
	for i := range s.UpstreamDns {
		s.UpstreamDns[i] = shortened(s.UpstreamDns[i], maxSwarmWord)
	}
	seen = map[string]bool{}
	for i := range s.Unmanaged {
		u := &s.Unmanaged[i]
		u.Name, u.Application, u.Image = shortened(u.Name, 255), shortened(u.Application, 255), shortened(u.Image, 512)
		u.Live = cleanLive(u.Live)
		if u.Name == "" || seen[u.Name] {
			return Invalid("a service in unmanaged has no name, or is listed twice")
		}
		seen[u.Name] = true
	}
	s.Services = slices.DeleteFunc(s.Services, func(v apigen.ReportedService) bool { return !isUUID(v.ID) })
	seen = map[string]bool{}
	for i := range s.Services {
		v := &s.Services[i]
		if seen[v.ID] {
			return Invalid("the service %s is listed twice", v.ID)
		}
		seen[v.ID] = true
		if err := cleanService(v); err != nil {
			return err
		}
	}
	return nil
}

func cleanService(v *apigen.ReportedService) error {
	switch {
	case v.State.IsZero():
		return Invalid("the service %s has no state", v.ID)
	case v.Generation < 0 || v.Replicas < 0 || v.Running < 0:
		return Invalid("the service %s has a negative number", v.ID)
	case v.InspectHash != nil && !hashForm.MatchString(*v.InspectHash):
		return Invalid("the inspectHash of the service %s is not 64 hexadecimal digits", v.ID)
	case len(v.Tasks) > maxTasks:
		return Invalid("the service %s has more than %d tasks", v.ID, maxTasks)
	}
	v.Name, v.Image, v.Live = shortened(v.Name, 255), shortened(v.Image, 512), cleanLive(v.Live)
	v.Consumer, v.Problem = oneLine(v.Consumer, 128), oneLine(v.Problem, maxContainerProblem)
	if u := v.Update; u != nil {
		u.State, u.StartedAt, u.Message = shortened(u.State, maxSwarmWord), moment(u.StartedAt), oneLine(u.Message, maxContainerProblem)
	}
	v.Tasks = list(v.Tasks)
	for i := range v.Tasks {
		t := &v.Tasks[i]
		t.ID, t.NodeID, t.Wanted, t.State = shortened(t.ID, maxSwarmWord), oneLine(t.NodeID, maxSwarmWord), shortened(t.Wanted, 32), shortened(t.State, 32)
		t.Since, t.Error, t.Image, t.Container = moment(t.Since), oneLine(t.Error, maxContainerProblem), shortened(t.Image, 512), oneLine(t.Container, 128)
		t.Deployment = oneLine(t.Deployment, maxDeployment)
	}
	r := v.Result
	if r == nil {
		return nil
	}
	if r.Outcome.IsZero() || r.Generation < 0 {
		return Invalid("the result of the service %s has no outcome, or a negative generation", v.ID)
	}
	r.Reason, r.Problem, r.ImageDigest, r.At = oneLine(r.Reason, maxSwarmWord), oneLine(r.Problem, maxContainerProblem), oneLine(r.ImageDigest, 512), moment(r.At)
	r.HealthySince = moment(r.HealthySince)
	r.FailedTasks = list(r.FailedTasks[:min(len(r.FailedTasks), maxFailedTasks)])
	for i := range r.FailedTasks {
		t := &r.FailedTasks[i]
		t.ID, t.NodeID, t.State = shortened(t.ID, maxSwarmWord), oneLine(t.NodeID, maxSwarmWord), shortened(t.State, 32)
		t.Error, t.Log = oneLine(t.Error, maxContainerProblem), endOf(t.Log)
	}
	return nil
}

// endOf is the end of a log, as it can be stored. Its lines stay lines.
func endOf(log *string) *string {
	if log == nil {
		return nil
	}
	clean := strings.ReplaceAll(strings.ToValidUTF8(*log, ""), "\x00", "")
	if len(clean) > maxTaskLog {
		clean = clean[len(clean)-maxTaskLog:]
		for len(clean) > 0 && !utf8.RuneStart(clean[0]) {
			clean = clean[1:]
		}
	}
	return orNil(clean)
}

// takeSwarm takes over what a report says of the node's swarm. Every manager says what the swarm is; of the services only
// the one that acts does, as the others may be behind.
func (n *Nodes) takeSwarm(ctx context.Context, w *work, was store.DockerAgent, r apigen.AgentContainerReport) error {
	node := was.NodeID
	_, before, err := dataNodes(ctx, w.Queries)
	if err != nil {
		return err
	}
	actedFor, err := actsFor(ctx, w.Queries, node)
	if err != nil {
		return err
	}
	facts, err := n.takeMember(ctx, w, was, r)
	if err != nil {
		return err
	}
	s, err := swarmOf(ctx, w.Queries, node)
	if err != nil {
		return err
	}
	if s != nil {
		if err := n.decideActing(ctx, w, s); err != nil {
			return err
		}
		if facts != nil && facts.ID == s.ID && deref(s.ActingNode) == node {
			if err := n.takeServices(ctx, w, node, *facts); err != nil {
				return err
			}
		}
	}
	for _, row := range w.killed { // now that the services of the same report are stored: a task can have come and gone since the last one
		if err := n.taskKilled(ctx, w, row); err != nil {
			return err
		}
	}
	if actsNow, err := actsFor(ctx, w.Queries, node); err != nil {
		return err
	} else if actsNow != actedFor {
		if _, err := w.change(ctx, node); err != nil {
			return err
		}
	}
	// Where the data of a service is stands in the list of whoever acts, and any node can bring news of it.
	_, after, err := dataNodes(ctx, w.Queries)
	if err != nil {
		return err
	}
	for manager := range before {
		if _, ok := after[manager]; !ok {
			after[manager] = nil
		}
	}
	for manager, now := range after {
		if !slices.Equal(now, before[manager]) {
			if _, err := w.change(ctx, manager); err != nil {
				return err
			}
		}
	}
	return nil
}

// takeMember notes which machine of which swarm the node is. What it returns is what the node says of the swarm, with the
// revision that counts, or nil: it is no manager, or Swarm does not answer it.
func (n *Nodes) takeMember(ctx context.Context, w *work, was store.DockerAgent, r apigen.AgentContainerReport) (*apigen.ReportedSwarm, error) {
	node := was.NodeID
	manager := r.Docker.Swarm == apigen.DockerSwarmManager
	id := r.Docker.SwarmNodeID
	switch {
	case r.VolumeNames == nil: // an agent from before nodes-14, which would leave the services undone
		id = nil
	case id == nil && manager:
		id = was.SwarmNodeID // Swarm does not answer: it is where it was
	}
	to := store.SetDockerSwarmParams{NodeID: node, SwarmNodeID: id, SwarmAnswers: false, ServicesRevision: was.ServicesRevision,
		VolumeNames: list(r.VolumeNames), UpstreamDns: list(was.UpstreamDns), ServiceAbilities: list(was.ServiceAbilities), ContainerNetworks: r.ContainerNetworks}
	var facts *apigen.ReportedSwarm
	if manager && id != nil && r.Swarm != nil {
		facts = r.Swarm
		if facts.Revision > was.WantedRevision {
			facts.Revision = 0 // of a list that this database never made
		}
		to.SwarmAnswers, to.ServicesRevision, to.UpstreamDns, to.ServiceAbilities = true, facts.Revision, facts.UpstreamDns, list(facts.Abilities)
	}
	if err := w.SetDockerSwarm(ctx, to); err != nil {
		return nil, err
	}
	if (was.ContainerNetworks == nil) != (to.ContainerNetworks == nil) || !slices.Equal(was.ContainerNetworks, to.ContainerNetworks) ||
		was.DockerVersion == nil || !same(was.SwarmNodeID, id) {
		w.tell = true
	}
	if err := n.takeTaskContainers(ctx, w, was, r.TaskContainers); err != nil || facts == nil {
		return nil, err
	}
	if err := w.PutSwarm(ctx, store.PutSwarmParams{ID: facts.ID, Managers: facts.Managers}); err != nil {
		return nil, err
	}
	keep := []string{}
	for _, m := range facts.Nodes {
		keep = append(keep, m.ID)
		if err := w.PutSwarmNode(ctx, store.PutSwarmNodeParams{SwarmID: facts.ID, ID: m.ID, Hostname: m.Hostname, Role: m.Role, State: m.State,
			Availability: m.Availability, ChangedAt: m.ChangedAt}); err != nil {
			return nil, err
		}
	}
	return facts, w.DeleteSwarmNodes(ctx, store.DeleteSwarmNodesParams{SwarmID: facts.ID, Keep: keep})
}

func (n *Nodes) takeTaskContainers(ctx context.Context, w *work, was store.DockerAgent, reported []apigen.TaskContainer) error {
	node := was.NodeID
	rows := []store.TaskContainer{}
	for _, c := range reported {
		rows = append(rows, store.TaskContainer{NodeID: node, ID: c.ID, Task: c.Task, State: c.State, Health: c.Health.String(), ExitCode: c.ExitCode, OutOfMemory: c.OutOfMemory})
	}
	slices.SortFunc(rows, func(a, b store.TaskContainer) int { return strings.Compare(a.ID, b.ID) })
	before, err := w.ListTaskContainers(ctx, &node)
	if err != nil {
		return err
	}
	slices.SortFunc(before, func(a, b store.TaskContainer) int { return strings.Compare(a.ID, b.ID) }) // as Postgres may sort in another way
	if slices.EqualFunc(before, rows, func(a, b store.TaskContainer) bool {
		return a.ID == b.ID && a.Task == b.Task && a.State == b.State && a.Health == b.Health && same(a.ExitCode, b.ExitCode) && a.OutOfMemory == b.OutOfMemory
	}) {
		return nil
	}
	for _, row := range rows {
		known := slices.ContainsFunc(before, func(b store.TaskContainer) bool { return b.ID == row.ID && b.OutOfMemory })
		if row.OutOfMemory && !known && was.ReportedAt != nil { // nobody knows how old it is in the first report of a node
			w.killed = append(w.killed, row)
		}
	}
	if err := w.DeleteTaskContainers(ctx, node); err != nil {
		return err
	}
	for _, row := range rows {
		if err := w.InsertTaskContainer(ctx, store.InsertTaskContainerParams(row)); err != nil {
			return err
		}
	}
	return nil
}

// takeServices takes over what the acting manager says of the services.
func (n *Nodes) takeServices(ctx context.Context, w *work, node string, facts apigen.ReportedSwarm) error {
	if err := n.setLive(ctx, w.Queries, node, facts); err != nil {
		return err
	}
	if err := takeUnmanaged(ctx, w, facts.ID, facts.Unmanaged); err != nil {
		return err
	}
	rows, err := w.ListReportedServicesOf(ctx, facts.ID)
	if err != nil {
		return err
	}
	before := map[string]store.ReportedService{}
	for _, row := range rows {
		before[row.ID] = row
	}
	reported, keep := map[string]apigen.ReportedService{}, []string{}
	for _, v := range facts.Services {
		reported[v.ID] = v
		keep = append(keep, v.ID)
		var was *store.ReportedService
		if row, ok := before[v.ID]; ok {
			was = &row
		}
		if err := n.takeService(ctx, w, facts.ID, was, v); err != nil {
			return err
		}
	}
	if err := w.DeleteReportedServices(ctx, store.DeleteReportedServicesParams{SwarmID: facts.ID, Keep: keep}); err != nil {
		return err
	}
	services, err := w.ListServicesOf(ctx, facts.ID)
	if err != nil {
		return err
	}
	changed := false // the wanted list
	for _, s := range services {
		v, ok := reported[s.ID]
		if ok {
			news, err := n.takeProgress(ctx, w, s, v)
			if err != nil {
				return err
			}
			changed = changed || news
		}
		if ended(s) && s.ChangedRevision <= facts.Revision && (!ok || v.State == apigen.ReportedServiceStateGone) {
			n.Log.InfoContext(ctx, "a service is gone from here", "service", s.ID, "swarm", s.SwarmID, "name", deref(s.Name), "wanted", s.Wanted)
			if err := w.DeleteService(ctx, s.ID); err != nil {
				return err
			}
			changed = true
		}
	}
	removals, err := w.ListOrphanRemovalsOf(ctx, node)
	if err != nil {
		return err
	}
	for _, o := range removals {
		v, ok := reported[o.ID]
		if o.Kind != apigen.OrphanKindService.String() || o.Revision > facts.Revision || ok && v.State != apigen.ReportedServiceStateGone {
			continue
		}
		if err := w.DeleteOrphanRemoval(ctx, store.DeleteOrphanRemovalParams{NodeID: node, Kind: o.Kind, ID: o.ID}); err != nil {
			return err
		}
		changed = true
	}
	if changed {
		_, err = w.change(ctx, node)
	}
	return err
}

func takeUnmanaged(ctx context.Context, w *work, swarm string, reported []apigen.ReportedUnmanagedService) error {
	rows := []store.UnmanagedService{}
	for _, u := range reported {
		live, err := liveRow(u.Live)
		if err != nil {
			return err
		}
		rows = append(rows, store.UnmanagedService{SwarmID: swarm, Name: u.Name, Application: u.Application, Image: u.Image, Live: live})
	}
	before, err := w.ListUnmanagedServices(ctx, &swarm)
	if err != nil {
		return err
	}
	byName := func(a, b store.UnmanagedService) int { return strings.Compare(a.Name, b.Name) }
	slices.SortFunc(rows, byName)
	slices.SortFunc(before, byName)
	if slices.EqualFunc(before, rows, func(a, b store.UnmanagedService) bool {
		return a.Name == b.Name && a.Application == b.Application && a.Image == b.Image && bytes.Equal(a.Live, b.Live)
	}) {
		return nil
	}
	if err := w.DeleteUnmanagedServices(ctx, swarm); err != nil {
		return err
	}
	for _, row := range rows {
		if err := w.InsertUnmanagedService(ctx, store.InsertUnmanagedServiceParams(row)); err != nil {
			return err
		}
	}
	return nil
}

// takeService writes what is new of one service.
func (n *Nodes) takeService(ctx context.Context, w *work, swarm string, was *store.ReportedService, v apigen.ReportedService) error {
	v.Result = nil // it is stored by itself, and only while it is wanted
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(raw)
	if was != nil && bytes.Equal(was.ContentHash, sum[:]) {
		return nil
	}
	row := store.PutReportedServiceParams{SwarmID: swarm, ID: v.ID, Name: v.Name, Consumer: v.Consumer, Generation: v.Generation, State: v.State.String(),
		StateSince: n.now(), Problem: v.Problem, Image: v.Image, Replicas: v.Replicas, Running: v.Running, UpdateStatus: nil, Tasks: nil,
		InspectHash: v.InspectHash, FirstSeenAt: n.now(), ContentHash: sum[:], Live: nil}
	if was != nil {
		row.FirstSeenAt = was.FirstSeenAt
		if was.State == row.State && was.Generation == row.Generation {
			row.StateSince = was.StateSince
		}
	}
	if v.Update != nil {
		if row.UpdateStatus, err = json.Marshal(v.Update); err != nil {
			return err
		}
	}
	if row.Tasks, err = json.Marshal(v.Tasks); err != nil {
		return err
	}
	if row.Live, err = liveRow(v.Live); err != nil {
		return err
	}
	return w.PutReportedService(ctx, row)
}

// takeProgress takes over how far the generations of a service are, and says whether the wanted list has news of it.
func (n *Nodes) takeProgress(ctx context.Context, w *work, s store.Service, v apigen.ReportedService) (news bool, err error) {
	r := v.Result
	if !s.Begun && (v.Generation == s.Generation || r != nil && r.Generation == s.Generation) {
		if err := w.SetServiceBegun(ctx, s.ID); err != nil {
			return false, err
		}
		news = true
	}
	if r == nil {
		return news, nil
	}
	if r.Outcome == apigen.ServiceOutcomePending {
		_, err := w.SetServiceProgress(ctx, store.SetServiceProgressParams{ServiceID: s.ID, Generation: r.Generation, HealthySince: r.HealthySince, ImageLocal: r.ImageLocal})
		return news, err
	}
	healthy := r.Outcome == apigen.ServiceOutcomeHealthy
	taken := healthy && s.Name == nil && r.Generation == s.Generation
	if taken {
		if v.Name == "" {
			return news, nil // nothing can be done with it before the agent says what it is called
		}
		var refused *Refusal
		if err := w.nameFree(ctx, s.SwarmID, v.Name); errors.As(err, &refused) {
			problem := "another entry has the name " + v.Name + " in this swarm: hand this one back"
			healthy, taken, r.Outcome, r.Reason, r.Problem = false, false, apigen.ServiceOutcomeFailed, orNil("refused"), &problem
		} else if err != nil {
			return false, err
		}
	}
	failed, err := json.Marshal(r.FailedTasks)
	if err != nil {
		return false, err
	}
	at := n.now()
	if r.At != nil {
		at = *r.At
	}
	since := r.HealthySince
	if !healthy {
		since = nil
	}
	settled, err := w.SettleService(ctx, store.SettleServiceParams{ServiceID: s.ID, Generation: r.Generation, Outcome: r.Outcome.String(), Kept: r.Kept,
		Reason: r.Reason, Problem: r.Problem, FailedTasks: failed, ImageDigest: r.ImageDigest, At: at, HealthySince: since, ImageLocal: r.ImageLocal})
	if err != nil || settled == 0 { // it is decided already, and stays what it is
		return news, err
	}
	n.Log.InfoContext(ctx, "a generation of a service is decided", "service", s.ID, "swarm", s.SwarmID, "name", v.Name, "generation", r.Generation,
		"outcome", r.Outcome, "kept", r.Kept, "reason", deref(r.Reason))
	if healthy && s.SpecGeneration != nil && *s.SpecGeneration == r.Generation {
		result, err := w.GetServiceResult(ctx, store.GetServiceResultParams{ServiceID: s.ID, Generation: r.Generation})
		if err != nil {
			return false, err
		}
		if err := w.versionHealthy(ctx, s, result, r.Kept); err != nil {
			return false, err
		}
	}
	if taken {
		return true, w.SetServiceTaken(ctx, store.SetServiceTakenParams{ID: s.ID, Name: &v.Name, Replicas: v.Replicas})
	}
	return true, nil
}

// PutServiceInspect keeps the inspect document of a service that its node reports as the acting manager.
func (n *Nodes) PutServiceInspect(ctx context.Context, agent Agent, rawID, hash string, document []byte) error {
	id, ok := containerID(rawID)
	if !ok {
		return ErrUnknownService
	}
	document, hash, err := inspected(document, hash)
	if err != nil {
		return err
	}
	err = n.signedBy(ctx, agent, func(q *store.Queries) error {
		if err := q.DockerCalled(ctx, store.DockerCalledParams{NodeID: agent.id, Now: n.now()}); err != nil {
			return err
		}
		stored, err := q.PutServiceInspect(ctx, store.PutServiceInspectParams{ActingNode: &agent.id, ID: id, Hash: hash, Document: document, MemoryBytes: memoryLimitOf(document)})
		if err == nil && stored == 0 {
			return ErrUnknownService
		}
		return err
	})
	if err == nil {
		n.tellLive() // the memory limit in it counts for the allotment
	}
	return err
}
