package server_test

import (
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

type update struct {
	State                   string
	Version, Build, Sha256  *string
	OfferedAt               *time.Time
	ExpectReport, Confirmed bool
	Reason                  *string
}

type rolloutNode struct {
	Node           ref
	State          string
	AskedAt        *time.Time
	UpdatedBy      *string
	UpdaterAskedAt *time.Time
	Waiting        *struct {
		Reason string
		Since  time.Time
	}
	BehindSince *time.Time
}

type rolling struct {
	State     string
	Version   *string
	StoppedBy *struct {
		Node      ref
		Since     time.Time
		Installed string
		Reason    string
	}
	Nodes   []rolloutNode
	Summary string
}

const (
	before = testkit.AgentVersion
	next   = "2026.1225.1"
)

// machines are the nodes of an update: platform is the platform's own machine and has the lowest address.
type machines struct {
	*testkit.Env
	t *testing.T
	// installed is the build on each machine, failed the offer that its runner could not carry out, and waiting the wait state of its updater.
	installed map[string]string
	failed    map[string]map[string]any
	waiting   map[string]map[string]any
}

var idOf = map[string]int{"platform": 1, "laptop": 2, "nas": 3}

func fleet(t *testing.T) *machines {
	t.Helper()
	m := &machines{Env: testkit.Start(t), t: t, installed: map[string]string{}, failed: map[string]map[string]any{}, waiting: map[string]map[string]any{}}
	m.Sync(t, "platform", "laptop", "nas")
	for _, name := range []string{"platform", "laptop", "nas"} {
		m.Join(t, name, name)
		m.installed[name] = testkit.Build(before)
		m.reports(name, before)
	}
	for _, name := range []string{"platform", "laptop", "nas"} {
		if u := m.ask(name); u.State != "current" || !u.Confirmed {
			t.Fatalf("%s: %+v", name, u)
		}
	}
	return m
}

func (m *machines) reports(name, version string) {
	m.t.Helper()
	body := testkit.ReportBody(27812, nil)
	body["agentVersion"] = version
	m.Must(m.t, "", "PUT", "/nodes/api/agent/report", body, nil, m.Agent(m.t, testkit.ID(idOf[name]), name)...)
}

func (m *machines) ask(name string) (out update) {
	m.t.Helper()
	id := testkit.ID(idOf[name])
	m.Must(m.t, "runner "+id, "POST", "/nodes/api/nodes/"+id+"/agent-update", map[string]any{
		"platform": "linux-amd64", "installed": m.installed[name], "platformHost": name == "platform", "failed": m.failed[name],
	}, &out)
	return out
}

func (m *machines) wants(name, state, reason string) update {
	m.t.Helper()
	u := m.ask(name)
	if u.State != state || state == "wait" && !strings.Contains(*u.Reason, reason) {
		why := ""
		if u.Reason != nil {
			why = *u.Reason
		}
		m.t.Fatalf("%s: %s %q, want %s %q", name, u.State, why, state, reason)
	}
	return u
}

func (m *machines) rollout() (out rolling) {
	m.t.Helper()
	m.Must(m.t, "qits:agent", "GET", "/nodes/api/agent-rollout", nil, &out)
	return out
}

func (m *machines) updates(name string) {
	m.t.Helper()
	m.wants(name, "install", "")
	m.installed[name] = testkit.Build(next)
	if u := m.wants(name, "current", ""); u.Confirmed {
		m.t.Errorf("%s is confirmed before its agent has reported", name)
	}
	m.reports(name, next)
	if u := m.wants(name, "current", ""); !u.Confirmed {
		m.t.Errorf("%s is not confirmed", name)
	}
}

func TestTheNodesUpdateOneAfterTheOther(t *testing.T) {
	m := fleet(t)
	m.Store.ReleaseUnchanged("2026.1224.99999")
	for name := range idOf {
		m.wants(name, "current", "")
	}
	if r := m.rollout(); r.State != "current" || *r.Version != "2026.1224.99999" || r.Nodes[2].Node.Target != "platform" {
		t.Errorf("after a release that does not change the agent: %+v", r)
	}

	m.Store.Release(next)
	m.wants("platform", "wait", "turn of laptop")
	m.wants("nas", "wait", "turn of laptop")
	u := m.wants("laptop", "install", "")
	p, _ := m.Store.Get("linux-amd64")
	if *u.Version != next || *u.Build != testkit.Build(next) || *u.Sha256 != p.SHA256 || !u.ExpectReport || u.OfferedAt == nil {
		t.Errorf("%+v", u)
	}
	m.wants("nas", "wait", "laptop was told")
	m.reports("laptop", before) // the old agent, at its usual time
	m.updates("laptop")
	m.wants("platform", "wait", "turn of nas")
	if r := m.rollout(); r.State != "running" || r.StoppedBy != nil || r.Nodes[0].Node.Target != "nas" || r.Nodes[0].State != "waiting" || r.Nodes[2].Node.Target != "laptop" || r.Nodes[2].State != "current" {
		t.Errorf("%+v", r)
	}
	m.updates("nas")
	m.updates("platform")
	if r := m.rollout(); r.State != "current" {
		t.Errorf("%+v", r)
	}
}

func TestTheFirstFailureStopsAll(t *testing.T) {
	m := fleet(t)
	m.Refused(t, 409, "not-stopped", admin, "POST", "/nodes/api/agent-rollout/retry", nil)
	m.Store.Release(next)
	offer := m.wants("laptop", "install", "").OfferedAt
	m.Refused(t, 409, "not-stopped", admin, "POST", "/nodes/api/agent-rollout/retry", nil) // it is at work

	m.failed["laptop"] = map[string]any{"offeredAt": offer, "reason": "it did not stay up"}
	if u := m.wants("laptop", "install", ""); !u.OfferedAt.Equal(*offer) {
		t.Error("the same offer has another name")
	}
	for range 5 {
		m.wants("nas", "wait", "laptop was told")
		m.wants("platform", "wait", "laptop was told")
		m.Clock.Add(5 * time.Minute)
		m.ask("laptop")
	}
	r := m.rollout()
	if r.State != "stopped" || r.StoppedBy.Node.Target != "laptop" || r.StoppedBy.Reason != "it did not stay up" || !r.StoppedBy.Since.Equal(*offer) || r.StoppedBy.Installed != testkit.Build(before) {
		t.Fatalf("%+v %+v", r, r.StoppedBy)
	}
	if n := strings.Count(m.Log.String(), "the update of the agents has stopped"); n != 1 {
		t.Errorf("logged %d times", n)
	}

	// Again, without a release.
	m.Must(t, admin, "POST", "/nodes/api/agent-rollout/retry", nil, &r)
	if r.State != "running" {
		t.Errorf("%+v", r)
	}
	if u := m.wants("laptop", "install", ""); !u.OfferedAt.After(*offer) {
		t.Error("a new try has the name of the old one")
	}
	if r := m.rollout(); r.State != "running" { // the runner still told of the old offer
		t.Errorf("%+v %+v", r, r.StoppedBy)
	}
	delete(m.failed, "laptop")
	m.updates("laptop")
	m.wants("nas", "install", "")

	// Another build goes on by itself; nas is on an older version than laptop, so nas goes first (nodes-155).
	m.failed["nas"] = map[string]any{"offeredAt": m.ask("nas").OfferedAt, "reason": "no"}
	m.ask("nas")
	m.wants("platform", "wait", "nas was told")
	m.Store.Release("2026.1226.1")
	m.wants("laptop", "wait", "turn of nas")
	m.wants("nas", "install", "")
}

func TestAnUpdateWithoutAWordStopsAllToo(t *testing.T) {
	m := fleet(t)
	m.Store.Release(next)
	m.wants("laptop", "install", "")
	m.Clock.Add(16 * time.Minute)
	m.wants("nas", "wait", "laptop was told")
	if r := m.rollout(); r.State != "stopped" || !strings.Contains(r.StoppedBy.Reason, "has not asked since") {
		t.Errorf("%+v", r.StoppedBy)
	}
	m.installed["laptop"] = testkit.Build(next)
	m.ask("laptop")
	if r := m.rollout(); r.State != "stopped" || !strings.Contains(r.StoppedBy.Reason, "has not reported") {
		t.Errorf("%+v", r.StoppedBy)
	}
	// A machine that does not come back is taken out.
	m.Must(t, admin, "DELETE", "/nodes/api/nodes/laptop", nil, nil)
	m.wants("nas", "install", "")
	id := testkit.ID(2)
	m.Refused(t, 404, "unknown-node", "runner "+id, "POST", "/nodes/api/nodes/"+id+"/agent-update",
		map[string]any{"platform": "linux-amd64", "installed": testkit.Build(next), "platformHost": false, "failed": nil})
}

func TestWhoIsNotThereIsNotWaitedFor(t *testing.T) {
	m := fleet(t)
	m.Store.Release(next)
	m.Clock.Add(20 * time.Minute) // laptop is off, and nas has a new runner that has not asked yet
	m.reports("nas", before)
	m.wants("platform", "wait", "runner of nas has not asked")
	m.Clock.Add(14 * time.Minute)
	m.reports("nas", before)
	m.wants("platform", "wait", "runner of nas has not asked")
	m.Clock.Add(2 * time.Minute) // it has none
	m.reports("nas", before)
	if u := m.wants("platform", "install", ""); u.ExpectReport {
		t.Error("a report is expected of an agent that has not called for long")
	}
	m.installed["platform"] = testkit.Build(next)
	if u := m.wants("platform", "current", ""); !u.Confirmed {
		t.Error("it is waited for in vain")
	}
}

// The node with the offer asks again, as after an update that was cut off, and one before it is back meanwhile: only one of them waits for the other.
func TestTheNodeWithTheOfferGoesFirst(t *testing.T) {
	m := fleet(t)
	m.Clock.Add(16 * time.Minute)
	m.Store.Release(next)
	m.reports("nas", before)
	m.wants("nas", "install", "")
	m.reports("laptop", before)
	m.wants("laptop", "wait", "nas was told")
	m.updates("nas")
	m.updates("laptop")
}

func TestGatewaysUpdateAfterTheRest(t *testing.T) {
	m := fleet(t)
	m.Gateway(t, "laptop")
	m.Store.Release(next)
	m.wants("laptop", "wait", "turn of nas")
	m.wants("platform", "wait", "turn of nas")
	m.updates("nas")
	m.wants("platform", "wait", "turn of laptop")
	m.wants("laptop", "install", "")
}

func TestOnlyItsRunnerAsksForANode(t *testing.T) {
	m := fleet(t)
	path := "/nodes/api/nodes/" + testkit.ID(2) + "/agent-update"
	body := func(change string, to any) map[string]any {
		out := map[string]any{"platform": "linux-amd64", "installed": testkit.Build(before), "platformHost": false, "failed": nil}
		out[change] = to
		return out
	}
	own := "runner " + testkit.ID(2)
	m.Refused(t, 404, "unknown-node", "runner "+testkit.ID(3), "POST", path, body("platformHost", false))
	m.Refused(t, 404, "unknown-node", own, "POST", "/nodes/api/nodes/laptop/agent-update", body("platformHost", false))
	if status, _, _ := m.Call(t, admin, "POST", path, body("platformHost", false)); status != 403 {
		t.Errorf("an admin gets %d", status)
	}
	for _, b := range []map[string]any{
		body("installed", "abc"), body("platform", "windows"), body("installed", strings.Repeat("A", 64)),
		body("failed", map[string]any{"offeredAt": m.Clock.Now(), "reason": "two\nlines"}), body("failed", map[string]any{"offeredAt": m.Clock.Now(), "reason": strings.Repeat("x", 201)}),
	} {
		m.Refused(t, 400, "invalid-request", own, "POST", path, b)
	}
	m.Store.Release("")
	m.Refused(t, 503, "unavailable", own, "POST", path, body("platformHost", false))
	if r := m.rollout(); r.State != "unavailable" || r.Version != nil || len(r.Nodes) != 3 {
		t.Errorf("%+v", r)
	}
}

func (m *machines) skip() (out rolling) {
	m.t.Helper()
	m.Must(m.t, admin, "POST", "/nodes/api/agent-rollout/retry", map[string]any{"skip": true}, &out)
	return out
}

func (r rolling) states() string {
	var out []string
	for _, n := range r.Nodes {
		out = append(out, n.Node.Target+" "+n.State)
	}
	return r.State + ": " + strings.Join(out, ", ")
}

func (m *machines) shows(want string) {
	m.t.Helper()
	if got := m.rollout().states(); got != want {
		m.t.Errorf("%s, want %s", got, want)
	}
}

func TestTheOthersGoOnWithoutASkippedNode(t *testing.T) {
	m := fleet(t)
	m.Store.Release(next)
	offer := m.wants("laptop", "install", "").OfferedAt
	m.Refused(t, 409, "not-stopped", admin, "POST", "/nodes/api/agent-rollout/retry", map[string]any{"skip": true}) // it is at work
	m.Clock.Add(16 * time.Minute)                                                                                   // and switched off
	m.wants("nas", "wait", "laptop was told")
	if r := m.skip(); r.StoppedBy != nil || r.states() != "running: nas waiting, platform unknown, laptop skipped" {
		t.Errorf("%s %+v", r.states(), r.StoppedBy)
	}
	m.Refused(t, 409, "not-stopped", admin, "POST", "/nodes/api/agent-rollout/retry", nil)

	// It comes back in the middle, and still they update one at a time.
	m.reports("nas", before)
	m.reports("platform", before)
	m.wants("nas", "install", "")
	m.wants("laptop", "wait", "nas was told")
	m.updates("nas")
	m.ask("platform")
	m.shows("running: platform installing, nas current, laptop skipped")
	m.wants("laptop", "wait", "platform was told")
	m.Clock.Add(14 * 24 * time.Hour)
	m.updates("platform")
	m.shows("current: nas current, platform current, laptop skipped")

	m.reports("laptop", before)
	u := m.wants("laptop", "install", "")
	if !u.OfferedAt.After(*offer) {
		t.Error("the new offer has the name of the old one")
	}
	m.shows("running: laptop installing, nas current, platform current")
	m.updates("laptop")
	m.shows("current: laptop current, nas current, platform current")
}

// The new agent has reported before its runner sees that it does not stay up, and the old one does not come back.
func TestAProblemAfterTheReportStopsAll(t *testing.T) {
	m := fleet(t)
	m.Store.Release(next)
	offer := m.wants("laptop", "install", "").OfferedAt
	m.reports("laptop", next)
	m.installed["laptop"] = testkit.Build(next)
	m.failed["laptop"] = map[string]any{"offeredAt": offer, "reason": "systemd starts it again and again, and the old one is not back"}
	if u := m.wants("laptop", "current", ""); u.Confirmed {
		t.Error("confirmed")
	}
	m.wants("nas", "wait", "laptop was told")
	if r := m.rollout(); r.StoppedBy == nil || r.StoppedBy.Node.Target != "laptop" {
		t.Errorf("%s", r.states())
	}
	m.skip()
	m.wants("nas", "install", "")
}

// A node that is there but fails each time comes last, also after another skipped one.
func TestASkippedNodeThatFailsAgainHoldsUpNoOtherSkippedOne(t *testing.T) {
	m := fleet(t)
	m.Store.Release(next)
	fails := func(name string) {
		t.Helper()
		m.failed[name] = map[string]any{"offeredAt": m.wants(name, "install", "").OfferedAt, "reason": "it did not stay up"}
		m.ask(name)
		if r := m.rollout(); r.StoppedBy == nil || r.StoppedBy.Node.Target != name {
			t.Fatalf("%s has not stopped it: %s", name, r.states())
		}
		m.skip()
		m.Clock.Add(time.Minute)
	}
	fails("laptop")
	m.wants("laptop", "wait", "turn of") // not at once again
	fails("nas")
	m.ask("laptop")
	m.updates("platform")
	fails("laptop")
	m.wants("laptop", "wait", "turn of nas")
	delete(m.failed, "nas")
	m.updates("nas")
	m.wants("laptop", "install", "")

	// Another build knows of no skipped node.
	fails("laptop")
	m.Store.Release("2026.1226.1")
	for name := range idOf {
		m.ask(name)
	}
	m.wants("laptop", "install", "")
}

func TestASkippedNodeThatReportsAfterAllIsCurrent(t *testing.T) {
	m := fleet(t)
	m.Store.Release(next)
	m.wants("laptop", "install", "")
	m.installed["laptop"] = testkit.Build(next)
	m.ask("laptop")
	m.Clock.Add(16 * time.Minute)
	m.skip()
	if u := m.wants("laptop", "current", ""); u.Confirmed {
		t.Error("confirmed without a report")
	}
	m.reports("laptop", next)
	if u := m.wants("laptop", "current", ""); !u.Confirmed {
		t.Error("not confirmed")
	}
	for _, body := range []any{map[string]any{"skip": "yes"}, []int{1}} {
		m.Refused(t, 400, "invalid-request", admin, "POST", "/nodes/api/agent-rollout/retry", body)
	}
}

// Nobody waits for the report of an agent that was silent before. But when the old program could not be put back, the new
// one is installed and does not work.
func TestAProblemOfASilentNodeStopsAllToo(t *testing.T) {
	m := fleet(t)
	m.Store.Release(next)
	m.Clock.Add(16 * time.Minute)
	u := m.wants("laptop", "install", "")
	if u.ExpectReport {
		t.Fatal("a report is expected of an agent that has not called for long")
	}
	const reason = "the new agent did not stay up, and the old program could not be put back: the new one is still installed"
	m.installed["laptop"] = testkit.Build(next)
	m.failed["laptop"] = map[string]any{"offeredAt": u.OfferedAt, "reason": reason}
	if u := m.wants("laptop", "current", ""); u.Confirmed {
		t.Error("confirmed with a problem")
	}
	delete(m.failed, "laptop") // the runner tells it once
	m.wants("laptop", "current", "")
	m.wants("nas", "wait", "laptop was told")
	if r := m.rollout(); r.StoppedBy == nil || r.StoppedBy.Node.Target != "laptop" || r.StoppedBy.Reason != reason {
		t.Errorf("%s %+v", r.states(), r.StoppedBy)
	}

	// Its agent reports, as one does that starts again and again. It takes a person to say that it works.
	m.reports("laptop", next)
	if u := m.wants("laptop", "current", ""); u.Confirmed {
		t.Error("confirmed with a problem, after a report")
	}
	m.wants("nas", "wait", "laptop was told")
	m.shows("stopped: nas waiting, laptop installing, platform unknown")
	m.Must(t, admin, "POST", "/nodes/api/agent-rollout/retry", nil, nil)
	if u := m.wants("laptop", "current", ""); !u.Confirmed {
		t.Error("not confirmed")
	}
	m.wants("nas", "install", "")
}
