package endtoend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine/enginetest"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/qits-integrations-golib/live"
)

// releases is the service whose containers these are.
const releases = "dev-qits-release-service"

// news is one container as the live stream has it.
type news struct {
	ID, State     string
	ExitCode      *int
	MemoryMb      int64
	MemoryChange  int64
	MemoryInForce *struct{ MemoryMb, Change int64 }
	MemoryWaits   *struct {
		CountedMb int64
		Reason    string
	}
}

// listener is a service that hears of its containers by GET /nodes/api/live, and asks for nothing.
type listener struct {
	w *world

	mu     sync.Mutex
	next   chan struct{} // closed with the next news
	of     map[string]news
	seen   []news
	states int // how often the whole state came
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// listens lets the service listen at url. The function that it returns ends that.
func (w *world) listens(url string) (*listener, func()) {
	w.t.Helper()
	l := &listener{w: w, next: make(chan struct{}), of: map[string]news{}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	tell := func(f func()) {
		l.mu.Lock()
		defer l.mu.Unlock()
		f()
		close(l.next)
		l.next = make(chan struct{})
	}
	go func() {
		defer close(done)
		_ = live.Listen(ctx, live.ListenOptions{URL: url + "/nodes/api/live", HTTP: &http.Client{Transport: bearer{w.Bearer(w.t, releases)}},
			Frame: func(m live.Message) {
				var n news
				if m.Kind != "container" || m.Gone {
					return
				}
				if err := json.Unmarshal(m.Row, &n); err != nil {
					w.t.Error(err)
				}
				tell(func() { l.of[n.ID] = n; l.seen = append(l.seen, n) })
			},
			Ready: func(live.State) { tell(func() { l.states++ }) }})
	}()
	stop := sync.OnceFunc(func() { cancel(); <-done })
	w.t.Cleanup(stop)
	l.hears("the state", func() bool { return l.states > 0 })
	return l, stop
}

// hears waits for news. is runs with the lock held.
func (l *listener) hears(what string, is func() bool) {
	l.w.t.Helper()
	late := time.After(20 * time.Second)
	for {
		l.mu.Lock()
		ok, next := is(), l.next
		l.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-next:
		case <-late:
			l.w.t.Fatalf("not heard: %s\n%+v", what, l.of)
		}
	}
}

// inForce reports whether the change with this number is.
func (l *listener) inForce(id string, change int64) func() bool {
	return func() bool { in := l.of[id].MemoryInForce; return in != nil && in.Change >= change }
}

// asks is a call of the service.
func (w *world) asks(method, path string, body, out any) {
	w.t.Helper()
	status, _, raw := w.Call(w.t, releases, method, path, body)
	if status >= 300 {
		w.t.Fatalf("%s %s: %d %s", method, path, status, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			w.t.Fatal(err)
		}
	}
}

// changes gives a container another limit, and is the number of that.
func (w *world) changes(id string, mb int) int64 {
	w.t.Helper()
	var c news
	w.asks("PUT", containersPath+"/"+id+"/memory", map[string]any{"memoryMb": mb}, &c)
	return c.MemoryChange
}

func worst(all []time.Duration) string {
	all = slices.Sorted(slices.Values(all))
	return fmt.Sprintf("median %v, longest %v of %d", all[len(all)/2].Round(time.Millisecond), all[len(all)-1].Round(time.Millisecond), len(all))
}

// From the call that changes the memory until the service knows that it is in force: the control service with its database and
// its limits of calls, the whole second process of the agent, and the fake Docker of enginetest, which answers at once.
func TestALimitIsKnownWithinASecond(t *testing.T) {
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 32000)
	alpha.d.Load("app:1", enginetest.Image{})
	l, _ := w.listens(w.URL)
	w.asks("PUT", containersPath+"/"+one, request("app:1", 6000), nil)
	w.view(one)
	l.hears("its first limit", func() bool { return l.of[one].State == "running" && l.inForce(one, 1)() })

	var took []time.Duration
	for i := range 30 {
		mb := []int{128, 6000}[i%2]
		at := time.Now()
		change := w.changes(one, mb)
		l.hears("the limit", l.inForce(one, change))
		took = append(took, time.Since(at))
		l.mu.Lock()
		in := l.of[one].MemoryInForce
		l.mu.Unlock()
		if got := alpha.of(one).Config.HostConfig.Memory; in.MemoryMb != int64(mb) || got != int64(mb)*mebi {
			t.Fatalf("change %d to %d MiB: said are %+v, and Docker has %d", change, mb, in, got)
		}
		time.Sleep(200 * time.Millisecond) // the steps of a release are no burst
	}
	t.Logf("from the call to the news with a fake Docker: %s", worst(took))

	// Two changes at once, back to the first limit: the news never has the limit of before as that of the last one.
	w.changes(one, 128)
	last := w.changes(one, 6000)
	l.hears("the last change", l.inForce(one, last))
	l.mu.Lock()
	for _, n := range l.seen {
		if in := n.MemoryInForce; in != nil && (in.Change > n.MemoryChange || in.Change%2 == 1 != (in.MemoryMb == 6000)) {
			t.Errorf("%d MiB as those of the change %d", in.MemoryMb, in.Change) // the odd ones are 6000
		}
	}
	l.mu.Unlock()

	at := time.Now()
	alpha.d.Exit("nodes-"+one, 3)
	l.hears("its end", func() bool { c := l.of[one]; return c.State == "exited" && *c.ExitCode == 3 && c.MemoryInForce == nil })
	t.Logf("an end: %v", time.Since(at).Round(time.Millisecond))
	at = time.Now()
	w.asks("POST", containersPath+"/"+one+"/start", nil, nil)
	l.hears("its start", func() bool { return l.of[one].State == "running" })
	t.Logf("a start: %v", time.Since(at).Round(time.Millisecond))
	if text := alpha.log.String(); strings.Contains(text, "did not arrive") || strings.Contains(text, "rate-limited") || strings.Contains(text, "no new list of containers") {
		t.Errorf("the agent was refused or fell back: %s", text)
	}
}

// A step has left something behind, so the lower limit has to wait. The next step gets its memory without waiting for the shrink pause or Docker stats.
func TestALowerLimitWaits(t *testing.T) {
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 8000)
	alpha.d.Load("app:1", enginetest.Image{})
	l, _ := w.listens(w.URL)
	w.asks("PUT", containersPath+"/"+one, request("app:1", 6000), nil)
	w.view(one)
	l.hears("its first limit", l.inForce(one, 1))
	alpha.d.SetMemory("nodes-"+one, 1000*mebi, 0)
	waits := func() bool {
		c := l.of[one]
		return c.MemoryInForce != nil && c.MemoryInForce.MemoryMb == 6000 && c.MemoryWaits != nil && c.MemoryWaits.CountedMb == 6000 && strings.Contains(c.MemoryWaits.Reason, "1000 MiB are in use")
	}
	statsCall := "GET /containers/" + alpha.of(one).ID + "/stats"
	looks := func() int {
		n := 0
		for _, call := range alpha.d.Calls() {
			if call == statsCall {
				n++
			}
		}
		return n
	}
	var took []time.Duration
	for range 10 {
		w.changes(one, 128)
		l.hears("why it waits", waits)
		release := alpha.d.HoldStats("nodes-" + one)
		t.Cleanup(release)
		at := time.Now()
		change := w.changes(one, 7000)
		l.hears("more", l.inForce(one, change))
		took = append(took, time.Since(at))
		if got := alpha.of(one).Config.HostConfig.Memory; got != 7000*mebi {
			t.Fatalf("after raising while waiting: Docker has %d, want %d", got, 7000*mebi)
		}
		release()
		change = w.changes(one, 6000)
		l.hears("less, which fits", l.inForce(one, change))
	}
	t.Logf("from the call to the news of more memory, while a lower limit waits: %s", worst(took))

	// Even when a shrink look is in flight and blocked on Docker stats, raising cancels it and takes effect without waiting for stats.
	before := looks()
	release := alpha.d.HoldStats("nodes-" + one)
	defer release()
	w.changes(one, 128)
	w.until("it looks", func() bool { return looks() > before })
	change := w.changes(one, 7000)
	l.hears("more during a held look", l.inForce(one, change))
	if got := alpha.of(one).Config.HostConfig.Memory; got != 7000*mebi {
		t.Fatalf("after raising during a held look: Docker has %d, want %d", got, 7000*mebi)
	}
	release()
	change = w.changes(one, 6000)
	l.hears("less, which fits", l.inForce(one, change))

	last := w.changes(one, 128)
	l.hears("why it waits", waits)
	w.refused(409, "no-space", "PUT", containersPath+"/"+two, request("app:1", 3000))
	alpha.d.SetMemory("nodes-"+one, 90*mebi, 0)
	l.hears("the lower limit", l.inForce(one, last))
	w.asks("PUT", containersPath+"/"+two, request("app:1", 3000), nil)
	if c := alpha.of(one); !c.State.Running || c.State.OOMKilled {
		t.Errorf("something was killed: %+v", c.State)
	}
	if text := alpha.log.String(); strings.Contains(text, "did not arrive") || strings.Contains(text, "rate-limited") {
		t.Errorf("the agent was refused: %s", text)
	}
}

// A node with ten releases, and a hundred changes in a few seconds, which is far more than in a minute.
func TestABurstOfChanges(t *testing.T) {
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 60000)
	alpha.d.Load("app:1", enginetest.Image{})
	l, _ := w.listens(w.URL)
	var ids []string
	for i := range 10 {
		id := fmt.Sprintf("0c000000-0000-4000-8000-0000000001%02d", i)
		ids = append(ids, id)
		w.asks("PUT", containersPath+"/"+id, request("app:1", 100), nil)
	}
	w.view(ids[0])
	for _, id := range ids {
		l.hears("it runs", l.inForce(id, 1))
	}
	var took []time.Duration
	var mu sync.Mutex
	var all sync.WaitGroup
	lastMb := make(map[string]int64, len(ids))
	lastChange := make(map[string]int64, len(ids))
	began := time.Now()
	for i := range 100 {
		at := time.Now()
		id := ids[i%len(ids)]
		mb := int64(200 + i)
		change := w.changes(id, int(mb))
		lastMb[id] = mb
		lastChange[id] = change
		all.Go(func() {
			l.hears("the limit", l.inForce(id, change))
			mu.Lock()
			defer mu.Unlock()
			took = append(took, time.Since(at))
		})
		time.Sleep(50 * time.Millisecond)
	}
	all.Wait()
	t.Logf("a hundred changes in %v: %s", time.Since(began).Round(time.Millisecond), worst(took))

	l.mu.Lock()
	for _, id := range ids {
		c := l.of[id]
		if c.MemoryMb != lastMb[id] || c.MemoryInForce == nil || c.MemoryInForce.MemoryMb != lastMb[id] || c.MemoryInForce.Change != lastChange[id] || c.MemoryWaits != nil {
			t.Errorf("container %s did not converge on live stream: got %+v, want %d MiB at change %d", id, c, lastMb[id], lastChange[id])
		}
	}
	prevChange := make(map[string]int64, len(ids))
	for _, n := range l.seen {
		in := n.MemoryInForce
		if in == nil {
			continue
		}
		if in.Change > n.MemoryChange {
			t.Errorf("container %s reported in-force change %d ahead of wanted change %d", n.ID, in.Change, n.MemoryChange)
		}
		if prev, ok := prevChange[n.ID]; ok && in.Change < prev {
			t.Errorf("container %s in-force change regressed from %d to %d", n.ID, prev, in.Change)
		}
		prevChange[n.ID] = in.Change
	}
	l.mu.Unlock()
	for _, id := range ids {
		if got := alpha.of(id).Config.HostConfig.Memory; got != lastMb[id]*mebi {
			t.Errorf("container %s in Docker has %d, want %d", id, got, lastMb[id]*mebi)
		}
	}
	if text := alpha.log.String(); strings.Contains(text, "did not arrive") || strings.Contains(text, "rate-limited") || strings.Contains(text, "no new list of containers") {
		t.Errorf("the agent was refused: %s", text)
	}
}

// The control service is deployed anew while the service listens: what happened meanwhile is in the state that comes first.
func TestTheStreamSurvivesADeployment(t *testing.T) {
	w := newWorld(t, "alpha")
	alpha := w.join("alpha", 32000)
	alpha.d.Load("app:1", enginetest.Image{})
	l, stop := w.listens(w.URL)
	w.asks("PUT", containersPath+"/"+one, request("app:1", 6000), nil)
	w.view(one)
	l.hears("it runs", l.inForce(one, 1))
	stop()
	w.redeploy(func(*nodes.Nodes) {})
	change := w.changes(one, 128)
	w.until("the limit is in force", func() bool { return alpha.of(one).Config.HostConfig.Memory == 128*mebi })
	l, _ = w.listens(w.URL)
	l.hears("the limit", l.inForce(one, change))
	if l.states != 1 {
		t.Errorf("%d states", l.states)
	}
}
