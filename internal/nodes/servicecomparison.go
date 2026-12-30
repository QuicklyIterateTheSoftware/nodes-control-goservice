package nodes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	// abilityCompare is what an agent calls it that it answers a ServiceQuestion.
	abilityCompare = "compare"
	maxAbilities   = 64
	maxChanges     = 10000
	maxProblems    = 1000
)

var (
	errAgentTooOld = refusal("agent-too-old", "the agent of the swarm's acting manager cannot compare a definition yet: ask again when it is updated")
	errSwarmAway   = refusal("node-away", "the acting manager of the swarm cannot be asked now: its agent has not called for a minute, or there is none")
)

// CompareService asks the acting manager what a definition would change. The question is part of its wanted list, as one about logs is, and nothing else changes.
// callerProject and service are the caller as in PutService, and replaces has the names of the services that the caller removes before it requests this one, with commas between them.
func (n *Nodes) CompareService(ctx context.Context, r apigen.ServiceRequest, replaces, callerProject, service string) (none apigen.ServiceComparison, _ error) {
	if err := validService(r); err != nil {
		return none, err
	}
	project, err := n.serviceDirectoryAccess(r, callerProject, service)
	if err != nil {
		return none, err
	}
	question, err := n.newID()
	if err != nil {
		return none, err
	}
	stranger, err := n.newID()
	if err != nil {
		return none, err
	}
	wait := n.LogWait
	if wait == 0 {
		wait = defaultLogWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	out, node := apigen.ServiceComparison{Swarm: "", Name: r.Name, Service: nil, Found: nil, Changes: []apigen.ServiceChange{}, ReplacesTasks: nil, Problems: []string{}, Problem: nil, Room: nil}, ""
	var dirConflicts []string
	replacesList := slices.DeleteFunc(strings.Split(replaces, ","), func(name string) bool { return name == "" })
	err = n.work(ctx, func(w *work) error {
		swarm, err := findSwarm(ctx, w.Queries, r.Swarm)
		if err != nil {
			return err
		}
		out.Swarm = swarm.ID
		manager, err := w.whoCompares(ctx, swarm, n.now())
		if err != nil {
			return err
		}
		if len(r.Directories) > 0 && !slices.Contains(manager.ServiceAbilities, abilityServiceDirectories) {
			return errAgentNoDirectories
		}
		node = manager.NodeID
		asked, err := n.asIfRequested(ctx, w, swarm, manager, r, project, stranger)
		if err != nil {
			return err
		}
		if asked.ID != stranger {
			out.Service = &asked.ID
		}
		if dirConflicts, err = w.directoryConflicts(ctx, swarm.ID, asked.ID, *asked.Definition, replacesList); err != nil {
			return err
		}
		if out.Room, err = n.roomFor(ctx, w, out.Service, askedOf("", service, swarm.ID, *asked.Definition), replacesList); err != nil {
			return err
		}
		raw, err := json.Marshal(asked)
		if err != nil {
			return err
		}
		// The agent refuses a list that is too large, with all that is in it. Nothing of this swarm is left out of the sum, as the question comes beside it.
		if err := w.fits(ctx, store.Service{ID: stranger, SwarmID: swarm.ID}, int64(len(raw))); err != nil {
			return err
		}
		if _, err := w.change(ctx, node); err != nil {
			return err
		}
		return w.InsertServiceQuestion(ctx, store.InsertServiceQuestionParams{ID: question, NodeID: node, Service: raw, AskedAt: n.now()})
	})
	if err != nil {
		return none, err
	}
	raw, err := n.awaitComparison(ctx, question, timer.C)
	// The question leaves the wanted list, also when the caller has gone.
	if err := n.dropComparison(context.WithoutCancel(ctx), question, node); err != nil {
		n.Log.WarnContext(ctx, "a question about a definition stays for a minute", "error", err)
	}
	if err != nil {
		return none, err
	}
	var answer apigen.ReportedComparison
	if err := json.Unmarshal(raw, &answer); err != nil {
		return none, err
	}
	if out.Problem = answer.Problem; out.Problem == nil {
		out.Found, out.ReplacesTasks, out.Changes, out.Problems = &answer.Found, &answer.ReplacesTasks, answer.Changes, append(answer.Problems, dirConflicts...)
	}
	return out, nil
}

// roomFor is what serviceRoom would say to a request for this definition once the services that it replaces are gone. known is the service here with its name.
func (n *Nodes) roomFor(ctx context.Context, w *work, known *string, r askedService, replaces []string) (*apigen.ServiceRoom, error) {
	r.replaces = slices.DeleteFunc(slices.Clone(replaces), func(name string) bool { return name == "" }) // a takeover that is not done has no name either
	if !slices.Contains(r.replaces, r.name) {                                                            // else it comes with an id of its own, and has nothing of the other one
		id, owner, err := w.whoHas(ctx, known, r.swarm, r.name)
		switch {
		case errors.Is(err, ErrServiceEnded): // that one goes before the name is free
			r.replaces = append(r.replaces, r.name)
		case err != nil:
			return nil, err
		default:
			r.id, r.owner = id, or(owner, r.owner)
		}
	}
	no, err := n.serviceRoom(ctx, w, r)
	switch {
	case err != nil:
		return nil, err
	case no == nil:
		return &apigen.ServiceRoom{Free: true, Code: nil, Message: nil, Node: nil}, nil
	}
	return &apigen.ServiceRoom{Free: false, Code: &no.Code, Message: &no.Message, Node: &no.Node}, nil
}

// whoHas is the service with a name in a swarm: one that is known here, or an orphan, else "". ErrServiceEnded is of one that is being removed.
func (w *work) whoHas(ctx context.Context, known *string, swarm, name string) (id string, owner *string, _ error) {
	if known != nil {
		s, err := w.GetService(ctx, *known)
		if err == nil && ended(s) {
			err = ErrServiceEnded
		}
		return s.ID, s.Owner, err
	}
	reported, err := w.ListReportedServices(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	i := slices.IndexFunc(reported, func(r store.ReportedService) bool { return r.SwarmID == swarm && r.Name == name && there(r) })
	if i < 0 {
		return "", nil, nil
	}
	_, err = w.leftOf(ctx, reported[i].ID)
	return reported[i].ID, nil, err
}

// whoCompares is the acting manager of a swarm, when its agent can be asked now.
func (w *work) whoCompares(ctx context.Context, s store.Swarm, now time.Time) (none store.DockerAgent, _ error) {
	if s.ActingNode == nil {
		return none, errSwarmAway
	}
	agent, err := w.GetDockerAgent(ctx, *s.ActingNode)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return none, errSwarmAway
	case err != nil:
		return none, err
	case !fresh(agent.LastCallAt, now) || !agent.SwarmAnswers:
		return none, errSwarmAway
	case !slices.Contains(agent.ServiceAbilities, abilityCompare):
		return none, errAgentTooOld
	}
	return agent, nil
}

// asIfRequested is a definition as the wanted list would have it. A service that is unknown here gets the id stranger.
func (n *Nodes) asIfRequested(ctx context.Context, w *work, swarm store.Swarm, manager store.DockerAgent, r apigen.ServiceRequest, project, stranger string) (none apigen.WantedService, _ error) {
	var node *string
	if r.Node != "" {
		found, err := memberOf(ctx, w.Queries, swarm.ID, r.Node)
		if err != nil {
			return none, err
		}
		node = &found
	}
	d := define(r, project, swarm.ID, node)
	v := apigen.WantedService{ID: stranger, Generation: 1, Operation: apigen.ServiceOperationDeploy, Wanted: apigen.ServiceWantedRunning, Consumer: r.Consumer,
		Name: &r.Name, Application: nil, Replicas: r.Replicas, Settled: false, Begun: false, Recreate: false, DataNodes: []string{}, Definition: &d,
		SecretNames: secretNames(r.Secrets), Sealed: nil, SealedFor: nil, KeepSecrets: nil}
	services, err := w.ListServicesOf(ctx, swarm.ID)
	if err != nil {
		return none, err
	}
	for _, s := range services {
		if s.Name != nil && *s.Name == r.Name {
			v.ID, v.Generation, v.Application = s.ID, s.Generation, s.Application
		}
	}
	if len(d.Volumes) > 0 {
		have, err := w.ListNodesWithVolumes(ctx, store.ListNodesWithVolumesParams{SwarmID: swarm.ID, Names: volumesOf(d)})
		if err != nil {
			return none, err
		}
		v.DataNodes = list(have)
	}
	if !hasSecrets(r) {
		return v, nil
	}
	if manager.SealingKey == nil {
		return none, errNoManagerKey
	}
	closed, err := sealService(n.Random, *manager.SealingKey, r)
	text := base64.StdEncoding.EncodeToString(closed.box)
	v.Sealed, v.SealedFor = &text, closed.key
	return v, err
}

// serviceQuestions are those that the agent of a node is to answer now, nil for none.
func serviceQuestions(ctx context.Context, q *store.Queries, node string) ([]apigen.ServiceQuestion, error) {
	rows, err := q.NextServiceQuestion(ctx, node)
	var out []apigen.ServiceQuestion
	for _, row := range rows {
		var service apigen.WantedService
		if err := json.Unmarshal(row.Service, &service); err != nil {
			return nil, err
		}
		out = append(out, apigen.ServiceQuestion{ID: row.ID, Service: service})
	}
	return out, err
}

func (n *Nodes) awaitComparison(ctx context.Context, question string, end <-chan time.Time) ([]byte, error) {
	q := store.New(n.Pool)
	for {
		changed, stopping := n.workload.wait()
		answer, err := q.GetServiceAnswer(ctx, question)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil, ErrNoAnswer // the node was removed
		case err != nil || answer != nil:
			return answer, err
		case stopping:
			return nil, ErrNoAnswer
		}
		select {
		case <-changed:
		case <-end:
			return nil, ErrNoAnswer
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (n *Nodes) dropComparison(ctx context.Context, question, node string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return n.work(ctx, func(w *work) error {
		dropped, err := w.DropServiceQuestion(ctx, question)
		if err != nil || dropped == 0 {
			return err
		}
		_, err = w.change(ctx, node) // the next one can be asked
		return err
	})
}

// AnswerComparison is the agent's answer to a ServiceQuestion.
func (n *Nodes) AnswerComparison(ctx context.Context, agent Agent, question string, a apigen.ReportedComparison) error {
	if len(a.Changes) > maxChanges || len(a.Problems) > maxProblems {
		return Invalid("more than %d changes or %d problems", maxChanges, maxProblems)
	}
	a.Changes, a.Problems, a.Problem = list(a.Changes), list(a.Problems), oneLine(a.Problem, maxContainerProblem)
	for i := range a.Changes {
		c := &a.Changes[i]
		if c.Change.IsZero() {
			return Invalid("the change %d does not say whether it is added, removed or changed", i+1)
		}
		c.Field, c.Name = shortened(c.Field, 255), oneLine(c.Name, maxPath)
	}
	for i := range a.Problems {
		a.Problems[i] = shortened(a.Problems[i], maxContainerProblem)
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	if !isUUID(question) {
		return ErrUnknownQuestion
	}
	return n.work(ctx, func(w *work) error {
		if err := hold(ctx, w.Queries, agent); err != nil {
			return err
		}
		if err := w.DockerCalled(ctx, store.DockerCalledParams{NodeID: agent.id, Now: n.now()}); err != nil {
			return err
		}
		answered, err := w.AnswerServiceQuestion(ctx, store.AnswerServiceQuestionParams{ID: question, NodeID: agent.id, Answer: raw})
		if err != nil {
			return err
		}
		if answered == 0 {
			return ErrUnknownQuestion
		}
		_, err = w.change(ctx, agent.id) // the list is shorter, and whoever asked wakes up
		return err
	})
}

// dropOldComparisons deletes those whose task has died.
func (n *Nodes) dropOldComparisons(ctx context.Context, w *work) error {
	nodes, err := w.DropOldServiceQuestions(ctx, n.now().Add(-oldQuestion))
	if err != nil {
		return err
	}
	slices.Sort(nodes)
	for _, node := range slices.Compact(nodes) {
		if _, err := w.change(ctx, node); err != nil {
			return err
		}
	}
	return nil
}
