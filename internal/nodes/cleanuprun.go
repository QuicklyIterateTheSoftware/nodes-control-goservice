package nodes

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

// This file is the clean-up of a node that somebody asks for (nodes-109, contract section 20.5). It is a row that the wanted list names until it has ended, and the agent says in its reports how it does.

const (
	// abilityCleanupRun is what an agent calls it that it does a run.
	abilityCleanupRun = "cleanup-run"
	defaultRunUnused  = time.Hour
	minRunUnused      = 10 * time.Minute
	maxRunUnused      = 30 * 24 * time.Hour

	// runOfferedFor is how long the list names a run that the agent has not taken up, and runTakenUpWithin when it counts as stopped. In between an agent that has just heard of it says so.
	runOfferedFor    = 90 * time.Second
	runTakenUpWithin = 2 * time.Minute
	// runHeardWithin is how old the last report may be while a run goes on.
	runHeardWithin = 10 * time.Minute
)

var (
	errNodeAway       = refusal("node-away", "the agent of the node was not heard for a minute, or its Docker does not answer: nothing was started, and nothing will be")
	errAgentNoRuns    = refusal("agent-too-old", "the agent of the node cannot clean up on request yet: it updates itself, so ask again later")
	errCleanupRunning = refusal("cleanup-running", "another clean-up of this node has not ended")
	errCleanupOff     = refusal("cleanup-off", "the agents only report what is unused, and remove nothing (QITS_NODES_CLEANUP=report): only a dry run works")
)

// RunCleanup has the agent of a node clean up once. The answer is the run after the agent has looked, or as it is when nobody waits any longer.
func (n *Nodes) RunCleanup(ctx context.Context, target string, r apigen.CleanupRunRequest, by string) (none apigen.CleanupRunDetails, _ error) {
	dry, unusedFor := r.DryRun == nil || *r.DryRun, defaultRunUnused
	if r.UnusedFor != "" {
		var ok bool
		if unusedFor, ok = durationOf(r.UnusedFor); !ok || unusedFor < minRunUnused || unusedFor > maxRunUnused {
			return none, Invalid("unusedFor is a duration from 10 minutes to 30 days, such as 30m, 2h, 1d or PT2H, and not %.40q", r.UnusedFor)
		}
	}
	id, err := n.newID()
	if err != nil {
		return none, err
	}
	timer := time.NewTimer(cmp.Or(n.LogWait, defaultLogWait))
	defer timer.Stop()
	var node store.Node
	err = n.work(ctx, func(w *work) error {
		if node, err = find(ctx, w.Queries, target); err != nil {
			return err
		}
		if err = requireOrdinaryNode(node); err != nil {
			return err
		}
		agent, err := w.GetDockerAgent(ctx, node.ID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return errNodeAway
		case err != nil:
			return err
		case !fresh(agent.LastCallAt, n.now()) || agent.DockerVersion == nil:
			return errNodeAway
		case !slices.Contains(agent.Abilities, abilityCleanupRun):
			return errAgentNoRuns
		}
		open, err := w.ListOpenCleanupRuns(ctx, &node.ID)
		if err != nil {
			return err
		}
		for _, row := range open {
			why := runOver(row, agent.ReportedAt, n.now())
			if why == "" {
				return errCleanupRunning
			}
			if err := n.stopRun(ctx, w.Queries, row, why); err != nil {
				return err
			}
		}
		if !dry && !n.RemoveUnused {
			return errCleanupOff
		}
		if _, err := w.change(ctx, node.ID); err != nil {
			return err
		}
		n.Log.InfoContext(ctx, "a clean-up is asked for", "run", id, "node", node.ID, "target", node.TargetName, "dryRun", dry, "unusedFor", unusedFor.String(), "by", by)
		return w.InsertCleanupRun(ctx, store.InsertCleanupRunParams{ID: id, NodeID: node.ID, Remove: !dry, UnusedForSeconds: int64(unusedFor / time.Second), AskedBy: by, AskedAt: n.now()})
	})
	if err != nil {
		return none, err
	}
	row, err := n.awaitRun(ctx, id, timer.C)
	if err != nil {
		return none, err
	}
	v, err := viewOfRun(node, row)
	if err != nil {
		return none, err
	}
	out := apigen.CleanupRunDetails{ID: v.ID, Node: v.Node, DryRun: v.DryRun, UnusedForSeconds: v.UnusedForSeconds, AskedBy: v.AskedBy, AskedAt: v.AskedAt, LookedAt: v.LookedAt, EndedAt: v.EndedAt,
		State: v.State, DueCount: v.DueCount, DueBytes: v.DueBytes, Removed: v.Removed, FreedBytes: v.FreedBytes, Failed: v.Failed, Problem: v.Problem, Things: []apigen.CleanupDueThing{}}
	return out, json.Unmarshal(row.Things, &out.Things)
}

// awaitRun waits until the agent has looked, or the run has ended. After that time it is the run as it is.
func (n *Nodes) awaitRun(ctx context.Context, id string, end <-chan time.Time) (none store.CleanupRun, _ error) {
	q := store.New(n.Pool)
	for late := false; ; {
		changed, stopping := n.workload.wait()
		row, err := q.GetCleanupRun(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return none, ErrUnknownNode // it was deleted, and its runs with it
		}
		if err != nil || late || stopping || row.EndedAt != nil || row.LookedAt != nil {
			return row, err
		}
		select {
		case <-changed:
		case <-end:
			late = true
		case <-ctx.Done():
			return none, ctx.Err()
		}
	}
}

// CleanupRuns are the runs of a node of the last 30 days, the newest first.
func (n *Nodes) CleanupRuns(ctx context.Context, target string) (apigen.CleanupRuns, error) {
	out := apigen.CleanupRuns{Runs: []apigen.CleanupRun{}}
	err := n.read(ctx, func(q *store.Queries) error {
		node, err := find(ctx, q, target)
		if err != nil {
			return err
		}
		rows, err := q.ListCleanupRunsOf(ctx, store.ListCleanupRunsOfParams{NodeID: node.ID, Since: n.removalsSince()})
		if err != nil {
			return err
		}
		for _, row := range rows {
			v, err := viewOfRun(node, store.CleanupRun(row))
			if err != nil {
				return err
			}
			out.Runs = append(out.Runs, v)
		}
		return nil
	})
	return out, err
}

func viewOfRun(node store.Node, r store.CleanupRun) (apigen.CleanupRun, error) {
	state, err := apigen.ParseCleanupRunState(r.State)
	return apigen.CleanupRun{ID: r.ID, Node: apigen.NodeRef{ID: node.ID, Target: node.TargetName}, DryRun: !r.Remove, UnusedForSeconds: r.UnusedForSeconds, AskedBy: r.AskedBy, AskedAt: r.AskedAt,
		LookedAt: r.LookedAt, EndedAt: r.EndedAt, State: state, DueCount: r.DueCount, DueBytes: r.DueBytes, Removed: r.Removed, FreedBytes: r.FreedBytes, Failed: r.Failed, Problem: r.Problem}, err
}

// runOver says why a run that has not ended is over all the same, "" when it is not. reportedAt is the last report of its node: while a run goes on, each one has it (takeCleanupRun).
func runOver(r store.CleanupRun, reportedAt *time.Time, now time.Time) string {
	switch {
	case r.State == apigen.CleanupRunStateAsked.String() && now.Sub(r.AskedAt) > runTakenUpWithin:
		return "the agent of the node did not take it up within 2 minutes"
	case r.State == apigen.CleanupRunStateRunning.String() && (reportedAt == nil || now.Sub(*reportedAt) > runHeardWithin):
		return "the agent of the node was not heard for 10 minutes"
	}
	return ""
}

// wantedRun is the run that the list of a node names, nil for none. One that is over is not in it, also before anybody has noted that: a node that comes back must not begin it.
func wantedRun(ctx context.Context, q *store.Queries, agent store.DockerAgent, now time.Time) (*apigen.WantedCleanupRun, error) {
	open, err := q.ListOpenCleanupRuns(ctx, &agent.NodeID)
	if err != nil {
		return nil, err
	}
	for _, r := range open {
		if runOver(r, agent.ReportedAt, now) == "" && (r.State != apigen.CleanupRunStateAsked.String() || now.Sub(r.AskedAt) <= runOfferedFor) {
			return &apigen.WantedCleanupRun{ID: r.ID, Remove: r.Remove, UnusedForSeconds: r.UnusedForSeconds}, nil
		}
	}
	return nil, nil
}

func (n *Nodes) stopRun(ctx context.Context, q *store.Queries, r store.CleanupRun, problem string) error {
	now := n.now()
	r.State, r.EndedAt, r.Problem = apigen.CleanupRunStateStopped.String(), &now, &problem
	n.Log.WarnContext(ctx, "a clean-up that was asked for is stopped", "run", r.ID, "node", r.NodeID, "problem", problem)
	return q.TakeCleanupRun(ctx, takeOf(r))
}

func takeOf(r store.CleanupRun) store.TakeCleanupRunParams {
	return store.TakeCleanupRunParams{ID: r.ID, State: r.State, Removed: r.Removed, FreedBytes: r.FreedBytes, Failed: r.Failed, Problem: r.Problem, EndedAt: r.EndedAt,
		LookedAt: r.LookedAt, Things: r.Things, DueCount: r.DueCount, DueBytes: r.DueBytes}
}

// tendRuns ends the runs that are over.
func (n *Nodes) tendRuns(ctx context.Context, w *work) error {
	open, err := w.ListOpenCleanupRuns(ctx, nil)
	if err != nil {
		return err
	}
	for _, r := range open {
		agent, err := w.GetDockerAgent(ctx, r.NodeID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) { // without one it was not heard either
			return err
		}
		why := runOver(r, agent.ReportedAt, n.now())
		if why == "" {
			continue
		}
		if err := n.stopRun(ctx, w.Queries, r, why); err != nil {
			return err
		}
		if _, err := w.change(ctx, r.NodeID); err != nil {
			return err
		}
	}
	return nil
}

// cleanCleanupRun checks what a report says of a run.
func cleanCleanupRun(r *apigen.ReportedCleanupRun) error {
	switch {
	case r == nil:
		return nil
	case !isUUID(r.ID):
		return Invalid("the id of the run of cleanup is %.80q, and no UUID", r.ID)
	case r.State.IsZero() || r.State == apigen.CleanupRunStateAsked:
		return Invalid("the run %s of cleanup lacks its state", r.ID)
	case min(r.Removed, r.FreedBytes, r.Failed) < 0:
		return Invalid("the run %s of cleanup has a negative number", r.ID)
	case len(r.Things) > maxFound:
		return Invalid("the run %s of cleanup has more than %d things", r.ID, maxFound)
	}
	r.LookedAt, r.Things, r.Problem = moment(r.LookedAt), list(r.Things), oneLine(r.Problem, maxContainerProblem)
	for i := range r.Things {
		t := &r.Things[i]
		t.ID, t.Name = shortened(t.ID, 128), shortened(t.Name, maxCleanupName)
		if t.Kind.IsZero() || t.ID == "" || negative(t.OwnBytes) || t.UnusedForSeconds < 0 {
			return Invalid("a thing of the run %s of cleanup lacks its kind or id, or has a negative number", r.ID)
		}
	}
	return nil
}

// takeCleanupRun takes over what a report says of the run that has not ended. What it says of any other one is old.
func (n *Nodes) takeCleanupRun(ctx context.Context, w *work, node string, c *apigen.ReportedCleanup) error {
	open, err := w.ListOpenCleanupRuns(ctx, &node)
	if err != nil {
		return err
	}
	for _, row := range open {
		if c == nil || c.Run == nil || c.Run.ID != row.ID {
			if row.State != apigen.CleanupRunStateRunning.String() {
				continue // it has not heard of it yet
			}
			// It was put back to a version from before, or has lost its notes. It must not get the run again.
			if err := n.stopRun(ctx, w.Queries, row, "the agent of the node does not know it any more"); err != nil {
				return err
			}
			if _, err := w.change(ctx, node); err != nil {
				return err
			}
			continue
		}
		r, was := c.Run, row
		row.State, row.Removed, row.FreedBytes, row.Failed, row.Problem = r.State.String(), r.Removed, r.FreedBytes, r.Failed, r.Problem
		if row.LookedAt == nil && r.LookedAt != nil {
			row.LookedAt, row.DueCount = r.LookedAt, int64(len(r.Things))
			for _, t := range r.Things {
				if t.OwnBytes != nil {
					row.DueBytes += *t.OwnBytes
				}
			}
			if row.Things, err = json.Marshal(r.Things); err != nil {
				return err
			}
		}
		if r.State != apigen.CleanupRunStateRunning {
			now := n.now()
			row.EndedAt = &now
		}
		if err := w.TakeCleanupRun(ctx, takeOf(row)); err != nil {
			return err
		}
		if row.EndedAt != nil {
			n.Log.InfoContext(ctx, "a clean-up that was asked for has ended", "run", row.ID, "node", node, "state", row.State, "removed", row.Removed, "freedBytes", row.FreedBytes, "failed", row.Failed)
			if _, err := w.change(ctx, node); err != nil { // it leaves the list
				return err
			}
		} else if was.LookedAt == nil && row.LookedAt != nil {
			w.tell = true // whoever asked waits for that
		}
	}
	return nil
}
