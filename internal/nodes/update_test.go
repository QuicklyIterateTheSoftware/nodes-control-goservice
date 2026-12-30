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

// chaos is a network whose machines, updaters, runners and control service do whatever comes, minute by minute. It knows what is really going on at each
// machine, which the service has to work out from the questions.
type chaos struct {
	*testkit.Env
	t    *testing.T
	r    *rand.Rand
	seed uint64
	// services are the tasks that answer: two for a while after a change of the setting, as a deployment starts the new one first.
	services []*nodes.Nodes
	own      bool // the setting of the newest one
	both     int  // minutes with two tasks
	away     int  // minutes without an answer
	newest   int  // the build that the service offers
	latest   int  // of all
	machines []*box
	stopped  int // the build whose failure was told, 0 for none
	calm     bool
	story    []string
	offers   map[string]int
}

type box struct {
	n                                int
	name                             string
	person                           bool // the computer of one
	platform                         bool
	on, gone                         bool
	installed                        int
	reports                          int // the version that its agent last reported
	saysPlatform                     bool
	skipped                          bool
	runner, updater                  party
	readAt, read                     int // the runner reads the installed build every 30 minutes
	heard                            int // when its updater was last answered
	failedAt                         int // of a computer: when it told of the failure of failedBuild
	failedBuild, offeredAfterFailure int
}

// party is the runner of a machine, or its own updater.
type party struct {
	there bool
	next  int
	job   *job
	fail  *apigen.AgentUpdateFailure
}

// job is an update that is going on.
type job struct {
	build    int
	before   int // what comes back
	at       time.Time
	left     int // minutes
	check    int // the minute at which the new program asks
	watching int // the runner waits for the report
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

func (c *chaos) serve(own bool) *nodes.Nodes {
	return nodes.New(&nodes.Nodes{Pool: c.Pool, Targets: c.System, Network: nodes.Default, Domain: testkit.Domain, Now: c.Clock.Now, Random: c.Random, Log: c.Nodes.Log,
		Announce: c.Nodes.Announce, Changed: c.Nodes.Changed, DeviceRemoved: c.Nodes.DeviceRemoved, Happened: c.Nodes.Happened, EndKey: c.Nodes.EndKey,
		OwnUpdates: own, Personal: func(m store.Node) bool { return strings.HasPrefix(m.TargetName, "person") }})
}

func newChaos(t *testing.T, seed uint64) *chaos {
	c := &chaos{Env: testkit.Start(t), t: t, r: rand.New(rand.NewPCG(seed, 17)), seed: seed, newest: 1, latest: 1, offers: map[string]int{}}
	names := []string{"platform", "nas", "gateway", "person-a", "laptop", "person-b"}
	c.Sync(t, names...)
	for i, name := range names {
		m := &box{n: i + 1, name: name, on: true, installed: 1, read: 1, person: strings.HasPrefix(name, "person"), platform: name == "platform"}
		m.runner.there, m.updater.there = !m.person && name != "laptop" || c.r.IntN(3) == 0, name != "nas" || c.r.IntN(2) == 0
		c.machines = append(c.machines, m)
		c.Join(t, name, name)
		c.report(m)
	}
	c.Gateway(t, "gateway")
	c.own = c.r.IntN(2) == 0
	c.services = []*nodes.Nodes{c.serve(c.own)}
	return c
}

func (c *chaos) report(m *box) {
	m.reports = m.installed
	c.Exec(c.t, "UPDATE node SET last_contact_at = $2, agent_version = $3, reported_at = $2, listen_port = 27812 WHERE id = $1", testkit.ID(m.n), c.Clock.Now(), version(m.installed))
}

func (c *chaos) once(every int) bool { return !c.calm && c.r.IntN(every) == 0 }

// ask is a question, with the checks of each answer.
func (c *chaos) ask(m *box, own, proven bool) (out apigen.AgentUpdate, ok bool) {
	p, other, who := &m.runner, &m.updater, "runner"
	installed := m.read
	if own {
		p, other, who, installed = other, p, "updater", m.installed
	}
	if c.away > 0 {
		return out, false
	}
	service := c.services[c.r.IntN(len(c.services))]
	newest, body := releaseOf(c.newest), nodes.UpdateAsk{Installed: testkit.Build(version(installed)), PlatformHost: m.platform, Proven: proven}
	if proven {
		body.Failed = p.fail
	}
	var err error
	if own {
		out, err = service.OwnAgentUpdate(c.t.Context(), nodes.AgentOf(testkit.ID(m.n), keysOf(m.name)), body, &newest)
	} else {
		out, err = service.AgentUpdate(c.t.Context(), testkit.ID(m.n), body, newest)
		m.saysPlatform = m.platform
	}
	if err != nil {
		c.wrong("%s of %s: %v", who, m.name, err)
	}
	reason := ""
	if out.Reason != nil {
		reason = *out.Reason
	}
	c.say("%s of %s has %d (proven %t, failed %t): %s %s", who, m.name, installed, proven, body.Failed != nil, out.State, reason)
	if strings.Contains(reason, "person-") {
		c.wrong("%s waits for a computer", m.name)
	}
	var platform *bool
	if err := c.Pool.QueryRow(c.t.Context(), "SELECT (SELECT platform_host FROM agent_update WHERE node_id = $1)", testkit.ID(m.n)).Scan(&platform); err != nil {
		c.t.Fatal(err)
	}
	if platform != nil && *platform != m.saysPlatform || platform == nil && m.saysPlatform {
		c.wrong("the platform host is %v, and the runner says %t", platform, m.saysPlatform)
	}
	if out.State != apigen.AgentUpdateStateInstall {
		if own && proven || !own {
			m.heard = c.minute()
		}
		return out, true
	}

	c.offers[who]++
	runners := !service.OwnUpdates
	switch {
	case !proven:
		c.wrong("an offer in the middle of an update")
	case own && runners:
		c.wrong("an offer to an updater while the runners update")
	case other.job != nil:
		c.wrong("both updaters of %s are at it", m.name)
	case *out.Build != newest.Build:
		c.wrong("another build is offered")
	case p.fail != nil && c.stopped == c.newest && !m.person && !p.fail.OfferedAt.Equal(*out.OfferedAt):
		c.wrong("a new offer after a failure, without an admin")
	case c.stopped == c.newest && (p.fail == nil || !p.fail.OfferedAt.Equal(*out.OfferedAt)):
		c.wrong("%s goes on after a failure", m.name)
	case m.person && m.failedBuild == c.newest && (p.fail == nil || !p.fail.OfferedAt.Equal(*out.OfferedAt)) && c.minute()-m.failedAt < 24*60:
		c.wrong("%s gets the build again that has failed", m.name)
	}
	for _, x := range c.machines {
		if x == m || x.person || m.person && x.skipped {
			continue
		}
		for _, q := range []*party{&x.runner, &x.updater} {
			// Whoever was silent for so long is a failure for the same build. For another one nobody waits for it, and none ever did where a runner updates.
			if q.job != nil && x.on && !x.skipped && c.minute()-x.heard < 15 && (q.job.build == c.newest || !runners) {
				c.wrong("%s and %s update at the same time", m.name, x.name)
			}
		}
	}
	m.heard = c.minute()
	return out, true
}

// turn is a minute of the runner or of the updater.
func (c *chaos) turn(m *box, own bool) {
	p := &m.runner
	if own {
		p = &m.updater
	}
	if !p.there {
		return
	}
	now := c.minute()
	if !own && (p.job != nil || now-m.readAt >= 30) {
		m.read, m.readAt = m.installed, now
	}
	if j := p.job; j != nil {
		if j.watching > 0 {
			out, ok := c.ask(m, false, true)
			switch {
			case ok && (out.State != apigen.AgentUpdateStateCurrent || out.Confirmed):
				p.job = nil
			case ok:
				if j.watching++; j.watching > 3 {
					c.failed(m, p, j)
				}
			}
			return
		}
		if own && j.left == j.check {
			m.installed = j.build
			c.ask(m, true, false)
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
			m.installed, m.read = j.build, j.build
			c.say("%s has installed %d", m.name, j.build)
			if p.job, p.next = nil, now; !own {
				p.job = &job{build: j.build, before: j.before, at: j.at, watching: 1}
			}
		}
		return
	}
	if now < p.next {
		return
	}
	p.next = now + 5
	out, ok := c.ask(m, own, true)
	if !ok {
		if own {
			p.next = now + 1 + c.r.IntN(30)
		}
		return
	}
	if out.State != apigen.AgentUpdateStateInstall || p.fail != nil && p.fail.OfferedAt.Equal(*out.OfferedAt) {
		return
	}
	if !own && m.read != m.installed { // the machine has another program than the runner had read
		m.readAt = now - 30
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
	m.read = m.installed
	p.job, p.fail = nil, &apigen.AgentUpdateFailure{OfferedAt: j.at, Reason: "it did not stay up"}
	own := p == &m.updater
	c.say("%s has failed with %d", m.name, j.build)
	if _, ok := c.ask(m, own, true); !ok {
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
	if c.both--; c.both <= 0 {
		c.services = c.services[len(c.services)-1:]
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
	case c.once(200):
		c.own, c.both = !c.own, 1+c.r.IntN(12)
		c.services = append(c.services, c.serve(c.own))
		c.say("own updates %t", c.own)
	case c.once(200): // it starts anew
		c.services = []*nodes.Nodes{c.serve(c.own)}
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
		case m.on && c.once(900) && m.runner.job == nil && m.updater.job == nil: // it joins anew, as another machine
			c.Join(c.t, m.name, m.name)
			*m = box{n: m.n, name: m.name, person: m.person, platform: m.platform, on: true, installed: m.installed, read: m.installed,
				runner: party{there: m.runner.there}, updater: party{there: m.updater.there}}
			c.say("%s has joined anew", m.name)
			c.stopped = 0
		case c.once(500) && m.updater.job == nil: // a person switches it off, or on
			m.updater.there = !m.updater.there
			c.say("the updater of %s is there: %t", m.name, m.updater.there)
		case c.once(500) && m.runner.job == nil && !m.person:
			m.runner.there = !m.runner.there
			c.say("the runner of %s is there: %t", m.name, m.runner.there)
		}
		if !m.on {
			continue
		}
		if (c.minute()+m.n)%3 == 0 {
			c.report(m)
		}
		first := c.r.IntN(2) == 0
		c.turn(m, first)
		c.turn(m, !first)
	}
	// What the service was told by whoever updates the node counts, and no more: it stops the rest.
	if out := c.sees(); out.StoppedBy != nil && out.StoppedBy.Reason == "it did not stay up" {
		c.stopped = c.newest
	}
}

// Whatever comes in whatever order: one updater for each node, one node after the other, and a failure stops the nodes and nothing else. In the end, when
// all is well again, each machine that has somebody to update it gets the newest build.
func TestNeverTwoUpdatersAndNeverNone(t *testing.T) {
	seeds, from := 3, 1
	if text := os.Getenv("NODES_CHAOS"); text != "" { // "first-count", for more of them
		first, count, _ := strings.Cut(text, "-")
		from, _ = strconv.Atoi(first)
		seeds, _ = strconv.Atoi(count)
	}
	given := map[string]int{}
	for seed := from; seed < from+seeds; seed++ {
		t.Run(strconv.Itoa(seed), func(t *testing.T) {
			c := newChaos(t, uint64(seed))
			for range 1200 {
				c.step()
			}
			for who, n := range c.offers {
				given[who] += n
			}
			c.calm, c.away = true, 0
			c.latest++
			if c.newest = c.latest; c.own != (seed%2 == 0) {
				c.own = !c.own
				c.services = append(c.services, c.serve(c.own))
			}
			c.stopped = 0
			c.say("calm: build %d, own updates %t", c.newest, c.own)
			for _, m := range c.machines {
				m.on, m.skipped = true, false
			}
			behind := func(m *box) bool { return m.installed != c.newest && (m.runner.there || m.updater.there && c.own) }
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
	t.Logf("offers: %v", given)
	if given["runner"] == 0 || given["updater"] == 0 {
		t.Errorf("nothing was tried: %v", given)
	}
}

// The note of when an updater asked last is only shown (nodes-85). The same story is played with it and without it, and each question gets the same answer.
func TestTheNoteOfAQuestionChangesNoOffer(t *testing.T) {
	play := func(seed uint64, noted bool) (story []string, rows string, offers map[string]int) {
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
	given := map[string]int{}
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
		for who, n := range offers {
			given[who] += n
		}
	}
	if given["runner"] == 0 || given["updater"] == 0 {
		t.Errorf("nothing was tried: %v", given)
	}
}
