package nodes_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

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

// During a deployment two tasks run: a change of the other one arrives here too.
func TestAChangeOfAnotherTaskArrives(t *testing.T) {
	e := testkit.Start(t)
	other := nodes.New(&nodes.Nodes{Pool: e.Pool, Network: nodes.Default, Domain: testkit.Domain,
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
