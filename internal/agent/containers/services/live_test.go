package services

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
)

const hostclaim = control.PlatformLabels + "hostclaim"

func (w *world) unmanaged(name string) control.UnmanagedService {
	w.t.Helper()
	if s := w.whole().Swarm; s != nil {
		for _, u := range s.Unmanaged {
			if u.Name == name {
				return u
			}
		}
	}
	return control.UnmanagedService{}
}

func written(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestTheLiveFactsOfServices(t *testing.T) {
	w := newWorld(t)
	w.tell()
	c := engine.New(w.d.Socket)
	network, err := c.CreateNetwork(t.Context(), engine.NetworkSpec{Name: "dev-net", Driver: "overlay", Attachable: true})
	if err != nil {
		t.Fatal(err)
	}
	w.foreign("dev-other", map[string]string{labelApplication: "env:other", hostclaim: "other.example", "com.example.token": "hush-label"}, func(s *engine.ServiceSpec) {
		s.Networks, s.DNS = []engine.ServiceNetwork{{Target: network}}, []string{"192.0.2.53"}
		s.Args, s.Mounts = []string{"hush-argument"}, []engine.ServiceMount{
			{Type: "volume", Source: "other-data", Target: "/data"},
			{Type: "bind", Source: "/srv/qits/other/state", Target: "/state", ReadOnly: true},
		}
		s.Ports = []engine.Port{{Target: 8443, Published: 443, Mode: "host"}, {Target: 53, Protocol: "udp"}}
	})
	w.until("the other one has its address", func() bool {
		l := w.unmanaged("dev-other").Live
		return l != nil && len(l.Networks) == 1 && l.Networks[0].Address != nil && len(l.Ports) == 2 && l.Ports[1].Published != nil
	})
	live := w.unmanaged("dev-other").Live
	if written(t, live.Labels) != `{"qits.platform.deployments.application":"env:other","qits.platform.deployments.hostclaim":"other.example"}` || live.Image != "app:1" || *live.Replicas != 1 ||
		text(live.Networks[0].Name) != "dev-net" || !strings.HasPrefix(*live.Networks[0].Address, "10.") || strings.Contains(*live.Networks[0].Address, "/") || written(t, live.DNS) != `["192.0.2.53"]` ||
		written(t, live.Mounts) != `[{"type":"volume","source":"other-data","target":"/data","readOnly":false},{"type":"bind","source":"/srv/qits/other/state","target":"/state","readOnly":true}]` ||
		live.UpdatedAt == nil || written(t, live.Ports[0]) != `{"published":443,"target":8443,"protocol":"tcp","mode":"host"}` || *live.Ports[1].Published < 30000 || live.Ports[1].Protocol != "udp" {
		t.Errorf("%s", written(t, live))
	}
	// Secrets, non-platform labels, and arguments stay out of live facts.
	if all := written(t, w.whole().Swarm); strings.Contains(all, "hush") || strings.Contains(all, "PASSWORD") {
		t.Errorf("it says more than it may: %s", all)
	}

	// An update of a service of somebody else is seen by its event, not by the look of each minute.
	w.rests()
	w.somebody("dev-other", func(doc engine.ServiceDocument) (engine.ServiceDocument, error) {
		labels := doc.Labels()
		labels[hostclaim] = "new.example"
		return doc.WithLabels(labels)
	})
	w.until("the new label is there", func() bool {
		l := w.unmanaged("dev-other").Live
		return l != nil && l.Labels[hostclaim] == "new.example"
	})

	// Of an own one it is what Swarm has, also after a rollback, and while the generation is another one.
	first := of(one, 1, "app:1")
	first.Definition.Labels = map[string]string{hostclaim: "first.example"}
	w.runs(first)
	if l := w.report(one).Live; l == nil || l.Labels[hostclaim] != "first.example" || l.Image != "app:1" {
		t.Errorf("%s", w.show())
	}
	w.later(time.Minute) // the old task has run for long
	w.d.Break("app:2")
	release := w.d.HoldTasks("dev-one") // else the rollback may come before anybody looks
	w.next(one, control.OperationDeploy, func(_ *control.WantedService, d *control.ServiceDefinition) {
		d.Image, d.Labels = "app:2", map[string]string{hostclaim: "second.example"}
	})
	w.until("the new version is live", func() bool {
		l := w.report(one).Live
		return l != nil && l.Labels[hostclaim] == "second.example" && l.Image == "app:2"
	})
	release()
	w.gets(one, control.OutcomeRolledBack, 2)
	if l := w.report(one).Live; l == nil || l.Labels[hostclaim] != "first.example" || l.Image != "app:1" {
		t.Errorf("after the rollback: %s", w.show())
	}
}

func TestLiveFactsThatAreNotKnown(t *testing.T) {
	w := newWorld(t)
	w.tell()
	long := strings.Repeat("x", control.MaxServiceLive)
	w.foreign("dev-large", map[string]string{labelApplication: "env:large", hostclaim: long}, nil)
	w.until("it is in the list", func() bool { return w.unmanaged("dev-large").Name != "" })
	if u := w.unmanaged("dev-large"); u.Live != nil || u.Application != "env:large" {
		t.Errorf("%+v", u)
	}
	w.somebody("dev-large", func(doc engine.ServiceDocument) (engine.ServiceDocument, error) {
		labels := doc.Labels()
		labels[hostclaim] = "short"
		return doc.WithLabels(labels)
	})
	w.until("it is small enough", func() bool { return w.unmanaged("dev-large").Live != nil })
}

func TestTasksThatEndedByThemselves(t *testing.T) {
	w := newWorld(t)
	w.runs(of(one, 1, "app:1"))
	exit := func(code int) {
		t.Helper()
		w.d.WaitService("dev-one")
		for _, task := range w.d.Tasks("dev-one") {
			if task.State == "running" {
				w.d.ExitTask(task.ID, code)
			}
		}
	}
	exit(0)
	w.until("the one that ended with 0 is there", func() bool {
		for _, task := range w.report(one).Tasks {
			if task.State == "complete" && task.ExitCode != nil && *task.ExitCode == 0 {
				return true
			}
		}
		return false
	})
	for range 6 {
		exit(1)
	}
	w.d.WaitService("dev-one")
	w.until("5 at most, with the one that runs", func() bool {
		return len(w.report(one).Tasks) <= 1+lastEnded && w.report(one).State == control.StateRunning
	})
}

func TestWhenANodeOfTheSwarmChanged(t *testing.T) {
	w := newWorld(t)
	w.tell()
	w.d.SetNode(enginetest.SwarmNode{ID: second, State: "down"})
	changed := func() (at time.Time) {
		if s := w.whole().Swarm; s != nil {
			for _, n := range s.Nodes {
				if n.ID == second && n.ChangedAt != nil {
					return *n.ChangedAt
				}
			}
		}
		return at
	}
	w.l.ask(2, true)
	w.until("it says when", func() bool { return !changed().IsZero() })
	before := changed()
	w.d.SetNode(enginetest.SwarmNode{ID: second})
	w.l.ask(2, true)
	w.until("it is later", func() bool { return changed().After(before) })
}
