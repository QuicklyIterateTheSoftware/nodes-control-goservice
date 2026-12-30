package server_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

type maintained struct {
	Holds       bool
	Maintenance *struct {
		Since      time.Time
		Until      *time.Time
		Reason     *string
		Containers string
	}
	NextStartsAt *time.Time
	Window       *struct {
		StartsAt   time.Time
		Until      *time.Time
		Containers string
		SetBy      string
		Holds      bool
	}
	Schedules []struct {
		ID, Start, End, Zone, Containers string
		Days                             []string
		Holds                            bool
		StartedAt, EndedAt               *time.Time
		NextStartsAt                     time.Time
	}
	Running, Stopped []struct {
		ID       string
		MemoryMb int
	}
}

func (m maintained) String() string {
	names := func(list []struct {
		ID       string
		MemoryMb int
	}) (out string) {
		for _, c := range list {
			out += " " + strings.TrimLeft(c.ID[len(c.ID)-4:], "0")
		}
		return out
	}
	held := "-"
	if m.Maintenance != nil {
		held = m.Maintenance.Since.Format("15:04") + " to ended"
		if m.Maintenance.Until != nil {
			held = m.Maintenance.Since.Format("15:04") + " to " + m.Maintenance.Until.Format("15:04")
		}
		held += " " + m.Maintenance.Containers
	}
	return held + ", running" + names(m.Running) + ", stopped" + names(m.Stopped)
}

func maintenancePath(node string) string { return "/nodes/api/nodes/" + node + "/maintenance" }

func maintain(t *testing.T, e *testkit.Env, node string, window map[string]any) (out maintained) {
	t.Helper()
	e.Must(t, testkit.Admin, "PUT", maintenancePath(node), window, &out)
	return out
}

func endMaintenance(t *testing.T, e *testkit.Env, node string) (out maintained) {
	t.Helper()
	e.Must(t, testkit.Admin, "DELETE", maintenancePath(node), nil, &out)
	return out
}

func isMaintained(t *testing.T, e *testkit.Env, node, want string) maintained {
	t.Helper()
	var out maintained
	e.Must(t, "qits:agent", "GET", maintenancePath(node), nil, &out)
	if out.String() != want {
		t.Errorf("%s, want %s", out, want)
	}
	return out
}

func tendWindows(t *testing.T, e *testkit.Env) {
	t.Helper()
	if err := e.Nodes.TendMaintenance(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// runs has a node report all its containers that are to run as running, and those that are to be stopped as stopped.
func (m *machine) runs(t *testing.T) {
	t.Helper()
	m.take(t)
	var list []container
	m.Must(t, testkit.Admin, "GET", containersPath+"?node="+m.name, nil, &list)
	m.containers = []any{}
	for _, c := range list {
		state := "running"
		if c.Wanted != "running" {
			state = "stopped"
		}
		m.containers = append(m.containers, reported(c.ID, c.Generation, state, limited(c.MemoryMb, 1)))
	}
	m.report(t)
}

// later is some time after now, at which the machines still call.
func later(t *testing.T, e *testkit.Env, by time.Duration, machines map[*machine]int) {
	t.Helper()
	e.Clock.Add(by)
	for m, mb := range machines {
		m.free(t, mb)
		m.report(t)
	}
}

type inMaintenance struct {
	noSpace
	Maintenance []struct {
		Node   struct{ ID, Target string }
		Until  *time.Time
		Reason *string
	}
}

func (r inMaintenance) String() string {
	needed := "-"
	if r.FreeMemoryNeededMb != nil {
		needed = fmt.Sprint(*r.FreeMemoryNeededMb)
	}
	out := r.Code + ", needs " + needed
	for _, m := range r.Maintenance {
		until := "ended"
		if m.Until != nil {
			until = m.Until.Format("15:04")
		}
		out += ", " + m.Node.Target + " until " + until
	}
	return out
}

func refusedNow(t *testing.T, e *testkit.Env, caller, method, path string, body any, want string) inMaintenance {
	t.Helper()
	status, _, raw := e.Call(t, caller, method, path, body)
	var p inMaintenance
	if err := json.Unmarshal(raw, &p); err != nil || status != 409 || p.String() != want {
		t.Errorf("%s %s: %d %s, want %s", method, path, status, raw, want)
	}
	return p
}

// Criterion 1 of nodes-19, and what a refusal says.
func TestANodeInMaintenanceGetsNothingNew(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha, beta := withDocker(t, e, 1, "alpha", 8000), withDocker(t, e, 2, "beta", 1000)
	both, node := map[*machine]int{alpha: 8000, beta: 1000}, testkit.ID(1)
	onAlpha := map[string]any{"node": "alpha"}
	for n, mb := range []int{2000, 1000, 500} {
		has(e, t, releases, cid(n+1), request(mb, onAlpha))
	}
	e.Must(t, testkit.Admin, "POST", containersPath+"/"+cid(2)+"/stop", nil, nil)
	alpha.runs(t)
	alpha.containers[2] = reported(cid(3), 1, "exited", nil)
	alpha.report(t)
	s := listen(t, e, e.URL, releases).ready()
	if !s.free(node, 6000)("") {
		t.Fatalf("%v", s.rows)
	}

	now := maintain(t, e, "alpha", map[string]any{"until": "2h", "reason": "kernel upgrade"})
	if now.String() != "08:00 to 10:00 keep, running 1, stopped" || !now.Holds || now.Window == nil || now.Window.SetBy == "" {
		t.Errorf("%s %+v", now, now)
	}
	s.until("the node takes nothing", func(string) bool { r := s.rows[node]; return r.FreeMemoryMb == nil && r.Maintenance != nil })

	path := func(n int) string { return containersPath + "/" + cid(n) }
	if c := put(t, e, cid(10), request(600, nil)); c.Node.Target != "beta" {
		t.Errorf("it is on %s", c.Node.Target)
	}
	p := refusedNow(t, e, releases, "PUT", path(11), request(3000, nil), "no-space, needs 3000, alpha until 10:00")
	if want := "no space available: 3000 MiB were asked for, and the most that a fitting node has free is 400 MiB. The node alpha is in maintenance until 10:00Z (kernel upgrade)"; p.Message != want || *p.Maintenance[0].Reason != "kernel upgrade" {
		t.Errorf("%q, want %q", p.Message, want)
	}
	refusedNow(t, e, releases, "PUT", path(11), request(9000, nil), "no-space, needs 9000") // which it never has
	onBeta := map[string]any{"node": "beta"}
	p = refusedNow(t, e, releases, "PUT", path(11), request(500, onBeta), "no-space, needs 500")
	if len(p.Maintenance) != 0 || strings.Contains(p.Message, "alpha") {
		t.Errorf("named beta refusal leaked alpha maintenance: message=%q maintenance=%+v", p.Message, p.Maintenance)
	}
	refusedNow(t, e, releases, "PUT", path(11), request(500, onAlpha), "no-space, needs 500, alpha until 10:00")
	refusedNow(t, e, releases, "PUT", path(11), request(500, map[string]any{"node": "alpha", "devices": []any{"/dev/kvm"}}), "node-unfit, needs -")
	refusedNow(t, e, releases, "POST", path(2)+"/start", nil, "no-space, needs 1000, alpha until 10:00")
	refusedNow(t, e, releases, "POST", path(3)+"/start", nil, "no-space, needs 500, alpha until 10:00")
	refusedNow(t, e, releases, "PUT", path(3), request(500, nil), "no-space, needs 500, alpha until 10:00")
	refusedNow(t, e, releases, "PUT", path(1), request(3000, nil), "no-space, needs 1000, alpha until 10:00")

	// A release that runs there can finish.
	memory(t, e, releases, cid(1), 5000)
	has(e, t, releases, cid(1), request(5000, map[string]any{"image": "alpine:4"}))
	refusedMemory(t, e, releases, "PUT", path(1)+"/memory", map[string]any{"memoryMb": 9000})

	// It ends by itself. The node says so, and takes all of it.
	later(t, e, 2*time.Hour, both)
	s.until("the node takes work again", s.free(node, 3000))
	if s.rows[node].Maintenance != nil {
		t.Errorf("%+v", s.rows[node])
	}
	e.Must(t, releases, "POST", path(2)+"/start", nil, nil)
	has(e, t, releases, cid(11), request(1500, onAlpha))
	isMaintained(t, e, "alpha", "-, running 1 2 11, stopped")
	tendWindows(t, e)
	if n := count(t, e, "maintenance_window"); n != 0 {
		t.Error("the window that has passed is still there")
	}
}

// Whoever can wait for nothing else still waits for the node: it is not told that no node fits.
func TestANodeThatIsAwayInItsMaintenance(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	maintain(t, e, "alpha", map[string]any{"startsAt": "10m", "until": "2h"})
	isMaintained(t, e, "alpha", "-, running, stopped")
	has(e, t, releases, cid(1), request(500, nil))
	e.Clock.Add(time.Hour) // it is switched off
	named := map[string]any{"node": "alpha"}
	refusedNow(t, e, releases, "PUT", containersPath+"/"+cid(2), request(6000, named), "no-space, needs 6000, alpha until 10:10")
	refusedNow(t, e, releases, "PUT", containersPath+"/"+cid(2), request(6000, nil), "no-space, needs 6000, alpha until 10:10")
	refusedNow(t, e, releases, "PUT", containersPath+"/"+cid(2), request(9000, nil), "no-space, needs 9000")
	endMaintenance(t, e, "alpha")
	refusedNow(t, e, releases, "PUT", containersPath+"/"+cid(2), request(6000, named), "node-unfit, needs -")
	later(t, e, 0, map[*machine]int{alpha: 8000})
	has(e, t, releases, cid(2), request(6000, named))
}

// Criterion 2 of nodes-19: those that the maintenance has stopped start again, and no others.
func TestAMaintenanceStopsAndStartsTheContainers(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	alpha, beta := withDocker(t, e, 1, "alpha", 8000), withDocker(t, e, 2, "beta", 8000)
	both, node := map[*machine]int{alpha: 8000, beta: 8000}, testkit.ID(1)
	onAlpha := map[string]any{"node": "alpha"}
	for n := 1; n <= 7; n++ {
		has(e, t, workspaces, cid(n), request(1000, onAlpha))
	}
	has(e, t, workspaces, cid(9), request(1000, map[string]any{"node": "beta"}))
	call := func(what string, n int) {
		t.Helper()
		e.Must(t, testkit.Admin, "POST", containersPath+"/"+cid(n)+"/"+what, nil, nil)
	}
	call("stop", 2)
	alpha.runs(t)
	beta.runs(t)
	alpha.containers[2] = reported(cid(3), 1, "exited", nil)
	alpha.report(t)

	isMaintained(t, e, "alpha", "-, running 1 4 5 6 7, stopped") // which a person sees before
	now := maintain(t, e, "alpha", map[string]any{"containers": "stop"})
	if now.String() != "08:00 to ended stop, running, stopped 1 4 5 6 7" {
		t.Fatal(now)
	}
	refusedNow(t, e, workspaces, "PUT", containersPath+"/"+cid(20), request(8000, nil), "no-space, needs 8000, alpha until ended")
	var list []struct {
		ID                   string
		Wanted               string
		StoppedByMaintenance bool
	}
	e.Must(t, testkit.Admin, "GET", containersPath, nil, &list)
	for _, c := range list {
		if by := slices.Contains([]string{cid(1), cid(4), cid(5), cid(6), cid(7)}, c.ID); c.StoppedByMaintenance != by || by && c.Wanted != "stopped" {
			t.Errorf("%+v", c)
		}
	}
	// A person stops one, gives one up, and has less memory for another. One had ended before it heard of the stop.
	call("stop", 4)
	givenUp(t, e, testkit.Admin, cid(5))
	memory(t, e, testkit.Admin, cid(6), 500)
	alpha.runs(t)
	alpha.containers[2] = reported(cid(3), 1, "exited", nil)
	alpha.containers[6] = reported(cid(7), 1, "exited", map[string]any{"exitCode": 0})
	alpha.report(t)
	isMaintained(t, e, "alpha", "08:00 to ended stop, running, stopped 1 6")
	alpha.containers[6] = reported(cid(7), 1, "stopped", map[string]any{"exitCode": 0}) // which its agent says once it has heard
	// One is removed from the machine by hand, as with docker container prune.
	alpha.containers[0] = reported(cid(1), 1, "gone", nil)
	alpha.report(t)
	refusedNow(t, e, workspaces, "POST", containersPath+"/"+cid(1)+"/start", nil, "no-space, needs 1, alpha until ended")
	isMaintained(t, e, "alpha", "08:00 to ended stop, running, stopped 1 6")

	// It is made longer, and shorter, and that changes nothing for them. Its start stays.
	later(t, e, time.Hour, both)
	if now = maintain(t, e, "alpha", map[string]any{"containers": "stop", "until": "3h"}); now.String() != "08:00 to 12:00 stop, running, stopped 1 6" {
		t.Error(now)
	}
	if now = maintain(t, e, "alpha", map[string]any{"until": "1h"}); now.String() != "08:00 to 10:00 keep, running, stopped 1 6" {
		t.Error(now)
	}
	tendWindows(t, e)
	if c := view(t, e, cid(1)); c.Generation != 1 || c.Wanted != "stopped" {
		t.Errorf("%+v", c)
	}

	// It is ended early.
	s := listen(t, e, e.URL, workspaces).ready()
	if now = endMaintenance(t, e, "alpha"); now.String() != "-, running 1 6, stopped" {
		t.Error(now)
	}
	s.until("the node takes work again", s.free(node, 6500))
	for n, want := range map[int]string{1: "running 2", 2: "stopped 1", 3: "running 1", 4: "stopped 1", 6: "running 2", 7: "stopped 1", 9: "running 1"} {
		if c := view(t, e, cid(n)); fmt.Sprintf("%s %d", c.Wanted, c.Generation) != want {
			t.Errorf("%d: %s %d, want %s", n, c.Wanted, c.Generation, want)
		}
	}
	if n := count(t, e, "maintenance_stop"); n != 0 {
		t.Errorf("%d stops are left", n)
	}
	endMaintenance(t, e, "alpha")
	tendWindows(t, e)
	if c := view(t, e, cid(1)); c.Generation != 2 {
		t.Errorf("it was started twice: %+v", c)
	}
}

// Nobody gets the memory of those that start again, also not between the end of the window and their start.
func TestTheMemoryOfWhatAMaintenanceHasStoppedIsKept(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	has(e, t, workspaces, cid(1), request(6000, nil))
	alpha.runs(t)
	maintain(t, e, "alpha", map[string]any{"containers": "stop", "until": "1h"})
	alpha.runs(t)
	refusedNow(t, e, releases, "PUT", containersPath+"/"+cid(2), request(3000, nil), "no-space, needs 3000, alpha until 09:00")
	later(t, e, time.Hour, map[*machine]int{alpha: 8000})
	refusedNow(t, e, releases, "PUT", containersPath+"/"+cid(2), request(3000, nil), "no-space, needs 3000")
	tendWindows(t, e)
	if c := view(t, e, cid(1)); c.Wanted != "running" || c.Generation != 2 {
		t.Errorf("%+v", c)
	}
}

// Two windows that overlap are one maintenance: what one of them has stopped starts when both have ended.
func TestTwoWindowsThatOverlap(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	node := map[*machine]int{alpha: 8000}
	has(e, t, workspaces, cid(1), request(1000, nil))
	alpha.runs(t)
	add := func(start, end, containers string) (out struct{ ID string }) {
		t.Helper()
		e.Must(t, testkit.Admin, "POST", maintenancePath("alpha")+"/schedules", map[string]any{"start": start, "end": end, "zone": "UTC", "containers": containers}, &out)
		return out
	}
	add("09:00", "11:00", "keep")
	add("10:00", "10:30", "stop")
	late := add("11:00", "12:00", "keep")
	is := func(by time.Duration, want string) {
		t.Helper()
		later(t, e, by, node)
		tendWindows(t, e)
		isMaintained(t, e, "alpha", want)
		alpha.runs(t)
	}
	is(time.Hour, "09:00 to 12:00 keep, running 1, stopped")
	is(time.Hour, "09:00 to 12:00 stop, running, stopped 1")
	is(45*time.Minute, "09:00 to 12:00 keep, running, stopped 1")
	is(30*time.Minute, "11:00 to 12:00 keep, running, stopped 1")
	e.Must(t, testkit.Admin, "DELETE", maintenancePath("alpha")+"/schedules/"+late.ID, nil, nil)
	isMaintained(t, e, "alpha", "-, running 1, stopped")
	if c := view(t, e, cid(1)); c.Generation != 2 {
		t.Errorf("%+v", c)
	}
}

// Criterion 3 of nodes-19: nobody calls, and the window starts and ends, week after week.
func TestARecurringWindowStartsAndEndsByItself(t *testing.T) {
	e := testkit.Start(t) // Monday 08:00 UTC, 09:00 in Berlin
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	node := map[*machine]int{alpha: 8000}
	has(e, t, workspaces, cid(1), request(1000, nil))
	alpha.runs(t)
	var added struct {
		ID, Start, End, Zone, Containers string
		Days                             []string
		NextStartsAt                     time.Time
	}
	e.Must(t, testkit.Admin, "POST", maintenancePath("alpha")+"/schedules",
		map[string]any{"days": []any{"tue", "MONDAY"}, "start": "22:00", "end": "6:00", "zone": "Europe/Berlin", "containers": "stop", "reason": "backups"}, &added)
	if fmt.Sprint(added.Days)+" "+added.Start+" "+added.End != "[monday tuesday] 22:00 06:00" || !added.NextStartsAt.Equal(time.Date(2026, 1, 5, 21, 0, 0, 0, time.UTC)) {
		t.Errorf("%+v", added)
	}
	loop := func() { go e.Nodes.KeepMaintenance(t.Context(), 20*time.Millisecond) }
	loop()
	until := func(want string) {
		t.Helper()
		for range 300 {
			var now maintained
			e.Must(t, "qits:agent", "GET", maintenancePath("alpha"), nil, &now)
			if now.String() == want {
				alpha.runs(t)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		isMaintained(t, e, "alpha", want)
		t.FailNow()
	}
	until("-, running 1, stopped")
	generation := int64(1)
	for _, by := range []time.Duration{13 * time.Hour, 16 * time.Hour} { // Monday 21:00, Tuesday 21:00
		later(t, e, by, node)
		until("21:00 to 05:00 stop, running, stopped 1")
		noRoom(t, e, releases, cid(2), request(500, nil), "is in maintenance until 2026-01-0", "05:00Z (backups)")
		later(t, e, 8*time.Hour, node)
		until("-, running 1, stopped")
		generation++
		if c := view(t, e, cid(1)); c.Generation != generation {
			t.Errorf("%d, want %d", c.Generation, generation)
		}
	}
	later(t, e, 16*time.Hour, node) // Wednesday 21:00
	if now := isMaintained(t, e, "alpha", "-, running 1, stopped"); now.Schedules[0].Holds || !now.NextStartsAt.Equal(time.Date(2026, 1, 12, 21, 0, 0, 0, time.UTC)) {
		t.Errorf("%+v", now)
	}
}

// endOnce ends a recurring window for this time.
func endOnce(t *testing.T, e *testkit.Env, node, schedule string) (out maintained) {
	t.Helper()
	e.Must(t, testkit.Admin, "DELETE", maintenancePath(node)+"/schedules/"+schedule+"/occurrence", nil, &out)
	return out
}

func recurs(t *testing.T, e *testkit.Env, node, start, end string) string {
	t.Helper()
	var added struct{ ID string }
	e.Must(t, testkit.Admin, "POST", maintenancePath(node)+"/schedules", map[string]any{"start": start, "end": end, "zone": "UTC", "containers": "stop", "reason": "backups"}, &added)
	return added.ID
}

func TestARecurringWindowIsEndedForThisTime(t *testing.T) {
	e := testkit.Start(t) // Monday 08:00 UTC
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	node := map[*machine]int{alpha: 8000}
	has(e, t, workspaces, cid(1), request(1000, nil))
	alpha.runs(t)
	id := recurs(t, e, "alpha", "10:00", "14:00")
	once := maintenancePath("alpha") + "/schedules/" + id + "/occurrence"
	e.Refused(t, 409, "not-holding", testkit.Admin, "DELETE", once, nil)

	later(t, e, 3*time.Hour, node) // 11:00
	tendWindows(t, e)
	alpha.runs(t)
	isMaintained(t, e, "alpha", "10:00 to 14:00 stop, running, stopped 1")
	e.Clock.Add(1234567891 * time.Nanosecond) // the database keeps microseconds
	ended := e.Clock.Now()
	generation := view(t, e, cid(1)).Generation
	now := endOnce(t, e, "alpha", id)
	s := now.Schedules[0]
	if now.String() != "-, running 1, stopped" || now.Holds || s.Holds || s.EndedAt == nil || ended.Sub(*s.EndedAt).Abs() > time.Microsecond || s.NextStartsAt.Format(time.RFC3339) != "2026-01-06T10:00:00Z" {
		t.Errorf("%s %+v", now, s)
	}
	if c := view(t, e, cid(1)); c.Generation != generation+1 || c.Wanted != "running" {
		t.Errorf("%+v", c)
	}
	alpha.runs(t)
	has(e, t, workspaces, cid(2), request(500, nil)) // the node takes new ones again
	alpha.runs(t)

	// Again, and later in the hours of the window.
	for range 2 {
		later(t, e, time.Hour, node)
		tendWindows(t, e)
		revision := workload(t, e)
		again := endOnce(t, e, "alpha", id)
		if again.String() != "-, running 1 2, stopped" || !again.Schedules[0].EndedAt.Equal(*s.EndedAt) || workload(t, e) != revision {
			t.Errorf("%s %+v", again, again.Schedules[0])
		}
	}
	later(t, e, time.Hour, node) // 14:00
	e.Refused(t, 409, "not-holding", testkit.Admin, "DELETE", once, nil)
	if now := isMaintained(t, e, "alpha", "-, running 1 2, stopped"); now.Schedules[0].EndedAt != nil {
		t.Errorf("%+v", now.Schedules[0])
	}

	later(t, e, 20*time.Hour, node) // Tuesday 10:00, as planned
	tendWindows(t, e)
	if now := isMaintained(t, e, "alpha", "10:00 to 14:00 stop, running, stopped 1 2"); !now.Schedules[0].Holds || now.Schedules[0].EndedAt != nil {
		t.Errorf("%+v", now.Schedules[0])
	}
	alpha.runs(t)
	later(t, e, 4*time.Hour, node)
	tendWindows(t, e)
	isMaintained(t, e, "alpha", "-, running 1 2, stopped")
}

// Somebody ends what they see just before midnight, and the call comes just after it.
func TestTheNextOccurrenceIsNotEndedInTheStead(t *testing.T) {
	e := testkit.Start(t) // Monday 08:00 UTC
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	node := map[*machine]int{alpha: 8000}
	has(e, t, workspaces, cid(1), request(1000, nil))
	alpha.runs(t)
	id := recurs(t, e, "alpha", "00:00", "00:00")
	once := maintenancePath("alpha") + "/schedules/" + id + "/occurrence"
	started := func() string {
		var now maintained
		e.Must(t, "qits:agent", "GET", maintenancePath("alpha"), nil, &now)
		if now.Schedules[0].StartedAt == nil {
			return ""
		}
		return now.Schedules[0].StartedAt.Format(time.RFC3339)
	}
	later(t, e, 16*time.Hour-time.Second, node) // 23:59:59
	seen := started()
	if seen != "2026-01-05T00:00:00Z" {
		t.Fatalf("it started at %q", seen)
	}
	later(t, e, 2*time.Second, node) // 00:00:01
	e.Refused(t, 409, "other-occurrence", testkit.Admin, "DELETE", once+"?startedAt="+seen, nil)
	var now maintained
	e.Must(t, "qits:agent", "GET", maintenancePath("alpha"), nil, &now)
	if s := now.Schedules[0]; !now.Holds || !s.Holds || s.EndedAt != nil || len(now.Stopped) != 1 {
		t.Fatalf("%s %+v", now, s)
	}
	e.Refused(t, 400, "invalid-request", testkit.Admin, "DELETE", once+"?startedAt=today", nil)

	seen = started()
	for range 2 { // the second one changes nothing
		e.Must(t, testkit.Admin, "DELETE", once+"?startedAt="+seen, nil, &now)
		if s := now.Schedules[0]; now.Holds || s.EndedAt == nil || s.StartedAt.Format(time.RFC3339) != seen || seen != "2026-01-06T00:00:00Z" {
			t.Errorf("%s %+v", now, s)
		}
	}
	e.Refused(t, 409, "other-occurrence", testkit.Admin, "DELETE", once+"?startedAt=2026-01-05T00:00:00Z", nil) // also when that one was ended
	hour := recurs(t, e, "alpha", "03:00", "04:00")
	e.Refused(t, 409, "not-holding", testkit.Admin, "DELETE", maintenancePath("alpha")+"/schedules/"+hour+"/occurrence?startedAt=2026-01-05T03:00:00Z", nil)
}

func TestAnotherWindowHoldsWhenOneIsEndedForThisTime(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	node := map[*machine]int{alpha: 8000}
	has(e, t, workspaces, cid(1), request(1000, nil))
	alpha.runs(t)
	first, second := recurs(t, e, "alpha", "08:00", "12:00"), recurs(t, e, "alpha", "08:00", "10:00")
	alpha.runs(t)
	if now := endOnce(t, e, "alpha", first); now.String() != "08:00 to 10:00 stop, running, stopped 1" {
		t.Errorf("%s", now)
	}
	later(t, e, 2*time.Hour, node)
	tendWindows(t, e)
	isMaintained(t, e, "alpha", "-, running 1, stopped")
	e.Refused(t, 409, "not-holding", testkit.Admin, "DELETE", maintenancePath("alpha")+"/schedules/"+second+"/occurrence", nil)
}

// The service was down when a window started or ended, or all through it.
func TestAWindowWhileTheServiceIsDown(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	node := map[*machine]int{alpha: 8000}
	has(e, t, workspaces, cid(1), request(1000, nil))
	alpha.runs(t)
	maintain(t, e, "alpha", map[string]any{"startsAt": "1h", "until": "2h", "containers": "stop"})
	later(t, e, 90*time.Minute, node)
	tendWindows(t, e) // it is back in the middle of it
	isMaintained(t, e, "alpha", "09:00 to 11:00 stop, running, stopped 1")
	alpha.runs(t)
	later(t, e, 10*time.Hour, node)
	tendWindows(t, e) // and long after it
	isMaintained(t, e, "alpha", "-, running 1, stopped")
	alpha.runs(t)
	maintain(t, e, "alpha", map[string]any{"startsAt": "1h", "until": "1h", "containers": "stop"})
	later(t, e, 5*time.Hour, node)
	tendWindows(t, e)
	if c := view(t, e, cid(1)); c.Generation != 2 {
		t.Errorf("a window that nobody has seen has started it again: %+v", c)
	}
	if n := count(t, e, "maintenance_window"); n != 0 {
		t.Error("the window is still there")
	}
}

// The node was away all through a window that stops: it never heard of that, so nothing is made anew there. What had ended there is not started.
func TestANodeThatNeverHeardOfItsMaintenance(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	node := map[*machine]int{alpha: 8000}
	for n := 1; n <= 3; n++ {
		has(e, t, workspaces, cid(n), request(1000, nil))
	}
	alpha.runs(t)
	e.Clock.Add(10 * time.Minute) // away
	maintain(t, e, "alpha", map[string]any{"containers": "stop", "until": "1h"})
	isMaintained(t, e, "alpha", "08:10 to 09:10 stop, running, stopped 1 2 3")
	alpha.containers[1] = reported(cid(2), 1, "exited", map[string]any{"exitCode": 0})
	later(t, e, 30*time.Minute, node) // its report comes before it has read the list
	isMaintained(t, e, "alpha", "08:10 to 09:10 stop, running, stopped 1 3")
	e.Clock.Add(time.Hour)
	tendWindows(t, e)
	for n, want := range map[int]string{1: "running 1", 2: "stopped 1", 3: "running 1"} {
		if c := view(t, e, cid(n)); fmt.Sprintf("%s %d", c.Wanted, c.Generation) != want {
			t.Errorf("%d: %s %d, want %s", n, c.Wanted, c.Generation, want)
		}
	}
	list := alpha.take(t)
	for _, c := range list.Containers {
		if c.ID != cid(2) && (c.Wanted != "running" || c.Generation != 1) {
			t.Errorf("%+v", c)
		}
	}
	isMaintained(t, e, "alpha", "-, running 1 3, stopped")
}

// A node that is removed in its maintenance starts nothing, and says why: there is nothing to wait for.
func TestANodeThatIsRemovedInItsMaintenance(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	has(e, t, workspaces, cid(1), request(1000, nil))
	alpha.runs(t)
	maintain(t, e, "alpha", map[string]any{"containers": "stop"})
	refusedNow(t, e, workspaces, "PUT", containersPath+"/"+cid(2), request(9000, map[string]any{"node": "alpha"}), "no-space, needs 9000") // which it never has
	e.Must(t, testkit.Admin, "DELETE", "/nodes/api/nodes/alpha", nil, nil)
	refusedNow(t, e, workspaces, "POST", containersPath+"/"+cid(1)+"/start", nil, "node-unfit, needs -")
	isMaintained(t, e, "alpha", "08:00 to ended stop, running, stopped 1")
}

// Two tasks of the service, whose clocks need not agree to the second: each container is stopped once and started once, and each is told once.
func TestTwoTasksTendAMaintenance(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha")
	alpha := withDocker(t, e, 1, "alpha", 8000)
	node := map[*machine]int{alpha: 8000}
	for n := 1; n <= 3; n++ {
		has(e, t, workspaces, cid(n), request(1000, nil))
	}
	alpha.runs(t)
	other, behind := another(e), another(e)
	behind.Now = func() time.Time { return e.Nodes.Now().Add(-2 * time.Second) }
	together := func() {
		t.Helper()
		var all sync.WaitGroup
		for range 5 {
			all.Go(func() {
				if err := e.Nodes.TendMaintenance(t.Context()); err != nil {
					t.Error(err)
				}
			})
			all.Go(func() {
				if err := other.TendMaintenance(t.Context()); err != nil {
					t.Error(err)
				}
			})
			all.Go(func() {
				if err := behind.TendMaintenance(t.Context()); err != nil {
					t.Error(err)
				}
			})
		}
		all.Wait()
	}
	maintain(t, e, "alpha", map[string]any{"startsAt": "1h", "until": "1h", "containers": "stop"})
	later(t, e, time.Hour, node)
	together()
	isMaintained(t, e, "alpha", "09:00 to 10:00 stop, running, stopped 1 2 3")
	alpha.runs(t)
	later(t, e, time.Hour, node)
	together()
	isMaintained(t, e, "alpha", "-, running 1 2 3, stopped")
	for n := 1; n <= 3; n++ {
		if c := view(t, e, cid(n)); c.Generation != 2 {
			t.Errorf("%d has generation %d", n, c.Generation)
		}
	}
}

// Whose turn it is on a node keeps it over the maintenance, and holds up nobody elsewhere (nodes-65).
func TestATurnOutlastsAMaintenance(t *testing.T) {
	e, alpha := alphaOf(t, 50, 50)
	node := map[*machine]int{alpha: 10000}
	has(e, t, workspaces, cid(1), job(9000))
	alpha.runs(t)
	noRoom(t, e, releases, cid(2), job(3000))
	turns := func(want int) {
		t.Helper()
		if n := count(t, e, "memory_turn"); n != want {
			t.Errorf("%d turns, want %d", n, want)
		}
	}
	turns(1)
	maintain(t, e, "alpha", map[string]any{"until": "9m"})
	refusedNow(t, e, workspaces, "PUT", containersPath+"/"+cid(3), job(500), "no-space, needs 500, alpha until 08:09")
	turns(1) // nobody gets one by asking now
	// By these two qits-release leaves a node out.
	var rows []allotment
	e.Must(t, "qits:agent", "GET", "/nodes/api/allotments?node=alpha", nil, &rows)
	for _, row := range rows {
		if row.NewJobMb != nil || row.NewPermanentMb != nil {
			t.Errorf("a new container could get memory during the maintenance: %s", row)
		}
	}
	if len(rows) != 2 {
		t.Errorf("%v", rows)
	}
	for range 5 {
		later(t, e, 2*time.Minute, node)
		if e.Nodes.Now().Minute() < 9 {
			refusedNow(t, e, releases, "PUT", containersPath+"/"+cid(2), job(3000), "no-space, needs 3000, alpha until 08:09")
		}
	}
	// It has ended, and it is still the turn of the releases: the workspaces have more than their part.
	noRoom(t, e, workspaces, cid(3), job(500), "it is the turn of "+releases)
	// Whoever gets memory elsewhere waits for the node no more.
	noRoom(t, e, releases, cid(2), job(3000))
	maintain(t, e, "alpha", map[string]any{"until": "5m"})
	e.Sync(t, "alpha", "beta")
	beta := withDocker(t, e, 2, "beta", 8000)
	allot(t, e, "beta", releases, 100)
	switched(t, e, "beta", "on")
	has(e, t, releases, cid(2), job(3000))
	turns(0)
	beta.report(t)
}

// Criterion 4 of nodes-19: the windows of each node, whether one holds, who may read and set them, and what is refused.
func TestTheWindowsOfANode(t *testing.T) {
	e := testkit.Start(t)
	e.Sync(t, "alpha", "beta")
	path := maintenancePath("alpha")
	window, schedule := map[string]any{"startsAt": "2026-01-06T10:00:00Z", "until": "2h", "reason": " disk\nswap "}, map[string]any{"start": "22:00", "end": "06:00", "zone": "Europe/Berlin"}
	for _, role := range []string{"qits:desk", "qits:agent"} {
		for method, at := range map[string]string{"PUT": path, "DELETE": path, "POST": path + "/schedules"} {
			if status, _, _ := e.Call(t, role, method, at, window); status != 403 {
				t.Errorf("%s of %s: %d", method, role, status)
			}
		}
		if status, _, _ := e.Call(t, role, "DELETE", path+"/schedules/"+cid(1)+"/occurrence", nil); status != 403 {
			t.Errorf("the end for this time by %s: %d", role, status)
		}
		e.Must(t, role, "GET", path, nil, nil)
		e.Must(t, role, "GET", path+"/schedules", nil, nil)
	}
	for _, role := range []string{"qits:admin", "qits:admin-agent", "qits:desk-admin", "qits:system"} {
		e.Must(t, role, "PUT", path, window, nil)
		e.Must(t, role, "DELETE", path, nil, nil)
		e.Must(t, role, "PUT", path, window, nil)
		var added struct{ ID string }
		e.Must(t, role, "POST", path+"/schedules", schedule, &added)
		e.Refused(t, 409, "not-holding", role, "DELETE", path+"/schedules/"+added.ID+"/occurrence", nil)
		e.Must(t, role, "DELETE", path+"/schedules/"+added.ID, nil, nil)
		e.Refused(t, 404, "unknown-schedule", role, "DELETE", path+"/schedules/"+added.ID, nil)
		e.Refused(t, 404, "unknown-schedule", role, "DELETE", path+"/schedules/"+added.ID+"/occurrence", nil)
		e.Refused(t, 404, "unknown-schedule", role, "DELETE", path+"/schedules/x/occurrence", nil)
	}
	e.Must(t, testkit.Admin, "POST", path+"/schedules", schedule, nil)
	now := isMaintained(t, e, "alpha", "-, running, stopped")
	if now.Window == nil || now.Window.Holds || now.Window.Until.Format(time.RFC3339) != "2026-01-06T12:00:00Z" || len(now.Schedules) != 1 || len(now.Schedules[0].Days) != 7 ||
		now.NextStartsAt.Format(time.RFC3339) != "2026-01-05T21:00:00Z" {
		t.Errorf("%+v", now)
	}
	nodes := func(want string) {
		t.Helper()
		var list []struct {
			Target      string
			Maintenance *struct {
				Until  *time.Time
				Reason *string
			}
		}
		e.Must(t, "qits:agent", "GET", "/nodes/api/nodes", nil, &list)
		got := ""
		for _, n := range list {
			got += n.Target + " "
			if n.Maintenance != nil {
				got += "until " + n.Maintenance.Until.Format("15:04") + " "
				if n.Maintenance.Reason != nil {
					got += *n.Maintenance.Reason + " "
				}
			}
		}
		if got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	nodes("alpha beta ")
	e.Clock.Set(time.Date(2026, 1, 6, 11, 0, 0, 0, time.UTC))
	nodes("alpha until 12:00 disk swap beta ")
	e.Clock.Set(time.Date(2026, 1, 6, 23, 0, 0, 0, time.UTC))
	nodes("alpha until 05:00 beta ")

	for what, body := range map[string]map[string]any{
		"passed":         {"until": "2026-01-06T22:00:00Z"},
		"before it":      {"startsAt": "2h", "until": "2026-01-07T00:30:00Z"},
		"no time":        {"until": "tomorrow"},
		"no start":       {"startsAt": "later"},
		"no such choice": {"containers": "kill"},
		"far away":       {"until": "9999-12-31T23:59:59-10:00"},
		"far ahead":      {"startsAt": "4000d"},
		"long ago":       {"startsAt": "0001-01-01T00:00:00Z"},
		"too many words": {"reason": strings.Repeat("x", 1025)},
	} {
		t.Run(what, func(t *testing.T) { e.Refused(t, 400, "invalid-request", testkit.Admin, "PUT", path, body) })
	}
	for what, change := range map[string]map[string]any{
		"a day": {"days": []any{"funday"}}, "days": {"days": "MON"}, "start": {"start": "25:00"}, "end": {"end": ""}, "zone": {"zone": "Mars/Olympus"}, "no zone": {"zone": ""},
	} {
		t.Run(what, func(t *testing.T) {
			body := map[string]any{"start": "22:00", "end": "06:00", "zone": "UTC"}
			for k, v := range change {
				body[k] = v
			}
			e.Refused(t, 400, "invalid-request", testkit.Admin, "POST", path+"/schedules", body)
		})
	}
	for range 31 {
		e.Must(t, testkit.Admin, "POST", path+"/schedules", schedule, nil)
	}
	e.Refused(t, 400, "invalid-request", testkit.Admin, "POST", path+"/schedules", schedule)
	e.Refused(t, 404, "unknown-node", testkit.Admin, "PUT", maintenancePath("gamma"), window)
	e.Refused(t, 404, "unknown-node", "qits:agent", "GET", maintenancePath("gamma"), nil)
	endMaintenance(t, e, "beta") // which has none
}
