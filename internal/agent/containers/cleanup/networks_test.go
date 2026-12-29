package cleanup

import (
	"encoding/json"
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

// acting is a world whose node acts for its swarm, by a control service that names these networks.
func acting(t *testing.T, names ...string) *world {
	t.Helper()
	w := newWorld(t)
	w.d.SetSwarm("manager")
	w.list.Cleanup.Networks = append([]string{}, names...)
	return w
}

// overlay makes a network of the swarm as an agent does for a service. label takes the place of its own.
func (w *world) overlay(name string, label ...string) string {
	w.t.Helper()
	labels := map[string]string{labelID: containers.MadeID(enginetest.SwarmID, containers.MadeNetwork, name)}
	if len(label) > 0 {
		labels = map[string]string{labelID: label[0]}
	}
	id, err := w.c.CreateNetwork(w.t.Context(), engine.NetworkSpec{Name: name, Driver: "overlay", Attachable: true, Labels: labels})
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *world) networks() (names []string) {
	w.t.Helper()
	all, err := w.c.Networks(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	for _, n := range all {
		if n.Name != "ingress" && n.Scope == "swarm" {
			names = append(names, n.Name)
		}
	}
	slices.Sort(names)
	return names
}

func (w *world) are(want ...string) {
	w.t.Helper()
	slices.Sort(want)
	if got := w.networks(); !slices.Equal(got, want) {
		w.t.Errorf("there are %q, not %q\n%s", got, want, w.log.String())
	}
}

func (w *world) service(name string, networks ...string) {
	w.t.Helper()
	spec := engine.ServiceSpec{Name: name, Image: "app:1"}
	for _, id := range networks {
		spec.Networks = append(spec.Networks, engine.ServiceNetwork{Target: id})
	}
	doc, err := spec.Document()
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.c.Service(w.t.Context(), name); err == nil {
		w.updates(name, doc)
		return
	}
	if _, _, err := w.c.CreateService(w.t.Context(), doc, nil); err != nil {
		w.t.Fatal(err)
	}
}

// updates gives a service another specification. Right after it was made, Swarm gives it its addresses, which is another version of it: whoever has read the one before is refused, and
// reads again, as the agent does (nodes-107).
func (w *world) updates(name string, doc engine.ServiceDocument) {
	w.t.Helper()
	for {
		live, err := w.c.Service(w.t.Context(), name)
		if err == nil {
			_, err = w.c.UpdateService(w.t.Context(), live.ID, live.Version, doc, nil)
		}
		if err == nil {
			return
		}
		if !engine.IsOutOfSequence(err) {
			w.t.Fatal(err)
		}
	}
}

func TestAnUnusedNetworkGoes(t *testing.T) {
	w := acting(t, "asked-for")
	w.d.Load("app:1", enginetest.Image{})
	w.overlay("unused")
	w.overlay("asked-for")
	w.overlay("of-a-person", "no uuid")
	w.overlay("copied", containers.MadeID(enginetest.SwarmID, containers.MadeNetwork, "unused"))
	w.overlay("of-another-swarm", containers.MadeID("other", containers.MadeNetwork, "of-another-swarm"))
	w.service("without-tasks", w.overlay("of-a-service"))
	before := w.overlay("of-the-version-before")
	w.service("updated", before)
	w.service("updated")
	w.container("stopped", "app:1", nil)
	for _, c := range []struct{ name, network string }{{"never-started", "of-a-created-one"}, {"ran", "of-a-stopped-one"}, {"runs", "of-one-that-runs"}} {
		w.overlay(c.network)
		id, _, err := w.c.Create(t.Context(), engine.Spec{Name: c.name, Image: "app:1", NetworkMode: c.network})
		if err != nil {
			t.Fatal(err)
		}
		if c.name != "never-started" {
			if _, err := w.c.Start(t.Context(), id); err != nil {
				t.Fatal(err)
			}
		}
		if c.name == "ran" {
			if _, err := w.c.Stop(t.Context(), id, time.Second); err != nil {
				t.Fatal(err)
			}
		}
	}
	w.d.AddNetwork("local", "172.30.0.0/16")
	all := w.networks()
	w.run(0)
	if w.state("unused") != control.CleanupWaiting || w.state("asked-for") != control.CleanupInUse || w.state("of-a-service") != control.CleanupInUse || w.state("of-the-version-before") != control.CleanupInUse {
		t.Errorf("%+v", w.report().Found)
	}
	for _, name := range []string{"of-a-person", "copied", "of-another-swarm", "local", "ingress"} {
		if w.state(name) != "" {
			t.Errorf("%s is not one of ours: %s", name, w.state(name))
		}
	}
	w.watch(limit - lookEvery)
	w.are(all...)
	w.watch(lookEvery)
	w.run(time.Minute)
	w.are(slices.DeleteFunc(slices.Clone(all), func(n string) bool { return n == "unused" })...)
	r := w.report()
	if len(r.Removals) != 1 || r.Removals[0].Kind != control.CleanupNetwork || r.Removals[0].Name != "unused" || r.Removals[0].Problem != nil || r.Removals[0].FreedBytes != nil {
		t.Errorf("%+v", r.Removals)
	}
	if d := w.deletes(); slices.ContainsFunc(d, func(c string) bool { return !strings.Contains(c, "/networks/") }) || len(d) != 1 {
		t.Errorf("%q", d)
	}
}

func TestANetworkThatDockerDoesNotLetGo(t *testing.T) {
	w := acting(t)
	w.d.Load("app:1", enginetest.Image{})
	id := w.overlay("late")
	// Something has it that no list shows, as on another machine of the swarm.
	w.d.Fail("DELETE", "/networks/"+id, 400, "rpc error: code = FailedPrecondition desc = network "+id+" is in use by task x")
	w.run(0)
	w.watch(limit)
	w.run(time.Minute)
	r := w.report()
	if len(r.Removals) != 1 || r.Removals[0].Problem == nil || !strings.Contains(*r.Removals[0].Problem, "in use") {
		t.Fatalf("%+v\n%s", r.Removals, w.log.String())
	}
	first := r.Removals[0].ID
	w.run(2 * lookEvery)
	w.are()
	if r := w.report(); len(r.Removals) != 1 || r.Removals[0].Problem != nil || r.Removals[0].ID != first {
		t.Errorf("%+v", r.Removals)
	}
}

// Without the word of the control service nobody knows what it needs, so no time counts and nothing goes.
func TestNetworksWithoutTheControlService(t *testing.T) {
	w := acting(t)
	w.overlay("unused")
	w.watch(limit / 2)
	w.silent = true
	w.watch(3 * limit)
	w.run(time.Minute)
	w.are("unused")
	if w.state("unused") != control.CleanupWaiting {
		t.Errorf("%+v", w.report().Found)
	}
	w.silent = false
	w.watch(limit/2 + 2*lookEvery)
	w.run(time.Minute)
	w.are()
}

func TestWhoLooksForNetworks(t *testing.T) {
	for name, change := range map[string]func(w *world){
		"only a report":              func(w *world) { w.list.Cleanup.Remove = false },
		"the swarm is away":          func(w *world) { w.d.SetSwarmAway(true) },
		"a manager that acts not":    func(w *world) { w.list.Cleanup.Networks = nil },
		"the control service is old": func(w *world) { w.list.Cleanup.Networks = nil },
	} {
		w := acting(t)
		w.overlay("unused")
		change(w)
		w.watch(2 * limit)
		w.run(time.Minute)
		w.d.SetSwarmAway(false)
		w.are("unused")
		if got := w.state("unused"); name == "only a report" && got != control.CleanupDue || name != "only a report" && got != "" {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// A control service from before the networks refuses a report that has one, and an agent from before them would report what stands in its notes.
func TestTheWayBackFromNetworks(t *testing.T) {
	w := acting(t)
	w.overlay("gone")
	w.watch(limit)
	w.run(time.Minute)
	w.overlay("stays")
	w.run(lookEvery)
	kinds := func() (out string) {
		r := w.report()
		for _, f := range r.Found {
			out += f.Kind + " " + f.Name + ","
		}
		for _, one := range r.Removals {
			out += one.Kind + " " + one.Name + ","
		}
		return out
	}
	if got := kinds(); got != "network stays,network gone," {
		t.Fatal(got)
	}
	// An old control service, at once.
	named := w.list
	w.l.Take(w.other(true))
	if got := kinds(); got != "" {
		t.Error(got)
	}
	// An old agent reads the notes.
	raw, err := os.ReadFile(notesFile(w.dir))
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		Found    []control.FoundThing
		Removals []control.CleanupRemoval
	}
	if err := json.Unmarshal(raw, &old); err != nil || len(old.Found) != 0 || len(old.Removals) != 0 || old.Found == nil || old.Removals == nil {
		t.Errorf("%s %v", raw, err)
	}
	w.start()
	w.l.Take(named)
	if got := kinds(); got != "network stays,network gone," {
		t.Errorf("after a new start: %s", got)
	}
}

// When another node of the swarm cannot be asked, network counters pause without resetting and even due networks stay, while images and containers still clean up.
func TestKeepNetworks(t *testing.T) {
	w := acting(t)
	w.load(own + "web:1.0.1")
	w.load(own + "web:1.0.2")
	w.container("orphan", own+"web:1.0.2", map[string]string{labelID: id(99)})
	w.overlay("waiting-net")
	w.overlay("already-due")
	w.run(0)

	// Let already-due become due (without removing yet) and waiting-net accumulate half of limit.
	w.list.Cleanup.Remove = false
	w.watch(limit)
	if w.state("already-due") != control.CleanupDue {
		t.Fatalf("expected already-due to be due: %+v", w.report().Found)
	}
	w.overlay("fresh-net")
	w.watch(limit / 2)
	beforeFresh := int64(-1)
	for _, f := range w.report().Found {
		if f.Name == "fresh-net" {
			beforeFresh = f.UnusedForSeconds
		}
	}
	if beforeFresh <= 0 {
		t.Fatalf("expected fresh-net to have counted: %+v", w.report().Found)
	}

	// Now enable Remove, but set KeepNetworks: true.
	w.list.Cleanup.Remove = true
	w.list.Cleanup.KeepNetworks = true
	w.watch(2 * limit)
	w.run(time.Minute)

	// All networks stay, including already-due; fresh-net's counter stayed frozen (neither advanced nor reset).
	w.are("already-due", "fresh-net", "waiting-net")
	for _, f := range w.report().Found {
		if f.Name == "fresh-net" && f.UnusedForSeconds != beforeFresh {
			t.Errorf("fresh-net counter changed while KeepNetworks=true: got %d, want %d", f.UnusedForSeconds, beforeFresh)
		}
	}
	// Image and local orphan container were still removed!
	w.has(own+"web:1.0.1", false)
	if w.state("orphan") != "" {
		t.Errorf("expected orphan container to be removed despite KeepNetworks=true: %+v", w.report().Found)
	}

	// Once KeepNetworks becomes false, due networks are removed and fresh-net resumes from its frozen counter.
	w.list.Cleanup.KeepNetworks = false
	w.run(lookEvery)
	w.run(time.Minute)
	w.are("fresh-net")
	w.watch(limit/2 + 2*lookEvery)
	w.run(time.Minute)
	w.are()
}
