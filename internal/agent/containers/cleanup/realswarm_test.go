package cleanup

import (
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

// TestARealSwarmLetsNetworksGo is TestAnUnusedNetworkGoes with the Swarm of a real Docker, which has the image trial:1. docs/trials/swarm-trial.sh runs it in a virtual machine; it makes and removes
// networks, services and containers, so it is for nothing else.
func TestARealSwarmLetsNetworksGo(t *testing.T) {
	if os.Getenv("NODES_REAL_SWARM") == "" {
		t.Skip("NODES_REAL_SWARM is not set: see docs/trials/swarm-trial.sh")
	}
	const socket, image = "/var/run/docker.sock", "trial:1"
	c, ctx := engine.New(socket), t.Context()
	info, err := c.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if there, err := c.Services(ctx); err != nil || len(there) > 0 {
		t.Fatalf("this is no swarm for trials: %d services, %v", len(there), err)
	}
	patiently := func(what string, is func() bool) {
		t.Helper()
		for end := time.Now().Add(2 * time.Minute); !is(); time.Sleep(500 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not so: %s", what)
			}
		}
	}
	ids := map[string]string{}
	overlay := func(name string) {
		t.Helper()
		id, err := c.CreateNetwork(ctx, engine.NetworkSpec{Name: name, Driver: "overlay", Attachable: true,
			Labels: map[string]string{labelID: containers.MadeID(info.Swarm.Cluster.ID, containers.MadeNetwork, name)}})
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = id
		patiently(name+" is there", func() bool { _, err := c.Network(ctx, id); return err == nil })
	}
	container := func(name, network string, starts, stops bool) string {
		t.Helper()
		id, _, err := c.Create(ctx, engine.Spec{Name: name, Image: image, NetworkMode: network})
		if err != nil {
			t.Fatal(err)
		}
		if starts {
			if _, err := c.Start(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		if stops {
			if _, err := c.Stop(ctx, id, 5*time.Second); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	service := func(name string, networks ...string) engine.ServiceDocument {
		t.Helper()
		spec := engine.ServiceSpec{Name: name, Image: image}
		for _, n := range networks {
			spec.Networks = append(spec.Networks, engine.ServiceNetwork{Target: ids[n]})
		}
		doc, err := spec.Document()
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}

	for _, name := range []string{"unused", "asked-for", "runs", "stopped", "created", "service", "before", "direct"} {
		overlay(name)
	}
	container("one-that-runs", "runs", true, false)
	container("one-that-is-stopped", "stopped", true, true)
	container("one-that-never-ran", "created", false, false)
	lost := container("one-whose-network-goes", "direct", true, true)
	if _, _, err := c.CreateService(ctx, service("without-tasks", "service"), nil); err != nil { // 0 replicas
		t.Fatal(err)
	}
	if _, _, err := c.CreateService(ctx, service("updated", "before"), nil); err != nil {
		t.Fatal(err)
	}
	patiently("the service lets its first network go", func() bool {
		s, err := c.Service(ctx, "updated")
		if err != nil {
			return false
		}
		_, err = c.UpdateService(ctx, s.ID, s.Version, service("updated"), nil)
		return err == nil
	})

	// What the lists of a real Docker say, on which all of it rests.
	list, err := c.Containers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for name, network := range map[string]string{"one-that-runs": "runs", "one-that-is-stopped": "stopped", "one-that-never-ran": "created"} {
		i := slices.IndexFunc(list, func(c engine.Container) bool { return slices.Contains(c.Names, name) })
		if i < 0 || !slices.Contains(list[i].Networks, network) {
			t.Errorf("%s is not seen in the network %s: %+v", name, network, list)
		} else {
			t.Logf("%s, %s: networks %q", name, list[i].State, list[i].Networks)
		}
	}
	nodes, err := c.SwarmNodes(ctx)
	if err != nil || len(nodes) != 1 || nodes[0].UpdatedAt.IsZero() {
		t.Errorf("%+v %v", nodes, err)
	}

	// Docker alone: it refuses one that is in use, and says nothing of a stopped container.
	for _, name := range []string{"runs", "service"} {
		err := c.RemoveSwarmNetwork(ctx, ids[name])
		t.Logf("removal of %s: %v", name, err)
		if err == nil || engine.IsNotFound(err) {
			t.Errorf("Docker does not refuse to remove %s", name)
		}
		if _, err := c.Network(ctx, ids[name]); err != nil {
			t.Errorf("%s after a removal that was refused: %v", name, err)
		}
	}
	err = c.RemoveSwarmNetwork(ctx, ids["direct"])
	t.Logf("removal of one that a stopped container has: %v", err)
	if err == nil {
		_, err = c.Start(ctx, lost)
		t.Logf("start of that container: %v", err)
	}

	// The loop, by a clock of the test.
	w := &world{t: t, d: &enginetest.Engine{Socket: socket}, c: c, dir: t.TempDir(), now: time.Now(), list: listOf()}
	w.list.Cleanup.UnusedForSeconds, w.list.Cleanup.Networks = int64(limit/time.Second), []string{"asked-for"}
	w.start()
	w.run(0)
	w.watch(limit)
	due := func() (names []string) {
		for _, f := range w.report().Found {
			if f.State == control.CleanupDue {
				names = append(names, f.Kind+" "+f.Name)
			}
		}
		return names
	}
	if got := due(); !slices.Equal(got, []string{"network unused"}) {
		t.Fatalf("due are %q of %+v\n%s", got, w.report().Found, w.log.String())
	}
	w.run(time.Minute)
	patiently("the unused network is gone", func() bool { _, err := c.Network(ctx, ids["unused"]); return engine.IsNotFound(err) })
	for _, name := range []string{"asked-for", "runs", "stopped", "created", "service", "before"} {
		if _, err := c.Network(ctx, ids[name]); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if r := w.report(); len(r.Removals) != 1 || r.Removals[0].Name != "unused" || r.Removals[0].Problem != nil {
		t.Errorf("%+v\n%s", r.Removals, w.log.String())
	}
	if text := w.log.String(); !strings.Contains(text, "something unused was removed") {
		t.Error(text)
	}
}
