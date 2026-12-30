package nodes

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	// abilityServiceLogs is what an agent calls it that it answers a ServiceLogQuestion.
	abilityServiceLogs      = "service-logs"
	defaultServiceLogLines  = 200
	maxServiceLogLines      = 200
	maxServiceLogTasks      = 100
	maxServiceLogTotalLines = 2000
)

var (
	taskIDForm            = regexp.MustCompile(`^[0-9a-zA-Z]{1,64}$`)
	errAgentNoServiceLogs = refusal("agent-too-old", "the agent of the swarm's acting manager cannot read service logs yet: ask again when it is updated")
)

// ServiceLogs asks the acting manager of a service's swarm for the end of the log of its tasks and waits for the answer.
func (n *Nodes) ServiceLogs(ctx context.Context, rawID, task string, limit *int32) (none apigen.ServiceLogs, _ error) {
	lines := int32(defaultServiceLogLines)
	if limit != nil {
		lines = *limit
	}
	if lines < 1 || lines > maxServiceLogLines {
		return none, Invalid("limit is %d, not 1 to %d", lines, maxServiceLogLines)
	}
	if task != "" && !taskIDForm.MatchString(task) {
		return none, Invalid("task is not a Swarm task id")
	}
	question, err := n.newID()
	if err != nil {
		return none, err
	}
	wait := n.LogWait
	if wait == 0 {
		wait = defaultLogWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	node, swarmID := "", ""
	err = n.work(ctx, func(w *work) error {
		s, err := w.service(ctx, rawID)
		if err != nil {
			return err
		}
		if ended(s) {
			return ErrServiceEnded
		}
		swarm, err := w.GetSwarm(ctx, s.SwarmID)
		if err != nil {
			return err
		}
		manager, err := w.whoReadsServiceLogs(ctx, swarm, n.now())
		if err != nil {
			return err
		}
		node, swarmID = manager.NodeID, swarm.ID
		if _, err := w.change(ctx, node); err != nil {
			return err
		}
		return w.InsertServiceLogQuestion(ctx, store.InsertServiceLogQuestionParams{
			ID: question, ServiceID: s.ID, NodeID: node, TaskID: orNil(task), Lines: lines, AskedAt: n.now(),
		})
	})
	if err != nil {
		return none, err
	}
	raw, err := n.awaitServiceLogs(ctx, question, timer.C)
	if err != nil {
		// Also when the caller has gone. The question leaves the wanted list with it.
		if err := n.dropServiceLogQuestion(context.WithoutCancel(ctx), question, node); err != nil {
			n.Log.WarnContext(ctx, "a question about service logs stays for a minute", "error", err)
		}
		return none, err
	}
	var answer apigen.ReportedServiceLogs
	if err := json.Unmarshal(raw, &answer); err != nil {
		return none, err
	}
	var d servicesRead
	err = n.read(ctx, func(q *store.Queries) error {
		d.machines, err = swarmNodes(ctx, q, &swarmID)
		return err
	})
	if err != nil {
		return none, err
	}
	return enrichServiceLogs(d, swarmID, answer), nil
}

func (w *work) whoReadsServiceLogs(ctx context.Context, s store.Swarm, now time.Time) (none store.DockerAgent, _ error) {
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
	case !slices.Contains(agent.ServiceAbilities, abilityServiceLogs):
		return none, errAgentNoServiceLogs
	}
	return agent, nil
}

func enrichServiceLogs(d servicesRead, swarmID string, a apigen.ReportedServiceLogs) apigen.ServiceLogs {
	out := apigen.ServiceLogs{
		Tasks:   make([]apigen.ServiceLogTask, 0, len(a.Tasks)),
		Lines:   make([]apigen.ServiceLogLine, 0, len(a.Lines)),
		Problem: a.Problem,
	}
	for _, t := range a.Tasks {
		out.Tasks = append(out.Tasks, apigen.ServiceLogTask{
			ID: t.ID, Slot: t.Slot, Node: d.taskNode(swarmID, t.NodeID), State: t.State, Problem: t.Problem,
		})
	}
	for _, l := range a.Lines {
		out.Lines = append(out.Lines, apigen.ServiceLogLine{
			At: l.At, Task: l.Task, Slot: l.Slot, Node: taskNodeLabel(d.taskNode(swarmID, l.NodeID)), Stream: l.Stream, Text: l.Text,
		})
	}
	slices.SortStableFunc(out.Lines, func(a, b apigen.ServiceLogLine) int { return a.At.Compare(b.At) })
	return out
}

func taskNodeLabel(node *apigen.ServiceTaskNode) *string {
	if node == nil {
		return nil
	}
	if node.Target != nil && *node.Target != "" {
		return node.Target
	}
	if node.Hostname != nil && *node.Hostname != "" {
		return node.Hostname
	}
	return &node.ID
}

// serviceLogQuestions are those that the agent of a node is to answer now, nil for none.
func serviceLogQuestions(ctx context.Context, q *store.Queries, node string) ([]apigen.ServiceLogQuestion, error) {
	rows, err := q.ListServiceLogQuestionsOf(ctx, node)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	out := make([]apigen.ServiceLogQuestion, 0, len(rows))
	for _, row := range rows {
		out = append(out, apigen.ServiceLogQuestion{ID: row.ID, Service: row.ServiceID, Task: row.TaskID, Limit: row.Lines})
	}
	return out, nil
}

func (n *Nodes) awaitServiceLogs(ctx context.Context, question string, end <-chan time.Time) ([]byte, error) {
	q := store.New(n.Pool)
	for {
		changed, stopping := n.workload.wait()
		answer, err := q.GetServiceLogAnswer(ctx, question)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNoAnswer // the service or node was removed
		}
		if err != nil {
			return nil, err
		}
		if answer != nil {
			_, err := q.DeleteServiceLogQuestion(ctx, question)
			return answer, err
		}
		if stopping {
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

func (n *Nodes) dropServiceLogQuestion(ctx context.Context, question, node string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return n.work(ctx, func(w *work) error {
		dropped, err := w.DropServiceLogQuestion(ctx, question)
		if err != nil || dropped == 0 {
			return err
		}
		_, err = w.change(ctx, node)
		return err
	})
}

// AnswerServiceLogs is the agent's answer to a ServiceLogQuestion.
func (n *Nodes) AnswerServiceLogs(ctx context.Context, agent Agent, question string, a apigen.ReportedServiceLogs) error {
	if a.Tasks == nil {
		return Invalid("tasks is missing; [] is none")
	}
	if a.Lines == nil {
		return Invalid("lines is missing; [] is none")
	}
	if len(a.Tasks) > maxServiceLogTasks {
		return Invalid("%d tasks, more than %d", len(a.Tasks), maxServiceLogTasks)
	}
	if len(a.Lines) > maxServiceLogTotalLines {
		return Invalid("%d lines, more than %d", len(a.Lines), maxServiceLogTotalLines)
	}
	for i := range a.Tasks {
		t := &a.Tasks[i]
		if !printable(t.ID, 64) {
			return Invalid("the task %d has no id", i+1)
		}
		if t.Slot < 0 {
			return Invalid("the task %d has a negative slot", i+1)
		}
		t.State = shortened(t.State, 64)
		t.Problem = oneLine(t.Problem, maxContainerProblem)
	}
	for i := range a.Lines {
		line := &a.Lines[i]
		if !printable(line.Task, 64) || line.Slot < 0 || line.Stream.IsZero() || !sane(line.At) {
			return Invalid("the line %d has no task, no stream, or a time whose year is not 2000 to 2100", i+1)
		}
		if len(line.Text) > maxLogLine {
			line.Text = strings.ToValidUTF8(line.Text[:maxLogLine], "")
		}
	}
	a.Problem = oneLine(a.Problem, maxContainerProblem)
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
		answered, err := w.AnswerServiceLogQuestion(ctx, store.AnswerServiceLogQuestionParams{ID: question, NodeID: agent.id, Answer: raw})
		if err != nil {
			return err
		}
		if answered == 0 {
			return ErrUnknownQuestion
		}
		_, err = w.change(ctx, agent.id)
		return err
	})
}

// dropOldServiceLogQuestions deletes those whose task has died.
func (n *Nodes) dropOldServiceLogQuestions(ctx context.Context, w *work) error {
	nodes, err := w.DropOldServiceLogQuestions(ctx, n.now().Add(-oldQuestion))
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
