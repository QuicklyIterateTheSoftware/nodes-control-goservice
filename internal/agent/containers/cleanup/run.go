package cleanup

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// This file is the run that somebody asked for (nodes-109): one look with a shorter time, and the removal of what was due at that look. Everything else is as in the regular clean-up.
//
// A run happens once: its id is on the disk before anything else is done for it, and after a new start of the agent it does not go on.

const (
	// betweenInRun is the pause after a removal of a run: somebody waits for the space.
	betweenInRun = 2 * time.Second
	// runsKept is how many ids of runs are noted.
	runsKept = 100
)

func (l *Loop) running() bool { return l.notes.Run != nil && l.notes.Run.State == control.RunRunning }

// within is a list with another time. The list itself stays as it is: the regular clean-up has it too.
func within(list *control.WantedList, seconds int64) *control.WantedList {
	out, c := *list, *list.Cleanup
	c.UnusedForSeconds, out.Cleanup = seconds, &c
	return &out
}

// heard is confirmed by the clock on the wall too: the other one stands still while a machine sleeps.
func (l *Loop) heard() bool {
	age := l.host.Now().Round(0).Sub(l.host.Listed().Round(0))
	return l.confirmed() && age >= 0 && age < confirmedWithin
}

// stops says why the run may not go on, "" when it may.
func (l *Loop) stops(list *control.WantedList) string {
	switch {
	case list == nil || list.Cleanup.Run == nil || list.Cleanup.Run.ID != l.notes.Run.ID:
		return "the control service does not ask for it any more"
	case !l.heard():
		return "the control service was not heard for 5 minutes"
	case list.Cleanup.Run.Remove && !list.Cleanup.Remove:
		return "the agents remove nothing now, they only report"
	}
	return ""
}

// tendRun ends a run that may not go on, and begins the one that the list names. Only a list that the control service has confirmed counts, never the saved one alone.
func (l *Loop) tendRun(ctx context.Context) {
	list := l.wanted()
	if l.running() {
		if why := l.stops(list); why != "" {
			l.endRun(control.RunStopped, why)
		}
	}
	if list == nil || !l.heard() || l.ready() != nil {
		return
	}
	lost := l.notes.Lost
	l.notes.Lost = false // a run that a later list names is a new one. The next write has it
	if list.Cleanup.Run == nil {
		return
	}
	w := *list.Cleanup.Run
	if l.notes.Run != nil && l.notes.Run.ID == w.ID {
		return
	}
	l.notes.Run = &control.ReportedCleanupRun{ID: w.ID, State: control.RunRunning, Things: []control.CleanupDueThing{}}
	if slices.Contains(l.notes.Runs, w.ID) {
		l.endRun(control.RunStopped, "the agent has done it before, and does nothing twice")
		return
	}
	l.notes.Runs = append(slices.Clone(l.notes.Runs), w.ID)
	l.notes.Runs = l.notes.Runs[max(len(l.notes.Runs)-runsKept, 0):]
	if lost {
		l.endRun(control.RunStopped, "the agent has lost its notes, or has them from an older version, so it may have begun this run before: ask again")
		return
	}
	if err := l.writeWithReserve(); err != nil {
		why := words(err)
		if noSpace(err) {
			why = "the disk of the node is completely full: the agent cannot note the run, and removes nothing without that. Free a few MB by hand, then ask again"
		}
		l.endRun(control.RunStopped, why)
		return
	}
	l.show()
	l.host.Changed() // the service hears that it was taken up: a look can take long
	l.log.Info("a clean-up that somebody asked for begins", "run", w.ID, "remove", w.Remove, "unusedForSeconds", w.UnusedForSeconds)
	l.begin(ctx, w)
}

// begin is the look of a run.
func (l *Loop) begin(ctx context.Context, w control.WantedCleanupRun) {
	l.nextLook = l.host.Now().Add(lookEvery)
	v, err := l.look(ctx)
	if ctx.Err() != nil {
		return
	}
	l.say(ctx, err)
	if err != nil {
		l.endRun(control.RunStopped, words(err))
		return
	}
	list := l.wanted()
	if why := l.stops(list); why != "" || v == nil {
		l.endRun(control.RunStopped, cmp.Or(why, "the control service does not ask for it any more"))
		return
	}
	l.runFor = w.UnusedForSeconds
	due := slices.DeleteFunc(judge(*v, within(list, l.runFor), l.notes.counters), func(t thing) bool { return t.State != control.CleanupDue || t.Kind == control.CleanupNetwork })
	for i := range due {
		if t := &due[i]; t.Kind == control.CleanupContainer {
			t.OwnBytes = l.written(ctx, t.ID)
		}
	}
	own := func(t thing) int64 {
		if t.OwnBytes == nil {
			return -1
		}
		return *t.OwnBytes
	}
	slices.SortStableFunc(due, func(a, b thing) int { // "container" comes before "image", whose image is free then
		return cmp.Or(strings.Compare(a.Kind, b.Kind), cmp.Compare(own(b), own(a)), strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	due = due[:min(len(due), control.MaxCleanupFound)]
	r, at := *l.notes.Run, l.notes.LookedAt.UTC().Truncate(time.Second)
	r.LookedAt, r.Things, l.runQueue = &at, make([]control.CleanupDueThing, 0, len(due)), nil
	for _, t := range due {
		r.Things = append(r.Things, control.CleanupDueThing{Kind: t.Kind, ID: t.ID, Name: cut(t.Name, control.MaxCleanupName), OwnBytes: t.OwnBytes, UnusedForSeconds: t.UnusedForSeconds})
		if w.Remove {
			l.runQueue = append(l.runQueue, t.key())
		}
	}
	l.notes.Run = &r
	if len(l.runQueue) == 0 {
		l.endRun(control.RunDone, "")
		return
	}
	if err := l.write(); err != nil {
		l.endRun(control.RunStopped, words(err))
		return
	}
	l.show()
	l.host.Changed()
}

// goOn removes the next thing of the run, or ends it.
func (l *Loop) goOn(ctx context.Context, now time.Time) {
	if len(l.runQueue) == 0 {
		l.endRun(control.RunDone, "")
		return
	}
	if now.Before(l.nextRemoval) {
		return
	}
	k := l.runQueue[0]
	l.runQueue = l.runQueue[1:]
	if err := l.remove(ctx, k, true); err != nil && ctx.Err() == nil {
		l.say(ctx, err)
		l.endRun(control.RunStopped, words(err))
	}
}

// count adds a removal of the run, or one that failed.
func (l *Loop) count(gone bool, freed *int64) {
	r := *l.notes.Run
	if gone {
		r.Removed++
	} else {
		r.Failed++
	}
	if freed != nil {
		r.FreedBytes += *freed
	}
	l.notes.Run = &r
}

// endRun notes how the run ended. When that cannot be written, the disk still has its id, or nothing was removed.
func (l *Loop) endRun(state, problem string) {
	r := *l.notes.Run
	r.State = state
	if problem != "" {
		problem = cut(problem, control.MaxCleanupProblem)
		r.Problem = &problem
	}
	l.notes.Run, l.runQueue = &r, nil
	l.nextRemoval = l.host.Now().Add(between)
	if r.Removed > 0 {
		l.queue = nil // most of it is gone; the next look finds the rest
	}
	l.log.Info("the clean-up that somebody asked for has ended", "run", r.ID, "state", r.State, "removed", r.Removed, "failed", r.Failed, "problem", problem)
	if err := l.write(); err != nil {
		l.log.Warn("the end of a clean-up cannot be noted", "run", r.ID, "error", err)
	}
	l.reserve()
	l.show()
	l.host.Changed()
}

// interrupted ends a run that the agent was in the middle of when it, or its loop, began again.
func (l *Loop) interrupted() {
	if l.running() {
		r, problem := *l.notes.Run, "the agent of the node was started again before the run was through"
		r.State, r.Problem = control.RunStopped, &problem
		l.notes.Run, l.runQueue = &r, nil
		l.show()
	}
}

// words are those of an error, in one line.
func words(err error) string { return strings.Join(strings.Fields(engine.Words(err)), " ") }
