package server_test

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// ownFleet is fleet with agents that update themselves.
func ownFleet(t *testing.T) *machines {
	t.Helper()
	m := fleet(t)
	m.Nodes.OwnUpdates = true
	for _, name := range []string{"platform", "laptop", "nas"} {
		m.says(m.own(name), "current", "")
	}
	return m
}

func (m *machines) question(name string, proven bool) (out update) {
	m.t.Helper()
	body := map[string]any{"platform": "linux-amd64", "installed": m.installed[name], "proven": proven, "failed": m.failed[name]}
	if !proven {
		body["failed"] = nil
	} else if w := m.waiting[name]; w != nil {
		body["waiting"] = w
	}
	m.Must(m.t, "", "POST", "/nodes/api/agent/update", body, &out, m.Agent(m.t, testkit.ID(idOf[name]), name)...)
	return out
}

// own is a question of the agent's own updater, and check one in the middle of an update.
func (m *machines) own(name string) update   { m.t.Helper(); return m.question(name, true) }
func (m *machines) check(name string) update { m.t.Helper(); return m.question(name, false) }

func (m *machines) says(u update, state, reason string) update {
	m.t.Helper()
	why := ""
	if u.Reason != nil {
		why = *u.Reason
	}
	if u.State != state || !strings.Contains(why, reason) {
		m.t.Fatalf("%s %q, want %s %q", u.State, why, state, reason)
	}
	return u
}

func (m *machines) ownUpdate(name string) {
	m.t.Helper()
	m.says(m.own(name), "install", "")
	m.installed[name] = testkit.Build(next)
	m.reports(name, next)
	m.says(m.own(name), "current", "")
}

func (m *machines) fails(name string, u update, reason string) {
	m.t.Helper()
	m.failed[name] = map[string]any{"offeredAt": u.OfferedAt, "reason": reason}
	m.own(name)
}

func TestTheAgentsUpdateThemselves(t *testing.T) {
	m := ownFleet(t)
	m.Store.Release(next)
	m.says(m.own("platform"), "wait", "turn of laptop")
	m.wants("laptop", "wait", "updates itself")
	u := m.says(m.own("laptop"), "install", "")
	p, _ := m.Store.Get("linux-amd64")
	if *u.Version != next || *u.Build != testkit.Build(next) || *u.Sha256 != p.SHA256 || u.OfferedAt == nil {
		t.Errorf("%+v", u)
	}
	if again := m.own("laptop"); !again.OfferedAt.Equal(*u.OfferedAt) { // the answer was lost
		t.Error("the same offer has another name")
	}
	m.wants("laptop", "wait", "updates itself")

	// The new program runs, reports and asks, and is not proven yet: the next node waits on, whatever the runner sees.
	m.installed["laptop"] = testkit.Build(next)
	m.reports("laptop", next)
	m.says(m.check("laptop"), "wait", "not proven itself")
	m.wants("laptop", "current", "")
	m.says(m.own("nas"), "wait", "laptop was told")
	m.shows("running: nas waiting, laptop installing, platform waiting")
	if r := m.rollout(); r.StoppedBy != nil {
		t.Errorf("%+v", r.StoppedBy)
	}
	m.says(m.own("laptop"), "current", "")
	m.shows("running: nas waiting, platform waiting, laptop current")

	// The next one goes back after such a question, and stops all.
	u = m.says(m.own("nas"), "install", "")
	m.installed["nas"] = testkit.Build(next)
	m.reports("nas", next)
	m.check("nas")
	m.installed["nas"] = testkit.Build(before)
	m.reports("nas", before)
	m.fails("nas", u, "it could not ask for its next update; the old one was put back, and works")
	m.says(m.own("platform"), "wait", "nas was told")
	m.wants("platform", "wait", "updates itself")
	r := m.rollout()
	if r.State != "stopped" || r.StoppedBy.Node.Target != "nas" || !strings.Contains(r.StoppedBy.Reason, "could not ask") || r.StoppedBy.Installed != testkit.Build(before) {
		t.Fatalf("%s %+v", r.states(), r.StoppedBy)
	}
	m.Clock.Add(48 * time.Hour)
	if again := m.own("nas"); again.OfferedAt == nil || !again.OfferedAt.Equal(*u.OfferedAt) {
		t.Errorf("it is offered again without an admin: %+v", again)
	}
	m.ask("platform")
	m.says(m.own("platform"), "wait", "nas was told")

	// Skipped, and in the end it comes by itself.
	m.reports("nas", before)
	m.reports("platform", before)
	m.skip()
	m.ownUpdate("platform")
	delete(m.failed, "nas")
	m.ownUpdate("nas")
	m.shows("current: laptop current, nas current, platform current")
}

func TestTheRunnersGoOnWhileTheyUpdate(t *testing.T) {
	m := fleet(t)
	m.Store.Release(next)
	for _, name := range []string{"laptop", "nas", "platform"} {
		m.says(m.own(name), "wait", "the runner of qits-system")
		m.says(m.check(name), "wait", "the runner of qits-system")
	}
	m.shows("running: laptop waiting, nas waiting, platform waiting")
	m.updates("laptop")
	m.says(m.own("laptop"), "wait", "the runner of qits-system")
	m.updates("nas")
	m.updates("platform")

	// A computer without a runner, whose updater asks: the list is as if it had not.
	m.Sync(t, "platform", "laptop", "nas", "box")
	idOf["box"] = 4
	defer delete(idOf, "box")
	m.Join(t, "box", "box")
	m.installed["box"] = testkit.Build(before)
	m.says(m.own("box"), "wait", "the runner of qits-system")
	if r := m.rollout(); r.Nodes[0].Node.Target != "box" || r.Nodes[0].AskedAt != nil || r.State != "current" {
		t.Errorf("%s", r.states())
	}
}

// The switch is taken back. A node that has only its own updater gets nothing now, and the others wait for it no longer than for any without a runner.
func TestANodeWithoutARunnerHoldsUpNoRunner(t *testing.T) {
	m := ownFleet(t)
	m.Sync(t, "platform", "laptop", "nas", "box")
	idOf["box"] = 4
	defer delete(idOf, "box")
	m.Join(t, "box", "box")
	m.installed["box"] = testkit.Build(before)
	m.reports("box", before)
	m.says(m.own("box"), "current", "")
	m.Nodes.OwnUpdates = false
	for _, name := range []string{"laptop", "nas", "platform"} {
		m.ask(name)
	}
	m.Store.Release(next)
	m.updates("laptop")
	m.updates("nas")
	for range 4 {
		m.reports("box", before)
		m.says(m.own("box"), "wait", "the runner of qits-system")
		m.wants("platform", "wait", "runner of box has not asked")
		m.Clock.Add(4 * time.Minute)
	}
	m.reports("box", before)
	m.own("box")
	m.wants("platform", "install", "")
}

// The setting changes in the middle of an update, in both directions.
func TestTheOffersChangeHandsBetweenTwoUpdates(t *testing.T) {
	m := fleet(t)
	m.Store.Release(next)
	m.wants("laptop", "install", "")
	m.Nodes.OwnUpdates = true
	m.says(m.own("laptop"), "wait", "the runner of qits-system") // its runner may be at it
	m.installed["laptop"] = testkit.Build(next)
	if u := m.wants("laptop", "current", ""); u.Confirmed {
		t.Error("the runner does not wait for the report any more")
	}
	m.says(m.own("laptop"), "wait", "the runner of qits-system") // and may put the old one back
	m.says(m.own("nas"), "wait", "laptop was told")
	m.reports("laptop", next)
	m.says(m.own("laptop"), "wait", "the runner of qits-system") // which has not heard of the report
	if u := m.wants("laptop", "current", ""); !u.Confirmed {
		t.Error("the runner waits for something")
	}
	m.says(m.own("laptop"), "current", "")

	// A runner that asks is at no update, and the other one gets the offer.
	m.Nodes.OwnUpdates = false
	m.says(m.own("nas"), "wait", "the runner of qits-system")
	m.wants("nas", "install", "")
	m.Nodes.OwnUpdates = true
	m.says(m.own("nas"), "wait", "the runner of qits-system")
	m.wants("nas", "wait", "updates itself")
	u := m.says(m.own("nas"), "install", "")

	// And back.
	m.Nodes.OwnUpdates = false
	m.wants("nas", "wait", "updates itself")
	m.check("nas")
	m.wants("nas", "wait", "updates itself")
	m.says(m.own("nas"), "wait", "the runner of qits-system")
	m.wants("nas", "install", "")

	// A failure stops the nodes, whoever comes after it.
	m.Nodes.OwnUpdates = true
	m.ask("nas")
	u = m.says(m.own("nas"), "install", "")
	m.fails("nas", u, "it ended by itself")
	m.Nodes.OwnUpdates = false
	m.says(m.own("nas"), "wait", "the runner of qits-system")
	delete(m.failed, "nas")
	for range 3 {
		m.wants("nas", "wait", "has not worked")
		m.wants("platform", "wait", "nas was told")
		m.Clock.Add(5 * time.Minute)
	}
	if r := m.rollout(); r.StoppedBy == nil || r.StoppedBy.Reason != "it ended by itself" {
		t.Errorf("%s", r.states())
	}
	m.Must(t, admin, "POST", "/nodes/api/agent-rollout/retry", nil, nil)
	m.reports("nas", before)
	m.reports("platform", before)
	m.updates("nas")
	m.updates("platform")
}

// A new program that asks in the middle of its update is no updater that is ready: the runner goes on.
func TestAQuestionInTheMiddleOfAnUpdateTakesNothingOver(t *testing.T) {
	m := fleet(t)
	m.Nodes.OwnUpdates = true
	for range 20 {
		m.says(m.check("laptop"), "wait", "the runner of qits-system")
		m.ask("laptop")
		m.Clock.Add(5 * time.Minute)
	}
	m.Store.Release(next)
	m.says(m.check("laptop"), "wait", "the runner of qits-system")
	m.wants("laptop", "install", "")
}

func TestTheRunnerTakesOverFromAnUpdaterThatIsSilent(t *testing.T) {
	m := ownFleet(t)
	runs := func(minutes int) {
		t.Helper()
		for range minutes / 5 {
			m.Clock.Add(5 * time.Minute)
			m.ask("laptop")
		}
	}
	runs(55)
	m.Clock.Add(16 * time.Minute) // off: the hour begins anew, as an update that was cut off goes on now
	runs(60)
	m.Store.Release(next)
	m.wants("laptop", "wait", "updates itself")
	m.own("laptop") // it waits, and is there
	runs(60)
	m.wants("laptop", "wait", "updates itself")
	m.Clock.Add(5 * time.Minute)
	m.wants("laptop", "wait", "")

	// With an open offer the update has stopped long since, and an admin says to go on.
	m.reports("laptop", before)
	if r := m.rollout(); r.StoppedBy == nil || !strings.Contains(r.StoppedBy.Reason, "its updater has not") {
		t.Fatalf("%s %+v", r.states(), r.StoppedBy)
	}
	m.wants("laptop", "wait", "has not worked")
	m.Must(t, admin, "POST", "/nodes/api/agent-rollout/retry", nil, nil)
	m.wants("laptop", "install", "")
	m.installed["laptop"] = testkit.Build(next)
	m.reports("laptop", next)
	m.wants("laptop", "current", "")

	// It is back.
	m.says(m.own("laptop"), "wait", "the runner of qits-system")
	m.wants("laptop", "current", "")
	m.says(m.own("laptop"), "current", "")
	m.Store.Release("2026.1226.1")
	m.wants("laptop", "wait", "updates itself")
	m.says(m.own("laptop"), "install", "")
}

func TestAnUpdateCanTakeLongerThanAQuarterOfAnHour(t *testing.T) {
	m := ownFleet(t)
	m.Store.Release(next)
	m.says(m.own("laptop"), "install", "")
	for range 16 { // waiting for release steps or tries that were cut off, up to atMost (3h)
		m.Clock.Add(11 * time.Minute)
		m.own("laptop")
		if r := m.rollout(); r.StoppedBy != nil {
			t.Fatalf("%+v", r.StoppedBy)
		}
	}
	m.Clock.Add(11 * time.Minute)
	m.own("laptop")
	if r := m.rollout(); r.StoppedBy == nil || r.StoppedBy.Reason != "its updater has not installed the new agent" {
		t.Errorf("%s", r.states())
	}
	m.ownUpdate("laptop") // it comes to its end after all

	m.says(m.own("nas"), "install", "")
	m.Clock.Add(16 * time.Minute)
	m.ask("nas")
	if r := m.rollout(); r.StoppedBy == nil || !strings.Contains(r.StoppedBy.Reason, "its updater has not asked since") {
		t.Errorf("%s", r.states())
	}
}

func TestTheRolloutShowsWhenAnUpdaterWaitsForReleaseSteps(t *testing.T) {
	m := ownFleet(t)
	m.Store.Release(next)
	// Update nas and platform first so laptop is the only behind node (no other eligible node to yield to).
	m.ownUpdate("laptop")
	m.ownUpdate("nas")
	// Now test waiting on platform (last remaining behind node): it keeps its offer and exposes waiting.
	m.says(m.own("platform"), "install", "")
	if r := m.rollout(); r.Nodes[0].Waiting != nil {
		t.Fatalf("expected nil waiting before updater reports it: %+v", r.Nodes[0].Waiting)
	}

	since := m.Clock.Now().UTC().Truncate(time.Second)
	m.waiting["platform"] = map[string]any{"reason": "a step runs in rel-1", "since": since}
	for range 14 { // 70 minutes > 1h, well within atMost (3h)
		m.Clock.Add(5 * time.Minute)
		m.says(m.own("platform"), "install", "")
		r := m.rollout()
		if r.State != "running" || r.StoppedBy != nil {
			t.Fatalf("expected running rollout while waiting, got %s %+v", r.State, r.StoppedBy)
		}
		w := r.Nodes[0].Waiting
		if w == nil || w.Reason != "a step runs in rel-1" || !w.Since.Equal(since) {
			t.Fatalf("unexpected waiting on installing node: %+v", w)
		}
		if !strings.Contains(r.Summary, "platform waits since "+since.Format(time.RFC3339)+": a step runs in rel-1") {
			t.Errorf("summary missing wait info: %q", r.Summary)
		}
	}

	// Clearing waiting (idle) removes it immediately on the next ask.
	delete(m.waiting, "platform")
	m.Clock.Add(5 * time.Minute)
	m.says(m.own("platform"), "install", "")
	if r := m.rollout(); r.Nodes[0].Waiting != nil {
		t.Fatalf("expected waiting cleared when updater reports idle: %+v", r.Nodes[0].Waiting)
	}

	// Reporting waiting again, then finishing installation clears it too.
	m.waiting["platform"] = map[string]any{"reason": "the image build of lease l9 runs", "since": since}
	m.says(m.own("platform"), "install", "")
	if r := m.rollout(); r.Nodes[0].Waiting == nil || r.Nodes[0].Waiting.Reason != "the image build of lease l9 runs" {
		t.Fatalf("expected waiting restored: %+v", r.Nodes[0].Waiting)
	}
	delete(m.waiting, "platform")
	m.installed["platform"] = testkit.Build(next)
	m.reports("platform", next)
	m.says(m.own("platform"), "current", "")
	if r := m.rollout(); r.State != "current" || r.Nodes[2].State != "current" || r.Nodes[2].Waiting != nil {
		t.Fatalf("expected current with nil waiting: %+v", r.Nodes)
	}

	// Invalid waiting payloads are rejected with 400.
	for _, bad := range []map[string]any{
		{"reason": "two\nlines", "since": since},
		{"reason": "", "since": since},
	} {
		m.Refused(t, 400, "invalid-request", "", "POST", "/nodes/api/agent/update", map[string]any{
			"platform": "linux-amd64", "installed": testkit.Build(before), "proven": true, "failed": nil, "waiting": bad,
		}, m.Agent(t, testkit.ID(idOf["nas"]), "nas")...)
	}
}

// A refusal, as of a service without the door, has an updater ask only every half an hour. Its agent is there meanwhile.
func TestANodeWhoseUpdaterAsksSeldomIsWaitedFor(t *testing.T) {
	m := ownFleet(t)
	m.Clock.Add(16 * time.Minute)
	m.Store.Release(next)
	for range 6 {
		m.reports("laptop", before)
		m.reports("nas", before)
		m.says(m.own("nas"), "wait", "updater of laptop has not asked")
		m.Clock.Add(5 * time.Minute)
	}
	m.ownUpdate("laptop")
	m.says(m.own("nas"), "install", "")
}

// The build changes while a node is at the one before: the others wait until it is through with that.
func TestANewBuildInTheMiddleOfAnUpdate(t *testing.T) {
	m := ownFleet(t)
	m.Store.Release(next)
	m.ownUpdate("laptop")
	m.says(m.own("nas"), "install", "")
	m.Store.Release("2026.1226.1")
	m.says(m.own("laptop"), "wait", "nas may still be at the update to "+next)
	m.Clock.Add(5 * time.Minute)
	m.says(m.own("nas"), "install", "") // it was cut off, asks again, and is on an older version than laptop (nodes-155)
	m.says(m.own("laptop"), "wait", "nas was told")
}

// A machine is switched off in the middle of an update by its runner. When it is back, its updater asks first, and the runner may go on where it was.
func TestAMachineThatIsBackInTheMiddleOfAnUpdate(t *testing.T) {
	m := ownFleet(t)
	m.Clock.Add(16 * time.Minute) // the runners were asked last, and nothing is open: they do it now
	m.Nodes.OwnUpdates = false
	for _, name := range []string{"platform", "laptop", "nas"} {
		m.ask(name)
	}
	m.Store.Release(next)
	m.wants("laptop", "install", "")
	m.Nodes.OwnUpdates = true
	m.Store.Release("2026.1226.1")
	m.says(m.own("nas"), "wait", "laptop may still be at the update to "+next)
	m.Clock.Add(40 * time.Minute)
	m.ask("nas")
	m.reports("nas", before)
	m.says(m.own("laptop"), "wait", "the runner of qits-system")
	m.says(m.own("nas"), "wait", "laptop may still be at the update to "+next)
	m.Clock.Add(16 * time.Minute)
	m.says(m.own("nas"), "install", "") // not for ever
}

// The same with one that an admin has skipped meanwhile: nobody waits for it while it is off, and all do when it goes on.
func TestASkippedMachineThatIsBackInTheMiddleOfAnUpdate(t *testing.T) {
	m := ownFleet(t)
	m.Store.Release(next)
	m.says(m.own("laptop"), "install", "")
	m.Clock.Add(16 * time.Minute)
	m.skip()
	m.Store.Release("2026.1226.1")
	m.own("nas")
	m.reports("nas", before)
	m.says(m.own("nas"), "install", "")
	m.Clock.Add(time.Minute)
	m.says(m.check("laptop"), "wait", "not proven itself")
	m.says(m.own("nas"), "wait", "laptop may still be at the update to "+next)
	m.says(m.own("laptop"), "wait", "nas was told")
	m.says(m.own("nas"), "install", "") // although laptop is before it
}

// The runner has installed a build, and the agent has reported it: the runner hears so with its next question, and hands over with it.
func TestTheUpdaterWaitsForTheEndOfTheRunnersWatch(t *testing.T) {
	m := fleet(t)
	m.Store.Release(next)
	m.wants("laptop", "install", "")
	m.installed["laptop"] = testkit.Build(next)
	m.wants("laptop", "current", "")
	m.reports("laptop", next)
	m.Nodes.OwnUpdates = true
	m.Store.Release("2026.1226.1")
	m.says(m.own("laptop"), "wait", "the runner of qits-system")
	m.wants("laptop", "wait", "updates itself")
	// nas is on an older version than laptop, so nas goes before laptop (nodes-155).
	m.says(m.own("laptop"), "wait", "turn of nas")
}

// withComputer is ownFleet with nas as the computer of a person.
func withComputer(t *testing.T) *machines {
	t.Helper()
	m := fleet(t)
	m.Nodes.Personal = func(node store.Node) bool { return node.TargetName == "nas" }
	m.Nodes.OwnUpdates = true
	for _, name := range []string{"platform", "laptop", "nas"} {
		m.own(name)
	}
	return m
}

func TestAComputerHoldsUpNobody(t *testing.T) {
	m := withComputer(t)
	m.Store.Release(next)
	m.says(m.own("nas"), "wait", "turn of laptop")
	m.ownUpdate("laptop")
	m.says(m.own("nas"), "wait", "turn of platform")
	u := m.says(m.own("platform"), "install", "")
	m.says(m.own("nas"), "wait", "platform was told")
	m.fails("platform", u, "it ended by itself")
	m.says(m.own("nas"), "wait", "platform was told") // not at all while it is stopped
	delete(m.failed, "platform")
	m.Must(t, admin, "POST", "/nodes/api/agent-rollout/retry", nil, nil)
	m.ownUpdate("platform")

	// It gets the offer, and is switched off for a month. The nodes update twice meanwhile.
	m.says(m.own("nas"), "install", "")
	m.shows("current: laptop current, platform current, nas installing")
	m.Clock.Add(30 * 24 * time.Hour)
	m.ask("platform")
	m.shows("current: laptop current, platform current, nas skipped")
	m.Refused(t, 409, "not-stopped", admin, "POST", "/nodes/api/agent-rollout/retry", nil)
	for _, release := range []string{"2026.1226.1", "2026.1227.1"} {
		m.Store.Release(release)
		for _, name := range []string{"laptop", "platform"} {
			m.reports(name, next)
			m.own(name)
		}
		for _, name := range []string{"laptop", "platform"} {
			m.says(m.own(name), "install", "")
			m.installed[name] = testkit.Build(release)
			m.reports(name, release)
			m.says(m.own(name), "current", "")
		}
		m.shows("current: laptop current, platform current, nas unknown")
	}

	// It is back, and gets the newest one at once.
	if u = m.says(m.own("nas"), "install", ""); *u.Build != testkit.Build("2026.1227.1") {
		t.Errorf("%+v", u)
	}

	// Its failure is its own, and it gets the same build only a day later, however often it says so.
	m.fails("nas", u, "it ended by itself")
	for range 23 {
		m.says(m.own("nas"), "wait", "has failed here")
		m.shows("current: laptop current, platform current, nas skipped")
		m.Clock.Add(time.Hour)
		m.own("laptop")
		m.own("platform")
	}
	if strings.Contains(m.Log.String(), `"node":"nas","version"`) {
		t.Error("it is logged as if it had stopped the update")
	}
	m.Clock.Add(time.Hour)
	if again := m.says(m.own("nas"), "install", ""); !again.OfferedAt.After(*u.OfferedAt) {
		t.Error("the new offer has the name of the one that failed")
	}
}

// The day counts also when the service has offered another build meanwhile, and is put back.
func TestAComputerGetsTheBuildThatFailedOnlyADayLater(t *testing.T) {
	m := withComputer(t)
	m.Store.Release(next)
	m.ownUpdate("laptop")
	m.ownUpdate("platform")
	m.fails("nas", m.says(m.own("nas"), "install", ""), "it ended by itself")
	delete(m.failed, "nas")
	const later = "2026.1226.1"
	m.Store.Release(later)
	m.own("platform")
	for _, name := range []string{"laptop", "platform"} {
		m.says(m.own(name), "install", "")
		m.installed[name] = testkit.Build(later)
		m.reports(name, later)
		m.says(m.own(name), "current", "")
	}
	m.says(m.own("nas"), "install", "") // so the offer that failed is gone
	m.Clock.Add(time.Hour)
	m.Store.Release(next)
	m.own("laptop")
	m.own("platform")
	m.says(m.own("nas"), "wait", "has failed here")
	m.shows("current: laptop current, platform current, nas skipped")
	m.Clock.Add(23 * time.Hour)
	m.own("laptop")
	m.own("platform")
	m.says(m.own("nas"), "install", "")
}

func TestTheDoorOfTheUpdater(t *testing.T) {
	m := ownFleet(t)
	path := "/nodes/api/agent/update"
	body := func(change string, to any) map[string]any {
		out := map[string]any{"platform": "linux-amd64", "installed": testkit.Build(before), "proven": true, "failed": nil}
		out[change] = to
		return out
	}
	for _, b := range []map[string]any{
		body("installed", "abc"), body("platform", "windows"), body("platform", nil), body("failed", map[string]any{"offeredAt": m.Clock.Now(), "reason": "two\nlines"}),
	} {
		m.Refused(t, 400, "invalid-request", "", "POST", path, b, m.Agent(t, testkit.ID(2), "laptop")...)
	}
	m.Refused(t, 401, "agent-refused", "", "POST", path, body("proven", true), m.Agent(t, testkit.ID(2), "nas")...)
	m.Refused(t, 401, "agent-refused", "", "POST", path, body("proven", true))

	// Without a release it waits: a refusal would have it ask only every half an hour. A new program can prove itself all the same.
	m.Store.Release("")
	m.says(m.own("laptop"), "wait", "has not found")
	m.says(m.check("laptop"), "wait", "has not found")
}

// The service before nodes-17 runs beside this one during a deployment, and after a rollback. These are its two statements for the table.
func TestTheServiceBeforeWritesTheSameTable(t *testing.T) {
	m := fleet(t)
	m.Store.Release(next)
	at := m.Clock.Now()
	m.Exec(t, `INSERT INTO agent_update (node_id, asked_at, installed, platform_host, wanted_build, wanted_at, offered_build, offered_version, offered_at, problem, silent, skipped_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
ON CONFLICT (node_id) DO UPDATE SET asked_at = excluded.asked_at, installed = excluded.installed, platform_host = excluded.platform_host,
  wanted_build = excluded.wanted_build, wanted_at = excluded.wanted_at, offered_build = excluded.offered_build,
  offered_version = excluded.offered_version, offered_at = excluded.offered_at,
  problem = excluded.problem, silent = excluded.silent, skipped_at = excluded.skipped_at`,
		testkit.ID(2), at, testkit.Build(before), false, testkit.Build(next), at, testkit.Build(next), next, at, nil, false, nil)
	m.Exec(t, `SELECT node_id, asked_at, installed, platform_host, wanted_build, wanted_at, offered_build, offered_version, offered_at, problem, silent, skipped_at FROM agent_update`)
	m.wants("nas", "wait", "laptop was told")
	if u := m.wants("laptop", "install", ""); !u.OfferedAt.Equal(at) {
		t.Errorf("%+v", u)
	}

	// Its offer is the runner's, whatever the agents may do now.
	m.Nodes.OwnUpdates = true
	m.says(m.own("laptop"), "wait", "the runner of qits-system")
	m.installed["laptop"] = testkit.Build(next)
	if u := m.wants("laptop", "current", ""); u.Confirmed {
		t.Error("the runner does not wait for the report any more")
	}
	m.reports("laptop", next)
	m.wants("laptop", "current", "")
	m.says(m.own("nas"), "install", "") // its runner has no offer
	m.wants("nas", "wait", "updates itself")
}

// Two tasks run while the setting changes: the one of before still leaves the offers to the runners.
func TestTwoTasksWithDifferentSettings(t *testing.T) {
	m := fleet(t)
	m.Store.Release(next)
	old := m.URL
	second := nodes.New(&nodes.Nodes{Pool: m.Pool, Targets: m.System, Network: nodes.Default, Domain: testkit.Domain, Now: m.Clock.Now, Random: m.Random, Log: m.Nodes.Log,
		Announce: m.Nodes.Announce, Changed: m.Nodes.Changed, DeviceRemoved: m.Nodes.DeviceRemoved, Happened: m.Nodes.Happened, EndKey: m.Nodes.EndKey, OwnUpdates: true})
	fresh := m.Serve(t, second, nil)
	m.URL = fresh
	m.says(m.own("laptop"), "install", "")
	m.URL = old
	m.wants("laptop", "wait", "updates itself")
	m.wants("nas", "wait", "laptop was told")
	m.says(m.check("laptop"), "wait", "")
	m.installed["laptop"] = testkit.Build(next)
	m.reports("laptop", next)
	m.says(m.own("laptop"), "wait", "the runner of qits-system")
	m.wants("laptop", "current", "")
	m.URL = fresh
	m.says(m.own("laptop"), "current", "")
	m.ownUpdate("nas")
}

// tells is who updates each node, and how many minutes ago its own updater asked: "-" for never.
func (m *machines) tells() string {
	m.t.Helper()
	var out []string
	for _, n := range m.rollout().Nodes {
		by, asked := "-", "-"
		if n.UpdatedBy != nil {
			by = *n.UpdatedBy
		}
		if n.UpdaterAskedAt != nil {
			asked = strconv.Itoa(int(m.Clock.Now().Sub(*n.UpdaterAskedAt) / time.Minute))
		}
		out = append(out, n.Node.Target+" "+by+" "+asked)
	}
	return strings.Join(out, ", ")
}

func TestTheRolloutTellsWhoUpdatesANodeAndWhenItsUpdaterAsked(t *testing.T) {
	m := fleet(t)
	want := func(want string) {
		t.Helper()
		if got := m.tells(); got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
	rows := func() (out string) {
		t.Helper()
		if err := m.Pool.QueryRow(t.Context(), "SELECT string_agg(u::text, ' ' ORDER BY node_id) FROM agent_update u").Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	want("laptop runner -, nas runner -, platform runner -")

	// The runners update. What decides about the offers stays as it is, whatever the updaters ask.
	was := rows()
	m.own("laptop")
	m.Clock.Add(2 * time.Minute)
	m.check("nas")
	m.Store.Release("") // nothing to offer
	m.own("platform")
	m.Refused(t, 401, "agent-refused", "", "POST", "/nodes/api/agent/update",
		map[string]any{"platform": "linux-amd64", "installed": testkit.Build(before), "proven": true, "failed": nil}, m.Agent(t, testkit.ID(2), "nas")...)
	m.Clock.Add(time.Minute)
	want("laptop runner 3, nas runner 1, platform runner 1")
	if r := m.rollout(); r.State != "unavailable" || !strings.HasPrefix(r.Summary, "unavailable: ") {
		t.Errorf("%s %q", r.State, r.Summary)
	}
	if now := rows(); now != was {
		t.Errorf("the updaters have changed\n%s\nto\n%s", was, now)
	}
	m.Store.Release(before)
	m.ask("laptop")
	want("laptop runner 3, nas runner 1, platform runner 1")

	// A computer without a runner: nobody updates it yet.
	m.Sync(t, "platform", "laptop", "nas", "box")
	idOf["box"] = 4
	defer delete(idOf, "box")
	m.Join(t, "box", "box")
	m.installed["box"] = testkit.Build(before)
	m.own("box")
	want("box - 0, laptop runner 3, nas runner 1, platform runner 1")

	// The switch. nas has no updater any more, and stays with its runner.
	m.Nodes.OwnUpdates = true
	for _, name := range []string{"laptop", "box", "platform"} {
		m.own(name)
		if name != "box" {
			m.ask(name)
			m.own(name)
		}
	}
	m.Clock.Add(20 * time.Minute)
	m.ask("nas")
	m.own("laptop")
	want("box agent 20, laptop agent 0, nas runner 21, platform agent 20")

	// It joins as another machine, which has not asked.
	m.Join(t, "laptop", "laptop")
	want("laptop - -, box agent 20, nas runner 21, platform agent 20")
}

// The runner of a node has stopped, and its updater asks on. The others wait for that node no longer than before nodes-85.
func TestTheNoteOfAnUpdaterHoldsUpNoRunner(t *testing.T) {
	m := fleet(t)
	m.Clock.Add(14 * time.Minute)
	m.own("laptop")
	m.ask("nas")
	m.Store.Release(next)
	m.wants("nas", "wait", "turn of laptop")
	m.Clock.Add(2 * time.Minute)
	m.own("laptop")
	m.wants("nas", "install", "")
	m.shows("running: laptop unknown, nas installing, platform unknown")
	if got := m.tells(); got != "laptop runner 0, nas runner -, platform runner -" {
		t.Error(got)
	}
}

func TestTheSummaryOfTheRollout(t *testing.T) {
	m := fleet(t)
	m.Store.Release(next)
	is := "the agent of " + next + ", build " + testkit.Build(next)
	if s := m.rollout().Summary; s != "running: "+is {
		t.Error(s)
	}
	u := m.wants("laptop", "install", "")
	m.failed["laptop"] = map[string]any{"offeredAt": u.OfferedAt, "reason": "it did not stay up"}
	m.ask("laptop")
	if s := m.rollout().Summary; s != "stopped: "+is+"\nlaptop was told to install it at "+u.OfferedAt.UTC().Format(time.RFC3339)+": it did not stay up" {
		t.Error(s)
	}
}
