package subnets

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/redact"
)

const (
	// saidWithin is how old the last word of the control service may be: what it wanted before may be somebody's change of mind by now.
	saidWithin = 2 * time.Minute
	// settleWithin is how long a swarm may take after its init, or after the start of the agent, until it is seen what became of it.
	settleWithin = 2 * time.Minute
	// writeAgain is the pause after the notes could not be written.
	writeAgain = 10 * time.Second

	// The swarm has this one node and nothing joins it. A machine of this network has two addresses at least, so Docker wants to be told one. This one is there at each boot before the VPN is, does
	// not change with DHCP, and opens no port to others.
	listenAddr, advertiseAddr = "127.0.0.1:2377", "127.0.0.1"
)

// oldNetwork is that of the VPN before this one, which some nodes still have.
var oldNetwork = netip.MustParsePrefix("100.96.0.0/24")

// try is what this run of the agent knows of the open note.
type try struct {
	asked bool  // it was this run that asked Docker
	err   error // of that
	since time.Time
}

// ready reads the notes. Without them no swarm is made.
func (l *Loop) ready() {
	if l.notes != nil {
		return
	}
	n, err := loadNotes(l.host.StateDir())
	if err != nil {
		if !l.noNotes {
			l.log.Error("the notes about new swarms cannot be read: none is made", "error", err)
		}
		l.noNotes = true
		return
	}
	l.notes, l.noNotes = n, false
	if last, ok := n.last(); ok {
		l.tell(last)
	}
}

// tell puts a note into the report, which leaves soon.
func (l *Loop) tell(n note) {
	r := &control.ReportedNewSwarm{ID: n.ID, State: n.State}
	if n.Problem != "" {
		r.Problem = &n.Problem
	}
	l.mu.Lock()
	l.made = r
	l.mu.Unlock()
	l.host.Changed()
}

// due is the swarm to make now. That it is wanted must have been said by the control service itself, a moment ago; the list of the last run alone does not count. nil may be only for now.
func (l *Loop) due() *control.WantedSwarm {
	l.mu.Lock()
	w := l.wanted
	l.mu.Unlock()
	if w == nil || l.notes.has(w.ID) {
		return nil
	}
	heard, now := l.host.Listed(), l.host.Now()
	if heard.IsZero() || now.Sub(heard) >= saidWithin || now.Before(l.notNow) {
		return nil
	}
	return w
}

// make makes the swarm, or says why not.
func (l *Loop) make(ctx context.Context, w *control.WantedSwarm) {
	v := l.look(ctx)
	if ctx.Err() != nil {
		return
	}
	n := note{ID: w.ID, Subnet: w.Subnet, NetworkSize: w.NetworkSize, State: control.SwarmRunning, Begun: l.host.Now().UTC()}
	if problem := refuse(w, v); problem != "" {
		n.State, n.Problem, n.Ended = control.SwarmFailed, line(problem), n.Begun
		if l.write(n) {
			l.log.Warn("no new swarm is made", "id", n.ID, "subnet", n.Subnet, "why", n.Problem)
			l.tell(n)
		}
		return
	}
	// The look may have taken a while.
	if now := l.due(); now == nil || *now != *w || !l.write(n) {
		return
	}
	l.log.Info("a new swarm is made", "id", n.ID, "subnet", n.Subnet, "networkSize", n.NetworkSize)
	l.tell(n)
	l.try = try{asked: true}
	l.try.err = l.docker.SwarmInit(ctx, engine.SwarmSpec{ListenAddr: listenAddr, AdvertiseAddr: advertiseAddr, DefaultAddrPool: []string{w.Subnet}, SubnetSize: w.NetworkSize})
	if ctx.Err() == nil { // else the next run sees what became of it
		l.conclude(ctx, n)
	}
}

// write notes what is to be done. Without that it is not done.
func (l *Loop) write(n note) bool {
	if err := l.notes.write(l.notes.with(n)); err != nil {
		l.log.Error("a new swarm cannot be noted, so it is not made", "id", n.ID, "error", err)
		l.notNow = l.host.Now().Add(writeAgain)
		return false
	}
	return true
}

// refuse says why the swarm must not be made, "" when it may.
func refuse(w *control.WantedSwarm, v view) string {
	switch {
	case errors.Is(v.err, errNoDocker):
		return errNoDocker.Error()
	case v.err != nil:
		return "the state of Docker cannot be read: " + engine.Words(v.err)
	case v.info.Swarm.LocalNodeState != "inactive":
		// SwarmRole says none of a node whose part in a swarm does not work. It has one all the same.
		text := fmt.Sprintf("this node is part of a swarm already: Docker says %q", v.info.Swarm.LocalNodeState)
		if v.info.Swarm.Error != "" {
			text += ", " + v.info.Swarm.Error
		}
		return text
	case v.networksErr != nil:
		return "the networks of Docker cannot be read: " + engine.Words(v.networksErr)
	case v.localErr != nil:
		return "the local networks of the machine cannot be read: " + v.localErr.Error()
	}
	subnet, err := netip.ParsePrefix(w.Subnet)
	if err != nil {
		return "the subnet cannot be read"
	}
	for _, own := range []netip.Prefix{control.Network, oldNetwork} {
		if subnet.Overlaps(own) {
			return fmt.Sprintf("%s overlaps %s, the network of the nodes", subnet, own)
		}
	}
	overlaps := func(other string) bool {
		p, err := netip.ParsePrefix(other)
		return err != nil || subnet.Overlaps(p)
	}
	for _, n := range v.report.Networks {
		for _, s := range n.Subnets {
			if overlaps(s) {
				return fmt.Sprintf("%s overlaps %s, the network %s of Docker on this node", subnet, s, n.Name)
			}
		}
	}
	for _, n := range v.report.LocalNetworks {
		if overlaps(n.Subnet) {
			return fmt.Sprintf("%s overlaps %s, the local network of this machine at %s", subnet, n.Subnet, n.Interface)
		}
	}
	return ""
}

// conclude looks what became of a swarm that Docker was asked for, in this run or in the one before. It is not asked again. Only what Docker is now counts, not what it answered: an answer can be lost,
// and an init can break off half way.
func (l *Loop) conclude(ctx context.Context, n note) {
	if l.try.since.IsZero() {
		l.try.since = l.host.Now()
	}
	v := l.look(ctx)
	if ctx.Err() != nil {
		return
	}
	waits := l.host.Now().Sub(l.try.since) < settleWithin
	n.State = control.SwarmFailed
	if v.info == nil {
		if waits {
			return
		}
	} else if r, known := v.info.SwarmRange(); known {
		if len(r.Pools) == 1 && r.Pools[0].String() == n.Subnet && r.Size == n.NetworkSize {
			n.State = control.SwarmDone
		}
	} else if state := v.info.Swarm.LocalNodeState; waits && !refused(l.try.err) && (state == "pending" || v.info.SwarmRole() == "manager") {
		return // it is not ready
	}
	if n.State == control.SwarmFailed {
		n.Problem = line(l.why(v))
	}
	n.Ended = l.host.Now().UTC()
	next := l.notes.with(n)
	if err := l.notes.write(next); err != nil {
		l.log.Error("the result of a new swarm cannot be noted; after a restart it is looked at again", "id", n.ID, "error", err)
		l.notes.all = next
	}
	l.try = try{}
	if n.State == control.SwarmDone {
		l.log.Info("the new swarm is there", "id", n.ID, "subnet", n.Subnet)
	} else {
		l.log.Error("there is no new swarm", "id", n.ID, "subnet", n.Subnet, "why", n.Problem)
	}
	l.swarmed()
	l.tell(n)
}

// refused reports whether Docker itself said that it did not do it.
func refused(err error) bool {
	var e *engine.Error
	return errors.As(err, &e) && e.Status >= 300
}

// why tells what went wrong, Docker's own words first.
func (l *Loop) why(v view) string {
	text := "Docker said that it made the swarm, and it is not there"
	if err := l.try.err; err != nil {
		text = "Docker did not make the swarm: " + engine.Words(err)
	} else if !l.try.asked {
		text = "the agent was interrupted while Docker made the swarm, and it is not there"
	}
	if v.info == nil {
		return text + "; now Docker does not answer: " + engine.Words(v.err)
	}
	s := v.info.Swarm
	if s.Error != "" && !strings.Contains(text, s.Error) {
		text += "; its swarm has the error: " + s.Error
	}
	if r, known := v.info.SwarmRange(); known {
		return text + fmt.Sprintf("; this node is the manager of a swarm with %s and networks of the size %d", strings.Join(texts(r.Pools), ", "), r.Size)
	}
	return text + fmt.Sprintf("; the state of its swarm is %q", s.LocalNodeState)
}

// line makes one line of a text for people, without what looks like a secret, as long as a report takes it.
func line(text string) string {
	return cut(strings.Join(strings.Fields(redact.New().Text(text)), " "), control.MaxSwarmProblem)
}
