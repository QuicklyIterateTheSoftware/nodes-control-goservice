package server_test

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// resources is what an agent sends.
func resources(mountPoints ...string) map[string]any {
	fileSystems := []any{}
	for _, m := range mountPoints {
		fileSystems = append(fileSystems, map[string]any{"mountPoint": m, "sizeBytes": 1000, "usedBytes": 400, "availableBytes": 550})
	}
	return map[string]any{
		"memory":                  map[string]any{"totalBytes": 8 << 30, "availableBytes": 6 << 30, "usedBytes": 2 << 30},
		"cpu":                     map[string]any{"cores": 4, "busyPercent": 12.5},
		"fileSystems":             fileSystems,
		"unmeasurableMountPoints": []string{"/home"},
	}
}

type nodeResources struct {
	NodeID, Target, State string
	ReceivedAt            *time.Time
	AgeSeconds            *int64
	Memory                *struct{ TotalBytes, AvailableBytes, UsedBytes int64 }
	CPU                   *struct {
		Cores       int
		BusyPercent *float64
	}
	Load        any
	FileSystems []struct {
		MountPoint                           string
		SizeBytes, UsedBytes, AvailableBytes int64
	}
	UnmeasurableMountPoints []string
}

// load is of an LXC whose work waits for its disk.
func load() map[string]any {
	return map[string]any{
		"seconds": 30.0,
		"average": map[string]any{"oneMinute": 23.7, "cpus": 12.0, "of": "host"},
		"busy":    map[string]any{"percent": 17.0, "cpus": 12.0, "of": "host"},
		"waiting": map[string]any{"cpuPercent": 1.2, "ioPercent": 93.4, "allIoPercent": 71.0, "of": "container"},
	}
}

func readResources(t *testing.T, e *testkit.Env) map[string]nodeResources {
	t.Helper()
	var list []nodeResources
	e.Must(t, "qits:agent", "GET", "/nodes/api/resources", nil, &list)
	out := map[string]nodeResources{}
	var order []string
	for _, r := range list {
		out[r.Target] = r
		order = append(order, r.Target)
	}
	var nodes []struct{ Target string }
	e.Must(t, "qits:agent", "GET", "/nodes/api/nodes", nil, &nodes)
	var want []string
	for _, n := range nodes {
		want = append(want, n.Target)
	}
	if strings.Join(order, " ") != strings.Join(want, " ") {
		t.Errorf("the nodes are %q, listNodes has %q", order, want)
	}
	return out
}

func putResources(t *testing.T, e *testkit.Env, node int, name string, body any) {
	t.Helper()
	e.Must(t, "", "PUT", "/nodes/api/agent/resources", body, nil, e.Agent(t, testkit.ID(node), name)...)
}

func TestResources(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop", "spare")
	e.Join(t, "platform", "platform")
	e.Join(t, "laptop", "laptop")
	e.Quiet(t)

	putResources(t, e, 2, "laptop", resources("/", "/boot/efi"))
	e.Clock.Add(30 * time.Second)
	got := readResources(t, e)
	laptop := got["laptop"]
	if laptop.State != "current" || *laptop.AgeSeconds != 30 || !laptop.ReceivedAt.Equal(e.Clock.Now().Add(-30*time.Second)) ||
		laptop.Memory.TotalBytes != 8<<30 || laptop.CPU.Cores != 4 || *laptop.CPU.BusyPercent != 12.5 || len(laptop.FileSystems) != 2 ||
		laptop.FileSystems[1].MountPoint != "/boot/efi" || laptop.FileSystems[1].AvailableBytes != 550 || strings.Join(laptop.UnmeasurableMountPoints, " ") != "/home" {
		t.Errorf("laptop: %+v", laptop)
	}
	for _, name := range []string{"platform", "spare"} {
		if r := got[name]; r.State != "missing" || r.ReceivedAt != nil || r.AgeSeconds != nil || r.Memory != nil || r.CPU != nil ||
			r.FileSystems == nil || len(r.FileSystems) != 0 || r.UnmeasurableMountPoints == nil || len(r.UnmeasurableMountPoints) != 0 {
			t.Errorf("%s: %+v", name, r)
		}
	}

	e.Clock.Add(31*time.Second + 500*time.Millisecond)
	if r := readResources(t, e)["laptop"]; r.State != "out-of-date" || *r.AgeSeconds != 61 {
		t.Errorf("after 61.5 s: %s, %d s", r.State, *r.AgeSeconds)
	}

	// Each call replaces the last values; a busy share is null until the agent has two samples.
	body := resources("/")
	body["cpu"] = map[string]any{"cores": 2, "busyPercent": nil}
	body["unmeasurableMountPoints"] = []string{}
	putResources(t, e, 2, "laptop", body)
	if r := readResources(t, e)["laptop"]; r.State != "current" || *r.AgeSeconds != 0 || r.CPU.Cores != 2 || r.CPU.BusyPercent != nil ||
		len(r.FileSystems) != 1 || r.UnmeasurableMountPoints == nil || len(r.UnmeasurableMountPoints) != 0 {
		t.Errorf("replaced: %+v", r)
	}

	// A call counts as contact.
	e.Clock.Add(time.Hour)
	putResources(t, e, 2, "laptop", resources())
	if n := get(t, e, "laptop"); n.LastContactAt == nil || !n.LastContactAt.Equal(e.Clock.Now()) {
		t.Errorf("last contact %v", n.LastContactAt)
	}

	if events := e.Events.Take(); len(events) != 0 {
		t.Errorf("published %v", events)
	}
}

// Values of an agent tell nobody anything, and do not let out what is told later.
func TestResourcesAreNoChange(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop")
	e.Join(t, "platform", "platform")
	e.Join(t, "laptop", "laptop")
	e.Report(t, testkit.ID(2), "laptop", 27812, []string{"192.168.1.20"})
	e.Quiet(t)
	e.Report(t, testkit.ID(2), "laptop", 27812, []string{"192.168.1.21"}) // told at once
	if got := told(t, e); strings.Join(got, "|") != "2 report" {
		t.Fatalf("told: %q", got)
	}
	e.Report(t, testkit.ID(2), "laptop", 27812, []string{"192.168.1.22"}) // waits for a minute
	if got := told(t, e); len(got) != 0 {
		t.Fatalf("told at once: %q", got)
	}
	e.Clock.Add(2 * time.Minute)
	for range 3 {
		putResources(t, e, 2, "laptop", resources("/"))
	}
	if events := e.Events.Take(); len(events) != 0 {
		t.Errorf("published %v", events)
	}
	var untold int
	if err := e.Pool.QueryRow(context.Background(), "SELECT count(*) FROM untold WHERE change <> 'report'").Scan(&untold); err != nil || untold != 0 {
		t.Errorf("untold: %d %v", untold, err)
	}
	if got := rest(t, e, 0); strings.Join(got, "|") != "2 report" {
		t.Errorf("told later: %q", got)
	}
}

// The load comes back as it was sent, null stays null, and an agent of before, which sends none, takes the last one away.
func TestTheLoadOfANode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	e.Join(t, "laptop", "laptop")
	unknown := map[string]any{"seconds": nil, "average": nil, "busy": nil, "waiting": nil}
	some := load()
	some["average"].(map[string]any)["cpus"], some["waiting"].(map[string]any)["allIoPercent"] = nil, nil
	for name, sent := range map[string]any{"all": load(), "nothing is known": unknown, "some is not known": some, "null": nil} {
		body := resources("/")
		body["load"] = sent
		putResources(t, e, 1, "laptop", body)
		if got := readResources(t, e)["laptop"]; got.State != "current" || !reflect.DeepEqual(got.Load, sent) {
			t.Errorf("%s: %v, want %v", name, got.Load, sent)
		}
	}
	body := resources("/")
	body["load"] = load()
	putResources(t, e, 1, "laptop", body)
	putResources(t, e, 1, "laptop", resources("/"))
	if got := readResources(t, e)["laptop"]; got.State != "current" || got.Load != nil {
		t.Errorf("of an agent of before: %v", got.Load)
	}
}

func TestResourcesThatAreWrong(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "laptop")
	e.Join(t, "laptop", "laptop")
	long := "/" + strings.Repeat("a", 4096)
	many := []string{}
	for i := range 65 {
		many = append(many, "/m"+strings.Repeat("x", i))
	}
	loaded := func(part, field string, value any) func(map[string]any) {
		return func(b map[string]any) {
			l := load()
			if b["load"] = l; part == "" {
				l[field] = value
			} else if value == "missing" {
				delete(l[part].(map[string]any), field)
			} else {
				l[part].(map[string]any)[field] = value
			}
		}
	}
	for name, change := range map[string]func(map[string]any){
		"no time":            loaded("", "seconds", 0),
		"a negative load":    loaded("average", "oneMinute", -0.1),
		"a load of no cpu":   loaded("average", "cpus", 0),
		"a load of nobody":   loaded("average", "of", "missing"),
		"busy of no cpu":     loaded("busy", "cpus", 0),
		"too busy":           loaded("busy", "percent", 101),
		"busy of another":    loaded("busy", "of", "windows"),
		"busy of nobody":     loaded("busy", "of", "missing"),
		"waits too long":     loaded("waiting", "ioPercent", 100.1),
		"waits below 0":      loaded("waiting", "cpuPercent", -1),
		"all waits too long": loaded("waiting", "allIoPercent", 101),
		"waiting of nobody":  loaded("waiting", "of", "missing"),
		"negative memory":    func(b map[string]any) { b["memory"].(map[string]any)["usedBytes"] = -1 },
		"no core":            func(b map[string]any) { b["cpu"] = map[string]any{"cores": 0, "busyPercent": nil} },
		"no cpu":             func(b map[string]any) { delete(b, "cpu") },
		"busy over 100":      func(b map[string]any) { b["cpu"].(map[string]any)["busyPercent"] = 100.1 },
		"busy below 0":       func(b map[string]any) { b["cpu"].(map[string]any)["busyPercent"] = -0.1 },
		"no file systems":    func(b map[string]any) { delete(b, "fileSystems") },
		"no unmeasurable":    func(b map[string]any) { delete(b, "unmeasurableMountPoints") },
		"relative":           func(b map[string]any) { b["fileSystems"] = resources("home")["fileSystems"] },
		"too long":           func(b map[string]any) { b["fileSystems"] = resources(long)["fileSystems"] },
		"twice":              func(b map[string]any) { b["fileSystems"] = resources("/", "/")["fileSystems"] },
		"too many":           func(b map[string]any) { b["fileSystems"] = resources(many...)["fileSystems"] },
		"negative size":      func(b map[string]any) { b["fileSystems"].([]any)[0].(map[string]any)["sizeBytes"] = -5 },
		"unmeasurable twice": func(b map[string]any) { b["unmeasurableMountPoints"] = []string{"/home", "/home"} },
		"unmeasurable empty": func(b map[string]any) { b["unmeasurableMountPoints"] = []string{""} },
		"too many hidden":    func(b map[string]any) { b["unmeasurableMountPoints"] = many },
		"a string":           func(b map[string]any) { b["cpu"].(map[string]any)["cores"] = "4" },
	} {
		t.Run(name, func(t *testing.T) {
			body := resources("/")
			change(body)
			e.Refused(t, 400, "invalid-request", "", "PUT", "/nodes/api/agent/resources", body, e.Agent(t, testkit.ID(1), "laptop")...)
		})
	}
	if r := readResources(t, e)["laptop"]; r.State != "missing" {
		t.Errorf("stored: %+v", r)
	}
	e.Refused(t, 401, "agent-refused", "", "PUT", "/nodes/api/agent/resources", resources("/"), e.Agent(t, testkit.ID(1), "another")...)
}

// A removal, a new join and the end of the target take the values with them.
func TestResourcesGoWithTheNode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "platform", "laptop")
	e.Join(t, "platform", "platform")
	e.Join(t, "laptop", "laptop")
	putResources(t, e, 1, "platform", resources("/"))
	putResources(t, e, 2, "laptop", resources("/"))

	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/laptop", nil, nil)
	if r := readResources(t, e)["laptop"]; r.State != "missing" {
		t.Errorf("after the removal: %+v", r)
	}
	e.Refused(t, 401, "agent-refused", "", "PUT", "/nodes/api/agent/resources", resources("/"), e.Agent(t, testkit.ID(2), "laptop")...)
	if r := readResources(t, e)["laptop"]; r.State != "missing" {
		t.Errorf("a removed node stored: %+v", r)
	}

	e.Join(t, "laptop", "laptop")
	putResources(t, e, 2, "laptop", resources("/"))
	e.Join(t, "laptop", "new-laptop")
	if r := readResources(t, e)["laptop"]; r.State != "missing" {
		t.Errorf("after a new join: %+v", r)
	}

	if err := e.Nodes.TargetDeleted(t.Context(), testkit.ID(1)); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := e.Pool.QueryRow(context.Background(), "SELECT count(*) FROM node_resources").Scan(&left); err != nil || left != 0 {
		t.Errorf("%d rows left, %v", left, err)
	}
}
