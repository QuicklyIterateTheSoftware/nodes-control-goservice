package contracts_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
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
	// able has laptop's agent do runs, at the service whose agents remove.
	able := func() *docker {
		d := laptop()
		d.member = map[string]any{"abilities": []any{"cleanup-run"}, "cleanup": unused(d.Clock.Now())}
		d.report(t)
		d.now.Store(d.removes)
		return d
	}
	byAdmin := func() map[string]any { return map[string]any{"authorization": admin, "node": "laptop"} }
	return map[string]func() map[string]any{
		"a node that cleans up on request, asked by an admin for a dry run": func() map[string]any {
			able().cleansOnRequest(t)
			return byAdmin()
		},
		"a node that cleans up on request, asked by an admin to remove": func() map[string]any {
			able().cleansOnRequest(t)
			return byAdmin()
		},
		"a node that was cleaned up on request, asked by an admin": func() map[string]any {
			d := able()
			now := d.Clock.Now()
			for i, r := range []struct {
				state             string
				remove            bool
				due, bytes        int
				removed, freed    int
				failed            int
				looked, ended, no any
			}{
				{"running", true, 2, 209719296, 1, 4096, 0, now, nil, nil},
				{"stopped", true, 0, 0, 0, 0, 0, nil, now, "the agent of the node did not take it up within 2 minutes"},
				{"done", true, 3, 419434496, 2, 209719296, 1, now, now, nil},
				{"done", false, 3, 419434496, 0, 0, 0, now, now, nil},
			} {
				d.Exec(t, `INSERT INTO cleanup_run (id, node_id, remove, unused_for_seconds, asked_by, asked_at, state, looked_at, things, due_count, due_bytes, removed, freed_bytes, failed, ended_at, problem)
					VALUES ($1, $2, $3, 3600, 'somebody', $4, $5, $6, '[]', $7, $8, $9, $10, $11, $12, $13)`,
					aRun[:len(aRun)-1]+string(rune('1'+i)), testkit.ID(2), r.remove, now.Add(-time.Duration(i)*time.Hour), r.state, r.looked, r.due, r.bytes, r.removed, r.freed, r.failed, r.ended, r.no)
			}
			return byAdmin()
		},
		"a node that cleans up already, asked by an admin": func() map[string]any {
			able().asked(t)
			return byAdmin()
		},
		"a node whose agent only reports what is unused, asked by an admin": func() map[string]any {
			d := able()
			d.now.Store(d.usual)
			return byAdmin()
		},
		"a node whose agent cannot clean up on request yet, asked by an admin": func() map[string]any {
			reported()
			return byAdmin()
		},
		"a clean-up that was asked for, asked by the agent of its node": func() map[string]any {
			able().asked(t)
			return map[string]any{"agentToken": agent, "node": testkit.ID(2), "run": aRun}
		},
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

const aRun = "0f100000-0000-4000-8000-000000000001"

// asked has somebody have asked for a run that removes.
func (d *docker) asked(t *testing.T) {
	d.Exec(t, "INSERT INTO cleanup_run (id, node_id, remove, unused_for_seconds, asked_by, asked_at, state, things) VALUES ($1, $2, true, 3600, 'somebody', $3, 'asked', '[]')",
		aRun, testkit.ID(2), d.Clock.Now())
}

// cleansOnRequest has laptop take up runs while this state lasts: it has looked, and removes nothing yet.
func (d *docker) cleansOnRequest(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	d.leave = cancel
	agent, err := d.remover.Authenticate(ctx, testkit.Sign(t, "laptop", d.Claims(testkit.ID(2))), func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	const image = "registry.qits.example.org/qits/"
	now := d.Clock.Now()
	raw, err := json.Marshal(map[string]any{
		"agentVersion": testkit.AgentVersion, "sealingKey": d.key, "revision": 0, "docker": map[string]any{"version": "29.1", "swarm": "worker", "kvm": false, "architecture": "amd64"},
		"containers": []any{}, "volumes": []any{}, "directories": true, "abilities": []any{"cleanup-run"}, "cleanup": unused(now),
	})
	var report apigen.AgentContainerReport
	if err == nil {
		err = json.Unmarshal(raw, &report)
	}
	if err != nil {
		t.Fatal(err)
	}
	own := func(bytes int64) *int64 { return &bytes }
	things := []apigen.CleanupDueThing{
		{Kind: apigen.CleanupKindContainer, ID: "4" + imageHash[1:], Name: "nodes-" + otherID, OwnBytes: own(4096), UnusedForSeconds: 7200},
		{Kind: apigen.CleanupKindImage, ID: "sha256:" + imageHash, Name: image + "example:1", OwnBytes: own(209715200), UnusedForSeconds: 90000},
		{Kind: apigen.CleanupKindImage, ID: "sha256:5" + imageHash[1:], Name: image + "another:1", OwnBytes: nil, UnusedForSeconds: 5400},
	}
	go func() {
		tag := ""
		for {
			list, err := d.remover.Wanted(ctx, agent, tag, nodes.MaxWait)
			if err != nil {
				return // the state was left
			}
			if list == nil {
				continue
			}
			tag = list.Tag
			run := list.List.Cleanup.Run
			if run == nil {
				continue
			}
			state := apigen.CleanupRunStateDone
			if run.Remove {
				state = apigen.CleanupRunStateRunning
			}
			report.Cleanup.Run = &apigen.ReportedCleanupRun{ID: run.ID, State: state, LookedAt: &now, Things: things, Removed: 0, FreedBytes: 0, Failed: 0, Problem: nil}
			if _, err := d.remover.ReportContainers(ctx, agent, report); err != nil {
				return
			}
		}
	}()
}
