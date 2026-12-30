package nodes_test

import (
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func TestServiceTaskDeployment(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "mgr")
	e.Join(t, "mgr", "mgr")

	const (
		swarmID   = "swarm135abcdef0123456789"
		mgrSID    = "mgrnode13500000000000001"
		serviceID = "0e135000-0000-4000-8000-000000000001"
		image     = "registry.example.org/app:1"
	)
	report := func(services []any) {
		t.Helper()
		e.Must(t, "", "PUT", "/nodes/api/agent/containers", map[string]any{
			"agentVersion":      testkit.AgentVersion,
			"sealingKey":        testkit.Key("mgr-seal"),
			"revision":          0,
			"docker":            map[string]any{"version": "29.1", "swarm": "manager", "kvm": false, "architecture": "amd64", "swarmNodeId": mgrSID},
			"containers":        []any{},
			"volumes":           []any{},
			"volumeNames":       []any{},
			"containerNetworks": []any{},
			"taskContainers":    []any{},
			"swarm": map[string]any{
				"id":          swarmID,
				"managers":    1,
				"upstreamDns": []any{"192.0.2.53"},
				"revision":    0,
				"unmanaged":   []any{},
				"abilities":   []any{"compare", "existing-secret", "healthy-since", "image-here", "live", "service-logs"},
				"nodes": []any{map[string]any{
					"id": mgrSID, "hostname": "mgr.example.org", "role": "manager", "state": "ready", "availability": "active", "changedAt": e.Clock.Now(),
				}},
				"services": services,
			},
		}, nil, e.Agent(t, testkit.ID(1), "mgr")...)
	}

	// Register swarm and create a service.
	report([]any{})
	e.Must(t, testkit.Admin, "PUT", "/nodes/api/services/"+serviceID, map[string]any{
		"consumer":   "qits-deployments",
		"swarm":      "mgr",
		"name":       "dev-app",
		"deployment": "dep-1",
		"replicas":   1,
		"image":      image,
	}, nil)

	getService := func() (apigen.Service, map[string]any) {
		t.Helper()
		var raw json.RawMessage
		e.Must(t, testkit.Admin, "GET", "/nodes/api/services/"+serviceID, nil, &raw)
		var svc apigen.Service
		if err := json.Unmarshal(raw, &svc); err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		return svc, doc
	}

	svcReport := func(tasks []any) []any {
		return []any{map[string]any{
			"id": serviceID, "name": "dev-app", "consumer": "qits-deployments", "generation": 1,
			"state": "running", "problem": nil, "image": image, "replicas": 1, "running": 1,
			"update": nil, "inspectHash": nil, "result": nil, "tasks": tasks,
		}}
	}

	// 1. Report tasks with deployment set (two deployments sharing the same image), null, and omitted (older agent).
	report(svcReport([]any{
		map[string]any{
			"id": "t1", "slot": 1, "nodeId": mgrSID, "wanted": "running", "state": "running",
			"since": e.Clock.Now(), "error": nil, "exitCode": nil, "image": image, "container": "c1", "deployment": "dep-1",
		},
		map[string]any{
			"id": "t2", "slot": 1, "nodeId": mgrSID, "wanted": "shutdown", "state": "failed",
			"since": e.Clock.Now(), "error": nil, "exitCode": 1, "image": image, "container": "c2", "deployment": "dep-2",
		},
		map[string]any{
			"id": "t3", "slot": 2, "nodeId": mgrSID, "wanted": "running", "state": "running",
			"since": e.Clock.Now(), "error": nil, "exitCode": nil, "image": image, "container": "c3", "deployment": nil,
		},
		map[string]any{
			"id": "t4", "slot": 3, "nodeId": mgrSID, "wanted": "running", "state": "running",
			"since": e.Clock.Now(), "error": nil, "exitCode": nil, "image": image, "container": "c4",
			// deployment intentionally omitted (older agent before nodes-135)
		},
	}))

	svc, doc := getService()
	if len(svc.Tasks) != 4 {
		t.Fatalf("expected 4 tasks, got %d", len(svc.Tasks))
	}
	checkDep := func(idx int, want *string) {
		t.Helper()
		got := svc.Tasks[idx].Deployment
		if (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Errorf("task %d: deployment = %v, want %v", idx, got, want)
		}
	}
	dep1, dep2 := "dep-1", "dep-2"
	checkDep(0, &dep1)
	checkDep(1, &dep2)
	checkDep(2, nil)
	checkDep(3, nil)

	// Verify wire JSON always includes "deployment" key on ServiceTask (even when null).
	rawTasks := doc["tasks"].([]any)
	for i, rt := range rawTasks {
		m := rt.(map[string]any)
		if _, ok := m["deployment"]; !ok {
			t.Errorf("task %d missing required deployment key in JSON", i)
		}
	}

	// 2. Sanitization: newlines/control chars collapsed and length capped at 200.
	longDep := "dep-\n" + strings.Repeat("a", 250)
	report(svcReport([]any{
		map[string]any{
			"id": "t5", "slot": 1, "nodeId": mgrSID, "wanted": "running", "state": "running",
			"since": e.Clock.Now(), "error": nil, "exitCode": nil, "image": image, "container": "c5", "deployment": longDep,
		},
	}))
	svc, _ = getService()
	if len(svc.Tasks) != 1 || svc.Tasks[0].Deployment == nil {
		t.Fatalf("expected 1 task with sanitized deployment, got %+v", svc.Tasks)
	}
	got := *svc.Tasks[0].Deployment
	if strings.Contains(got, "\n") || len(got) > 200 {
		t.Errorf("deployment not sanitized: len=%d val=%q", len(got), got)
	}
}
