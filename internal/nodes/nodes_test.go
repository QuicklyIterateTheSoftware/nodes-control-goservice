package nodes_test

import (
	"context"
	"encoding/json"
	"strings"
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

type logEntry struct {
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

func logEntries(t *testing.T, raw string) []logEntry {
	t.Helper()
	var out []logEntry
	for line := range strings.SplitSeq(raw, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var entry logEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("bad log line %q: %v", line, err)
		}
		out = append(out, entry)
	}
	return out
}

func TestKeepSyncedGrace(t *testing.T) {
	const (
		infoMsg = "the targets cannot be read; the nodes keep their names"
		warnMsg = "the targets have not been readable from qits-system; check qits-system health — until it answers, a new target gives no node, and everything else works"
	)
	e := testkit.Start(t)
	ctx, stop := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	count := func(level, msg string) int {
		n := 0
		for _, entry := range logEntries(t, e.Log.String()) {
			if entry.Level == level && entry.Msg == msg {
				n++
			}
		}
		return n
	}
	warnCount := func() int {
		n := 0
		for _, entry := range logEntries(t, e.Log.String()) {
			if entry.Level == "WARN" && (entry.Msg == infoMsg || entry.Msg == warnMsg) {
				n++
			}
		}
		return n
	}
	named := func(name string) func() bool {
		return func() bool { _, err := e.Nodes.Get(t.Context(), name); return err == nil }
	}

	// Failure shorter than 90s logs INFO and no WARN.
	e.System.Fail(context.DeadlineExceeded)
	go func() { defer close(stopped); e.Nodes.KeepSynced(ctx, time.Hour, 10*time.Millisecond) }()
	eventually(t, "first sync failure logs INFO", func() bool { return count("INFO", infoMsg) >= 1 })

	infoAtStart := count("INFO", infoMsg)
	e.Clock.Add(89 * time.Second)
	eventually(t, "retries before 90s keep logging INFO", func() bool { return count("INFO", infoMsg) >= infoAtStart+2 })
	if got := warnCount(); got != 0 {
		t.Fatalf("warned before 90s grace elapsed: %d", got)
	}

	// At 90s, KeepSynced logs WARN once with the actionable message and does not repeat it while still failing.
	e.Clock.Add(time.Second)
	eventually(t, "failure at 90s logs WARN", func() bool { return count("WARN", warnMsg) == 1 })

	e.Clock.Add(30 * time.Second)
	e.Nodes.Poke()
	time.Sleep(50 * time.Millisecond)
	if got := count("WARN", warnMsg); got != 1 {
		t.Fatalf("expected 1 WARN for one outage, got %d", got)
	}
	if got := warnCount(); got != 1 {
		t.Fatalf("unexpected extra WARN entries: %d", got)
	}

	// Recovery resets the grace timer so a subsequent outage starts at INFO again.
	e.System.Set(system.Target{ID: testkit.ID(1), Name: "recovered"})
	e.System.Fail(nil)
	e.Nodes.Poke()
	eventually(t, "sync recovers", named("recovered"))
	// A second successful sync proves KeepSynced finished the first recovery and reset its failure state.
	e.System.Set(system.Target{ID: testkit.ID(1), Name: "recovered-two"})
	e.Nodes.Poke()
	eventually(t, "second sync after recovery", named("recovered-two"))

	infoBeforeSecond := count("INFO", infoMsg)
	e.System.Fail(context.DeadlineExceeded)
	e.Nodes.Poke()
	eventually(t, "new outage after recovery logs INFO", func() bool { return count("INFO", infoMsg) > infoBeforeSecond })
	if got := count("WARN", warnMsg); got != 1 {
		t.Fatalf("second outage warned before grace elapsed: %d", got)
	}

	// A prolonged second outage warns once again at 90s.
	e.Clock.Add(90 * time.Second)
	eventually(t, "second outage logs WARN at 90s", func() bool { return count("WARN", warnMsg) == 2 })

	stop()
	<-stopped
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
		agent, err := other.Authenticate(t.Context(), testkit.Sign(t, "platform", e.Claims(testkit.ID(1))), func(string) bool { return true })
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
