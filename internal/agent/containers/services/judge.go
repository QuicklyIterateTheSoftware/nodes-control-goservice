package services

import (
	"context"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// moreForWatching is what Swarm may take to say that an update is completed after the time of its watching.
const moreForWatching = 10 * time.Second

// judge finds out what became of a generation that Docker has.
func (l *Loop) judge(ctx context.Context, s *situation) result {
	n := s.note
	if s.live == nil {
		return l.fails(ctx, s, control.ReasonNotFound, "the service is not there any more")
	}
	label, u := generation(s.live), s.live.Update
	state, message := "", ""
	if u != nil {
		state, message = u.State, u.Message
	}
	switch {
	case label > n.Generation:
		return l.fails(ctx, s, control.ReasonRefused, "somebody else has put a newer generation into Docker")
	case label < n.Generation: // the old specification is back, with its labels
		l.keep(ctx, s)
		if state == engine.UpdateRollbackStarted {
			if n.Message == "" && message != "" {
				next := n
				next.Message = clip(l.redactor(s).Text(message))
				return l.note(ctx, s, next)
			}
			if res, more := l.runsOn(s, moreForWatching); more { // Swarm watches the old version too before it is done
				return res
			}
			return l.waits(ctx, s, true)
		}
		// Whatever Swarm says of its rollback, the tasks tell whether the old version runs. It gives up at the first one that fails, and the restart policy goes on. And it is done at once
		// when the restart policy has made the tasks already, whether they ever run or not.
		if !l.cameBack(s, l.host.Now()) {
			if !n.Longer || l.host.Now().Before(n.Until) {
				return l.waits(ctx, s, true)
			}
			if res, more := l.runsOn(s, 0); more {
				return res
			}
			return l.broken(ctx, s, control.OutcomeFailed, control.ReasonUnhealthy, staysDown(s), false)
		}
		why := n.Message
		if why == "" {
			why = "Swarm has put the version before back"
		}
		return l.broken(ctx, s, control.OutcomeRolledBack, control.ReasonUnhealthy, why, false)
	case n.Operation == control.OperationDeploy && n.Image != "" && s.live.Image != n.Image: // whatever its tasks do, they are not of this version
		return l.fails(ctx, s, control.ReasonRefused, "somebody else has changed it meanwhile: "+dockerHas(s.live.Image, n.Image))
	case state == engine.UpdatePaused, state == engine.UpdateRollbackPaused:
		return l.broken(ctx, s, control.OutcomeFailed, control.ReasonUnhealthy, message, false)
	case n.Operation == control.OperationTakeover: // its tasks are the ones of before, good or not
		return l.settle(ctx, s, control.OutcomeHealthy, "", "", nil)
	case !busy(u) && (converged(s) && (!n.Ports || u != nil) || l.done(s)):
		return l.settle(ctx, s, control.OutcomeHealthy, "", "", nil)
	}
	return l.waits(ctx, s, state == engine.UpdateRollbackStarted)
}

// healthySince is since when all tasks are of the generation that is under way, and run: Swarm lets a task with a health check run only once it is healthy. It is nil while they are not.
func healthySince(s *situation) *time.Time {
	n := s.note
	if s.live == nil || !n.Accepted || generation(s.live) != n.Generation || !converged(s) {
		return nil
	}
	var since time.Time
	for _, t := range s.tasks {
		if !wanted(t) {
			continue
		}
		if n.Ports && slices.Contains(n.Before.Tasks, t.ID) {
			return nil // Swarm replaces it for the ports, which it does not show
		}
		if t.At.After(since) {
			since = t.At
		}
	}
	if since.IsZero() {
		return nil // there are none
	}
	return &since
}

// runsAgain reports whether all tasks are of the version that the service has again, and run. When Swarm says that its rollback is completed there are no others, and as in done the templates
// need not be written alike.
func (l *Loop) runsAgain(s *situation) bool {
	u := s.live.Update
	return converged(s) || u != nil && u.State == engine.UpdateRollbackCompleted && l.allRun(s)
}

// cameBack reports whether they have also run for as long as Swarm would watch them.
func (l *Loop) cameBack(s *situation, now time.Time) bool {
	return l.runsAgain(s) && !slices.ContainsFunc(s.tasks, func(t engine.Task) bool { return wanted(t) && now.Sub(t.At) < s.note.Monitor })
}

// runsOn gives an old version that runs when all the time is over the time to run on for as long as Swarm would watch it, and more. That is once, as it counts from the end of all the time.
func (l *Loop) runsOn(s *situation, more time.Duration) (result, bool) {
	n, now := s.note, l.host.Now()
	if !n.Longer || now.Before(n.Until) {
		return result{}, false
	}
	if end := n.Until.Add(n.Monitor + more); l.runsAgain(s) && now.Before(end) {
		return result{pause: min(l.o.Poll, end.Sub(now))}, true
	}
	return result{}, false
}

// staysDown says why Swarm rolled back, and what is wrong with the version that it put back.
func staysDown(s *situation) string {
	why := "the old version did not come back either"
	if u := s.live.Update; u != nil && u.State == engine.UpdateRollbackPaused {
		why += ": " + u.Message
	}
	if s.note.Message != "" {
		why = s.note.Message + "; " + why
	}
	bad := unwell(s, true, true)
	if len(bad) == 0 {
		return why
	}
	// One that Swarm has only just made again says nothing yet, but the one before it does.
	i := max(slices.IndexFunc(bad, func(t engine.Task) bool { return t.Err != "" }), 0)
	return why + "; " + describe(bad[i])
}

// waits lets Swarm go on until the time is over.
func (l *Loop) waits(ctx context.Context, s *situation, rolling bool) result {
	n := s.note
	now := l.host.Now()
	if now.Before(n.Until) {
		return result{pause: min(l.o.Poll, n.Until.Sub(now))}
	}
	next := n
	switch {
	case rolling && !n.Longer:
		next.Longer, next.Until = true, now.UTC().Add(n.Within)
		return l.note(ctx, s, next)
	case !rolling && !n.Watched && busy(s.live.Update) && converged(s):
		next.Watched, next.Until = true, now.UTC().Add(n.Monitor+moreForWatching)
		return l.note(ctx, s, next)
	}
	why := "it did not get healthy in time"
	if rolling {
		why = "Swarm did not get done with putting the version before back"
	}
	return l.broken(ctx, s, control.OutcomeFailed, control.ReasonTimeout, why, true)
}

// broken decides against a generation, with what its tasks left.
func (l *Loop) broken(ctx context.Context, s *situation, outcome, reason, problem string, timeout bool) result {
	bad := suspects(s, timeout)
	if len(bad) > 0 && (timeout || problem == "") {
		problem = strings.TrimPrefix(problem+"; "+describe(bad[0]), "; ")
	}
	return l.settle(ctx, s, outcome, reason, problem, l.remains(ctx, s, bad))
}

// wanted says that Swarm wants a task to run.
func wanted(t engine.Task) bool { return t.DesiredState == "running" || t.DesiredState == "ready" }

// running counts the tasks that run and should.
func (l *Loop) running(s *situation) (n uint64) {
	for _, t := range s.tasks {
		if wanted(t) && t.State == engine.TaskRunning {
			n++
		}
	}
	return n
}

// allRun reports whether every task that is wanted runs, and there are enough, of whichever version they are.
func (l *Loop) allRun(s *situation) bool {
	if slices.ContainsFunc(s.tasks, func(t engine.Task) bool { return wanted(t) && t.State != engine.TaskRunning }) {
		return false
	}
	return s.live.Replicated && l.running(s) >= s.live.Replicas
}

// converged reports whether what runs is what the service is now: every task that is wanted is one of it and runs, and there are enough.
func converged(s *situation) bool {
	template, node := s.live.Spec.TaskTemplate(), nodeOf(s.live.Spec.Constraints(), s.facts.nodes)
	var good uint64
	for _, t := range s.tasks {
		if !wanted(t) {
			continue
		}
		// Swarm lets a task run on when only its placement is new and its node fits.
		if t.State != engine.TaskRunning || node != "" && t.NodeID != node || !engine.SameTemplate(template, t.Spec, engine.Ignoring{Placement: true}) {
			return false
		}
		good++
	}
	if !s.live.Replicated {
		return good > 0
	}
	return good >= s.live.Replicas
}

// done reports whether Swarm itself says that there are only new tasks: it has completed the update, whose status it forgets with each new one, or
// there was no service before. So a good version does not depend on Docker writing the template of a task just as that of its service.
func (l *Loop) done(s *situation) bool {
	created := !s.note.Adopted && s.note.Before.Service == "" && s.note.Operation == control.OperationDeploy
	if u := s.live.Update; !created && (u == nil || u.State != engine.UpdateCompleted || u.StartedAt.Equal(s.note.Before.Started)) {
		return false
	}
	return l.allRun(s)
}

// suspects are the tasks of this generation that did not work, the newest first.
func suspects(s *situation, timeout bool) []engine.Task {
	bad := unwell(s, timeout, false)
	return bad[:min(len(bad), control.MaxFailedTasks)]
}

// unwell are the tasks since this generation that failed, and with waiting also those that do not run yet, the newest first: its own, or those of the version that was put back.
func unwell(s *situation, waiting, old bool) []engine.Task {
	n := s.note
	since := n.Before.Started
	if n.Adopted && s.live.Update != nil {
		since = s.live.Update.StartedAt
	}
	back := generation(s.live) < n.Generation
	var bad []engine.Task
	for _, t := range s.tasks {
		failed := t.State == engine.TaskFailed || t.State == engine.TaskRejected || t.State == "complete"
		switch {
		case !failed && !(waiting && wanted(t) && t.State != engine.TaskRunning):
			continue
		case slices.Contains(n.Before.Tasks, t.ID), n.Adopted && t.CreatedAt.Before(since.Add(-time.Second)):
			continue
		case old != (back && engine.SameTemplate(s.live.Spec.TaskTemplate(), t.Spec, engine.Ignoring{Placement: true})):
			continue
		}
		bad = append(bad, t)
	}
	slices.SortFunc(bad, func(a, b engine.Task) int { return b.CreatedAt.Compare(a.CreatedAt) })
	return bad
}
