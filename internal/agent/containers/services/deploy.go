package services

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// pullPauses are those between the tries when the network fails, as for containers.
var pullPauses = []time.Duration{5 * time.Second, 20 * time.Second}

// deploy sends the definition of the wanted generation, complete.
func (l *Loop) deploy(ctx context.Context, s *situation) result {
	if ok, res := l.mayWrite(ctx, s); !ok {
		return res
	}
	doc, login, res, ok := l.prepare(ctx, s, true)
	if !ok {
		return res
	}
	next := s.note
	next.Kept, next.Ports = false, false
	d := s.want.Definition
	im, err := l.docker.Image(ctx, d.Image)
	if err != nil && !engine.IsNotFound(err) {
		return l.blame(ctx, s, "its image cannot be looked at", err)
	}
	local := s.local
	next.Digest, next.Local = im.Digest(d.Image), &local
	next.Deployed = next.Digest
	if s.live == nil {
		return l.send(ctx, s, doc, login, next)
	}
	p := planned(s, doc, im)
	if p.kept {
		// Nothing that means something to the program is new: the tasks run on, so the template stays as it is, to the letter.
		kept, err := s.live.Spec.WithLabels(l.keptLabels(s, doc))
		if err == nil {
			kept, err = kept.WithUpdatesOf(doc)
		}
		if err == nil {
			kept, err = kept.WithReplicas(uint64(*s.want.Replicas))
		}
		if err != nil {
			return l.fails(ctx, s, control.ReasonRefused, err.Error())
		}
		next.Kept = true
		return l.send(ctx, s, kept, nil, next) // no login: another one could count as a change
	}
	if p.moved {
		// The name has another image by now, or could have. Swarm compares only the name.
		if doc, err = doc.WithForceUpdate(s.live.Spec.ForceUpdate() + 1); err != nil {
			return l.fails(ctx, s, control.ReasonRefused, err.Error())
		}
	}
	next.Ports = engine.SameTemplate(s.live.Spec.TaskTemplate(), doc.TaskTemplate(), engine.Ignoring{}) && !engine.SameTasks(s.live.Spec, doc, engine.Ignoring{})
	return l.send(ctx, s, doc, login, next)
}

// plan is what a definition does to the tasks of the live service.
type plan struct {
	// but is what makes no difference between them.
	but engine.Ignoring
	// kept: they run on. moved: the name of the image is the same, and has another image by now, or could have.
	kept, moved bool
}

// planned decides it. im is the image of the definition on this node, its zero value when it is not here.
func planned(s *situation, doc engine.ServiceDocument, im engine.Image) plan {
	d := s.want.Definition
	digest := im.Digest(d.Image)
	fixed := s.live.Image == d.Image && (strings.Contains(d.Image, "@") || digest != "" && digest == s.note.Deployed)
	same := fixed || im.ContentKey != "" && im.ContentKey == s.note.Content
	p := plan{but: engine.Ignoring{Env: d.Volatile.Environment, ContainerLabels: d.Volatile.ContainerLabels, Image: same, Placement: s.note.Node != "", Health: im.Health},
		moved: !same && s.live.Image == d.Image}
	p.kept = same && atRest(s) && s.live.Replicated && s.live.Replicas > 0 && *s.want.Replicas > 0 && engine.SameTasks(s.live.Spec, doc, p.but)
	return p
}

// atRest reports whether the live service is a good one that nobody works on.
func atRest(s *situation) bool {
	if u := s.live.Update; u != nil && u.State != engine.UpdateCompleted && u.State != engine.UpdateRollbackCompleted {
		return false
	}
	return converged(s)
}

// keptLabels are the new labels of a service whose tasks stay. They have the environment of before, so what was secret in it still is.
func (l *Loop) keptLabels(s *situation, doc engine.ServiceDocument) map[string]string {
	labels := doc.Labels()
	old, ok := secretNames(s.live.Labels)
	if !ok { // Somebody else started it. All but the volatile variables are as in the definition, which says what is secret.
		for _, name := range s.want.Definition.Volatile.Environment {
			old[name] = true
		}
	}
	names := slices.Clone(s.want.SecretNames)
	for _, e := range s.live.Spec.Environment() {
		if name, _, _ := strings.Cut(e, "="); old[name] && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	labels[labelSecrets] = strings.Join(names, ",")
	return labels
}

// prepare gets everything that a definition needs, and makes the specification. When it is not ok, the result says how it goes on. strict is for a version that was not tried yet: it fails
// without its image. One that is made again only tries to get it, as Swarm goes on trying.
func (l *Loop) prepare(ctx context.Context, s *situation, strict bool) (doc engine.ServiceDocument, login *engine.Login, res result, ok bool) {
	w, d := s.want, s.want.Definition
	stop := func(reason, problem string) (engine.ServiceDocument, *engine.Login, result, bool) {
		if strict {
			return nil, nil, l.fails(ctx, s, reason, problem), false
		}
		return nil, nil, result{failing: true, trouble: clip(l.redactor(s).Text(problem))}, false
	}
	wait := func(what string, err error) (engine.ServiceDocument, *engine.Login, result, bool) {
		return nil, nil, l.blame(ctx, s, what, err), false
	}
	if s.live == nil && len(d.Volumes)+len(d.Binds)+len(d.Directories) > 0 && s.note.Docker != "" {
		switch left, err := l.lingers(ctx, s, []string{s.note.Docker}); {
		case err != nil:
			return wait("the last tasks cannot be looked at", err)
		case left:
			return nil, nil, result{pause: l.o.Poll, trouble: "the last tasks of the service before have not ended yet, and have its data"}, false
		}
	}
	secrets, err := l.host.OpenService(w)
	switch {
	case errors.Is(err, containers.ErrOtherKey):
		return stop(control.ReasonSecretsLost, "its secrets were sealed for another key of this node: send the request again")
	case err != nil:
		return stop(control.ReasonSecretsLost, err.Error()+": send the request again")
	case w.Sealed == nil && len(w.SecretNames) > 0:
		return stop(control.ReasonSecretsLost, "its secrets were not sealed for this node: send the request again")
	}
	if secrets.Login != nil {
		login = &engine.Login{Username: secrets.Login.Username, Password: secrets.Login.Password}
	}
	l.mu.Lock()
	s.it.uses = nil
	for _, f := range d.SecretFiles {
		s.it.uses = append(s.it.uses, f.Secret)
	}
	l.mu.Unlock()

	if res, ok := l.pull(ctx, s, login, strict); !ok {
		return nil, nil, res, false
	}

	spec := l.plain(s, secrets)
	networks := map[string]engine.Network{}
	for _, want := range d.Networks {
		n, err := l.network(ctx, s, want)
		switch {
		case engine.IsNotFound(err):
			return stop(control.ReasonNotFound, "the network "+want.Name+" is not there")
		case err != nil && silent(err):
			return wait("the network "+want.Name+" cannot be made", err)
		case err != nil:
			return stop(control.ReasonRefused, "the network "+want.Name+" cannot be made: "+engine.Words(err))
		}
		networks[want.Name] = n
		spec.Networks = append(spec.Networks, engine.ServiceNetwork{Target: n.ID, Aliases: want.Aliases})
	}
	for _, f := range d.SecretFiles {
		id, err := l.secret(ctx, s, f, secrets.Files)
		switch {
		case errors.Is(err, errNoContent) && f.Existing:
			return stop(control.ReasonNotFound, "the secret "+f.Secret+" is not there, and the request has no content for it")
		case errors.Is(err, errNoContent):
			return stop(control.ReasonSecretsLost, "the content of the secret "+f.Secret+" was not sealed for this node: send the request again")
		case err != nil && silent(err):
			return wait("the secret "+f.Secret+" cannot be made", err)
		case err != nil:
			return stop(control.ReasonRefused, "the secret "+f.Secret+" cannot be made: "+engine.Words(err))
		}
		spec.Secrets = append(spec.Secrets, engine.ServiceSecret{ID: id, Name: f.Secret, File: f.Path, UID: f.UID, GID: f.GID, Mode: f.Mode})
	}
	servers, why, err := l.dns(ctx, s, networks)
	switch {
	case err != nil:
		return wait("its DNS servers cannot be found", err)
	case why == waitForResolver:
		return nil, nil, result{pause: l.o.Poll, trouble: why}, false
	case why != "":
		return stop(control.ReasonNotFound, why)
	}
	spec.DNS = servers
	node, why := place(s)
	if why != "" {
		return stop(control.ReasonRefused, why)
	}
	if len(d.Directories) > 0 {
		if node != "" && node != s.facts.node {
			return stop(control.ReasonRefused, "service directories can only be created on the acting manager node, not on remote node "+node)
		}
		im, err := l.docker.Image(ctx, d.Image)
		if err != nil && !engine.IsNotFound(err) {
			return wait("its image cannot be looked at", err)
		}
		if err := l.ensureDirectories(ctx, s, im); err != nil {
			return stop(control.ReasonRefused, err.Error())
		}
	}
	if s.note.Node != node {
		next := s.note
		next.Node = node
		if err := l.put(s, next); err != nil {
			return wait("where it runs cannot be noted", err)
		}
	}
	if node != "" {
		spec.Constraints = []string{"node.id==" + node}
	}
	if doc, err = spec.Document(); err != nil {
		return stop(control.ReasonRefused, err.Error())
	}
	return doc, login, result{}, true
}

// plain is what a definition says without asking anybody.
func (l *Loop) plain(s *situation, secrets containers.ServiceSecrets) engine.ServiceSpec {
	w, d := s.want, s.want.Definition
	names := slices.Sorted(maps.Keys(secrets.Values))
	labels := l.stamped(s, d.Labels)
	labels[labelSecrets] = strings.Join(names, ",")
	grace, start := time.Duration(d.StopGraceSeconds)*time.Second, d.Init
	spec := engine.ServiceSpec{Name: d.Name, Labels: labels, ContainerLabels: d.ContainerLabels, Image: d.Image, Command: d.Entrypoint, Args: d.Command, Dir: d.WorkingDirectory, User: d.User,
		Groups: slices.Clone(d.Groups), StopGrace: &grace, Init: &start, Sysctls: d.Sysctls, CapabilityAdd: d.Capabilities, Memory: d.MemoryMb << 20, Replicas: uint64(max(*w.Replicas, 0))}
	environment := maps.Clone(d.Environment)
	if environment == nil {
		environment = map[string]string{}
	}
	maps.Copy(environment, secrets.Values)
	for _, name := range slices.Sorted(maps.Keys(environment)) {
		spec.Env = append(spec.Env, name+"="+environment[name])
	}
	for _, v := range d.Volumes {
		spec.Mounts = append(spec.Mounts, engine.ServiceMount{Type: "volume", Source: v.Name, Target: v.Path, ReadOnly: v.ReadOnly})
	}
	for _, b := range d.Binds {
		spec.Mounts = append(spec.Mounts, engine.ServiceMount{Type: "bind", Source: b.Source, Target: b.Path, ReadOnly: b.ReadOnly})
		if b.Source != dockerSocket {
			continue
		}
		if group, ok := l.o.Socket(); ok && !slices.Contains(spec.Groups, strconv.Itoa(group)) {
			spec.Groups = append(spec.Groups, strconv.Itoa(group))
		}
	}
	for _, dir := range d.Directories {
		spec.Mounts = append(spec.Mounts, engine.ServiceMount{Type: "bind", Source: dir.Source, Target: dir.Path, ReadOnly: dir.ReadOnly})
	}
	if h := d.Health; h != nil {
		spec.Health = &engine.HealthCheck{Test: []string{"CMD-SHELL", h.Command}, Interval: time.Duration(h.IntervalSeconds) * time.Second, Timeout: time.Duration(h.TimeoutSeconds) * time.Second,
			StartPeriod: time.Duration(h.StartPeriodSeconds) * time.Second, Retries: h.Retries}
	}
	spec.Update = &engine.UpdateConfig{Parallelism: 1, Order: d.Update.Order, Monitor: monitor(w), FailureAction: engine.OnFailureRollback}
	spec.Rollback = &engine.UpdateConfig{Parallelism: 1, Order: d.Update.Order, Monitor: monitor(w), FailureAction: engine.OnFailurePause}
	for _, p := range d.Ports {
		spec.Ports = append(spec.Ports, engine.Port{Target: uint32(p.Target), Published: uint32(p.Published), Protocol: p.Protocol, Mode: p.Mode}) //nolint:gosec // checked with the list
	}
	if s.live != nil {
		spec.ForceUpdate = s.live.Spec.ForceUpdate() // another one replaces the tasks
	}
	return spec
}

// contentOf is the key of the image that the service has now: that of a task here, as the name may mean another one by now. "" when nobody here knows.
func (l *Loop) contentOf(ctx context.Context, s *situation) (string, error) {
	image := s.live.Image
	for _, t := range s.tasks {
		if !wanted(t) || t.State != engine.TaskRunning || t.NodeID != s.facts.node || t.ContainerID == "" {
			continue
		}
		d, err := l.docker.Inspect(ctx, t.ContainerID)
		if err == nil && d.ImageID != "" {
			image = d.ImageID
			break
		} else if err != nil && !engine.IsNotFound(err) {
			return "", err
		}
	}
	im, err := l.docker.Image(ctx, image)
	if engine.IsNotFound(err) {
		return "", nil
	}
	return im.ContentKey, err
}

// pull gets the image of the definition, always: the name may have a newer one. What runs goes on meanwhile.
func (l *Loop) pull(ctx context.Context, s *situation, login *engine.Login, strict bool) (result, bool) {
	image := s.want.Definition.Image
	mine, stop := context.WithCancel(ctx)
	defer stop()
	l.mu.Lock()
	if !isGeneration(l.wanted[s.id], s.want.Generation) { // the list has changed since the decision
		l.mu.Unlock()
		return result{more: true}, false
	}
	s.it.stop, s.it.stopFor = stop, s.want.Generation
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		s.it.stop = nil
		l.mu.Unlock()
		l.show(ctx, s, "")
	}()
	l.show(ctx, s, control.StatePulling)
	err := l.pullNow(mine, s, image, login)
	switch {
	case ctx.Err() != nil:
		return result{}, false
	case mine.Err() != nil: // it is not wanted any more
		return result{more: true}, false
	case err == nil:
		return result{}, true
	case engine.IsUnreachable(err):
		return l.blame(ctx, s, "the image cannot be pulled", err), false
	case !strict:
		l.log.Warn("the image of a service that was gone cannot be pulled", "service", s.id, "error", l.redactor(s).Text(engine.Words(err)))
		return result{}, true
	}
	failure := engine.ClassifyPull(err)
	if failure != engine.PullImageMissing {
		switch _, missing := l.docker.Image(ctx, image); {
		case ctx.Err() != nil:
			return result{}, false
		case missing == nil:
			s.local = true
			l.log.Warn("the registry does not give the image of a service, so the one that is here is used", "service", s.id, "image", image, "error", l.redactor(s).Text(engine.Words(err)))
			return result{}, true
		case !engine.IsNotFound(missing):
			return l.blame(ctx, s, "its image cannot be looked at", missing), false
		}
	}
	reason := engine.Words(err)
	if engine.IsTimeout(err) { // Docker answers, so it is the registry that does not
		reason = "nothing came from the registry for too long"
	}
	return l.fails(ctx, s, string(failure), "the image "+image+" could not be pulled: "+reason), false
}

func (l *Loop) pullNow(ctx context.Context, s *situation, image string, login *engine.Login) error {
	select {
	case l.slots <- struct{}{}:
		defer func() { <-l.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}
	for try := 0; ; try++ {
		err := l.docker.Pull(ctx, image, login, nil)
		if err == nil || ctx.Err() != nil || engine.IsUnreachable(err) || !engine.IsBadNetwork(err) {
			return err
		}
		if _, gone := l.docker.Version(ctx); gone != nil {
			return gone
		}
		if try >= len(pullPauses) {
			return err
		}
		l.log.Warn("the pull of an image broke off, it is tried again", "service", s.id, "image", image, "error", l.redactor(s).Text(engine.Words(err)))
		if !l.o.Sleep(ctx, pullPauses[try]) {
			return ctx.Err()
		}
	}
}

func withID(labels map[string]string, id string) map[string]string {
	out := maps.Clone(labels)
	if out == nil {
		out = map[string]string{}
	}
	out[labelID] = id
	return out
}

// How often and after how long a network is looked for again that was just made: for five seconds.
const (
	networkLooks = 20
	networkPause = 250 * time.Millisecond
)

// network finds a network, or makes it when the definition says how. One that is there is used as it is.
func (l *Loop) network(ctx context.Context, s *situation, want control.ServiceNetwork) (engine.Network, error) {
	n, err := l.docker.Network(ctx, want.Name)
	if !engine.IsNotFound(err) || want.Create == nil {
		return n, err
	}
	if ok, _ := l.mayWrite(ctx, s); !ok {
		return n, errAway
	}
	_, err = l.docker.CreateNetwork(ctx, engine.NetworkSpec{Name: want.Name, Driver: "overlay", Attachable: true, Encrypted: want.Create.Encrypted, Subnet: want.Create.Subnet,
		Labels: withID(want.Create.Labels, containers.MadeID(s.facts.swarm, containers.MadeNetwork, want.Name))})
	if err != nil && !engine.IsConflict(err) {
		if engine.IsNotFound(err) { // not the network, but something that Docker needs for it
			err = errors.New(engine.Words(err))
		}
		return n, err
	}
	if err == nil {
		l.log.Info("a network was made", "network", want.Name, "for", s.id)
	}
	// Docker may not show one of a swarm for a moment after it has made it (nodes-15, on a real machine).
	for try := 0; ; try++ {
		n, err = l.docker.Network(ctx, want.Name)
		if !engine.IsNotFound(err) || try == networkLooks || !l.o.Sleep(ctx, networkPause) {
			return n, err
		}
	}
}

var (
	errNoContent = errors.New("the content of the secret is missing")
	// errAway is for what waits until this node may write again. It counts as no answer.
	errAway error = &awayError{}
)

type awayError struct{}

func (*awayError) Error() string { return "this node may not change the swarm now" }

// secret finds a secret, or makes it. One that is there is used as it is.
func (l *Loop) secret(ctx context.Context, s *situation, f control.ServiceSecretFile, contents map[string]string) (string, error) {
	for try := 0; ; try++ {
		found, ok, err := l.docker.Secret(ctx, f.Secret)
		if err != nil || ok {
			return found.ID, err
		}
		content, ok := contents[f.Secret]
		if !ok {
			return "", errNoContent
		}
		if ok, _ := l.mayWrite(ctx, s); !ok {
			return "", errAway
		}
		id, err := l.docker.CreateSecret(ctx, f.Secret, withID(f.Labels, containers.MadeID(s.facts.swarm, containers.MadeSecret, f.Secret)), []byte(content))
		if err == nil {
			l.log.Info("a secret was made", "secret", f.Secret, "for", s.id)
			return id, nil
		}
		if !engine.IsConflict(err) || try > 0 {
			return "", err
		}
	}
}

const waitForResolver = "its DNS service has no address in the network yet"

// dns finds the DNS servers. why says what is missing for a new service.
func (l *Loop) dns(ctx context.Context, s *situation, networks map[string]engine.Network) (servers []string, why string, err error) {
	d := s.want.Definition.DNS
	if d == nil {
		return nil, "", nil
	}
	if d.Resolver == nil {
		return d.Servers, "", nil
	}
	var live []string
	if s.live != nil {
		live = s.live.Spec.DNS()
	}
	network, ok := networks[d.Resolver.Network]
	if !ok {
		if network, err = l.docker.Network(ctx, d.Resolver.Network); err != nil && !engine.IsNotFound(err) {
			return nil, "", err
		}
	}
	resolver, err := l.docker.Service(ctx, d.Resolver.Service)
	if engine.IsNotFound(err) || err == nil && network.ID == "" {
		return live, "", nil // it keeps what it has, and a new one has none
	} else if err != nil {
		return nil, "", err
	}
	i := slices.IndexFunc(resolver.VirtualIPs, func(v engine.VirtualIP) bool { return v.NetworkID == network.ID })
	if i < 0 {
		if s.live == nil && s.note.open() && l.host.Now().Sub(s.note.Begun) < maxResolverWait && attached(resolver, network.ID) {
			return nil, waitForResolver, nil
		}
		return live, "", nil
	}
	first := resolver.VirtualIPs[i].Addr.Addr()
	servers = []string{first.String()}
	inside := network.Subnets()
	for _, one := range l.o.Servers() {
		at, err := netip.ParseAddr(one)
		if err != nil || at == first || slices.ContainsFunc(inside, func(p netip.Prefix) bool { return p.Contains(at) }) {
			continue
		}
		servers = append(servers, one)
	}
	if len(servers) == 1 {
		if s.live != nil {
			return live, "", nil
		}
		return nil, "the machine of this manager has no DNS servers that its containers could use", nil
	}
	if len(live) == len(servers) && live[0] == servers[0] && !slices.ContainsFunc(servers, func(one string) bool { return !slices.Contains(live, one) }) {
		return live, "", nil // only the order of the others is new, which is no reason to replace tasks
	}
	return servers, "", nil
}

// attached says whether a service has a network in its specification.
func attached(s engine.Service, network string) bool {
	return slices.Contains(s.Spec.NetworkIDs(), network)
}

// place decides on which node a service with data runs; "" for one without.
func place(s *situation) (node, why string) {
	w, d := s.want, s.want.Definition
	if len(d.Volumes)+len(d.Binds)+len(d.Directories) == 0 {
		return "", ""
	}
	there := func(id string) bool {
		return id != "" && slices.ContainsFunc(s.facts.nodes, func(n control.ReportedSwarmNode) bool { return n.ID == id })
	}
	if s.live != nil {
		if at := nodeOf(s.live.Spec.Constraints(), s.facts.nodes); at != "" {
			return at, ""
		}
		on := map[string]bool{}
		for _, t := range s.tasks {
			if wanted(t) && t.State == engine.TaskRunning {
				on[t.NodeID] = true
			}
		}
		if len(on) == 1 {
			for id := range on {
				return id, ""
			}
		}
	}
	data := slices.DeleteFunc(slices.Clone(w.DataNodes), func(id string) bool { return !there(id) })
	switch {
	case s.live == nil && there(s.note.Node):
		return s.note.Node, ""
	case there(d.Node):
		return d.Node, ""
	case d.Node != "":
		return "", "the node " + d.Node + " is not in the swarm"
	case len(data) == 1:
		return data[0], ""
	case len(data) == 0:
		return s.facts.node, ""
	}
	return "", "the nodes " + strings.Join(names(s.facts.nodes, data), ", ") + " all have its volumes: say with `node` which one it is"
}

func names(nodes []control.ReportedSwarmNode, ids []string) []string {
	var out []string
	for _, n := range nodes {
		if slices.Contains(ids, n.ID) {
			out = append(out, cmp.Or(n.Hostname, n.ID))
		}
	}
	return out
}

// nodeOf is the node that constraints pin a service to, "" when it is none that is in the swarm.
func nodeOf(constraints []string, nodes []control.ReportedSwarmNode) string {
	for _, c := range constraints {
		what, value, ok := strings.Cut(c, "==")
		if !ok {
			continue
		}
		what, value = strings.TrimSpace(what), strings.TrimSpace(value)
		for _, n := range nodes {
			if what == "node.id" && n.ID == value || what == "node.hostname" && n.Hostname == value {
				return n.ID
			}
		}
	}
	return ""
}
