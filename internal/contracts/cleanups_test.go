package contracts_test

import (
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// unused is what laptop's agent says of its cleanup: one thing of each state, and removals of each kind.
func unused(now time.Time) map[string]any {
	thing := func(kind, id, name, state string, size, own any, seconds int) any {
		return map[string]any{"kind": kind, "id": id, "name": name, "sizeBytes": size, "ownBytes": own, "state": state, "unusedForSeconds": seconds}
	}
	const image = "registry.qits.example.org/qits/"
	return map[string]any{
		"lookedAt": now.Add(-4 * time.Minute),
		"found": []any{
			thing("image", "sha256:"+imageHash, image+"example:1", "due", 734003200, 209715200, 90000),
			thing("image", "sha256:1"+imageHash[1:], image+"example:3", "in-use", 734003200, 209715200, 0),
			thing("image", "sha256:2"+imageHash[1:], image+"other:7", "newest", 104857600, nil, 90000),
			thing("image", "sha256:3"+imageHash[1:], image+"example:2", "previous", 734003200, 209715200, 604800),
			thing("container", "4"+imageHash[1:], "nodes-"+otherID, "waiting", 4096, 4096, 1200),
			thing("network", "n5tw0rk9m3c7r5b8n4d6f0ghw", "example-net", "in-use", nil, nil, 0),
		},
		"others": map[string]any{"mirrored": map[string]any{"count": 4, "sizeBytes": 1073741824}, "foreign": map[string]any{"count": 2, "sizeBytes": 536870912}},
		"removals": []any{
			map[string]any{"id": "0f000000-0000-4000-8000-000000000004", "kind": "network", "name": "removed-net", "at": now.Add(-30 * time.Minute), "freedBytes": nil, "problem": nil},
			map[string]any{"id": "0f000000-0000-4000-8000-000000000003", "kind": "image", "name": image + "example:0", "at": now.Add(-time.Hour), "freedBytes": 209715200, "problem": nil},
			map[string]any{"id": "0f000000-0000-4000-8000-000000000002", "kind": "container", "name": "nodes-" + containerID, "at": now.Add(-2 * time.Hour), "freedBytes": nil, "problem": nil},
			map[string]any{"id": "0f000000-0000-4000-8000-000000000001", "kind": "image", "name": image + "another:1", "at": now.Add(-3 * time.Hour), "freedBytes": nil,
				"problem": "conflict: unable to delete the image, as another one is made from it"},
		},
	}
}

const imageHash = "8f434346648f6b96df89dda901c5176b10a6d83961dd3c1ac88b59b2dc327aa4"

// cleanupStates are the provider states of the cleanup. laptop reports what is unused, and nobody else does.
func cleanupStates(t *testing.T, laptop func() *docker) map[string]func() map[string]any {
	reported := func() {
		d := laptop()
		d.member = map[string]any{"cleanup": unused(d.Clock.Now())}
		d.report(t)
	}
	return map[string]func() map[string]any{
		"a node with unused images, asked by an admin": func() map[string]any {
			reported()
			return map[string]any{"authorization": admin, "node": "laptop"}
		},
		"a node with unused images, asked by its agent": func() map[string]any {
			reported()
			return map[string]any{"agentToken": agent, "node": testkit.ID(2)}
		},
	}
}
