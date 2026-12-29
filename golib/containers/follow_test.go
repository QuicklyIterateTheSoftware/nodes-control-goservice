package containers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	recorded = "0c000000-0000-4000-8000-000000000001" // the container of testdata/stream.txt
	newer    = "0c000000-0000-4000-8000-000000000002"
	lost     = "0c000000-0000-4000-8000-000000000003"
	fresh    = "0c000000-0000-4000-8000-000000000004"
)

// The frames are those that nodes-control really sent (internal/server/live_test.go writes them there).
func frames(t *testing.T) []string { return recording(t, "testdata/stream.txt") }

func recording(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// service answers each connection with the next frames, and then ends it, but for the last one.
func service(t *testing.T, connections ...[]string) *httptest.Server {
	t.Helper()
	next := make(chan []string, len(connections))
	for _, c := range connections {
		next <- c
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if id, ok := strings.CutPrefix(r.URL.Path, "/nodes/api/containers/"); ok {
			if id == lost {
				w.WriteHeader(404)
				_, _ = io.WriteString(w, `{"code":"unknown-container","message":"no"}`)
			} else {
				_, _ = io.WriteString(w, `{}`)
			}
			return
		}
		if id, ok := strings.CutPrefix(r.URL.Path, "/nodes/api/services/"); ok {
			if id == lost {
				w.WriteHeader(404)
				_, _ = io.WriteString(w, `{"code":"unknown-service","message":"no"}`)
			} else {
				_, _ = io.WriteString(w, `{}`)
			}
			return
		}
		if r.URL.Path != "/nodes/api/live" {
			t.Errorf("a call to %s", r.URL)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, f := range <-next {
			_, _ = fmt.Fprintf(w, "data:%s\n\n", f)
		}
		w.(http.Flusher).Flush()
		if len(next) == 0 {
			<-r.Context().Done()
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func TestFollow(t *testing.T) {
	first := frames(t)
	ready := slices.Index(first, `{"kind":"ready"}`)
	if ready < 0 {
		t.Fatal("no ready in the recording")
	}
	gone := first[len(first)-1]
	if !strings.Contains(gone, `"gone":true`) {
		t.Fatalf("the last frame is %s", gone)
	}
	row, _ := json.Marshal(Container{ID: newer, State: StateRunning})
	s := service(t,
		first[:len(first)-1], // the end of the container is missed
		[]string{`{"kind":"container","id":"` + newer + `","row":` + string(row) + `}`, `{"kind":"another","id":"x","row":1}`, `{"kind":"ready"}`})

	ctx, cancel := context.WithCancel(t.Context())
	var said []string
	var seen []Container
	var free []int64
	done := make(chan error, 1)
	go func() {
		done <- Follow(ctx, FollowOptions{Service: s.URL + "/", HTTP: s.Client(),
			Container: func(c Container) { seen = append(seen, c); said = append(said, c.State) },
			Gone: func(id string) {
				said = append(said, "gone "+id[len(id)-1:])
				if id == lost {
					cancel()
				}
			},
			Held:  func() []string { return []string{newer, lost, fresh, recorded} },
			Node:  func(n Node) { free = append(free, *n.FreeMemoryMb) },
			Ready: func() { said = append(said, "ready") },
			Lost:  func(error) { said = append(said, "lost") },
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("it does not end")
	}

	// lost can be asked for in the first connection already, or in the second: then it is the last word.
	text := strings.Join(said, ", ")
	if !strings.HasPrefix(text, "waiting, ready, running") || !strings.HasSuffix(text, "gone 3") {
		t.Errorf("%s", text)
	}
	if strings.Contains(text, "gone 4") {
		t.Error("a container that is there is said to be gone")
	}
	if len(free) == 0 || free[0] != 2000 {
		t.Errorf("free are %v", free)
	}
}

// What a missed end looks like, without the container that nobody named.
func TestAMissedEnd(t *testing.T) {
	first := frames(t)
	s := service(t, first[:len(first)-1], []string{`{"kind":"ready"}`})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	last := Container{}
	err := Follow(ctx, FollowOptions{Service: s.URL, HTTP: s.Client(), Container: func(c Container) { last = c }, Gone: func(id string) {
		if id != recorded {
			t.Errorf("gone is %s", id)
		}
		cancel()
	}})
	if err != nil || last.State != StateEnding || last.Generation != 1 || last.Node.Target != "alpha" || *last.Reference != "a release" {
		t.Errorf("%v %+v", err, last)
	}
}

// 6000, 128 and 6000: at each moment of the recording the last change counts only once it is in force.
func TestInForce(t *testing.T) {
	reached := map[int64]bool{}
	for _, f := range frames(t) {
		var m struct {
			Kind string
			Row  Container
		}
		if err := json.Unmarshal([]byte(f), &m); err != nil {
			t.Fatal(err)
		}
		if m.Kind != kindContainer {
			continue
		}
		c := m.Row
		for change := int64(1); change <= 3; change++ {
			reached[change] = reached[change] || c.InForce(change)
		}
		if c.InForce(3) && !(c.MemoryInForce.MemoryMb == 6000 && c.MemoryChange == 3) || c.InForce(1) && c.State != StateRunning {
			t.Errorf("%s", f)
		}
	}
	if !reached[1] || !reached[2] || !reached[3] {
		t.Errorf("%v", reached)
	}
	if (Container{MemoryInForce: &Limit{MemoryMb: 6000}}).InForce(1) {
		t.Error("a limit without a number is in force")
	}
}

func TestOptions(t *testing.T) {
	for _, o := range []FollowOptions{{}, {Container: func(Container) {}}, {Container: func(Container) {}, HTTP: http.DefaultClient, Service: "nowhere"}} {
		if Follow(t.Context(), o) == nil {
			t.Errorf("%+v is taken", o)
		}
	}
}
