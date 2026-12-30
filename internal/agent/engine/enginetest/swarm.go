package enginetest

import (
	"cmp"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

// LocalNode is the id of the machine's own node in its swarm, and SwarmID that of the swarm; see WithSwarmIDs.
const (
	LocalNode = "9gfwa51y4mfoxbm5bqqd1ys4h"
	SwarmID   = "abajmipo7b4xz5ip2nrla6b11"
)

// SwarmNode is one of the swarm's machines.
type SwarmNode struct {
	ID, Hostname string
	// Role is manager or worker, State ready or down, Availability active, pause or drain. Empty ones are worker, ready and active.
	Role, State, Availability string

	changed time.Time // set by the Engine
}

// swarm is what the managers of a swarm know. The lock is the Engine's.
type swarm struct {
	away     bool
	index    uint64 // rises with each change, and is the version of what was changed
	nodes    []*SwarmNode
	services map[string]*service
	tasks    map[string]*task
	secrets  map[string]*secret
	configs  map[string]*swarmConfig
	pools    []string // the first one is used
	size     int
	subnets  int
	started  map[string]int // how many tasks, by the name of the service
	broken   map[string][]string
	rejects  map[string]*rejection // by the image
	holds    map[string]int        // by "what name"
	pending  bool                  // a step is due
}

type service struct {
	id                     string
	version                uint64
	created, updated       time.Time
	spec                   serviceSpec
	login                  string
	specVersion            uint64
	previous               *serviceSpec
	previousLogin          string
	previousVersion        uint64
	state, message         string // of the update; "" is none
	startedAt, completedAt time.Time
	addresses              map[string]netip.Prefix // by the network's ID
	ports                  []portConfig
	portsOf                string // the specification that ports was made of
	update                 *updater
}

type task struct {
	id, service, name string
	slot              int
	version           uint64
	created           time.Time
	spec              taskSpec
	endpoint          *endpointSpec
	login             string
	specVersion       uint64
	node              string
	unwanted          string // the desired state once it is not running any more
	state, message    string
	err               string
	at                time.Time
	container         *container
	exit              int
	number            int // counts them, so that they can be sorted
	update            *updater
}

type secret struct {
	id, name string
	version  uint64
	created  time.Time
	labels   map[string]string
	data     []byte
}

type swarmConfig struct {
	id, name         string
	version          uint64
	created, updated time.Time
	labels           map[string]string
	data             []byte
}

func newSwarm() *swarm {
	return &swarm{index: 10, pools: []string{"10.0.0.0/8"}, size: 24, services: map[string]*service{}, tasks: map[string]*task{}, secrets: map[string]*secret{}, configs: map[string]*swarmConfig{}, started: map[string]int{}, broken: map[string][]string{},
		rejects: map[string]*rejection{}, holds: map[string]int{}, nodes: []*SwarmNode{{ID: LocalNode, Hostname: "node", Role: "manager", State: "ready", Availability: "active"}}}
}

// newSwarmID is like Swarm's: 25 characters, of which one at least is no hexadecimal digit.
func newSwarmID() string {
	const digits = "0123456789abcdefghijklmnopqrstuvwxyz"
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = digits[int(b[i])%len(digits)]
	}
	return "z" + string(b)
}

func (w *swarm) next() uint64 {
	w.index++
	return w.index
}

// managed refuses what only a manager knows. The lock is held.
func (e *Engine) managed() error {
	switch {
	case e.state == "locked":
		return refuse(503, `Swarm is encrypted and needs to be unlocked before it can be used. Please use "docker swarm unlock" to unlock it.`)
	case e.swarm == "none" || e.state != "":
		return refuse(503, `This node is not a swarm manager. Use "docker swarm init" or "docker swarm join" to connect this node to swarm and try again.`)
	case e.swarm != "manager":
		return refuse(503, "This node is not a swarm manager. Worker nodes can't be used to view or modify cluster state. Please run this command on a manager node or promote the current node to a manager.")
	case e.cluster.away:
		return refuse(500, "rpc error: code = Unknown desc = The swarm does not have a leader. It's possible that too few managers are online. Make sure more than half of the managers are online.")
	}
	return nil
}

// swarmCall answers with what do gives, while the lock is held.
func (e *Engine) swarmCall(c call, status int, do func() (any, error)) error {
	e.mu.Lock()
	err := e.managed()
	var doc any
	if err == nil {
		doc, err = do()
	}
	raw, _ := json.Marshal(doc)
	e.mu.Unlock()
	if err != nil {
		return err
	}
	if doc == nil {
		c.w.WriteHeader(status)
		return nil
	}
	answer(c.w, status, json.RawMessage(raw))
	return nil
}

func (e *Engine) listNodes(c call) error {
	return e.swarmCall(c, 200, func() (any, error) {
		list := []any{}
		for _, n := range e.cluster.nodes {
			changed := n.changed
			if changed.IsZero() {
				changed = e.started
			}
			doc := map[string]any{"ID": n.ID, "Version": map[string]any{"Index": 9}, "CreatedAt": stamp(e.started), "UpdatedAt": stamp(changed),
				"Spec":        map[string]any{"Labels": map[string]string{}, "Role": n.Role, "Availability": n.Availability},
				"Description": map[string]any{"Hostname": n.Hostname, "Platform": map[string]string{"Architecture": "x86_64", "OS": "linux"}, "Engine": map[string]string{"EngineVersion": e.version}},
				"Status":      map[string]any{"State": n.State, "Addr": "192.0.2.1"}}
			if n.Role == "manager" {
				doc["ManagerStatus"] = map[string]any{"Leader": n.ID == e.local, "Reachability": "reachable", "Addr": "192.0.2.1:2377"}
			}
			list = append(list, doc)
		}
		return list, nil
	})
}

func (w *swarm) sorted() []*service {
	return slices.SortedFunc(maps.Values(w.services), func(a, b *service) int { return strings.Compare(a.id, b.id) })
}

// find is by ID, name, or the beginning of an ID.
func (w *swarm) find(term string) (*service, error) {
	if s := w.services[term]; s != nil {
		return s, nil
	}
	if s := w.named(term); s != nil {
		return s, nil
	}
	var found []*service
	for id, s := range w.services {
		if strings.HasPrefix(id, term) {
			found = append(found, s)
		}
	}
	switch len(found) {
	case 0:
		return nil, refuse(404, "service %s not found", term)
	case 1:
		return found[0], nil
	}
	return nil, refuse(400, "service %s is ambiguous (%d matches found)", term, len(found))
}

func (w *swarm) named(name string) *service {
	for _, s := range w.services {
		if s.spec.Name == name {
			return s
		}
	}
	return nil
}

func (s *service) document() map[string]any {
	endpoint := map[string]any{"Spec": map[string]any{}}
	if s.spec.EndpointSpec != nil {
		endpoint["Spec"] = s.spec.EndpointSpec
	}
	if len(s.ports) > 0 {
		endpoint["Ports"] = s.ports
	}
	ips := []any{}
	for _, id := range slices.Sorted(maps.Keys(s.addresses)) {
		ips = append(ips, map[string]string{"NetworkID": id, "Addr": s.addresses[id].String()})
	}
	if len(ips) > 0 {
		endpoint["VirtualIPs"] = ips
	}
	doc := map[string]any{"ID": s.id, "Version": map[string]uint64{"Index": s.version}, "CreatedAt": stamp(s.created), "UpdatedAt": stamp(s.updated), "Spec": s.spec, "Endpoint": endpoint}
	if s.previous != nil {
		doc["PreviousSpec"] = s.previous
	}
	if s.state != "" {
		status := map[string]any{"State": s.state, "Message": s.message, "StartedAt": stamp(s.startedAt)}
		if !s.completedAt.IsZero() {
			status["CompletedAt"] = stamp(s.completedAt)
		}
		doc["UpdateStatus"] = status
	}
	return doc
}

func matches(want []string, value string, prefix bool) bool {
	return len(want) == 0 || slices.ContainsFunc(want, func(w string) bool { return w == value || prefix && strings.HasPrefix(value, w) })
}

func (e *Engine) listServices(c call) error {
	want, err := c.filters("id", "label", "name")
	if err != nil {
		return err
	}
	return e.swarmCall(c, 200, func() (any, error) {
		list := []any{}
		for _, s := range e.cluster.sorted() {
			if labelled(want["label"], s.spec.Labels) && matches(want["name"], s.spec.Name, true) && matches(want["id"], s.id, true) {
				list = append(list, s.document())
			}
		}
		return list, nil
	})
}

func (e *Engine) inspectService(c call, term string) error {
	return e.swarmCall(c, 200, func() (any, error) {
		s, err := e.cluster.find(term)
		if err != nil {
			return nil, err
		}
		return s.document(), nil
	})
}

// login reads the header as the daemon does; "" when there is none.
func (c call) login() string { return c.r.Header.Get("X-Registry-Auth") }

func decodeLogin(header string) (l Login, ok bool) {
	raw, err := base64.URLEncoding.DecodeString(header)
	return l, err == nil && len(raw) > 0 && json.Unmarshal(raw, &l) == nil && l != (Login{})
}

// networksOf writes the networks' IDs in the place of their names.
func (e *Engine) networksOf(t *taskSpec) error {
	for i := range t.Networks {
		target := t.Networks[i].Target
		n := e.findNetwork(target)
		switch {
		case n == nil || target == "":
			return refuse(500, "network %s not found", target)
		case n.Scope != "swarm":
			return refuse(403, "The network %s cannot be used with services. Only networks scoped to the swarm can be used, such as those created with the overlay driver.", n.Name)
		case n.Ingress:
			return invalid("Service cannot be explicitly attached to the ingress network %q", n.Name)
		}
		t.Networks[i].Target = n.ID
	}
	return nil
}

func (w *swarm) checkSecrets(t taskSpec) error {
	var lost []string
	for _, r := range t.ContainerSpec.Secrets {
		if s := w.secrets[r.SecretID]; s == nil || s.name != r.SecretName {
			lost = append(lost, r.SecretName)
		}
	}
	switch len(lost) {
	case 0:
		return nil
	case 1:
		return invalid("secret not found: %v", lost[0])
	}
	return invalid("secrets not found: %v", strings.Join(lost, ", "))
}

// checkPorts refuses a port that another service has, as long as one of the two has it in ingress mode.
func (w *swarm) checkPorts(spec *serviceSpec, own string) error {
	for _, p := range spec.ports() {
		if p.PublishedPort == 0 {
			continue
		}
		for _, s := range w.sorted() {
			if s.id == own {
				continue
			}
			for _, theirs := range slices.Concat(s.spec.ports(), s.ports) {
				if theirs.key() != p.key() {
					continue
				}
				if theirs.PublishMode == "ingress" {
					return invalid("port '%d' is already in use by service '%s' (%s) as an ingress port", p.PublishedPort, s.spec.Name, s.id)
				}
				if p.PublishMode == "ingress" {
					return invalid("port '%d' is already in use by service '%s' (%s) as a host-published port", p.PublishedPort, s.spec.Name, s.id)
				}
			}
		}
	}
	return nil
}

func (e *Engine) takeSpec(c call) (*serviceSpec, error) {
	var spec serviceSpec
	if err := readBody(c.r, &spec); err != nil {
		return nil, err
	}
	return &spec, nil
}

func (e *Engine) createService(c call) error {
	spec, err := e.takeSpec(c)
	if err != nil {
		return err
	}
	return e.swarmCall(c, 201, func() (any, error) {
		w := e.cluster
		if err := e.networksOf(&spec.TaskTemplate); err != nil {
			return nil, err
		}
		if err := spec.convert(); err != nil {
			return nil, err
		}
		if err := spec.validate(); err != nil {
			return nil, err
		}
		if err := w.checkPorts(spec, ""); err != nil {
			return nil, err
		}
		if err := w.checkSecrets(spec.TaskTemplate); err != nil {
			return nil, err
		}
		if w.named(spec.Name) != nil {
			return nil, refuse(409, "rpc error: code = AlreadyExists desc = name conflicts with an existing object: service %s already exists", spec.Name)
		}
		at := e.now().UTC()
		s := &service{id: newSwarmID(), version: w.next(), created: at, updated: at, spec: *spec, login: c.login(), addresses: map[string]netip.Prefix{}}
		w.services[s.id] = s
		e.emitService("create", s)
		e.kick()
		return map[string]any{"ID": s.id}, nil
	})
}

func (e *Engine) updateService(c call, term string) error {
	spec, err := e.takeSpec(c)
	if err != nil {
		return err
	}
	version, err := strconv.ParseUint(c.query("version"), 10, 64)
	if err != nil {
		return refuse(400, "invalid service version '%s': %v", c.query("version"), err)
	}
	if c.query("rollback") != "" || c.query("registryAuthFrom") != "" && c.query("registryAuthFrom") != "spec" {
		return refuse(501, "the fake only knows updates to a new specification")
	}
	return e.swarmCall(c, 200, func() (any, error) {
		w := e.cluster
		if err := e.networksOf(&spec.TaskTemplate); err != nil {
			return nil, err
		}
		if err := spec.convert(); err != nil {
			return nil, err
		}
		s, err := w.find(term)
		if err != nil {
			return nil, err
		}
		if err := spec.validate(); err != nil {
			return nil, err
		}
		if spec.EndpointSpec != nil && written(spec.EndpointSpec) != written(s.spec.EndpointSpec) {
			if err := w.checkPorts(spec, s.id); err != nil {
				return nil, err
			}
		}
		if err := w.checkSecrets(spec.TaskTemplate); err != nil {
			return nil, err
		}
		if spec.Name != s.spec.Name {
			return nil, refuse(501, "rpc error: code = Unimplemented desc = renaming services is not supported")
		}
		if version != s.version {
			return nil, refuse(500, "rpc error: code = Unknown desc = update out of sequence")
		}
		before := s.spec
		s.previous, s.previousLogin, s.previousVersion = &before, s.login, s.specVersion
		s.spec, s.specVersion = *spec, version
		if login := c.login(); login != "" {
			s.login = login
		}
		s.state, s.message, s.startedAt, s.completedAt = "", "", time.Time{}, time.Time{}
		s.update = &updater{}
		e.touch(s)
		e.kick()
		return map[string]any{}, nil
	})
}

func (e *Engine) touch(s *service) {
	s.version, s.updated = e.cluster.next(), e.now().UTC()
	e.emitService("update", s)
}

// emitService tells of a service, as every manager does. Of the state of an update Docker tells more, which nobody here reads.
func (e *Engine) emitService(action string, s *service) {
	if e.swarm == "manager" {
		e.emit("service", action, s.id, map[string]string{"name": s.spec.Name})
	}
}

func (e *Engine) removeService(c call, term string) error {
	return e.swarmCall(c, 200, func() (any, error) {
		s, err := e.cluster.find(term)
		if err != nil {
			return nil, err
		}
		e.dropService(s)
		return nil, nil
	})
}

func (e *Engine) dropService(s *service) {
	delete(e.cluster.services, s.id)
	e.emitService("remove", s)
	for _, t := range e.cluster.of(s.id) {
		if t.unwanted = "remove"; !e.held("end", s.spec.Name) {
			e.dropTask(t)
		}
	}
	e.kick()
}

// of are the tasks of a service, the oldest first.
func (w *swarm) of(service string) []*task {
	var out []*task
	for _, t := range w.tasks {
		if t.service == service {
			out = append(out, t)
		}
	}
	slices.SortFunc(out, func(a, b *task) int { return a.number - b.number })
	return out
}

func (t *task) desired() string {
	if t.unwanted != "" {
		return t.unwanted
	}
	return "running"
}

func (t *task) document() map[string]any {
	status := map[string]any{"Timestamp": stamp(t.at), "State": t.state, "Message": t.message, "PortStatus": map[string]any{}}
	if t.err != "" {
		status["Err"] = t.err
	}
	if t.container != nil {
		pid := 0
		if t.container.state.Running {
			pid = 4711
		}
		status["ContainerStatus"] = map[string]any{"ContainerID": t.container.id, "PID": pid, "ExitCode": t.exit}
	}
	doc := map[string]any{"ID": t.id, "Version": map[string]uint64{"Index": t.version}, "CreatedAt": stamp(t.created), "UpdatedAt": stamp(t.at), "Labels": map[string]string{},
		"Spec": t.spec, "ServiceID": t.service, "Slot": t.slot, "Status": status, "DesiredState": t.desired(), "Volumes": nil}
	if t.node != "" {
		doc["NodeID"] = t.node
	}
	return doc
}

func (e *Engine) listTasks(c call) error {
	want, err := c.filters("id", "service", "node", "desired-state")
	if err != nil {
		return err
	}
	return e.swarmCall(c, 200, func() (any, error) {
		w := e.cluster
		for i, term := range want["service"] {
			s, err := w.find(term)
			if err != nil {
				return nil, err
			}
			want["service"][i] = s.id
		}
		list := []any{}
		// By their IDs, which are random: nobody should rely on an order.
		for _, id := range slices.Sorted(maps.Keys(w.tasks)) {
			t := w.tasks[id]
			if matches(want["service"], t.service, false) && matches(want["node"], t.node, false) && matches(want["desired-state"], t.desired(), false) && matches(want["id"], t.id, true) {
				list = append(list, t.document())
			}
		}
		return list, nil
	})
}

func (e *Engine) inspectTask(c call, id string) error {
	return e.swarmCall(c, 200, func() (any, error) {
		t := e.cluster.tasks[id]
		if t == nil {
			return nil, refuse(404, "task %s not found", id)
		}
		return t.document(), nil
	})
}

func (e *Engine) getTaskLogs(c call, id string) error {
	out, err := c.flag("stdout"), c.flag("stderr")
	if !out && !err {
		return refuse(500, "Bad parameters: you must choose at least one stream")
	}
	if c.flag("follow") || c.query("until") != "" || c.query("since") != "" {
		return refuse(501, "the fake does not follow the logs of tasks, and Docker knows no until there")
	}
	e.mu.Lock()
	if bad := e.managed(); bad != nil {
		e.mu.Unlock()
		return bad
	}
	t := e.cluster.tasks[id]
	if t == nil {
		e.mu.Unlock()
		return refuse(404, "task %s not found", id)
	}
	var entries []entry
	if t.container != nil {
		entries = slices.Clone(t.container.log)
	}
	tty := t.spec.ContainerSpec.TTY
	e.mu.Unlock()
	if tail := c.query("tail"); tail != "" && tail != "all" {
		n, bad := strconv.Atoi(tail)
		if bad != nil || n < 0 {
			return refuse(500, "tail value must be a positive integer or \"all\"")
		}
		entries = entries[max(0, len(entries)-n):]
	}
	c.writeLog(entries, tty, out, err, time.Time{}, time.Time{})
	return nil
}

func (s *secret) document() map[string]any {
	return map[string]any{"ID": s.id, "Version": map[string]uint64{"Index": s.version}, "CreatedAt": stamp(s.created), "UpdatedAt": stamp(s.created),
		"Spec": map[string]any{"Name": s.name, "Labels": s.labels}}
}

func (e *Engine) listSecrets(c call) error {
	want, err := c.filters("id", "label", "name", "names")
	if err != nil {
		return err
	}
	return e.swarmCall(c, 200, func() (any, error) {
		list := []any{}
		for _, id := range slices.Sorted(maps.Keys(e.cluster.secrets)) {
			s := e.cluster.secrets[id]
			if labelled(want["label"], s.labels) && matches(want["name"], s.name, true) && matches(want["names"], s.name, false) && matches(want["id"], s.id, true) {
				list = append(list, s.document())
			}
		}
		return list, nil
	})
}

func (e *Engine) createSecret(c call) error {
	var body struct {
		Name   string
		Labels map[string]string
		Data   []byte
	}
	if err := readBody(c.r, &body); err != nil {
		return err
	}
	return e.swarmCall(c, 201, func() (any, error) {
		w := e.cluster
		switch {
		case body.Name == "":
			return nil, invalid("name must be provided")
		case len(body.Name) > 64 || !secretNames.MatchString(body.Name):
			return nil, invalid("invalid name, only 64 [a-zA-Z0-9-_.] characters allowed, and the start and end character must be [a-zA-Z0-9]")
		case len(body.Data) < 1 || len(body.Data) >= 500*1024:
			return nil, invalid("secret data must be larger than 0 and less than %d bytes", 500*1024)
		}
		for _, s := range w.secrets {
			if s.name == body.Name {
				return nil, refuse(409, "rpc error: code = AlreadyExists desc = secret %s already exists", body.Name)
			}
		}
		if body.Labels == nil {
			body.Labels = map[string]string{}
		}
		s := &secret{id: newSwarmID(), name: body.Name, version: w.next(), created: e.now().UTC(), labels: body.Labels, data: body.Data}
		w.secrets[s.id] = s
		return map[string]string{"ID": s.id}, nil
	})
}

func (e *Engine) removeSecret(c call, id string) error {
	return e.swarmCall(c, http.StatusNoContent, func() (any, error) {
		w := e.cluster
		s := w.secrets[id]
		if s == nil {
			return nil, refuse(404, "secret %s not found", id)
		}
		var users []string
		for _, one := range w.sorted() {
			if slices.ContainsFunc(one.spec.TaskTemplate.ContainerSpec.Secrets, func(r secretReference) bool { return r.SecretID == id }) {
				users = append(users, one.spec.Name)
			}
		}
		if len(users) > 0 {
			word := "services"
			if len(users) == 1 {
				word = "service"
			}
			return nil, invalid("secret '%s' is in use by the following %s: %v", s.name, word, strings.Join(users, ", "))
		}
		delete(w.secrets, id)
		return nil, nil
	})
}

func (cfg *swarmConfig) document() map[string]any {
	return map[string]any{
		"ID":        cfg.id,
		"Version":   map[string]any{"Index": cfg.version},
		"CreatedAt": cfg.created.UTC().Format(time.RFC3339Nano),
		"UpdatedAt": cfg.updated.UTC().Format(time.RFC3339Nano),
		"Spec": map[string]any{
			"Name":   cfg.name,
			"Labels": cfg.labels,
			"Data":   base64.StdEncoding.EncodeToString(cfg.data),
		},
	}
}

func (e *Engine) listConfigs(c call) error {
	want, err := c.filters("label", "name", "names", "id")
	if err != nil {
		return err
	}
	return e.swarmCall(c, 200, func() (any, error) {
		ids := make([]string, 0, len(e.cluster.configs))
		for id := range e.cluster.configs {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		list := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			cfg := e.cluster.configs[id]
			if labelled(want["label"], cfg.labels) && matches(want["name"], cfg.name, true) && matches(want["names"], cfg.name, false) && matches(want["id"], cfg.id, true) {
				list = append(list, cfg.document())
			}
		}
		return list, nil
	})
}

// AddConfig adds a Swarm config directly to the fake engine for tests. Returns its Swarm ID.
func (e *Engine) AddConfig(name string, labels map[string]string, data []byte) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if labels == nil {
		labels = map[string]string{}
	}
	now := e.now().UTC()
	cfg := &swarmConfig{id: newSwarmID(), name: name, version: e.cluster.next(), created: now, updated: now, labels: maps.Clone(labels), data: slices.Clone(data)}
	e.cluster.configs[cfg.id] = cfg
	return cfg.id
}

// AddSecret adds a Swarm secret directly to the fake engine for tests. Returns its Swarm ID.
func (e *Engine) AddSecret(name string, labels map[string]string, data []byte) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if labels == nil {
		labels = map[string]string{}
	}
	now := e.now().UTC()
	s := &secret{id: newSwarmID(), name: name, version: e.cluster.next(), created: now, labels: maps.Clone(labels), data: slices.Clone(data)}
	e.cluster.secrets[s.id] = s
	return s.id
}

// subnet is that of a network which wanted none. It does not see the end of a pool.
func (w *swarm) subnet() netip.Prefix {
	w.subnets++
	pool, size := netip.MustParsePrefix("10.0.0.0/8"), cmp.Or(w.size, 24)
	if len(w.pools) > 0 {
		pool = netip.MustParsePrefix(w.pools[0]).Masked()
	}
	at := pool.Addr().As4()
	binary.BigEndian.PutUint32(at[:], binary.BigEndian.Uint32(at[:])+uint32(w.subnets)<<(32-size))
	return netip.PrefixFrom(netip.AddrFrom4(at), size)
}

// swarmNetworks makes those that Docker makes for each swarm. The lock is held.
func (e *Engine) swarmNetworks() {
	if e.findNetwork("ingress") == nil {
		n := &network{ID: newSwarmID(), Name: "ingress", Driver: "overlay", Options: map[string]string{}, Labels: map[string]string{}, Scope: "swarm", Ingress: true, subnet: e.cluster.subnet()}
		n.IPAM = plan(n.subnet.String())
		e.networks[n.ID] = n
	}
	if e.findNetwork("docker_gwbridge") == nil {
		n := &network{ID: newID(), Name: "docker_gwbridge", Driver: "bridge", Options: map[string]string{}, Labels: map[string]string{}, Scope: "local", IPAM: plan("172.18.0.0/16")}
		e.networks[n.ID] = n
	}
}
