package server_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// noSpace is a refusal for want of memory, as the service reads it.
type noSpace struct {
	Code, Message      string
	Node               *string
	Nodes              []string
	FreeMemoryNeededMb *int64
}

func refusedMemory(t *testing.T, e *testkit.Env, caller, method, path string, body any) (p noSpace) {
	t.Helper()
	status, _, raw := e.Call(t, caller, method, path, body)
	if err := json.Unmarshal(raw, &p); err != nil || status != 409 {
		t.Fatalf("%s %s: %d %s", method, path, status, raw)
	}
	return p
}

// Who was refused compares the number in the answer with freeMemoryMb of the stream, and is let in when that is enough: a raise
// needs only what is more than the container has.
func TestTheMemoryThatARefusedOneWaitsFor(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha, beta := withDocker(t, e, 1, "alpha", 8000), withDocker(t, e, 2, "beta", 1000)
	node := testkit.ID(1)
	onAlpha := map[string]any{"node": "alpha"}
	has(e, t, releases, cid(1), request(2000, onAlpha))
	has(e, t, workspaces, cid(2), request(5000, onAlpha))
	alpha.take(t)
	alpha.containers = []any{reported(cid(1), 1, "running", limited(2000, 1)), reported(cid(2), 1, "running", limited(5000, 1))}
	alpha.report(t)
	s := listen(t, e, e.URL, releases).ready()
	needs := func(p noSpace, where *string, mb int64) {
		t.Helper()
		if p.Code != "no-space" || p.FreeMemoryNeededMb == nil || *p.FreeMemoryNeededMb != mb || (p.Node == nil) != (where == nil) || p.Node != nil && *p.Node != *where {
			raw, _ := json.Marshal(p)
			t.Errorf("%s, want %d MiB", raw, mb)
		}
	}
	raise := func(mb int) noSpace {
		t.Helper()
		return refusedMemory(t, e, releases, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": mb})
	}
	needs(raise(6000), &node, 4000)
	needs(refusedMemory(t, e, releases, "PUT", containersPath+"/"+cid(1), request(6000, nil)), &node, 4000) // another generation
	needs(refusedMemory(t, e, releases, "PUT", containersPath+"/"+cid(3), request(1500, onAlpha)), &node, 1500)
	needs(refusedMemory(t, e, releases, "PUT", containersPath+"/"+cid(3), request(1500, nil)), nil, 1500) // on whichever node

	// The other container ends: 6000 are free, which is never the whole new limit of 6000 and more than what it needs.
	if !s.free(node, 1000)("") {
		t.Fatalf("%v", s.rows)
	}
	alpha.containers = []any{reported(cid(1), 1, "running", limited(2000, 1)), reported(cid(2), 1, "exited", nil)}
	alpha.free(t, 6000) // the machine itself has less now
	alpha.report(t)
	s.until("enough for the raise", s.free(node, 4000))
	e.Must(t, releases, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": 6000}, nil)

	// A start needs all of it.
	needs(refusedMemory(t, e, workspaces, "POST", containersPath+"/"+cid(2)+"/start", nil), &node, 5000)
	beta.report(t)
}

// A node whose list is full has memory, so nobody may wait for that.
func TestAFullListIsNoWantOfMemory(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	withDocker(t, e, 1, "alpha", 100000)
	large := func(kib int) map[string]any {
		return request(100, map[string]any{"environment": map[string]any{"LARGE": strings.Repeat("x", kib<<10)}})
	}
	full := false
	for n := 1; n < 100 && !full; n++ {
		status, _, raw := e.Call(t, releases, "PUT", containersPath+"/"+cid(n), large(100))
		var p noSpace
		_ = json.Unmarshal(raw, &p)
		switch {
		case status == 201:
		case status == 409 && p.Code == "too-large" && p.FreeMemoryNeededMb == nil && !strings.Contains(p.Message, "no space"):
			full = true
		default:
			t.Fatalf("%d: %d %.300s", n, status, raw)
		}
	}
	if !full {
		t.Fatal("the list is never full")
	}
	has(e, t, releases, cid(1), request(100, nil))
	has(e, t, releases, cid(98), large(90))
	if p := refusedMemory(t, e, releases, "PUT", containersPath+"/"+cid(1), large(100)); p.Code != "too-large" {
		t.Errorf("another generation: %+v", p)
	}
}

// A request that only some nodes can take waits for the memory of these, and for that of no other one (nodes-94).
func TestARefusalThatOnlySomeNodesCanEnd(t *testing.T) {
	for _, c := range []struct {
		what  string
		has   func(m *machine)
		lacks func(m *machine)
		body  map[string]any
	}{
		{"kvm", func(m *machine) { m.docker.(map[string]any)["kvm"] = true }, func(*machine) {}, map[string]any{"devices": []string{"/dev/kvm"}}},
		{"directories", func(*machine) {}, func(m *machine) { m.old = true }, mounting(directory("/srv/qits/a", "/data"))},
		{"abilities", func(m *machine) { m.abilities = []string{"tmpfs"} }, func(*machine) {}, map[string]any{"tmpfs": []any{map[string]any{"path": "/tmp", "sizeMb": 64}}}},
	} {
		t.Run(c.what, func(t *testing.T) {
			e := testkit.Start(t)
			e.Sync(t, "alpha", "beta", "gamma")
			alpha, beta, gamma := withDocker(t, e, 1, "alpha", 8000), withDocker(t, e, 2, "beta", 1000), withDocker(t, e, 3, "gamma", 1200)
			c.lacks(alpha)
			c.has(beta)
			c.lacks(gamma)
			for _, m := range []*machine{alpha, beta, gamma} {
				m.report(t)
			}
			refused := func(when string, needed int64, node string, nodes ...string) {
				t.Helper()
				p := refusedMemory(t, e, ofQits, "PUT", containersPath+"/"+cid(1), request(int(needed), c.body))
				if p.Code != "no-space" || p.FreeMemoryNeededMb == nil || *p.FreeMemoryNeededMb != needed || p.Node == nil || *p.Node != node || !slices.Equal(p.Nodes, nodes) {
					raw, _ := json.Marshal(p)
					t.Errorf("%s: %s", when, raw)
				}
			}
			refused("beta alone", 1500, testkit.ID(2))
			if c.what == "kvm" { // which is not known while Docker does not answer
				was := beta.docker
				beta.docker = nil
				beta.report(t)
				refused("beta without Docker", 1500, testkit.ID(2))
				beta.docker = was
				beta.report(t)
			}
			gamma.old = false
			c.has(gamma)
			gamma.report(t)
			refused("two of three", 1500, testkit.ID(3), testkit.ID(3), testkit.ID(2)) // the one with the most free memory first
			e.Clock.Add(61 * time.Second)
			alpha.free(t, 8000)
			alpha.report(t)
			if c.what == "abilities" { // alpha could take it once its agent is updated
				refusedContainer(t, e, "node-unfit", cid(1), request(500, c.body))
				return
			}
			refused("both are away", 500, testkit.ID(2), testkit.ID(2), testkit.ID(3))
		})
	}
}

// The first of the nodes is one that can ever have so much.
func TestARefusalNamesALargeEnoughNodeFirst(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta", "gamma")
	kvm := map[string]any{"devices": []string{"/dev/kvm"}}
	withDocker(t, e, 1, "alpha", 8000)
	for n, m := range []*machine{withDocker(t, e, 2, "beta", 2000), withDocker(t, e, 3, "gamma", 6000)} {
		m.docker.(map[string]any)["kvm"] = true
		m.report(t)
		if n == 1 {
			has(e, t, releases, cid(9), request(5000, map[string]any{"node": "gamma"}))
		}
	}
	p := refusedMemory(t, e, releases, "PUT", containersPath+"/"+cid(1), request(4000, kvm))
	if p.Node == nil || *p.Node != testkit.ID(3) || !slices.Equal(p.Nodes, []string{testkit.ID(3), testkit.ID(2)}) {
		t.Errorf("%+v", p)
	}
}

// When no node can take it at all, there is no memory to wait for.
func TestARequestThatNoNodeCanTake(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	alpha.old = true
	alpha.report(t)
	for _, body := range []map[string]any{{"devices": []string{"/dev/kvm"}}, mounting(directory("/srv/qits/a", "/data"))} {
		if p := refusedMemory(t, e, ofQits, "PUT", containersPath+"/"+cid(1), request(100, body)); p.Code != "node-unfit" || !strings.Contains(p.Message, "no other node can take it either") {
			t.Errorf("%+v", p)
		}
	}
}
