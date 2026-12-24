package nodes_test

import (
	"context"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/system"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func eventually(t *testing.T, what string, holds func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !holds(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal(what)
		}
	}
}

func TestKeepSynced(t *testing.T) {
	e := testkit.Start(t)
	ctx, stop := context.WithCancel(t.Context())
	named := func(name string) func() bool {
		return func() bool { _, err := e.Nodes.Get(t.Context(), name); return err == nil }
	}
	run := func(interval, retry time.Duration) (stopped chan struct{}) {
		stopped = make(chan struct{})
		go func() { defer close(stopped); e.Nodes.KeepSynced(ctx, interval, retry) }()
		return stopped
	}
	e.System.Set(system.Target{ID: testkit.ID(1), Name: "one"})
	stopped := run(time.Hour, time.Hour)
	eventually(t, "nothing is read at the start", named("one"))
	e.System.Set(system.Target{ID: testkit.ID(1), Name: "two"})
	e.Nodes.Poke()
	e.Nodes.Poke()
	eventually(t, "an event does nothing", named("two"))
	stop()
	<-stopped

	ctx, stop = context.WithCancel(t.Context())
	defer stop()
	e.System.Fail(context.DeadlineExceeded)
	run(time.Hour, 20*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	e.System.Set(system.Target{ID: testkit.ID(1), Name: "three"})
	e.System.Fail(nil)
	eventually(t, "it does not try again after a failure", named("three"))
}

// During a deployment two tasks run: a change of the other one arrives here too.
func TestAChangeOfAnotherTaskArrives(t *testing.T) {
	e := testkit.Start(t)
	other := nodes.New(&nodes.Nodes{Pool: e.Pool, Targets: e.System, Network: nodes.Default, Domain: testkit.Domain,
		Now: e.Clock.Now, Random: e.Random, Log: e.Nodes.Log})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go other.Watch(ctx, 20*time.Millisecond)
	e.Sync(t, "platform", "laptop")
	e.Join(t, "platform", "platform")
	agent := func() nodes.Agent {
		agent, err := other.Authenticate(t.Context(), testkit.Sign(t, "platform", e.Claims(testkit.ID(1))), nodes.Call{}, func(string) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		return agent
	}
	first, err := other.Peers(t.Context(), agent(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	type answer struct {
		list *nodes.Tagged
		err  error
	}
	wait := func(known string) chan answer {
		got := make(chan answer, 1)
		agent := agent()
		go func() {
			list, err := other.Peers(t.Context(), agent, known, nodes.MaxWait)
			got <- answer{list, err}
		}()
		time.Sleep(100 * time.Millisecond)
		return got
	}
	receive := func(got chan answer) answer {
		select {
		case a := <-got:
			return a
		case <-time.After(10 * time.Second):
			t.Fatal("it waits on")
			return answer{}
		}
	}
	waiting := wait(first.Tag)
	e.Join(t, "laptop", "laptop")
	got := receive(waiting)
	if got.err != nil || got.list == nil || len(got.list.List.Peers) != 1 {
		t.Fatalf("%+v", got)
	}
	waiting = wait(got.list.Tag)
	stop()
	if end := receive(waiting); end.err != nil || end.list != nil {
		t.Errorf("at the shutdown: %+v", end)
	}
}
