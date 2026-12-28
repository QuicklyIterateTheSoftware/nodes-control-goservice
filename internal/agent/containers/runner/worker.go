package runner

import (
	"cmp"
	"context"
	"errors"
	"reflect"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// errOtherDaemon is of a look during which Docker was started anew.
var errOtherDaemon = errors.New("Docker was started anew meanwhile")

// maxSteps is far more than any way to a goal has. Whoever gets there goes in a circle.
const maxSteps = 50

// result is how a step went.
type result struct {
	more    bool          // look again at once
	failing bool          // it goes on after the pause only, unless the list changes
	pause   time.Duration // 0 is until something happens
	at      time.Time     // instead of a pause
	trouble string        // for people
	silent  bool          // Docker did not answer
	daemon  time.Time     // the Docker daemon of the step, zero for a fault of the agent
}

// kick lets the worker of a container look, soon. forced is for what changes the goal: it does not wait for the end of a
// pause. The lock is held.
func (r *Runner) kick(id string, forced bool) {
	if id == "" || r.ctx == nil || r.ctx.Err() != nil {
		return
	}
	it := r.items[id]
	if it == nil {
		it = &item{}
		r.items[id] = it
	}
	if it.busy {
		it.dirty, it.forced = true, it.forced || forced
		return
	}
	if it.failing && !forced && r.host.Now().Before(it.again) {
		return
	}
	it.busy, it.failing, it.again = true, false, time.Time{}
	ctx := r.ctx
	r.wg.Go(func() { r.work(ctx, id, it) })
}

// work is the worker. There is at most one for each container.
func (r *Runner) work(ctx context.Context, id string, it *item) {
	for steps := 1; ; steps++ {
		s := r.goal(id, it)
		var res result
		if r.guard("the work on container "+id, func() { res = r.step(ctx, id, it, s) }) {
			res = result{failing: true, pause: lookEvery, trouble: "the agent of the node has a fault with this container; its log says more"}
		}
		if res.more && steps >= maxSteps {
			res = result{failing: true, pause: lookEvery, trouble: "it does not get to what is wanted"}
		}
		if r.rests(ctx, id, it, s, res) {
			return
		}
	}
}

// stage is where the runner is in learning the list. The lock is held.
func (r *Runner) stage() int {
	switch {
	case r.settled:
		return 3
	case r.list == nil:
		return 0
	case r.noNotes:
		return 2
	default:
		return 1
	}
}

// goal is what is wanted now.
func (r *Runner) goal(id string, it *item) situation {
	r.mu.Lock()
	defer r.mu.Unlock()
	it.dirty, it.forced = false, false
	s := situation{leaving: map[string]bool{}, stage: r.stage()}
	s.sure = s.stage != 1
	if !r.settled { // the notes are not ready for the list
		return s
	}
	s.want = r.wanted[id]
	s.remove = s.want == nil && r.removals[control.Removal{Kind: control.RemoveContainer, ID: id}]
	for _, v := range r.volumes {
		if r.leaves(v.Labels[labelID]) && !isShared(v.Name) {
			s.leaving[v.Name] = true
		}
	}
	return s
}

// leaves reports whether a volume has to be removed. The lock is held.
func (r *Runner) leaves(volume string) bool {
	return volume != "" && r.removals[control.Removal{Kind: control.RemoveVolume, ID: volume}]
}

// rests ends the worker, unless there is more to do.
func (r *Runner) rests(ctx context.Context, id string, it *item, s situation, res result) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() == nil {
		if s.stage != r.stage() {
			if r.settled || r.noNotes || it.forced || it.dirty {
				return false
			}
			it.busy, it.failing, it.daemon, it.again = false, false, time.Time{}, time.Time{}
			if res.silent {
				r.askNow(true)
			}
			if it.shown == nil && it.listed == nil && it.trouble == "" {
				delete(r.items, id)
				r.askNow(false)
			}
			r.lookedAtAll()
			return true
		}
		if it.trouble != res.trouble {
			it.trouble = res.trouble
			r.host.Changed()
		}
		if res.failing && s.sure {
			it.tried = true
		}
		if res.more || it.forced || it.dirty && !res.failing {
			return false
		}
	}
	it.busy, it.failing, it.daemon = false, res.failing, res.daemon
	if it.again = res.at; res.pause > 0 {
		it.again = r.host.Now().Add(res.pause)
	}
	if res.silent {
		r.askNow(true) // whether Docker is there at all. Only now: the look ends the pause when another daemon runs
	}
	if it.shown == nil && it.trouble == "" {
		delete(r.items, id)
		r.askNow(false) // the revision may be carried out with this
	}
	r.lookedAtAll()
	return true
}

// lookedAtAll sees whether the first report is complete. The lock is held.
func (r *Runner) lookedAtAll() {
	if r.seen || !r.everUp || r.list != nil && !r.settled && !r.noNotes {
		return
	}
	for _, it := range r.items {
		if !it.tried {
			return
		}
	}
	r.seen = true
	r.host.Changed()
}

func (r *Runner) step(ctx context.Context, id string, it *item, s situation) (res result) {
	defer func() { res.daemon = s.daemon }()
	if err := r.observe(ctx, id, it, &s); err != nil {
		return r.blame(ctx, "it cannot be looked at", err)
	}
	p := decide(s)
	r.publish(ctx, id, it, &s, &p)
	return r.do(ctx, id, it, &s, p)
}

// observe asks Docker for what has the label with this ID, and brings the notes up to it.
func (r *Runner) observe(ctx context.Context, id string, it *item, s *situation) error {
	select {
	case r.reads <- struct{}{}:
		defer func() { <-r.reads }()
	case <-ctx.Done():
		return ctx.Err()
	}
	s.daemon = r.o.DaemonStart()
	there, err := r.find(ctx, id)
	if err != nil {
		return err
	}
	s.there = there
	if !r.o.DaemonStart().Equal(s.daemon) {
		return errOtherDaemon
	}
	s.now = r.host.Now()
	made, runs := int64(0), false
	for i := range there {
		made, runs = max(made, generation(&there[i])), runs || there[i].State.Running
	}
	if s.want != nil && s.want.Wanted != control.WantedEnded && made > 0 {
		// The container tells what a crash kept from the notes.
		if err := r.notes.change(id, func(n *note) {
			n.Made = max(n.Made, made)
			if runs {
				n.Unsure = false
			}
		}); err != nil {
			return err
		}
	}
	s.note = r.notes.get(id)
	if err := r.recheckLeaving(ctx, s); err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	it.mounts = nil
	for i := range there {
		for _, m := range there[i].Mounts {
			if m.Type == "volume" {
				it.mounts = append(it.mounts, m.Name)
			}
		}
	}
	if len(there) == 0 {
		return nil
	}
	d := &there[0]
	switch now := runOf(d); {
	case d.State.Running:
		if d.State.StartedAt.Before(s.daemon) { // only live-restore does that
			it.outlived, it.survived = now, s.daemon
		}
	case !it.exit.is(now):
		it.exit, it.exitSeen = now, s.now
	}
	s.exitSeen = it.exitSeen
	s.outlived = it.outlived.is(runOf(d)) && it.survived.Equal(s.daemon)
	s.unsure = it.unsure
	if w := s.want; w != nil && it.refused.container == d.ID && it.refused.bytes == bytesOf(w) && s.now.Before(it.refused.until) {
		s.refused = it.refused.text
	}
	return nil
}

// recheckLeaving asks Docker about the volumes for whose sake a container would be removed: the name may be that of a new one.
func (r *Runner) recheckLeaving(ctx context.Context, s *situation) error {
	for i := range s.there {
		for _, m := range s.there[i].Mounts {
			if !s.leaving[m.Name] {
				continue
			}
			v, err := r.docker.Volume(ctx, m.Name)
			if err != nil && !engine.IsNotFound(err) {
				return err
			}
			r.mu.Lock()
			if err != nil || !r.leaves(v.Labels[labelID]) {
				delete(s.leaving, m.Name)
			}
			r.mu.Unlock()
		}
	}
	return nil
}

// find gives the containers of an ID, the newest generation first, and of one generation the one with the right name.
func (r *Runner) find(ctx context.Context, id string) ([]engine.Details, error) {
	list, err := r.docker.Containers(ctx, labelID+"="+id)
	if err != nil {
		return nil, err
	}
	out := []engine.Details{}
	for _, l := range list {
		d, err := r.docker.Inspect(ctx, l.ID)
		if engine.IsNoContainer(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	slices.SortStableFunc(out, func(a, b engine.Details) int {
		named := func(d engine.Details) int {
			if d.Name == containerName(id) {
				return 0
			}
			return 1
		}
		return cmp.Or(cmp.Compare(generation(&b), generation(&a)), cmp.Compare(named(a), named(b)), b.Created.Compare(a.Created))
	})
	return out, nil
}

// publish makes a decision what the reports say.
func (r *Runner) publish(ctx context.Context, id string, it *item, s *situation, p *plan) {
	var shown *control.ReportedContainer
	docker, running := "", ""
	for _, d := range choose(s.there, isRunning) {
		running = d.ID
		break
	}
	if p.state != "" {
		shown = &control.ReportedContainer{ID: id, Generation: p.generation, State: p.state, Health: "none"}
		if s.want != nil {
			shown.Consumer, shown.Image = s.want.Consumer, s.want.Spec.Image
		}
		if d := p.shown; d != nil {
			docker = d.ID
			r.describe(ctx, it, shown, d)
		}
		if p.problem != "" {
			problem := clip(p.problem)
			shown.Problem = &problem
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.stage != r.stage() {
		return
	}
	if s.sure {
		it.tried, it.listed = true, nil
	}
	if it.running != running {
		it.running, it.used = running, nil
		r.measured = time.Time{} // it is measured soon
	}
	it.docker = docker
	if d := p.shown; d != nil && d.State.Running {
		shown.LimitMb, shown.LimitChange = it.inForce(s.want, d)
	}
	if !reflect.DeepEqual(it.shown, shown) {
		it.shown = shown
		r.host.Changed()
	}
	r.lookedAtAll()
}

// inForce is the memory limit of a container that runs, in MiB, and the number of the change that it belongs to, each nil when
// it is not known. Docker writes a new limit down before the kernel has it, so what it says counts only when it has answered the
// last change: only the worker of the container changes it, and waits for that. The lock is held.
func (it *item) inForce(w *control.WantedContainer, d *engine.Details) (mb, change *int64) {
	if it.unsure == d.ID || d.Memory < 1<<20 {
		return nil, nil
	}
	if w != nil && w.MemoryChange > 0 && generation(d) == w.Generation && limited(d, w) {
		it.limit = limit{d.ID, d.Memory, w.MemoryChange}
	}
	if of := it.limit; of.container == d.ID && of.bytes == d.Memory {
		change = &of.change
	}
	in := d.Memory >> 20
	return &in, change
}

// describe adds what Docker says of a container.
func (r *Runner) describe(ctx context.Context, it *item, c *control.ReportedContainer, d *engine.Details) {
	c.Consumer, c.Image = cmp.Or(d.Labels[labelConsumer], c.Consumer), d.Image
	st := d.State
	if !st.StartedAt.IsZero() && c.State != control.StateStarting {
		at := st.StartedAt
		c.StartedAt = &at
	}
	if st.Running && !st.Restarting {
		c.Health = cmp.Or(st.Health, "none")
	} else if c.StartedAt != nil {
		if !st.FinishedAt.IsZero() {
			at := st.FinishedAt
			c.FinishedAt = &at
		}
		code := st.ExitCode
		c.ExitCode = &code
	}
	c.OutOfMemory = st.OOMKilled
	if st.Error != "" && !st.Running {
		problem := clip(secretsIn(d).text(st.Error))
		c.Problem = &problem
	}
	if _, hash, err := r.document(ctx, *d); err == nil {
		c.InspectHash = &hash
	}
	r.mu.Lock()
	digest, known := it.digest, it.digestOf == d.ID
	r.mu.Unlock()
	if !known && d.ImageID != "" {
		image, err := r.docker.Image(ctx, d.ImageID)
		if known = err == nil || engine.IsNotFound(err); known {
			digest = image.Digest(d.Image)
			r.mu.Lock()
			it.digest, it.digestOf = digest, d.ID
			r.mu.Unlock()
		}
	}
	if digest != "" {
		c.ImageDigest = &digest
	}
}

// listedOnly is a container of which only the line in Docker's list is known.
func listedOnly(id string, l *engine.Container) control.ReportedContainer {
	d := engine.Details{Labels: l.Labels, State: engine.State{Status: l.State}}
	return control.ReportedContainer{ID: id, Generation: generation(&d), Consumer: l.Labels[labelConsumer], State: natural(&d), Health: "none", Image: l.Image}
}

// clip cuts a text for people to what the service keeps of it.
func clip(text string) string {
	const most = 900
	all := []rune(text)
	if len(all) <= most {
		return text
	}
	return string(all[:most]) + "…"
}
