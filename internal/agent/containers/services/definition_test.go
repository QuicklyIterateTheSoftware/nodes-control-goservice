package services

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

// specified is what the tests read of a service's document.
type specified struct {
	TaskTemplate struct {
		ContainerSpec struct {
			Image, Dir, User           string
			Command, Args, Env, Groups []string
			Labels, Sysctls            map[string]string
			CapabilityAdd              []string
			Init                       *bool
			StopGracePeriod            time.Duration
			Healthcheck                struct {
				Test     []string
				Interval time.Duration
			}
			DNSConfig struct{ Nameservers []string }
			Mounts    []struct {
				Type, Source, Target string
				ReadOnly             bool
			}
			Secrets []struct {
				SecretName string
				File       struct {
					Name, UID string
					Mode      uint32
				}
			}
		}
		Resources     struct{ Limits struct{ MemoryBytes int64 } }
		RestartPolicy struct{ Condition string }
		Networks      []struct {
			Target  string
			Aliases []string
		}
	}
	UpdateConfig, RollbackConfig struct {
		Parallelism          int
		FailureAction, Order string
		Monitor              time.Duration
	}
	EndpointSpec struct {
		Ports []struct {
			TargetPort, PublishedPort int
			PublishMode               string
		}
	}
}

func (w *world) spec(name string) (s specified) {
	w.t.Helper()
	if err := json.Unmarshal(w.service(name).Spec, &s); err != nil {
		w.t.Fatal(err)
	}
	return s
}

func constraints(s enginetest.Service) []string { return engine.ServiceDocument(s.Spec).Constraints() }

func TestTheWholeDefinition(t *testing.T) {
	w := newWorld(t)
	w.d.Publish("private:1", enginetest.Image{HealthCheck: true, Login: &enginetest.Login{Username: "somebody", Password: "hush-registry"}})
	w.secrets[one] = containers.ServiceSecrets{Secrets: containers.Secrets{Values: map[string]string{"TOKEN": "hush-token"}, Login: &containers.Login{Username: "somebody", Password: "hush-registry"}},
		Files: map[string]string{"tls-key": "hush-line-one\nhush-line-two\n"}}
	s := of(one, 1, "private:1")
	s.SecretNames = []string{"TOKEN"}
	box := "x"
	s.Sealed, s.SealedFor = &box, &box
	d := s.Definition
	d.Update.Order = "stop-first" // two tasks cannot have the same port of the machine
	d.MemoryMb, d.Entrypoint, d.Command, d.WorkingDirectory, d.User, d.Groups = 256, []string{"/run"}, []string{"serve"}, "/srv", "1000", []string{"5"}
	d.ContainerLabels, d.Capabilities, d.Sysctls = map[string]string{"a": "b"}, []string{"NET_ADMIN"}, map[string]string{"net.core.somaxconn": "1024"}
	d.Networks = []control.ServiceNetwork{{Name: "example-net", Aliases: []string{"example"}, Create: &control.ServiceNetworkCreate{Encrypted: true, Subnet: "10.231.0.0/20", Labels: map[string]string{"n": "1"}}}}
	d.Ports = []control.ServicePort{{Target: 80, Published: 8080, Protocol: "tcp", Mode: "host"}}
	d.Volumes = []control.ServiceVolume{{Name: "data", Path: "/data"}}
	d.Binds = []control.ServiceBind{{Source: dockerSocket, Path: dockerSocket, ReadOnly: true}}
	d.SecretFiles = []control.ServiceSecretFile{{Secret: "tls-key", Path: "tls.key", Mode: 0o440, UID: "0", GID: "0", Labels: map[string]string{"s": "1"}}}
	d.Health = &control.ServiceHealth{Command: "check", IntervalSeconds: 3, TimeoutSeconds: 2, Retries: 3}
	d.DNS = &control.ServiceDNS{Servers: []string{"192.0.2.1", "192.0.2.2"}}
	w.runs(s)

	got := w.spec("dev-one")
	c := got.TaskTemplate.ContainerSpec
	if c.Image != "private:1" || c.Dir != "/srv" || c.User != "1000" || !slices.Equal(c.Command, []string{"/run"}) || !slices.Equal(c.Args, []string{"serve"}) || c.Labels["a"] != "b" ||
		!slices.Equal(c.Env, []string{"LOG_LEVEL=info", "TOKEN=hush-token"}) || !slices.Equal(c.Groups, []string{"5", "998"}) || len(c.CapabilityAdd) != 1 || c.Sysctls["net.core.somaxconn"] != "1024" ||
		c.Init == nil || !*c.Init || c.StopGracePeriod != 10*time.Second || !slices.Equal(c.Healthcheck.Test, []string{"CMD-SHELL", "check"}) || c.Healthcheck.Interval != 3*time.Second ||
		!slices.Equal(c.DNSConfig.Nameservers, d.DNS.Servers) || len(c.Mounts) != 2 || c.Mounts[0].Source != "data" || c.Mounts[1].Type != "bind" || !c.Mounts[1].ReadOnly ||
		len(c.Secrets) != 1 || c.Secrets[0].File.Name != "tls.key" || c.Secrets[0].File.Mode != 0o440 {
		t.Errorf("%+v", c)
	}
	if got.TaskTemplate.Resources.Limits.MemoryBytes != 256<<20 || got.TaskTemplate.RestartPolicy.Condition != "any" || len(got.TaskTemplate.Networks) != 1 ||
		!slices.Equal(got.TaskTemplate.Networks[0].Aliases, []string{"example"}) || len(got.EndpointSpec.Ports) != 1 || got.EndpointSpec.Ports[0].PublishMode != "host" {
		t.Errorf("%+v", got)
	}
	if u, r := got.UpdateConfig, got.RollbackConfig; u.Parallelism != 1 || u.FailureAction != "rollback" || u.Order != "stop-first" || u.Monitor != 5*time.Second || r.Order != "stop-first" || r.Parallelism != 1 {
		t.Errorf("%+v %+v", u, r)
	}
	live := w.service("dev-one")
	if live.Labels[labelSecrets] != "TOKEN" || live.Login == nil || !slices.Equal(constraints(live), []string{"node.id==" + enginetest.LocalNode}) {
		t.Errorf("%v %v", live.Labels, constraints(live))
	}
	c2 := engine.New(w.d.Socket)
	n, err := c2.Network(t.Context(), "example-net")
	if err != nil || n.Driver != "overlay" || !n.Attachable || n.Labels["n"] != "1" || n.Labels[labelID] != containers.MadeID(enginetest.SwarmID, containers.MadeNetwork, "example-net") || len(n.Subnets()) != 1 {
		t.Errorf("%v %+v", err, n)
	}
	if _, encrypted := n.Options["encrypted"]; !encrypted {
		t.Errorf("%+v", n)
	}
	if data, ok := w.d.SecretData("tls-key"); !ok || string(data) != "hush-line-one\nhush-line-two\n" {
		t.Error("the secret")
	}
	doc, hash, err := w.l.InspectService(t.Context(), one)
	if err != nil || strings.Contains(string(doc), "hush") || !strings.Contains(string(doc), "TOKEN=***") || !strings.Contains(string(doc), "LOG_LEVEL=info") || text(w.report(one).InspectHash) != hash {
		t.Errorf("%v %s %s", err, hash, doc)
	}
	w.quiet("hush")

	// The same again, with nothing new, replaces nothing.
	w.next(one, control.OperationDeploy, nil)
	if r := w.gets(one, control.OutcomeHealthy, 2); !r.Kept || w.d.TasksStarted("dev-one") != 1 {
		t.Errorf("%+v", r)
	}
	w.settled(one)

	// A new secret, and the old one goes when nobody can want it any more.
	w.secrets[one].Files["tls-key-2"] = "hush-three"
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.SecretFiles[0].Secret = "tls-key-2" })
	w.gets(one, control.OutcomeHealthy, 3)
	w.later(sweepAge)
	w.until("the old secret is removed", func() bool { _, ok := w.d.SecretData("tls-key"); return !ok })
	w.settled(one)

	// The end: with a volume it is gone when its last task is.
	w.later(sweepAge)
	release := w.d.HoldEnd("dev-one")
	w.change(one, func(s *wanting, _ *definition) { s.Wanted = control.WantedEnded })
	w.until("the service is removed", func() bool { return !w.there("dev-one") })
	w.rests2()
	if w.applied() == w.revision {
		t.Error("it counts as gone, and a task has its volume")
	}
	w.stop()
	w.start()
	w.rests2()
	if w.applied() == w.revision {
		t.Error("it counts as gone after a restart of the agent, and a task has its volume")
	}
	release()
	w.carriedOut()
	w.until("the secret is removed", func() bool { _, ok := w.d.SecretData("tls-key-2"); return !ok })
	if _, err := c2.Network(t.Context(), "example-net"); err != nil {
		t.Errorf("the network is never removed: %v", err)
	}
	w.quiet("hush")
}

// A secret of somebody else, or that is still used, stays.
func TestSecretsThatStay(t *testing.T) {
	w := newWorld(t)
	c := engine.New(w.d.Socket)
	if _, err := c.CreateSecret(t.Context(), "copied", map[string]string{labelID: two}, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateSecret(t.Context(), "own", nil, []byte("x")); err != nil {
		t.Fatal(err)
	}
	id := func(name string) map[string]string {
		return map[string]string{labelID: containers.MadeID(enginetest.SwarmID, containers.MadeSecret, name)}
	}
	used, err := c.CreateSecret(t.Context(), "used", id("used"), []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateSecret(t.Context(), "wanted", id("wanted"), []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateSecret(t.Context(), "left", id("left"), []byte("x")); err != nil {
		t.Fatal(err)
	}
	w.foreign("other", nil, func(s *engine.ServiceSpec) {
		s.Secrets = []engine.ServiceSecret{{ID: used, Name: "used", File: "x", UID: "0", GID: "0"}}
	})
	s := of(one, 1, "app:1")
	s.Definition.SecretFiles = []control.ServiceSecretFile{{Secret: "wanted", Path: "x", UID: "0", GID: "0"}}
	s.Settled = true                                               // and there is none
	w.d.SetNode(enginetest.SwarmNode{ID: second, Role: "manager"}) // which may be the one that acts
	w.unchanged("a manager that does not act", func() { w.tell(); w.later(sweepAge) })
	if _, err := c.CreateSecret(t.Context(), "young", id("young"), []byte("x")); err != nil {
		t.Fatal(err)
	}
	w.ask(s)
	w.until("the one that nothing uses is removed", func() bool { _, ok := w.d.SecretData("left"); return !ok })
	w.rests()
	for _, name := range []string{"copied", "own", "used", "wanted", "young"} {
		if _, ok := w.d.SecretData(name); !ok {
			t.Errorf("the secret %s was removed", name)
		}
	}
}

func TestTheResolver(t *testing.T) {
	w := newWorld(t)
	s := of(two, 1, "app:1")
	s.Definition.Networks = []control.ServiceNetwork{{Name: "example-net", Create: &control.ServiceNetworkCreate{Subnet: "10.231.0.0/20"}}}
	s.Definition.DNS = &control.ServiceDNS{Resolver: &control.ServiceResolver{Service: "dev-dns", Network: "example-net"}}
	w.runs(s)
	dns := func() []string { return w.spec("dev-two").TaskTemplate.ContainerSpec.DNSConfig.Nameservers }
	if got := dns(); len(got) != 0 {
		t.Errorf("without a resolver: %v", got)
	}
	n, err := engine.New(w.d.Socket).Network(t.Context(), "example-net")
	if err != nil {
		t.Fatal(err)
	}
	w.foreign("dev-dns", nil, func(s *engine.ServiceSpec) { s.Networks = []engine.ServiceNetwork{{Target: n.ID}} })
	resolver, err := engine.New(w.d.Socket).Service(t.Context(), "dev-dns")
	if err != nil || len(resolver.VirtualIPs) != 1 {
		t.Fatalf("%v %v", err, resolver.VirtualIPs)
	}
	vip := resolver.VirtualIPs[0].Addr.Addr().String()
	set := func(servers ...string) { w.mu.Lock(); w.servers = servers; w.mu.Unlock() }
	next := func(want ...string) {
		t.Helper()
		w.next(two, control.OperationDeploy, nil)
		w.gets(two, control.OutcomeHealthy, w.want[two].Generation)
		w.settled(two)
		if got := dns(); !slices.Equal(got, want) {
			t.Errorf("%v, not %v", got, want)
		}
	}
	set("192.0.2.53", "10.231.0.9", vip, "192.0.2.54")
	next(vip, "192.0.2.53", "192.0.2.54")
	started := w.d.TasksStarted("dev-two")
	set("192.0.2.54", "192.0.2.53")
	next(vip, "192.0.2.53", "192.0.2.54") // the order of the others is no reason to replace tasks
	set()
	next(vip, "192.0.2.53", "192.0.2.54")
	set("192.0.2.53")
	w.d.RemoveService("dev-dns")
	next(vip, "192.0.2.53", "192.0.2.54")
	if n := w.d.TasksStarted("dev-two"); n != started {
		t.Errorf("%d tasks more", n-started)
	}
	// A new one cannot do without the machine's.
	w.foreign("dev-dns", nil, func(s *engine.ServiceSpec) { s.Networks = []engine.ServiceNetwork{{Target: n.ID}} })
	set()
	s = of(one, 1, "app:1")
	s.Definition.Networks, s.Definition.DNS = w.want[two].Definition.Networks, w.want[two].Definition.DNS
	w.ask(s)
	if r := w.gets(one, control.OutcomeFailed, 1); !strings.Contains(text(r.Problem), "DNS") {
		t.Errorf("%+v", r)
	}
}

func TestPlace(t *testing.T) {
	const third = "zthirdnode000000000000000"
	nodes := []control.ReportedSwarmNode{{ID: enginetest.LocalNode, Hostname: "here"}, {ID: second, Hostname: "there"}, {ID: third, Hostname: "else"}}
	live := func(constraint string, on ...string) func(*situation) {
		return func(s *situation) {
			spec := engine.ServiceSpec{Name: "x", Image: "x"}
			if constraint != "" {
				spec.Constraints = []string{constraint}
			}
			doc, _ := spec.Document()
			s.live = &engine.Service{Spec: doc}
			for _, n := range on {
				s.tasks = append(s.tasks, engine.Task{NodeID: n, DesiredState: "running", State: "running"})
			}
		}
	}
	for name, c := range map[string]struct {
		do   func(*situation)
		want string
	}{
		"nowhere yet":              {func(*situation) {}, enginetest.LocalNode},
		"where the data is":        {func(s *situation) { s.want.DataNodes = []string{second} }, second},
		"as asked":                 {func(s *situation) { s.want.DataNodes, s.want.Definition.Node = []string{second, third}, third }, third},
		"on several":               {func(s *situation) { s.want.DataNodes = []string{second, third} }, ""},
		"data on one that is gone": {func(s *situation) { s.want.DataNodes = []string{second, "zgone"} }, second},
		"pinned by its id":         {func(s *situation) { live("node.id == "+second, third)(s); s.want.Definition.Node = third }, second},
		"pinned by its name":       {live("node.hostname==there"), second},
		"pinned to one that left":  {func(s *situation) { live("node.id==zgone")(s); s.want.DataNodes = []string{third} }, third},
		"where it runs":            {func(s *situation) { live("", second)(s); s.want.DataNodes = []string{second, third} }, second},
		"on two":                   {func(s *situation) { live("", second, third)(s); s.want.DataNodes = []string{third} }, third},
		"where it was":             {func(s *situation) { s.note.Node = third; s.want.DataNodes = []string{second, third} }, third},
	} {
		w := of(one, 1, "app:1")
		w.Definition.Volumes = []control.ServiceVolume{{Name: "data", Path: "/data"}}
		s := &situation{want: &w, facts: facts{node: enginetest.LocalNode, nodes: nodes}}
		c.do(s)
		if got, why := place(s); got != c.want || (why == "") == (c.want == "") {
			t.Errorf("%s: %q %s", name, got, why)
		}
		w.Definition.Volumes = nil
		if got, why := place(s); got != "" || why != "" {
			t.Errorf("%s, without data: %q %s", name, got, why)
		}
	}
}

// What a program that fails writes down leaves the machine without secrets.
func TestEvidenceHasNoSecret(t *testing.T) {
	w := newWorld(t)
	w.secrets[one] = containers.ServiceSecrets{Secrets: containers.Secrets{Values: map[string]string{"TOKEN": "hush-one"}}}
	s := of(one, 1, "app:1")
	s.SecretNames = []string{"TOKEN"}
	box := "x"
	s.Sealed, s.SealedFor = &box, &box
	w.runs(s)
	w.mu.Lock()
	w.secrets[one] = containers.ServiceSecrets{Secrets: containers.Secrets{Values: map[string]string{"TOKEN": "hush-two"}}}
	w.mu.Unlock()
	w.later(time.Minute) // the old task has run for long
	w.d.Break("app:2", slices.Concat(slices.Repeat([]string{strings.Repeat("a long line of the log ", 5)}, 300), []string{"with hush-one", "and with hush-two", "password: qwertz-uiop", "the last line"})...)
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
	r := w.gets(one, control.OutcomeRolledBack, 2)
	log := text(r.FailedTasks[0].Log)
	if !strings.HasSuffix(log, "with ***\nand with ***\npassword: ***\nthe last line") || len(log) > control.MaxTaskLog || len(log) < control.MaxTaskLog/2 {
		t.Errorf("%d: %s", len(log), log[max(0, len(log)-200):])
	}
	w.quiet("hush-", "qwertz-uiop")
}

func TestTheDocument(t *testing.T) {
	raw := func(labels, previous string, version int) *engine.Service {
		env := `["TOKEN=hush-now","PLAIN=visible"]`
		return &engine.Service{Raw: json.RawMessage(fmt.Sprintf(`{"ID":"abc","Version":{"Index":%d},"UpdatedAt":"%d","Spec":{"Name":"x","Labels":%s,"TaskTemplate":{"ContainerSpec":{"Args":["--t=hush-now"],"Env":%s}}},
"PreviousSpec":{"Labels":%s,"TaskTemplate":{"ContainerSpec":{"Env":["OLD=hush-then","PLAIN=before"]}}},"UpdateStatus":{"Message":"hush-then"}}`, version, version, labels, env, previous))}
	}
	read := func(s *engine.Service, w *control.WantedService) (string, string) {
		t.Helper()
		out, hash, err := document(s, w, nil)
		if err != nil {
			t.Fatal(err)
		}
		return string(out), hash
	}
	out, hash := read(raw(`{"qits.nodes.secrets":"TOKEN"}`, `{"qits.nodes.secrets":"OLD"}`, 1), nil)
	if strings.Contains(out, "hush") || !strings.Contains(out, "PLAIN=visible") || !strings.Contains(out, "PLAIN=before") || !strings.Contains(out, "--t=***") {
		t.Error(out)
	}
	if _, again := read(raw(`{"qits.nodes.secrets":"TOKEN"}`, `{"qits.nodes.secrets":"OLD"}`, 2), nil); again != hash {
		t.Error("the version alone changes the hash")
	}
	out, _ = read(raw(`{"qits.nodes.secrets":""}`, `{}`, 1), nil)
	if !strings.Contains(out, "TOKEN=hush-now") || !strings.Contains(out, "PLAIN=visible") || !strings.Contains(out, "OLD=***") || !strings.Contains(out, "PLAIN=***") {
		t.Errorf("an empty label, and none before: %s", out)
	}
	if out, _ = read(raw(`{"qits.nodes.secrets":""}`, `{"qits.nodes.secrets":""}`, 1), &wanting{SecretNames: []string{"TOKEN"}}); strings.Contains(out, "hush-now") {
		t.Errorf("the definition names it: %s", out)
	}
	large := &engine.Service{Raw: json.RawMessage(`{"ID":"abc","Spec":{"Labels":{"a":"` + strings.Repeat("x", control.MaxServiceInspect) + `"}}}`)}
	if out, _ = read(large, nil); len(out) > control.MaxServiceInspect || !strings.Contains(out, "abc") {
		t.Errorf("%d bytes", len(out))
	}
}

func TestServers(t *testing.T) {
	dir := t.TempDir()
	first, behind := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	write := func(path, text string) {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := servers(first, behind)
	if got := read(); len(got) != 0 {
		t.Error(got)
	}
	write(first, "# a comment\nnameserver 127.0.0.53\nsearch example.org\n")
	write(behind, "nameserver 192.0.2.1\nnameserver fe80::1%eth0\nnameserver 2001:db8::1\nnameserver 192.0.2.1\nnameserver\nnameserver x\n")
	if got := read(); !reflect.DeepEqual(got, []string{"192.0.2.1", "2001:db8::1"}) {
		t.Error(got)
	}
	write(first, "nameserver 127.0.0.1\nnameserver 192.0.2.9")
	if got := read(); !reflect.DeepEqual(got, []string{"192.0.2.9"}) {
		t.Error(got)
	}
}
