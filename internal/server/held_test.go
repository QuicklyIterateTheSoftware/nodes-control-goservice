package server_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/programs"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// published is qits-artifacts with releases of the agent, the newest first: pairs of a version and what the agent is made of.
type published [][2]string

func (p published) program(version, of, platform string) string {
	return "nodes-agent " + version + " for " + platform + " nodes-agent-build:" + testkit.Build(of)
}

func (p published) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	for _, platform := range programs.Platforms {
		list := []any{}
		for _, one := range p {
			program := p.program(one[0], one[1], platform)
			if r.URL.Path == "/daemons/nodes-agent-"+platform+"/"+one[0] {
				_, _ = io.WriteString(w, program)
				return
			}
			sum := sha256.Sum256([]byte(program))
			list = append(list, map[string]any{"version": one[0], "digest": "sha256:" + hex.EncodeToString(sum[:])})
		}
		if r.URL.Path == "/api/repositories/daemons/daemons/nodes-agent-"+platform+"/versions" {
			_ = json.NewEncoder(w).Encode(map[string]any{"versions": list})
			return
		}
	}
	w.WriteHeader(http.StatusNotFound)
}

// deploy puts a service in the place of the one that ran, over the same database: its image has the agent made of own. It
// reads the store at its start, and the result is what it reads later.
func (m *machines) deploy(own string, store published) (read func(store published)) {
	m.t.Helper()
	var now published
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { now.ServeHTTP(w, r) }))
	m.t.Cleanup(srv.Close)
	p := &programs.Programs{Own: testkit.Build(own), Base: srv.URL, HTTP: srv.Client(), Log: slog.New(slog.NewJSONHandler(m.Log, nil))}
	m.Programs = p
	m.URL = m.Serve(m.t, m.Nodes, nil)
	read = func(store published) {
		now = store
		_ = p.Refresh(m.t.Context()) // its errors have their own test
	}
	read(store)
	return read
}

func (m *machines) joinsWith(version, of string) {
	m.t.Helper()
	res, script := fetch(m.t, m.URL+"/join/sh")
	if res.StatusCode != 200 || !strings.Contains(script, version) {
		m.t.Errorf("the script of a machine that joins is not that of %s: %d", version, res.StatusCode)
	}
	for _, platform := range programs.Platforms {
		want := published{}.program(version, of, platform)
		if _, got := fetch(m.t, m.URL+"/join/nodes-agent/"+platform); got != want {
			m.t.Errorf("a machine that joins gets %q, want %q", got, want)
		}
		if sum := sha256.Sum256([]byte(want)); !strings.Contains(script, hex.EncodeToString(sum[:])) {
			m.t.Errorf("the script has not the checksum for %s", platform)
		}
	}
}

func TestAHeldReleaseRollsOutNoAgent(t *testing.T) {
	m := fleet(t)
	read := m.deploy(before, published{{before, before}})
	held := published{{next, next}, {before, before}}
	read(held)
	for range 3 {
		for _, name := range []string{"laptop", "nas", "platform"} {
			if u := m.wants(name, "current", ""); !u.Confirmed {
				t.Errorf("%s: %+v", name, u)
			}
			m.reports(name, before)
		}
		m.Clock.Add(5 * time.Minute)
	}
	m.shows("current: laptop current, nas current, platform current")
	if r := m.rollout(); *r.Version != before {
		t.Errorf("it names %s", *r.Version)
	}
	m.joinsWith(before, before)

	// The hold is lifted.
	m.deploy(next, held)
	m.joinsWith(next, next)
	u := m.wants("laptop", "install", "")
	if sum := sha256.Sum256([]byte(held.program(next, next, "linux-amd64"))); *u.Version != next || *u.Build != testkit.Build(next) || *u.Sha256 != hex.EncodeToString(sum[:]) {
		t.Errorf("%+v", u)
	}
	m.wants("nas", "wait", "laptop was told")
	for _, name := range []string{"laptop", "nas", "platform"} {
		m.updates(name)
	}
	m.shows("current: laptop current, nas current, platform current")
}

func TestARollbackOfTheServiceChangesNoAgent(t *testing.T) {
	m := fleet(t)
	both := published{{next, next}, {before, before}}
	m.deploy(next, both)
	m.updates("laptop")
	u := m.wants("nas", "install", "") // open while the service is put back

	m.deploy(before, both)
	if r := m.wants("laptop", "wait", "later release"); r.Version != nil {
		t.Errorf("%+v", r)
	}
	m.shows("current: laptop current, nas current, platform current")
	m.wants("platform", "current", "")
	m.wants("nas", "current", "") // before the runner there has changed anything
	m.installed["nas"] = testkit.Build(next)
	if u := m.wants("nas", "current", ""); u.Confirmed { // and after it, before the new agent has reported
		t.Errorf("%+v", u)
	}
	m.reports("nas", next)
	m.wants("nas", "wait", "later release")
	m.shows("current: laptop current, nas current, platform current")

	// A node that is behind gets the agent of this service, and none with a later one holds it up.
	m.installed["platform"] = testkit.Build("2026.1201.1")
	m.reports("platform", "2026.1201.1")
	m.wants("platform", "install", "")
	m.shows("running: laptop current, nas current, platform installing")
	m.installed["platform"] = testkit.Build(before)
	m.reports("platform", before)
	m.wants("platform", "current", "")

	// Forward again. What was offered before is still that offer.
	m.deploy(next, both)
	if again := m.wants("nas", "current", ""); !again.Confirmed || u.OfferedAt == nil {
		t.Errorf("%+v", again)
	}
	m.updates("platform")
	m.shows("current: laptop current, nas current, platform current")

	// The release of the revert has the agent of before, and takes the later one back.
	const revert = "2026.1226.1"
	three := published{{revert, before}, {next, next}}
	m.deploy(before, three)
	if u := m.wants("laptop", "install", ""); *u.Version != revert || *u.Build != testkit.Build(before) {
		t.Errorf("%+v", u)
	}
}

// The service is put back while a node proves the new agent, which has no contact. Whoever installed it goes on to watch it, and puts the old one back.
func TestARollbackOfTheServiceEndsNoWatch(t *testing.T) {
	for _, own := range []bool{false, true} {
		m := fleet(t)
		m.Nodes.OwnUpdates = own
		ask := m.ask
		if own {
			ask = m.own
			for _, name := range []string{"laptop", "nas", "platform"} {
				m.own(name)
			}
		}
		both := published{{next, next}, {before, before}}
		m.deploy(next, both)
		u := m.says(ask("laptop"), "install", "")
		m.installed["laptop"] = testkit.Build(next)
		if !own {
			m.wants("laptop", "current", "")
		}
		m.deploy(before, both)
		for range 3 {
			if own {
				m.says(m.check("laptop"), "wait", "not proven itself") // it asks this only whether there is an answer
			} else if u := m.wants("laptop", "current", ""); u.Confirmed {
				t.Fatal("the runner ends its watch")
			}
			m.Clock.Add(time.Minute)
		}
		if s := m.rollout().states(); !own && strings.Contains(s, "laptop current") { // an updater tells of the new one only when it is proven
			t.Error(s)
		}
		m.installed["laptop"] = testkit.Build(before)
		m.reports("laptop", before)
		m.failed["laptop"] = map[string]any{"offeredAt": u.OfferedAt, "reason": "the new agent did not reach the control service"}
		m.says(ask("laptop"), "current", "")
		m.shows("current: laptop current, nas current, platform current")

		// The later service knows of the failure when it is back.
		m.deploy(next, both)
		m.says(ask("nas"), "wait", "laptop was told")
		if r := m.rollout(); r.StoppedBy == nil || !strings.Contains(r.StoppedBy.Reason, "did not reach") {
			t.Errorf("own %t: %s", own, r.states())
		}
	}
}

// A person installs the agent of the later release by hand: with the line of the service that is put back afterwards.
func TestALaterAgentThatNobodyWasToldToInstallStays(t *testing.T) {
	m := fleet(t)
	both := published{{next, next}, {before, before}}
	m.deploy(before, both)
	m.installed["laptop"] = testkit.Build(next)
	m.reports("laptop", next)
	m.wants("laptop", "wait", "later release")
	m.wants("nas", "current", "")

	// Also when the earlier service had told the node to install its own agent, and that did not work.
	m.installed["nas"] = testkit.Build("2026.1201.1")
	m.wants("nas", "install", "")
	m.installed["nas"] = testkit.Build(next)
	m.reports("nas", next)
	m.wants("nas", "wait", "later release")
	m.wants("platform", "current", "")
	m.shows("current: laptop current, nas current, platform current")
}

// A node that has joined anew may have the agent of a later release too. Nothing is known of it until it reports, which takes seconds.
func TestANodeThatHasJoinedReportsBeforeItUpdates(t *testing.T) {
	m := fleet(t)
	m.deploy(before, published{{next, next}, {before, before}})
	m.Join(t, "laptop", "laptop")
	m.installed["laptop"] = testkit.Build(next)
	m.wants("laptop", "wait", "has not reported since")
	m.reports("laptop", next)
	m.wants("laptop", "wait", "later release")

	// One that never reports is not left without an update.
	m.Join(t, "nas", "nas")
	m.installed["nas"] = testkit.Build("2026.1201.1")
	m.wants("nas", "wait", "has not reported since")
	m.Clock.Add(16 * time.Minute)
	m.wants("nas", "install", "")
}

// The program that failed stops the update until another service is there, and not until a release of its revert is published.
func TestAHeldRevertDoesNotGoOnWithAStoppedUpdate(t *testing.T) {
	m := fleet(t)
	read := m.deploy(next, published{{next, next}, {before, before}})
	m.failed["laptop"] = map[string]any{"offeredAt": m.wants("laptop", "install", "").OfferedAt, "reason": "it did not stay up"}
	m.ask("laptop")
	read(published{{"2026.1226.1", before}, {next, next}})
	m.wants("nas", "wait", "laptop was told")
	if r := m.rollout(); r.StoppedBy == nil || r.StoppedBy.Node.Target != "laptop" {
		t.Errorf("%s", r.states())
	}
}

func TestAServiceWithoutItsAgentOffersNothing(t *testing.T) {
	m := fleet(t)
	read := m.deploy(before, nil) // not read yet
	none := func() {
		t.Helper()
		id := testkit.ID(2)
		m.Refused(t, 503, "unavailable", "runner "+id, "POST", "/nodes/api/nodes/"+id+"/agent-update",
			map[string]any{"platform": "linux-amd64", "installed": testkit.Build("2026.1201.1"), "platformHost": false, "failed": nil})
		for _, path := range []string{"/join/sh", "/join/nodes-agent/linux-amd64", "/join/nodes-agent/linux-arm64"} {
			if res, _ := fetch(t, m.URL+path); res.StatusCode != 503 {
				t.Errorf("%s: %d", path, res.StatusCode)
			}
		}
		if r := m.rollout(); r.State != "unavailable" || r.Version != nil || len(r.Nodes) != 3 {
			t.Errorf("%+v", r)
		}
	}
	none()
	read(published{{"2026.1226.1", "2026.1226.1"}, {next, next}}) // two later ones, and its own is gone
	none()
	read(published{{next, next}, {before, before}})
	m.wants("laptop", "current", "")
	m.joinsWith(before, before)
}
