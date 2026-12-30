package engine_test

import (
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

// cluster is a manager with the images app:1 and app:2, which have a health check, and the network net.
func cluster(t *testing.T) (*enginetest.Engine, *engine.Client, string) {
	t.Helper()
	d, c := setup(t)
	d.SetSwarm("manager")
	d.Load("app:2", enginetest.Image{HealthCheck: true})
	net, err := c.CreateNetwork(t.Context(), engine.NetworkSpec{Name: "net", Driver: "overlay", Attachable: true, Encrypted: true, Subnet: "10.231.0.0/20", Labels: map[string]string{"a": "b"}})
	if err != nil {
		t.Fatal(err)
	}
	return d, c, net
}

func spec(net string) engine.ServiceSpec {
	update := &engine.UpdateConfig{Parallelism: 1, Order: engine.StartFirst, Monitor: time.Second, FailureAction: engine.OnFailureRollback}
	return engine.ServiceSpec{Name: "web", Image: "app:1", Labels: map[string]string{"own": "1"}, ContainerLabels: map[string]string{"c": "1"}, Env: []string{"V=1", "KEY=hush-hush"}, Replicas: 2,
		Networks: []engine.ServiceNetwork{{Target: net, Aliases: []string{"w"}}}, Mounts: []engine.ServiceMount{{Type: "volume", Source: "data", Target: "/data"}}, Update: update, Rollback: update, Memory: 64 * mib}
}

func deploy(t *testing.T, d *enginetest.Engine, c *engine.Client, s engine.ServiceSpec) engine.Service {
	t.Helper()
	doc, err := s.Document()
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := c.CreateService(t.Context(), doc, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.WaitService(s.Name)
	return service(t, c, id)
}

func service(t *testing.T, c *engine.Client, name string) engine.Service {
	t.Helper()
	s, err := c.Service(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func update(t *testing.T, c *engine.Client, s engine.Service, doc engine.ServiceDocument, err error) {
	t.Helper()
	if err == nil {
		_, err = c.UpdateService(t.Context(), s.ID, s.Version, doc, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func document(t *testing.T, s engine.ServiceSpec) engine.ServiceDocument {
	t.Helper()
	doc, err := s.Document()
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

func state(s engine.Service) string {
	if s.Update == nil {
		return ""
	}
	return s.Update.State
}

func running(d *enginetest.Engine, service string) (ids []string) {
	for _, t := range d.Tasks(service) {
		if t.State == engine.TaskRunning && t.Desired == "running" {
			ids = append(ids, t.ID)
		}
	}
	return ids
}

func TestInfoOfASwarm(t *testing.T) {
	d, c := setup(t)
	if i, err := c.Info(t.Context()); err != nil || i.Swarm.NodeID != "" || i.Swarm.Cluster.ID != "" {
		t.Errorf("%+v %v", i.Swarm, err)
	}
	for _, role := range []string{"none", "worker"} {
		d.SetSwarm(role)
		_, err := c.Services(t.Context())
		check(t, role, err, engine.IsNoSwarm)
	}
	d.SetSwarm("manager")
	d.SetNode(enginetest.SwarmNode{ID: "w2", Hostname: "worker"})
	if i, err := c.Info(t.Context()); err != nil || i.Swarm.NodeID != enginetest.LocalNode || i.Swarm.Managers != 1 || i.Swarm.Cluster.ID != enginetest.SwarmID {
		t.Errorf("%+v %v", i.Swarm, err)
	}
	nodes, err := c.SwarmNodes(t.Context())
	if err != nil || len(nodes) != 2 || nodes[0] != (engine.SwarmNode{ID: enginetest.LocalNode, Hostname: "node", Role: "manager", State: "ready", Availability: "active", UpdatedAt: nodes[0].UpdatedAt}) || nodes[0].UpdatedAt.IsZero() || nodes[1].Role != "worker" {
		t.Errorf("%+v %v", nodes, err)
	}
	d.SetSwarmAway(true)
	_, err = c.Tasks(t.Context())
	check(t, "no leader", err, engine.IsNoSwarm)
	if i, err := c.Info(t.Context()); err != nil || !i.Swarm.ControlAvailable || i.Swarm.Cluster.ID != "" || i.Swarm.Error == "" {
		t.Errorf("%+v %v", i.Swarm, err)
	}
}

func TestLifeOfAService(t *testing.T) {
	d, c, net := cluster(t)
	ctx := t.Context()
	s := deploy(t, d, c, spec(net))
	if s.Name != "web" || s.Image != "app:1" || s.Replicas != 2 || !s.Replicated || s.Update != nil || s.PreviousSpec != nil || s.Labels["own"] != "1" || s.CreatedAt.IsZero() ||
		len(s.VirtualIPs) != 1 || s.VirtualIPs[0].NetworkID != net || s.VirtualIPs[0].Addr.String() != "10.231.0.2/20" {
		t.Errorf("%s", s.Raw)
	}
	if n, err := c.Network(ctx, "net"); err != nil || n.Scope != "swarm" || !n.Attachable || n.Driver != "overlay" {
		t.Errorf("%+v %v", n, err)
	}
	if list, err := c.Services(ctx, "own"); err != nil || len(list) != 1 || list[0].ID != s.ID {
		t.Errorf("%v %v", list, err)
	}
	if list, err := c.Services(ctx, "own=2"); err != nil || len(list) != 0 {
		t.Errorf("%v %v", list, err)
	}
	if !engine.SameTasks(s.Spec, document(t, spec(net)), engine.Ignoring{}) {
		t.Errorf("Docker's document is another one: %s", string(s.Spec))
	}

	// The tasks are containers here.
	tasks, err := c.Tasks(ctx, s.ID)
	if err != nil || len(tasks) != 2 {
		t.Fatalf("%v %v", tasks, err)
	}
	one := tasks[0]
	if one.State != engine.TaskRunning || one.DesiredState != "running" || one.NodeID != enginetest.LocalNode || one.Image != "app:1" || one.Labels["c"] != "1" || one.Labels["own"] != "" || one.ExitCode != nil || one.At.IsZero() || one.Slot == tasks[1].Slot {
		t.Errorf("%+v", one)
	}
	found, err := c.Containers(ctx, engine.LabelTaskID+"="+one.ID)
	if err != nil || len(found) != 1 || found[0].ID != one.ContainerID || found[0].Labels["c"] != "1" || found[0].Labels["own"] != "" {
		t.Fatalf("%+v %v", found, err)
	}
	if i := inspect(t, c, one.ContainerID); i.State.Health != "healthy" || i.State.ExitCode != 0 || i.State.OOMKilled {
		t.Errorf("%+v", i.State)
	}
	d.LogTask(one.ID, "stdout", "a", "bb", "ccc")
	if l, err := c.TaskLogs(ctx, one.ID, 2, 100); err != nil || len(l.Lines) != 2 || l.Lines[0].Text != "bb" {
		t.Errorf("%+v %v", l, err)
	}
	if l, err := c.TaskLogs(ctx, one.ID, 3, 5); err != nil || len(l.Lines) != 1 || l.Lines[0].Text != "ccc" {
		t.Errorf("%+v %v", l, err)
	}

	// A task that ends gets another one in its place.
	d.ExitTask(one.ID, 3)
	d.WaitService("web")
	tasks, _ = c.Tasks(ctx, s.ID)
	i := slices.IndexFunc(tasks, func(x engine.Task) bool { return x.ID == one.ID })
	if i < 0 || tasks[i].State != engine.TaskFailed || tasks[i].ExitCode == nil || *tasks[i].ExitCode != 3 || !strings.Contains(tasks[i].Err, "(3)") || len(tasks) != 3 || !tasks[i].Ended() {
		t.Errorf("%+v", tasks)
	}

	check(t, "a name is no ID", c.RemoveService(ctx, "web"), func(error) bool { return true })
	if err := c.RemoveService(ctx, s.ID); err != nil {
		t.Error(err)
	}
	check(t, "removed again", c.RemoveService(ctx, s.ID), engine.IsNotFound)
	_, err = c.Service(ctx, "web")
	check(t, "gone", err, engine.IsNotFound)
	_, err = c.Tasks(ctx, s.ID)
	check(t, "the tasks of none", err, engine.IsNotFound)
	if left, _ := c.Containers(ctx, engine.LabelTaskID); len(left) != 0 {
		t.Errorf("%+v", left)
	}
}

func TestUpdatesThatRestartNothing(t *testing.T) {
	d, c, net := cluster(t)
	s := deploy(t, d, c, spec(net))
	before := running(d, "web")
	labels := s.Labels
	labels["more"] = "x"
	doc, err := s.Spec.WithLabels(labels)
	update(t, c, s, doc, err)
	_, err = c.UpdateService(t.Context(), s.ID, s.Version, doc, nil)
	check(t, "the old version", err, engine.IsOutOfSequence)
	d.WaitService("web")
	s = service(t, c, "web")
	if s.Labels["more"] != "x" || s.Update != nil || s.PreviousLabels["own"] != "1" || s.PreviousLabels["more"] != "" || d.TasksStarted("web") != 2 {
		t.Errorf("%d tasks; %s", d.TasksStarted("web"), s.Raw)
	}
	doc, err = s.Spec.WithReplicas(3)
	update(t, c, s, doc, err)
	d.WaitService("web")
	now := running(d, "web")
	if s = service(t, c, "web"); s.Update != nil || d.TasksStarted("web") != 3 || !slices.Contains(now, before[0]) || !slices.Contains(now, before[1]) {
		t.Errorf("%v, then %v", before, now)
	}
	doc, err = s.Spec.WithReplicas(0)
	update(t, c, s, doc, err)
	d.WaitService("web")
	if s = service(t, c, "web"); s.Replicas != 0 || d.TasksStarted("web") != 3 || len(running(d, "web")) != 0 {
		t.Errorf("%s", s.Raw)
	}
}

func TestUpdateThatReplacesTasks(t *testing.T) {
	for _, order := range []string{engine.StartFirst, engine.StopFirst} {
		t.Run(order, func(t *testing.T) {
			d, c, net := cluster(t)
			v := spec(net)
			v.Update.Order = order
			s := deploy(t, d, c, v)
			release := d.HoldTasks("web")
			v.Image = "app:2"
			update(t, c, s, document(t, v), nil)
			eventually(t, "updating", func() bool { return state(service(t, c, "web")) == engine.UpdateUpdating && d.TasksStarted("web") == 3 })
			want := map[string]int{engine.StartFirst: 2, engine.StopFirst: 1}[order]
			if got := running(d, "web"); len(got) != want {
				t.Errorf("%d old tasks run, not %d", len(got), want)
			}
			release()
			d.WaitService("web")
			s = service(t, c, "web")
			if state(s) != engine.UpdateCompleted || s.Image != "app:2" || d.TasksStarted("web") != 4 || s.Update.CompletedAt.IsZero() || s.Update.StartedAt.IsZero() {
				t.Errorf("%d tasks; %s", d.TasksStarted("web"), s.Raw)
			}
			doc, err := s.Spec.WithForceUpdate(s.Spec.ForceUpdate() + 1)
			update(t, c, s, doc, err)
			d.WaitService("web")
			if d.TasksStarted("web") != 6 || state(service(t, c, "web")) != engine.UpdateCompleted {
				t.Errorf("%d tasks after the restart", d.TasksStarted("web"))
			}
		})
	}
}

// What a test sets up while a rollback is held is for the first new task of the old version too: that one does not go on by itself.
func TestAHeldRollback(t *testing.T) {
	d, c, net := cluster(t)
	v := spec(net)
	v.Update.Order = engine.StopFirst
	s := deploy(t, d, c, v)
	d.Break("V=2")
	release := d.HoldRollback("web")
	v.Env = []string{"V=2", "KEY=hush-hush"}
	update(t, c, s, document(t, v), nil)
	eventually(t, "rolling back", func() bool {
		return state(service(t, c, "web")) == engine.UpdateRollbackStarted && d.TasksStarted("web") == 4
	})
	time.Sleep(50 * time.Millisecond)
	if last := d.Tasks("web")[3]; last.State != "new" {
		t.Errorf("%+v", last)
	}
	release()
	d.WaitService("web")
}

func TestRollback(t *testing.T) {
	d, c, net := cluster(t)
	v := spec(net)
	s := deploy(t, d, c, v)
	old := running(d, "web")
	d.Break("V=2", "it is broken")
	hold := d.HoldRollback("web")
	v.Labels, v.Env = map[string]string{"own": "2"}, []string{"V=2", "KEY=hush-hush"}
	update(t, c, s, document(t, v), nil)
	eventually(t, "rolling back", func() bool { return state(service(t, c, "web")) == engine.UpdateRollbackStarted })
	if s = service(t, c, "web"); s.Labels["own"] != "1" || s.PreviousSpec != nil || !s.Update.CompletedAt.IsZero() || !strings.Contains(s.Update.Message, "termination of task ") {
		t.Errorf("%s", s.Raw)
	}
	hold()
	d.WaitService("web")
	s = service(t, c, "web")
	if state(s) != engine.UpdateRollbackCompleted || s.Update.CompletedAt.IsZero() || !engine.SameTasks(s.Spec, document(t, spec(net)), engine.Ignoring{}) {
		t.Errorf("%s", s.Raw)
	}
	// Start-first: the second slot was never touched, and the first one's old task ran on.
	if now := running(d, "web"); !slices.Equal(now, old) || d.TasksStarted("web") != 3 {
		t.Errorf("%v, not %v; %d tasks", now, old, d.TasksStarted("web"))
	}
	tasks, err := c.Tasks(t.Context(), s.ID)
	i := slices.IndexFunc(tasks, func(x engine.Task) bool { return x.State == engine.TaskFailed })
	if err != nil || i < 0 || !strings.Contains(tasks[i].Err, "unhealthy container") || !strings.Contains(string(tasks[i].Spec), "V=2") {
		t.Fatalf("%+v %v", tasks, err)
	}
	if l, err := c.TaskLogs(t.Context(), tasks[i].ID, 100, 6<<10); err != nil || len(l.Lines) != 1 || l.Lines[0].Text != "it is broken" || l.Lines[0].Stream != "stderr" {
		t.Errorf("%+v %v", l, err)
	}

	// An image that is not there fails too, before there is a container.
	v.Image = "nowhere:1"
	update(t, c, s, document(t, v), nil)
	eventually(t, "the second rollback", func() bool { return state(service(t, c, "web")) == engine.UpdateRollbackCompleted })
	if last := slices.MaxFunc(d.Tasks("web"), func(a, b enginetest.Task) int { return strings.Compare(a.State, b.State) }); last.Err == "" && last.State == "rejected" {
		t.Errorf("%+v", last)
	}

	// A new service has nothing to go back to.
	d.Break("app:2")
	bad := spec(net)
	bad.Name, bad.Image = "bad", "app:2"
	if _, _, err := c.CreateService(t.Context(), document(t, bad), nil); err != nil {
		t.Fatal(err)
	}
	eventually(t, "it tries again and again", func() bool { return d.TasksStarted("bad") > 14 })
	if s := service(t, c, "bad"); s.Update != nil {
		t.Errorf("%s", s.Raw)
	}
	if n := len(d.Tasks("bad")); n > 10 {
		t.Errorf("%d tasks are kept of 2 slots", n)
	}
	d.Mend("app:2")
	d.WaitService("bad")
}

func TestPausedUpdateAndMonitor(t *testing.T) {
	d, c, net := cluster(t)
	v := spec(net)
	v.Update.FailureAction = engine.OnFailurePause
	s := deploy(t, d, c, v)
	d.Break("V=2")
	v.Env = []string{"V=2"}
	update(t, c, s, document(t, v), nil)
	eventually(t, "paused", func() bool { return state(service(t, c, "web")) == engine.UpdatePaused })

	v.Env, v.Update.FailureAction = []string{"V=3"}, engine.OnFailureRollback
	release := d.HoldMonitor("web")
	s = service(t, c, "web")
	update(t, c, s, document(t, v), nil)
	eventually(t, "both run", func() bool {
		n := 0
		for _, x := range d.Tasks("web") {
			if x.State == "running" && x.Desired == "running" && slices.Contains(x.Env, "V=3") {
				n++
			}
		}
		return n == 2
	})
	if got := state(service(t, c, "web")); got != engine.UpdateUpdating {
		t.Errorf("while it is watched: %s", got)
	}
	release()
	d.WaitService("web")
	if got := state(service(t, c, "web")); got != engine.UpdateCompleted {
		t.Error(got)
	}
}

func TestServiceRefusals(t *testing.T) {
	d, c, net := cluster(t)
	ctx := t.Context()
	first := spec(net)
	first.Ports = []engine.Port{{Target: 80, Published: 8080}}
	s := deploy(t, d, c, first)
	if len(s.Ports) != 1 || s.Ports[0] != (engine.Port{Target: 80, Published: 8080, Protocol: "tcp", Mode: "ingress"}) || len(s.VirtualIPs) != 2 {
		t.Errorf("%s", s.Raw)
	}
	status := func(want int) func(error) bool {
		return func(err error) bool {
			e, ok := err.(*engine.Error)
			return ok && e.Status == want && !strings.Contains(err.Error(), "hush-hush")
		}
	}
	other := func(change func(*engine.ServiceSpec)) engine.ServiceDocument {
		v := spec(net)
		v.Name = "other"
		change(&v)
		return document(t, v)
	}
	bridge, err := c.CreateNetwork(ctx, engine.NetworkSpec{Name: "bridge-net"})
	if err != nil {
		t.Fatal(err)
	}
	for name, x := range map[string]struct {
		doc engine.ServiceDocument
		is  func(error) bool
	}{
		"the name is taken":     {other(func(v *engine.ServiceSpec) { v.Name = "web" }), engine.IsConflict},
		"an unknown network":    {other(func(v *engine.ServiceSpec) { v.Networks[0].Target = "nope" }), engine.IsMissingReference},
		"a local network":       {other(func(v *engine.ServiceSpec) { v.Networks[0].Target = bridge }), status(403)},
		"an unknown secret":     {other(func(v *engine.ServiceSpec) { v.Secrets = []engine.ServiceSecret{{ID: "x", Name: "y", File: "f"}} }), engine.IsMissingReference},
		"a port that is taken":  {other(func(v *engine.ServiceSpec) { v.Ports = []engine.Port{{Target: 1, Published: 8080, Mode: "host"}} }), status(400)},
		"a dot in the name":     {other(func(v *engine.ServiceSpec) { v.Name = "a.b" }), status(400)},
		"too little memory":     {other(func(v *engine.ServiceSpec) { v.Memory = mib }), status(400)},
		"two mounts at a place": {other(func(v *engine.ServiceSpec) { v.Mounts = append(v.Mounts, v.Mounts[0]) }), status(400)},
		"a field that is wrong": {engine.ServiceDocument(`{"Name":"other","Imge":"x"}`), status(400)},
	} {
		_, _, err := c.CreateService(ctx, x.doc, nil)
		check(t, name, err, x.is)
	}
	renamed := first
	renamed.Name = "web2"
	_, err = c.UpdateService(ctx, s.ID, s.Version, document(t, renamed), nil)
	check(t, "another name", err, status(501))
	if d.TasksStarted("other") != 0 {
		t.Error("something was started")
	}

	// What Docker says may repeat what it was sent.
	d.Fail("POST", "/services/create", 400, "bad KEY=hush-hush and pass-word")
	_, _, err = c.CreateService(ctx, other(func(*engine.ServiceSpec) {}), &engine.Login{Username: "u", Password: "pass-word"})
	if err == nil || strings.Contains(err.Error(), "hush-hush") || strings.Contains(err.Error(), "pass-word") {
		t.Error(err)
	}
}

func TestSecrets(t *testing.T) {
	d, c, net := cluster(t)
	ctx := t.Context()
	id, err := c.CreateSecret(ctx, "key-1", map[string]string{"own": "1"}, []byte("hush-hush"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateSecret(ctx, "key-10", nil, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if data, ok := d.SecretData("key-1"); !ok || string(data) != "hush-hush" {
		t.Errorf("%q", data)
	}
	if s, ok, err := c.Secret(ctx, "key-1"); err != nil || !ok || s.ID != id || s.Labels["own"] != "1" {
		t.Errorf("%+v %v %v", s, ok, err)
	}
	if _, ok, err := c.Secret(ctx, "key"); ok || err != nil {
		t.Errorf("the beginning of a name was taken: %v", err)
	}
	if list, err := c.Secrets(ctx, "own"); err != nil || len(list) != 1 {
		t.Errorf("%+v %v", list, err)
	}
	_, err = c.CreateSecret(ctx, "key-1", nil, []byte("x"))
	check(t, "twice", err, engine.IsConflict)
	encoded := base64.StdEncoding.EncodeToString([]byte("hush-hush"))
	d.Fail("POST", "/secrets/create", 400, "bad hush-hush "+encoded)
	if _, err = c.CreateSecret(ctx, "key-2", nil, []byte("hush-hush")); err == nil || strings.Contains(err.Error(), "hush") || strings.Contains(err.Error(), encoded) {
		t.Error(err)
	}
	v := spec(net)
	v.Secrets = []engine.ServiceSecret{{ID: id, Name: "key-1", File: "tls.key", UID: "0", GID: "0", Mode: 0o440}}
	s := deploy(t, d, c, v)
	check(t, "in use", c.RemoveSecret(ctx, id), engine.IsInUse)
	if err := c.RemoveService(ctx, s.ID); err != nil {
		t.Error(err)
	}
	if err := c.RemoveSecret(ctx, id); err != nil {
		t.Error(err)
	}
	check(t, "removed again", c.RemoveSecret(ctx, id), engine.IsNotFound)
}

func TestOtherNodes(t *testing.T) {
	d, c, net := cluster(t)
	d.SetNode(enginetest.SwarmNode{ID: "w2", Hostname: "worker"})
	v := spec(net)
	s := deploy(t, d, c, v)
	seen := map[string]enginetest.Task{}
	for _, x := range d.Tasks("web") {
		seen[x.Node] = x
	}
	if len(seen) != 2 {
		t.Fatalf("%+v", seen)
	}
	if here, err := c.Containers(t.Context(), engine.LabelTaskID); err != nil || len(here) != 1 || here[0].ID != seen[enginetest.LocalNode].Container {
		t.Errorf("%+v %v", here, err)
	}
	d.LogTask(seen["w2"].ID, "stdout", "from afar")
	if l, err := c.TaskLogs(t.Context(), seen["w2"].ID, 5, 100); err != nil || len(l.Lines) != 1 {
		t.Errorf("%+v %v", l, err)
	}
	// Bound to a node, both have to be there. The one that is there already stays.
	started := d.TasksStarted("web")
	v.Constraints = []string{"node.id==" + enginetest.LocalNode}
	update(t, c, s, document(t, v), nil)
	d.WaitService("web")
	if d.TasksStarted("web") != started+1 {
		t.Errorf("%d tasks more", d.TasksStarted("web")-started)
	}
	d.SetNode(enginetest.SwarmNode{ID: enginetest.LocalNode, Hostname: "node", Role: "manager", Availability: "drain"})
	eventually(t, "no place", func() bool {
		tasks := d.Tasks("web")
		last := tasks[len(tasks)-1]
		return last.State == "pending" && strings.HasPrefix(last.Err, "no suitable node (")
	})
}

func TestSwarmGoesAndComesBack(t *testing.T) {
	d, c, net := cluster(t)
	s := deploy(t, d, c, spec(net))
	release := d.HoldSwarm()
	v := spec(net)
	v.Image = "app:2"
	update(t, c, s, document(t, v), nil)
	if s = service(t, c, "web"); s.Update != nil || s.Image != "app:2" || d.TasksStarted("web") != 2 {
		t.Errorf("before Swarm begins: %s", s.Raw)
	}
	d.SetSwarmAway(true)
	release()
	_, err := c.Service(t.Context(), "web")
	check(t, "away", err, engine.IsNoSwarm)
	d.SetSwarmAway(false)
	d.WaitService("web")
	if s = service(t, c, "web"); state(s) != engine.UpdateCompleted {
		t.Errorf("%s", s.Raw)
	}
	d.RemoveService("web")
	_, err = c.Service(t.Context(), "web")
	check(t, "removed by hand", err, engine.IsNotFound)
	deploy(t, d, c, spec(net))
	d.Reboot()
	eventually(t, "they run after the reboot", func() bool { return len(running(d, "web")) == 2 })
}

func TestLoginOfAService(t *testing.T) {
	d, c, net := cluster(t)
	login := &enginetest.Login{Username: "u", Password: "pass-word"}
	d.Publish("registry.example.org/x:1", enginetest.Image{Login: login})
	v := spec(net)
	v.Image = "registry.example.org/x:1"
	if _, _, err := c.CreateService(t.Context(), document(t, v), &engine.Login{Username: "u", Password: "pass-word"}); err != nil {
		t.Fatal(err)
	}
	d.WaitService("web")
	s := service(t, c, "web")
	doc, err := s.Spec.WithLabels(nil)
	update(t, c, s, doc, err)
	if v, ok := d.Service("web"); !ok || v.Login == nil || *v.Login != *login {
		t.Errorf("the login is lost: %+v", v)
	}
}

func TestContentKey(t *testing.T) {
	d, c := setup(t)
	d.Load("a:1", enginetest.Image{Content: "x", Layers: []int64{1, 2}})
	d.Load("a:2", enginetest.Image{Content: "x", Layers: []int64{1, 2}})
	d.Load("a:3", enginetest.Image{Content: "y", Layers: []int64{1, 2}})
	d.Load("a:4", enginetest.Image{Content: "x", Layers: []int64{1, 2}, Cmd: []string{"other"}})
	keys := map[string]string{}
	for i := 1; i <= 4; i++ {
		im, err := c.Image(t.Context(), fmt.Sprint("a:", i))
		if err != nil || len(im.ContentKey) != 64 {
			t.Fatalf("%+v %v", im, err)
		}
		keys[fmt.Sprint(i)] = im.ContentKey
	}
	if keys["1"] != keys["2"] || keys["1"] == keys["3"] || keys["1"] == keys["4"] {
		t.Errorf("%v", keys)
	}
}

func TestNetworksAndTheRange(t *testing.T) {
	d, c := setup(t)
	if _, known := (engine.Info{}).SwarmRange(); known {
		t.Error("nothing has a range")
	}
	names := func() (all []string) {
		t.Helper()
		list, err := c.Networks(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range list {
			all = append(all, fmt.Sprint(n.Name, " ", n.Scope, " ", n.Subnets()))
		}
		slices.Sort(all)
		return all
	}
	local := []string{"bridge local [172.17.0.0/16]", "host local []", "none local []"}
	if got := names(); !slices.Equal(got, local) {
		t.Errorf("%q", got)
	}
	for _, role := range []string{"worker", "manager"} {
		d.SetSwarm(role)
		i, err := c.Info(t.Context())
		if r, known := i.SwarmRange(); err != nil || known != (role == "manager") || known && (fmt.Sprint(r.Pools) != "[10.0.0.0/8]" || r.Size != 24) {
			t.Errorf("%s: %+v %t %v", role, r, known, err)
		}
	}
	d.SetPool(0) // a Docker that names none
	if i, _ := c.Info(t.Context()); true {
		if r, known := i.SwarmRange(); !known || fmt.Sprint(r.Pools) != "[10.0.0.0/8]" || r.Size != 24 {
			t.Errorf("%+v %t", r, known)
		}
	}
	if got := names(); len(got) != 5 || got[1] != "docker_gwbridge local [172.18.0.0/16]" || got[3] != "ingress swarm [10.0.1.0/24]" {
		t.Errorf("%q", got)
	}
	d.SetSwarmAway(true)
	if i, _ := c.Info(t.Context()); true {
		if r, known := i.SwarmRange(); known {
			t.Errorf("without a leader: %+v", r)
		}
	}
	if got := names(); slices.ContainsFunc(got, func(n string) bool { return strings.HasPrefix(n, "ingress") }) {
		t.Errorf("%q", got)
	}
}

func TestSwarmInit(t *testing.T) {
	good := engine.SwarmSpec{ListenAddr: "127.0.0.1:2377", AdvertiseAddr: "127.0.0.1", DefaultAddrPool: []string{"172.16.0.0/20"}, SubnetSize: 25}
	refusals := func(d *enginetest.Engine, c *engine.Client, want int, words string, change func(s *engine.SwarmSpec)) {
		t.Helper()
		s := good
		change(&s)
		var e *engine.Error
		if err := c.SwarmInit(t.Context(), s); !errors.As(err, &e) || e.Status != want || !strings.Contains(e.Message, words) {
			t.Errorf("%+v: %v", s, err)
		}
		if i, err := c.Info(t.Context()); err != nil || i.SwarmRole() != "none" && want != 503 {
			t.Errorf("%+v %v", i.Swarm, err)
		}
	}
	d, c := setup(t)
	refusals(d, c, 400, "could not choose an IP address to advertise since this system has multiple addresses on different interfaces (192.0.2.1 on eth0 and 100.97.0.2 on nodes0)", func(s *engine.SwarmSpec) { s.AdvertiseAddr = "" })
	refusals(d, c, 400, "advertise address must be", func(s *engine.SwarmSpec) { s.AdvertiseAddr = "0.0.0.0" })
	refusals(d, c, 400, "could not parse listen address", func(s *engine.SwarmSpec) { s.ListenAddr = "" })
	refusals(d, c, 400, "invalid JSON", func(s *engine.SwarmSpec) { s.DefaultAddrPool = []string{"172.16.0.0"} })
	refusals(d, c, 500, "Subnet size is too small", func(s *engine.SwarmSpec) { s.SubnetSize = 19 })
	refusals(d, c, 500, "out of range", func(s *engine.SwarmSpec) { s.SubnetSize = 30 })
	if err := c.SwarmInit(t.Context(), good); err != nil {
		t.Fatal(err)
	}
	i, err := c.Info(t.Context())
	if r, known := i.SwarmRange(); err != nil || !known || fmt.Sprint(r.Pools) != "[172.16.0.0/20]" || r.Size != 25 || i.Swarm.Managers != 1 {
		t.Errorf("%+v %v", i.Swarm, err)
	}
	if n, err := c.Network(t.Context(), "ingress"); err != nil || fmt.Sprint(n.Subnets()) != "[172.16.0.128/25]" {
		t.Errorf("%+v %v", n, err)
	}
	refusals(d, c, 503, "already part of a swarm", func(*engine.SwarmSpec) {})
	if n := len(d.Inits()); n != 8 {
		t.Errorf("%d inits", n)
	}

	for _, state := range []string{"pending", "error", "locked"} {
		d, c := setup(t)
		d.SetSwarmState(state, "x")
		if i, err := c.Info(t.Context()); err != nil || i.Swarm.LocalNodeState != state || i.Swarm.Error != "x" || i.SwarmRole() != "none" {
			t.Errorf("%+v %v", i.Swarm, err)
		}
		refusals(d, c, 503, "already part of a swarm", func(*engine.SwarmSpec) {})
	}

	d, c = setup(t)
	d.SetAddresses("192.0.2.1 on eth0")
	d.FailInit(enginetest.InitFault{Lose: true})
	err = c.SwarmInit(t.Context(), engine.SwarmSpec{ListenAddr: "0.0.0.0:2377"})
	check(t, "a lost answer", err, engine.IsUnreachable)
	if i, err := c.Info(t.Context()); err != nil || i.SwarmRole() != "manager" {
		t.Errorf("%+v %v", i.Swarm, err)
	}
}
