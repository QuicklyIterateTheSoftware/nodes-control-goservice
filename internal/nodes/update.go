package nodes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	// lately is how long a node counts as present after a question of its runner or its updater, or a call of its agent. Both ask
	// every 5 minutes.
	lately = 15 * time.Minute
	// stalled is after how long an update that nobody explains counts as failed. An updater that asks between its tries or while waiting for release steps has longer: atMost.
	stalled = 15 * time.Minute
	// handover is how long only the other updater has to ask without a pause before it takes over a node from a silent one.
	handover = time.Hour
	// atMost is longer than any update takes, from the offer until its last word, including up to 2 hours waiting for running release steps and all of its tries.
	atMost = 3 * time.Hour
	// refusedFor is the longest pause of an updater after it was refused, as by a service without this door, and a question on top.
	refusedFor = 35 * time.Minute
	// personalAgain is after how long a computer of a person gets a build again that has failed there.
	personalAgain = 24 * time.Hour
)

// The two that can update the agent of a node: the runner of qits-system, and the agent's own updater. Only one of them gets offers, never both.
const (
	byRunner = "runner"
	byAgent  = "agent"
)

// ErrNotStopped is of a retry with nothing to try again.
var ErrNotStopped = refusal("not-stopped", "no node has stopped the update of the agents")

// Release is the release of the agent that this service offers: the newest one with the agent that was built with the
// service (internal/programs). Its build is the same in every release that does not change the agent.
type Release struct{ Version, Build string }

// UpdateAsk is what the runner of a node says of its machine: the build that is installed there, whether it is the
// platform's own machine, and the offer that it could not carry out. Whoever asks is at no update, or waits for the new agent to report.
type UpdateAsk struct {
	Installed    string
	PlatformHost bool // only the runner knows
	Failed       *apigen.AgentUpdateFailure
	// Waiting is what the agent's own updater waits for before installing an offered build, and since when.
	Waiting *apigen.AgentUpdateWait
	// Proven is false for a question of the agent's own updater, or of a new program, in the middle of an update.
	Proven bool

	own bool // it is the agent's own updater
}

func (a UpdateAsk) by() string {
	if a.own {
		return byAgent
	}
	return byRunner
}

// rollout is the update of all nodes to the build that this service offers, which is called the newest here. They update one
// after the other, the gateways after the rest and the platform host last. A node that was told to install a build holds up all others until its agent has reported
// from there. So the first failure ends it for all, until there is another build or an admin says to try again.
//
// The computers of people come after all nodes that are present. They wait for nobody else, and nobody waits for them, whatever they report.
//
// An admin can also skip that node: then the others go on, and it comes after all of them, as if it had not been told yet.
//
// A node with the agent of a later release keeps it, and nobody waits for it: the service was put back to an earlier
// release, whose fault may be the service's alone, and each change of the agent restarts the network of the node.
type rollout struct {
	newest  Release
	now     time.Time
	nodes   []store.Node // that have joined, in their order
	rows    map[string]store.AgentUpdate
	behind  map[string]store.AgentUpdateBehind
	gateway map[string]bool

	ownUpdates bool
	personal   func(store.Node) bool
}

func (n *Nodes) personal(m store.Node) bool { return n.Personal != nil && n.Personal(m) }

func (n *Nodes) readRollout(ctx context.Context, q *store.Queries, newest Release, now time.Time) (*rollout, error) {
	all, err := q.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	all = slices.DeleteFunc(all, isPublicEndpoint)
	rows, err := q.ListAgentUpdates(ctx)
	if err != nil {
		return nil, err
	}
	behind, err := q.ListAgentUpdateBehind(ctx)
	if err != nil {
		return nil, err
	}
	public, err := publicAddresses(ctx, q)
	if err != nil {
		return nil, err
	}
	r := &rollout{
		newest:     newest,
		now:        now,
		rows:       map[string]store.AgentUpdate{},
		behind:     map[string]store.AgentUpdateBehind{},
		gateway:    map[string]bool{},
		ownUpdates: n.OwnUpdates,
		personal:   n.personal,
	}
	for _, row := range rows {
		r.rows[row.NodeID] = row
	}
	for _, row := range behind {
		r.behind[row.NodeID] = row
	}
	for _, p := range public {
		r.gateway[p.NodeID] = true
	}
	r.nodes = slices.DeleteFunc(all, func(m store.Node) bool { return m.Address == nil })
	r.sort()
	return r, nil
}

func (r *rollout) rank(m store.Node) int {
	switch {
	case r.rows[m.ID].PlatformHost:
		return 2
	case r.gateway[m.ID]:
		return 1
	}
	return 0
}

// current reports whether a node has the newest build (or a later one) and is not still under an update.
func (r *rollout) current(m store.Node) bool {
	row, ok := r.rows[m.ID]
	return ok && !r.under(m) && (row.Installed == r.newest.Build || r.later(m) && !watched(row, m))
}

// eligibleCanary reports whether a non-personal node is a live, non-skipped candidate that can prove
// the newest build before higher-rank nodes receive it.
func (r *rollout) eligibleCanary(m store.Node) bool {
	if r.personal(m) || r.skipped(m) || r.current(m) {
		return false
	}
	return r.asks(m) || r.under(m) ||
		m.LastContactAt != nil && r.now.Sub(*m.LastContactAt) < lately && older(deref(m.AgentVersion), r.newest.Version)
}

// canarySatisfied reports whether the canary guard for a node of the given rank is satisfied:
// ordinary (0) is always satisfied; gateway (1) requires an ordinary non-personal node to be current
// or none to be eligible/asking; platform host (2) requires a non-platform-host non-personal node
// to be current or none to be eligible/asking.
func (r *rollout) canarySatisfied(rank int) bool {
	if rank == 0 {
		return true
	}
	hasCandidate := false
	for _, m := range r.nodes {
		if r.personal(m) || r.rank(m) >= rank {
			continue
		}
		if r.current(m) {
			return true
		}
		if r.eligibleCanary(m) {
			hasCandidate = true
		}
	}
	return !hasCandidate
}

// deferred reports whether a node recently yielded its offer while waiting for release steps.
func (r *rollout) deferred(m store.Node) bool {
	b, ok := r.behind[m.ID]
	return ok && b.DeferredAt != nil && r.now.Sub(*b.DeferredAt) < lately
}

// otherEligible reports another non-personal, non-skipped, non-deferred node that is behind, asking,
// and eligible to take the offer right now (respecting the canary guard), or nil if none.
func (r *rollout) otherEligible(selfID string) *store.Node {
	for i, m := range r.nodes {
		if m.ID == selfID || r.personal(m) || r.skipped(m) || r.deferred(m) || r.under(m) || r.busy(m) {
			continue
		}
		if !r.asks(m) {
			continue
		}
		if r.rows[m.ID].Installed == r.newest.Build || r.later(m) {
			continue
		}
		if m.AgentVersion == nil && r.now.Sub(*m.JoinedAt) < lately {
			continue
		}
		if !r.canarySatisfied(r.rank(m)) {
			continue
		}
		return &r.nodes[i]
	}
	return nil
}

func (r *rollout) sort() {
	canary := [3]bool{true, r.canarySatisfied(1), r.canarySatisfied(2)}
	bucket := func(m store.Node) int {
		switch {
		case r.personal(m):
			return 5
		case r.skipped(m):
			return 4
		case r.current(m):
			return 3
		}
		rank := r.rank(m)
		if !canary[rank] {
			return rank
		}
		return 0
	}
	cmpBool := func(a, b bool) int {
		if a == b {
			return 0
		}
		if !a {
			return -1
		}
		return 1
	}
	slices.SortFunc(r.nodes, func(a, b store.Node) int {
		ba, bb := bucket(a), bucket(b)
		if c := cmp.Compare(ba, bb); c != 0 {
			return c
		}
		switch ba {
		case 3:
			return cmp.Or(cmp.Compare(r.rank(a), r.rank(b)), a.Address.Compare(*b.Address))
		case 4: // the one that failed last comes last, or it would hold up the other skipped ones for ever
			return cmp.Or(r.rows[a.ID].SkippedAt.Compare(*r.rows[b.ID].SkippedAt), a.Address.Compare(*b.Address))
		case 5:
			return a.Address.Compare(*b.Address)
		default:
			return cmp.Or(
				cmpBool(r.deferred(a), r.deferred(b)),
				compareVersion(deref(a.AgentVersion), deref(b.AgentVersion)),
				cmp.Compare(r.rank(a), r.rank(b)),
				a.Address.Compare(*b.Address),
			)
		}
	})
}

// under reports whether a node was told to install the newest build and has not come back with it. With a problem of its runner it never has: the new
// agent may be installed and start again and again, and it reports each time. Nobody waits for the report of an agent that was silent before.
func (r *rollout) under(m store.Node) bool { return under(r.rows[m.ID], m, r.newest) }

func under(row store.AgentUpdate, m store.Node, newest Release) bool {
	return row.OfferedBuild != nil && *row.OfferedBuild == newest.Build && !later(row, m, newest) &&
		(row.Installed != newest.Build || row.Problem != nil || !row.Silent && older(deref(m.AgentVersion), deref(row.OfferedVersion)))
}

// later reports whether a node has the agent of a later release than the one of this service: its agent has reported it, or
// the service of that release told the node to install it.
func (r *rollout) later(m store.Node) bool {
	row, ok := r.rows[m.ID]
	return ok && later(row, m, r.newest)
}

func later(row store.AgentUpdate, m store.Node, newest Release) bool {
	return row.Installed != newest.Build && (older(newest.Version, deref(m.AgentVersion)) ||
		row.OfferedBuild != nil && *row.OfferedBuild == row.Installed && older(newest.Version, *row.OfferedVersion))
}

// owner is who was given the last offer. The service before nodes-17 gives offers to runners only, and does not say so.
func owner(row store.AgentUpdate) string {
	if row.OfferedAt != nil && row.OwnOfferedAt != nil && row.OwnOfferedAt.Equal(*row.OfferedAt) {
		return byAgent
	}
	return byRunner
}

// pending reports whether whoever was given the last offer may be at it: it has told neither of the new build nor of a failure. A runner also puts the old
// agent back when the new one does not report here. The own updater names a new build only when nothing can follow any more.
func pending(row store.AgentUpdate, m store.Node) bool {
	return row.OfferedBuild != nil && row.Problem == nil && (row.Installed != *row.OfferedBuild || watched(row, m))
}

// watched reports whether a runner has installed what it was offered, and waits for the report of the new agent.
func watched(row store.AgentUpdate, m store.Node) bool {
	return installedBy(row, byRunner) && !row.Silent && older(deref(m.AgentVersion), *row.OfferedVersion)
}

// installedBy reports whether the last offer was the one of by, and is installed.
func installedBy(row store.AgentUpdate, by string) bool {
	return row.OfferedBuild != nil && row.Problem == nil && row.Installed == *row.OfferedBuild && owner(row) == by
}

// busy reports whether a node may be at an update to another build than the newest. Between two releases of the service it can be, and the next node waits
// until its updater has asked again. A machine that was off goes on when it is back, and there the other one of the two may ask first. While the runners
// update, it is as it was before nodes-17: nobody waits for that.
func (r *rollout) busy(m store.Node) bool {
	row := r.rows[m.ID]
	heard := row.AskedAt
	if row.AloneSince != nil && row.AloneSince.After(heard) {
		heard = *row.AloneSince
	}
	gone := row.SkippedAt != nil && !heard.After(*row.SkippedAt) // the others were to go on without it, and it has not been back since
	return r.ownUpdates && pending(row, m) && *row.OfferedBuild != r.newest.Build && !gone && r.now.Sub(heard) < lately
}

// rests reports whether the newest build has failed on the computer of a person within a day. Another build may have been offered there since.
func (r *rollout) rests(m store.Node) bool {
	row := r.rows[m.ID]
	return r.personal(m) && row.FailedBuild != nil && *row.FailedBuild == r.newest.Build && row.Installed != r.newest.Build &&
		r.now.Sub(*row.FailedAt) < personalAgain
}

// skipped reports whether the others go on without a node that was told to install the newest build.
func (r *rollout) skipped(m store.Node) bool { return r.under(m) && r.rows[m.ID].SkippedAt != nil }

// asks reports whether the updater of a node has asked lately, and can get an offer: a node without a runner gets none while only the runners do.
func (r *rollout) asks(m store.Node) bool {
	row, ok := r.rows[m.ID]
	return ok && r.now.Sub(row.AskedAt) < lately && (r.ownUpdates || row.Updater == byRunner)
}

// patience is how long the others wait for the first question about a build from a node whose agent is there.
func (r *rollout) patience(m store.Node) time.Duration {
	if r.ownUpdates && r.rows[m.ID].Updater == byAgent {
		return refusedFor
	}
	return lately
}

// holder is the node that holds up all others, with the reason when it has failed.
func (r *rollout) holder() (_ *store.Node, failed string) {
	for i, m := range r.nodes {
		if r.personal(m) || !r.under(m) || r.skipped(m) {
			continue
		}
		return &r.nodes[i], r.fault(m)
	}
	return nil, ""
}

// fault is why the update of a node that is under one has failed, "" as long as it has not.
func (r *rollout) fault(m store.Node) string {
	row := r.rows[m.ID]
	since, quiet := r.now.Sub(*row.OfferedAt), r.now.Sub(row.AskedAt)
	const silent = "the new agent is installed, but has not reported here"
	switch own := owner(row) == byAgent; {
	case row.Problem != nil:
		return *row.Problem
	case since < stalled:
		return ""
	case quiet >= lately:
		who := "runner"
		if own {
			who = "updater"
		}
		return "its " + who + " has not asked since " + row.AskedAt.UTC().Format(time.RFC3339)
	case row.Installed == r.newest.Build:
		return silent
	case own && row.Updater == byAgent && since < atMost: // it asks between its tries or while waiting for release steps
		return ""
	case own:
		return "its updater has not installed the new agent"
	}
	return "its runner has not installed the new agent"
}

// AgentUpdate says to the runner of a node what to do about the agent there.
func (n *Nodes) AgentUpdate(ctx context.Context, target string, ask UpdateAsk, newest Release) (out apigen.AgentUpdate, err error) {
	ask.own, ask.Proven = false, true
	return n.update(ctx, ask, newest, func(t *tx) (store.Node, error) {
		self, err := find(ctx, t.Queries, target)
		if err == nil {
			if err = requireOrdinaryNode(self); err != nil {
				return self, err
			}
			if self.Address == nil {
				err = ErrUnknownNode
			}
		}
		return self, err
	})
}

// OwnAgentUpdate says to the updater of an agent what to do about the program that it was installed with. Without a release to offer, nil, it waits like for
// anything else: a refusal would make it ask less often.
func (n *Nodes) OwnAgentUpdate(ctx context.Context, agent Agent, ask UpdateAsk, newest *Release) (apigen.AgentUpdate, error) {
	ask.own, ask.PlatformHost = true, false
	who := func(t *tx) (store.Node, error) {
		self, err := find(ctx, t.Queries, agent.id)
		if errors.Is(err, ErrUnknownNode) || err == nil && (self.Address == nil || keysOf(self) != agent.keys) {
			err = ErrAgentRefused // since the token was checked
		}
		if err == nil {
			// Only for people to see. It decides nothing, so it is kept apart from what hear reads.
			err = t.PutUpdaterQuestion(ctx, store.PutUpdaterQuestionParams{NodeID: self.ID, AskedAt: n.now()})
		}
		return self, err
	}
	if newest != nil {
		return n.update(ctx, ask, *newest, who)
	}
	if err := ask.valid(); err != nil {
		return apigen.AgentUpdate{}, err
	}
	err := n.write(ctx, func(t *tx) error {
		self, err := who(t)
		if err != nil {
			return err
		}
		return t.ClearAgentUpdateWait(ctx, self.ID)
	})
	return toWait("the control service has not found the agent that was built with it"), err
}

func (a UpdateAsk) valid() error {
	if a.Failed != nil && !printable(a.Failed.Reason, maxProblem) {
		return Invalid("a reason is one line of at most %d characters", maxProblem)
	}
	if a.Waiting != nil {
		if !printable(a.Waiting.Reason, maxProblem) {
			return Invalid("a wait reason is one line of at most %d characters", maxProblem)
		}
		if a.Waiting.Since.IsZero() {
			return Invalid("a wait has no start time")
		}
	}
	return nil
}

func toWait(why string, args ...any) apigen.AgentUpdate {
	reason := fmt.Sprintf(why, args...)
	return apigen.AgentUpdate{State: apigen.AgentUpdateStateWait, Confirmed: false, Reason: &reason,
		Version: nil, Build: nil, Sha256: nil, OfferedAt: nil, ExpectReport: false}
}

func isCurrent(confirmed bool) apigen.AgentUpdate {
	return apigen.AgentUpdate{State: apigen.AgentUpdateStateCurrent, Confirmed: confirmed, Reason: nil,
		Version: nil, Build: nil, Sha256: nil, OfferedAt: nil, ExpectReport: false}
}

func (n *Nodes) update(ctx context.Context, ask UpdateAsk, newest Release, who func(*tx) (store.Node, error)) (out apigen.AgentUpdate, err error) {
	if err := ask.valid(); err != nil {
		return out, err
	}
	var stopped *store.Node
	var failed string
	err = n.write(ctx, func(t *tx) error {
		self, err := who(t)
		if err != nil {
			return err
		}
		now := n.now()
		row, other, err := n.asked(ctx, t, self, ask, newest, now)
		if err != nil {
			return err
		}
		setWait := func() error {
			if ask.own && ask.Proven && ask.Waiting != nil && out.State == apigen.AgentUpdateStateInstall {
				return t.SetAgentUpdateWait(ctx, store.SetAgentUpdateWaitParams{NodeID: self.ID, Reason: ask.Waiting.Reason, Since: ask.Waiting.Since.UTC()})
			}
			return t.ClearAgentUpdateWait(ctx, self.ID)
		}
		if other != "" {
			if out = toWait("%s", other); !ask.own && ask.Installed == newest.Build {
				out = isCurrent(true) // the runner has nothing to wait for
			}
			if ask.own && ask.Proven {
				return setWait()
			}
			return nil
		}
		r, err := n.readRollout(ctx, t.Queries, newest, now)
		if err != nil {
			return err
		}
		if ask.Installed == newest.Build && !r.under(self) || r.later(self) {
			if err := t.ClearAgentUpdateBehind(ctx, self.ID); err != nil {
				return err
			}
		} else if ask.Installed != newest.Build && !r.later(self) {
			if err := t.MarkAgentUpdateBehind(ctx, store.MarkAgentUpdateBehindParams{NodeID: self.ID, Since: now}); err != nil {
				return err
			}
		}
		if ask.Installed == newest.Build {
			out = isCurrent(!r.under(self))
			return setWait()
		}
		wait := func(why string, args ...any) error {
			out = toWait(why, args...)
			return setWait()
		}
		if !ask.own && r.later(self) && watched(row, self) {
			// The service was put back in the middle of this update: the runner goes on to watch, and puts an agent back that does not report (nodes-78).
			out = isCurrent(false)
			return setWait()
		}
		if r.later(self) {
			return wait("this node has the agent of a later release than %s, the one of this service, and keeps it", newest.Version)
		}
		if self.AgentVersion == nil && now.Sub(*self.JoinedAt) < lately {
			return wait("the agent of this node has not reported since the node has joined") // it may be a later one, which stays
		}
		holder, why := r.holder()
		if holder != nil && holder.ID != self.ID {
			stopped, failed = holder, why
			return wait("%s was told to install %s and has not come back with it", holder.TargetName, newest.Version)
		}
		if ask.own && ask.Proven && ask.Waiting != nil && holder != nil && holder.ID == self.ID && owner(row) == byAgent && row.Problem == nil {
			if next := r.otherEligible(self.ID); next != nil {
				withdraw(&row)
				if err := t.PutAgentUpdate(ctx, store.PutAgentUpdateParams(row)); err != nil {
					return err
				}
				if err := t.DeferAgentUpdate(ctx, store.DeferAgentUpdateParams{NodeID: self.ID, Since: now, DeferredAt: &now}); err != nil {
					return err
				}
				return wait("yielding to %s while waiting for release steps", next.TargetName)
			}
		}
		for _, m := range r.nodes {
			if m.ID != self.ID && !r.personal(m) && r.busy(m) {
				return wait("%s may still be at the update to %s", m.TargetName, *r.rows[m.ID].OfferedVersion)
			}
		}
		before := r.nodes[:slices.IndexFunc(r.nodes, func(m store.Node) bool { return m.ID == self.ID })]
		if holder != nil {
			before = nil // it has the offer, and all others wait for it: also one before it that was away until now
		}
		for _, m := range before {
			switch {
			case r.personal(m):
			case r.asks(m):
				if r.rows[m.ID].Installed != newest.Build && !r.later(m) {
					return wait("it is the turn of %s", m.TargetName)
				}
			case m.LastContactAt != nil && now.Sub(*m.LastContactAt) < lately && older(deref(m.AgentVersion), newest.Version) &&
				now.Sub(row.WantedAt) < r.patience(m):
				return wait("the %s of %s has not asked yet", map[bool]string{true: "updater", false: "runner"}[r.ownUpdates && r.rows[m.ID].Updater == byAgent], m.TargetName) // it may have none
			}
		}
		switch told := r.under(self); {
		case r.rests(self):
			return wait("%s has failed here, and is tried again after %s", newest.Version, row.FailedAt.Add(personalAgain).UTC().Format(time.RFC3339))
		case told && !r.skipped(self) && owner(row) != ask.by(): // the other one had it, and it has not come to a good end
			return wait("the last update of this node has not worked. `qits nodes update retry` tries again")
		}
		if row.OfferedBuild == nil || *row.OfferedBuild != newest.Build || row.SkippedAt != nil {
			row.OfferedBuild, row.OfferedVersion = &newest.Build, &newest.Version
			offer(&row, now)
			row.Silent = self.LastContactAt == nil || now.Sub(*self.LastContactAt) >= lately
			if err := t.PutAgentUpdate(ctx, store.PutAgentUpdateParams(row)); err != nil {
				return err
			}
			if err := t.ClearAgentUpdateDeferred(ctx, self.ID); err != nil {
				return err
			}
		}
		out = apigen.AgentUpdate{State: apigen.AgentUpdateStateInstall, Version: &newest.Version, Build: &newest.Build,
			Sha256:    nil, // the server has the programs
			OfferedAt: row.OfferedAt, ExpectReport: !row.Silent, Confirmed: false, Reason: nil}
		return setWait()
	})
	if err == nil && failed != "" {
		if _, said := n.stalls.LoadOrStore(stopped.ID+" "+newest.Build, true); !said {
			n.Log.WarnContext(ctx, "the update of the agents has stopped. `qits nodes update retry` tries again, and with --skip the others go on without it",
				"node", stopped.TargetName, "version", newest.Version, "reason", failed)
		}
	}
	return out, err
}

// offer makes a new offer to the one that updates the node, whose time no earlier one of the node has.
func offer(row *store.AgentUpdate, now time.Time) {
	at := now.UTC().Truncate(time.Second)
	if row.OfferedAt != nil && !at.After(*row.OfferedAt) {
		at = row.OfferedAt.Add(time.Second)
	}
	row.OfferedAt, row.Problem, row.SkippedAt, row.OwnOfferedAt = &at, nil, nil, nil
	if row.Updater == byAgent {
		row.OwnOfferedAt = &at
	}
}

// withdraw forgets the last offer.
func withdraw(row *store.AgentUpdate) {
	row.OfferedBuild, row.OfferedVersion, row.OfferedAt, row.OwnOfferedAt, row.Problem, row.SkippedAt, row.Silent = nil, nil, nil, nil, nil, nil, false
}

// asked notes a question. other is "" for the one that updates the node, and else what the other one is told.
func (n *Nodes) asked(ctx context.Context, t *tx, m store.Node, ask UpdateAsk, newest Release, now time.Time) (row store.AgentUpdate, other string, err error) {
	rows, err := t.ListAgentUpdates(ctx)
	if err != nil {
		return row, "", err
	}
	i := slices.IndexFunc(rows, func(r store.AgentUpdate) bool { return r.NodeID == m.ID })
	if i >= 0 {
		row = rows[i]
	} else {
		row.NodeID, row.Updater = m.ID, byRunner
	}
	row, other, keep := n.hear(row, i >= 0, m, ask, newest, now)
	if !keep {
		return row, other, nil
	}
	return row, other, t.PutAgentUpdate(ctx, store.PutAgentUpdateParams(row))
}

// hear works out what a question changes, and who of the two updates the node from now on. That changes only
//
//   - with a question of the one that does it now: whoever asks is at no update, and is told to wait in the same moment;
//   - with a question of the other one, when no offer is open;
//   - and when only the other one has asked for an hour, without a pause: no update takes that long. A machine that was off begins the hour anew, as an
//     update that was cut off goes on then.
//
// An offer that has failed, or that ends in the last way, stops the update as before. The other one does not get it: an admin has to say to try again.
func (n *Nodes) hear(row store.AgentUpdate, known bool, m store.Node, ask UpdateAsk, newest Release, now time.Time) (_ store.AgentUpdate, other string, keep bool) {
	by, runner, itself := ask.by(), "the runner of qits-system updates the agent of this node", "the agent of this node updates itself"
	if !ask.own {
		row.PlatformHost = ask.PlatformHost // nobody else says that
	}
	stays := func() bool { return under(row, m, newest) || later(row, m, newest) }
	if row.Updater != by {
		other = itself
		if ask.own {
			other = runner
			if !n.OwnUpdates || !ask.Proven {
				return row, other, false
			}
		}
		if row.AloneSince == nil || row.OtherAskedAt == nil || now.Sub(*row.OtherAskedAt) >= lately {
			row.AloneSince = &now
		}
		row.OtherAskedAt = &now
		free := ask.own == n.OwnUpdates && (!pending(row, m) || owner(row) == by)
		if ask.own && installedBy(row, byRunner) && now.Sub(row.AskedAt) < lately {
			free = false // the runner may not know yet that the new agent has reported. It hands over with its next question
		}
		if !free && now.Sub(*row.AloneSince) < handover {
			return row, other, true
		}
		if !stays() {
			withdraw(&row)
		}
		row.Updater, row.OtherAskedAt = by, nil
		if last := row.AskedAt; known {
			row.OtherAskedAt = &last
		}
	}
	row.AskedAt, row.AloneSince = now, nil
	if !ask.Proven {
		return row, "the installed program has not proven itself yet", true
	}
	row.Installed = ask.Installed
	if ask.Failed != nil && row.OfferedAt != nil && row.OfferedAt.Equal(ask.Failed.OfferedAt) && owner(row) == by { // not of an earlier offer
		if row.Problem == nil {
			row.FailedBuild, row.FailedAt = row.OfferedBuild, &now
		}
		row.Problem = &ask.Failed.Reason
		if n.personal(m) && row.SkippedAt == nil {
			row.SkippedAt = &now
		}
	}
	if row.WantedBuild != newest.Build {
		row.WantedBuild, row.WantedAt = newest.Build, now
	}
	if !ask.own && watched(row, m) { // the runner may still put the old agent back
		return row, "", true
	}
	switch {
	case ask.own && !n.OwnUpdates:
		other = runner
	case !ask.own && n.OwnUpdates && row.OtherAskedAt != nil && now.Sub(*row.OtherAskedAt) < lately:
		other = itself
	case n.OwnUpdates && pending(row, m) && *row.OfferedBuild != newest.Build:
		withdraw(&row)
		fallthrough
	default:
		return row, "", true
	}
	if !stays() || row.Problem == nil && row.SkippedAt == nil && !later(row, m, newest) {
		withdraw(&row)
	}
	if row.OtherAskedAt != nil { // else there is no runner here
		row.Updater, row.AskedAt, row.OtherAskedAt, row.AloneSince = map[bool]string{true: byRunner, false: byAgent}[ask.own], *row.OtherAskedAt, &now, &now
	}
	return row, other, true
}

// AgentRollout is how far the update is. newest is nil without a release.
func (n *Nodes) AgentRollout(ctx context.Context, newest *Release) (out apigen.AgentRollout, err error) {
	err = n.read(ctx, func(q *store.Queries) error {
		out, err = n.showRollout(ctx, q, newest)
		return err
	})
	return out, err
}

func (n *Nodes) showRollout(ctx context.Context, q *store.Queries, newest *Release) (out apigen.AgentRollout, err error) {
	out = apigen.AgentRollout{State: apigen.AgentRolloutStateUnavailable, Version: nil, Build: nil, StoppedBy: nil, Nodes: []apigen.AgentRolloutNode{},
		Summary: "unavailable: the control service has not found the agent that was built with it, so it offers none"}
	var is Release
	if newest != nil {
		is = *newest
		out.State, out.Version, out.Build = apigen.AgentRolloutStateCurrent, &is.Version, &is.Build
	}
	r, err := n.readRollout(ctx, q, is, n.now())
	if err != nil {
		return out, err
	}
	questions, err := q.ListUpdaterQuestions(ctx)
	if err != nil {
		return out, err
	}
	asked := map[string]*time.Time{}
	for _, row := range questions {
		asked[row.NodeID] = &row.AskedAt
	}
	waits, err := q.ListAgentUpdateWaits(ctx)
	if err != nil {
		return out, err
	}
	waiting := map[string]*apigen.AgentUpdateWait{}
	for _, row := range waits {
		waiting[row.NodeID] = &apigen.AgentUpdateWait{Reason: row.Reason, Since: row.Since}
	}
	for _, m := range r.nodes {
		var behindSince *time.Time
		if b, ok := r.behind[m.ID]; ok {
			behindSince = &b.Since
		}
		v := apigen.AgentRolloutNode{Node: apigen.NodeRef{ID: m.ID, Target: m.TargetName}, State: apigen.AgentRolloutNodeStateUnknown,
			AgentVersion: m.AgentVersion, Installed: nil, AskedAt: nil, UpdatedBy: nil, UpdaterAskedAt: asked[m.ID], Waiting: nil, BehindSince: behindSince}
		row, ok := r.rows[m.ID]
		if ok {
			by := apigen.AgentUpdaterRunner
			if row.Updater == byAgent {
				by = apigen.AgentUpdaterAgent
			}
			v.Installed, v.AskedAt, v.UpdatedBy = &row.Installed, &row.AskedAt, &by
		}
		if newest != nil {
			all := &out.State
			if r.personal(m) { // it says nothing of the whole
				all = new(apigen.AgentRolloutState)
			}
			switch {
			case r.skipped(m), r.rests(m), r.personal(m) && r.under(m) && r.fault(m) != "":
				v.State = apigen.AgentRolloutNodeStateSkipped
			case r.under(m):
				v.State, *all = apigen.AgentRolloutNodeStateInstalling, apigen.AgentRolloutStateRunning
				v.Waiting = waiting[m.ID]
			case ok && (row.Installed == is.Build || r.later(m) && !watched(row, m)):
				v.State = apigen.AgentRolloutNodeStateCurrent
				v.BehindSince = nil
			case r.asks(m):
				v.State, *all = apigen.AgentRolloutNodeStateWaiting, apigen.AgentRolloutStateRunning
			}
		}
		out.Nodes = append(out.Nodes, v)
	}
	if newest == nil {
		return out, nil
	}
	if m, failed := r.holder(); failed != "" {
		row := r.rows[m.ID]
		out.State = apigen.AgentRolloutStateStopped
		out.StoppedBy = &apigen.AgentRolloutStop{Node: apigen.NodeRef{ID: m.ID, Target: m.TargetName}, Since: *row.OfferedAt,
			Version: *row.OfferedVersion, Build: *row.OfferedBuild, Installed: row.Installed, Reason: failed}
	}
	out.Summary = fmt.Sprintf("%s: the agent of %s, build %s", out.State, is.Version, is.Build)
	if s := out.StoppedBy; s != nil {
		out.Summary += fmt.Sprintf("\n%s was told to install it at %s: %s", s.Node.Target, s.Since.UTC().Format(time.RFC3339), s.Reason)
	} else {
		for _, node := range out.Nodes {
			if node.Waiting != nil {
				out.Summary += fmt.Sprintf("\n%s waits since %s: %s", node.Node.Target, node.Waiting.Since.UTC().Format(time.RFC3339), node.Waiting.Reason)
			}
		}
	}
	return out, nil
}

// RetryAgentRollout lets the node that has stopped the update try again, or with skip the others go on without it.
func (n *Nodes) RetryAgentRollout(ctx context.Context, newest *Release, skip bool, by string) (out apigen.AgentRollout, err error) {
	if newest == nil {
		return out, ErrNotStopped
	}
	var name string
	err = n.write(ctx, func(t *tx) error {
		r, err := n.readRollout(ctx, t.Queries, *newest, n.now())
		if err != nil {
			return err
		}
		m, failed := r.holder()
		if failed == "" {
			return ErrNotStopped
		}
		row := r.rows[m.ID]
		if skip {
			row.SkippedAt = &r.now
		} else {
			offer(&row, r.now)
		}
		if err := t.PutAgentUpdate(ctx, store.PutAgentUpdateParams(row)); err != nil {
			return err
		}
		if err := t.ClearAgentUpdateWait(ctx, m.ID); err != nil {
			return err
		}
		name = m.TargetName
		n.stalls.Delete(m.ID + " " + newest.Build)
		out, err = n.showRollout(ctx, t.Queries, newest)
		return err
	})
	if err == nil {
		n.Log.InfoContext(ctx, "the update of the agents goes on", "node", name, "skipped", skip, "version", newest.Version, "by", by)
	}
	return out, err
}

// older reports whether version a of the agent is before b. A version that is none, as "dev", is older than all.
func older(a, b string) bool { return compareVersion(a, b) < 0 }

func compareVersion(a, b string) int {
	x, y := numbers(a), numbers(b)
	return slices.Compare(x[:], y[:])
}

func numbers(version string) (out [3]int) {
	parts := strings.Split(version, ".")
	if len(parts) != len(out) {
		return out
	}
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil {
			return [3]int{}
		}
		out[i] = v
	}
	return out
}
