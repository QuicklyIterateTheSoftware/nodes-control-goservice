package nodes_test

import (
	"errors"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func measured(cores int32) apigen.AgentResources {
	return apigen.AgentResources{
		Memory: apigen.MemoryUsage{TotalBytes: 100, AvailableBytes: 60, UsedBytes: 40}, Cpu: apigen.CpuUsage{Cores: cores, BusyPercent: nil},
		FileSystems: []apigen.FileSystemUsage{{MountPoint: "/", SizeBytes: 10, UsedBytes: 4, AvailableBytes: 5}}, UnmeasurableMountPoints: []string{},
	}
}

// Values of the signer before, which arrive after a new join, are refused and not stored.
func TestResourcesOfTheSignerBefore(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "box")
	e.Join(t, "box", "box")
	agent, err := e.Nodes.Authenticate(t.Context(), testkit.Sign(t, "box", e.Claims(testkit.ID(1))), func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	e.Join(t, "box", "another box")
	if err := e.Nodes.PutResources(t.Context(), agent, measured(2)); !errors.Is(err, nodes.ErrAgentRefused) {
		t.Fatalf("stored, with %v", err)
	}
	list, err := e.Nodes.Resources(t.Context())
	if err != nil || len(list) != 1 || list[0].State != apigen.NodeResourcesStateMissing {
		t.Fatalf("%+v %v", list, err)
	}
}

// The values are in the database: the other task of a deployment answers with them. Their age is by the clock of
// the task that answers.
func TestResourcesOfAnotherTask(t *testing.T) {
	e := testkit.Start(t)
	other := nodes.New(&nodes.Nodes{Pool: e.Pool, Targets: e.System, Network: nodes.Default, Domain: testkit.Domain,
		Now: e.Clock.Now, Random: e.Random, Log: e.Nodes.Log})
	e.Sync(t, "box")
	e.Join(t, "box", "box")
	agent, err := e.Nodes.Authenticate(t.Context(), testkit.Sign(t, "box", e.Claims(testkit.ID(1))), func(string) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Nodes.PutResources(t.Context(), agent, measured(3)); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		after time.Duration
		state apigen.NodeResourcesState
		age   int64
	}{
		{0, apigen.NodeResourcesStateCurrent, 0},
		{59*time.Second + 999*time.Millisecond, apigen.NodeResourcesStateCurrent, 59},
		{time.Minute, apigen.NodeResourcesStateCurrent, 60},
		{time.Minute + time.Millisecond, apigen.NodeResourcesStateOutOfDate, 60},
		{-time.Minute, apigen.NodeResourcesStateCurrent, 0}, // a clock that went back
	} {
		e.Clock.Set(time.Date(2026, 1, 5, 8, 0, 0, 0, time.UTC).Add(c.after))
		list, err := other.Resources(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if r := list[0]; r.State != c.state || *r.AgeSeconds != c.age || r.Cpu.Cores != 3 {
			t.Errorf("after %s: %s, %d s", c.after, r.State, *r.AgeSeconds)
		}
	}
}
