package server_test

import (
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// noSpace is a refusal for want of memory, as the service reads it.
type noSpace struct {
	Code, Message      string
	Node               *string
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
