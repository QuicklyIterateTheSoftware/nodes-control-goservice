package services

import (
	"context"
	"slices"
	"strings"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// Compare is of containers.Services. It decides as deploy does, but only asks Docker: no image is pulled, and no network or secret made.
func (l *Loop) Compare(ctx context.Context, q control.ServiceQuestion) (out control.ServiceComparison) {
	if l.guard("the comparison of a service", func() { out = l.compare(ctx, &q.Service) }) {
		return without("the agent of the node has a fault with this definition; its log says more")
	}
	return out
}

// without is an answer without a comparison.
func without(problem string) control.ServiceComparison {
	problem = clip(problem)
	return control.ServiceComparison{Problem: &problem}
}

func (l *Loop) compare(ctx context.Context, w *control.WantedService) control.ServiceComparison {
	d := w.Definition
	l.looked(ctx)
	l.mu.Lock()
	s := &situation{id: w.ID, it: &item{}, want: w, facts: l.facts}
	notes := l.notes
	l.mu.Unlock()
	switch {
	case s.facts.swarm == "" || notes == nil:
		return without("the swarm does not answer the agent now")
	case d.Swarm != "" && d.Swarm != s.facts.swarm:
		return without("it is for the swarm " + d.Swarm + ", and this node is in " + s.facts.swarm)
	}
	s.note = notes.get(s.id)
	fails := func(what string, err error) control.ServiceComparison {
		return without(what + ": " + l.redactor(s).Text(engine.Words(err)))
	}

	live, err := l.docker.Service(ctx, d.Name)
	switch {
	case err == nil:
		s.live = &live
		if s.tasks, err = l.docker.Tasks(ctx, live.ID); err != nil {
			return fails("its tasks cannot be looked at", err)
		}
		if s.note.Content, err = l.contentOf(ctx, s); err != nil {
			return fails("the image that it has cannot be looked at", err)
		}
	case !engine.IsNotFound(err):
		return fails("the service cannot be looked at", err)
	}

	out := control.ServiceComparison{Found: s.live != nil}
	problem := func(text string) { out.Problems = append(out.Problems, clip(l.redactor(s).Text(text))) }
	if s.live != nil {
		if id := s.live.Labels[labelID]; id != "" && id != s.id {
			problem("the name belongs to the service " + id + " of this network")
		}
	}
	secrets, err := l.host.OpenService(w)
	switch {
	case err != nil:
		return without("its secrets cannot be read: " + err.Error())
	case w.Sealed == nil && len(w.SecretNames) > 0:
		return without("its secrets were not sealed for this node")
	}

	// The specification, as prepare makes it. What is not there has a name that no ID is like.
	const missing = "missing:"
	spec, names := l.plain(s, secrets), map[string]string{}
	networks := map[string]engine.Network{}
	for _, want := range d.Networks {
		n, err := l.docker.Network(ctx, want.Name)
		switch {
		case engine.IsNotFound(err):
			n.ID = missing + want.Name
			if want.Create == nil {
				problem("the network " + want.Name + " is not there")
			}
		case err != nil:
			return fails("the network "+want.Name+" cannot be looked at", err)
		default:
			networks[want.Name] = n
		}
		names[n.ID] = want.Name
		spec.Networks = append(spec.Networks, engine.ServiceNetwork{Target: n.ID, Aliases: want.Aliases})
	}
	for _, f := range d.SecretFiles {
		found, ok, err := l.docker.Secret(ctx, f.Secret)
		if err != nil {
			return fails("the secret "+f.Secret+" cannot be looked at", err)
		}
		if !ok {
			found.ID = missing + f.Secret
			if _, content := secrets.Files[f.Secret]; !content {
				problem("the secret " + f.Secret + " is not there, and the request has no content for it")
			}
		}
		spec.Secrets = append(spec.Secrets, engine.ServiceSecret{ID: found.ID, Name: f.Secret, File: f.Path, UID: f.UID, GID: f.GID, Mode: f.Mode})
	}
	servers, why, err := l.dns(ctx, s, networks)
	if err != nil {
		return fails("its DNS servers cannot be found", err)
	} else if why != "" {
		problem(why)
	}
	spec.DNS = servers
	node, why := place(s)
	if why != "" {
		problem(why)
	}
	if len(d.Directories) > 0 && node != "" && node != s.facts.node {
		problem("service directories can only be created on the acting manager node, not on remote node " + node)
	}
	if s.note.Node = node; node != "" { // of this answer only: nothing is noted
		spec.Constraints = []string{"node.id==" + node}
	}
	if why := portsInTheWay(s, node); why != "" {
		problem(why)
	}
	if s.live == nil {
		return out // all of it is new
	}
	doc, err := spec.Document()
	if err != nil {
		return without(err.Error())
	}
	im, err := l.docker.Image(ctx, d.Image)
	if err != nil && !engine.IsNotFound(err) {
		return fails("its image cannot be looked at", err)
	}

	p := planned(s, doc, im)
	all, ok := engine.Differences(s.live.Spec, doc, p.but)
	if !ok {
		return without("the specification of the service in Docker cannot be understood")
	}
	if err != nil && !p.but.Image {
		problem("the image " + d.Image + " is not on the node of the manager: whether its content is the one of now is not known")
	}
	if !atRest(s) {
		problem("the service is not at rest: a definition replaces its tasks in any case")
	}
	running := slices.ContainsFunc(s.tasks, wanted)
	out.ReplacesTasks = running && !p.kept
	if p.moved {
		all = append(all, engine.Difference{Field: imageField, Change: engine.DifferenceChanged, Tasks: true})
	}
	for _, one := range all {
		if one.Field == "Labels" && strings.HasPrefix(one.Name, control.OwnLabels) {
			continue
		}
		if one.Field == placeField && !one.Tasks {
			continue // the agent pins it to where it runs: that comes with the next version that replaces a task
		}
		out.Changes = append(out.Changes, l.worded(ctx, s, one, names, running))
	}
	return out
}

const (
	imageField = "TaskTemplate.ContainerSpec.Image"
	placeField = "TaskTemplate.Placement.Constraints"
)

// inRequest are the words of a request for the fields of Docker's specification.
var inRequest = map[string]string{
	imageField:                 "image",
	"Labels":                   "labels",
	"Mode.Replicated.Replicas": "replicas",
	"UpdateConfig.Order":       "update.order",
	"UpdateConfig.Monitor":     "update.monitorSeconds",
	"EndpointSpec.Ports":       "ports",
	"TaskTemplate.Networks":    "networks",
	placeField:                 "node",
	"TaskTemplate.Resources.Limits.MemoryBytes":          "memoryMb",
	"TaskTemplate.ContainerSpec.Command":                 "entrypoint",
	"TaskTemplate.ContainerSpec.Args":                    "command",
	"TaskTemplate.ContainerSpec.Env":                     "environment",
	"TaskTemplate.ContainerSpec.Labels":                  "containerLabels",
	"TaskTemplate.ContainerSpec.Dir":                     "workingDirectory",
	"TaskTemplate.ContainerSpec.User":                    "user",
	"TaskTemplate.ContainerSpec.Groups":                  "groups",
	"TaskTemplate.ContainerSpec.Init":                    "init",
	"TaskTemplate.ContainerSpec.Sysctls":                 "sysctls",
	"TaskTemplate.ContainerSpec.CapabilityAdd":           "capabilities",
	"TaskTemplate.ContainerSpec.StopGracePeriod":         "stopGraceSeconds",
	"TaskTemplate.ContainerSpec.Secrets":                 "secretFiles",
	"TaskTemplate.ContainerSpec.Mounts.volume":           "volumes",
	"TaskTemplate.ContainerSpec.Mounts.bind":             "binds",
	"TaskTemplate.ContainerSpec.DNSConfig.Nameservers":   "dns",
	"TaskTemplate.ContainerSpec.Healthcheck.Test":        "health.command",
	"TaskTemplate.ContainerSpec.Healthcheck.Interval":    "health.intervalSeconds",
	"TaskTemplate.ContainerSpec.Healthcheck.Timeout":     "health.timeoutSeconds",
	"TaskTemplate.ContainerSpec.Healthcheck.Retries":     "health.retries",
	"TaskTemplate.ContainerSpec.Healthcheck.StartPeriod": "health.startPeriodSeconds",
}

// worded says a difference in the words of a request. networks are the names of its networks by their IDs.
func (l *Loop) worded(ctx context.Context, s *situation, one engine.Difference, networks map[string]string, running bool) control.ServiceChange {
	c := control.ServiceChange{Field: inRequest[one.Field], Name: some(one.Name), Change: one.Change, ReplacesTasks: one.Tasks && running}
	switch c.Field {
	case "":
		c.Field = "docker." + one.Field
	case "environment":
		old, _ := secretNames(s.live.Labels)
		if slices.Contains(s.want.SecretNames, one.Name) || one.Change == engine.DifferenceRemoved && old[one.Name] {
			c.Field = "secrets"
		}
	case "binds":
		if slices.ContainsFunc(s.want.Definition.Directories, func(dir control.ServiceDirectory) bool { return dir.Path == one.Name }) {
			c.Field = "directories"
		}
	case "networks":
		name := networks[one.Name]
		if name == "" { // one that it has and the definition not
			if n, err := l.docker.Network(ctx, one.Name); err == nil {
				name = n.Name
			}
		}
		if name != "" {
			c.Name = &name
		}
	}
	return c
}
