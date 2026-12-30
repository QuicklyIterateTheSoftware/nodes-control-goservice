package mirror

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/steps"
)

// work brings the mirror a step nearer to what is wanted. Its error is for people, and the next look goes on from what is there then.
func (l *Loop) work(ctx context.Context, w *control.WantedMirror, node string) error {
	o := objectsOf(node)
	l.replacement, l.resetWaits = nil, ""
	v, err := l.view(ctx, node, o)
	if err != nil {
		return err
	}
	l.tidy(ctx, v)
	if v.main == nil {
		if v, err = l.recovers(ctx, node, o, v); err != nil {
			return err
		}
	}
	if l.notes.Emptied != nil { // a reset comes to its end first, whatever is wanted by now
		if done, err := l.renews(ctx, o, v); err != nil || !done {
			return err
		}
	}
	switch {
	case w == nil:
		return l.keeps(ctx, o, v)
	case w.Manager == control.MirrorAgent:
		return l.manages(ctx, w, node, o, v)
	}
	return l.givesBack(ctx, w, node, o, v)
}

// tidy removes the helpers that an end of this process has left.
func (l *Loop) tidy(ctx context.Context, v view) {
	for _, h := range v.helpers {
		if l.host.Now().Sub(h.Created) > helperOld {
			_ = l.docker.Remove(ctx, h.ID, engine.Removal{Force: true, AnonymousVolumes: true})
		}
	}
}

// recovers gives the name of the mirror to a container again, when this process ended between the two that a swap renames.
func (l *Loop) recovers(ctx context.Context, node string, o objects, v view) (view, error) {
	c := v.before
	if c == nil {
		return v, nil
	}
	if mine(v.next) {
		c = v.next // it was to come, and the one before is stopped already
	}
	l.log.Warn("a swap of the mirror was broken off, and goes on", "container", c.ID)
	if err := l.docker.Rename(ctx, c.ID, o.base); err != nil {
		return v, err
	}
	return l.view(ctx, node, o)
}

// keeps looks after a mirror of this agent of which the control service says nothing: one from before the switch, or one that does not know it.
func (l *Loop) keeps(ctx context.Context, o objects, v view) error {
	if !mine(v.main) {
		return nil
	}
	g, err := l.networks(ctx, o, v.main)
	if err != nil {
		return errors.Join(err, l.unreached(ctx, o, v.main, err))
	}
	l.g = g
	if err := l.starts(ctx, v.main); err != nil {
		return err
	}
	serves := l.how(ctx, v.main, g).serves
	return errors.Join(errors.New("the control service does not say how the mirror is to be: it runs as it is"), l.keepRouted(ctx, o, v.main, serves), l.keepTold(ctx, o, v.main, serves))
}

// unreached leads workspaces past a mirror whose address is not that of its network, or gone with it: nobody reaches it.
func (l *Loop) unreached(ctx context.Context, o objects, c *engine.Container, why error) error {
	if why == nil || !errors.Is(why, errAddress) {
		return nil
	}
	return l.keepRouted(ctx, o, c, false)
}

// starts has a container run.
func (l *Loop) starts(ctx context.Context, c *engine.Container) error {
	if c.State != engine.StateCreated && c.State != engine.StateExited {
		return nil
	}
	if _, err := l.docker.Start(ctx, c.ID); err != nil {
		return err
	}
	l.log.Info("the mirror of the node is started", "container", c.ID)
	c.State = engine.StateRunning
	l.nextLook = l.host.Now().Add(lookSoon)
	return nil
}

// manages has the mirror be as it is wanted.
func (l *Loop) manages(ctx context.Context, w *control.WantedMirror, node string, o objects, v view) error {
	if v.main != nil && !mine(v.main) && !ofTheRunner(v.main) {
		return errNotOurs
	}
	secrets, err := l.host.Open(&control.WantedContainer{SecretNames: w.SecretNames, Sealed: w.Sealed, SealedFor: w.SealedFor})
	if err == nil && len(w.SecretNames) > 0 && w.Sealed == nil {
		err = errors.New("the control service has no secrets of the mirror for this node yet")
	}
	g, no := l.networks(ctx, o, v.main)
	if err = errors.Join(err, no); err != nil {
		if mine(v.main) { // it goes on as it is
			err = errors.Join(err, l.starts(ctx, v.main), l.unreached(ctx, o, v.main, no))
		}
		return err
	}
	l.g = g
	want := l.made(w, o, secrets.Values, g)
	now := l.host.Now()
	if f := l.notes.Failed; f != nil && (f.Stamp != want.stamp || !now.Before(f.Until)) {
		if err := l.write(func(n *notes) { n.Failed = nil }); err != nil {
			return err
		}
	}

	if mine(v.main) {
		if !l.dirsEnsured {
			if err := l.ensureDirectories(); err != nil {
				return err
			}
			l.dirsEnsured = true
		}
		if err := l.starts(ctx, v.main); err != nil && v.before == nil {
			return err
		}
	}
	is := l.how(ctx, v.main, g)
	if is.serves && l.notes.Lost > 0 && v.before == nil && l.notes.Failed == nil {
		if err := l.write(func(n *notes) { n.Lost = 0 }); err != nil {
			return err
		}
	}
	if v.before != nil && mine(v.main) { // a new one is tried
		if !is.serves {
			if why := l.gaveOut(ctx, v.main); why != "" {
				return l.goesBack(ctx, o, v, g, why)
			}
			if now.Sub(l.tried(v.main, now)) < l.patience() {
				l.nextLook = now.Add(lookSoon)
				return errors.Join(l.keepRouted(ctx, o, v.main, false), l.keepTold(ctx, o, v.main, false))
			}
			return l.goesBack(ctx, o, v, g, "it did not serve within "+l.patience().String())
		}
		if err := l.proven(ctx, v.main, v.before); err != nil {
			return err
		}
		v.before = nil
	}

	if f := l.notes.Failed; f != nil { // the one before runs, whoever made it
		if v.next != nil && mine(v.next) {
			if err := l.docker.Remove(ctx, v.next.ID, engine.Removal{Force: true}); err != nil && !engine.IsNoContainer(err) {
				return err
			}
		}
		if mine(v.main) {
			if !is.serves && now.Sub(f.Back) >= l.patience() { // neither serves: the other one gets its time again
				if err := l.write(func(n *notes) { n.Failed = nil }); err != nil {
					return err
				}
				l.nextLook = now.Add(lookSoon)
			}
			if err := l.settles(ctx, o, v.main, is.serves); err != nil {
				return err
			}
		} else if err := l.leadsBack(ctx, o, v.main, g); err != nil {
			return err
		}
		return fmt.Errorf("the image %s does not serve and is not tried before %s: %s", f.Image, f.Until.UTC().Format(time.RFC3339), f.Why)
	}

	if mine(v.main) && v.main.Labels[label] == want.stamp {
		if p := l.notes.Wait; p != nil && !strings.HasPrefix(p.For, resetFor) {
			if err := l.waitEnds(); err != nil {
				return err
			}
		}
		if v.next != nil && mine(v.next) { // it is not needed any more
			if err := l.docker.Remove(ctx, v.next.ID, engine.Removal{Force: true}); err != nil && !engine.IsNoContainer(err) {
				return err
			}
		}
		if err := l.settles(ctx, o, v.main, is.serves); err != nil {
			return err
		}
		return l.resets(ctx, w, o, v, g)
	}
	return l.replaces(ctx, w, node, o, v, want, secrets.Login, g, is)
}

// settles ends a hold that nothing needs any more, and tells the workspaces and the steps how the mirror is. A reset needs it to its end.
func (l *Loop) settles(ctx context.Context, o objects, c *engine.Container, serves bool) error {
	routed := l.keepRouted(ctx, o, c, serves) // before the hold ends, which keeps the runner from it
	if l.held && l.notes.Emptied == nil {
		l.release(ctx, o)
	}
	return errors.Join(routed, l.keepTold(ctx, o, c, serves))
}

// tried is since when a mirror is tried.
func (l *Loop) tried(c *engine.Container, now time.Time) time.Time {
	if t := l.notes.Trial; t != nil && t.Stamp == c.Labels[label] {
		return t.Since
	}
	_ = l.write(func(n *notes) { n.Trial = &trial{Stamp: c.Labels[label], Image: c.Image, Since: now} })
	return now
}

func (l *Loop) patience() time.Duration { return min(trialMax<<min(l.notes.Lost, 10), trialPause) }

// proven ends a trial: the new one serves, and the one before goes.
func (l *Loop) proven(ctx context.Context, c, before *engine.Container) error {
	if err := l.docker.Remove(ctx, before.ID, engine.Removal{Force: true}); err != nil && !engine.IsNoContainer(err) {
		return err
	}
	l.log.Info("the new mirror of the node serves, and the one before is gone", "container", c.ID, "image", c.Image)
	return l.write(func(n *notes) { n.Trial, n.Lost = nil, 0 })
}

// replaces has the wanted mirror take the place of the one that is there, or of none.
func (l *Loop) replaces(ctx context.Context, w *control.WantedMirror, node string, o objects, v view, want made, login *containers.Login, g gateways, is how) error {
	now := l.host.Now()
	if l.pending.stamp != want.stamp {
		l.pending.stamp, l.pending.since = want.stamp, now
	}
	there, err := l.here(ctx, want.image, login)
	if err != nil || !there {
		l.replacement = &control.MirrorReplacement{Image: want.image, Since: l.pending.since.UTC(), Waits: "its image is pulled"}
		if mine(v.main) {
			err = errors.Join(err, l.keepRouted(ctx, o, v.main, is.serves), l.keepTold(ctx, o, v.main, is.serves))
		}
		return err
	}
	if v.next != nil && !mine(v.next) {
		return errNotOurs
	}
	if v.next != nil && v.next.Labels[label] != want.stamp {
		if err := l.docker.Remove(ctx, v.next.ID, engine.Removal{Force: true}); err != nil && !engine.IsNoContainer(err) {
			return err
		}
		v.next = nil
	}
	if v.next == nil {
		if err := l.create(ctx, o, want); err != nil {
			return err
		}
		if v, err = l.view(ctx, node, o); err != nil {
			return err
		}
		if v.next == nil {
			return errors.New("the next mirror is gone right after it was made")
		}
	}
	if !mine(v.main) { // the runner of qits-system may start one at any time until it has answered
		waits, err := l.answered(ctx, o, v)
		if err != nil {
			return err
		}
		if waits != "" {
			l.replacement = &control.MirrorReplacement{Image: want.image, Since: l.pending.since.UTC(), Waits: waits}
			l.nextLook = now.Add(lookSoon)
			return nil
		}
	}
	if is.alive {
		c := change{over: func() bool { return l.overtaken(w) }, what: "image " + want.image, patience: idleWait, tells: func(waits string, since, until time.Time) {
			l.replacement = &control.MirrorReplacement{Image: want.image, Since: since, Until: &until, Waits: waits}
		}}
		switch {
		case !mine(v.main): // that of the runner serves as well
			c.what = "the switch to the agent"
		case v.main.Labels[labelSettings] != want.settings:
			c.what, c.patience = "settings "+want.settings, changeWait
		}
		free, err := l.mayStop(ctx, o, v.main, is, c)
		if err != nil || !free {
			return err
		}
	}
	return l.swaps(ctx, w, o, v, want, g)
}

// change is something for which the mirror has to stop.
type change struct {
	// over is whether it is not wanted any more: then it does not go on.
	over func() bool
	// what it is, for the notes: its wait goes on after a restart of this process.
	what string
	// patience is how long it waits for an idle moment.
	patience time.Duration
	// tells puts the wait into the next report.
	tells func(waits string, since, until time.Time)
}

// resetFor begins change.what of a reset.
const resetFor = "reset "

// mayStop is whether the mirror may be stopped now, on behalf of a change. When it is true, no step begins any more, and the caller goes on at once. The mirror is alive.
func (l *Loop) mayStop(ctx context.Context, o objects, c *engine.Container, is how, why change) (bool, error) {
	since, err := l.waitsSince(why.what)
	if err != nil {
		return false, errors.Join(err, l.settles(ctx, o, c, is.serves))
	}
	now := l.host.Now()
	until := since.Add(why.patience)
	drains := !now.Before(until)
	tells := func(waits string) { why.tells(waits, since.UTC(), until.UTC()) }
	stays := func(waits string) error {
		tells(waits)
		return l.settles(ctx, o, c, is.serves)
	}
	if !drains {
		if waits := l.busy(ctx); waits != "" {
			return false, stays(waits)
		}
	}
	most := holdMax
	if drains {
		most = drainMax + time.Minute
	}
	if err := l.hold(ctx, o, c.ImageID, now.Add(most), false); err != nil {
		return false, errors.Join(err, l.settles(ctx, o, c, is.serves))
	}
	waits := l.busy(ctx) // again: one may have begun before it was told
	if waits == "" {
		return true, nil
	}
	if !drains {
		return false, stays(waits)
	}
	l.log.Info("the mirror of the node found no idle moment: no step begins until it is replaced", "for", drainMax, "waits", waits)
	told := time.Time{}
	for end := now.Add(drainMax); waits != "" && l.host.Now().Before(end); waits = l.busy(ctx) {
		if at := l.host.Now(); at.Sub(told) >= watchEvery {
			told = at
			tells(waits)
			l.marks(func(*control.ReportedMirror) {})
		}
		if why.over() {
			return false, l.givesUp(ctx, o, c, is.serves)
		}
		if !l.waits(ctx) {
			return false, ctx.Err()
		}
	}
	if waits != "" {
		l.log.Warn("the mirror of the node is stopped although something reads through it, which may fail now", "waits", waits)
	}
	return true, nil
}

// givesUp is when something else is wanted before the mirror was stopped for a change: it stays, steps begin again, and the next look comes at once.
func (l *Loop) givesUp(ctx context.Context, o objects, c *engine.Container, serves bool) error {
	l.log.Info("something else is wanted of the mirror by now: it is not stopped, and steps begin again")
	l.replacement, l.resetWaits = nil, ""
	l.nextLook = time.Time{}
	return errors.Join(l.waitEnds(), l.settles(ctx, o, c, serves))
}

// swaps puts the next mirror in the place of the one that is there. The steps are told before that no new one begins, and when it was stopped. Once that is so, the swap goes to its
// end, whatever is wanted by then.
func (l *Loop) swaps(ctx context.Context, w *control.WantedMirror, o objects, v view, want made, g gateways) error {
	began := l.host.Now()
	if err := l.write(func(n *notes) { n.Trial, n.Wait = &trial{Stamp: want.stamp, Image: want.image, Since: began}, nil }); err != nil {
		return err
	}
	l.replacement = &control.MirrorReplacement{Image: want.image, Since: l.pending.since.UTC(), Waits: "it takes the place of the one before now"}
	l.log.Info("the mirror of the node is replaced", "image", want.image)
	if v.main != nil {
		is := l.how(ctx, v.main, g)
		if err := l.leadsPast(ctx, o, v.main, is.alive); err != nil {
			return errors.Join(err, l.write(func(n *notes) { n.Trial = nil }), l.settles(ctx, o, v.main, is.serves)) // nothing has changed yet
		}
		began = l.host.Now()
	} else if err := l.leadsPast(ctx, o, v.next, false); err != nil { // the files may be from before
		return err
	}
	most := holdMax
	if l.notes.Emptied != nil { // the mirror is gone while it was filled, and the new one goes on with that
		most = refillHold
	}
	if err := l.tell(ctx, o, want.image, holdReason, began.Add(most), v.main != nil); err != nil {
		if v.main != nil {
			if is := l.how(ctx, v.main, g); is.alive {
				return errors.Join(err, l.keepRouted(ctx, o, v.main, is.serves)) // nothing has changed yet
			}
		}
		l.log.Warn("the mirror does not serve, and is replaced all the same", "error", err)
	}
	if v.main != nil && l.overtaken(w) {
		if is := l.how(ctx, v.main, g); is.alive {
			return errors.Join(l.write(func(n *notes) { n.Trial = nil }), l.givesUp(ctx, o, v.main, is.serves))
		}
	}
	stopped := l.host.Now()
	if v.main != nil {
		if v.before != nil { // of a runner that made another one meanwhile
			if err := l.docker.Remove(ctx, v.before.ID, engine.Removal{Force: true}); err != nil && !engine.IsNoContainer(err) {
				return err
			}
		}
		if err := l.stops(ctx, v.main); err != nil {
			return err
		}
		if err := l.docker.Rename(ctx, v.main.ID, o.before); err != nil {
			_, again := l.docker.Start(ctx, v.main.ID)
			return errors.Join(err, again)
		}
	}
	if err := l.docker.Rename(ctx, v.next.ID, o.base); err != nil {
		return err // the next look finds no mirror, and goes on (recovers)
	}
	now := view{main: v.next, before: v.main}
	why := ""
	if _, err := l.docker.Start(ctx, v.next.ID); err != nil {
		why = "it cannot be started: " + err.Error()
	} else {
		v.next.State = engine.StateRunning
		l.marksStart(v.next)
		serves, not := l.awaits(ctx, o, v.next, g, l.patience())
		if serves {
			l.log.Info("the mirror of the node serves again", "after", l.host.Now().Sub(stopped).Round(time.Millisecond), "image", want.image)
			l.replacement = nil
			if now.before != nil {
				err = l.proven(ctx, v.next, now.before)
			} else {
				err = l.write(func(n *notes) { n.Trial, n.Lost = nil, 0 })
			}
			return errors.Join(err, l.settles(ctx, o, v.next, true))
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		why = not
	}
	l.replacement = nil
	if now.before == nil {
		return errors.Join(errors.New("the new mirror: "+why), l.settles(ctx, o, v.next, false))
	}
	return l.goesBack(ctx, o, now, g, why)
}

func (l *Loop) stops(ctx context.Context, c *engine.Container) error {
	l.marksStop()
	if _, err := l.docker.Stop(ctx, c.ID, stopTimeout); err != nil && !engine.IsNoContainer(err) {
		return err
	}
	return nil
}

// awaits is whether a mirror serves with all parts within a time, and why not. One that gives out is not waited for.
func (l *Loop) awaits(ctx context.Context, o objects, c *engine.Container, g gateways, within time.Duration) (serves bool, why string) {
	for end := l.host.Now().Add(within); ; {
		if l.serves(ctx, g).All() {
			if err := l.hasServed(c.ID); err != nil {
				return false, err.Error()
			}
			return true, ""
		}
		if why := l.gaveOut(ctx, c); why != "" {
			return false, why
		}
		if l.notes.Emptied != nil {
			l.fills()
			if now := l.host.Now(); l.told.until.Sub(now) <= refillLeast || l.heldUntil.Sub(now) <= buildsLeast { // this may take up to an hour
				_ = l.staysHeld(ctx, o, c) // the next look says why it cannot
			}
		}
		if !l.host.Now().Before(end) || !l.waits(ctx) {
			return false, "it did not serve within " + within.String()
		}
	}
}

// gaveOut is why a mirror that was started will not serve any more, "" when it still may. Docker starts one that ends again, at first after 0.1 s and then after twice as long each
// time. So one that ends at once is known after a few seconds, and one that only failed to get its address from the one before has another try.
func (l *Loop) gaveOut(ctx context.Context, c *engine.Container) string {
	d, err := l.docker.Inspect(ctx, c.ID)
	switch {
	case err != nil:
		return ""
	case d.RestartCount >= endsMost:
		return fmt.Sprintf("it ended %d times", d.RestartCount)
	case !d.State.Running && !d.State.StartedAt.IsZero():
		return "it does not run any more"
	}
	return ""
}

// goesBack has the mirror before run again in the place of one that does not serve. That of the runner of qits-system too: once the failed one is gone, the runner has it again.
func (l *Loop) goesBack(ctx context.Context, o objects, v view, g gateways, why string) error {
	if d, err := l.docker.Inspect(ctx, v.main.ID); err == nil && d.State.ExitCode != 0 {
		why += fmt.Sprintf(", and ended with %d", d.State.ExitCode)
	}
	now := l.host.Now()
	f := &failed{Stamp: v.main.Labels[label], Image: v.main.Image, Back: now, Until: now.Add(trialPause), Why: why}
	l.log.Error("the new mirror of the node does not serve: the one before comes back", "image", f.Image, "why", why, "again", f.Until)
	if err := l.write(func(n *notes) { n.Trial, n.Failed, n.Lost = nil, f, n.Lost+1 }); err != nil {
		return err
	}
	if err := l.keepRouted(ctx, o, v.main, false); err != nil {
		l.log.Warn("the mirror goes back all the same", "error", err)
	}
	if err := l.tell(ctx, o, v.before.ImageID, holdReason, now.Add(holdMax), true); err != nil {
		l.log.Warn("the mirror goes back all the same", "error", err)
	}
	if err := l.stops(ctx, v.main); err != nil {
		return err
	}
	if err := l.docker.Rename(ctx, v.main.ID, o.next); err != nil {
		return err
	}
	if err := l.docker.Rename(ctx, v.before.ID, o.base); err != nil {
		return err
	}
	_, err := l.docker.Start(ctx, v.before.ID)
	v.before.State = engine.StateRunning
	l.marksStart(v.before)
	serves := false
	if err == nil {
		serves, _ = l.awaits(ctx, o, v.before, g, trialMax)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	err = errors.Join(err, l.keepRouted(ctx, o, v.before, serves)) // while the claim is still there
	if gone := l.docker.Remove(ctx, v.main.ID, engine.Removal{Force: true}); gone != nil && !engine.IsNoContainer(gone) {
		err = errors.Join(err, gone)
	}
	if ofTheRunner(v.before) {
		// Its files are the runner's from now on, which writes what it finds. Until its next look they say what is so.
		l.release(ctx, o)
		err = errors.Join(err, l.keepTold(ctx, o, v.before, serves))
		l.told.known, l.routed = false, nil
		return errors.Join(err, errors.New("the new mirror does not serve, and that of the runner runs again: "+why))
	}
	return errors.Join(err, l.settles(ctx, o, v.before, serves), errors.New("the new mirror does not serve, and the one before runs again: "+why))
}

// givesBack leaves the mirror to the runner of qits-system, which starts its own once no container of this agent is there. The data stays.
func (l *Loop) givesBack(ctx context.Context, w *control.WantedMirror, node string, o objects, v view) error {
	remove := func(all ...*engine.Container) error {
		for _, c := range all {
			if c == nil {
				continue
			}
			if err := l.docker.Remove(ctx, c.ID, engine.Removal{Force: true}); err != nil && !engine.IsNoContainer(err) {
				return err
			}
		}
		return nil
	}
	own := func(c *engine.Container) *engine.Container {
		if mine(c) {
			return c
		}
		return nil
	}
	l.stopPull()
	if !mine(v.main) {
		if l.notes.Past { // this process or the one before ended right before it stopped the mirror of the runner
			g, err := l.gateways(ctx, o)
			if err == nil {
				err = l.leadsBack(ctx, o, v.main, g)
			}
			if err != nil {
				return err
			}
		}
		if err := remove(own(v.next), own(v.before)); err != nil {
			return err
		}
		if l.held {
			l.release(ctx, o)
		}
		l.told, l.routed = told{}, nil
		if l.notes.Trial != nil || l.notes.Failed != nil || l.notes.Lost > 0 || l.notes.Wait != nil || l.notes.ResetFailed != nil {
			return l.write(func(n *notes) { n.Trial, n.Failed, n.Lost, n.Wait, n.ResetFailed = nil, nil, 0, nil, nil })
		}
		return nil
	}
	if !slices.ContainsFunc(v.runners, func(c engine.Container) bool { return runs(&c) }) {
		// Nobody would start one.
		return errors.Join(errors.New("the runner of qits-system does not run here, so the mirror cannot go back to it: the agent keeps it"), l.manages(ctx, w, node, o, v))
	}
	g, err := l.networks(ctx, o, v.main)
	unreached := errors.Is(err, errAddress) // the runner takes the networks as they are
	if err != nil && !unreached {
		return err
	}
	is := how{}
	if l.g = g; !unreached {
		is = l.how(ctx, v.main, g)
	}
	if is.alive {
		free, err := l.mayStop(ctx, o, v.main, is, change{over: func() bool { return l.overtaken(w) }, what: "the switch to the runner", patience: changeWait, tells: func(waits string, since, until time.Time) {
			l.replacement = &control.MirrorReplacement{Image: v.main.Image, Since: since, Until: &until, Waits: "it goes back to the runner of qits-system: " + waits}
		}})
		if err != nil || !free {
			return err
		}
	}
	l.log.Info("the mirror of the node goes back to the runner of qits-system")
	if err := l.leadsPast(ctx, o, v.main, is.alive); err != nil {
		return errors.Join(err, l.settles(ctx, o, v.main, is.serves))
	}
	if err := l.tell(ctx, o, v.main.ImageID, notServedText, l.host.Now().Add(notServedFor), true); err != nil {
		return err
	}
	if is.alive && l.overtaken(w) {
		return l.givesUp(ctx, o, v.main, is.serves)
	}
	if err := l.stops(ctx, v.main); err != nil {
		return err
	}
	if err := remove(own(v.next), own(v.before), v.main); err != nil { // the mirror last: until then the runner waits
		return err
	}
	l.release(ctx, o)
	l.replacement, l.told, l.routed = nil, told{}, nil
	return l.write(func(n *notes) {
		n.Trial, n.Failed, n.Lost, n.Wait, n.ResetFailed, n.Past = nil, nil, 0, nil, nil, false
	})
}

// leadsBack has workspaces read through a mirror of the runner again, when this agent has led them past it and has not stopped it after all, or has it running again.
func (l *Loop) leadsBack(ctx context.Context, o objects, c *engine.Container, g gateways) error {
	if !l.notes.Past {
		return nil
	}
	if !ofTheRunner(c) || !l.how(ctx, c, g).serves { // the runner writes them once it has one that serves
		return nil
	}
	l.routed = nil
	defer func() { l.routed = nil }()
	return l.keepRouted(ctx, o, c, true)
}

// resets empties the parts for which that was asked since the last time. The mirror fills them again from the platform.
func (l *Loop) resets(ctx context.Context, w *control.WantedMirror, o objects, v view, g gateways) error {
	all := []part{
		{"git", directory, o.git, w.Resets.Git, l.notes.Resets.Git},
		{"packages", packagesDirectory, o.packages, w.Resets.Packages, l.notes.Resets.Packages},
		{"images", imagesDirectory, o.images, w.Resets.Images, l.notes.Resets.Images},
	}
	if f := l.notes.ResetFailed; f != nil && !slices.ContainsFunc(all, func(one part) bool { return one.asked > one.done && one.reset() == f.For }) { // it was taken back
		if err := l.write(func(n *notes) { n.ResetFailed = nil }); err != nil {
			return err
		}
	}
	for _, one := range all {
		if one.asked <= one.done {
			continue
		}
		if done, err := l.reset(ctx, w, o, v, g, one); err != nil || !done {
			return err
		}
	}
	return l.waitEnds()
}

// part is one of the mirror's, with how often it was to be emptied and how often it was.
type part struct {
	what, dir, volume string
	asked, done       int64
}

// reset is what the notes call the reset of a part.
func (p part) reset() string { return fmt.Sprintf("%s%s %d", resetFor, p.what, p.asked) }

// takenBack is whether a reset is not asked for any more.
func (l *Loop) takenBack(p part) bool {
	now, _ := l.asked()
	return now != nil && now.Resets.Of(p.what) < p.asked
}

// reset empties a part, once nothing is in its way.
//
// A container for releases that mounts the part is not in its way: that of the preparer does for as long as its lease runs. Once no step runs in it, or none had an end in time, it
// is removed after the part was emptied, and the runner of qits-system makes it anew, which then has the new repositories (qits-5511). What ran in it runs again. The same goes for those
// that qits-release has requested of the control service, and requests again (nodes-114). Whatever else mounts
// the part, such as a workspace, would go on with what is gone, so it is waited for, without holding up anything.
//
// The mirror starts while that container still runs, so the directory of the repositories stays the same one (emptyGitScript): Docker has a volume mounted once for all containers, and
// as long as one of them runs, the next one gets that mount. On a directory that is gone it cannot start (nodes-96).
func (l *Loop) reset(ctx context.Context, w *control.WantedMirror, o objects, v view, g gateways, one part) (done bool, err error) {
	c, what := v.main, one.reset()
	waits := func(why string) { l.resetWaits = one.what + ": " + why }
	over := func() bool { return l.overtaken(w) || l.takenBack(one) }
	if f := l.notes.ResetFailed; f != nil && f.For == what && l.host.Now().Before(f.Until) {
		waits(fmt.Sprintf("it failed: %s. It is tried again at %s", f.Why, f.Until.UTC().Format(time.RFC3339)))
		return false, nil
	}
	var old mounters
	blocked := func() (bool, error) {
		m, err := l.mounting(ctx, one.dir, one.volume, v, nil)
		if err != nil {
			waits(err.Error())
			return true, err
		}
		if old = m; len(m.stay) > 0 {
			waits("it waits for the end of " + strings.Join(m.stay, ", ") + ", which mounts it")
		}
		return len(m.stay) > 0, nil
	}
	if no, err := blocked(); err != nil || no {
		return false, errors.Join(err, l.waitEnds())
	}
	is := l.how(ctx, c, g)
	if is.alive {
		free, err := l.mayStop(ctx, o, c, is, change{over: over, what: what, patience: resetWait, tells: func(why string, _, _ time.Time) { waits(why) }})
		if err != nil || !free {
			return false, err
		}
		if no, err := blocked(); err != nil || no { // that may have taken long
			return false, errors.Join(err, l.waitEnds(), l.settles(ctx, o, c, is.serves))
		}
	}
	l.log.Info("a part of the mirror is emptied", "part", one.what, "directory", one.dir)
	waits("it is done now")
	if err := l.leadsPast(ctx, o, c, is.alive); err != nil {
		return false, errors.Join(err, l.settles(ctx, o, c, is.serves))
	}
	if err := l.holdRefill(ctx, o, c.ImageID, true); err != nil {
		return false, errors.Join(err, l.settles(ctx, o, c, true))
	}
	if over() {
		return false, l.givesUp(ctx, o, c, is.serves)
	}
	stopped := l.host.Now()
	if err := l.stops(ctx, c); err != nil {
		return false, err
	}
	h := helper{script: emptyScript, dir: one.dir, within: emptyMax}
	if one.what == "git" {
		h = helper{script: emptyGitScript, hostRoot: true, within: emptyMax}
	}
	failed := l.helper(ctx, c.ImageID, h, o)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if failed == nil {
		// Whoever mounts it from here on has the new one.
		if m, err := l.mounting(ctx, one.dir, one.volume, v, old.again); err == nil {
			old = m
		}
		// From here on it is empty, and no later look empties it again.
		failed = l.write(func(n *notes) {
			n.Wait, n.ResetFailed, n.Short, n.Emptied = nil, nil, "", &emptied{Part: one.what, Asked: one.asked, At: l.host.Now().UTC().Round(0), Before: old.again}
		})
	}
	if failed == nil {
		l.filling = filling{}
		if one.what == "git" {
			if l.heldUntil.Sub(l.host.Now()) < emptyMax+trialMax {
				if err := l.holdRefill(ctx, o, c.ImageID, false); err != nil {
					l.log.Warn("steps may begin before the mirror serves again", "error", err)
				}
			}
			if err := l.helper(ctx, c.ImageID, helper{script: deleteGitScript, hostRoot: true, within: emptyMax}, o); err != nil {
				l.log.Warn("the old repositories of the mirror are not all deleted: the next helper goes on with that", "error", err)
			}
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
		}
	} else {
		failed = errors.Join(failed, l.write(func(n *notes) {
			times := 0
			if f := n.ResetFailed; f != nil && f.For == what {
				times = f.Times
			}
			n.Wait = nil
			n.ResetFailed = &resetFailed{For: what, Times: times + 1, Until: l.host.Now().Add(min(resetPause<<min(times, 10), trialPause)), Why: *text(failed.Error())}
		}))
	}
	_, err = l.docker.Start(ctx, c.ID)
	l.marksStart(c)
	serves := false
	if err == nil {
		if serves, _ = l.awaits(ctx, o, c, g, trialMax); serves {
			l.log.Info("the mirror of the node serves again", "after", l.host.Now().Sub(stopped).Round(time.Millisecond), "emptied", one.what)
		}
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if failed != nil {
		waits("it failed: " + failed.Error())
		return false, errors.Join(failed, err, l.settles(ctx, o, c, serves))
	}
	if done, no := l.renewed(ctx, o, c, serves); no != nil || !done {
		return false, errors.Join(err, no)
	}
	l.resetWaits = ""
	return err == nil, errors.Join(err, l.settles(ctx, o, c, serves))
}

// renews is the rest of a reset whose part is empty, when the mirror did not serve at once or this process ended. The mirror is not stopped for it.
func (l *Loop) renews(ctx context.Context, o objects, v view) (done bool, err error) {
	if v.main == nil { // one has to be made first
		return true, nil
	}
	var no error
	if mine(v.main) {
		no = errors.Join(l.starts(ctx, v.main), l.keepRouted(ctx, o, v.main, false))
	}
	g, err := l.gateways(ctx, o)
	no = errors.Join(no, err)
	l.unready, l.resetWaits = "it does not run", l.filling.text // asking tells the report
	done, err = l.renewed(ctx, o, v.main, no == nil && runs(v.main) && l.serves(ctx, g).All())
	if !done {
		err = errors.Join(no, err)
	}
	return done, err
}

// filling is how the mirror gets on after a reset, as this process has seen it: another one gives it its whole time again, as it cannot know whether the machine was off.
type filling struct {
	since time.Time
	// held is the most repositories that the mirror had, and moved since when.
	held  int
	moved time.Time
	// text is how far it is, for the report, as of said.
	text string
	said time.Time
	// ended is when the wait was over, and short why the mirror did not serve then.
	ended time.Time
	short string
}

// repositories is in the answer of a mirror that has not got all of them yet (NotReadyBecause in internal/gitsync/node.go there).
var repositories = regexp.MustCompile(`\b(\d{1,9}) of \d+ repositories held`)

// fills looks how far the mirror is, and is why it is not waited for any longer, "" while it is.
func (l *Loop) fills() (short string) {
	f, now := &l.filling, l.host.Now()
	if f.since.IsZero() {
		f.since, f.moved = now, now
	}
	if m := repositories.FindStringSubmatch(l.unready); m != nil {
		if held, _ := strconv.Atoi(m[1]); held > f.held {
			f.held, f.moved = held, now
		}
	}
	if f.said.IsZero() || now.Sub(f.said) >= watchEvery { // each new text is a report
		f.said, f.text = now, l.notes.Emptied.Part+": it is empty, and waits until the mirror serves: "+l.unready
	}
	l.resetWaits = f.text
	switch {
	case now.Sub(f.moved) >= stallMax:
		return "it made no progress for " + stallMax.String()
	case now.Sub(f.since) >= fillMax:
		return "it did not serve within " + fillMax.String()
	}
	return ""
}

// renewed ends a reset whose part is empty: the containers for releases that have the old content go. Not before the mirror serves again, as one that is made without it does not get
// the repositories, and a step that begins without them fails (nodes-105). A mirror that does not get on is not waited for (fills): then steps go on with what it has, and the report
// says what is missing. No step and no image build begins until the end.
func (l *Loop) renewed(ctx context.Context, o objects, c *engine.Container, serves bool) (done bool, err error) {
	e, f, now := l.notes.Emptied, &l.filling, l.host.Now()
	pends := func(err error) (bool, error) {
		l.nextLook = now.Add(lookSoon)
		return false, errors.Join(err, l.staysHeld(ctx, o, c))
	}
	if f.ended.IsZero() {
		short := l.fills()
		if !serves && short == "" {
			return pends(nil)
		}
		if f.ended = now; serves {
			l.log.Info("the mirror of the node is filled again", "emptied", e.Part, "after", now.Sub(e.At).Round(time.Second))
		} else {
			f.short = "the reset of " + e.Part + " ended although the mirror does not serve: " + short
			l.log.Error(f.short+". Steps go on with what it has", "mirror", l.unready)
		}
	}
	var left []old
	var failed error
	for _, r := range e.Before {
		l.log.Warn("a container for releases is removed for a reset of the mirror: whoever has made it, the runner of qits-system or qits-release, makes it anew, and what ran in it runs again", "container", r.Name)
		if gone := l.docker.Remove(ctx, r.ID, engine.Removal{Force: true, AnonymousVolumes: true}); gone != nil && !engine.IsNoContainer(gone) && !engine.IsConflict(gone) {
			left, failed = append(left, r), errors.Join(failed, gone)
		}
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if failed != nil {
		if now.Sub(f.ended) < holdMax {
			l.resetWaits = e.Part + ": it is empty, and a container with the old content cannot be removed"
			return pends(failed)
		}
		l.log.Error("containers for releases stay with the old content of the mirror: remove them by hand", "containers", left, "error", failed)
	}
	short := f.short
	err = l.write(func(n *notes) {
		n.Emptied, n.Short = nil, short
		if short != "" {
			n.Served = c.ID // as far as it can: else steps would wait for the rest without an end
		}
		switch e.Part {
		case "git":
			n.Resets.Git = max(n.Resets.Git, e.Asked)
		case "packages":
			n.Resets.Packages = max(n.Resets.Packages, e.Asked)
		case "images":
			n.Resets.Images = max(n.Resets.Images, e.Asked)
		}
	})
	if err != nil {
		return pends(err)
	}
	l.filling, l.resetWaits = filling{}, ""
	return true, nil
}

// mounters are the running containers beside the mirror that mount a part of it: the names of those that stay as they are, and those that somebody makes anew once they are gone.
type mounters struct {
	stay  []string
	again []old
}

// mounting finds who mounts a part's directory or legacy volume. Those of again before are known already, so that what Docker says of them now changes nothing.
func (l *Loop) mounting(ctx context.Context, dir, volume string, v view, before []old) (m mounters, err error) {
	all, err := l.docker.Containers(ctx)
	if err != nil {
		return m, err
	}
	runner := slices.ContainsFunc(v.runners, func(c engine.Container) bool { return runs(&c) })
	for _, c := range all {
		if c.State != engine.StateRunning || c.ID == v.main.ID || c.Labels[labelHelper] != "" {
			continue
		}
		d, err := l.docker.Inspect(ctx, c.ID)
		if engine.IsNoContainer(err) {
			continue
		}
		if err != nil {
			return m, err
		}
		if !slices.ContainsFunc(d.Mounts, func(m engine.MountPoint) bool {
			return (m.Type == "volume" && m.Name == volume) || m.Source == dir || strings.HasPrefix(m.Source, dir+"/")
		}) {
			continue
		}
		requested := c.Labels[labelLease] == "" && c.Labels[labelNode] != "" && c.Labels[labelConsumer] == releases
		again := requested || runner && c.Labels[labelLease] != "" && c.Labels[labelSlotType] == slotRelease
		if again { // without its image the node would be without it until the pull is done
			if _, err := l.docker.Image(ctx, d.Image); err != nil {
				if !engine.IsNotFound(err) {
					return m, err
				}
				again = false
			}
		}
		if again && requested && !slices.Contains(before, old{ID: d.ID, Name: d.Name}) {
			forSteps, err := steps.ForSteps(ctx, l.docker, d.ID)
			switch {
			case engine.IsNoContainer(err):
				continue
			case err != nil: // also when it does not run right now: Docker may start it again
				return m, fmt.Errorf("it is not known what runs in %s, which mounts it: %w", d.Name, err)
			}
			again = forSteps
		}
		if again {
			m.again = append(m.again, old{ID: d.ID, Name: d.Name})
		} else {
			m.stay = append(m.stay, d.Name)
		}
	}
	return m, nil
}
