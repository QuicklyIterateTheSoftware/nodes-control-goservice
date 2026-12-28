package nodes

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/apigen"
	"qits.wohlben.eu/nodes-control-goservice/internal/store"
)

const (
	// lately is how long a node counts as present after a question of its runner or a call of its agent. Runners ask
	// every 5 minutes.
	lately = 15 * time.Minute
	// stalled is after how long an update that nobody explains counts as failed.
	stalled = 15 * time.Minute
)

// ErrNotStopped is of a retry with nothing to try again.
var ErrNotStopped = refusal("not-stopped", "no node has stopped the update of the agents")

// Release is the release of the agent that this service offers: the newest one with the agent that was built with the
// service (internal/programs). Its build is the same in every release that does not change the agent.
type Release struct{ Version, Build string }

// UpdateAsk is what the runner of a node says of its machine: the build that is installed there, whether it is the
// platform's own machine, and the offer that it could not carry out.
type UpdateAsk struct {
	Installed    string
	PlatformHost bool
	Failed       *apigen.AgentUpdateFailure
}

// rollout is the update of all nodes to the build that this service offers, which is called the newest here. They update one
// after the other, the gateways after the rest and the platform host last. A node that was told to install a build holds up all others until its agent has reported
// from there. So the first failure ends it for all, until there is another build or an admin says to try again.
//
// An admin can also skip that node: then the others go on, and it comes after all of them, as if it had not been told yet.
//
// A node with the agent of a later release keeps it, and nobody waits for it: the service was put back to an earlier
// release, whose fault may be the service's alone, and each change of the agent restarts the network of the node.
type rollout struct {
	newest Release
	now    time.Time
	nodes  []store.Node // that have joined, in their order
	rows   map[string]store.AgentUpdate
}

func readRollout(ctx context.Context, q *store.Queries, newest Release, now time.Time) (*rollout, error) {
	all, err := q.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListAgentUpdates(ctx)
	if err != nil {
		return nil, err
	}
	public, err := publicAddresses(ctx, q)
	if err != nil {
		return nil, err
	}
	r := &rollout{newest: newest, now: now, rows: map[string]store.AgentUpdate{}}
	for _, row := range rows {
		r.rows[row.NodeID] = row
	}
	gateway := map[string]bool{}
	for _, p := range public {
		gateway[p.NodeID] = true
	}
	r.nodes = slices.DeleteFunc(all, func(m store.Node) bool { return m.Address == nil })
	r.sort(gateway)
	return r, nil
}

func (r *rollout) sort(gateway map[string]bool) {
	last := func(m store.Node) int {
		switch {
		case r.skipped(m):
			return 3
		case r.rows[m.ID].PlatformHost:
			return 2
		case gateway[m.ID]:
			return 1
		}
		return 0
	}
	slices.SortFunc(r.nodes, func(a, b store.Node) int {
		c := cmp.Compare(last(a), last(b))
		if c == 0 && r.skipped(a) { // the one that failed last comes last, or it would hold up the other skipped ones for ever
			c = r.rows[a.ID].SkippedAt.Compare(*r.rows[b.ID].SkippedAt)
		}
		return cmp.Or(c, a.Address.Compare(*b.Address))
	})
}

// under reports whether a node was told to install the newest build and has not come back with it. With a problem of its runner it never has: the new
// agent may be installed and start again and again, and it reports each time. Nobody waits for the report of an agent that was silent before.
func (r *rollout) under(m store.Node) bool {
	row := r.rows[m.ID]
	return row.OfferedBuild != nil && *row.OfferedBuild == r.newest.Build && !r.later(m) &&
		(row.Installed != r.newest.Build || row.Problem != nil || !row.Silent && older(deref(m.AgentVersion), deref(row.OfferedVersion)))
}

// later reports whether a node has the agent of a later release than the one of this service: its agent has reported it, or
// the service of that release told the node to install it.
func (r *rollout) later(m store.Node) bool {
	row, ok := r.rows[m.ID]
	return ok && row.Installed != r.newest.Build && (older(r.newest.Version, deref(m.AgentVersion)) ||
		row.OfferedBuild != nil && *row.OfferedBuild == row.Installed && older(r.newest.Version, *row.OfferedVersion))
}

// skipped reports whether the others go on without a node that was told to install the newest build.
func (r *rollout) skipped(m store.Node) bool { return r.under(m) && r.rows[m.ID].SkippedAt != nil }

// asks reports whether the runner of a node has asked lately.
func (r *rollout) asks(m store.Node) bool {
	row, ok := r.rows[m.ID]
	return ok && r.now.Sub(row.AskedAt) < lately
}

// holder is the node that holds up all others, with the reason when it has failed.
func (r *rollout) holder() (_ *store.Node, failed string) {
	for i, m := range r.nodes {
		if !r.under(m) || r.skipped(m) {
			continue
		}
		row := r.rows[m.ID]
		switch {
		case row.Problem != nil:
			failed = *row.Problem
		case r.now.Sub(*row.OfferedAt) < stalled:
		case !r.asks(m):
			failed = "its runner has not asked since " + row.AskedAt.UTC().Format(time.RFC3339)
		case row.Installed == r.newest.Build:
			failed = "the new agent is installed, but has not reported here"
		default:
			failed = "its runner has not installed the new agent"
		}
		return &r.nodes[i], failed
	}
	return nil, ""
}

// AgentUpdate says to the runner of a node what to do about the agent there.
func (n *Nodes) AgentUpdate(ctx context.Context, target string, ask UpdateAsk, newest Release) (out apigen.AgentUpdate, err error) {
	if ask.Failed != nil && !printable(ask.Failed.Reason, maxProblem) {
		return out, Invalid("a reason is one line of at most %d characters", maxProblem)
	}
	var stopped *store.Node
	var failed string
	err = n.write(ctx, func(t *tx) error {
		self, err := find(ctx, t.Queries, target)
		if err != nil {
			return err
		}
		if self.Address == nil {
			return ErrUnknownNode
		}
		now := n.now()
		row, err := t.asked(ctx, self.ID, ask, newest, now)
		if err != nil {
			return err
		}
		r, err := readRollout(ctx, t.Queries, newest, now)
		if err != nil {
			return err
		}
		if ask.Installed == newest.Build {
			out = apigen.AgentUpdate{State: apigen.AgentUpdateStateCurrent, Confirmed: !r.under(self), Reason: nil,
				Version: nil, Build: nil, Sha256: nil, OfferedAt: nil, ExpectReport: false}
			return nil
		}
		wait := func(why string, args ...any) error {
			reason := fmt.Sprintf(why, args...)
			out = apigen.AgentUpdate{State: apigen.AgentUpdateStateWait, Confirmed: false, Reason: &reason,
				Version: nil, Build: nil, Sha256: nil, OfferedAt: nil, ExpectReport: false}
			return nil
		}
		if r.later(self) {
			return wait("this node has the agent of a later release than %s, the one of this service, and keeps it", newest.Version)
		}
		holder, why := r.holder()
		if holder != nil && holder.ID != self.ID {
			stopped, failed = holder, why
			return wait("%s was told to install %s and has not come back with it", holder.TargetName, newest.Version)
		}
		for _, m := range r.nodes[:slices.IndexFunc(r.nodes, func(m store.Node) bool { return m.ID == self.ID })] {
			switch {
			case r.asks(m):
				if r.rows[m.ID].Installed != newest.Build && !r.later(m) {
					return wait("it is the turn of %s", m.TargetName)
				}
			case m.LastContactAt != nil && now.Sub(*m.LastContactAt) < lately && older(deref(m.AgentVersion), newest.Version) &&
				now.Sub(row.WantedAt) < lately:
				return wait("the runner of %s has not asked yet", m.TargetName) // it may have none
			}
		}
		if row.OfferedBuild == nil || *row.OfferedBuild != newest.Build || row.SkippedAt != nil {
			row.OfferedBuild, row.OfferedVersion = &newest.Build, &newest.Version
			offer(&row, now)
			row.Silent = self.LastContactAt == nil || now.Sub(*self.LastContactAt) >= lately
			if err := t.PutAgentUpdate(ctx, store.PutAgentUpdateParams(row)); err != nil {
				return err
			}
		}
		out = apigen.AgentUpdate{State: apigen.AgentUpdateStateInstall, Version: &newest.Version, Build: &newest.Build,
			Sha256:    nil, // the server has the programs
			OfferedAt: row.OfferedAt, ExpectReport: !row.Silent, Confirmed: false, Reason: nil}
		return nil
	})
	if err == nil && failed != "" {
		if _, said := n.stalls.LoadOrStore(stopped.ID+" "+newest.Build, true); !said {
			n.Log.WarnContext(ctx, "the update of the agents has stopped. `qits nodes update retry` tries again, and with --skip the others go on without it",
				"node", stopped.TargetName, "version", newest.Version, "reason", failed)
		}
	}
	return out, err
}

// offer makes a new offer, whose time no earlier one of the node has.
func offer(row *store.AgentUpdate, now time.Time) {
	at := now.UTC().Truncate(time.Second)
	if row.OfferedAt != nil && !at.After(*row.OfferedAt) {
		at = row.OfferedAt.Add(time.Second)
	}
	row.OfferedAt, row.Problem, row.SkippedAt = &at, nil, nil
}

// asked notes the question of a runner.
func (t *tx) asked(ctx context.Context, node string, ask UpdateAsk, newest Release, now time.Time) (row store.AgentUpdate, err error) {
	rows, err := t.ListAgentUpdates(ctx)
	if err != nil {
		return row, err
	}
	if i := slices.IndexFunc(rows, func(r store.AgentUpdate) bool { return r.NodeID == node }); i >= 0 {
		row = rows[i]
	}
	row.NodeID, row.AskedAt, row.Installed, row.PlatformHost = node, now, ask.Installed, ask.PlatformHost
	if ask.Failed != nil && row.OfferedAt != nil && row.OfferedAt.Equal(ask.Failed.OfferedAt) { // not of an earlier offer
		row.Problem = &ask.Failed.Reason
	}
	if row.WantedBuild != newest.Build {
		row.WantedBuild, row.WantedAt = newest.Build, now
	}
	return row, t.PutAgentUpdate(ctx, store.PutAgentUpdateParams(row))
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
	out = apigen.AgentRollout{State: apigen.AgentRolloutStateUnavailable, Version: nil, Build: nil, StoppedBy: nil, Nodes: []apigen.AgentRolloutNode{}}
	var is Release
	if newest != nil {
		is = *newest
		out.State, out.Version, out.Build = apigen.AgentRolloutStateCurrent, &is.Version, &is.Build
	}
	r, err := readRollout(ctx, q, is, n.now())
	if err != nil {
		return out, err
	}
	for _, m := range r.nodes {
		v := apigen.AgentRolloutNode{Node: apigen.NodeRef{ID: m.ID, Target: m.TargetName}, State: apigen.AgentRolloutNodeStateUnknown,
			AgentVersion: m.AgentVersion, Installed: nil, AskedAt: nil}
		row, ok := r.rows[m.ID]
		if ok {
			v.Installed, v.AskedAt = &row.Installed, &row.AskedAt
		}
		if newest != nil {
			switch {
			case r.skipped(m):
				v.State = apigen.AgentRolloutNodeStateSkipped
			case r.under(m):
				v.State, out.State = apigen.AgentRolloutNodeStateInstalling, apigen.AgentRolloutStateRunning
			case ok && (row.Installed == is.Build || r.later(m)):
				v.State = apigen.AgentRolloutNodeStateCurrent
			case r.asks(m):
				v.State, out.State = apigen.AgentRolloutNodeStateWaiting, apigen.AgentRolloutStateRunning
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
	return out, nil
}

// RetryAgentRollout lets the node that has stopped the update try again, or with skip the others go on without it.
func (n *Nodes) RetryAgentRollout(ctx context.Context, newest *Release, skip bool, by string) (out apigen.AgentRollout, err error) {
	if newest == nil {
		return out, ErrNotStopped
	}
	var name string
	err = n.write(ctx, func(t *tx) error {
		r, err := readRollout(ctx, t.Queries, *newest, n.now())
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
func older(a, b string) bool {
	x, y := numbers(a), numbers(b)
	return slices.Compare(x[:], y[:]) < 0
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
