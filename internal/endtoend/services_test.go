package endtoend

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

const (
	servicesPath = "/nodes/api/services"
	application  = "qits.platform.deployments.application"
	web          = "dev-web" // the name in Docker of the service that most tests are about
)

// deployed is a service as a consumer sees it.
type deployed struct {
	ID, Wanted, State               string
	Name, Image, LastState, Problem *string
	Generation                      int64
	Replicas, Running               *int
	SecretNames                     []string
	Environment                     map[string]string
	ReportedAt                      *time.Time
	Result                          *result
	Tasks                           []struct{ ID, State, Health string }
	Inspect                         json.RawMessage
}

// inspected says that there is an inspect document: without one it is null, which is a RawMessage too.
func (s deployed) inspected() bool { return strings.HasPrefix(string(s.Inspect), "{") }

type result struct {
	Generation         int64
	Operation, Outcome string
	Kept               bool
	Reason, Problem    *string
	ImageDigest        *string
	HealthySince       *time.Time
	ImageLocal         *bool
	ReturnsTo          *int64
	At                 *time.Time
	FailedTasks        []struct {
		ID, State string
		Log       *string
		ExitCode  *int
	}
}

// definition is a complete one of a service with one task. more replaces its fields.
func definition(name, image, deployment string, more ...map[string]any) map[string]any {
	out := map[string]any{"consumer": "tests", "swarm": "alpha", "name": name, "image": image, "deployment": deployment, "replicas": 1, "memoryMb": 256, "labels": map[string]any{"app": name}}
	for _, m := range more {
		maps.Copy(out, m)
	}
	return out
}

// guarded has a secret of each kind.
var guarded = map[string]any{"environment": map[string]any{"LEVEL": "info", "VERSION": "1"}, "secrets": map[string]any{"TOKEN": token},
	"registryLogin": map[string]any{"username": "somebody", "password": password},
	"secretFiles":   []any{map[string]any{"secret": "example-key-1", "path": "tls.key", "content": content}},
	"networks":      []any{map[string]any{"name": "example-net", "aliases": []any{"example"}, "create": map[string]any{"encrypted": true, "subnet": "10.231.0.0/20"}}},
	"volatile":      map[string]any{"environment": []any{"VERSION"}, "containerLabels": []any{"deployment"}}}

// aManager makes a machine with images the only manager of a swarm.
func aManager(d *enginetest.Engine) {
	d.SetSwarm("manager")
	withImages(d)
}

// withImages puts app:1 and app:2 into the registry of a machine, and app:2b with the content of app:2.
func withImages(d *enginetest.Engine) {
	login := &enginetest.Login{Username: "somebody", Password: password}
	for image, what := range map[string]string{"app:1": "one", "app:2": "two", "app:2b": "two"} {
		d.Publish("registry.example.org/"+image, enginetest.Image{HealthCheck: true, Content: what, Login: login})
		d.Publish(image, enginetest.Image{HealthCheck: true, Content: what})
	}
}

// swarm is a world with one node, alpha, which is the manager of a swarm that the service knows.
func swarm(t *testing.T) (*world, *node) {
	t.Helper()
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 8000, aManager)
	w.until("the swarm is known", func() bool { return len(w.swarms()) == 1 })
	return w, alpha
}

type swarmView struct {
	ID            string
	ActingManager *struct{ Target string }
	Unmanaged     []struct{ Name, Application string }
}

func (w *world) swarms() (all []swarmView) {
	w.t.Helper()
	w.ask(200, "GET", "/nodes/api/swarms", nil, &all)
	return all
}

// unmanaged are the names of the services that can be taken over.
func (w *world) unmanaged() (names []string) {
	w.t.Helper()
	for _, s := range w.swarms() {
		for _, u := range s.Unmanaged {
			names = append(names, u.Name)
		}
	}
	return names
}

func (w *world) deploy(status int, id string, body map[string]any) (s deployed) {
	w.t.Helper()
	w.ask(status, "PUT", servicesPath+"/"+id, body, &s)
	return s
}

func (w *world) service(id string) (s deployed) {
	w.t.Helper()
	w.ask(200, "GET", servicesPath+"/"+id, nil, &s)
	return s
}

func (w *world) noService(id string) bool {
	w.t.Helper()
	status, _, _ := w.Call(w.t, "qits:agent", "GET", servicesPath+"/"+id, nil)
	return status == 404
}

// becomes waits for the result of a generation, which has to be this one.
func (w *world) becomes(id, outcome string, generation int64) (s deployed) {
	w.t.Helper()
	w.until(fmt.Sprintf("%s has a result of generation %d", id, generation), func() bool {
		s = w.service(id)
		return s.Generation == generation && s.Result.Generation == generation && s.Result.Outcome != "pending"
	})
	if s.Result.Outcome != outcome {
		w.t.Fatalf("generation %d of %s is not %s: %+v, problem %s\nlog: %s", generation, id, outcome, s.Result, text(s.Result.Problem), w.nodes[0].log.String())
	}
	return s
}

// runs deploys a service that is unknown so far, and waits until it is healthy.
func (w *world) runs(id string, body map[string]any) deployed {
	w.t.Helper()
	w.deploy(201, id, body)
	return w.becomes(id, "healthy", 1)
}

func text(s *string) string {
	if s == nil {
		return "null"
	}
	return *s
}

// docker is a service of Docker, which has to be there.
func (n *node) docker(name string) enginetest.Service {
	n.w.t.Helper()
	s, ok := n.d.Service(name)
	if !ok {
		n.w.t.Fatalf("there is no service %s in Docker", name)
	}
	return s
}

// running are the tasks of a service that run, by their containers: the same ones are the same runs.
func (n *node) running(name string) (tasks []string) {
	for _, t := range n.d.Tasks(name) {
		if t.State == "running" && t.Desired == "running" {
			tasks = append(tasks, t.ID+" "+t.Container)
		}
	}
	slices.Sort(tasks)
	return tasks
}

// looksAgain lets the time pass, and waits until the agent has looked at the whole swarm so many times since. A look also has each service looked at, so after two
// the first of them has led to something, if anything does.
func (n *node) looksAgain(times int, d time.Duration) {
	n.w.t.Helper()
	for range times {
		looks := func() (count int) {
			for _, c := range n.d.Calls() {
				if c == "GET /nodes" {
					count++
				}
			}
			return count
		}
		before := looks()
		n.w.later(d)
		n.w.until(n.name+" looks at its swarm", func() bool { return looks() > before })
	}
}

// updates are how often Docker was sent a new version of a service, since the first so many calls.
func (n *node) updates(since int) (count int) {
	for _, c := range n.d.Calls()[since:] {
		if strings.HasPrefix(c, "POST /services/") && strings.HasSuffix(c, "/update") {
			count++
		}
	}
	return count
}

// isUpdating waits until Swarm replaces the tasks for a generation.
func (n *node) isUpdating(name string, generation int64) {
	n.w.t.Helper()
	n.w.until(fmt.Sprintf("Swarm replaces the tasks of %s for generation %d", name, generation), func() bool {
		s := n.docker(name)
		return s.Update == "updating" && s.Labels["qits.nodes.generation"] == strconv.FormatInt(generation, 10)
	})
}

// foreignService starts a service as somebody else does, with a secret that nobody told this network of.
func (n *node) foreignService(name string, labels map[string]string) {
	n.w.t.Helper()
	doc, err := engine.ServiceSpec{Name: name, Image: "app:1", Labels: labels, Replicas: 1, Init: new(bool), Env: []string{"PASSWORD=" + password}}.Document()
	if err == nil {
		_, _, err = engine.New(n.d.Socket).CreateService(n.w.t.Context(), doc, nil)
	}
	if err != nil {
		n.w.t.Fatal(err)
	}
	n.d.WaitService(name)
}

func TestTheLifeOfAService(t *testing.T) {
	w, alpha := swarm(t)
	const image = "registry.example.org/app"
	started := func(want int) {
		t.Helper()
		if n := alpha.d.TasksStarted(web); n != want {
			t.Errorf("%d tasks were started, want %d", n, want)
		}
	}
	release := alpha.d.HoldPull(image + ":1")
	body := definition(web, image+":1", "d1", guarded)
	s := w.deploy(201, one, body)
	if s.Generation != 1 || s.Result.Outcome != "pending" || !slices.Equal(s.SecretNames, []string{"TOKEN"}) || s.Environment["TOKEN"] != "" {
		t.Errorf("%+v", s)
	}
	w.refused(409, "name-taken", "PUT", servicesPath+"/"+two, body)
	w.until("the pull is reported, though there is nothing in Swarm", func() bool { return w.service(one).State == "pulling" })
	release()
	s = w.becomes(one, "healthy", 1)
	if s.State != "running" || *s.Running != 1 || len(s.Tasks) != 1 || s.Result.Kept || s.Result.At == nil || s.Problem != nil {
		t.Errorf("%+v %+v", s, s.Result)
	}
	started(1)

	// In Docker it is what was asked for, with the secrets.
	d := alpha.docker(web)
	env := alpha.d.Tasks(web)[0].Env
	if !slices.Contains(env, "TOKEN="+token) || !slices.Contains(env, "LEVEL=info") || d.Login == nil || d.Login.Password != password ||
		d.Labels["qits.nodes.id"] != one || d.Labels["app"] != web || !strings.Contains(string(d.Spec), "tls.key") {
		t.Errorf("%+v", d)
	}
	if data, ok := alpha.d.SecretData("example-key-1"); !ok || string(data) != content {
		t.Errorf("the secret is %q", data)
	}
	network, err := engine.New(alpha.d.Socket).Network(t.Context(), "example-net")
	if err != nil || network.Labels["qits.nodes.id"] == "" || !strings.Contains(string(d.Spec), network.ID) {
		t.Errorf("%+v %v", network, err)
	}

	// The inspect document of Docker is there, without a secret. That nothing else has one either is checked at the end of each test.
	w.until("the inspect document is there", func() bool { s = w.service(one); return s.inspected() && s.Tasks[0].Health == "healthy" })
	document := func() string {
		var i struct {
			ID   string
			Spec struct {
				Name         string
				TaskTemplate struct{ ContainerSpec struct{ Env []string } }
			}
		}
		if err := json.Unmarshal(s.Inspect, &i); err != nil || i.ID != d.ID || i.Spec.Name != web {
			t.Errorf("%v %s", err, s.Inspect)
		}
		return strings.Join(i.Spec.TaskTemplate.ContainerSpec.Env, " ")
	}
	if got := document(); !strings.Contains(got, "TOKEN=***") || !strings.Contains(got, "LEVEL=info") {
		t.Errorf("%s", got)
	}

	// Its next version.
	if s = w.deploy(200, one, definition(web, image+":2", "d2", guarded)); s.Generation != 2 {
		t.Errorf("%+v", s)
	}
	if s = w.becomes(one, "healthy", 2); s.Result.Kept || !strings.HasPrefix(text(s.Result.ImageDigest), "sha256:") || alpha.docker(web).Image != image+":2" {
		t.Errorf("%+v", s.Result)
	}
	started(2)

	// A release that changed nothing: another name of the same content, another VERSION, another label.
	before, calls := alpha.running(web), len(alpha.d.Calls())
	third := definition(web, image+":2b", "d3", guarded, map[string]any{"environment": map[string]any{"LEVEL": "info", "VERSION": "3"},
		"containerLabels": map[string]any{"deployment": "d3"}, "labels": map[string]any{"app": web, "release": "d3"}})
	w.deploy(200, one, third)
	if s = w.becomes(one, "healthy", 3); !s.Result.Kept || s.State != "running" {
		t.Errorf("%+v", s.Result)
	}
	started(2)
	if now := alpha.running(web); len(now) != 1 || !slices.Equal(now, before) {
		t.Errorf("the tasks were %q and are %q", before, now)
	}
	if d := alpha.docker(web); d.Labels["release"] != "d3" || d.Labels["qits.nodes.generation"] != "3" {
		t.Errorf("%v", d.Labels)
	}
	if n := alpha.updates(calls); n != 1 {
		t.Errorf("%d updates", n)
	}

	// The same call again is the same restart.
	for range 2 {
		w.ask(200, "POST", servicesPath+"/"+one+"/restart", map[string]any{"deployment": "r1"}, &s)
		if s.Generation != 4 || s.Result.Operation != "restart" {
			t.Errorf("%+v", s)
		}
		w.becomes(one, "healthy", 4)
	}
	started(3)
	if now := alpha.running(web); len(now) != 1 || now[0] == before[0] {
		t.Errorf("%q", now)
	}

	before = alpha.running(web)
	w.ask(200, "PUT", servicesPath+"/"+one+"/replicas", map[string]any{"replicas": 3}, &s)
	if s = w.becomes(one, "healthy", 5); *s.Replicas != 3 || *s.Running != 3 || len(s.Tasks) != 3 {
		t.Errorf("%+v", s)
	}
	started(5)
	if now := alpha.running(web); len(now) != 3 || !slices.Contains(now, before[0]) {
		t.Errorf("the task %q is not among %q", before, now)
	}
	w.ask(200, "PUT", servicesPath+"/"+one+"/replicas", map[string]any{"replicas": 0}, &s)
	w.becomes(one, "healthy", 6)
	w.until("it is stopped", func() bool { return w.service(one).State == "stopped" })
	started(5)

	// No secret is on the disk of the node.
	for _, name := range []string{"services.state", "wanted.list"} {
		raw, err := os.ReadFile(alpha.path("own/" + name))
		if err != nil || !strings.Contains(string(raw), one) {
			t.Errorf("%s: %v", name, err)
		}
		for _, secret := range []string{token, password, content} {
			if strings.Contains(string(raw), secret) {
				t.Errorf("a secret is in %s", name)
			}
		}
	}

	// The end. The agent removes no secret that is younger than 5 minutes, and none that a service uses.
	alpha.looksAgain(2, 6*time.Minute)
	if _, ok := alpha.d.SecretData("example-key-1"); !ok {
		t.Error("the secret of a service that is stopped is gone")
	}
	if w.ask(202, "DELETE", servicesPath+"/"+one, nil, &s); s.State != "ending" || s.Wanted != "ended" {
		t.Errorf("%+v", s)
	}
	w.until("it is unknown", func() bool { return w.noService(one) })
	if _, ok := alpha.d.Service(web); ok || len(w.orphans()) != 0 {
		t.Errorf("something is left: %+v", w.orphans())
	}
	w.until("the secret that was made for it is removed", func() bool { _, ok := alpha.d.SecretData("example-key-1"); return !ok })
	if _, err := engine.New(alpha.d.Socket).Network(t.Context(), "example-net"); err != nil {
		t.Errorf("networks are never removed: %v", err)
	}
}

// The result says what the image was, also that of the first version.
func TestTheDigestOfTheFirstVersion(t *testing.T) {
	w, alpha := swarm(t)
	digest := alpha.d.Publish("app:3", enginetest.Image{HealthCheck: true})
	if s := w.runs(one, definition(web, "app:3", "d1")); text(s.Result.ImageDigest) != digest {
		t.Errorf("it is %s, want %s", text(s.Result.ImageDigest), digest)
	}
}

// The agent removes a secret that it made once no service uses it, also when that was the last service, and it was removed before the secret was 5 minutes old.
func TestTheSecretOfAServiceThatDidNotLiveLong(t *testing.T) {
	w, alpha := swarm(t)
	w.runs(one, definition(web, "app:1", "d1", guarded))
	w.ask(202, "DELETE", servicesPath+"/"+one, nil, nil)
	w.until("it is unknown", func() bool { return w.noService(one) })
	alpha.looksAgain(3, 6*time.Minute)
	w.until("the secret that was made for it is removed", func() bool { _, ok := alpha.d.SecretData("example-key-1"); return !ok })
}

func TestTheServiceIsAwayAndTheSwarmRunsOn(t *testing.T) {
	w, alpha := swarm(t)
	w.runs(one, definition(web, "app:1", "d1", guarded))
	w.runs(two, definition("dev-other", "app:1", "d1"))
	before := append(alpha.running(web), alpha.running("dev-other")...)
	unchanged := func(calls int) {
		t.Helper()
		if done := alpha.writes(calls); len(done) != 0 {
			t.Errorf("without the control service it does %q", done)
		}
		if now := append(alpha.running(web), alpha.running("dev-other")...); len(now) != 2 || !slices.Equal(now, before) {
			t.Errorf("the tasks were %q and are %q", before, now)
		}
	}

	alpha.line.cut()
	w.until("the agent notices", func() bool { return strings.HasPrefix(alpha.status().Service, "no answer") })
	calls := len(alpha.d.Calls())
	alpha.looksAgain(3, 61*time.Second)
	unchanged(calls)
	alpha.stop()
	alpha.start()
	w.until("a new process knows them", func() bool {
		st := alpha.status()
		return strings.HasPrefix(st.Service, "no answer") && st.Services == 2 && st.ServicesRunning != nil && *st.ServicesRunning == 2
	})
	alpha.looksAgain(2, 61*time.Second)
	unchanged(calls)
	if s := w.service(one); s.State != "swarm-away" || text(s.LastState) != "running" {
		t.Errorf("%+v", s)
	}

	// What is asked for meanwhile waits.
	if s := w.deploy(200, one, definition(web, "app:2", "d2", guarded)); s.Generation != 2 || s.State != "swarm-away" || s.Result.Outcome != "pending" {
		t.Errorf("%+v", s)
	}
	w.ask(202, "DELETE", servicesPath+"/"+two, nil, nil)
	unchanged(calls)
	alpha.line.mend()
	w.becomes(one, "healthy", 2)
	if d := alpha.docker(web); d.Image != "app:2" || alpha.d.TasksStarted(web) != 2 {
		t.Errorf("%+v, %d tasks", d, alpha.d.TasksStarted(web))
	}
	w.until("the other one is unknown", func() bool { return w.noService(two) })
	if _, ok := alpha.d.Service("dev-other"); ok {
		t.Error("it is still in Docker")
	}
}

// What has begun is finished while the service is away, and is told afterwards.
func TestTheServiceGoesAwayDuringAnUpdate(t *testing.T) {
	w, alpha := swarm(t)
	w.runs(one, definition(web, "app:1", "d1", guarded))
	release := alpha.d.HoldTasks(web)
	w.deploy(200, one, definition(web, "app:2", "d2", guarded))
	w.until("the update is reported", func() bool { s := w.service(one); return s.Generation == 2 && s.State == "updating" })
	w.refused(409, "update-running", "PUT", servicesPath+"/"+one, definition(web, "app:1", "d3", guarded))

	alpha.line.cut()
	release()
	alpha.decides(2)
	if s := w.service(one); s.Result.Outcome != "pending" {
		t.Errorf("who told it? %+v", s.Result)
	}
	decided := w.now()
	alpha.line.mend()
	if s := w.becomes(one, "healthy", 2); s.Result.At == nil || s.Result.At.After(decided) {
		t.Errorf("the time of the result is %v, and it was decided before %v", s.Result.At, decided)
	}
	if n := alpha.d.TasksStarted(web); n != 2 {
		t.Errorf("%d tasks", n)
	}
}

// decides waits until the agent has the result of a generation in its notes, of the only service.
func (n *node) decides(generation int64) {
	n.w.t.Helper()
	n.w.until(fmt.Sprintf("generation %d is decided", generation), func() bool {
		raw, _ := os.ReadFile(n.path("own/services.state"))
		var notes struct {
			Services map[string]struct {
				Generation int64
				Result     *struct{ Outcome string }
			}
		}
		if json.Unmarshal(raw, &notes) != nil {
			return false
		}
		for _, s := range notes.Services {
			if s.Generation == generation && s.Result != nil && s.Result.Outcome != "" {
				return true
			}
		}
		return false
	})
}

// staysRolledBack fails the test when a version that was rolled back to app:1 is tried again: with time, by a new process, or by the same request.
func (w *world) staysRolledBack(alpha *node, id, name string, generation int64, body map[string]any) {
	w.t.Helper()
	started, tasks, calls := alpha.d.TasksStarted(name), alpha.running(name), len(alpha.d.Calls())
	check := func(after string) {
		w.t.Helper()
		if now := alpha.d.TasksStarted(name); now != started || alpha.updates(calls) != 0 || !slices.Equal(alpha.running(name), tasks) || alpha.docker(name).Image != "app:1" {
			w.t.Errorf("%s: %d tasks more, %d updates, image %s", after, now-started, alpha.updates(calls), alpha.docker(name).Image)
		}
		if s := w.service(id); s.Generation != generation || s.Result.Outcome != "rolled-back" {
			w.t.Errorf("%s: %+v", after, s.Result)
		}
	}
	alpha.looksAgain(3, 10*time.Minute)
	check("after a while")
	alpha.stop()
	alpha.start()
	again := w.now()
	w.until("the new process has reported it", func() bool {
		s := w.service(id)
		return s.ReportedAt != nil && s.ReportedAt.After(again) && s.State == "running"
	})
	alpha.looksAgain(2, 10*time.Minute)
	check("after a restart of the agent")
	w.deploy(200, id, body)
	alpha.looksAgain(2, 10*time.Minute)
	check("after the same request")
}

func TestABrokenVersion(t *testing.T) {
	w, alpha := swarm(t)
	w.runs(one, definition(web, "app:1", "d1", guarded))
	alpha.d.Break("app:2", "cannot open the store", "tried with "+token)
	release := alpha.d.HoldRollback(web)
	broken := definition(web, "app:2", "d2", guarded)
	w.deploy(200, one, broken)
	w.until("the rollback is shown", func() bool { return w.service(one).State == "rolling-back" })
	release()
	s := w.becomes(one, "rolled-back", 2)
	r := s.Result
	if text(r.Reason) != "unhealthy" || r.Problem == nil || len(r.FailedTasks) != 1 || r.FailedTasks[0].State != "failed" || r.FailedTasks[0].ExitCode == nil || *r.FailedTasks[0].ExitCode != 137 ||
		!strings.Contains(text(r.FailedTasks[0].Log), "cannot open the store\ntried with ***") {
		t.Errorf("%+v", r)
	}
	w.until("the version before runs", func() bool { s = w.service(one); return s.State == "running" && *s.Running == 1 })
	alpha.d.WaitService(web)
	w.staysRolledBack(alpha, one, web, 2, broken)

	// A new request is a new try, also of the same version.
	w.deploy(200, one, definition(web, "app:2", "d3", guarded))
	w.becomes(one, "rolled-back", 3)
	alpha.d.WaitService(web)
	alpha.d.Mend("app:2")
	w.deploy(200, one, definition(web, "app:2", "d4", guarded))
	if w.becomes(one, "healthy", 4); alpha.docker(web).Image != "app:2" {
		t.Errorf("%+v", alpha.docker(web))
	}
}

// The control service is a service of the swarm itself: it is away while its own tasks are replaced.
func TestTheServiceUpdatesItself(t *testing.T) {
	const itself = "dev-nodes"
	for name, outcome := range map[string]string{"a good version": "healthy", "a broken version": "rolled-back"} {
		t.Run(name, func(t *testing.T) {
			w, alpha := swarm(t)
			w.runs(one, definition(itself, "app:1", "d1", guarded))
			state := "completed"
			if outcome != "healthy" {
				alpha.d.Break("app:2", "cannot migrate the database")
				state = "rollback_completed"
			}
			release := alpha.d.HoldTasks(itself)
			calls := len(alpha.d.Calls())
			body := definition(itself, "app:2", "d2", guarded)
			w.deploy(200, one, body)
			alpha.isUpdating(itself, 2)
			alpha.line.cut()
			release()
			w.until("Swarm is done", func() bool { return alpha.docker(itself).Update == state })
			alpha.decides(2)
			alpha.line.mend()

			s := w.becomes(one, outcome, 2)
			if n := alpha.updates(calls); n != 1 {
				t.Errorf("%d updates", n)
			}
			if outcome == "healthy" {
				if len(s.Result.FailedTasks) != 0 || alpha.docker(itself).Image != "app:2" || alpha.d.TasksStarted(itself) != 2 {
					t.Errorf("%+v %+v, %d tasks", s.Result, alpha.docker(itself), alpha.d.TasksStarted(itself))
				}
				return
			}
			if len(s.Result.FailedTasks) != 1 || !strings.Contains(text(s.Result.FailedTasks[0].Log), "cannot migrate the database") {
				t.Errorf("%+v", s.Result)
			}
			alpha.d.WaitService(itself)
			w.staysRolledBack(alpha, one, itself, 2, body)
		})
	}
}

func TestTakingAServiceOver(t *testing.T) {
	w, alpha := swarm(t)
	alpha.foreignService(web, map[string]string{application: "env:web", "app": "x"})
	alpha.foreignService("dev-other", map[string]string{application: "env:other"})
	w.until("both can be taken over", func() bool { return slices.Equal(w.unmanaged(), []string{"dev-other", web}) })
	other, before, tasks := alpha.docker("dev-other"), alpha.docker(web), alpha.running(web)
	template := func(s enginetest.Service) string { return string(engine.ServiceDocument(s.Spec).TaskTemplate()) }
	body := definition(web, "app:2", "d1", map[string]any{"labels": map[string]any{application: "env:web"}, "secrets": map[string]any{"PASSWORD": password}})

	// Until then it is not this network's.
	w.deploy(201, two, body)
	if s := w.becomes(two, "failed", 1); text(s.Result.Reason) != "refused" {
		t.Errorf("%+v", s.Result)
	}
	w.ask(202, "DELETE", servicesPath+"/"+two, nil, nil)
	w.until("the refused one is unknown", func() bool { return w.noService(two) })
	if now := alpha.docker(web); now.Version != before.Version {
		t.Errorf("it was changed: %+v", now)
	}

	take := map[string]any{"consumer": "tests", "swarm": "alpha", "application": "env:web"}
	w.ask(201, "POST", servicesPath+"/"+one+"/takeover", take, nil)
	s := w.becomes(one, "healthy", 1)
	if now := alpha.docker(web); text(s.Name) != web || *s.Replicas != 1 || now.ID != before.ID || now.Labels["qits.nodes.id"] != one || now.Labels["app"] != "x" || template(now) != template(before) {
		t.Errorf("%+v %+v", s, now)
	}
	if now := alpha.running(web); alpha.d.TasksStarted(web) != 1 || !slices.Equal(now, tasks) {
		t.Errorf("%d tasks were started; it was %q and is %q", alpha.d.TasksStarted(web), tasks, now)
	}
	w.ask(200, "POST", servicesPath+"/"+one+"/takeover", take, nil)
	w.until("only the other one can be taken over", func() bool { return slices.Equal(w.unmanaged(), []string{"dev-other"}) })
	w.until("its inspect document is there", func() bool { return w.service(one).inspected() })
	if doc := string(w.service(one).Inspect); !strings.Contains(doc, "PASSWORD=***") {
		t.Errorf("%s", doc)
	}

	w.deploy(200, one, body)
	w.becomes(one, "healthy", 2)
	if now := alpha.docker(web); now.ID != before.ID || now.Image != "app:2" || now.Labels["app"] != "" || alpha.d.TasksStarted(web) != 2 {
		t.Errorf("%+v, %d tasks", now, alpha.d.TasksStarted(web))
	}

	tasks = alpha.running(web)
	w.ask(202, "POST", servicesPath+"/"+one+"/handback", nil, nil)
	w.until("it is unknown", func() bool { return w.noService(one) })
	w.until("it can be taken over again", func() bool { return slices.Equal(w.unmanaged(), []string{"dev-other", web}) })
	alpha.looksAgain(2, 61*time.Second)
	for name := range alpha.docker(web).Labels {
		if strings.HasPrefix(name, "qits.nodes.") {
			t.Errorf("it still has the label %s", name)
		}
	}
	if now := alpha.running(web); len(now) != 1 || !slices.Equal(now, tasks) || alpha.d.TasksStarted(web) != 2 {
		t.Errorf("it was %q and is %q", tasks, now)
	}
	if now := alpha.docker("dev-other"); now.Version != other.Version || alpha.d.TasksStarted("dev-other") != 1 || len(w.orphans()) != 0 {
		t.Errorf("the other one was touched: %+v, %+v", now, w.orphans())
	}
}

func TestTheDatabaseIsLostAndTheServicesAreNot(t *testing.T) {
	w, alpha := swarm(t)
	body := definition(web, "app:1", "d1", guarded)
	w.runs(one, body)
	w.runs(two, definition("dev-other", "app:1", "d1"))
	before := append(alpha.running(web), alpha.running("dev-other")...)
	unchanged := func() {
		t.Helper()
		if now := append(alpha.running(web), alpha.running("dev-other")...); len(now) != 2 || !slices.Equal(now, before) || alpha.d.TasksStarted(web) != 1 || alpha.d.TasksStarted("dev-other") != 1 {
			t.Errorf("the tasks were %q and are %q", before, now)
		}
	}

	alpha.line.cut()
	calls := len(alpha.d.Calls())
	for _, table := range []string{"service", "swarm", "task_container", "docker_agent", "orphan_removal"} { // the others go with these
		w.Exec(t, "DELETE FROM "+table)
	}
	w.Exec(t, "UPDATE workload SET revision = 0")
	alpha.line.mend()
	w.until("the agent has the empty list", func() bool { return alpha.status().Services == 0 })
	w.until("alpha has reported", func() bool { return w.reported("alpha") && len(w.swarms()) == 1 })
	orphans := func(ids ...string) {
		t.Helper()
		var got []string
		for _, o := range w.orphans() {
			if o.Kind != "service" || o.State != "running" || o.DeleteAt != nil || o.Node.Target != "alpha" {
				t.Errorf("%+v", o)
			}
			got = append(got, o.ID)
		}
		if slices.Sort(got); !slices.Equal(got, ids) {
			t.Errorf("the orphans are %q, want %q", got, ids)
		}
	}
	w.until("they are orphans", func() bool { return len(w.orphans()) == 2 })
	w.later(100 * week)
	w.cleanUp()
	alpha.looksAgain(2, 10*time.Minute)
	orphans(one, two)
	if done := alpha.writes(calls); len(done) != 0 {
		t.Errorf("because of the empty list it does %q", done)
	}
	unchanged()

	// The same request takes it back as it is.
	if s := w.deploy(201, one, body); s.Generation != 2 {
		t.Errorf("%+v", s)
	}
	if s := w.becomes(one, "healthy", 2); !s.Result.Kept {
		t.Errorf("%+v", s.Result)
	}
	unchanged()
	orphans(two)
	if d := alpha.docker(web); d.Labels["qits.nodes.id"] != one || d.Labels["qits.nodes.generation"] != "2" {
		t.Errorf("%v", d.Labels)
	}
}

func TestTheAgentEndsDuringAnUpdate(t *testing.T) {
	for _, during := range []string{"the pull", "the replacement"} {
		t.Run(during, func(t *testing.T) {
			w, alpha := swarm(t)
			w.runs(one, definition(web, "app:1", "d1", guarded))
			calls := len(alpha.d.Calls())
			hold := alpha.d.HoldTasks
			if during == "the pull" {
				hold = func(string) func() { return alpha.d.HoldPull("app:2") }
			}
			release := hold(web)
			w.deploy(200, one, definition(web, "app:2", "d2", guarded))
			sent := 0
			if during == "the pull" {
				w.until("it pulls", func() bool { return w.service(one).State == "pulling" })
			} else {
				alpha.isUpdating(web, 2)
				sent = 1
			}
			for range 2 {
				alpha.stop()
				alpha.start()
				again := w.now()
				w.until("the new process goes on with it", func() bool {
					s := w.service(one)
					return s.ReportedAt != nil && s.ReportedAt.After(again) && s.Result.Outcome == "pending"
				})
				if n := alpha.updates(calls); n != sent {
					t.Errorf("%d updates, want %d", n, sent)
				}
			}
			release()
			w.becomes(one, "healthy", 2)
			alpha.looksAgain(2, 61*time.Second)
			if n := alpha.updates(calls); n != 1 || alpha.d.TasksStarted(web) != 2 || alpha.docker(web).Image != "app:2" {
				t.Errorf("%d updates, %d tasks, %+v", n, alpha.d.TasksStarted(web), alpha.docker(web))
			}
		})
	}
}

func TestAContainerBesideAService(t *testing.T) {
	w, alpha := swarm(t)
	w.put(201, one, request("app:1", 500, withVolume, withSecrets))
	w.runs(two, definition(web, "app:1", "d1", guarded))
	w.reaches(one, "running", 1)
	container, tasks := alpha.of(one), alpha.running(web)

	// What happens to the service does not touch the container.
	w.deploy(200, two, definition(web, "app:2", "d2", guarded))
	w.becomes(two, "healthy", 2)
	w.ask(200, "POST", servicesPath+"/"+two+"/restart", nil, nil)
	w.becomes(two, "healthy", 3)
	alpha.same(container)
	if now := alpha.running(web); len(now) != 1 || now[0] == tasks[0] || alpha.d.TasksStarted(web) != 3 {
		t.Errorf("%q, %d tasks", now, alpha.d.TasksStarted(web))
	}

	// Nor the other way round.
	tasks = alpha.running(web)
	service := alpha.docker(web)
	w.put(200, one, request("app:2", 500, withVolume, withSecrets))
	w.reaches(one, "running", 2)
	w.post(one, "stop")
	w.reaches(one, "stopped", 2)
	w.post(one, "start")
	w.reaches(one, "running", 3)
	if now := alpha.docker(web); now.Version != service.Version || !slices.Equal(alpha.running(web), tasks) {
		t.Errorf("%+v", now)
	}
	var all []struct{ ID string }
	w.ask(200, "GET", containersPath, nil, &all)
	if len(all) != 1 || all[0].ID != one || len(w.orphans()) != 0 {
		t.Errorf("the containers of the tasks are taken for some of this network: %+v %+v", all, w.orphans())
	}

	// The swarm does not answer: the containers go on.
	alpha.d.SetSwarmAway(true)
	w.later(61 * time.Second)
	w.until("the agent notices", func() bool { return strings.Contains(alpha.log.String(), "the swarm does not answer") })
	w.reaches(one, "running", 3) // the node has called since the time went on
	w.put(201, three, request("app:1", 500))
	w.reaches(three, "running", 1)
	alpha.d.SetSwarmAway(false)
	alpha.looksAgain(1, 61*time.Second)
	container = alpha.of(three)

	w.ask(202, "DELETE", servicesPath+"/"+two, nil, nil)
	w.until("the service is unknown", func() bool { return w.noService(two) })
	w.reaches(one, "running", 3)
	alpha.same(container)
	w.runs(four, definition(web, "app:1", "d1", guarded))
	tasks = alpha.running(web)
	w.ask(202, "DELETE", containersPath+"/"+one, nil, nil)
	w.until("the container is unknown", func() bool { return w.unknown(one) })
	if now := alpha.running(web); len(now) != 1 || !slices.Equal(now, tasks) {
		t.Errorf("the tasks were %q and are %q", tasks, now)
	}
	alpha.same(container)
}
