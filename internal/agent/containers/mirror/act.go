package mirror

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/containers"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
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
	g, err := l.gateways(ctx, o)
	if err != nil {
		return err
	}
	if err := l.starts(ctx, v.main); err != nil {
		return err
	}
	return errors.Join(errors.New("the control service does not say how the mirror is to be: it runs as it is"), l.keepTold(ctx, o, v.main.ImageID, l.how(ctx, v.main, g).serves))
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
	g, no := l.gateways(ctx, o)
	if err = errors.Join(err, no); err != nil {
		if mine(v.main) { // it goes on as it is
			err = errors.Join(err, l.starts(ctx, v.main))
		}
		return err
	}
	want := l.made(w, o, secrets.Values, g)
	now := l.host.Now()
	if f := l.notes.Failed; f != nil && (f.Stamp != want.stamp || !now.Before(f.Until)) {
		if err := l.write(func(n *notes) { n.Failed = nil }); err != nil {
			return err
		}
	}

	if mine(v.main) {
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
		if !is.serves && now.Sub(l.tried(v.main, now)) < l.patience() {
			l.nextLook = now.Add(lookSoon)
			return l.keepTold(ctx, o, v.main.ImageID, false)
		}
		if !is.serves {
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
			if err := l.settles(ctx, o, v.main.ImageID, is.serves); err != nil {
				return err
			}
		}
		return fmt.Errorf("the image %s does not serve and is not tried before %s: %s", f.Image, f.Until.UTC().Format(time.RFC3339), f.Why)
	}

	if mine(v.main) && v.main.Labels[label] == want.stamp {
		l.since = time.Time{}
		if v.next != nil && mine(v.next) { // it is not needed any more
			if err := l.docker.Remove(ctx, v.next.ID, engine.Removal{Force: true}); err != nil && !engine.IsNoContainer(err) {
				return err
			}
		}
		if err := l.settles(ctx, o, v.main.ImageID, is.serves); err != nil {
			return err
		}
		return l.resets(ctx, w, node, o, v.main, g)
	}
	return l.replaces(ctx, node, o, v, want, secrets.Login, g, is)
}

// settles ends a hold that nothing needs any more, and tells the steps how the mirror is.
func (l *Loop) settles(ctx context.Context, o objects, image string, serves bool) error {
	if l.held {
		l.release(ctx, o)
	}
	return l.keepTold(ctx, o, image, serves)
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
func (l *Loop) replaces(ctx context.Context, node string, o objects, v view, want made, login *containers.Login, g gateways, is how) error {
	now := l.host.Now()
	if l.pending.stamp != want.stamp {
		l.pending.stamp, l.pending.since = want.stamp, now
	}
	there, err := l.here(ctx, want.image, login)
	if err != nil || !there {
		l.replacement = &control.MirrorReplacement{Image: want.image, Since: l.pending.since.UTC(), Waits: "its image is pulled"}
		if mine(v.main) {
			err = errors.Join(err, l.keepTold(ctx, o, v.main.ImageID, is.serves))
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
		patience := idleWait // also for the first one of this agent: that of the runner serves as well
		if mine(v.main) && v.main.Labels[labelSettings] != want.settings {
			patience = changeWait
		}
		free, err := l.mayStop(ctx, o, v.main, is, patience, func(waits string, until time.Time) {
			l.replacement = &control.MirrorReplacement{Image: want.image, Since: l.since.UTC(), Until: &until, Waits: waits}
		})
		if err != nil || !free {
			return err
		}
	}
	return l.swaps(ctx, node, o, v, want, g)
}

// mayStop is whether the mirror may be stopped now, on behalf of a change that has so much patience with what runs. When it is true, no step begins any more, and the caller goes on
// at once. The mirror is alive.
func (l *Loop) mayStop(ctx context.Context, o objects, c *engine.Container, is how, patience time.Duration, tells func(waits string, until time.Time)) (bool, error) {
	now := l.host.Now()
	if l.since.IsZero() {
		l.since = now
	}
	until := l.since.Add(patience)
	drains := !now.Before(until)
	stays := func(waits string) error {
		tells(waits, until.UTC())
		return l.settles(ctx, o, c.ImageID, is.serves)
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
	if err := l.hold(ctx, o, c.ImageID, now.Add(most)); err != nil {
		return false, errors.Join(err, l.settles(ctx, o, c.ImageID, is.serves))
	}
	waits := l.busy(ctx) // again: one may have begun before it was told
	if waits == "" {
		return true, nil
	}
	if !drains {
		return false, stays(waits)
	}
	l.log.Info("the mirror of the node found no idle moment: no step begins until it is replaced", "for", drainMax, "waits", waits)
	for end := now.Add(drainMax); waits != "" && l.host.Now().Before(end); waits = l.busy(ctx) {
		tells(waits, until.UTC())
		if !l.waits(ctx) {
			return false, ctx.Err()
		}
	}
	if waits != "" {
		l.log.Warn("the mirror of the node is stopped although something reads through it, which may fail now", "waits", waits)
	}
	return true, nil
}

// swaps puts the next mirror in the place of the one that is there. The steps are told before that no new one begins, and when it was stopped.
func (l *Loop) swaps(ctx context.Context, node string, o objects, v view, want made, g gateways) error {
	began := l.host.Now()
	if err := l.write(func(n *notes) { n.Trial = &trial{Stamp: want.stamp, Image: want.image, Since: began} }); err != nil {
		return err
	}
	l.since = time.Time{}
	l.log.Info("the mirror of the node is replaced", "image", want.image)
	if err := l.tell(ctx, o, want.image, holdReason, began.Add(holdMax), v.main != nil); err != nil {
		if v.main != nil && l.how(ctx, v.main, g).alive {
			return err // nothing has changed yet
		}
		l.log.Warn("the mirror does not serve, and is replaced all the same", "error", err)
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
		if l.awaits(ctx, v.next, g, l.patience()) {
			l.log.Info("the mirror of the node serves again", "after", l.host.Now().Sub(stopped).Round(time.Millisecond), "image", want.image)
			if now.before != nil {
				err = l.proven(ctx, v.next, now.before)
			} else {
				err = l.write(func(n *notes) { n.Trial, n.Lost = nil, 0 })
			}
			return errors.Join(err, l.settles(ctx, o, v.next.ImageID, true))
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		why = "it did not serve within " + l.patience().String()
	}
	if now.before == nil {
		return errors.Join(errors.New("the new mirror: "+why), l.settles(ctx, o, v.next.ImageID, false))
	}
	return l.goesBack(ctx, o, now, g, why)
}

func (l *Loop) stops(ctx context.Context, c *engine.Container) error {
	if _, err := l.docker.Stop(ctx, c.ID, stopTimeout); err != nil && !engine.IsNoContainer(err) {
		return err
	}
	return nil
}

// awaits is whether a mirror serves with all parts within a time.
func (l *Loop) awaits(ctx context.Context, c *engine.Container, g gateways, within time.Duration) bool {
	for end := l.host.Now().Add(within); ; {
		if l.serves(ctx, g).All() {
			return l.hasServed(c.ID) == nil
		}
		if !l.host.Now().Before(end) || !l.waits(ctx) {
			return false
		}
	}
}

// goesBack has the mirror before run again in the place of one that does not serve. That of the runner of qits-system too: once the failed one is gone, the runner has it again.
func (l *Loop) goesBack(ctx context.Context, o objects, v view, g gateways, why string) error {
	if d, err := l.docker.Inspect(ctx, v.main.ID); err == nil && !d.State.Running {
		why += fmt.Sprintf(", and ended with %d", d.State.ExitCode)
	}
	now := l.host.Now()
	f := &failed{Stamp: v.main.Labels[label], Image: v.main.Image, Back: now, Until: now.Add(trialPause), Why: why}
	l.log.Error("the new mirror of the node does not serve: the one before comes back", "image", f.Image, "why", why, "again", f.Until)
	if err := l.write(func(n *notes) { n.Trial, n.Failed, n.Lost = nil, f, n.Lost+1 }); err != nil {
		return err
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
	serves := err == nil && l.awaits(ctx, v.before, g, trialMax)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if gone := l.docker.Remove(ctx, v.main.ID, engine.Removal{Force: true}); gone != nil && !engine.IsNoContainer(gone) {
		err = errors.Join(err, gone)
	}
	if ofTheRunner(v.before) {
		// Its files are the runner's from now on, which writes what it finds. Until its next look they say what is so.
		l.release(ctx, o)
		err = errors.Join(err, l.keepTold(ctx, o, v.before.ImageID, serves))
		l.told.known = false
		return errors.Join(err, errors.New("the new mirror does not serve, and that of the runner runs again: "+why))
	}
	return errors.Join(err, l.settles(ctx, o, v.before.ImageID, serves), errors.New("the new mirror does not serve, and the one before runs again: "+why))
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
		if err := remove(own(v.next), own(v.before)); err != nil {
			return err
		}
		if l.held {
			l.release(ctx, o)
		}
		l.since, l.told = time.Time{}, told{}
		if l.notes.Trial != nil || l.notes.Failed != nil || l.notes.Lost > 0 {
			return l.write(func(n *notes) { n.Trial, n.Failed, n.Lost = nil, nil, 0 })
		}
		return nil
	}
	if !slices.ContainsFunc(v.runners, func(c engine.Container) bool { return runs(&c) }) {
		// Nobody would start one.
		return errors.Join(errors.New("the runner of qits-system does not run here, so the mirror cannot go back to it: the agent keeps it"), l.manages(ctx, w, node, o, v))
	}
	g, err := l.gateways(ctx, o)
	if err != nil {
		return err
	}
	if is := l.how(ctx, v.main, g); is.alive {
		free, err := l.mayStop(ctx, o, v.main, is, changeWait, func(waits string, until time.Time) {
			l.replacement = &control.MirrorReplacement{Image: v.main.Image, Since: l.since.UTC(), Until: &until, Waits: "it goes back to the runner of qits-system: " + waits}
		})
		if err != nil || !free {
			return err
		}
	}
	l.log.Info("the mirror of the node goes back to the runner of qits-system")
	if err := l.tell(ctx, o, v.main.ImageID, notServedText, l.host.Now().Add(notServedFor), true); err != nil {
		return err
	}
	if err := l.stops(ctx, v.main); err != nil {
		return err
	}
	if err := remove(own(v.next), own(v.before), v.main); err != nil { // the mirror last: until then the runner waits
		return err
	}
	l.release(ctx, o)
	l.since, l.told = time.Time{}, told{}
	return l.write(func(n *notes) { n.Trial, n.Failed, n.Lost = nil, nil, 0 })
}

// resets empties the parts for which that was asked since the last time. The mirror fills them again from the platform.
func (l *Loop) resets(ctx context.Context, w *control.WantedMirror, node string, o objects, c *engine.Container, g gateways) error {
	for _, one := range []struct {
		what, volume string
		asked        int64
		done         *int64
	}{
		{"git", o.git, w.Resets.Git, &l.notes.Resets.Git}, {"packages", o.packages, w.Resets.Packages, &l.notes.Resets.Packages}, {"images", o.images, w.Resets.Images, &l.notes.Resets.Images},
	} {
		if one.asked <= *one.done {
			continue
		}
		waits := func(why string) { l.resetWaits = one.what + ": " + why }
		users, err := l.mounting(ctx, one.volume, one.volume == o.git, c.ID)
		if err != nil {
			waits(err.Error())
			return err
		}
		if len(users) > 0 { // they would go on with repositories that are gone
			waits("it waits for the end of " + strings.Join(users, ", ") + ", which mounts it")
			return nil
		}
		if is := l.how(ctx, c, g); is.alive {
			free, err := l.mayStop(ctx, o, c, is, changeWait, func(why string, _ time.Time) { waits(why) })
			if err != nil || !free {
				return err
			}
		}
		l.log.Info("a part of the mirror is emptied", "part", one.what, "volume", one.volume)
		waits("it is done now")
		if err := l.tell(ctx, o, c.ImageID, holdReason, l.host.Now().Add(emptyMax+holdMax), true); err != nil {
			return errors.Join(err, l.settles(ctx, o, c.ImageID, true))
		}
		if err := l.stops(ctx, c); err != nil {
			return err
		}
		h := helper{script: emptyScript, volume: one.volume, within: emptyMax}
		if one.volume == o.git {
			h = helper{script: emptyGitScript, hostRoot: true, within: emptyMax}
		}
		failed := l.helper(ctx, c.ImageID, h, o)
		_, err = l.docker.Start(ctx, c.ID)
		if failed == nil {
			failed = l.write(func(n *notes) {
				switch one.volume {
				case o.git:
					n.Resets.Git = one.asked
				case o.packages:
					n.Resets.Packages = one.asked
				case o.images:
					n.Resets.Images = one.asked
				}
			})
		}
		l.since, l.resetWaits = time.Time{}, ""
		serves := err == nil && l.awaits(ctx, c, g, trialMax)
		if err := errors.Join(failed, err, l.settles(ctx, o, c.ImageID, serves)); err != nil {
			waits("it failed: " + err.Error())
			return err
		}
	}
	return nil
}

// mounting are the running containers beside the mirror that mount a volume of it, or with the repositories their directory itself.
func (l *Loop) mounting(ctx context.Context, volume string, repositories bool, but string) (users []string, err error) {
	all, err := l.docker.Containers(ctx)
	if err != nil {
		return nil, err
	}
	for _, c := range all {
		if c.State != engine.StateRunning || c.ID == but || c.Labels[labelHelper] != "" {
			continue
		}
		d, err := l.docker.Inspect(ctx, c.ID)
		if engine.IsNoContainer(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(d.Mounts, func(m engine.MountPoint) bool {
			return m.Type == "volume" && m.Name == volume || repositories && (m.Source == directory || strings.HasPrefix(m.Source, directory+"/"))
		}) {
			users = append(users, d.Name)
		}
	}
	return users, nil
}
