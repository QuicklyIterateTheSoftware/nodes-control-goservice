package enginetest

import (
	"encoding/json"
	"maps"
	"slices"
	"time"
)

// SetSwarmAway takes the swarm its leader: a manager answers no question about services any more, nothing is replaced or started again, and what runs goes on.
func (e *Engine) SetSwarmAway(away bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cluster.away = away
	e.kick()
}

// SetNode adds a machine to the swarm, or changes the one with this ID. The tasks of one that is down or drained are started elsewhere. The containers of another node are not in the lists
// of this Docker.
func (e *Engine) SetNode(n SwarmNode) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for field, value := range map[*string]string{&n.Role: "worker", &n.State: "ready", &n.Availability: "active", &n.Hostname: n.ID} {
		if *field == "" {
			*field = value
		}
	}
	n.changed = e.now()
	if old := e.cluster.node(n.ID); old != nil {
		*old = n
	} else {
		e.cluster.nodes = append(e.cluster.nodes, &n)
	}
	e.kick()
}

// Break lets every task fail whose image is this, or that has this variable ("NAME=value"): with a health check it never gets healthy, else it exits with 1. The lines are what it writes to stderr
// before. An update to such a version is rolled back when it says so, and a new service tries for ever.
func (e *Engine) Break(what string, log ...string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cluster.broken[what] = log
	e.kick()
}

// Mend is the end of Break.
func (e *Engine) Mend(what string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.cluster.broken, what)
	e.kick()
}

// Reject has the next tasks with this image rejected by their node, before there is a container.
func (e *Engine) Reject(image string, times int, err string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.cluster.rejects[image] = &rejection{times, err}
}

type rejection struct {
	left int
	err  string
}

func (e *Engine) holdSwarm(what, name string) (release func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	key, held := what+" "+name, true
	e.cluster.holds[key]++
	return func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if held {
			held = false
			e.cluster.holds[key]--
			e.kick()
		}
	}
}

// HoldTasks keeps the new tasks of a service, by its name, starting until release is called: an update stays `updating`. It may be called before there is the service.
func (e *Engine) HoldTasks(service string) (release func()) { return e.holdSwarm("tasks", service) }

// HoldMonitor lets the tasks of an update run, and does not complete it until release is called: as long as Monitor lasts with the real one. A task that ends meanwhile fails the update.
func (e *Engine) HoldMonitor(service string) (release func()) { return e.holdSwarm("monitor", service) }

// HoldRollback keeps a service in `rollback_started`. Its tasks stay as they are until release is called, so what a test sets up meanwhile is for the first task of the old version too.
func (e *Engine) HoldRollback(service string) (release func()) {
	return e.holdSwarm("rollback", service)
}

// HastyRollback has Swarm complete a rollback without a look at the tasks of the old version, which are starting until release is called: as the real one does when the restart policy has made them
// before the rollback begins. One that fails afterwards does not pause it.
func (e *Engine) HastyRollback(service string) (release func()) { return e.holdSwarm("hasty", service) }

// HoldEnd lets the tasks of a service that is removed go on until release is called: they are in the list, with the desired state remove. Without it they end at once.
func (e *Engine) HoldEnd(service string) (release func()) { return e.holdSwarm("end", service) }

// HoldSwarm lets the swarm accept everything and do nothing: an update has no status yet, and a new service no task.
func (e *Engine) HoldSwarm() (release func()) { return e.holdSwarm("swarm", "") }

// TasksStarted is how many tasks a service of this name ever had, also before it was removed and made again.
func (e *Engine) TasksStarted(service string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cluster.started[service]
}

// Service is one as the tests see it.
type Service struct {
	ID      string
	Version uint64
	// Labels are the service's.
	Labels   map[string]string
	Image    string
	Replicas int
	// Update is the state of its update; "" is none.
	Update string
	// Spec is Docker's document of it.
	Spec json.RawMessage
	// Login is what the nodes pull with; nil is none.
	Login *Login
}

// Service is one by its name; false when it is not there.
func (e *Engine) Service(name string) (Service, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s := e.cluster.named(name)
	if s == nil {
		return Service{}, false
	}
	v := Service{ID: s.id, Version: s.version, Labels: maps.Clone(s.spec.Labels), Image: s.spec.TaskTemplate.image(), Replicas: s.spec.replicas(), Update: s.state, Spec: json.RawMessage(written(s.spec))}
	if l, ok := decodeLogin(s.login); ok {
		v.Login = &l
	}
	return v, true
}

// RemoveService removes one by its name behind the client's back, as docker service rm does.
func (e *Engine) RemoveService(name string) {
	e.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if s := e.cluster.named(name); s != nil {
		e.dropService(s)
	} else {
		e.t.Errorf("the fake Docker: there is no service %s", name)
	}
}

// Task is one of a service as the tests see it.
type Task struct {
	ID, Node, Desired, State, Err, Image string
	Slot                                 int
	// Container is its ID, for the hooks of containers when the node is LocalNode.
	Container string
	Env       []string
}

// Tasks are those of a service, by its name, the oldest first, also those that have ended.
func (e *Engine) Tasks(service string) []Task {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []Task{}
	s := e.cluster.named(service)
	if s == nil {
		return out
	}
	for _, t := range e.cluster.of(s.id) {
		v := Task{ID: t.id, Node: t.node, Desired: t.desired(), State: t.state, Err: t.err, Image: t.spec.image(), Slot: t.slot, Env: slices.Clone(t.spec.ContainerSpec.Env)}
		if t.container != nil {
			v.Container = t.container.id
		}
		out = append(out, v)
	}
	return out
}

func (e *Engine) withTask(id string, do func(c *container)) {
	e.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if t := e.cluster.tasks[id]; t != nil && t.container != nil {
		do(t.container)
		return
	}
	e.t.Errorf("the fake Docker: there is no task %s with a container", id)
}

// LogTask writes lines to the log of a task, on whichever node it is.
func (e *Engine) LogTask(id, stream string, lines ...string) {
	e.t.Helper()
	e.withTask(id, func(c *container) {
		for _, l := range lines {
			c.log = append(c.log, entry{e.now(), stream == "stderr", l + "\n"})
		}
	})
}

// ExitTask ends the container of a task, on whichever node it is. Swarm starts another one.
func (e *Engine) ExitTask(id string, code int) {
	e.t.Helper()
	e.withTask(id, func(c *container) {
		if c.state.Running {
			e.end(c, code, false)
		}
	})
}

// SecretData is what is in a secret, by its name; false when it is not there.
func (e *Engine) SecretData(name string) ([]byte, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range e.cluster.secrets {
		if s.name == name {
			return slices.Clone(s.data), true
		}
	}
	return nil, false
}

// RemoveSecret removes one behind the client's back, by its name.
func (e *Engine) RemoveSecret(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	maps.DeleteFunc(e.cluster.secrets, func(_ string, s *secret) bool { return s.name == name })
}

// WaitService waits until the swarm has nothing more to do for a service: no update runs, and as many tasks run as are wanted.
func (e *Engine) WaitService(name string) {
	e.t.Helper()
	for range 5000 {
		e.mu.Lock()
		s := e.cluster.named(name)
		done := false
		if s != nil && s.update == nil {
			running, dirty := 0, false
			for _, tasks := range e.cluster.live(s) {
				for _, t := range tasks {
					dirty = dirty || e.dirty(s, t)
					if t.state == "running" && t.container.state.Running && t.container.state.Health != "unhealthy" && (t.container.remote || e.containers[t.container.id] == t.container) {
						running++
					}
				}
			}
			done = running == s.spec.replicas() && !dirty
		}
		e.mu.Unlock()
		if done {
			return
		}
		time.Sleep(time.Millisecond)
	}
	e.t.Errorf("the fake Docker: the service %s does not come to rest", name)
}
