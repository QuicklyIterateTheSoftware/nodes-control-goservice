package services

import (
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

func TestTheImageIsHereAndTheRegistryIsAway(t *testing.T) {
	for name, c := range map[string]struct {
		message, outcome, reason string
	}{
		"away":            {"dial tcp: i/o timeout", control.OutcomeHealthy, ""},
		"it refuses":      {"unauthorized: authentication required", control.OutcomeHealthy, ""},
		"it has it not":   {"manifest unknown: manifest unknown", control.OutcomeFailed, control.ReasonImageMissing},
		"it is there too": {"", control.OutcomeHealthy, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			w.d.Load("app:2", enginetest.Image{HealthCheck: true, Content: "two"})
			if c.message != "" {
				w.d.FailPull("app:2", c.message)
			}
			w.ask(of(one, 1, "app:2"))
			r := w.gets(one, c.outcome, 1)
			if text(r.Reason) != c.reason {
				t.Errorf("%s: %s", text(r.Reason), text(r.Problem))
			}
			if failed := c.outcome == control.OutcomeFailed; failed != (r.ImageLocal == nil) || !failed && *r.ImageLocal != (c.message != "") {
				t.Errorf("imageLocal is %v", r.ImageLocal)
			}
		})
	}
}

func TestASecretWithoutContent(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	before := ids(w.d.Tasks("dev-one"))
	file := func(_ *wanting, d *definition) {
		d.SecretFiles = []control.ServiceSecretFile{{Secret: "tls-key", Path: "tls.key", UID: "0", GID: "0", Mode: 0o444, Existing: true}}
	}
	w.next(one, control.OperationDeploy, file)
	if r := w.gets(one, control.OutcomeFailed, 2); text(r.Reason) != control.ReasonNotFound || !strings.Contains(text(r.Problem), "tls-key") {
		t.Errorf("%s: %s", text(r.Reason), text(r.Problem))
	}
	if now := ids(w.d.Tasks("dev-one")); !slices.Equal(now, before) {
		t.Errorf("the tasks are %q, not %q", now, before)
	}
	w.settled(one)
	if _, err := engine.New(w.d.Socket).CreateSecret(t.Context(), "tls-key", nil, []byte("x")); err != nil {
		t.Fatal(err)
	}
	w.next(one, control.OperationDeploy, file)
	w.gets(one, control.OutcomeHealthy, 3)
}

func TestTheSecretsOfTheVersionBeforeStay(t *testing.T) {
	w := newWorld(t)
	c := engine.New(w.d.Socket)
	for _, name := range []string{"before", "left"} {
		if _, err := c.CreateSecret(t.Context(), name, map[string]string{labelID: containers.MadeID(enginetest.SwarmID, containers.MadeSecret, name)}, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	w.later(sweepAge)
	s := of(one, 1, "app:1")
	s.KeepSecrets = []string{"before"}
	w.runs(s)
	w.until("the one that nothing needs is removed", func() bool { _, ok := w.d.SecretData("left"); return !ok })
	w.rests()
	if _, ok := w.d.SecretData("before"); !ok {
		t.Error("the secret of the version before was removed")
	}
}

// Swarm watches the new tasks for a while. That they are healthy shows before that is over.
func TestHealthyAndStillWatched(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	tasks, monitor := w.d.HoldTasks("dev-one"), w.d.HoldMonitor("dev-one")
	defer monitor()
	w.next(one, control.OperationDeploy, func(_ *wanting, d *definition) { d.Image = "app:2" })
	w.until("Swarm replaces the task", func() bool { return w.service("dev-one").Update == "updating" && w.d.TasksStarted("dev-one") == 2 })
	w.rests2()
	if r := w.report(one).Result; r == nil || r.Outcome != control.OutcomePending || r.HealthySince != nil {
		t.Errorf("the task is not healthy yet: %+v", r)
	}
	tasks()
	w.until("it says that they are healthy", func() bool { r := w.report(one).Result; return r != nil && r.HealthySince != nil })
	r := w.report(one).Result
	if r.Outcome != control.OutcomePending || r.At != nil || r.ImageLocal == nil || *r.ImageLocal {
		t.Errorf("%+v", r)
	}
	since := *r.HealthySince
	monitor()
	if r := w.gets(one, control.OutcomeHealthy, 2); r.HealthySince == nil || !r.HealthySince.Equal(since) {
		t.Errorf("since %v, and it was %v", r.HealthySince, since)
	}
}

func TestWhatIsNotHealthy(t *testing.T) {
	at := time.Date(2026, 1, 5, 8, 0, 0, 0, time.UTC)
	replicas := 1
	situated := func() *situation {
		return &situation{want: &control.WantedService{Replicas: &replicas}, note: note{Generation: 2, Accepted: true},
			live:  &engine.Service{Labels: map[string]string{labelGeneration: "2"}, Replicated: true, Replicas: 1, Version: 7, Spec: engine.ServiceDocument(`{}`)},
			tasks: []engine.Task{{ID: "new", DesiredState: "running", State: "running", At: at}}}
	}
	for name, change := range map[string]func(*situation){
		"no service":                func(s *situation) { s.live = nil },
		"Docker has not taken it":   func(s *situation) { s.note.Accepted = false },
		"the generation of before":  func(s *situation) { s.live.Labels[labelGeneration] = "1" },
		"a task that still starts":  func(s *situation) { s.tasks[0].State = "starting" },
		"a task that is to be gone": func(s *situation) { s.note.Ports, s.note.Before.Tasks = true, []string{"new"} },
		"no task":                   func(s *situation) { s.tasks = nil },
	} {
		s := situated()
		change(s)
		if since := healthySince(s); since != nil {
			t.Errorf("%s: healthy since %v", name, since)
		}
	}
}

func TestWhatADefinitionWouldChange(t *testing.T) {
	const hush = "a-value-that-nobody-may-see"
	w := newWorld(t)
	s := of(one, 1, "app:1")
	w.rests() // it has looked at the swarm
	if c := w.compares(s); c.Found || c.ReplacesTasks || len(c.Changes) > 0 || len(c.Problems) > 0 {
		t.Errorf("there is none yet: %+v", c)
	}
	w.runs(s)
	s = w.want[one]
	for name, c := range map[string]struct {
		do       func(d *definition)
		want     string
		replaces bool
		problem  string
	}{
		"nothing":          {func(*definition) {}, "", false, ""},
		"its own label":    {func(d *definition) { d.Labels["route"] = hush }, "added labels route", false, ""},
		"a variable":       {func(d *definition) { d.Environment = map[string]string{"LOG_LEVEL": hush, "A": hush} }, "added environment A!, changed environment LOG_LEVEL!", true, ""},
		"the grace period": {func(d *definition) { d.StopGraceSeconds = 11 }, "added stopGraceSeconds!", true, ""},
		"a missing secret": {func(d *definition) {
			d.SecretFiles = []control.ServiceSecretFile{{Secret: "tls", Path: "x", UID: "0", GID: "0", Existing: true}}
		}, "added secretFiles x!", true, "the secret tls is not there"},
		"a missing network": {func(d *definition) { d.Networks = []control.ServiceNetwork{{Name: "none-net"}} }, "added networks none-net!", true, "the network none-net is not there"},
		"another image":     {func(d *definition) { d.Image = "app:2" }, "changed image!", true, "app:2 is not on the node"},
	} {
		next := s
		raw := *s.Definition
		raw.Labels, raw.Environment = map[string]string{"app": "dev-one"}, map[string]string{"LOG_LEVEL": "info"}
		c.do(&raw)
		next.Definition = &raw
		got := w.compares(next)
		if said(got) != c.want || got.ReplacesTasks != c.replaces || c.problem == "" && len(got.Problems) > 0 || c.problem != "" && !strings.Contains(strings.Join(got.Problems, "\n"), c.problem) {
			t.Errorf("%s: %q, replaces %v, problems %q", name, said(got), got.ReplacesTasks, got.Problems)
		}
	}
	w.quiet(hush)

	w.openErr = errNoContent
	if c := w.l.Compare(t.Context(), control.ServiceQuestion{ID: "q", Service: s}); c.Problem == nil {
		t.Error("its secrets cannot be opened")
	}
	w.openErr = nil
	other := s
	d := *s.Definition
	other.Definition, d.Swarm = &d, "another"
	if c := w.l.Compare(t.Context(), control.ServiceQuestion{ID: "q", Service: other}); c.Problem == nil {
		t.Error("it is for another swarm")
	}
	w.d.SetSwarmAway(true)
	if c := w.l.Compare(t.Context(), control.ServiceQuestion{ID: "q", Service: s}); c.Problem == nil {
		t.Error("the swarm is away")
	}
}
