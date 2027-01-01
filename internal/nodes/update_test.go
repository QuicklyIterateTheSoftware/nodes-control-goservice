package nodes_test

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/nodes"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
	"qits.wohlben.eu/nodes-control-goservice/internal/testkit"
)

// chaos is a network whose machines, updaters and control service do whatever comes, minute by minute. It knows what is really going on at each
// machine, which the service has to work out from the questions.
type chaos struct {
	*testkit.Env
	t        *testing.T
	r        *rand.Rand
	seed     uint64
	services []*nodes.Nodes
	away     int // minutes without an answer
	newest   int // the build that the service offers
	latest   int // of all
	machines []*box
	stopped  int // the build whose failure was told, 0 for none
	calm     bool
	story    []string
	offers   int
}

type box struct {
	n                                int
	name                             string
	person                           bool // the computer of one
	platform                         bool
	on                               bool
	installed                        int
	reports                          int // the version that its agent last reported
	skipped                          bool
	updater                          party
	heard                            int // when its updater was last answered
	failedAt                         int // of a computer: when it told of the failure of failedBuild
	failedBuild, offeredAfterFailure int
}

// party is the updater of a machine.
type party struct {
	there bool
	next  int
	job   *job
	fail  *apigen.AgentUpdateFailure
}

// job is an update that is going on.
type job struct {
	build  int
	before int // what comes back
	at     time.Time
	left   int // minutes
	check  int // the minute at which the new program asks
}

func releaseOf(build int) nodes.Release {
	v := version(build)
	return nodes.Release{Version: v, Build: testkit.Build(v)}
}

func version(build int) string { return fmt.Sprintf("2026.1229.%d", build) }

func (c *chaos) say(form string, args ...any) {
	c.story = append(c.story, fmt.Sprintf("%5d ", c.minute())+fmt.Sprintf(form, args...))
}

func (c *chaos) minute() int {
	return int(c.Clock.Now().Sub(time.Date(2026, 1, 5, 8, 0, 0, 0, time.UTC)) / time.Minute)
}

func (c *chaos) wrong(form string, args ...any) {
	c.t.Helper()
	c.t.Fatalf("seed %d: %s\n%s", c.seed, fmt.Sprintf(form, args...), strings.Join(c.story[max(0, len(c.story)-60):], "\n"))
}

func (c *chaos) serve() *nodes.Nodes {
	return nodes.New(&nodes.Nodes{Pool: c.Pool, Network: nodes.Default, Domain: testkit.Domain, Now: c.Clock.Now, Random: c.Random, Log: c.Nodes.Log,
		Announce: c.Nodes.Announce, Changed: c.Nodes.Changed, DeviceRemoved: c.Nodes.DeviceRemoved, Happened: c.Nodes.Happened, EndKey: c.Nodes.EndKey,
		Personal: func(m store.Node) bool { return strings.HasPrefix(m.TargetName, "person") }})
}

func newChaos(t *testing.T, seed uint64) *chaos {
	c := &chaos{Env: testkit.Start(t), t: t, r: rand.New(rand.NewPCG(seed, 17)), seed: seed, newest: 1, latest: 1}
	names := []string{"platform", "nas", "gateway", "person-a", "laptop", "person-b"}
	c.Sync(t, names...)
	for i, name := range names {
		m := &box{n: i + 1, name: name, on: true, installed: 1, person: strings.HasPrefix(name, "person"), platform: name == "platform"}
		m.updater.there = name != "nas" || c.r.IntN(2) == 0
		c.machines = append(c.machines, m)
		c.Join(t, name, name)
		c.report(m)
	}
	c.Exec(t, `INSERT INTO agent_update (node_id, asked_at, installed, platform_host, wanted_build, wanted_at, updater)
		VALUES ($1, $2, $3, true, $3, $2, 'agent')`, testkit.ID(1), c.Clock.Now(), testkit.Build(version(1)))
	c.Gateway(t, "gateway")
	c.services = []*nodes.Nodes{c.serve()}
	return c
}

func (c *chaos) report(m *box) {
	m.reports = m.installed
	c.Exec(c.t, "UPDATE node SET last_contact_at = $2, agent_version = $3, reported_at = $2, listen_port = 27812 WHERE id = $1", testkit.ID(m.n), c.Clock.Now(), version(m.installed))
}

func (c *chaos) once(every int) bool { return !c.calm && c.r.IntN(every) == 0 }

// ask is a question, with the checks of each answer.
func (c *chaos) ask(m *box, proven bool) (out apigen.AgentUpdate, ok bool) {
	if c.away > 0 {
		return out, false
	}
	service := c.services[c.r.IntN(len(c.services))]
	newest, body := releaseOf(c.newest), nodes.UpdateAsk{Installed: testkit.Build(version(m.installed)), Proven: proven}
	if proven {
		body.Failed = m.updater.fail
	}
	var err error
	out, err = service.OwnAgentUpdate(c.t.Context(), nodes.AgentOf(testkit.ID(m.n), keysOf(m.name)), body, &newest)
	if err != nil {
		c.wrong("updater of %s: %v", m.name, err)
	}
	reason := ""
	if out.Reason != nil {
		reason = *out.Reason
	}
	c.say("updater of %s has %d (proven %t, failed %t): %s %s", m.name, m.installed, proven, body.Failed != nil, out.State, reason)
	if strings.Contains(reason, "person-") {
		c.wrong("%s waits for a computer", m.name)
	}
	if out.State != apigen.AgentUpdateStateInstall {
		if proven {
			m.heard = c.minute()
		}
		return out, true
	}

	c.offers++
	switch {
	case !proven:
		c.wrong("an offer in the middle of an update")
	case *out.Build != newest.Build:
		c.wrong("another build is offered")
	case m.updater.fail != nil && c.stopped == c.newest && !m.person && !m.updater.fail.OfferedAt.Equal(*out.OfferedAt):
		c.wrong("a new offer after a failure, without an admin")
	case c.stopped == c.newest && (m.updater.fail == nil || !m.updater.fail.OfferedAt.Equal(*out.OfferedAt)):
		c.wrong("%s goes on after a failure", m.name)
	case m.person && m.failedBuild == c.newest && (m.updater.fail == nil || !m.updater.fail.OfferedAt.Equal(*out.OfferedAt)) && c.minute()-m.failedAt < 24*60:
		c.wrong("%s gets the build again that has failed", m.name)
	}
	for _, x := range c.machines {
		if x == m || x.person || m.person && x.skipped {
			continue
		}
		if x.updater.job != nil && x.on && !x.skipped && c.minute()-x.heard < 15 {
			c.wrong("%s and %s update at the same time", m.name, x.name)
		}
	}
	m.heard = c.minute()
	return out, true
}

// turn is a minute of the updater.
func (c *chaos) turn(m *box) {
	p := &m.updater
	if !p.there {
		return
	}
	now := c.minute()
	if j := p.job; j != nil {
		if j.left == j.check {
			m.installed = j.build
			c.ask(m, false)
		}
		if j.left--; j.left > 0 {
			return
		}
		switch x := c.r.IntN(20); {
		case !c.calm && x < 3:
			c.failed(m, p, j)
		case !c.calm && x < 5: // nobody knows: it is tried again
			m.installed = j.before
			p.job, p.next = nil, now
		default:
			m.installed = j.build
			c.say("%s has installed %d", m.name, j.build)
			p.job, p.next = nil, now
		}
		return
	}
	if now < p.next {
		return
	}
	p.next = now + 5
	out, ok := c.ask(m, true)
	if !ok {
		p.next = now + 1 + c.r.IntN(30)
		return
	}
	if out.State != apigen.AgentUpdateStateInstall || p.fail != nil && p.fail.OfferedAt.Equal(*out.OfferedAt) {
		return
	}
	p.fail, p.job = nil, &job{build: c.newest, before: m.installed, at: *out.OfferedAt, left: 1 + c.r.IntN(12)}
	p.job.check = 1 + c.r.IntN(p.job.left)
	if m.person {
		m.offeredAfterFailure = now
	}
}

// failed puts the old one back, and tells it at once.
func (c *chaos) failed(m *box, p *party, j *job) {
	m.installed = j.before
	p.job, p.fail = nil, &apigen.AgentUpdateFailure{OfferedAt: j.at, Reason: "it did not stay up"}
	c.say("%s has failed with %d", m.name, j.build)
	if _, ok := c.ask(m, true); !ok {
		p.next = c.minute() + 1
	}
	if m.person && m.failedBuild != j.build {
		m.failedAt, m.failedBuild = c.minute(), j.build
	} else if m.person && m.offeredAfterFailure > m.failedAt {
		m.failedAt = c.minute()
	}
}

func (c *chaos) sees() apigen.AgentRollout {
	newest := releaseOf(c.newest)
	out, err := c.services[len(c.services)-1].AgentRollout(c.t.Context(), &newest)
	if err != nil {
		c.t.Fatal(err)
	}
	if out.StoppedBy != nil && strings.HasPrefix(out.StoppedBy.Node.Target, "person") {
		c.wrong("a computer has stopped it")
	}
	return out
}

func (c *chaos) step() {
	c.Clock.Add(time.Minute)
	if c.away = max(0, c.away-1); c.once(400) {
		c.away = 1 + c.r.IntN(50)
	}
	switch {
	case c.once(150):
		next := c.latest + 1
		if c.r.IntN(6) == 0 {
			next = max(1, c.newest-1) // the service is put back
		}
		c.newest, c.latest = next, max(c.latest, next)
		c.stopped = 0
		for _, m := range c.machines {
			m.skipped = false
		}
		c.say("build %d", c.newest)
	case c.once(200): // it starts anew
		c.services = []*nodes.Nodes{c.serve()}
	}
	if c.once(30) || c.calm {
		if out := c.sees(); out.State == apigen.AgentRolloutStateStopped {
			newest, skip := releaseOf(c.newest), !c.calm && c.r.IntN(2) == 0
			if _, err := c.services[len(c.services)-1].RetryAgentRollout(c.t.Context(), &newest, skip, "an admin"); err != nil {
				c.wrong("%v", err)
			}
			c.stopped = 0
			for _, m := range c.machines {
				if m.name == out.StoppedBy.Node.Target {
					m.skipped = skip
				}
			}
			c.say("retry of %s, skip %t", out.StoppedBy.Node.Target, skip)
		}
	}
	for _, i := range c.r.Perm(len(c.machines)) {
		m := c.machines[i]
		switch {
		case c.once(300):
			m.on = !m.on
			c.say("%s is on: %t", m.name, m.on)
		case !m.on && c.once(60):
			m.on = true
			c.say("%s is back", m.name)
		case m.on && c.once(900) && m.updater.job == nil: // it joins anew, as another machine
			c.Join(c.t, m.name, m.name)
			*m = box{n: m.n, name: m.name, person: m.person, platform: m.platform, on: true, installed: m.installed,
				updater: party{there: m.updater.there}}
			c.say("%s has joined anew", m.name)
			c.stopped = 0
		case c.once(500) && m.updater.job == nil: // a person switches it off, or on
			m.updater.there = !m.updater.there
			c.say("the updater of %s is there: %t", m.name, m.updater.there)
		}
		if !m.on {
			continue
		}
		if (c.minute()+m.n)%3 == 0 {
			c.report(m)
		}
		c.turn(m)
	}
	// What the service was told by whoever updates the node counts, and no more: it stops the rest.
	if out := c.sees(); out.StoppedBy != nil && out.StoppedBy.Reason == "it did not stay up" {
		c.stopped = c.newest
	}
}

// Whatever comes in whatever order: one node after the other, and a failure stops the nodes and nothing else. In the end, when
// all is well again, each machine with an updater gets the newest build.
func TestNeverTwoUpdatersAndNeverNone(t *testing.T) {
	seeds, from := 3, 1
	if text := os.Getenv("NODES_CHAOS"); text != "" { // "first-count", for more of them
		first, count, _ := strings.Cut(text, "-")
		from, _ = strconv.Atoi(first)
		seeds, _ = strconv.Atoi(count)
	}
	given := 0
	for seed := from; seed < from+seeds; seed++ {
		t.Run(strconv.Itoa(seed), func(t *testing.T) {
			c := newChaos(t, uint64(seed))
			for range 1200 {
				c.step()
			}
			given += c.offers
			c.calm, c.away = true, 0
			c.latest++
			c.newest = c.latest
			c.stopped = 0
			c.say("calm: build %d", c.newest)
			for _, m := range c.machines {
				m.on, m.skipped = true, false
			}
			behind := func(m *box) bool { return m.installed != c.newest && m.updater.there }
			for range 1700 {
				if c.step(); !slices.ContainsFunc(c.machines, behind) {
					break
				}
			}
			if i := slices.IndexFunc(c.machines, behind); i >= 0 {
				c.wrong("%s is never updated: %+v", c.machines[i].name, *c.machines[i])
			}
		})
	}
	t.Logf("offers: %d", given)
	if given == 0 {
		t.Errorf("nothing was tried")
	}
}

// The note of when an updater asked last is only shown (nodes-85). The same story is played with it and without it, and each question gets the same answer.
func TestTheNoteOfAQuestionChangesNoOffer(t *testing.T) {
	play := func(seed uint64, noted bool) (story []string, rows string, offers int) {
		c := newChaos(t, seed)
		if !noted {
			c.Exec(t, "CREATE FUNCTION forget() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NULL; END'")
			c.Exec(t, "CREATE TRIGGER forget BEFORE INSERT ON agent_updater_question FOR EACH ROW EXECUTE FUNCTION forget()")
		}
		for range 1200 {
			c.step()
		}
		var notes int
		if err := c.Pool.QueryRow(t.Context(), "SELECT (SELECT count(*) FROM agent_updater_question), (SELECT string_agg(u::text, E'\n' ORDER BY node_id) FROM agent_update u)").
			Scan(&notes, &rows); err != nil {
			t.Fatal(err)
		}
		if noted != (notes > 0) {
			t.Fatalf("seed %d: %d notes", seed, notes)
		}
		return c.story, rows, c.offers
	}
	given := 0
	for seed := uint64(1); seed <= 3; seed++ {
		with, rows, offers := play(seed, true)
		without, before, _ := play(seed, false)
		for i := range min(len(with), len(without)) {
			if with[i] != without[i] {
				t.Fatalf("seed %d: with the note\n%s\nand without it\n%s", seed, with[i], without[i])
			}
		}
		if len(with) != len(without) || rows != before {
			t.Fatalf("seed %d: %d and %d lines, with\n%s\nand without\n%s", seed, len(with), len(without), rows, before)
		}
		given += offers
	}
	if given == 0 {
		t.Errorf("nothing was tried")
	}
}
