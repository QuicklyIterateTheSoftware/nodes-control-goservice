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

// servicesRead is what the views of services are made of.
type servicesRead struct {
	services   []store.Service
	reported   map[string]store.ReportedService // by service, only from its own swarm
	results    map[string]store.ServiceResult   // of the present generation, by service
	versions   []store.ServiceVersion           // the newest of each service first
	managers   []store.ListManagersRow
	machines   []store.ListSwarmNodesRow
	reportedAt map[string]*time.Time // by swarm: the last report of the acting manager
}

// readServices reads one service, or all with nil.
func readServices(ctx context.Context, q *store.Queries, id *string) (out servicesRead, err error) {
	out = servicesRead{reported: map[string]store.ReportedService{}, results: map[string]store.ServiceResult{}, reportedAt: map[string]*time.Time{}}
	if out.services, err = q.ListServices(ctx, id); err != nil {
		return out, err
	}
	home := map[string]string{}
	for _, s := range out.services {
		home[s.ID] = s.SwarmID
	}
	reported, err := q.ListReportedServices(ctx, id)
	if err != nil {
		return out, err
	}
	for _, r := range reported {
		if home[r.ID] == r.SwarmID {
			out.reported[r.ID] = r
		}
	}
	results, err := q.ListPresentResults(ctx, id)
	if err != nil {
		return out, err
	}
	for _, r := range results {
		out.results[r.ServiceID] = r
	}
	if out.versions, err = q.ListServiceVersions(ctx, id); err != nil {
		return out, err
	}
	if out.managers, err = q.ListManagers(ctx, nil); err != nil {
		return out, err
	}
	if out.machines, err = swarmNodes(ctx, q, nil); err != nil {
		return out, err
	}
	swarms, err := q.ListSwarms(ctx)
	if err != nil {
		return out, err
	}
	agents, err := q.ListDockerAgents(ctx)
	for _, s := range swarms {
		for _, a := range agents {
			if a.NodeID == deref(s.ActingNode) {
				out.reportedAt[s.ID] = a.ReportedAt
			}
		}
	}
	return out, err
}

// taskNode is a machine of a swarm as a task names it, also one that the swarm does not have any more.
func (d servicesRead) taskNode(swarm string, id *string) *apigen.ServiceTaskNode {
	if id == nil {
		return nil
	}
	out := apigen.ServiceTaskNode{ID: *id, Hostname: nil, Target: nil}
	for _, m := range d.machines {
		if m.SwarmID == swarm && m.ID == *id {
			out.Hostname, out.Target = &m.Hostname, m.TargetName
		}
	}
	return &out
}

// serviceState is the state of a service and since when it has it. What the manager says of an older generation says
// nothing of this one.
func (d servicesRead) serviceState(s store.Service) (string, time.Time) {
	r, ok := d.reported[s.ID]
	switch {
	case ended(s):
		return apigen.ServiceStateEnding.String(), s.ChangedAt
	case ok && r.Generation >= s.Generation:
		return r.State, r.StateSince
	}
	return apigen.ServiceStateWaiting.String(), s.ChangedAt
}

func (n *Nodes) viewService(s store.Service, d servicesRead) (none apigen.Service, _ error) {
	definition, err := definitionOf(s)
	if err != nil {
		return none, err
	}
	wanted, err := apigen.ParseServiceWanted(s.Wanted)
	if err != nil {
		return none, err
	}
	word, since := d.serviceState(s)
	state, err := apigen.ParseServiceState(word)
	if err != nil {
		return none, err
	}
	out := apigen.Service{ID: s.ID, Consumer: s.Consumer, Swarm: s.SwarmID, Name: s.Name, Application: s.Application, Generation: s.Generation, Image: nil,
		Replicas: s.Replicas, Running: nil, MemoryMb: nil, Environment: map[string]string{}, SecretNames: s.SecretNames, RequestedAt: s.RequestedAt,
		RequestedBy: s.RequestedBy, Wanted: wanted, State: state, LastState: nil, StateSince: since, Problem: nil, Update: nil, Result: nil, VersionBefore: nil, ReportedAt: nil,
		Tasks: nil, Inspect: nil, Live: nil}
	if definition != nil {
		out.Image, out.MemoryMb, out.Environment = &definition.Image, definition.MemoryMb, definition.Environment
		if len(definition.Directories) > 0 {
			out.Directories = definition.Directories
		}
	}
	if out.VersionBefore, err = viewVersion(versionBefore(d.versions, s.ID)); err != nil {
		return none, err
	}
	if r, ok := d.reported[s.ID]; ok && r.Generation >= s.Generation {
		out.Running, out.Problem, out.ReportedAt = &r.Running, r.Problem, d.reportedAt[s.SwarmID]
		if r.UpdateStatus != nil {
			if err := json.Unmarshal(r.UpdateStatus, &out.Update); err != nil {
				return none, err
			}
		}
	}
	if out.Live, err = viewLive(d.reported[s.ID].Live); err != nil { // whatever generation it is of
		return none, err
	}
	if r, ok := d.results[s.ID]; ok {
		v, err := d.viewResult(s.SwarmID, r)
		if err != nil {
			return none, err
		}
		out.Result = &v
	}
	// What was given up is ending wherever its swarm is.
	if away, last := swarmAway(d.managers, s.SwarmID, n.now()); away && !ended(s) {
		before := out.State
		out.LastState, out.State = &before, apigen.ServiceStateSwarmAway
		if last != nil {
			out.StateSince = *last
		}
	}
	return out, nil
}

func (d servicesRead) viewResult(swarm string, r store.ServiceResult) (none apigen.ServiceResult, _ error) {
	operation, err := apigen.ParseServiceOperation(r.Operation)
	if err != nil {
		return none, err
	}
	outcome, err := apigen.ParseServiceOutcome(r.Outcome)
	if err != nil {
		return none, err
	}
	var failed []apigen.ReportedFailedTask
	if err := json.Unmarshal(r.FailedTasks, &failed); err != nil {
		return none, err
	}
	out := apigen.ServiceResult{Generation: r.Generation, Operation: operation, Deployment: r.Deployment, Outcome: outcome, Kept: r.Kept, Reason: r.Reason,
		Problem: r.Problem, FailedTasks: []apigen.ServiceFailedTask{}, ImageDigest: r.ImageDigest, RequestedAt: r.RequestedAt, RequestedBy: r.RequestedBy, At: r.At, HealthySince: r.HealthySince,
		ImageLocal: r.ImageLocal, ReturnsTo: r.ReturnsTo}
	for _, t := range failed {
		out.FailedTasks = append(out.FailedTasks, apigen.ServiceFailedTask{ID: t.ID, Node: d.taskNode(swarm, t.NodeID), State: t.State, Error: t.Error,
			ExitCode: t.ExitCode, Log: t.Log})
	}
	return out, nil
}

// withoutLogs leaves out what is long.
func withoutLogs(r *apigen.ServiceResult) {
	if r == nil {
		return
	}
	for i := range r.FailedTasks {
		r.FailedTasks[i].Log = nil
	}
}

// serviceView is one service, without its inspect document.
func (n *Nodes) serviceView(ctx context.Context, q *store.Queries, id string) (none apigen.Service, _ error) {
	d, err := readServices(ctx, q, &id)
	if err != nil {
		return none, err
	}
	if len(d.services) == 0 {
		return none, ErrUnknownService
	}
	s := d.services[0]
	out, err := n.viewService(s, d)
	if err != nil {
		return none, err
	}
	out.Tasks, err = d.viewTasks(ctx, q, s)
	return out, err
}

// viewTasks are the tasks of a service as Swarm has them, whatever generation they are of, with what the agents of their
// machines say of their containers.
func (d servicesRead) viewTasks(ctx context.Context, q *store.Queries, s store.Service) ([]apigen.ServiceTask, error) {
	out := []apigen.ServiceTask{}
	r, ok := d.reported[s.ID]
	if !ok {
		return out, nil
	}
	var tasks []apigen.ReportedTask
	if err := json.Unmarshal(r.Tasks, &tasks); err != nil {
		return nil, err
	}
	containers, err := q.ListTaskContainers(ctx, nil)
	if err != nil {
		return nil, err
	}
	for _, t := range tasks {
		v := apigen.ServiceTask{ID: t.ID, Slot: t.Slot, Node: d.taskNode(s.SwarmID, t.NodeID), Wanted: t.Wanted, State: t.State, Since: t.Since, Error: t.Error,
			Image: t.Image, Container: t.Container, Deployment: t.Deployment, Health: apigen.ContainerHealthNone, ExitCode: t.ExitCode, OutOfMemory: false}
		if i := slices.IndexFunc(containers, func(c store.TaskContainer) bool { return c.Task == t.ID }); i >= 0 {
			c := containers[i]
			if v.Health, err = apigen.ParseContainerHealth(c.Health); err != nil {
				return nil, err
			}
			v.OutOfMemory = c.OutOfMemory
			if v.ExitCode == nil {
				v.ExitCode = c.ExitCode
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// Services are those of a swarm and of a consumer, or all with "". They come without tasks and logs.
func (n *Nodes) Services(ctx context.Context, swarm, consumer string) ([]apigen.Service, error) {
	out := []apigen.Service{}
	err := n.read(ctx, func(q *store.Queries) error {
		if swarm != "" {
			found, err := findSwarm(ctx, q, swarm)
			if err != nil {
				return err
			}
			swarm = found.ID
		}
		d, err := readServices(ctx, q, nil)
		if err != nil {
			return err
		}
		for _, s := range d.services {
			if swarm != "" && s.SwarmID != swarm || consumer != "" && s.Consumer != consumer {
				continue
			}
			v, err := n.viewService(s, d)
			if err != nil {
				return err
			}
			withoutLogs(v.Result)
			out = append(out, v)
		}
		return nil
	})
	return out, err
}

// Service is one service with the inspect document, or null.
func (n *Nodes) Service(ctx context.Context, rawID string) (out apigen.Service, err error) {
	id, ok := containerID(rawID)
	if !ok {
		return out, ErrUnknownService
	}
	err = n.read(ctx, func(q *store.Queries) error {
		if out, err = n.serviceView(ctx, q, id); err != nil {
			return err
		}
		out.Inspect = json.RawMessage("null")
		document, err := q.GetServiceInspect(ctx, store.GetServiceInspectParams{SwarmID: out.Swarm, ID: id})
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

// ServiceResults are what became of the last generations of a service, the newest first, or of those with a deployment.
func (n *Nodes) ServiceResults(ctx context.Context, id, deployment string) ([]apigen.ServiceResult, error) {
	out := []apigen.ServiceResult{}
	err := n.read(ctx, func(q *store.Queries) error {
		s, err := service(ctx, q, id)
		if err != nil {
			return err
		}
		var d servicesRead
		if d.machines, err = swarmNodes(ctx, q, &s.SwarmID); err != nil {
			return err
		}
		results, err := q.ListServiceResults(ctx, s.ID)
		if err != nil {
			return err
		}
		for _, r := range results {
			if deployment != "" && deref(r.Deployment) != deployment {
				continue
			}
			v, err := d.viewResult(s.SwarmID, r)
			if err != nil {
				return err
			}
			out = append(out, v)
		}
		return nil
	})
	return out, err
}
