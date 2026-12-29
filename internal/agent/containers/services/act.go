package services

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

const (
	// taskTimeout is how long one task may take when no definition says it, as after a takeover.
	taskTimeout = 180 * time.Second
	// maxMissing is how often a service is sent again when Docker says that a network or a secret is gone which was there a moment ago.
	maxMissing = 3
	// maxResolverWait is how long a new service waits for the address of its resolver, which has none for a moment after its own start.
	maxResolverWait = 30 * time.Second
)

// begin starts the wanted generation: it is noted before anything else happens for it.
func (l *Loop) begin(ctx context.Context, s *situation) result {
	w := s.want
	if ok, res := l.mayWrite(ctx, s); !ok {
		return res
	}
	next := s.note.lasting()
	next.Generation, next.Operation, next.Begun, next.Secrets = w.Generation, w.Operation, l.host.Now().UTC(), w.SecretNames
	next.Within, next.Monitor = within(w), monitor(w)
	if s.live != nil {
		next.Docker, next.ImageBefore = s.live.ID, s.expected()
		if w.Operation == control.OperationRestart || w.Operation == control.OperationScale {
			next.Image = next.ImageBefore // whatever Docker has by now: these two bring no image
		}
		if w.Operation == control.OperationDeploy {
			key, err := l.contentOf(ctx, s)
			if err != nil {
				return l.blame(ctx, s, "the image that it has cannot be looked at", err)
			}
			next.Content = key
		}
	}
	l.log.Info("a generation of a service begins", "service", s.id, "name", w.Name, "generation", w.Generation, "operation", w.Operation)
	return l.note(ctx, s, next)
}

// within is the time that a generation has: that of one task, and for each further replica that of its health check.
func within(w *control.WantedService) time.Duration {
	first, each := taskTimeout, 90*time.Second // three of Docker's checks
	if d := w.Definition; d != nil {
		first = time.Duration(d.TimeoutSeconds) * time.Second
		if h := d.Health; h != nil {
			each = time.Duration(h.StartPeriodSeconds+h.Retries*h.IntervalSeconds) * time.Second
		}
	}
	replicas := 1
	if w.Replicas != nil {
		replicas = max(*w.Replicas, 1)
	}
	return first + time.Duration(replicas-1)*each
}

func monitor(w *control.WantedService) time.Duration {
	if w.Definition == nil || w.Definition.Update.MonitorSeconds == 0 {
		return 5 * time.Second // Docker's own
	}
	return time.Duration(w.Definition.Update.MonitorSeconds) * time.Second
}

// adopt takes over a generation that another manager began, or this one before its notes were lost.
func (l *Loop) adopt(ctx context.Context, s *situation) result {
	w := s.want
	next := s.note.lasting()
	now := l.host.Now().UTC()
	next.Generation, next.Operation, next.Begun, next.Secrets = w.Generation, w.Operation, now, w.SecretNames
	next.Within, next.Monitor, next.Adopted, next.Accepted = within(w), monitor(w), true, true
	next.Until = now.Add(next.Within)
	if s.live != nil {
		next.Docker = s.live.ID
	}
	return l.note(ctx, s, next)
}

// finish goes on with a generation that has begun.
func (l *Loop) finish(ctx context.Context, s *situation) result {
	w, n := s.want, &s.note
	if n.Accepted {
		return l.judge(ctx, s)
	}
	if n.Sending && s.live != nil {
		u := s.live.Update
		rolled := u != nil && (u.State == engine.UpdateRollbackStarted || u.State == engine.UpdateRollbackPaused || u.State == engine.UpdateRollbackCompleted)
		if generation(s.live) == n.Generation || n.Before.Service == s.live.ID && rolled && !u.StartedAt.Equal(n.Before.Started) {
			return l.accepted(ctx, s, s.live.ID) // Docker had heard it, though nobody heard Docker
		}
	}
	if w.Generation != n.Generation || w.Wanted != control.WantedRunning {
		// Docker never got it, and something else is wanted by now.
		return l.note(ctx, s, n.lasting())
	}
	if w.Operation == control.OperationTakeover {
		return l.takeover(ctx, s)
	}
	if s.live == nil {
		if res, ok := l.nameIsFree(ctx, s); !ok {
			return res
		}
		if w.Operation != control.OperationDeploy && (!w.Recreate || w.Definition == nil) {
			return l.fails(ctx, s, control.ReasonNotFound, "the service is not there")
		}
		return l.deploy(ctx, s)
	}
	switch w.Operation {
	case control.OperationRestart:
		doc, err := s.live.Spec.WithForceUpdate(s.live.Spec.ForceUpdate() + 1)
		return l.change(ctx, s, doc, err)
	case control.OperationScale:
		doc, err := s.live.Spec.WithReplicas(uint64(max(*w.Replicas, 0)))
		return l.change(ctx, s, doc, err)
	}
	return l.deploy(ctx, s)
}

// change sends the document of the live service back, with this generation in its labels.
func (l *Loop) change(ctx context.Context, s *situation, doc engine.ServiceDocument, err error) result {
	if err == nil {
		doc, err = doc.WithLabels(l.stamped(s, s.live.Labels))
	}
	if err != nil {
		return l.fails(ctx, s, control.ReasonRefused, err.Error())
	}
	return l.send(ctx, s, doc, nil, s.note)
}

// stamped are labels with this network's own.
func (l *Loop) stamped(s *situation, labels map[string]string) map[string]string {
	out := maps.Clone(labels)
	if out == nil {
		out = map[string]string{}
	}
	out[labelID], out[labelGeneration], out[labelConsumer] = s.id, strconv.FormatInt(s.want.Generation, 10), s.want.Consumer
	return out
}

// nameIsFree looks for a service that has the name and is not this one.
func (l *Loop) nameIsFree(ctx context.Context, s *situation) (result, bool) {
	other, err := l.docker.Service(ctx, s.want.Name)
	switch {
	case engine.IsNotFound(err):
		return result{}, true
	case err != nil:
		return l.blame(ctx, s, "its name cannot be looked for", err), false
	case other.Labels[labelID] == s.id: // since the last look
		return result{more: true}, false
	case other.Labels[labelID] != "":
		return l.fails(ctx, s, control.ReasonRefused, "the name belongs to the service "+other.Labels[labelID]+" of this network"), false
	}
	return l.fails(ctx, s, control.ReasonRefused, "there is a service "+s.want.Name+" that is not this network's: take it over first"), false
}

// send gives Docker a new service, or a new version of the live one. Before that it is noted, with what is there now: so nobody sends it twice.
func (l *Loop) send(ctx context.Context, s *situation, doc engine.ServiceDocument, login *engine.Login, next note) result {
	if ok, res := l.mayWrite(ctx, s); !ok {
		return res
	}
	next.Sending, next.Before = true, before{}
	if next.Operation == control.OperationDeploy || next.Operation == control.OperationTakeover {
		next.Image = doc.Image()
	}
	if s.live != nil {
		next.Before = before{Service: s.live.ID, Version: s.live.Version}
		if s.live.Update != nil {
			next.Before.Started = s.live.Update.StartedAt
		}
		for _, t := range s.tasks {
			next.Before.Tasks = append(next.Before.Tasks, t.ID)
		}
	}
	if err := l.put(s, next); err != nil {
		return l.blame(ctx, s, "how far it is cannot be noted", err)
	}
	id, warnings, err := l.sendNow(ctx, s, doc, login)
	for _, w := range warnings {
		l.log.Warn("Docker warns", "service", s.id, "warning", clip(l.redactor(s).Text(w)))
	}
	switch {
	case err == nil:
		return l.accepted(ctx, s, id)
	case ctx.Err() != nil:
		return result{}
	case silent(err):
		return l.blame(ctx, s, "Docker does not take it", err)
	case engine.IsOutOfSequence(err), engine.IsNotFound(err), s.live == nil && engine.IsConflict(err):
		return result{failing: true, pause: l.o.Poll} // it is another one by now
	case engine.IsMissingReference(err):
		if s.it.missing++; s.it.missing < maxMissing {
			return result{failing: true, pause: l.o.Poll}
		}
		return l.fails(ctx, s, control.ReasonNotFound, engine.Words(err))
	}
	return l.fails(ctx, s, control.ReasonRefused, engine.Words(err))
}

func (l *Loop) sendNow(ctx context.Context, s *situation, doc engine.ServiceDocument, login *engine.Login) (id string, warnings []string, err error) {
	if s.live == nil {
		return l.docker.CreateService(ctx, doc, login)
	}
	warnings, err = l.docker.UpdateService(ctx, s.live.ID, s.live.Version, doc, login)
	return s.live.ID, warnings, err
}

// accepted notes that Docker has it.
func (l *Loop) accepted(ctx context.Context, s *situation, docker string) result {
	s.it.missing = 0
	next := s.note
	next.Accepted, next.Docker, next.Until = true, docker, l.host.Now().UTC().Add(next.Within)
	l.log.Info("Docker has a generation of a service", "service", s.id, "generation", next.Generation, "operation", next.Operation, "kept", next.Kept)
	return l.note(ctx, s, next)
}

// takeover puts the labels on a service that somebody else started. Nothing else of it changes, so its tasks run on.
func (l *Loop) takeover(ctx context.Context, s *situation) result {
	if s.live != nil { // it has the label, but not of this generation
		return l.change(ctx, s, s.live.Spec, nil)
	}
	all := s.found
	switch {
	case len(all) == 0:
		return l.fails(ctx, s, control.ReasonNotFound, "there is no service of the application "+s.want.Application)
	case len(all) > 1:
		return l.fails(ctx, s, control.ReasonRefused, "there are "+strconv.Itoa(len(all))+" services of the application "+s.want.Application)
	case all[0].Labels[labelID] != "":
		return l.fails(ctx, s, control.ReasonRefused, "the service "+all[0].Name+" belongs to this network already, as "+all[0].Labels[labelID])
	case busy(all[0].Update):
		return result{pause: l.o.Poll, trouble: "the service " + all[0].Name + " is being updated: it is taken over after that"}
	}
	s.live = &all[0]
	return l.change(ctx, s, s.live.Spec, nil)
}

// release takes the labels off. The service runs on, and is nobody's here.
func (l *Loop) release(ctx context.Context, s *situation) result {
	if s.live == nil {
		l.unshow(s)
		return l.forget(ctx, s)
	}
	if busy(s.live.Update) {
		return result{pause: l.o.Poll, trouble: l.notYet(s)}
	}
	if ok, res := l.mayWrite(ctx, s); !ok {
		return res
	}
	labels := maps.Clone(s.live.Labels)
	maps.DeleteFunc(labels, func(name, _ string) bool { return strings.HasPrefix(name, control.OwnLabels) })
	doc, err := s.live.Spec.WithLabels(labels)
	if err != nil {
		return l.blame(ctx, s, "its labels cannot be taken off", err)
	}
	if _, err := l.docker.UpdateService(ctx, s.live.ID, s.live.Version, doc, nil); err != nil {
		if engine.IsOutOfSequence(err) || engine.IsNotFound(err) {
			return result{failing: true, pause: l.o.Poll}
		}
		return l.blame(ctx, s, "its labels cannot be taken off", err)
	}
	l.log.Info("a service was handed back", "service", s.id, "name", s.live.Name)
	return result{more: true}
}

// notYet says why a service that is to be handed back still has its labels: to take them off is an update too, and would come into the middle of the one that runs.
func (l *Loop) notYet(s *situation) string {
	why := "it is handed back once its last request is decided"
	if s.live != nil && busy(s.live.Update) {
		why = "Swarm is updating it, and it is handed back after that"
		if s.live.Update.State == engine.UpdateRollbackStarted {
			why = "Swarm is putting the version before back, and it is handed back after that"
		}
	}
	for _, t := range s.tasks { // one that Swarm cannot start holds the update up, for ever if need be
		if wanted(t) && t.State != engine.TaskRunning && t.Err != "" {
			why += ". It waits for this: " + describe(t)
			break
		}
	}
	return clip(l.redactor(s).Text(why))
}

// unshow takes a service out of the report.
func (l *Loop) unshow(s *situation) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if s.it.shown != nil {
		s.it.shown, s.it.docker = nil, ""
		l.host.Changed()
	}
}

// forget drops the note of a service that is not this network's any more.
func (l *Loop) forget(ctx context.Context, s *situation) result {
	if err := l.put(s, note{}); err != nil {
		return l.blame(ctx, s, "that it is gone cannot be noted", err)
	}
	return result{}
}

// end removes a service. With data it is gone only when no task has that any more.
func (l *Loop) end(ctx context.Context, s *situation) result {
	if s.live != nil {
		if ok, res := l.mayWrite(ctx, s); !ok {
			return res
		}
		next := note{Leaving: s.note.Leaving, Docker: s.live.ID}
		if s.live.Spec.HasMounts() && !slices.Contains(next.Leaving, s.live.ID) {
			next.Leaving = append(slices.Clone(next.Leaving), s.live.ID)
		}
		if err := l.put(s, next); err != nil {
			return l.blame(ctx, s, "its end cannot be noted", err)
		}
		if err := l.docker.RemoveService(ctx, s.live.ID); err != nil && !engine.IsNotFound(err) {
			return l.blame(ctx, s, "it cannot be removed", err)
		}
		l.log.Info("a service was removed", "service", s.id, "name", s.live.Name)
		return result{more: true}
	}
	if len(s.note.Leaving) > 0 {
		left, err := l.lingers(ctx, s, s.note.Leaving)
		if err != nil {
			return l.blame(ctx, s, "its last tasks cannot be looked at", err)
		}
		if left {
			return result{pause: l.o.Poll, trouble: "its last tasks have not ended yet"}
		}
	}
	l.unshow(s)
	l.mu.Lock()
	l.sweep = true
	l.mu.Unlock()
	return l.forget(ctx, s)
}

// lingers reports whether a task of services that are gone may still run. Of a node that is down nobody knows, and nobody waits for it.
func (l *Loop) lingers(ctx context.Context, s *situation, services []string) (bool, error) {
	tasks, err := l.docker.Tasks(ctx)
	if err != nil {
		return false, err
	}
	for _, t := range tasks {
		if slices.Contains(services, t.ServiceID) && !t.Ended() && t.NodeID != "" && !isDown(s.facts.nodes, t.NodeID) {
			return true, nil
		}
	}
	for _, id := range services { // Swarm forgets a task a moment before Docker has ended its container
		list, err := l.docker.Containers(ctx, engine.LabelServiceID+"="+id)
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(list, func(c engine.Container) bool {
			return c.State != "exited" && c.State != "dead" && c.State != "created"
		}) {
			return true, nil
		}
	}
	return false, nil
}

func isDown(nodes []control.ReportedSwarmNode, id string) bool {
	i := slices.IndexFunc(nodes, func(n control.ReportedSwarmNode) bool { return n.ID == id })
	return i < 0 || nodes[i].State == "down"
}

// comesBack reports whether a service that is gone is made again: its definition was a good one.
func (l *Loop) comesBack(s *situation) bool {
	w, n := s.want, s.note
	if w.Definition == nil || w.Replicas == nil {
		return false
	}
	good := n.Generation == w.Generation && n.Result != nil && n.Result.Outcome == control.OutcomeHealthy
	return w.Settled && w.Recreate || good && (w.Operation == control.OperationDeploy || w.Recreate)
}

// recreate makes a service again as it was. That is no new generation, and has no result.
func (l *Loop) recreate(ctx context.Context, s *situation) result {
	if ok, res := l.mayWrite(ctx, s); !ok {
		return res
	}
	waits := func(res result) result {
		if res.trouble != "" {
			res.trouble = clip("the service is gone, and cannot be made again: " + res.trouble)
		}
		if res.failing && !res.more {
			res.pause = makeAgain
		}
		return res
	}
	if other, err := l.docker.Service(ctx, s.want.Name); err == nil && other.Labels[labelID] != s.id {
		return waits(result{failing: true, trouble: "its name belongs to another one by now"})
	} else if err != nil && !engine.IsNotFound(err) {
		return l.blame(ctx, s, "its name cannot be looked for", err)
	}
	doc, login, res, ok := l.prepare(ctx, s, false)
	if !ok {
		return waits(res)
	}
	if ok, res := l.mayWrite(ctx, s); !ok {
		return res
	}
	id, _, err := l.docker.CreateService(ctx, doc, login)
	if err != nil && !engine.IsConflict(err) {
		return waits(l.blame(ctx, s, "Docker does not take it", err))
	}
	if err == nil {
		l.log.Info("a service that was gone was made again", "service", s.id, "name", s.want.Name)
		next := s.note
		next.Docker, next.Image = id, doc.Image()
		if err := l.put(s, next); err != nil {
			l.log.Warn("a new service cannot be noted", "service", s.id, "error", err)
		}
	}
	return result{more: true}
}

// fails decides a generation without Docker.
func (l *Loop) fails(ctx context.Context, s *situation, reason, problem string) result {
	return l.settle(ctx, s, control.OutcomeFailed, reason, problem, nil)
}

// settle notes what became of a generation. It is never begun again.
func (l *Loop) settle(ctx context.Context, s *situation, outcome, reason, problem string, failed []control.FailedTask) result {
	if ctx.Err() != nil {
		return result{}
	}
	at := l.host.Now().UTC()
	r := &control.ServiceResult{Generation: s.note.Generation, Outcome: outcome, Kept: s.note.Kept && outcome == control.OutcomeHealthy, FailedTasks: failed, At: &at}
	if reason != "" {
		r.Reason = &reason
	}
	if problem = clip(l.redactor(s).Text(problem)); problem != "" {
		r.Problem = &problem
	}
	r.ImageLocal = s.note.Local
	if outcome == control.OutcomeHealthy {
		r.HealthySince = healthySince(s)
	}
	if s.note.Digest != "" {
		digest := s.note.Digest
		r.ImageDigest = &digest
	}
	next := s.note
	next.Result = r
	next.Before, next.Sending, next.Message, next.Until = before{}, false, "", time.Time{}
	l.log.Info("a generation of a service is decided", "service", s.id, "generation", r.Generation, "outcome", outcome, "reason", reason, "kept", r.Kept, "problem", problem)
	l.mu.Lock()
	l.sweep = true
	s.it.uses = nil
	l.askNow(2, false)
	l.mu.Unlock()
	return l.note(ctx, s, next)
}

// describe is a task in a sentence.
func describe(t engine.Task) string {
	return fmt.Sprintf("task %s is %s: %s", t.ID, t.State, cmp.Or(t.Err, t.Message, "no reason"))
}
