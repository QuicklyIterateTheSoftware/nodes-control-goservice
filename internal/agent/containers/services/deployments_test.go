package services

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

// deployed are the specifications of qits-deployments, by the kind of the service. They are what docker 29.10.2 sent for `docker service create` and `docker service update`, run by the
// Driver.Apply of qits-deployments itself (commit c338377) against a Docker that only wrote down what it got. Of the kinds that end with -updated a second version was applied, with a
// variable more and another changed. NETWORK-<name> and SECRET-<name> stand for IDs, and 10.231.0.5 for the address of its DNS service.
func deployed(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile("testdata/qits-deployments.json")
	if err != nil {
		t.Fatal(err)
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatal(err)
	}
	return all
}

const (
	deploymentLabel = "qits.platform.deployments.deployment"
	resolverName    = "dev-qits-dns"
)

// secretOnes are the variables that qits-deployments knows to be secret.
var secretOnes = []string{"QITS_RESOURCE_DB_PASSWORD", "EXAMPLE_TOKEN"}

// runsIn starts a service as qits-deployments did, with the networks, the secrets and the DNS service that it needs, and gives its specification.
func (w *world) runsIn(raw json.RawMessage) engine.ServiceDocument {
	w.t.Helper()
	c, ctx := engine.New(w.d.Socket), w.t.Context()
	must := func(err error) {
		w.t.Helper()
		if err != nil {
			w.t.Fatal(err)
		}
	}
	w.d.Publish("registry.example.org/example:1", enginetest.Image{HealthCheck: true, Content: "one"})
	w.d.Publish("registry.example.org/example@sha256:2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae", enginetest.Image{HealthCheck: true, Content: "one"})
	text := string(raw)
	for _, name := range []string{"qits-net", "qits-private"} {
		_, err := c.CreateNetwork(ctx, engine.NetworkSpec{Name: name, Driver: "overlay", Attachable: true})
		must(err)
		n, err := c.Network(ctx, name)
		must(err)
		text = strings.ReplaceAll(text, "NETWORK-"+name, n.ID)
	}
	for _, name := range []string{"qits-tls-a1b-crt", "qits-tls-a1b-key"} {
		id, err := c.CreateSecret(ctx, name, nil, []byte("not-a-real-key"))
		must(err)
		text = strings.ReplaceAll(text, "SECRET-"+name, id)
	}
	private, err := c.Network(ctx, "qits-private")
	must(err)
	w.foreign(resolverName, nil, func(s *engine.ServiceSpec) { s.Networks = []engine.ServiceNetwork{{Target: private.ID}} })
	resolver, err := c.Service(ctx, resolverName)
	must(err)
	i := slices.IndexFunc(resolver.VirtualIPs, func(v engine.VirtualIP) bool { return v.NetworkID == private.ID })
	text = strings.ReplaceAll(text, "10.231.0.5", resolver.VirtualIPs[i].Addr.Addr().String())

	doc := engine.ServiceDocument(text)
	must(c.Pull(ctx, doc.Image(), nil, nil))
	_, _, err = c.CreateService(ctx, doc, nil)
	must(err)
	w.d.WaitService(doc.Name())
	return doc
}

// asked is the definition that says the same as a specification of qits-deployments, with the defaults of the control service where Docker's specification says nothing.
func (w *world) asked(doc engine.ServiceDocument) (d control.ServiceDefinition, secrets map[string]string) {
	w.t.Helper()
	var s specified
	var more struct {
		TaskTemplate struct {
			ContainerSpec struct {
				Healthcheck struct {
					Test                  []string
					Interval, StartPeriod time.Duration
					Retries               int
				}
				Secrets []struct {
					SecretName string
					File       struct {
						Name, UID, GID string
						Mode           uint32
					}
				}
			}
		}
		EndpointSpec struct {
			Ports []struct {
				TargetPort, PublishedPort int
				PublishMode, Protocol     string
			}
		}
	}
	for _, into := range []any{&s, &more} {
		if err := json.Unmarshal(doc, into); err != nil {
			w.t.Fatal(err)
		}
	}
	c, h := s.TaskTemplate.ContainerSpec, more.TaskTemplate.ContainerSpec.Healthcheck
	d = control.ServiceDefinition{Consumer: "qits-deployments", Swarm: enginetest.SwarmID, Name: doc.Name(), Replicas: 1, Image: c.Image, MemoryMb: s.TaskTemplate.Resources.Limits.MemoryBytes >> 20,
		Init: *c.Init, Environment: map[string]string{}, Labels: doc.Labels(), ContainerLabels: c.Labels, Sysctls: c.Sysctls, StopGraceSeconds: int(c.StopGracePeriod / time.Second), TimeoutSeconds: 180,
		Health:   &control.ServiceHealth{Command: h.Test[1], IntervalSeconds: int(h.Interval / time.Second), TimeoutSeconds: 30, Retries: h.Retries, StartPeriodSeconds: int(h.StartPeriod / time.Second)},
		Update:   control.ServiceUpdate{Order: s.UpdateConfig.Order, MonitorSeconds: int(s.UpdateConfig.Monitor / time.Second)},
		Volatile: control.ServiceVolatile{Environment: []string{"OTEL_RESOURCE_ATTRIBUTES", "QUARKUS_OTEL_RESOURCE_ATTRIBUTES"}, ContainerLabels: []string{deploymentLabel}}}
	secrets = map[string]string{}
	for _, e := range c.Env {
		name, value, _ := strings.Cut(e, "=")
		if slices.Contains(secretOnes, name) {
			secrets[name] = value
		} else {
			d.Environment[name] = value
		}
	}
	for _, one := range c.CapabilityAdd {
		d.Capabilities = append(d.Capabilities, strings.TrimPrefix(one, "CAP_"))
	}
	for _, m := range c.Mounts {
		if m.Type == "volume" {
			d.Volumes = append(d.Volumes, control.ServiceVolume{Name: m.Source, Path: m.Target, ReadOnly: m.ReadOnly})
		} else {
			d.Binds = append(d.Binds, control.ServiceBind{Source: m.Source, Path: m.Target, ReadOnly: m.ReadOnly})
		}
	}
	for _, f := range more.TaskTemplate.ContainerSpec.Secrets {
		d.SecretFiles = append(d.SecretFiles, control.ServiceSecretFile{Secret: f.SecretName, Path: f.File.Name, UID: f.File.UID, GID: f.File.GID, Mode: f.File.Mode, Existing: true})
	}
	for _, n := range s.TaskTemplate.Networks {
		network, err := engine.New(w.d.Socket).Network(w.t.Context(), n.Target)
		if err != nil {
			w.t.Fatal(err)
		}
		d.Networks = append(d.Networks, control.ServiceNetwork{Name: network.Name, Aliases: n.Aliases})
	}
	if len(c.DNSConfig.Nameservers) > 0 {
		d.DNS = &control.ServiceDNS{Resolver: &control.ServiceResolver{Service: resolverName, Network: "qits-private"}}
	}
	for _, p := range more.EndpointSpec.Ports {
		d.Ports = append(d.Ports, control.ServicePort{Target: p.TargetPort, Published: p.PublishedPort, Protocol: p.Protocol, Mode: p.PublishMode})
	}
	return d, secrets
}

// compares asks what a definition would change, and that nothing of it was changed.
func (w *world) compares(s control.WantedService) (out control.ServiceComparison) {
	w.t.Helper()
	w.unchanged("a comparison", func() { out = w.l.Compare(w.t.Context(), control.ServiceQuestion{ID: "q", Service: s}) })
	if out.Problem != nil {
		w.t.Fatalf("no comparison: %s", *out.Problem)
	}
	return out
}

// said is a comparison in a line: a change with ! is one that replaces the tasks.
func said(c control.ServiceComparison) string {
	var all []string
	for _, one := range c.Changes {
		line := one.Change + " " + one.Field
		if one.Name != nil {
			line += " " + *one.Name
		}
		if one.ReplacesTasks {
			line += "!"
		}
		all = append(all, line)
	}
	return strings.Join(all, ", ")
}

// onlyThePort says whether nothing is wrong with a definition but a port of the machine with start-first, which is told of each that has both and of no other.
func onlyThePort(d control.ServiceDefinition, problems []string) bool {
	if d.Update.Order == engine.StartFirst && slices.ContainsFunc(d.Ports, func(p control.ServicePort) bool { return p.Mode == "host" }) {
		return len(problems) == 1 && strings.Contains(problems[0], "start-first do not go together")
	}
	return len(problems) == 0
}

func ids(tasks []enginetest.Task) (out []string) {
	for _, t := range tasks {
		out = append(out, t.ID+" "+t.State+" "+t.Container)
	}
	return out
}

// takesOver has the loop take over a service of qits-deployments, whose tasks have to stay.
func (w *world) takesOver(application string) {
	w.t.Helper()
	w.ask(control.WantedService{ID: one, Generation: 1, Operation: control.OperationTakeover, Wanted: control.WantedRunning, Consumer: "qits-deployments", Application: application})
	w.gets(one, control.OutcomeHealthy, 1)
	w.settled(one)
}

// TestAServiceOfQitsDeploymentsKeepsItsTasks is the promise that lets qits-deployments hand its services over: nothing restarts, neither with the takeover nor with the definition after it.
func TestAServiceOfQitsDeploymentsKeepsItsTasks(t *testing.T) {
	for kind, raw := range deployed(t) {
		t.Run(kind, func(t *testing.T) {
			w := newWorld(t)
			doc := w.runsIn(raw)
			name := doc.Name()
			before := ids(w.d.Tasks(name))
			if len(before) != 1 {
				t.Fatalf("%q", before)
			}
			same := func(after string) {
				t.Helper()
				w.rests()
				if now := ids(w.d.Tasks(name)); !slices.Equal(now, before) || w.d.TasksStarted(name) != 1 {
					t.Fatalf("%s the tasks are %q, not %q", after, now, before)
				}
			}
			d, secrets := w.asked(doc)
			ask := control.WantedService{ID: one, Generation: 1, Operation: control.OperationDeploy, Wanted: control.WantedRunning, Consumer: d.Consumer, Name: name, Replicas: &d.Replicas, Definition: &d,
				SecretNames: slices.Sorted(maps.Keys(secrets)), Sealed: some("a box"), SealedFor: some("this node")}
			w.mu.Lock()
			w.secrets[one] = containers.ServiceSecrets{Secrets: containers.Secrets{Values: secrets}}
			w.mu.Unlock()

			// The one difference is no part of a task: docker leaves the watching of a rollback at its own 5 s.
			const unchanged = "changed docker.RollbackConfig.Monitor"
			compared := func(when, want string) {
				t.Helper()
				if c := w.compares(ask); !c.Found || c.ReplacesTasks || !onlyThePort(d, c.Problems) || !strings.HasSuffix(said(c), want) && said(c) != want {
					t.Errorf("%s: %q, replaces %v, problems %q", when, said(c), c.ReplacesTasks, c.Problems)
				}
			}
			// Without a Monitor in the document, one that is 5 s by default is added.
			want := unchanged
			if c := w.compares(ask); said(c) == "added docker.RollbackConfig.Monitor" {
				want = said(c)
			}
			compared("before the takeover", want)
			w.takesOver(doc.Labels()[labelApplication])
			same("after the takeover")
			compared("after the takeover", want)

			ask.Generation = 2
			w.ask(ask)
			if r := w.gets(one, control.OutcomeHealthy, 2); !r.Kept || r.HealthySince == nil {
				t.Errorf("%+v", r)
			}
			w.settled(one)
			same("after the same definition")
			if c := w.compares(ask); len(c.Changes) > 0 || c.ReplacesTasks {
				t.Errorf("it has the definition now: %q", said(c))
			}

			// The next deployment with the same content: other volatile values.
			w.next(one, control.OperationDeploy, func(_ *control.WantedService, d *control.ServiceDefinition) {
				d.Labels[deploymentLabel], d.ContainerLabels[deploymentLabel] = "another", "another"
				d.Environment["OTEL_RESOURCE_ATTRIBUTES"], d.Environment["QUARKUS_OTEL_RESOURCE_ATTRIBUTES"] = "service.version=3", "service.version=3"
			})
			if r := w.gets(one, control.OutcomeHealthy, 3); !r.Kept {
				t.Errorf("%+v", r)
			}
			same("after the next deployment of the same content")

			// The proof can fail: another value does replace them, and the comparison says so.
			w.settled(one)
			ask = w.want[one]
			w.change(one, func(s *control.WantedService, d *control.ServiceDefinition) {
				d.Health.TimeoutSeconds = 29
				ask = *s
				ask.Definition = d
				*s = w.want[one]
			})
			if c := w.compares(ask); !c.ReplacesTasks || !strings.Contains(said(c), "health.timeoutSeconds!") {
				t.Errorf("another timeout: %q, replaces %v", said(c), c.ReplacesTasks)
			}
			w.quiet("resource-password", "setting-token")
		})
	}
}
