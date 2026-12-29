package services

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// maxSteps is far more than any way to a goal has. Whoever gets there goes in a circle.
const maxSteps = 50

// result is how a step went.
type result struct {
	more    bool          // look again at once
	failing bool          // it goes on after the pause only, unless the list changes
	pause   time.Duration // 0 is until something happens
	trouble string        // for people
	silent  bool          // Docker or its swarm did not answer
	daemon  time.Time     // the Docker daemon of the step, zero for a fault of the agent
}

// situation is what a step decides by.
type situation struct {
	id     string
	it     *item
	want   *control.WantedService // nil: no list has it
	remove bool
	note   note
	facts  facts

	live  *engine.Service // the one with the ID in its label, nil when Swarm says that there is none
	tasks []engine.Task   // of live
	// found are the services that a takeover could mean, as long as it is not done, and foundTasks those of the first one.
	found      []engine.Service
	foundTasks []engine.Task
	local      bool // the image is not from the registry this time, but was here
}

// kick lets the worker of a service look, soon. forced does not wait for the end of a pause. The lock is held.
func (l *Loop) kick(id string, forced bool) {
	if id == "" || l.notes == nil || l.ctx == nil || l.ctx.Err() != nil {
		return
	}
	it := l.items[id]
	if it == nil {
		it = &item{}
		l.items[id] = it
	}
	if it.busy {
		it.dirty, it.forced = true, it.forced || forced
		return
	}
	if it.failing && !forced && l.host.Now().Before(it.again) {
		return
	}
	it.busy, it.failing, it.again = true, false, time.Time{}
	ctx := l.ctx
	l.wg.Go(func() { l.work(ctx, id, it) })
}

// work is the worker. There is at most one for each service.
func (l *Loop) work(ctx context.Context, id string, it *item) {
	for steps := 1; ; steps++ {
		var res result
		if l.guard("the work on service "+id, func() { res = l.step(ctx, id, it) }) {
			res = result{failing: true, pause: lookEvery, trouble: "the agent of the node has a fault with this service; its log says more"}
		}
		if res.more && steps >= maxSteps {
			res = result{failing: true, pause: lookEvery, trouble: "it does not get to what is wanted"}
		}
		if l.rests(ctx, id, it, res) {
			return
		}
	}
}

// rests ends the worker, unless there is more to do.
func (l *Loop) rests(ctx context.Context, id string, it *item, res result) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ctx.Err() == nil {
		if it.trouble != res.trouble || !it.tried && !res.more {
			it.trouble = res.trouble
			l.host.Changed()
		}
		it.tried = it.tried || !res.more
		if res.more || it.forced || it.dirty && !res.failing {
			it.dirty, it.forced = false, false
			return false
		}
	}
	it.busy, it.failing, it.daemon, it.again = false, res.failing, res.daemon, time.Time{}
	it.dirty, it.forced = false, false
	if res.pause > 0 {
		it.again = l.host.Now().Add(res.pause)
	}
	if res.silent {
		l.askNow(2, true) // whether it is there at all. Only now: the look ends the pause when another daemon runs
	}
	if it.shown == nil && it.trouble == "" && res.pause == 0 && ctx.Err() == nil {
		delete(l.items, id)
		l.askNow(2, false) // the revision may be carried out with this
	}
	return true
}

// step looks at a service, and does one thing for it.
func (l *Loop) step(ctx context.Context, id string, it *item) (res result) {
	daemon := l.o.DaemonStart()
	defer func() { res.daemon = daemon }()
	l.mu.Lock()
	s := situation{id: id, it: it, want: l.wanted[id], facts: l.facts}
	s.remove = s.want == nil && l.removals[id]
	notes := l.notes
	l.mu.Unlock()
	s.note = notes.get(id)
	if s.facts.swarm == "" {
		return result{failing: true, pause: tryAgain} // the look says when it is back, and the report that it is away
	}
	if err := l.observe(ctx, &s); err != nil {
		return l.blame(ctx, &s, "it cannot be looked at", err)
	}
	if err := l.search(ctx, &s); err != nil {
		return l.blame(ctx, &s, "the service cannot be looked for", err)
	}
	l.show(ctx, &s, "")
	return l.decide(ctx, &s)
}

// observe asks Swarm for the service and its tasks.
func (l *Loop) observe(ctx context.Context, s *situation) error {
	select {
	case l.reads <- struct{}{}:
		defer func() { <-l.reads }()
	case <-ctx.Done():
		return ctx.Err()
	}
	for try := 0; ; try++ {
		s.live, s.tasks = nil, nil
		list, err := l.docker.Services(ctx, labelID+"="+s.id)
		if err != nil {
			return err
		}
		// Somebody could have copied the labels to another service. The first one is meant.
		slices.SortFunc(list, func(a, b engine.Service) int {
			return a.CreatedAt.Compare(b.CreatedAt)
		})
		for i := range list {
			if list[i].Labels[labelID] == s.id && (s.live == nil || list[i].ID == s.note.Docker) {
				s.live = &list[i]
			}
		}
		if s.live == nil {
			return nil
		}
		s.tasks, err = l.docker.Tasks(ctx, s.live.ID)
		if engine.IsNotFound(err) && try < 3 {
			continue // it went away in between
		}
		slices.SortFunc(s.tasks, func(a, b engine.Task) int {
			if a.Slot != b.Slot {
				return a.Slot - b.Slot
			}
			return a.CreatedAt.Compare(b.CreatedAt)
		})
		return err
	}
}

// search looks for the service that is to be taken over. It has no label of this network yet, so observe does not find it.
func (l *Loop) search(ctx context.Context, s *situation) (err error) {
	w := s.want
	if s.live != nil || w == nil || w.Wanted != control.WantedRunning || w.Operation != control.OperationTakeover || w.Settled || s.note.Generation == w.Generation && s.note.Result != nil {
		return nil
	}
	all, err := l.docker.Services(ctx, labelApplication+"="+w.Application)
	if err != nil {
		return err
	}
	s.found = slices.DeleteFunc(all, func(o engine.Service) bool { return o.Labels[labelApplication] != w.Application })
	if len(s.found) == 1 && s.found[0].Labels[labelID] == "" {
		s.foundTasks, err = l.docker.Tasks(ctx, s.found[0].ID)
		if engine.IsNotFound(err) { // it went away in between
			s.found, err = nil, nil
		}
	}
	return err
}

// generation is that of the label, 0 without one.
func generation(s *engine.Service) int64 {
	if s == nil {
		return 0
	}
	n, err := strconv.ParseInt(s.Labels[labelGeneration], 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// decide does the next thing for a service.
func (l *Loop) decide(ctx context.Context, s *situation) result {
	w, n := s.want, &s.note
	switch {
	case w != nil && w.Wanted == control.WantedEnded, w == nil && s.remove:
		return l.end(ctx, s)
	case w == nil:
		return l.idle(s) // an orphan. What has begun is finished when the list has it again.
	case w.Definition != nil && w.Definition.Swarm != "" && w.Definition.Swarm != s.facts.swarm:
		return result{pause: lookEvery, trouble: "it is for the swarm " + w.Definition.Swarm + ", and this node is in " + s.facts.swarm}
	case w.Settled && w.Generation >= n.Generation && (n.open() || n.Generation == w.Generation && len(n.Result.FailedTasks) > 0):
		// The control service has a result. This one is nobody's any more, but that it was a good version.
		next := *n
		next.Result = &control.ServiceResult{Generation: n.Generation}
		if n.Result != nil {
			next.Result.Outcome = n.Result.Outcome
		}
		return l.note(ctx, s, next)
	case n.open():
		res := l.finish(ctx, s)
		if w.Wanted == control.WantedReleased && !res.more && res.trouble == "" {
			res.trouble = l.notYet(s)
		}
		return res
	case w.Wanted == control.WantedReleased:
		return l.release(ctx, s)
	case generation(s.live) > w.Generation:
		return result{pause: lookEvery, trouble: "Docker has generation " + strconv.FormatInt(generation(s.live), 10) + " of it, which is newer than the wanted one: it is left alone"}
	case w.Settled || n.Generation == w.Generation && n.Result.Outcome != "":
		if s.live == nil && l.comesBack(s) {
			return l.recreate(ctx, s)
		}
		res := l.idle(s)
		res.trouble = l.otherImage(ctx, s)
		return res
	case s.live != nil && generation(s.live) == w.Generation, w.Begun && w.Operation != control.OperationTakeover, n.Generation == w.Generation:
		// Somebody began it, here or on another manager. What became of it is in Swarm; it is not begun again.
		return l.adopt(ctx, s)
	}
	return l.begin(ctx, s)
}

// idle is for a service that nothing is to be done with.
func (l *Loop) idle(s *situation) result {
	switch {
	case s.live == nil:
		return result{}
	case busy(s.live.Update):
		return result{pause: l.o.Poll}
	case l.running(s) < s.live.Replicas:
		return result{pause: tryAgain}
	}
	return result{}
}

// busy says that Swarm replaces tasks.
func busy(u *engine.UpdateStatus) bool {
	return u != nil && (u.State == engine.UpdateUpdating || u.State == engine.UpdateRollbackStarted)
}

// note writes the note of a service, and lets it be looked at again.
func (l *Loop) note(ctx context.Context, s *situation, next note) result {
	if err := l.put(s, next); err != nil {
		return l.blame(ctx, s, "how far it is cannot be noted", err)
	}
	return result{more: true}
}

func (l *Loop) put(s *situation, next note) error {
	if err := l.notes.put(s.id, next); err != nil {
		return err
	}
	s.note = next
	return nil
}

// mayWrite reports whether this node may change something in the swarm now, and if not why. Two managers must not do the same work: so unless there is only one, the control service must have
// said a moment ago that this is the one.
func (l *Loop) mayWrite(ctx context.Context, s *situation) (bool, result) {
	info, err := l.docker.Info(ctx)
	if err != nil {
		return false, l.blame(ctx, s, "Docker does not say what this node is", err)
	}
	if info.SwarmRole() != "manager" || info.Swarm.Cluster.ID != s.facts.swarm || info.Swarm.Managers < 1 {
		l.ask(2, true)
		return false, result{failing: true, pause: tryAgain}
	}
	if heard := l.host.Listed(); info.Swarm.Managers == 1 || !heard.IsZero() && l.host.Now().Sub(heard) <= contactWithin {
		return true, result{}
	}
	return false, result{failing: true, pause: tryAgain, trouble: "the swarm has other managers, and the control service has not said for two minutes that this one is to act: it waits"}
}

// blame is for what Docker did not do, or this machine, when that says nothing about the version.
func (l *Loop) blame(ctx context.Context, s *situation, what string, err error) result {
	if ctx.Err() != nil {
		return result{}
	}
	if silent(err) {
		return result{failing: true, pause: tryAgain, trouble: what + ": Docker does not answer", silent: true}
	}
	text := l.redactor(s).Text(engine.Words(err))
	l.log.Warn("a service has to wait", "service", s.id, "why", what, "error", text)
	return result{failing: true, pause: tryAgain, trouble: clip(what + ": " + text)}
}

// silent reports whether Docker or its swarm did not answer.
func silent(err error) bool {
	return engine.IsUnreachable(err) || engine.IsTimeout(err) || engine.IsNoSwarm(err) || errors.Is(err, errAway)
}

func clip(text string) string {
	const most = 900
	all := []rune(text)
	if len(all) <= most {
		return text
	}
	return string(all[:most]) + "…"
}
