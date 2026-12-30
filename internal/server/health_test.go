package server_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

type nodeHealth struct {
	Since    time.Time
	Reason   string
	Problems []struct{ Check, Problem string }
}

func healthOf(t *testing.T, e *testkit.Env, n int) *nodeHealth {
	t.Helper()
	var all []struct {
		ID     string
		Health *nodeHealth
	}
	e.Must(t, "qits:agent", "GET", "/nodes/api/nodes", nil, &all)
	for _, node := range all {
		if node.ID == testkit.ID(n) {
			return node.Health
		}
	}
	t.Fatalf("node %d is not there", n)
	return nil
}

// reportsHealth has the agent say what is wrong. With nil it does not know the field.
func (m *machine) reportsHealth(t *testing.T, problems ...any) {
	t.Helper()
	body := m.body()
	if problems != nil {
		body["health"] = problems
	}
	m.Must(t, "", "PUT", wantedPath, body, nil, m.headers(t)...)
}

func diskFull() any {
	return map[string]any{"check": "disk", "problem": "the disk has 1 GiB free"}
}

// A node whose check fails gets nothing new and says why; what runs there goes on, and it ends with the next good report (nodes-145).
func TestANodeIsUnwell(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	withDocker(t, e, 2, "beta", 1000)
	put(t, e, cid(1), request(100, map[string]any{"node": "alpha"}))
	put(t, e, cid(2), request(100, map[string]any{"node": "alpha"}))
	stopped := put(t, e, cid(3), request(100, map[string]any{"node": "alpha"}))
	e.Must(t, testkit.Admin, "POST", containersPath+"/"+stopped.ID+"/stop", nil, nil)
	alpha.runs(t)
	if h := healthOf(t, e, 1); h != nil {
		t.Fatalf("an agent that says nothing of its health: %+v", h)
	}

	if _, err := e.Pool.Exec(t.Context(), "DELETE FROM untold"); err != nil {
		t.Fatal(err)
	}
	alpha.reportsHealth(t, diskFull())
	if n := count(t, e, "untold"); n != 1 {
		t.Errorf("%d changes to tell, not 1: a page that is open shows it only then", n)
	}
	h := healthOf(t, e, 1)
	if h == nil || len(h.Problems) != 1 || h.Problems[0].Check != "disk" || h.Reason != "the disk has 1 GiB free" {
		t.Fatalf("the reason: %+v", h)
	}
	if text := refusedContainer(t, e, "node-unfit", cid(4), request(100, map[string]any{"node": "alpha"})); !strings.Contains(text, "1 GiB free") {
		t.Errorf("the refusal says no reason: %s", text)
	}
	if c := put(t, e, cid(5), request(100, nil)); c.Node.Target != "beta" {
		t.Errorf("without a name it went to %s", c.Node.Target)
	}
	if text := refusedContainer(t, e, "no-space", cid(6), request(2000, nil)); !strings.Contains(text, "alpha takes nothing new") {
		t.Errorf("no-space does not say it: %s", text)
	}
	e.Refused(t, 409, "node-unfit", testkit.Admin, "POST", containersPath+"/"+stopped.ID+"/start", nil)
	refusedContainer(t, e, "node-unfit", cid(1), request(100, map[string]any{"image": "alpine:4"})) // a new generation would end the one that runs

	// What runs goes on: nothing of the list is another, and its memory can change.
	for _, c := range alpha.take(t).Containers {
		if want := map[bool]string{true: "stopped", false: "running"}[c.ID == stopped.ID]; c.Wanted != want || c.Generation != 1 {
			t.Errorf("%s is %s in generation %d", c.ID, c.Wanted, c.Generation)
		}
	}
	refusedContainer(t, e, "node-unfit", cid(2), request(200, nil)) // that is a new generation too
	var c container
	e.Must(t, testkit.Admin, "PUT", containersPath+"/"+cid(2)+"/memory", map[string]any{"memoryMb": 200}, &c)
	if c.MemoryMb != 200 || c.Generation != 1 {
		t.Errorf("more memory: %d MiB, generation %d", c.MemoryMb, c.Generation)
	}

	// The time stays while the same check fails, also with another text.
	e.Clock.Add(20 * time.Second)
	alpha.reportsHealth(t, map[string]any{"check": "disk", "problem": "the disk has 0 GiB free"})
	if now := healthOf(t, e, 1); now == nil || !now.Since.Equal(h.Since) || now.Problems[0].Problem != "the disk has 0 GiB free" {
		t.Errorf("later: %+v, was since %s", now, h.Since)
	}

	alpha.reportsHealth(t, []any{}...)
	if h := healthOf(t, e, 1); h != nil {
		t.Errorf("it is well again: %+v", h)
	}
	if c := put(t, e, cid(4), request(100, map[string]any{"node": "alpha"})); c.Node.Target != "alpha" {
		t.Errorf("it is on %s", c.Node.Target)
	}
}

// All nodes are unwell: that is no-space, as there is something to wait for. A Docker that is silent has its reason too.
func TestNoNodeIsWell(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	alpha.reportsHealth(t, diskFull())
	refusedContainer(t, e, "no-space", cid(1), request(100, nil))
	alpha.docker = nil
	alpha.report(t)
	if h := healthOf(t, e, 1); h == nil || len(h.Problems) != 1 || h.Problems[0].Check != "docker" {
		t.Errorf("a silent Docker: %+v", h)
	}
	alpha.docker = map[string]any{"version": "29.1", "swarm": "none", "kvm": false, "architecture": "amd64"}
	alpha.report(t)
	if h := healthOf(t, e, 1); h != nil {
		t.Errorf("it is back: %+v", h)
	}
}

// Who listens hears of it: no memory is free there, and why.
func TestTheStreamSaysThatANodeIsUnwell(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	s := listen(t, e, e.URL, testkit.Admin).ready()
	alpha.reportsHealth(t, diskFull())
	s.until("the node is unwell", func(string) bool {
		n, ok := s.rows[testkit.ID(1)]
		return ok && n.FreeMemoryMb == nil && strings.Contains(string(n.Health), `"check":"disk"`)
	})
	alpha.report(t)
	s.until("it is well", func(string) bool {
		n := s.rows[testkit.ID(1)]
		return n.FreeMemoryMb != nil && n.Health == nil
	})
}

// The one node that can take it at all is unwell: that is worth to wait for, although the agent of the other one will never do.
func TestTheOnlyNodeThatCanTakeItIsUnwell(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	alpha.abilities = []string{"tmpfs"}
	withDocker(t, e, 2, "beta", 4000)
	alpha.reportsHealth(t, diskFull())
	refusedContainer(t, e, "no-space", cid(1), request(100, map[string]any{"tmpfs": []any{map[string]any{"path": "/work", "sizeMb": 10}}}))
}

// Another machine joins under the name of a node, and its Docker is slow: nothing goes there by what the old one had said, above all no secret sealed for its key.
// The same machine that joins again keeps what is known of it.
func TestAnotherMachineJoinsAndItsDockerIsSlow(t *testing.T) {
	secret := request(100, map[string]any{"node": "alpha", "secrets": map[string]string{"PASSWORD": "x"}})
	for name, another := range map[string]bool{"another": true, "the same": false} {
		t.Run(name, func(t *testing.T) {
			e := testkit.Start(t)
			e.Sync(t, "alpha")
			alpha := withDocker(t, e, 1, "alpha", 4000)
			put(t, e, cid(2), request(100, map[string]any{"node": "alpha"}))
			if another {
				alpha.name = "alpha-new"
			}
			e.Join(t, "alpha", alpha.name)
			alpha.free(t, 4000)
			alpha.take(t) // it calls, and has nothing to report yet
			if !another {
				put(t, e, cid(1), secret)
				return
			}
			refusedContainer(t, e, "node-unfit", cid(1), secret)
			refusedContainer(t, e, "node-unfit", cid(2), secret) // one that has its place there
			alpha.report(t)
			put(t, e, cid(1), secret)
		})
	}
}
