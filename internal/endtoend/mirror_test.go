package endtoend

import (
	"context"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// mirrorReady is the mirror's answer: that of the container that has its name.
func (n *node) mirrorReady(context.Context, string) (bool, string) {
	c, ok := n.d.Container(n.mirror())
	return ok && c.State.Running, "it does not run"
}

func (n *node) mirror() string { return "qits-system-runner-mirror-" + n.id()[:8] }

func (n *node) id() string {
	var id string
	if err := n.w.Pool.QueryRow(context.Background(), "SELECT id FROM node WHERE target_name = $1", n.name).Scan(&id); err != nil {
		return "00000000"
	}
	return id
}

// A node goes from the runner of qits-system to the agent and back, from the call of an admin to the containers.
func TestAMirrorIsSwitchedAndSwitchedBack(t *testing.T) {
	const old, image = "registry.qits.example.org/qits/qits-mirror-node-go:1", "registry.qits.example.org/qits/qits-mirror-node-go:" + testkit.MirrorVersion
	w := newWorld(t, "alpha")
	id8 := testkit.ID(1)[:8]
	name := "qits-system-runner-mirror-" + id8
	alpha := w.join("alpha", 4000, func(d *enginetest.Engine) {
		d.AddNetwork("qits-system-runner-leases-"+id8, "172.30.0.0/16")
		d.AddNetwork("qits-system-runner-build-"+id8, "172.31.0.0/16")
		d.Load(old, enginetest.Image{})
		d.Publish(image, enginetest.Image{Login: &enginetest.Login{Username: "dyn-node-mirror-1", Password: testkit.MirrorSecret}})
		c := engine.New(d.Socket)
		for name, labels := range map[string]map[string]string{"runner": {"qits.system.runner.process": testkit.ID(1), "qits.system.runner.version": "v1"}, name: {"qits.system.runner.mirror": "0123"}} {
			made, _, err := c.Create(t.Context(), engine.Spec{Name: name, Image: old, Labels: labels})
			if err == nil {
				_, err = c.Start(t.Context(), made)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	})
	docker := engine.New(alpha.d.Socket)
	type view struct {
		Manager  string
		Serves   bool
		Reported *struct {
			Manager, State string
			Image          *string
		}
	}
	see := func() (v view) { w.ask(200, "GET", "/nodes/api/nodes/alpha/mirror", nil, &v); return v }
	// The helpers of the agent end by themselves, and the runner answers the claim.
	step := func(is func() bool) func() bool {
		return func() bool {
			w.later(time.Second)
			for _, c := range alpha.d.Containers() {
				if c.State.Running && c.Config.Labels["qits.nodes.mirror.helper"] != "" {
					alpha.d.ExitIfRunning(c.ID, 0)
				}
				if strings.HasSuffix(c.Name, "-next") {
					_, _ = docker.CreateVolume(t.Context(), "qits-system-runner-mirror-guest-"+id8, map[string]string{"qits.system.runner.version": "v1", "qits.nodes.mirror.claim": c.ID[:12]})
				}
			}
			return is()
		}
	}
	w.until("the mirror of the runner is seen", step(func() bool { v := see(); return v.Reported != nil && v.Reported.Manager == "runner" && v.Serves }))
	before, _ := alpha.d.Container(name)

	w.ask(200, "PUT", "/nodes/api/nodes/alpha/mirror", map[string]any{"manager": "agent"}, nil)
	if err := w.Nodes.TendMirrorClients(t.Context()); err != nil {
		t.Fatal(err)
	}
	w.until("the agent has the mirror", step(func() bool {
		v := see()
		return v.Serves && v.Reported.Manager == "agent" && *v.Reported.Image == image
	}))
	if now, _ := alpha.d.Container(name); now.ID == before.ID {
		t.Error("it is the container of the runner")
	}

	w.ask(200, "PUT", "/nodes/api/nodes/alpha/mirror", map[string]any{"manager": "runner"}, nil)
	w.until("the agent has let it go", step(func() bool { v := see(); return v.Reported.State == "absent" }))
	if err := w.Nodes.TendMirrorClients(t.Context()); err != nil || len(w.MirrorClients.Live()) != 0 {
		t.Errorf("%v, and the clients %q", err, w.MirrorClients.Live())
	}
}
