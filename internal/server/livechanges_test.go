package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

const changesPath = livePath + "?of=nodes"

// settings writes a setting of a node, which is told at once after a quiet time.
func settings(t *testing.T, e *testkit.Env, node string) {
	t.Helper()
	e.Must(t, admin, "PUT", "/nodes/api/nodes/"+node+"/allowed-ports", `{"ports":[]}`, nil)
}

// hears waits for a frame with exactly these nodes. Nothing but nodes and pings may come before it.
func (s *stream) hears(what string, nodes ...int) {
	s.t.Helper()
	from := len(s.said)
	s.until(what, func(kind string) bool { return kind != "ping" })
	var f struct {
		Kind string
		IDs  []string
	}
	if err := json.Unmarshal([]byte(s.said[len(s.said)-1]), &f); err != nil {
		s.t.Fatal(err)
	}
	var want []string
	for _, n := range nodes {
		want = append(want, testkit.ID(n))
	}
	slices.Sort(f.IDs)
	if f.Kind != "nodes" || !slices.Equal(f.IDs, want) {
		s.t.Fatalf("%s: %s, want the nodes %v", what, s.said[from:], nodes)
	}
}

// A page hears which nodes changed and nothing else, and whoever asks without of hears nothing new.
func TestAPageHearsWhichNodesChanged(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta", "gamma")
	withDocker(t, e, 1, "alpha", 8000)
	e.Quiet(t)
	page := listenTo(t, e, e.URL+changesPath, admin).ready()
	all := listen(t, e, e.URL, admin).ready()
	if fmt.Sprint(page.said) != `[{"kind":"ready"}]` {
		t.Errorf("before ready: %s", page.said)
	}
	settings(t, e, "alpha")
	page.hears("a setting", 1)
	if got := told(t, e); fmt.Sprint(got) != "[1 settings]" {
		t.Errorf("the event: %q", got)
	}
	// What has to wait is told with the event, not before.
	settings(t, e, "beta")
	settings(t, e, "gamma")
	if got := rest(t, e, 5*time.Second); fmt.Sprint(got) != "[2 settings; 3 settings]" {
		t.Errorf("the event: %q", got)
	}
	page.hears("what had to wait, in one frame", 2, 3)

	has(e, t, releases, cid(1), request(100, nil))
	all.until("a container", func(string) bool { return all.rows[cid(1)].ID != "" })
	e.Clock.Add(5 * time.Second)
	settings(t, e, "beta")
	page.hears("only the nodes, not the container", 2)
	e.Must(t, releases, "PUT", containersPath+"/"+cid(1)+"/memory", map[string]any{"memoryMb": 200}, nil)
	all.until("the last change", func(string) bool { return all.rows[cid(1)].MemoryMb == 200 })
	for _, text := range all.said {
		var f struct{ Kind string }
		if err := json.Unmarshal([]byte(text), &f); err != nil || !slices.Contains([]string{"node", "container", "service", "ready", "ping"}, f.Kind) {
			t.Errorf("a reader without of hears %s", text)
		}
	}
}

func TestWhoHearsWhichNodesChanged(t *testing.T) {
	h := atHome(t)
	h.Quiet(t)
	var open []*stream
	for _, caller := range []string{"qits:admin", "qits:admin-agent", "qits:desk-admin", "qits:desk", "qits:agent", releases} {
		open = append(open, listenTo(t, h.Env, h.URL+changesPath, caller).ready())
	}
	settings(t, h.Env, "laptop")
	for _, s := range open {
		s.hears("everybody with a role", 2)
	}
	for caller, want := range map[string]int{"": 401, "person p-1": 403} {
		if status, _, _ := h.Call(t, caller, "GET", changesPath, nil); status != want {
			t.Errorf("%q: %d, want %d", caller, status, want)
		}
	}
	for _, query := range []string{"?of=", "?of=containers", "?of=nodes&of=nodes", "?of=Nodes"} {
		h.Refused(t, 400, "invalid-request", admin, "GET", livePath+query, nil)
	}
}

// Two tasks run during a deployment, and a page is connected to the one that does not tell.
func TestAPageHearsWhatTheOtherTaskTells(t *testing.T) {
	h := atHome(t)
	h.Quiet(t)
	was := h.Nodes
	other := nodes.New(&nodes.Nodes{Pool: was.Pool, Targets: was.Targets, Network: was.Network, Domain: was.Domain, Now: was.Now, Random: was.Random, Log: was.Log,
		Announce: was.Announce, Changed: was.Changed})
	url := h.Serve(t, other, nil)
	settings(t, h.Env, "nas") // before anybody is connected: read at ready, and not told
	page := listenTo(t, h.Env, url+changesPath, admin).ready()

	h.Clock.Add(5 * time.Second)
	at := time.Now()
	settings(t, h.Env, "laptop")
	page.hears("the other task", 1, 2, 3, 4) // it is not kept which
	if d := time.Since(at); d > 10*time.Second {
		t.Errorf("it took %v", d)
	}

	// Its own telling right behind one of the other task does not hide that one.
	h.Clock.Add(5 * time.Second)
	settings(t, h.Env, "laptop")
	h.Clock.Add(5 * time.Second)
	if status, raw := via(t, h.Env, url, admin, "PUT", "/nodes/api/nodes/far/allowed-ports", map[string]any{"ports": []any{}}); status != 200 {
		t.Fatalf("%d %s", status, raw)
	}
	page.hears("its own", 4)
	page.hears("and the one of the other task", 1, 2, 3, 4)

	// Once it has caught up, its own tellings name only what changed.
	h.Clock.Add(5 * time.Second)
	via(t, h.Env, url, admin, "PUT", "/nodes/api/nodes/far/allowed-ports", map[string]any{"ports": []any{}})
	page.hears("its own again", 4)
	select {
	case text := <-page.frames:
		if !strings.Contains(text, "ping") {
			t.Errorf("nothing changed, and it says %s", text)
		}
	case <-time.After(6 * time.Second): // a look and more
	}
}

// slow is a reader that takes each write only when it is told to go on.
type slow struct {
	*httptest.ResponseRecorder
	wrote chan string
	goOn  chan struct{}
}

func (s *slow) Write(b []byte) (int, error) {
	s.wrote <- string(b)
	<-s.goOn
	return len(b), nil
}

func (s *slow) SetWriteDeadline(time.Time) error { return nil }

// A slow reader holds up neither the writes nor the other readers, and then gets all that changed in one frame.
func TestASlowPageHoldsNobodyUp(t *testing.T) {
	h := atHome(t)
	h.Quiet(t)
	reader := &slow{ResponseRecorder: httptest.NewRecorder(), wrote: make(chan string), goOn: make(chan struct{})}
	ctx, leave := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() {
		served <- h.Nodes.ServeChanges(reader, httptest.NewRequestWithContext(ctx, http.MethodGet, changesPath, nil), time.Time{})
	}()
	next := func() string {
		t.Helper()
		select {
		case text := <-reader.wrote:
			return text
		case <-time.After(10 * time.Second):
			t.Fatal("nothing is written")
			return ""
		}
	}
	next() // retry
	reader.goOn <- struct{}{}
	if text := next(); !strings.Contains(text, "ready") {
		t.Fatal(text)
	}
	// It holds this write from here on.
	other := listenTo(t, h.Env, h.URL+changesPath, admin).ready()
	for i, name := range []string{"laptop", "nas", "far"} {
		at := time.Now()
		settings(t, h.Env, name)
		other.hears(name, i+2)
		if d := time.Since(at); d > 3*time.Second { // at most one frame a second
			t.Errorf("%s: it took %v", name, d)
		}
		h.Clock.Add(5 * time.Second)
	}
	reader.goOn <- struct{}{}
	if text := next(); strings.Count(text, "data:") != 1 || !strings.Contains(text, testkit.ID(2)) || !strings.Contains(text, testkit.ID(3)) || !strings.Contains(text, testkit.ID(4)) {
		t.Errorf("all in one: %s", text)
	}
	leave()
	reader.goOn <- struct{}{}
	if err := <-served; err != nil {
		t.Error(err)
	}
}
