package services

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/redact"
)

const (
	// readLog is how much of a log is read: more than is kept, so that a secret which the cut goes through was blanked before.
	readLog      = 64 << 10
	readLogLines = 200
	logTimeout   = 10 * time.Second
)

// evidence reads what is left of the tasks that failed. What cannot be read is left out. No secret is in it.
func (l *Loop) evidence(ctx context.Context, s *situation, tasks []engine.Task) []control.FailedTask {
	hide := l.redactor(s)
	out := []control.FailedTask{}
	for _, t := range tasks {
		one := control.FailedTask{ID: t.ID, NodeID: some(t.NodeID), State: t.State, Error: some(clip(hide.Text(t.Err))), ExitCode: t.ExitCode}
		if t.ContainerID != "" {
			one.Log = some(l.logOf(ctx, t.ID, hide))
		}
		out = append(out, one)
	}
	return out
}

// keep reads what is left of the tasks of a version that Swarm rolled back, as soon as they are seen. It is not in the notes: after a restart of the agent there is what Swarm still has.
func (l *Loop) keep(ctx context.Context, s *situation) {
	if s.it.leftOf != s.note.Generation {
		s.it.left, s.it.leftOf = nil, s.note.Generation
	}
	bad := suspects(s, false)
	if slices.ContainsFunc(bad, func(t engine.Task) bool { return !has(s.it.left, t.ID) }) {
		s.it.left = l.remains(ctx, s, bad)
	}
}

// remains is the evidence of these tasks, with the log that was kept where there is none any more, and after it what was kept of those that Swarm has forgotten since: it forgets the oldest first.
func (l *Loop) remains(ctx context.Context, s *situation, tasks []engine.Task) []control.FailedTask {
	out := l.evidence(ctx, s, tasks)
	if s.it.leftOf == s.note.Generation {
		for _, one := range s.it.left {
			i := slices.IndexFunc(out, func(t control.FailedTask) bool { return t.ID == one.ID })
			switch {
			case i < 0:
				out = append(out, one)
			case out[i].Log == nil:
				out[i].Log = one.Log
			}
		}
	}
	return out[:min(len(out), control.MaxFailedTasks)]
}

func has(all []control.FailedTask, id string) bool {
	return slices.ContainsFunc(all, func(t control.FailedTask) bool { return t.ID == id })
}

func (l *Loop) logOf(ctx context.Context, task string, hide *redact.Redactor) string {
	ctx, cancel := context.WithTimeout(ctx, logTimeout)
	defer cancel()
	logs, err := l.docker.TaskLogs(ctx, task, readLogLines, readLog)
	if err != nil && len(logs.Lines) == 0 {
		l.log.Warn("the log of a task that failed cannot be read", "task", task, "error", hide.Text(engine.Words(err)))
		return ""
	}
	var b strings.Builder
	for _, line := range logs.Lines {
		b.WriteString(line.Text)
		b.WriteByte('\n')
	}
	return end(strings.TrimSpace(hide.Text(b.String())), control.MaxTaskLog)
}

// end is the end of a text, from the beginning of a line on when there is one.
func end(text string, most int) string {
	if len(text) <= most {
		return text
	}
	text = text[len(text)-most:]
	if i := strings.IndexByte(text, '\n'); i >= 0 && i < len(text)-1 {
		return text[i+1:]
	}
	for len(text) > 0 && !utf8.RuneStart(text[0]) {
		text = text[1:]
	}
	return text
}

func some(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// sealedValues are the secrets that came with the list.
func (l *Loop) sealedValues(w *control.WantedService) (values []string) {
	if w == nil {
		return nil
	}
	secrets, err := l.host.OpenService(w)
	if err != nil {
		return nil
	}
	for _, v := range secrets.Values {
		values = append(values, v)
	}
	for _, v := range secrets.Files {
		values = append(values, v)
	}
	if secrets.Login != nil {
		values = append(values, secrets.Login.Password)
	}
	return values
}

// redactor knows all secret values around a service: those of the list, and those of the versions that Docker has, by the names in their label. Without that label every value of the
// environment is one, but for those that say yes or no.
func (l *Loop) redactor(s *situation) *redact.Redactor {
	key := hides{want: s.want, generation: s.note.Generation, tasks: len(s.tasks)}
	if s.live != nil {
		key.docker, key.version = s.live.ID, s.live.Version
	}
	l.mu.Lock()
	if s.it.hide != nil && s.it.hides == key {
		defer l.mu.Unlock()
		return s.it.hide
	}
	l.mu.Unlock()
	values := l.sealedValues(s.want)
	names := map[string]bool{}
	for _, name := range s.note.Secrets {
		names[name] = true
	}
	if s.want != nil {
		for _, name := range s.want.SecretNames {
			names[name] = true
		}
	}
	if s.live != nil {
		all := false
		specs := []engine.ServiceDocument{s.live.Spec}
		if s.live.PreviousSpec != nil {
			specs = append(specs, s.live.PreviousSpec)
		}
		for _, spec := range specs {
			of, ok := secretNames(spec.Labels())
			all = all || !ok
			for name := range of {
				names[name] = true
			}
		}
		add := func(environment []string) {
			for _, e := range environment {
				name, value, _ := strings.Cut(e, "=")
				if names[name] || all && len(value) >= 4 && !redact.IsSwitch(value) {
					values = append(values, value)
				}
			}
		}
		for _, spec := range specs {
			add(spec.Environment())
		}
		seen := map[string]bool{}
		for _, t := range s.tasks {
			if raw := string(t.Spec); !seen[raw] {
				seen[raw] = true
				if doc, err := engine.TemplateDocument(t.Spec); err == nil {
					add(doc.Environment())
				}
			}
		}
	}
	hide := redact.New(values...)
	l.mu.Lock()
	s.it.hide, s.it.hides = hide, key
	l.mu.Unlock()
	return hide
}

// secretNames are the variables whose values nobody may read. Not ok: there is no such label, so nobody knows which.
func secretNames(labels map[string]string) (names map[string]bool, ok bool) {
	text, ok := labels[labelSecrets]
	names = map[string]bool{}
	for name := range strings.SplitSeq(text, ",") {
		if name != "" {
			names[name] = true
		}
	}
	return names, ok
}
