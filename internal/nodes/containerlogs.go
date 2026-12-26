package nodes

import (
	"context"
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
	defaultLogLines = 200
	maxLogLines     = 1000
	maxLogLine      = 16 << 10 // bytes
	maxCursor       = 1024
	defaultLogWait  = 20 * time.Second
	// oldQuestion is after how long nobody can wait for an answer any more, whatever became of the task that asked.
	oldQuestion = time.Minute
)

// The refusals of questions about logs.
var (
	ErrNodeAway        = refusal("node-away", "the node of this container cannot be asked now: its agent has not called for a minute, or its Docker does not answer")
	ErrNoAnswer        = refusal("no-answer", "the node has not answered in time: try again")
	ErrUnknownQuestion = refusal("unknown-question", "nobody waits for this answer any more")
)

// Logs asks the node of a container for a page of its logs and waits for the answer. The question is part of the node's
// wanted list, so it ends the call that the agent waits in, whichever task has that. The answer comes to any task too.
func (n *Nodes) Logs(ctx context.Context, rawID, cursor string, limit *int32) (none apigen.ContainerLogs, _ error) {
	lines := int32(defaultLogLines)
	if limit != nil {
		lines = *limit
	}
	if lines < 1 || lines > maxLogLines {
		return none, Invalid("limit is %d, not 1 to %d", lines, maxLogLines)
	}
	if cursor != "" && (!printable(cursor, maxCursor) || len(cursor) > maxCursor) {
		return none, Invalid("cursor is none that an answer had")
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
	node := ""
	err = n.work(ctx, func(w *work) error {
		c, err := w.container(ctx, rawID)
		if err != nil {
			return err
		}
		if c.Wanted == apigen.ContainerWantedEnded.String() {
			return ErrEnded
		}
		rooms, err := w.ListRooms(ctx)
		if err != nil {
			return err
		}
		if room := roomOf(rooms, c.NodeID); isAway(room, n.now()) || room.DockerVersion == nil {
			return ErrNodeAway
		}
		node = c.NodeID
		if _, err := w.change(ctx, node); err != nil {
			return err
		}
		return w.InsertLogQuestion(ctx, store.InsertLogQuestionParams{ID: question, ContainerID: c.ID, NodeID: node, Cursor: orNil(cursor), Lines: lines, AskedAt: n.now()})
	})
	if err != nil {
		return none, err
	}
	answer, err := n.awaitAnswer(ctx, question, timer.C)
	if err != nil {
		// Also when the caller has gone. The question leaves the wanted list with it.
		if err := n.dropQuestion(context.WithoutCancel(ctx), question, node); err != nil {
			n.Log.WarnContext(ctx, "a question about logs stays for a minute", "error", err)
		}
		return none, err
	}
	var out apigen.ContainerLogs
	return out, json.Unmarshal(answer, &out)
}

func (n *Nodes) awaitAnswer(ctx context.Context, question string, end <-chan time.Time) ([]byte, error) {
	q := store.New(n.Pool)
	for {
		changed, stopping := n.workload.wait()
		answer, err := q.GetLogAnswer(ctx, question)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNoAnswer // the container was given up
		}
		if err != nil {
			return nil, err
		}
		if answer != nil {
			_, err := q.DeleteLogQuestion(ctx, question) // no list has it any more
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

func (n *Nodes) dropQuestion(ctx context.Context, question, node string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return n.work(ctx, func(w *work) error {
		dropped, err := w.DropLogQuestion(ctx, question)
		if err != nil || dropped == 0 {
			return err
		}
		_, err = w.change(ctx, node)
		return err
	})
}

// AnswerLogs is the agent's answer to a question of its wanted list.
func (n *Nodes) AnswerLogs(ctx context.Context, agent Agent, question string, page apigen.ContainerLogs) error {
	if page.Lines == nil {
		return Invalid("lines is missing; [] is none")
	}
	if len(page.Lines) > maxLogLines {
		return Invalid("%d lines, more than %d", len(page.Lines), maxLogLines)
	}
	for i := range page.Lines {
		line := &page.Lines[i]
		if line.Stream.IsZero() || !sane(line.At) {
			return Invalid("the line %d has no stream, or a time whose year is not 2000 to 2100", i+1)
		}
		if len(line.Text) > maxLogLine {
			line.Text = strings.ToValidUTF8(line.Text[:maxLogLine], "")
		}
	}
	if c := page.NextCursor; c != nil && (!printable(*c, maxCursor) || len(*c) > maxCursor) {
		return Invalid("nextCursor is not 1 to %d printable characters", maxCursor)
	}
	page.Problem = oneLine(page.Problem, maxContainerProblem)
	raw, err := json.Marshal(page)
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
		answered, err := w.AnswerLogQuestion(ctx, store.AnswerLogQuestionParams{ID: question, NodeID: agent.id, Answer: raw})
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

// dropOldQuestions deletes those whose task has died.
func (n *Nodes) dropOldQuestions(ctx context.Context, w *work) error {
	old, err := w.ListOldLogQuestions(ctx, n.now().Add(-oldQuestion))
	if err != nil {
		return err
	}
	var nodes []string
	for _, q := range old {
		if _, err := w.DropLogQuestion(ctx, q.ID); err != nil {
			return err
		}
		if !slices.Contains(nodes, q.NodeID) {
			nodes = append(nodes, q.NodeID)
		}
	}
	for _, node := range nodes {
		if _, err := w.change(ctx, node); err != nil {
			return err
		}
	}
	return nil
}
