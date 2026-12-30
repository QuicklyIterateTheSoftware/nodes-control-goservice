package services

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"reflect"
	"slices"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers/docjson"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/redact"
)

const (
	maxTasks = 1000 // in a report
	// lastEnded is how many tasks that ended by themselves are reported beside those that are wanted.
	lastEnded = 5
)

// show writes down what the report says of a service. state takes the place of what Swarm says, when it is not "".
func (l *Loop) show(ctx context.Context, s *situation, state string) {
	w := s.want
	if s.live == nil && (w == nil || w.Wanted != control.WantedRunning) {
		l.unshow(s) // nothing is there, and nothing should be
		return
	}
	r := control.ReportedService{ID: s.id, Generation: l.shownGeneration(s), Tasks: []control.ReportedTask{}, Result: l.shownResult(s)}
	docker, own := "", s
	if s.live == nil && len(s.found) == 1 && s.found[0].Labels[labelID] == "" {
		// It is there, and waits to be taken over.
		other := *s
		other.live, other.tasks = &s.found[0], s.foundTasks
		s = &other
	}
	if s.live == nil {
		r.State, r.Name, r.Consumer = control.StateGone, w.Name, some(w.Consumer)
	} else {
		hide := l.redactor(s)
		r.Name, r.Consumer, r.Image, r.Replicas = s.live.Name, some(s.live.Labels[labelConsumer]), s.live.Image, int(min(s.live.Replicas, 1<<20))
		if !s.live.Replicated {
			for _, t := range s.tasks {
				if wanted(t) {
					r.Replicas++
				}
			}
		}
		r.Running = int(l.running(s))
		if u := s.live.Update; u != nil {
			r.Update = &control.ServiceStatus{State: u.State, Message: some(clip(hide.Text(u.Message)))}
			if at := u.StartedAt; !at.IsZero() {
				r.Update.StartedAt = &at
			}
		}
		r.State, r.Live = stateOf(s, r), l.live(ctx, s.live)
		r.Tasks = tasksOf(s, hide)
		if own.live != nil {
			docker, r.InspectHash = s.live.ID, l.hashOf(s)
		} else {
			r.Consumer = some(w.Consumer)
		}
	}
	if state != "" {
		r.State = state
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !s.it.tried { // what follows can take long, and the report of the others does not wait for it
		s.it.tried = true
		l.host.Changed()
	}
	if before := s.it.shown; before == nil || s.it.docker != docker || !reflect.DeepEqual(*before, r) {
		s.it.shown, s.it.docker = &r, docker
		l.host.Changed()
	}
}

// shownGeneration is the one that the report is about: the wanted one only once it was taken over here, as the control service takes it for begun then.
func (l *Loop) shownGeneration(s *situation) int64 {
	w, n := s.want, s.note
	switch {
	case n.open():
		return n.Generation
	case w != nil && w.Wanted == control.WantedRunning && (w.Settled || n.Generation == w.Generation):
		return w.Generation
	}
	return generation(s.live)
}

// shownResult is that of the last generation here, until the control service has it.
func (l *Loop) shownResult(s *situation) *control.ServiceResult {
	w, n := s.want, s.note
	switch {
	case w == nil, w.Settled && w.Generation >= n.Generation, n.Generation == 0:
		return nil
	case n.Result == nil:
		return &control.ServiceResult{Generation: n.Generation, Outcome: control.OutcomePending, FailedTasks: []control.FailedTask{}, HealthySince: healthySince(s), ImageLocal: n.Local}
	case n.Result.Outcome == "":
		return nil
	}
	r := *n.Result
	if r.FailedTasks == nil {
		r.FailedTasks = []control.FailedTask{}
	}
	return &r
}

func stateOf(s *situation, r control.ReportedService) string {
	switch u := s.live.Update; {
	case u != nil && u.State == engine.UpdateUpdating:
		return control.StateUpdating
	case u != nil && u.State == engine.UpdateRollbackStarted:
		return control.StateRollingBack
	case s.note.open() && s.note.Accepted && generation(s.live) == s.note.Generation:
		return control.StateUpdating
	case r.Replicas == 0:
		return control.StateStopped
	case r.Running >= r.Replicas:
		return control.StateRunning
	}
	return control.StateDegraded
}

// tasksOf are the tasks that are wanted, and the last ones that failed or ended by themselves: one that Swarm has shut down is neither.
func tasksOf(s *situation, hide *redact.Redactor) []control.ReportedTask {
	var shown, ended []engine.Task
	for _, t := range s.tasks {
		if wanted(t) {
			shown = append(shown, t)
		} else if t.State == engine.TaskFailed || t.State == engine.TaskRejected || t.State == engine.TaskComplete {
			ended = append(ended, t)
		}
	}
	slices.SortFunc(ended, func(a, b engine.Task) int { return b.CreatedAt.Compare(a.CreatedAt) })
	shown = append(shown[:min(len(shown), maxTasks-lastEnded)], ended[:min(len(ended), lastEnded)]...)
	out := make([]control.ReportedTask, 0, len(shown))
	for _, t := range shown {
		one := control.ReportedTask{ID: t.ID, Slot: t.Slot, NodeID: some(t.NodeID), Wanted: t.DesiredState, State: t.State, Error: some(clip(hide.Text(t.Err))), ExitCode: t.ExitCode,
			Image: t.Image, Container: some(t.ContainerID), Deployment: some(t.Labels[labelDeployment])}
		if at := t.At; !at.IsZero() {
			one.Since = &at
		}
		out = append(out, one)
	}
	return out
}

// hashOf is that of the inspect document as it would be sent now.
func (l *Loop) hashOf(s *situation) *string {
	key := hides{want: s.want, docker: s.live.ID, version: s.live.Version}
	l.mu.Lock()
	hash, same := s.it.hash, s.it.hashOf == key
	l.mu.Unlock()
	if same {
		return some(hash)
	}
	_, hash, err := document(s.live, s.want, l.sealedValues(s.want))
	if err != nil {
		l.log.Warn("the inspect document of a service cannot be made", "service", s.id, "error", err)
	}
	l.mu.Lock()
	s.it.hash, s.it.hashOf = hash, key
	l.mu.Unlock()
	return some(hash)
}

// document is Docker's inspect document as it may leave the machine, and its hash. Left out is what changes without a change of the service.
func document(s *engine.Service, w *control.WantedService, values []string) ([]byte, string, error) {
	doc, err := docjson.Decode(s.Raw)
	if err != nil {
		return nil, "", err
	}
	delete(doc, "Version")
	delete(doc, "UpdatedAt")
	var more []string
	if w != nil {
		more = w.SecretNames
	}
	for _, which := range []string{"Spec", "PreviousSpec"} {
		values = append(values, veil(doc[which], more)...)
	}
	// Nothing but known values here: a document has many words that only look like a secret.
	if hide := redact.New(values...); len(values) > 0 {
		doc, _ = docjson.EachText(doc, hide.Values).(map[string]any)
	}
	raw, err := docjson.Fit(doc, control.MaxServiceInspect, "ID")
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:]), nil
}

// veil blanks the secret variables of a specification, and gives what they were. Without the label those are all, and then the values are not given: they are not all secret, so they may stand elsewhere.
func veil(spec any, more []string) (values []string) {
	at := func(v any, name string) any { m, _ := v.(map[string]any); return m[name] }
	labels, _ := at(spec, "Labels").(map[string]any)
	text := map[string]string{}
	for name, value := range labels {
		if t, ok := value.(string); ok {
			text[name] = t
		}
	}
	names, known := secretNames(text)
	for _, name := range more {
		names[name] = true
	}
	environment, _ := at(at(at(spec, "TaskTemplate"), "ContainerSpec"), "Env").([]any)
	for i := range environment {
		one, _ := environment[i].(string)
		name, value, _ := strings.Cut(one, "=")
		if known && !names[name] {
			continue
		}
		if names[name] {
			values = append(values, value)
		}
		environment[i] = name + "=" + redact.Blank
	}
	return values
}
