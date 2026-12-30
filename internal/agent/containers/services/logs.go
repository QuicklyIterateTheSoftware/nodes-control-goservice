package services

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

const (
	maxServiceLogLine    = 16 << 10
	serviceLogRoom       = control.MaxLogAnswer - 8<<10
	maxActiveLogTasks    = 10
	maxFallbackLogTasks  = 3
	maxConcurrentLogRead = 4
)

// ServiceLogs is of containers.Services. It reads the end of the log of the service's tasks (or one task), redacting every secret value.
func (l *Loop) ServiceLogs(ctx context.Context, q control.ServiceLogQuestion) (out control.ServiceLogAnswer) {
	if l.guard("the logs of a service", func() { out = l.serviceLogs(ctx, q) }) {
		return noServiceLogs("the agent of the node has a fault; its log says more")
	}
	return out
}

func noServiceLogs(problem string) control.ServiceLogAnswer {
	problem = clip(problem)
	return control.ServiceLogAnswer{Tasks: []control.ServiceLogTask{}, Lines: []control.ServiceLogLine{}, Problem: &problem}
}

func (l *Loop) serviceLogs(ctx context.Context, q control.ServiceLogQuestion) control.ServiceLogAnswer {
	l.looked(ctx)
	l.mu.Lock()
	w := l.wanted[q.Service]
	docker := ""
	if it := l.items[q.Service]; it != nil {
		docker = it.docker
	}
	f := l.facts
	notes := l.notes
	l.mu.Unlock()

	if f.swarm == "" {
		return noServiceLogs("the swarm does not answer the agent now")
	}
	s := &situation{id: q.Service, it: &item{}, want: w, facts: f}
	if notes != nil {
		s.note = notes.get(s.id)
	}
	fails := func(what string, err error) control.ServiceLogAnswer {
		return noServiceLogs(what + ": " + l.redactor(s).Text(engine.Words(err)))
	}

	live, found, err := l.findLiveService(ctx, q.Service, docker, w)
	if err != nil {
		return fails("the service cannot be looked at", err)
	}
	if !found {
		return noServiceLogs("the service is not in Docker")
	}
	s.live = &live

	tasks, err := l.docker.Tasks(ctx, live.ID)
	if err != nil {
		return fails("its tasks cannot be looked at", err)
	}
	s.tasks = tasks
	hide := l.redactor(s)

	if q.Task != nil {
		i := slices.IndexFunc(tasks, func(t engine.Task) bool { return t.ID == *q.Task })
		if i < 0 {
			return noServiceLogs("no such task of this service")
		}
		t := tasks[i]
		if t.ContainerID == "" {
			problem := "this task has no container yet"
			return control.ServiceLogAnswer{
				Tasks: []control.ServiceLogTask{{ID: t.ID, Slot: int32(t.Slot), NodeID: some(t.NodeID), State: t.State, Problem: &problem}},
				Lines: []control.ServiceLogLine{},
			}
		}
		return l.readTasksLogs(ctx, []engine.Task{t}, q.Limit, hide)
	}

	selected := selectLogTasks(tasks)
	if len(selected) == 0 {
		return noServiceLogs("the service has no task with a container")
	}
	return l.readTasksLogs(ctx, selected, q.Limit, hide)
}

func (l *Loop) findLiveService(ctx context.Context, id, docker string, w *control.WantedService) (engine.Service, bool, error) {
	if docker != "" {
		s, err := l.docker.Service(ctx, docker)
		if err == nil && s.Labels[labelID] == id {
			return s, true, nil
		}
		if err != nil && !engine.IsNotFound(err) {
			return engine.Service{}, false, err
		}
	}
	all, err := l.docker.Services(ctx, labelID+"="+id)
	if err != nil {
		return engine.Service{}, false, err
	}
	if len(all) > 0 {
		return all[0], true, nil
	}
	if w != nil {
		name := w.Name
		if name == "" && w.Definition != nil {
			name = w.Definition.Name
		}
		if name != "" {
			s, err := l.docker.Service(ctx, name)
			if err == nil && (s.Labels[labelID] == id || w.Application != "" && s.Labels[labelApplication] == w.Application) {
				return s, true, nil
			}
			if err != nil && !engine.IsNotFound(err) {
				return engine.Service{}, false, err
			}
		}
	}
	return engine.Service{}, false, nil
}

func selectLogTasks(tasks []engine.Task) []engine.Task {
	var running, ended []engine.Task
	for _, t := range tasks {
		if t.ContainerID == "" {
			continue
		}
		if t.DesiredState == "running" {
			running = append(running, t)
		} else {
			ended = append(ended, t)
		}
	}
	if len(running) > 0 {
		slices.SortFunc(running, func(a, b engine.Task) int {
			return cmp.Or(cmp.Compare(a.Slot, b.Slot), b.CreatedAt.Compare(a.CreatedAt), strings.Compare(a.ID, b.ID))
		})
		return running[:min(len(running), maxActiveLogTasks)]
	}
	slices.SortFunc(ended, func(a, b engine.Task) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(a.Slot, b.Slot), strings.Compare(a.ID, b.ID))
	})
	return ended[:min(len(ended), maxFallbackLogTasks)]
}

func (l *Loop) readTasksLogs(ctx context.Context, selected []engine.Task, limit int, hide interface{ Text(string) string }) control.ServiceLogAnswer {
	limit = min(max(limit, 1), readLogLines)
	perTaskBytes := max(serviceLogRoom/len(selected), readLog)

	type result struct {
		task  control.ServiceLogTask
		lines []control.ServiceLogLine
	}
	results := make([]result, len(selected))
	sem := make(chan struct{}, maxConcurrentLogRead)
	var wg sync.WaitGroup
	for i, t := range selected {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			entry := control.ServiceLogTask{ID: t.ID, Slot: int32(t.Slot), NodeID: some(t.NodeID), State: t.State}
			taskCtx, cancel := context.WithTimeout(ctx, logTimeout)
			defer cancel()
			got, err := l.docker.TaskLogs(taskCtx, t.ID, limit, perTaskBytes)
			if err != nil && len(got.Lines) == 0 {
				var e *engine.Error
				if errors.As(err, &e) && e.Status == 501 {
					p := "the logs of this task cannot be read: Docker is set up to send them elsewhere"
					entry.Problem = &p
				} else {
					p := clip(hide.Text("the logs cannot be read: " + engine.Words(err)))
					entry.Problem = &p
				}
				results[i] = result{task: entry}
				return
			}
			if len(got.Lines) == 0 && got.Problem != "" {
				p := clip(hide.Text("Docker cannot read the log: " + got.Problem))
				entry.Problem = &p
				results[i] = result{task: entry}
				return
			}
			if err != nil {
				if got.Lines = got.Lines[:len(got.Lines)-1]; len(got.Lines) == 0 {
					p := clip(hide.Text("the logs cannot be read: " + engine.Words(err)))
					entry.Problem = &p
					results[i] = result{task: entry}
					return
				}
			}
			lines := make([]control.ServiceLogLine, 0, len(got.Lines))
			for _, line := range got.Lines {
				text := hide.Text(line.Text)
				if len(text) > maxServiceLogLine {
					text = strings.ToValidUTF8(text[:maxServiceLogLine], "")
				}
				lines = append(lines, control.ServiceLogLine{
					At: line.At, Task: t.ID, Slot: int32(t.Slot), NodeID: some(t.NodeID), Stream: line.Stream, Text: text,
				})
			}
			results[i] = result{task: entry, lines: lines}
		})
	}
	wg.Wait()

	tasksOut := make([]control.ServiceLogTask, 0, len(results))
	var allLines []control.ServiceLogLine
	for _, r := range results {
		tasksOut = append(tasksOut, r.task)
		allLines = append(allLines, r.lines...)
	}
	slices.SortStableFunc(allLines, func(a, b control.ServiceLogLine) int { return a.At.Compare(b.At) })

	// Cap total JSON payload to serviceLogRoom, keeping newest lines.
	tasksRaw, _ := json.Marshal(tasksOut)
	room := serviceLogRoom - len(tasksRaw)
	start := len(allLines)
	for i := len(allLines) - 1; i >= 0; i-- {
		raw, _ := json.Marshal(allLines[i])
		if room -= len(raw) + 1; room < 0 && start < len(allLines) {
			break
		}
		start = i
	}
	kept := allLines[start:]
	if kept == nil {
		kept = []control.ServiceLogLine{}
	}
	return control.ServiceLogAnswer{Tasks: tasksOut, Lines: kept}
}
