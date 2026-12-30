package server_test

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const usagePath = "/nodes/api/agent/container-usage"

// used is a container of the agent's report, with the labels of whose it is.
func used(name string, labels map[string]any) map[string]any {
	c := map[string]any{"id": strings.Repeat("a", 64), "name": name, "container": nil, "consumer": nil, "application": nil, "service": nil, "part": nil, "version": nil,
		"environment": nil, "instance": nil, "startedAt": "2026-01-05T07:00:00Z", "at": "2026-01-05T07:59:00Z", "endedAt": nil, "exitCode": nil, "cpuMs": 5, "disk": nil,
		"memory": map[string]any{"currentBytes": 5, "anonBytes": 5, "fileBytes": 0, "inUseBytes": 5, "highestAnonBytes": 5, "highestInUseBytes": 5, "peakBytes": 5,
			"limitBytes": nil, "kills": 0, "limitHits": 0, "outOfMemoryEvents": 0}}
	maps.Copy(c, labels)
	return c
}

// Every container has one pair that says whose it is, out of what the consumers say today.
func TestWhoseAContainerIs(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	references := map[int]string{1: "ws-1000364", 2: "ws-1000364 preparation", 3: "ended directories"}
	for n, reference := range references {
		put(t, e, cid(n), request(100, map[string]any{"reference": reference}))
	}
	put(t, e, cid(4), request(100, nil))
	if _, err := e.Pool.Exec(t.Context(), "UPDATE container SET consumer = 'qits-release', reference = 'qits-5432-c2' WHERE id = $1", cid(4)); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Pool.Exec(t.Context(), "UPDATE container SET consumer = 'qits-workspaces' WHERE id <> $1", cid(4)); err != nil {
		t.Fatal(err)
	}
	var got nodes.UsageOf
	e.Nodes.Usage = func(_ context.Context, u nodes.UsageOf) error { got = u; return nil }

	mine := func(n int) map[string]any { return map[string]any{"container": cid(n), "consumer": "label"} }
	want := []nodes.Owner{}
	var list []any
	add := func(kind, id, name string, labels map[string]any) {
		want, list = append(want, nodes.Owner{Kind: kind, ID: id}), append(list, used(name, labels))
	}
	add("deployment", "shop", "shop.1", map[string]any{"application": "shop", "service": "dev-shop"})
	add("workspace", "ws-1000364", "nodes-1", mine(1))
	add("workspace", "ws-1000364", "nodes-2", mine(2))
	add("other", "qits-workspaces ended directories", "nodes-3", mine(3))
	add("release", "qits-5432", "nodes-4", mine(4))
	add("other", "qits-release", "nodes-9", map[string]any{"container": cid(9), "consumer": "qits-release"}) // it is given up here
	add("other", "nodes mirror", "mirror", map[string]any{"part": "mirror"})
	add("other", "portainer", "portainer.1", map[string]any{"service": "portainer"})
	add("unknown", "somebodys", "somebodys", nil)
	e.Must(t, "", "PUT", usagePath, map[string]any{"node": nil, "containers": list}, nil, alpha.headers(t)...)
	if got.Node != "alpha" || got.NodeID != testkit.ID(1) || len(got.Owners) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i, owner := range want {
		if got.Owners[i] != owner {
			t.Errorf("%s: %+v, not %+v", got.Containers[i].Name, got.Owners[i], owner)
		}
	}
}

// One bad entry keeps nothing else back: neither the containers beside it nor the node.
func TestABadEntryIsLeftOut(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	var got nodes.UsageOf
	e.Nodes.Usage = func(_ context.Context, u nodes.UsageOf) error { got = u; return nil }
	node := func(at string) map[string]any {
		return map[string]any{"at": at, "cores": 2, "cpuMs": 1, "memoryBytes": 1, "usedBytes": 1, "readBytes": nil, "writeBytes": nil}
	}
	for name, c := range map[string]any{
		"an id that is none":    used("x", map[string]any{"id": "../etc"}),
		"no name":               used("", nil),
		"the future":            used("x", map[string]any{"at": "2036-01-05T07:59:00Z"}),
		"a figure below 0":      used("x", map[string]any{"cpuMs": -1}),
		"a disk below 0":        used("x", map[string]any{"disk": map[string]any{"readBytes": -1, "writeBytes": 0}}),
		"a name that is a book": used("x", map[string]any{"version": strings.Repeat("v", 256)}),
	} {
		t.Run(name, func(t *testing.T) {
			got = nodes.UsageOf{}
			body := map[string]any{"node": node("2026-01-05T07:59:00Z"), "containers": []any{used("before", nil), c, used("behind", map[string]any{"application": "shop"})}}
			e.Must(t, "", "PUT", usagePath, body, nil, alpha.headers(t)...)
			if len(got.Containers) != 2 || got.Containers[0].Name != "before" || got.Containers[1].Name != "behind" || got.Owners[1].ID != "shop" || got.Machine == nil {
				t.Errorf("passed on: %+v", got)
			}
		})
	}
	e.Must(t, "", "PUT", usagePath, map[string]any{"node": node("2036-01-05T07:59:00Z"), "containers": []any{used("x", nil)}}, nil, alpha.headers(t)...)
	if got.Machine != nil || len(got.Containers) != 1 {
		t.Errorf("a node of the future: %+v", got)
	}
}

func TestUsageIsRefused(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	sent := 0
	e.Nodes.Usage = func(context.Context, nodes.UsageOf) error { sent++; return nil }
	e.Refused(t, 400, "invalid-request", "", "PUT", usagePath, map[string]any{"node": nil, "containers": "none"}, alpha.headers(t)...)
	good := map[string]any{"node": nil, "containers": []any{used("x", nil)}}
	e.Refused(t, 401, "agent-refused", "", "PUT", usagePath, good, e.Agent(t, testkit.ID(1), "another")...)
	if sent != 0 {
		t.Errorf("%d were passed on", sent)
	}
	e.Nodes.Usage = func(context.Context, nodes.UsageOf) error { return errors.New("no answer") }
	e.Refused(t, 503, "unavailable", "", "PUT", usagePath, good, alpha.headers(t)...)
	e.Nodes.Usage = nil // a service that has no qits-observability
	e.Must(t, "", "PUT", usagePath, good, nil, alpha.headers(t)...)
}
