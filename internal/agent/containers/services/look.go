package services

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// The labels of a service, and of the networks and secrets that were made for one. No task has any of them.
const (
	labelID         = "qits.nodes.id"
	labelGeneration = "qits.nodes.generation"
	labelConsumer   = "qits.nodes.consumer"
	labelSecrets    = "qits.nodes.secrets"
	// labelApplication is on the services that can be taken over.
	labelApplication = "qits.platform.deployments.application"
	// labelDeployment is on the containers of a service's tasks.
	labelDeployment = control.PlatformLabels + "deployment"

	// maxServers is how many DNS servers a report may have.
	maxServers = 16
)

// facts are what the last look found.
type facts struct {
	looked bool
	// role is none, manager or worker, and node the ID of this one in its swarm.
	role, node string
	manager    bool
	// swarm is the ID of the swarm; "" while it does not answer, and on a node that is no manager.
	swarm      string
	managers   int
	nodes      []control.ReportedSwarmNode
	servers    []string
	unmanaged         []control.UnmanagedService
	volumes           []string
	containerNetworks []string
	containers        []control.TaskContainer
}

// endedContainer is what became of the container of a task.
type endedContainer = control.TaskContainer

// anonymous is a volume that Docker named itself.
var anonymous = regexp.MustCompile(`^[0-9a-f]{64}$`)

// isSwarmContainerNetwork reports whether a network name or ID of a container can be a swarm network: Docker's built-in modes cannot.
func isSwarmContainerNetwork(name string) bool {
	switch name {
	case "", "bridge", "host", "none", "default":
		return false
	}
	return !strings.HasPrefix(name, "container:")
}

// look asks Docker what this node is, and what is there. Not a whole one is only for the containers of the tasks. readable: there are notes, so the workers can work.
func (l *Loop) look(ctx context.Context, whole, readable bool) {
	l.mu.Lock()
	whole = whole || !l.facts.looked
	list := l.list
	open := map[string]bool{} // of what a worker has in its hands, a listing says nothing
	for id := range l.items {
		open[id] = true
	}
	f := l.facts
	l.mu.Unlock()

	var err error
	if f.containers, err = l.taskContainers(ctx); err != nil {
		l.down(ctx, err)
		return
	}
	if !whole {
		l.mu.Lock()
		l.facts.containers = f.containers
		l.mu.Unlock()
		l.host.Changed()
		return
	}
	info, err := l.docker.Info(ctx)
	if err != nil {
		l.down(ctx, err)
		return
	}
	f.role, f.node, f.volumes, f.containerNetworks = info.SwarmRole(), info.Swarm.NodeID, []string{}, []string{}
	f.manager, f.swarm, f.managers = f.role == "manager", info.Swarm.Cluster.ID, info.Swarm.Managers
	if f.role == "none" {
		f.node = ""
	} else {
		volumes, err := l.docker.Volumes(ctx)
		if err != nil {
			l.down(ctx, err)
			return
		}
		for _, v := range volumes {
			if !anonymous.MatchString(v.Name) {
				f.volumes = append(f.volumes, v.Name)
			}
		}
		slices.Sort(f.volumes)
		containers, err := l.docker.Containers(ctx)
		if err != nil {
			l.down(ctx, err)
			return
		}
		for _, c := range containers {
			for _, n := range c.Networks {
				if isSwarmContainerNetwork(n) {
					f.containerNetworks = append(f.containerNetworks, n)
				}
			}
		}
		slices.Sort(f.containerNetworks)
		f.containerNetworks = slices.Compact(f.containerNetworks)
	}
	var all []engine.Service
	if f.manager && f.swarm != "" {
		all, err = l.askSwarm(ctx, &f)
	}
	if ctx.Err() != nil {
		return
	}
	away := f.manager && (f.swarm == "" || err != nil)
	if away || !f.manager || !readable {
		f.swarm = ""
	}
	f.looked = true
	daemon := l.o.DaemonStart()

	present := map[string]bool{}
	for i := range all {
		present[all[i].Labels[labelID]] = true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	back := l.facts.swarm == "" && f.swarm != ""
	if away {
		if l.looks.Failures == 0 {
			l.log.Warn("the swarm does not answer: nothing is done with services", "error", errorText(err, info.Swarm.Error))
		}
		l.looks.Failed(l.host.Now(), true)
	} else {
		l.looks.Good(l.host.Now())
	}
	l.facts = f
	defer l.host.Changed()
	if f.role != "none" && !l.listening {
		select {
		case l.listen <- struct{}{}:
		default:
		}
	}
	if f.swarm == "" {
		return
	}
	for id := range present {
		if id != "" {
			l.kick(id, back)
		}
	}
	for id, it := range l.items { // the pause of a worker was for the daemon that it asked
		l.kick(id, back || it.failing && !it.daemon.IsZero() && !it.daemon.Equal(daemon))
	}
	for id, w := range l.wanted {
		if w.Wanted == control.WantedRunning {
			l.kick(id, back)
		}
	}
	for _, id := range l.notes.leaving() {
		l.kick(id, back)
		open[id] = true
	}
	if list == nil {
		return
	}
	if l.list == list && l.applied != list.Revision && carriedOut(list, func(id string) bool { return !present[id] && !open[id] }) {
		l.applied = list.Revision
	}
	known := func(id string) bool { return present[id] || l.wanted[id] != nil }
	if err := l.notes.prune(known, l.host.Now()); err != nil {
		l.log.Warn("the notes about the services cannot be written", "error", err)
	}
	if l.sweep && !l.sweeping {
		l.sweep, l.sweeping = false, true
		l.wg.Go(func() {
			defer func() { l.mu.Lock(); l.sweeping = false; l.mu.Unlock() }()
			l.guard("the removal of secrets", func() { l.sweepSecrets(ctx) })
		})
	}
}

func errorText(err error, other string) string {
	if err != nil {
		return err.Error()
	}
	return other
}

// carriedOut reports whether all services of a list that have to go, or to be left alone, are.
func carriedOut(list *control.WantedList, gone func(id string) bool) bool {
	for _, w := range list.Services {
		if w.Wanted != control.WantedRunning && !gone(w.ID) {
			return false
		}
	}
	for _, m := range list.Removals {
		if m.Kind == control.RemoveService && !gone(m.ID) {
			return false
		}
	}
	return true
}

// askSwarm reads what only a manager knows.
func (l *Loop) askSwarm(ctx context.Context, f *facts) ([]engine.Service, error) {
	nodes, err := l.docker.SwarmNodes(ctx)
	if err != nil {
		return nil, err
	}
	all, err := l.docker.Services(ctx)
	if err != nil {
		return nil, err
	}
	f.nodes = make([]control.ReportedSwarmNode, 0, len(nodes))
	for _, n := range nodes {
		f.nodes = append(f.nodes, control.ReportedSwarmNode{ID: n.ID, Hostname: n.Hostname, Role: n.Role, State: n.State, Availability: n.Availability, ChangedAt: when(n.UpdatedAt)})
	}
	slices.SortFunc(f.nodes, func(a, b control.ReportedSwarmNode) int { return strings.Compare(a.ID, b.ID) })
	f.servers = l.o.Servers()
	f.servers = f.servers[:min(len(f.servers), maxServers)]
	f.unmanaged = []control.UnmanagedService{}
	for _, s := range all {
		if application := s.Labels[labelApplication]; application != "" && s.Labels[labelID] == "" {
			f.unmanaged = append(f.unmanaged, control.UnmanagedService{Name: s.Name, Application: application, Image: s.Image, Live: l.live(ctx, &s)})
		}
	}
	slices.SortFunc(f.unmanaged, func(a, b control.UnmanagedService) int { return strings.Compare(a.Name, b.Name) })
	return all, nil
}

// taskContainers are the containers of Swarm's tasks here. What the loop for the containers manages is never one of them.
func (l *Loop) taskContainers(ctx context.Context) ([]control.TaskContainer, error) {
	list, err := l.docker.Containers(ctx, engine.LabelTaskID)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	before := l.ended
	l.mu.Unlock()
	out, ended := []control.TaskContainer{}, map[string]endedContainer{}
	for _, c := range list {
		if c.Labels[labelID] != "" || c.Labels[engine.LabelTaskID] == "" || c.Labels["qits.nodes.terminal"] != "" {
			continue
		}
		one, ok := before[c.ID]
		if !ok || c.State != one.State {
			d, err := l.docker.Inspect(ctx, c.ID)
			switch {
			case engine.IsNotFound(err):
				continue
			case err != nil:
				return nil, err
			}
			one = control.TaskContainer{ID: c.ID, Task: c.Labels[engine.LabelTaskID], State: d.State.Status, Health: "none", OutOfMemory: d.State.OOMKilled}
			if d.State.Running {
				if h := d.State.Health; h != "" {
					one.Health = h
				}
			} else if !d.State.FinishedAt.IsZero() {
				exit := d.State.ExitCode
				one.ExitCode = &exit
			}
		}
		if one.State == "exited" || one.State == "dead" {
			ended[c.ID] = one
		}
		out = append(out, one)
	}
	slices.SortFunc(out, func(a, b control.TaskContainer) int { return strings.Compare(a.ID, b.ID) })
	l.mu.Lock()
	l.ended = ended
	l.mu.Unlock()
	return out, nil
}

// down notes that Docker does not answer. Nothing counts as gone.
func (l *Loop) down(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.looks.Failures == 0 {
		l.log.Warn("Docker does not answer; nothing is done with services", "error", err)
	}
	l.facts.swarm = ""
	l.looks.Failed(l.host.Now(), true)
	l.host.Changed()
}

// follow wakes the worker of each service of which Docker tells something.
func (l *Loop) follow(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.listen:
		}
		l.guard("the events of Docker", func() { l.followOnce(ctx) })
		l.mu.Lock()
		l.listening = false
		l.mu.Unlock()
		if !l.o.Sleep(ctx, time.Second) {
			return
		}
		l.ask(2, true)
	}
}

func (l *Loop) followOnce(ctx context.Context) {
	stream, err := l.docker.Events(ctx, engine.EventFilter{Types: []string{"service", "container"}, Since: l.host.Now().Add(-10 * time.Second),
		Actions: []string{"create", "update", "remove", "start", "die", "oom", "destroy", "health_status"}})
	if err != nil {
		return
	}
	defer stream.Close()
	l.mu.Lock()
	l.listening = true
	l.askNow(2, true) // what happened before is in no event
	l.mu.Unlock()
	for {
		e, err := stream.Next()
		if err != nil {
			return
		}
		l.heard(e)
	}
}

func (l *Loop) heard(e engine.Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	docker := e.ID
	if e.Type == "container" {
		if l.facts.role != "none" && (e.Action == "create" || e.Action == "start" || e.Action == "destroy") {
			l.askNow(2, false)
		}
		if docker = e.Attributes[engine.LabelServiceID]; docker == "" {
			return
		}
		l.askNow(1, false)
	} else if e.Action != "update" {
		l.askNow(2, false)
	}
	known := false
	for id, it := range l.items {
		if it.docker == docker && l.facts.swarm != "" {
			known = true
			l.kick(id, false)
		}
	}
	if !known && e.Type == "service" { // one of somebody else, of which only a look tells
		l.askNow(2, false)
	}
}
