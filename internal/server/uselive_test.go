package server_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

const useLivePath = "/nodes/api/use/live"

// watcher is a page with one connection.
type watcher struct {
	t    *testing.T
	conn *websocket.Conn
	rows map[string]apigen.LiveUse // by kind/id
	node map[string]apigen.LiveNodeUse
	gone map[string]bool
	no   map[string]bool // refused
	list int64
}

func dialUse(t *testing.T, e *testkit.Env, url, caller, origin string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	return websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(url, "http")+useLivePath, &websocket.DialOptions{
		Subprotocols: []string{auth.WebSocketBearerMarker, e.Bearer(t, caller)}, HTTPHeader: http.Header{"Origin": {origin}}})
}

func watches(t *testing.T, e *testkit.Env, url, caller string) *watcher {
	t.Helper()
	conn, _, err := dialUse(t, e, url, caller, "https://qits."+testkit.Domain)
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadLimit(1 << 20)
	t.Cleanup(func() { _ = conn.CloseNow() })
	return &watcher{t: t, conn: conn, rows: map[string]apigen.LiveUse{}, node: map[string]apigen.LiveNodeUse{}, gone: map[string]bool{}, no: map[string]bool{}}
}

// asks sends the list, of kind/id.
func (w *watcher) asks(subjects ...string) *watcher {
	w.t.Helper()
	list := []map[string]string{}
	for _, s := range subjects {
		kind, id, _ := strings.Cut(s, "/")
		list = append(list, map[string]string{"kind": kind, "id": id})
	}
	w.list++
	raw, _ := json.Marshal(map[string]any{"subscribe": list, "list": w.list})
	if err := w.conn.Write(w.t.Context(), websocket.MessageText, raw); err != nil {
		w.t.Fatal(err)
	}
	return w.until("ready", func() bool { return false })
}

// until reads until is says so, or until ready.
func (w *watcher) until(what string, is func() bool) *watcher {
	w.t.Helper()
	if is() {
		return w
	}
	ctx, cancel := context.WithTimeout(w.t.Context(), 20*time.Second)
	defer cancel()
	for {
		_, raw, err := w.conn.Read(ctx)
		if err != nil {
			w.t.Fatalf("no %s: %v", what, err)
		}
		var f struct {
			Kind, ID string
			Gone     bool
			Row      json.RawMessage
			List     int64
		}
		if err := json.Unmarshal(raw, &f); err != nil {
			w.t.Fatal(err)
		}
		key := f.Kind + "/" + f.ID
		switch {
		case f.Kind == "ready":
			if what == "ready" && f.List == w.list {
				return w
			}
		case f.Kind == "ping":
		case f.Gone:
			w.gone[key] = true
			delete(w.rows, key)
			delete(w.node, key)
		case f.Kind == "refused":
			w.no[f.ID] = true
		case f.Kind == "node":
			var row apigen.LiveNodeUse
			_ = json.Unmarshal(f.Row, &row)
			w.node[key] = row
		default:
			var row apigen.LiveUse
			if err := json.Unmarshal(f.Row, &row); err != nil {
				w.t.Fatal(err)
			}
			w.rows[key] = row
			delete(w.gone, key)
		}
		if is() {
			return w
		}
	}
}

func (w *watcher) closes(code websocket.StatusCode, reason string) {
	w.t.Helper()
	ctx, cancel := context.WithTimeout(w.t.Context(), 20*time.Second)
	defer cancel()
	for {
		_, _, err := w.conn.Read(ctx)
		if err == nil {
			continue
		}
		closed := websocket.CloseError{}
		if !errors.As(err, &closed) || closed.Code != code || !strings.Contains(closed.Reason, reason) {
			w.t.Fatalf("closed with %v, not %d %q", err, code, reason)
		}
		return
	}
}

// reading is a container of a report, read at 7:59 and at seconds.
func reading(n int, name string, seconds int, anon, cpuMs int64, more map[string]any) map[string]any {
	c := used(name, map[string]any{"id": fmt.Sprintf("%064x", n), "at": fmt.Sprintf("2026-01-05T07:59:%02dZ", seconds), "cpuMs": cpuMs})
	memory := c["memory"].(map[string]any)
	memory["anonBytes"], memory["highestAnonBytes"], memory["limitBytes"] = anon, anon+1, 1000
	maps.Copy(c, more)
	return c
}

func machineAt(seconds int, cpuMs int64) map[string]any {
	return map[string]any{"at": fmt.Sprintf("2026-01-05T07:59:%02dZ", seconds), "cores": 2, "cpuMs": cpuMs, "memoryBytes": 100, "usedBytes": 50, "readBytes": nil, "writeBytes": nil}
}

func sendsUse(t *testing.T, m *machine, live bool, node any, containers ...any) {
	t.Helper()
	body := map[string]any{"node": node, "containers": append([]any{}, containers...)}
	if live {
		body["live"] = true
	}
	m.Must(t, "", "PUT", usagePath, body, nil, m.headers(t)...)
}

func number[N int64 | float64](v *N) any {
	if v == nil {
		return nil
	}
	return *v
}

// One connection has all that a page shows, of all nodes, and new figures come by themselves.
func TestOneConnectionForAPage(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha, beta := withDocker(t, e, 1, "alpha", 4000), withDocker(t, e, 2, "beta", 4000)
	put(t, e, cid(1), request(100, nil))
	e.Exec(t, "UPDATE container SET consumer = 'qits-workspaces', reference = 'ws-7' WHERE id = $1", cid(1))
	shop := func(version string) map[string]any { return map[string]any{"application": "shop", "version": version} }
	workspace := map[string]any{"container": cid(1), "consumer": "qits-workspaces"}
	sendsUse(t, alpha, false, machineAt(0, 1000), reading(1, "shop.1", 0, 100, 1000, shop("1")), reading(2, "ws", 0, 7, 0, workspace), reading(3, "other", 0, 9, 0, map[string]any{"application": "bank"}))
	sendsUse(t, beta, false, machineAt(0, 0), reading(4, "shop.2", 0, 200, 0, shop("2")))

	page := watches(t, e, e.URL, testkit.Admin).asks("deployment/shop", "workspace/ws-7", "node/alpha", "deployment/unheard of")
	if len(page.rows) != 2 || len(page.node) != 1 {
		t.Fatalf("got %v and %v", page.rows, page.node)
	}
	row := page.rows["deployment/shop"]
	if row.Use.Running != 2 || number(row.Use.WorkingSetBytes) != int64(300) || number(row.Use.LimitBytes) != int64(2000) || row.Use.CpuCores != nil || number(row.Use.WorkingSetPeakBytes) != int64(201) {
		t.Errorf("the first sum: %+v", row.Use)
	}
	if len(row.Versions) != 2 || number(row.Versions[1].Use.WorkingSetBytes) != int64(200) || row.Containers[1].Node != "beta" {
		t.Errorf("its parts: %+v", row)
	}

	sendsUse(t, alpha, true, machineAt(5, 6000), reading(1, "shop.1", 5, 150, 3500, shop("1")), reading(2, "ws", 5, 7, 0, workspace), reading(3, "other", 5, 10, 0, map[string]any{"application": "bank"}))
	page.until("the new figures", func() bool { return number(page.rows["deployment/shop"].Use.WorkingSetBytes) == int64(350) })
	page.until("those of the node", func() bool { return number(page.node["node/alpha"].CpuCores) == 1.0 })
	if row = page.rows["deployment/shop"]; number(row.Use.CpuCores) != 0.5 || number(row.Containers[0].Use.CpuCores) != 0.5 {
		t.Errorf("processors: %+v", row)
	}

	// A report that was overtaken on the way changes nothing.
	sendsUse(t, alpha, true, nil, reading(1, "shop.1", 3, 999, 2000, shop("1")))
	sendsUse(t, alpha, true, machineAt(6, 6000), reading(1, "shop.1", 6, 151, 3500, shop("1")), reading(2, "ws", 6, 7, 0, workspace), reading(3, "other", 6, 10, 0, map[string]any{"application": "bank"}))
	page.until("the next figures", func() bool {
		if sum := number(page.rows["deployment/shop"].Use.WorkingSetBytes); sum != int64(350) {
			if sum != int64(351) {
				t.Fatalf("older figures: %v", sum)
			}
			return true
		}
		return false
	})

	// Another list, on the same connection.
	page.asks("deployment/bank", "deployment/shop")
	if number(page.rows["deployment/bank"].Use.WorkingSetBytes) != int64(10) || !page.gone["workspace/ws-7"] || !page.gone["node/alpha"] {
		t.Errorf("after the change: %v, gone %v", page.rows, page.gone)
	}
	// A task ends, and then the last one: by its closing record, and by a report without it.
	sendsUse(t, alpha, false, nil, reading(1, "shop.1", 7, 151, 3600, map[string]any{"application": "shop", "version": "1", "endedAt": "2026-01-05T07:59:07Z"}))
	page.until("the end of a task", func() bool { return len(page.rows["deployment/shop"].Containers) == 1 })
	sendsUse(t, beta, false, machineAt(9, 0))
	page.until("the end of all", func() bool { return page.gone["deployment/shop"] })
}

// The agents report every 5 s only while somebody looks, and only what comes each minute goes on.
func TestNobodyPaysForFiguresThatNobodyWatches(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	var passed atomic.Int64
	e.Nodes.Usage = func(context.Context, nodes.UsageOf) error { passed.Add(1); return nil }
	until := func() string {
		var list struct{ WatchUntil *time.Time }
		e.Must(t, "", "GET", wantedPath, nil, &list, alpha.headers(t)...)
		if list.WatchUntil == nil {
			return ""
		}
		return list.WatchUntil.Sub(e.Clock.Now()).String()
	}
	if got := until(); got != "" {
		t.Fatalf("nobody looks, and yet %s", got)
	}
	page := watches(t, e, e.URL, testkit.Admin)
	page.asks()
	if got := until(); got != "" {
		t.Fatalf("it looks at nothing, and yet %s", got)
	}
	page.asks("deployment/shop")
	if got := until(); got != "2m0s" {
		t.Fatalf("while somebody looks: %q", got)
	}
	sendsUse(t, alpha, true, machineAt(0, 0), reading(1, "shop.1", 0, 1, 0, map[string]any{"application": "shop"}))
	page.until("the figures", func() bool { return len(page.rows) == 1 })
	if n := passed.Load(); n != 0 {
		t.Errorf("%d reports in between were passed on", n)
	}
	sendsUse(t, alpha, false, machineAt(1, 0), reading(1, "shop.1", 1, 1, 0, map[string]any{"application": "shop"}))
	if n := passed.Load(); n != 1 {
		t.Errorf("%d reports of a minute were passed on", n)
	}
	// It goes on while the page is open, and ends by itself after.
	e.Clock.Add(90 * time.Second)
	for deadline := time.Now().Add(20 * time.Second); until() != "2m0s"; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("it is not said again: %q", until())
		}
	}
	_ = page.conn.Close(websocket.StatusNormalClosure, "")
	e.Clock.Add(2*time.Minute + time.Second)
	time.Sleep(6 * time.Second) // more than one look
	if got := until(); got != "" {
		t.Errorf("the page is closed, and yet %s", got)
	}
}

// What a caller sees is what the read of qits-observability would tell it.
func TestWhoSeesWhichUse(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	sendsUse(t, alpha, false, machineAt(0, 0), reading(1, "shop.1", 0, 1, 0, map[string]any{"application": "shop"}), reading(2, "somebodys", 0, 2, 0, nil))
	for caller, all := range map[string]bool{testkit.Admin: true, "qits:admin-agent": true, "dev-qits-release of qits": true, "qits:agent": false, "qits:desk-admin": false} {
		page := watches(t, e, e.URL, caller).asks("deployment/shop", "unknown/somebodys", "node/alpha", "planet/mars")
		if len(page.rows["deployment/shop"].Containers) != 1 || len(page.node) != 1 || !page.no["planet/mars"] {
			t.Errorf("%s: %v %v %v", caller, page.rows, page.node, page.no)
		}
		if _, sees := page.rows["unknown/somebodys"]; sees != all || page.no["unknown/somebodys"] == all {
			t.Errorf("%s sees it: %v, refused %v", caller, sees, page.no)
		}
	}
	for caller, origin := range map[string]string{"qits:desk": "https://qits." + testkit.Domain, testkit.Admin: "https://evil.example.com"} {
		if _, res, err := dialUse(t, e, e.URL, caller, origin); err == nil || res == nil || res.StatusCode != 403 {
			t.Errorf("%s of %s: %v %v", caller, origin, res, err)
		}
	}
	// A token in the subprotocols, as above, is refused by auth before the handler is asked. One in the header gets to it.
	if status, _, body := e.Call(t, testkit.Admin, "GET", useLivePath, nil, "Connection", "Upgrade", "Upgrade", "websocket", "Origin", "https://evil.example.com"); status != 403 ||
		string(body) != "origin not allowed\n" {
		t.Errorf("another origin: %d %q", status, body)
	}
	e.Refused(t, 426, "invalid-request", testkit.Admin, "GET", useLivePath, nil)
}

// One caller cannot take the connections of all, also not with ones that ask for nothing.
func TestTheConnectionsOfOneCaller(t *testing.T) {
	e := testkit.Start(t)
	var open []*watcher
	for range nodes.MaxUseStreamsPerCaller {
		open = append(open, watches(t, e, e.URL, testkit.Admin))
	}
	home := "https://qits." + testkit.Domain
	if _, res, err := dialUse(t, e, e.URL, testkit.Admin, home); err == nil || res == nil || res.StatusCode != 503 {
		t.Fatalf("one more: %v %v", res, err)
	}
	watches(t, e, e.URL, "qits:agent").asks("deployment/shop") // another caller
	_ = open[0].conn.Close(websocket.StatusNormalClosure, "")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		conn, _, err := dialUse(t, e, e.URL, testkit.Admin, home)
		if err == nil {
			_ = conn.CloseNow()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after one left: %v", err)
		}
	}
}

// Lists that come all the time cost no more than five a second, and the newest one counts.
func TestListsThatComeFast(t *testing.T) {
	e := testkit.Start(t)
	page := watches(t, e, e.URL, testkit.Admin).asks("deployment/a")
	began := time.Now()
	for n := range 100 {
		page.list++
		message := fmt.Sprintf(`{"list":%d,"subscribe":[{"kind":"deployment","id":"a%d"}]}`, page.list, n)
		if err := page.conn.Write(t.Context(), websocket.MessageText, []byte(message)); err != nil {
			t.Fatal(err)
		}
	}
	readies := 0
	for {
		_, raw, err := page.conn.Read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var f struct {
			Kind string
			List int64
		}
		_ = json.Unmarshal(raw, &f)
		if f.Kind == "ready" {
			readies++
		}
		if f.List == page.list {
			break
		}
	}
	if most := 2 + int(time.Since(began)/(200*time.Millisecond)); readies > most {
		t.Errorf("%d lists were read in %s", readies, time.Since(began))
	}
}

// What cannot be is in the log once a minute, and not every 5 s.
func TestALiveReportFillsNoLog(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	said := func() int { return strings.Count(e.Log.String(), "figures of a node were left out") }
	wrong := reading(1, "x", 0, -1, 0, nil)
	sendsUse(t, alpha, true, machineAt(0, 0), wrong)
	if said() != 0 {
		t.Error("a live report is told")
	}
	sendsUse(t, alpha, false, machineAt(0, 0), wrong)
	if said() != 1 {
		t.Errorf("that of the minute is told %d times", said())
	}
}

func TestTheListThatCannotBe(t *testing.T) {
	e := testkit.Start(t)
	many := strings.Repeat(`{"kind":"deployment","id":"a"},`, nodes.MaxUseSubjects)
	for message, reason := range map[string]string{
		"rubbish": "send", `{}`: "send", `{"subscribe":[{"kind":"deployment"}]}`: "a kind and an id", `{"subscribe":[` + many + `{"kind":"deployment","id":"b"}]}`: "201 subjects",
	} {
		page := watches(t, e, e.URL, testkit.Admin).asks("deployment/shop")
		if err := page.conn.Write(t.Context(), websocket.MessageText, []byte(message)); err != nil {
			t.Fatal(err)
		}
		page.closes(websocket.StatusPolicyViolation, reason)
	}
}

// A page that does not read holds neither the agents nor another page up, and a service that ends says so to everybody.
func TestAPageThatDoesNotRead(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 4000)
	list := func(second int) []any {
		var all []any
		for n := range 300 {
			all = append(all, reading(n+1, fmt.Sprintf("shop.%d.%s", n, strings.Repeat("x", 200)), second, int64(second+1), 0, map[string]any{"application": "shop"}))
		}
		return all
	}
	sendsUse(t, alpha, false, machineAt(0, 0), list(0)...)
	watches(t, e, e.URL, testkit.Admin).asks("deployment/shop") // and reads nothing more
	page := watches(t, e, e.URL, testkit.Admin).asks("deployment/shop")
	began := time.Now()
	for second := 1; second < 50; second++ {
		sendsUse(t, alpha, true, machineAt(second, 0), list(second)...)
		page.until("the figures", func() bool { return number(page.rows["deployment/shop"].Use.WorkingSetBytes) == int64(300*(second+1)) })
	}
	if took := time.Since(began); took > 30*time.Second {
		t.Errorf("it took %s", took)
	}
}

// Figures of a node that is away are none of now.
func TestANodeThatIsAwayUsesNothingKnown(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha, beta := withDocker(t, e, 1, "alpha", 4000), withDocker(t, e, 2, "beta", 4000)
	shop := map[string]any{"application": "shop"}
	sendsUse(t, alpha, false, machineAt(0, 0), reading(1, "shop.1", 0, 1, 0, shop))
	sendsUse(t, beta, false, machineAt(0, 0), reading(2, "shop.2", 0, 2, 0, shop))
	page := watches(t, e, e.URL, testkit.Admin).asks("deployment/shop", "node/alpha")
	e.Clock.Add(4 * time.Minute)
	sendsUse(t, beta, false, machineAt(1, 0), reading(2, "shop.2", 1, 2, 0, shop))
	e.Clock.Add(2 * time.Minute)
	page.until("the end of alpha's", func() bool { return len(page.rows["deployment/shop"].Containers) == 1 && page.gone["node/alpha"] })
	if again := watches(t, e, e.URL, testkit.Admin).asks("deployment/shop"); again.rows["deployment/shop"].Containers[0].Node != "beta" {
		t.Errorf("a new page: %+v", again.rows)
	}
}

func TestTheStreamOfUseEndsWithTheService(t *testing.T) {
	e := testkit.Start(t)
	ctx, stop := context.WithCancel(t.Context())
	page := func() *watcher { return watches(t, e, e.URL, testkit.Admin) }
	e.Nodes.StartLive(ctx) // instead of the one of Serve
	open := page().asks("deployment/shop")
	stop()
	open.closes(websocket.StatusServiceRestart, "shutting down")
	later := page()
	_ = later.conn.Write(t.Context(), websocket.MessageText, []byte(`{"subscribe":[]}`))
	later.closes(websocket.StatusServiceRestart, "")
}
