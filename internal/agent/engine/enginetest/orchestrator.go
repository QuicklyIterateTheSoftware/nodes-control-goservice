package enginetest

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// updater replaces the tasks of a service, one slot after the other. A new one takes the place of the one before.
type updater struct {
	begun, rollback bool
	slots           []int // still to be done
	total, failures int
	active          map[int]*task // the new task of a slot that is worked on
	stop            bool          // it was paused
}

// kick lets the swarm make its next step a moment later. The lock is held.
func (e *Engine) kick() {
	if e.cluster.pending || e.server == nil {
		return
	}
	e.cluster.pending = true
	epoch := e.epoch
	time.AfterFunc(e.restarts, func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.epoch != epoch {
			return
		}
		e.cluster.pending = false
		if e.managed() != nil || e.held("swarm", "") {
			return
		}
		changed := false
		for _, s := range e.cluster.sorted() {
			changed = e.step(s) || changed
		}
		for _, t := range e.cluster.tasks {
			if e.cluster.services[t.service] == nil && !e.held("end", t.name) {
				e.dropTask(t)
			}
		}
		if changed {
			e.kick()
		}
	})
}

func (e *Engine) held(what, name string) bool { return e.cluster.holds[what+" "+name] > 0 }

func (t *task) ended() bool {
	return slices.Contains([]string{"failed", "rejected", "shutdown", "complete"}, t.state)
}

func (e *Engine) set(t *task, state, message, err string) {
	t.state, t.message, t.err, t.at, t.version = state, message, err, e.now().UTC(), e.cluster.next()
}

// step brings a service one step nearer to what is wanted, and says whether there was one.
func (e *Engine) step(s *service) (changed bool) {
	w := e.cluster
	if e.allocate(s) {
		changed = true
	}
	// What became of the containers.
	for _, t := range w.of(s.id) {
		if t.unwanted == "" && e.observe(t) {
			changed = true
			e.failed(s, t)
		}
	}
	// As many slots as are wanted.
	live := w.live(s)
	want := s.spec.replicas()
	for slot, tasks := range live {
		if slot > want {
			for _, t := range tasks {
				e.dropTask(t)
			}
			delete(live, slot)
			changed = true
		}
	}
	for slot := 1; slot <= want; slot++ {
		if len(live[slot]) > 0 || !w.restarts(s, slot) {
			continue
		}
		t := e.newTask(s, slot)
		if u := s.update; u != nil && u.begun && u.rollback {
			// The rollback waits for what has to be started again.
			t.update, u.active[slot] = u, t
		}
		changed = true
	}
	if e.progress(s) {
		changed = true
	}
	for _, t := range w.of(s.id) {
		if t.unwanted == "" && e.advance(s, t) {
			changed = true
		}
	}
	return changed
}

// allocate gives the service its addresses and ports.
func (e *Engine) allocate(s *service) (changed bool) {
	wanted := map[string]bool{}
	if s.spec.EndpointSpec == nil || s.spec.EndpointSpec.Mode != "dnsrr" {
		for _, n := range s.spec.TaskTemplate.Networks {
			wanted[n.Target] = true
		}
		for _, p := range s.spec.ports() {
			if n := e.findNetwork("ingress"); n != nil && p.PublishMode == "ingress" {
				wanted[n.ID] = true
			}
		}
	}
	for id := range s.addresses {
		if !wanted[id] {
			delete(s.addresses, id)
			changed = true
		}
	}
	for _, id := range slices.Sorted(maps.Keys(wanted)) {
		n := e.networks[id]
		if n == nil || s.addresses[id].IsValid() {
			continue
		}
		s.addresses[id] = n.address()
		changed = true
	}
	if wanted := written(s.spec.ports()); s.portsOf != wanted {
		s.portsOf, s.ports, changed = wanted, slices.Clone(s.spec.ports()), true
		for i := range s.ports {
			if s.ports[i].PublishedPort == 0 && s.ports[i].PublishMode == "ingress" {
				s.ports[i].PublishedPort = 30000 + uint32(e.cluster.next()%2768)
			}
		}
	}
	if changed {
		e.touch(s)
	}
	return changed
}

func (n *network) address() netip.Prefix {
	n.used++
	at := n.subnet.Addr().Next()
	for range n.used {
		at = at.Next()
	}
	return netip.PrefixFrom(at, n.subnet.Bits())
}

// live are the tasks that are wanted, by their slots.
func (w *swarm) live(s *service) map[int][]*task {
	out := map[int][]*task{}
	for _, t := range w.of(s.id) {
		if t.unwanted == "" {
			out[t.slot] = append(out[t.slot], t)
		}
	}
	return out
}

// restarts says whether the policy wants another task in the place of the last one.
func (w *swarm) restarts(s *service, slot int) bool {
	var last *task
	for _, t := range w.of(s.id) {
		if t.slot == slot && t.specVersion == s.specVersion {
			last = t
		}
	}
	p := s.spec.TaskTemplate.RestartPolicy
	if last == nil || p == nil {
		return true
	}
	return p.Condition == "any" || p.Condition == "on-failure" && last.state != "complete"
}

func (e *Engine) newTask(s *service, slot int) *task {
	w := e.cluster
	w.started[s.spec.Name]++
	at := e.now().UTC()
	number := 0
	for _, t := range w.tasks {
		number = max(number, t.number+1)
	}
	t := &task{id: newSwarmID(), service: s.id, name: s.spec.Name, slot: slot, version: w.next(), created: at, at: at, spec: s.spec.clone().TaskTemplate, endpoint: s.spec.clone().EndpointSpec,
		login: s.login, specVersion: s.specVersion, state: "new", message: "created", number: number}
	w.tasks[t.id] = t
	// Swarm keeps five of a slot.
	var old []*task
	kept := 0
	for _, other := range w.of(s.id) {
		if other.slot == slot {
			if kept++; other.unwanted != "" {
				old = append(old, other)
			}
		}
	}
	for ; kept > 5 && len(old) > 0; kept-- {
		e.dropTask(old[0])
		old = old[1:]
	}
	return t
}

// dropTask takes a task away with its container.
func (e *Engine) dropTask(t *task) {
	delete(e.cluster.tasks, t.id)
	if c := t.container; c != nil {
		if c.state.Running {
			e.end(c, 143, false)
		}
		if e.containers[c.id] == c {
			e.drop(c)
		}
	}
}

// shutDown is for a task that is not wanted any more. It stays in the list, and so does its container.
func (e *Engine) shutDown(t *task) {
	t.unwanted = "shutdown"
	if t.ended() {
		return
	}
	if c := t.container; c != nil && c.state.Running {
		e.end(c, 143, false)
		t.exit = 143
	}
	e.set(t, "shutdown", "shutdown", "")
}

// observe finds out that the container of a task has ended or is not healthy any more, or that its node is gone.
func (e *Engine) observe(t *task) (failed bool) {
	if t.ended() {
		return false
	}
	if n := e.cluster.node(t.node); t.node != "" && (n == nil || n.State != "ready" || n.Availability == "drain") {
		if n != nil && n.State == "ready" {
			e.shutDown(t)
		} else {
			t.unwanted = "shutdown" // nobody hears of it any more
		}
		return true
	}
	c := t.container
	switch {
	case c == nil:
		return false
	case !c.remote && e.containers[c.id] != c:
		t.unwanted = "shutdown"
		e.set(t, "failed", "started", "No such container: "+c.id)
		return true
	case !c.state.Running:
		t.unwanted, t.exit = "shutdown", c.state.ExitCode
		if t.exit == 0 {
			e.set(t, "complete", "finished", "")
		} else {
			e.set(t, "failed", "started", fmt.Sprintf("task: non-zero exit (%d)", t.exit))
		}
		return true
	case c.state.Health == "unhealthy":
		e.unhealthy(t)
		return true
	}
	return false
}

func (e *Engine) unhealthy(t *task) {
	t.container.state.Health = "unhealthy"
	e.tell(t.container, "health_status: unhealthy")
	e.end(t.container, 137, false)
	t.unwanted, t.exit = "shutdown", 137
	e.set(t, "failed", "started", "task: non-zero exit (137): dockerexec: unhealthy container")
}

func (w *swarm) node(id string) *SwarmNode {
	for _, n := range w.nodes {
		if n.ID == id {
			return n
		}
	}
	return nil
}

// place finds a node, or says why there is none: the one with the fewest tasks of the service.
func (e *Engine) place(t *task) (string, string) {
	w := e.cluster
	best, least := "", 0
	unready, unfit, taken := 0, 0, 0
	for _, n := range w.nodes {
		if n.State != "ready" || n.Availability != "active" {
			unready++
			continue
		}
		if !t.spec.placed(n) {
			unfit++
			continue
		}
		own, busy := 0, false
		for _, other := range w.tasks {
			// One that is to end has its ports until it has ended, which is at once here.
			if other == t || other.node != n.ID || other.ended() || other.unwanted != "" {
				continue
			}
			if other.service == t.service {
				own++
			}
			busy = busy || t.samePort(other)
		}
		if busy {
			taken++
			continue
		}
		if best == "" || own < least {
			best, least = n.ID, own
		}
	}
	if best != "" {
		return best, ""
	}
	count := func(n int, what string) string {
		if n == 1 {
			return what + " on 1 node"
		}
		return fmt.Sprintf("%s on %d nodes", what, n)
	}
	switch {
	case taken > 0:
		return "", "no suitable node (" + count(taken, "host-mode port already in use") + ")"
	case unfit > 0:
		return "", "no suitable node (" + count(unfit, "scheduling constraints not satisfied") + ")"
	case unready == 1:
		return "", "no suitable node (1 node not available for new tasks)"
	}
	return "", fmt.Sprintf("no suitable node (%d nodes not available for new tasks)", unready)
}

func (t *task) samePort(other *task) bool {
	if t.endpoint == nil || other.endpoint == nil {
		return false
	}
	for _, p := range t.endpoint.Ports {
		for _, q := range other.endpoint.Ports {
			if p.PublishedPort != 0 && p.PublishMode == "host" && q.PublishMode == "host" && p.key() == q.key() {
				return true
			}
		}
	}
	return false
}

// advance brings a task one step further: a node, a container, and that it runs or has failed.
func (e *Engine) advance(s *service, t *task) (changed bool) {
	if s.state == "rollback_started" && e.held("rollback", s.spec.Name) {
		return false
	}
	switch t.state {
	case "new", "pending":
		node, why := e.place(t)
		if node == "" {
			if t.err == why {
				return false
			}
			e.set(t, "pending", "pending task scheduling", why)
			return true
		}
		t.node = node
		e.set(t, "assigned", "scheduler assigned task to node", "")
		return true
	case "assigned":
		im, err := e.fetch(t)
		if r := e.cluster.rejects[t.spec.image()]; r != nil && r.left > 0 {
			r.left--
			err = r.err
		}
		if err == "" {
			err = e.contain(t, im)
		}
		if err != "" {
			t.unwanted = "shutdown"
			e.set(t, "rejected", "preparing", err)
			e.failed(s, t)
			return true
		}
		e.set(t, "starting", "starting", "")
		return true
	case "starting":
		if e.held("tasks", s.spec.Name) || e.held("hasty", s.spec.Name) && strings.HasPrefix(s.state, "rollback_") {
			return false
		}
		if log, broken := e.brokenBy(t); broken {
			for _, l := range log {
				t.container.log = append(t.container.log, entry{e.now(), true, l + "\n"})
			}
			if t.container.state.Health != "" {
				e.unhealthy(t)
			} else {
				e.end(t.container, 1, false)
				t.unwanted, t.exit = "shutdown", 1
				e.set(t, "failed", "started", "task: non-zero exit (1)")
			}
			e.failed(s, t)
			return true
		}
		if t.container.state.Health != "" {
			t.container.state.Health = "healthy"
			e.tell(t.container, "health_status: healthy")
		}
		e.set(t, "running", "started", "")
		return true
	}
	return false
}

func (e *Engine) brokenBy(t *task) ([]string, bool) {
	for _, what := range append([]string{t.spec.image()}, t.spec.ContainerSpec.Env...) {
		if log, ok := e.cluster.broken[what]; ok {
			return log, true
		}
	}
	return nil, false
}

// fetch pulls the image to the node of the task, with the login that the service has. All nodes have the images of this machine.
func (e *Engine) fetch(t *task) (*image, string) {
	name := t.spec.image()
	if im := e.findImage(name); im != nil {
		return im, ""
	}
	im := e.registry[key(name)]
	login, _ := decodeLogin(t.login)
	if im == nil || im.Login != nil && *im.Login != login {
		return nil, noImage(name).Error()
	}
	if t.node == e.local {
		e.take(im, key(name))
	}
	return im, ""
}

// contain makes the container of a task and starts it.
func (e *Engine) contain(t *task, im *image) (err string) {
	spec := t.spec.ContainerSpec
	labels := maps.Clone(spec.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	name := fmt.Sprintf("%s.%d.%s", t.name, t.slot, t.id)
	maps.Copy(labels, map[string]string{"com.docker.swarm.task": "", engine.LabelTaskID: t.id, "com.docker.swarm.task.name": name, engine.LabelNodeID: t.node,
		engine.LabelServiceID: t.service, engine.LabelServiceName: t.name})
	cfg := Config{Image: spec.Image, Entrypoint: spec.Command, Cmd: spec.Args, Env: spec.Env, User: spec.User, Labels: labels, WorkingDir: spec.Dir}
	cfg.HostConfig = HostConfig{GroupAdd: spec.Groups, Init: spec.Init, CapAdd: spec.CapabilityAdd, CapDrop: spec.CapabilityDrop}
	if r := t.spec.Resources; r != nil && r.Limits != nil {
		cfg.HostConfig.Memory = r.Limits.MemoryBytes
	}
	c := &container{name: name, created: e.now().UTC(), image: im, remote: t.node != e.local, startedBefore: true, tty: spec.TTY, task: true}
	c.id = newID()
	for _, m := range spec.Mounts {
		if len(m.Target) == 0 || m.Target[0] != '/' {
			return fmt.Sprintf("invalid mount target, must be an absolute path: %s", m.Target)
		}
		if m.Type == "bind" && (len(m.Source) == 0 || m.Source[0] != '/') {
			return fmt.Sprintf("invalid bind mount source, must be an absolute path: %s", m.Source)
		}
		if m.Type == "volume" && !c.remote {
			if _, err := e.makeVolume(m.Source, nil); err != nil {
				return err.Error()
			}
		}
		cfg.HostConfig.Mounts = append(cfg.HostConfig.Mounts, Mount{Type: m.Type, Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	c.config = cfg
	c.state = engine.State{Running: true, StartedAt: e.now().UTC()}
	if h := spec.Healthcheck; im.HealthCheck && (h == nil || len(h.Test) == 0) || h != nil && len(h.Test) > 0 && h.Test[0] != "NONE" {
		c.state.Health = "starting"
	}
	c.runs++
	t.container = c
	if !c.remote {
		e.containers[c.id] = c
	}
	e.tell(c, "create")
	e.tell(c, "start")
	return ""
}

// dirty says whether a task has to be replaced for the service as it is now.
func (e *Engine) dirty(s *service, t *task) bool {
	if t.specVersion == s.specVersion {
		return false
	}
	if written(s.spec.EndpointSpec) != written(t.endpoint) {
		return true
	}
	now := s.spec.TaskTemplate
	if written(now) == written(t.spec) {
		return false
	}
	n := e.cluster.node(t.node)
	now.Placement = t.spec.Placement
	// Only another placement, and the node fits it.
	return written(now) != written(t.spec) || n == nil || !s.spec.TaskTemplate.placed(n)
}

func (s *service) config() updateConfig {
	c := s.spec.UpdateConfig
	if s.update.rollback {
		c = s.spec.RollbackConfig
	}
	if c == nil {
		return updateConfig{Parallelism: 1, FailureAction: "pause", Order: "stop-first"}
	}
	return *c
}

// progress is the updater's work.
func (e *Engine) progress(s *service) (changed bool) {
	u := s.update
	if u == nil {
		return false
	}
	w := e.cluster
	live := w.live(s)
	if u.rollback && e.held("hasty", s.spec.Name) && !e.held("rollback", s.spec.Name) {
		for _, tasks := range live {
			for _, t := range tasks {
				if e.dirty(s, t) {
					e.shutDown(t)
				}
			}
		}
		s.state, s.message, s.completedAt, s.update = "rollback_completed", "rollback completed", e.now().UTC(), nil
		e.touch(s)
		return true
	}
	if !u.begun {
		u.begun, u.active = true, map[int]*task{}
		for _, slot := range slices.Sorted(maps.Keys(live)) {
			if len(live[slot]) > 1 || e.dirty(s, live[slot][0]) {
				u.slots = append(u.slots, slot)
			} else if u.rollback && live[slot][0].state != "running" {
				live[slot][0].update, u.active[slot] = u, live[slot][0]
			}
		}
		if u.total = len(u.slots); u.total == 0 && !u.rollback {
			// Nothing to replace: no status at all.
			s.update = nil
			return true
		}
		if s.state == "" {
			s.state, s.message, s.startedAt = "updating", "update in progress", e.now().UTC()
			e.touch(s)
		}
		return true
	}
	cfg := s.config()
	if u.rollback && e.held("rollback", s.spec.Name) {
		return false
	}
	// What has come up.
	for slot, t := range u.active {
		if t.unwanted == "" && t.state != "running" {
			continue
		}
		delete(u.active, slot)
		changed = true
		for _, other := range live[slot] {
			if other != t && t.unwanted == "" {
				e.shutDown(other)
			}
		}
	}
	for len(u.slots) > 0 && (cfg.Parallelism == 0 || len(u.active) < int(cfg.Parallelism)) {
		slot := u.slots[0]
		u.slots = u.slots[1:]
		changed = true
		tasks := live[slot]
		if len(tasks) == 0 {
			continue // scaled away
		}
		if i := slices.IndexFunc(tasks, func(t *task) bool { return !e.dirty(s, t) }); i >= 0 {
			for j, t := range tasks {
				if j != i {
					e.shutDown(t)
				}
			}
			tasks[i].update, u.active[slot] = u, tasks[i]
			continue
		}
		if cfg.Order != "start-first" {
			for _, t := range tasks {
				e.shutDown(t)
			}
		}
		t := e.newTask(s, slot)
		t.update, u.active[slot] = u, t
	}
	if changed || len(u.active) > 0 {
		return changed
	}
	// The time of monitoring is over at once, unless a test wants it to last.
	if e.held("monitor", s.spec.Name) {
		return false
	}
	s.state, s.message = "completed", "update completed"
	if u.rollback {
		s.state, s.message = "rollback_completed", "rollback completed"
	}
	s.completedAt, s.update = e.now().UTC(), nil
	e.touch(s)
	return true
}

// failed counts the end of a task as a failure of the update that made it.
func (e *Engine) failed(s *service, t *task) {
	u := s.update
	if u == nil || !u.begun || t.update != u {
		return
	}
	u.failures++
	cfg := s.config()
	if float32(u.failures)/float32(max(u.total, 1)) <= cfg.MaxFailureRatio {
		return
	}
	reason := "due to failure or early termination of task " + t.id
	switch {
	case cfg.FailureAction == "continue":
		return
	case u.rollback:
		s.state, s.message, s.update = "rollback_paused", "rollback paused "+reason, nil
	case cfg.FailureAction == "pause":
		s.state, s.message, s.update = "paused", "update paused "+reason, nil
	default:
		s.state, s.message = "rollback_started", "update rolled back "+reason
		s.spec, s.login, s.specVersion = *s.previous, s.previousLogin, s.previousVersion
		s.previous, s.previousLogin, s.previousVersion = nil, "", 0
		s.update = &updater{rollback: true}
	}
	e.touch(s)
}
