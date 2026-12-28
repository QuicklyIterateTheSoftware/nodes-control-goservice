package contracts_test

import (
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const mirrorImage = "registry.qits.example.org/qits/qits-mirror-node-go:" + testkit.MirrorVersion

// mirrored is what laptop's agent says of the mirror. client is nil for that of the runner.
func mirrored(now time.Time, manager string, client any) map[string]any {
	return map[string]any{
		"manager": manager, "state": "serves", "container": "qits-system-runner-mirror-0198c0de", "image": mirrorImage, "startedAt": now.Add(-10 * time.Minute), "client": client,
		"addresses": map[string]any{"git": "http://172.20.0.1:47380/git/", "packages": "http://172.20.0.1:47380/artifacts/registry/", "images": "http://172.21.0.1:47381"},
		"serves":    map[string]any{"git": true, "packages": true, "images": true}, "statusVolume": "qits-system-runner-node-git-0198c0de", "directory": "/srv/qits/mirror/githost",
		"replacement": nil, "failed": nil, "resets": map[string]any{"git": 0, "packages": 0, "images": 0}, "resetWaits": nil, "problem": nil,
	}
}

// mirrorStates are the provider states of the mirrors: laptop has one.
func mirrorStates(t *testing.T, laptop func() *docker) map[string]func() map[string]any {
	reported := func(manager string, client any) *docker {
		d := laptop()
		d.member = map[string]any{"mirror": mirrored(d.Clock.Now(), manager, client)}
		d.report(t)
		return d
	}
	switched := func() {
		d := reported("runner", nil)
		d.Must(t, testkit.Admin, "PUT", "/nodes/api/nodes/laptop/mirror", map[string]any{"manager": "agent"}, nil)
		if err := d.Nodes.TendMirrorClients(t.Context()); err != nil {
			t.Fatal(err)
		}
		d.member["mirror"] = mirrored(d.Clock.Now(), "agent", "dyn-node-mirror-1")
		d.report(t)
	}
	return map[string]func() map[string]any{
		"a node whose mirror the runner of qits-system has, asked by an admin": func() map[string]any {
			reported("runner", nil)
			return map[string]any{"authorization": admin, "node": "laptop"}
		},
		"a node whose mirror its agent has, asked by an admin": func() map[string]any {
			switched()
			return map[string]any{"authorization": admin, "node": "laptop"}
		},
		"a node whose mirror its agent has, asked by its agent": func() map[string]any {
			switched()
			return map[string]any{"agentToken": agent, "node": testkit.ID(2)}
		},
	}
}
