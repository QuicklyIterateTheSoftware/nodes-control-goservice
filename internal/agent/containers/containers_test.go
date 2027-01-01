package containers

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/nacl/box"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
)

// All of these run in the time of testing/synctest: a minute takes none.

const (
	laptop    = "00000000-0000-4000-8000-000000000001" // of the state in internal/agent/testdata
	nas       = "00000000-0000-4000-8000-0000000000aa"
	container = "11111111-0000-4000-8000-000000000001"
)

// service is a control service with one node.
type service struct {
	mu       sync.Mutex
	node     string
	revision int
	logs     []control.LogQuestion
	changed  chan struct{}
	status   int // of a refusal of everything, 0 for none
	code     string
	inspect  []string // what a report is answered with
	// services are in the list, and inspectServices in the answer to a report.
	services        []control.WantedService
	newSwarm        *control.WantedSwarm
	inspectServices []string
	watchUntil      *time.Time
	usageStatus     int // of the use of containers, 0 for a service that does not know the call

	lists     []time.Time
	reports   []control.ContainersReport
	reported  []time.Time
	documents []string
	answers   map[string]control.LogAnswer
}

func newService() *service {
	return &service{node: laptop, revision: 1, changed: make(chan struct{}), answers: map[string]control.LogAnswer{}}
}

func (s *service) change(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
	s.revision++
	close(s.changed)
	s.changed = make(chan struct{})
}

func (s *service) see(f func()) { s.mu.Lock(); defer s.mu.Unlock(); f() }

func (s *service) list() []byte {
	l := control.WantedList{Version: 1, Revision: int64(s.revision), Network: control.ContainerNetwork{ID: s.node, Name: "nodes-containers"}, Removals: []control.Removal{}, Logs: append([]control.LogQuestion{}, s.logs...), Services: s.services, NewSwarm: s.newSwarm,
		Containers: []control.WantedContainer{{ID: container, Generation: 1, Wanted: control.WantedRunning, Consumer: "test", MemoryMb: 64, Spec: control.ContainerSpec{Image: "a"}}}}
	raw, _ := json.Marshal(struct {
		control.WantedList
		WatchUntil *time.Time `json:"watchUntil,omitempty"`
	}{l, s.watchUntil})
	return raw
}

func (s *service) RoundTrip(r *http.Request) (*http.Response, error) {
	answer := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{"Etag": {`"` + strconv.Itoa(s.revision) + `"`}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path := strings.TrimPrefix(r.URL.String(), "https://nodes.example.org/nodes/api/agent/")
	if r.Method == "GET" {
		s.lists = append(s.lists, time.Now())
	}
	if s.status != 0 {
		return answer(s.status, `{"code":"`+s.code+`","message":"no"}`)
	}
	switch {
	case r.Method == "GET" && path == "containers":
		if r.Header.Get("If-None-Match") == `"`+strconv.Itoa(s.revision)+`"` {
			wait, _ := strconv.Atoi(strings.TrimPrefix(r.Header.Get("Prefer"), "wait="))
			changed, late := s.changed, time.NewTimer(time.Duration(wait)*time.Second)
			defer late.Stop()
			s.mu.Unlock()
			var err error
			select {
			case <-changed:
			case <-late.C:
			case <-r.Context().Done():
				err = r.Context().Err()
			}
			s.mu.Lock()
			if err != nil {
				return nil, err
			}
			if r.Header.Get("If-None-Match") == `"`+strconv.Itoa(s.revision)+`"` {
				return answer(304, "")
			}
		}
		return answer(200, string(s.list()))
	case r.Method == "PUT" && path == "containers":
		var report control.ContainersReport
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			return nil, err
		}
		s.reports, s.reported = append(s.reports, report), append(s.reported, time.Now())
		raw, _ := json.Marshal(map[string]any{"inspect": s.inspect, "inspectServices": s.inspectServices})
		return answer(200, string(raw))
	case strings.HasSuffix(path, "/inspect"):
		raw, _ := io.ReadAll(r.Body)
		if strings.HasPrefix(path, "services/") {
			s.documents, s.inspectServices = append(s.documents, path+" "+r.Header.Get(control.InspectHash)+" "+string(raw)), nil
			return answer(204, "")
		}
		s.documents = append(s.documents, r.Header.Get(control.InspectHash)+" "+string(raw))
		s.inspect = nil
		return answer(204, "")
	case path == "container-usage" && s.usageStatus != 0:
		body := ""
		if s.usageStatus == http.StatusBadRequest {
			body = `{"code":"invalid-request","message":"it is none"}`
		}
		return answer(s.usageStatus, body)
	case strings.HasPrefix(path, "container-logs/"):
		var a control.LogAnswer
		_ = json.NewDecoder(r.Body).Decode(&a)
		s.answers[strings.TrimPrefix(path, "container-logs/")] = a
		return answer(204, "")
	}
	return answer(404, "")
}

// loop writes down what it is told.
type loop struct {
	p          *Process
	mu         sync.Mutex
	taken      []*control.WantedList
	beforeTake func(*control.WantedList)
	state      string
	ready      bool
	asked      int // for logs
}

func (l *loop) Run(ctx context.Context) error { <-ctx.Done(); return nil }
func (l *loop) Take(w *control.WantedList) {
	l.mu.Lock()
	beforeTake := l.beforeTake
	l.mu.Unlock()
	if beforeTake != nil {
		beforeTake(w)
	}
	l.mu.Lock()
	l.taken = append(l.taken, w)
	l.mu.Unlock()
}
func (l *loop) Report() (control.ContainersReport, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var rev int64
	if len(l.taken) > 0 {
		rev = l.taken[len(l.taken)-1].Revision
	}
	return control.ContainersReport{Revision: rev, Docker: &control.Docker{Version: "29.1", Swarm: "worker"}, Containers: []control.ReportedContainer{{ID: container, State: l.state}, {ID: "an orphan", State: "running"}}}, l.ready
}
func (l *loop) Inspect(context.Context, string) ([]byte, string, error) {
	return []byte(`{}`), "hash", nil
}
func (l *loop) Logs(_ context.Context, q control.LogQuestion) control.LogAnswer {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked++
	return control.LogAnswer{Lines: []control.LogLine{{Text: strings.Repeat("x", q.Limit*1100)}}}
}
func (l *loop) set(state string) {
	l.mu.Lock()
	l.state, l.ready = state, true
	l.mu.Unlock()
	l.p.Changed()
}
func (l *loop) revisions() (all []int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, w := range l.taken {
		all = append(all, w.Revision)
	}
	return all
}

// machine is one with a second process.
type machine struct {
	t       *testing.T
	o       Options
	loop    *loop
	service *service
	log     bytes.Buffer
}

func newMachine(t *testing.T) *machine {
	top := t.TempDir()
	m := &machine{t: t, service: newService(), loop: &loop{}}
	program := filepath.Join(top, "nodes-agent")
	_ = os.WriteFile(program, []byte("one"), 0o700)
	m.o = Options{
		StateDir: filepath.Join(top, "own"), RuntimeDir: filepath.Join(top, "run"), AgentStateDir: filepath.Join(top, "agent"), AgentRuntimeDir: filepath.Join(top, "agent-run"),
		ControlFile: agent.ControlFile(filepath.Join(top, "etc")),
		Version:     "dev", Log: slog.New(slog.NewTextHandler(&m.log, nil)), HTTP: &http.Client{Transport: m.service}, Program: program,
		Loop: func(p *Process) (Loop, error) { m.loop = &loop{p: p}; return m.loop, nil },
	}
	return m
}

// join writes the VPN agent's state, for a node.
func (m *machine) join(node string) {
	m.t.Helper()
	raw, err := os.ReadFile("../testdata/oldest-state.json")
	if err != nil {
		m.t.Fatal(err)
	}
	_ = os.MkdirAll(m.o.AgentStateDir, 0o700)
	file := agent.File(m.o.AgentStateDir)
	if err := errors.Join(os.WriteFile(file+"x", bytes.ReplaceAll(raw, []byte(laptop), []byte(node)), 0o600), os.Rename(file+"x", file)); err != nil {
		m.t.Fatal(err)
	}
}

// start runs the process until the returned function is called, which gives its end.
func (m *machine) start() (stop func() error) {
	ctx, cancel := context.WithCancel(m.t.Context())
	ended := make(chan error, 1)
	go func() { ended <- Run(ctx, m.o) }()
	synctest.Wait()
	return func() error { cancel(); return <-ended }
}

func (m *machine) status() Status {
	m.t.Helper()
	st, err := ReadStatus(m.o.RuntimeDir)
	if err != nil {
		m.t.Fatal(err)
	}
	return *st
}

// after lets the time go by, and everything happen until then. What the test read before was before that.
func (m *machine) after(d time.Duration) {
	m.service.mu.Lock()
	m.loop.mu.Lock()
	m.loop.mu.Unlock()
	m.service.mu.Unlock()
	time.Sleep(d)
	synctest.Wait()
}

func TestTheProcessFollowsTheNode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		stop := m.start()
		m.after(time.Minute)
		if len(m.service.lists) > 0 || !strings.Contains(m.status().Service, "has not joined") {
			t.Fatalf("before the join: %+v", m.status())
		}
		m.join(laptop)
		before, _ := os.ReadFile(agent.File(m.o.AgentStateDir))
		m.after(lookAtState)
		if st := m.status(); st.Service != "ok" || st.Wanted != 1 || st.Running != 0 || !st.LastContact.Equal(time.Now()) {
			t.Errorf("after the join: %+v", st)
		}
		if len(m.service.reports) != 0 {
			t.Error("a report before Docker was looked at")
		}
		m.loop.set(control.StateRunning)
		m.after(0) // a report leaves at once
		if st := m.status(); st.Running != 1 || st.Docker != "29.1" || st.Swarm != "worker" {
			t.Errorf("%+v", st)
		}
		key, _ := loadSealing(m.o.StateDir, m.o.Log)
		if r := m.service.reports; len(r) != 1 || r[0].SealingKey != key.name() || r[0].AgentVersion != "dev" || !r[0].Directories {
			t.Errorf("%+v", r)
		}
		// A change comes at once, while the call is held.
		calls := len(m.service.lists)
		m.service.change(func() {})
		synctest.Wait()
		if got := m.loop.revisions(); !slices.Equal(got, []int64{1, 2}) || len(m.service.lists) != calls+1 {
			t.Errorf("%d", got)
		}

		// The state is written again, and nothing in it matters here.
		m.join(laptop)
		m.after(lookAtState)
		if strings.Count(m.log.String(), "the node of this machine") != 1 {
			t.Error("it begins anew without a reason: " + m.log.String())
		}
		// A state that cannot be read changes nothing.
		_ = os.WriteFile(agent.File(m.o.AgentStateDir), []byte("{"), 0o600)
		m.after(time.Minute)
		if m.status().Service != "ok" || strings.Count(m.log.String(), "waiting for the agent") != 2 {
			t.Errorf("%+v %s", m.status(), m.log.String())
		}

		// It is another node: what it had is left alone, and the list of the other one comes.
		m.service.change(func() { m.service.node = nas })
		m.join(nas)
		m.after(time.Minute)
		if got := m.loop.revisions(); !slices.Equal(got, []int64{1, 2, 0, 3}) || m.loop.taken[2].Network.ID != nas || len(m.loop.taken[2].Containers) != 0 {
			t.Errorf("%d", got)
		}
		if err := stop(); err != nil {
			t.Error(err)
		}
		m.join(laptop)
		if now, _ := os.ReadFile(agent.File(m.o.AgentStateDir)); !bytes.Equal(now, before) {
			t.Error("the state is another one")
		}
		if files, _ := os.ReadDir(m.o.AgentStateDir); len(files) != 1 {
			t.Errorf("it wrote into the agent's directory: %v", files)
		}
	})
}

// Without the service it starts from the list on disk, and asks with the pauses of the peer list.
func TestTheServiceIsAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.join(laptop)
		m.service.logs = []control.LogQuestion{{ID: "old", Container: container, Limit: 1}}
		stop := m.start()
		m.loop.set(control.StateRunning)
		m.after(0) // a report leaves at once
		_ = stop()
		if _, ok := m.service.answers["old"]; !ok {
			t.Error("a question in the first list has no answer")
		}

		m.service.status, m.service.lists = 503, nil
		start := time.Now()
		stop = m.start()
		defer func() { _ = stop() }()
		if got := m.loop.revisions(); !slices.Equal(got, []int64{1}) || m.loop.asked != 0 || len(m.loop.taken[0].Logs) != 0 {
			t.Fatalf("it starts with %d, %d old questions", got, m.loop.asked)
		}
		m.after(3 * time.Minute)
		var at []int
		for _, call := range m.service.lists {
			at = append(at, int(call.Sub(start).Seconds()))
		}
		if !slices.Equal(at, []int{0, 5, 15, 35, 75, 135}) {
			t.Errorf("asked after %d s", at)
		}
		if st := m.status(); !strings.HasPrefix(st.Service, "no answer") || st.Wanted != 1 {
			t.Errorf("%+v", st)
		}
		// Of all that changes meanwhile only the newest arrives.
		m.service.reports = nil
		for _, state := range []string{control.StateExited, control.StateGone} {
			m.loop.set(state)
			synctest.Wait() // a report that is on its way arrives when the service comes back right then, and says what was so when it left
		}
		m.service.see(func() { m.service.status = 0 })
		m.after(time.Minute)
		if r := m.service.reports; len(r) == 0 || r[0].Containers[0].State != control.StateGone || m.status().Service != "ok" {
			t.Errorf("%+v, %+v", r, m.status())
		}
		// The list is the same: its ETag was kept, and it is not taken again.
		if got := m.loop.revisions(); !slices.Equal(got, []int64{1}) {
			t.Errorf("%d", got)
		}

		m.service.change(func() { m.service.status, m.service.code = 401, control.AgentRefused })
		m.after(time.Minute)
		if st := m.status(); !strings.HasPrefix(st.Service, "refused") {
			t.Errorf("%+v", st)
		}
	})
}

func TestTheReports(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.join(laptop)
		defer m.start()()
		start := time.Now()
		for _, state := range []string{control.StatePulling, control.StateRunning} {
			m.loop.set(state)
			synctest.Wait()
			if n := len(m.service.reports); n == 0 || m.service.reports[n-1].Containers[0].State != state || !m.service.reported[n-1].Equal(start) {
				t.Fatalf("%s is not reported at once: %v", state, m.service.reported)
			}
		}
		before := len(m.service.reports)
		m.after(2 * repeated)
		if n := len(m.service.reports) - before; n != 2 {
			t.Errorf("%d reports in a minute without a change", n)
		}
		// However many changes there are, the reports stay below the limit of the service, and the last change is not late.
		before = len(m.service.reports)
		for range 1000 {
			m.loop.set(control.StateStarting)
			time.Sleep(10 * time.Millisecond)
			synctest.Wait()
		}
		m.loop.set(control.StateRunning)
		m.after(time.Second / reportsPerSecond)
		if n := len(m.service.reports) - before; n < 10*reportsPerSecond || n > 10*reportsPerSecond+reportsAtOnce+1 {
			t.Errorf("%d reports in ten seconds with a thousand changes", n)
		}
		if r := m.service.reports; r[len(r)-1].Containers[0].State != control.StateRunning {
			t.Error("the last change is late")
		}
		m.after(5 * time.Second)
		m.service.see(func() { m.service.inspect = []string{container} })
		m.loop.set(control.StateRunning)
		m.after(0) // a report leaves at once
		if d := m.service.documents; !slices.Equal(d, []string{"hash {}"}) {
			t.Errorf("%q", d)
		}
		// One that is refused as wrong is not repeated, and the next one is.
		m.service.see(func() { m.service.status, m.service.code = 400, control.InvalidRequest })
		m.loop.set(control.StateExited)
		m.after(0) // a report leaves at once
		n := 0
		m.service.see(func() { m.service.status, n = 0, len(m.service.reports) })
		m.after(2 * repeated)
		if len(m.service.reports) != n {
			t.Error("a refused report is sent again")
		}
		m.loop.set(control.StateGone)
		m.after(0) // a report leaves at once
		if len(m.service.reports) != n+1 {
			t.Error("the report after a refused one is missing")
		}
	})
}

// A service with an older database, or an empty one, hears at once what is here: until then it would give the same container to
// another node.
func TestTheServiceHasLostItsDatabase(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.join(laptop)
		m.service.revision = 7
		defer m.start()()
		m.loop.set(control.StateRunning)
		m.after(time.Second)
		m.service.change(func() {})
		m.after(time.Second)
		if n := len(m.service.reports); n != 1 {
			t.Fatalf("%d reports after a newer list", n)
		}
		m.loop.mu.Lock()
		m.loop.beforeTake = func(w *control.WantedList) {
			if w.Revision == 1 {
				time.Sleep(time.Millisecond)
			}
		}
		m.loop.mu.Unlock()
		m.service.change(func() { m.service.revision = 0 })
		m.after(time.Millisecond) // a report leaves at once, after Take
		if r := m.service.reports; len(r) != 2 || r[1].Revision != 1 {
			t.Errorf("%d reports after an older list: %+v", len(r), r)
		}
	})
}

func TestTheQuestionsAboutLogs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.join(laptop)
		defer m.start()()
		ask := func(id string, limit int) {
			m.service.change(func() {
				m.service.logs = append(m.service.logs, control.LogQuestion{ID: id, Container: container, Limit: limit})
			})
			synctest.Wait()
		}
		ask("one", 1)
		ask("two", 1000)
		m.service.change(func() {}) // both are still in the list
		synctest.Wait()
		if m.loop.asked != 2 || len(m.service.answers["one"].Lines) != 1 || m.service.answers["two"].Problem == nil { // 1.1 MB
			t.Errorf("asked %d times: %d answers", m.loop.asked, len(m.service.answers))
		}
		if m.loop.taken[len(m.loop.taken)-1].Logs != nil {
			t.Error("the loop gets the questions in its list")
		}
	})
}

func TestAnotherProgramEndsTheProcess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		ended := make(chan error, 1)
		go func() { ended <- Run(t.Context(), m.o) }()
		synctest.Wait()
		m.after(10 * time.Minute)
		_ = os.WriteFile(m.o.Program+".new", []byte("one"), 0o700)
		select {
		case err := <-ended:
			t.Fatalf("it ends by itself: %v", err)
		default:
		}
		_ = os.Rename(m.o.Program+".new", m.o.Program)
		m.after(lookAtProgram)
		select {
		case err := <-ended:
			if err != nil {
				t.Error(err)
			}
		default:
			t.Error("it goes on with the old program")
		}
	})
}

// An end of the loop is one of the process.
func TestTheLoopEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.o.Loop = func(*Process) (Loop, error) { return &broken{}, nil }
		if err := Run(t.Context(), m.o); err == nil || err.Error() != "broken" {
			t.Error(err)
		}
	})
}

type broken struct{ noDocker }

func (*broken) Run(context.Context) error { return errors.New("broken") }

// Without a loop the program reports that there is no Docker.
func TestWithoutALoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		m.o.Loop = nil
		m.join(laptop)
		m.service.logs = []control.LogQuestion{{ID: "one", Container: container, Limit: 1}}
		defer m.start()()
		m.after(0) // a report leaves at once
		if r := m.service.reports; len(r) == 0 || r[0].Docker != nil || r[0].Containers == nil || len(r[0].Containers) != 0 || m.service.answers["one"].Problem == nil {
			t.Errorf("%+v %+v", r, m.service.answers)
		}
		if st := m.status(); st.Service != "ok" || st.Docker != "" || st.Wanted != 1 || st.Running != 0 {
			t.Errorf("%+v", st)
		}
	})
}

func TestTheSecrets(t *testing.T) {
	dir := t.TempDir()
	log := slog.New(slog.DiscardHandler)
	key, err := loadSealing(dir, log)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "sealing.key")
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", info, err)
	}
	if again, err := loadSealing(dir, log); err != nil || *again != *key {
		t.Errorf("another key after a start: %v", err)
	}
	seal := func(content string) *control.WantedContainer {
		raw, err := box.SealAnonymous(nil, []byte(content), &key.public, rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		sealed, to := base64.StdEncoding.EncodeToString(raw), key.name()
		return &control.WantedContainer{SecretNames: []string{"TOKEN"}, Sealed: &sealed, SealedFor: &to}
	}
	p := &Process{key: key}
	c := seal(`{"secrets":{"TOKEN":"hush"},"registryLogin":{"username":"u","password":"hush"}}`)
	s, err := p.Open(c)
	if err != nil || s.Values["TOKEN"] != "hush" || s.Login.Password != "hush" {
		t.Fatal(err)
	}
	var shown bytes.Buffer
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		fmt.Fprintf(&shown, verb+verb+verb, s, &s, s.Login)
	}
	slog.New(slog.NewJSONHandler(&shown, nil)).Info("x", "secrets", s, "pointer", &s, "login", s.Login)
	if strings.Contains(shown.String(), "hush") {
		t.Errorf("they are shown: %s", shown.String())
	}
	if s, err := p.Open(&control.WantedContainer{}); err != nil || len(s.Values) > 0 || s.Login != nil {
		t.Errorf("without secrets: %v", err)
	}
	for name, content := range map[string]string{"no JSON": `{"secrets":{"TOKEN":"hush"`, "another type": `{"secrets":{"TOKEN":["hush"]}}`, "a missing one": `{"secrets":{"X":"hush"}}`, "one without a name": `{"secrets":{"TOKEN":"a","X":"hush"}}`} {
		if _, err := p.Open(seal(content)); err == nil || strings.Contains(err.Error(), "hush") {
			t.Errorf("%s: %v", name, err)
		}
	}
	*c.Sealed = "AAAA" + (*c.Sealed)[4:]
	if _, err := p.Open(c); err == nil || errors.Is(err, ErrOtherKey) {
		t.Errorf("damaged: %v", err)
	}

	_ = os.WriteFile(file, []byte("half"), 0o600)
	if p.key, err = loadSealing(dir, log); err != nil || *p.key == *key {
		t.Errorf("a damaged key: %v", err)
	}
	if _, err := p.Open(c); !errors.Is(err, ErrOtherKey) {
		t.Errorf("for another key: %v", err)
	}
	_ = os.Remove(file)
	_ = os.Mkdir(file, 0o700)
	if _, err := loadSealing(dir, log); err == nil {
		t.Error("a key that cannot be read is replaced")
	}
}

// Once a node has migrated (or joined with control.json), changing url/audience in state.json has no effect on
// nodes-agent docker, while a legitimate update to control.json is picked up.
func TestTheProcessIgnoresAnAddressInTheState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMachine(t)
		var hostsMu sync.Mutex
		hosts := map[string]int{}
		inner := m.service
		m.o.HTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			hostsMu.Lock()
			hosts[r.URL.Host]++
			hostsMu.Unlock()
			if r.URL.Host == "nodes.other.example" {
				r = r.Clone(r.Context())
				r.URL.Host = "nodes.example.org"
			}
			return inner.RoundTrip(r)
		})}

		// Pre-migration node: only state.json exists, no control.json.
		m.join(laptop)
		stop := m.start()
		defer func() { _ = stop() }()
		m.after(lookAtState)
		if st := m.status(); st.Service != "ok" {
			t.Fatalf("after one-time migration: %+v", st)
		}
		if ctrl, err := agent.LoadControl(m.o.ControlFile); err != nil || ctrl.URL != "https://nodes.example.org" {
			t.Fatalf("migrated control file: %+v %v", ctrl, err)
		}

		// The network process rewrites state.json with an attacker's control service URL and audience.
		st, err := agent.Load(m.o.AgentStateDir)
		if err != nil {
			t.Fatal(err)
		}
		st.URL = "https://nodes.attacker.example"
		st.Audience = "attacker.example"
		if err := st.Save(m.o.AgentStateDir); err != nil {
			t.Fatal(err)
		}
		m.after(time.Minute)
		hostsMu.Lock()
		attacked := hosts["nodes.attacker.example"]
		hostsMu.Unlock()
		if attacked != 0 {
			t.Fatalf("process contacted attacker URL from state.json (%d calls)", attacked)
		}
		if strings.Count(m.log.String(), "the node of this machine") != 1 {
			t.Errorf("process restarted session on tampered state.json: %s", m.log.String())
		}

		// A legitimate re-join updates control.json: the process detects the change and switches to the new control service.
		if err := agent.SaveControl(m.o.ControlFile, "https://nodes.other.example", ""); err != nil {
			t.Fatal(err)
		}
		m.after(lookAtState)
		hostsMu.Lock()
		switched := hosts["nodes.other.example"]
		hostsMu.Unlock()
		if switched == 0 {
			t.Error("process did not pick up updated control.json")
		}
		if strings.Count(m.log.String(), "the node of this machine") != 2 {
			t.Errorf("expected session restart on updated control.json: %s", m.log.String())
		}

		// A damaged control.json never falls back to state.json.
		_ = os.WriteFile(m.o.ControlFile, []byte("{"), 0o600)
		m.after(time.Minute)
		hostsMu.Lock()
		attacked = hosts["nodes.attacker.example"]
		hostsMu.Unlock()
		if attacked != 0 {
			t.Fatalf("process fell back to state.json after damaged control.json (%d calls)", attacked)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
