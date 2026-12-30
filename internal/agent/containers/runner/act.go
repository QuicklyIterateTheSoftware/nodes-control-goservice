package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// do does the step of a plan.
func (r *Runner) do(ctx context.Context, id string, it *item, s *situation, p plan) result {
	switch p.act {
	case forget:
		if s.want == nil && !s.remove {
			return result{}
		}
		if err := r.notes.edit(func(of map[string]note) { delete(of, id) }); err != nil {
			return r.blame(ctx, "it is gone, and that cannot be noted", err)
		}
		return result{}
	case stopThem:
		for _, d := range p.on {
			if err := r.stop(ctx, s, &d); err != nil {
				return r.blame(ctx, "it cannot be stopped", err)
			}
		}
	case clearThem:
		g := s.want.Generation
		if err := r.notes.change(id, func(n *note) { n.Cleared = g }); err != nil {
			return r.blame(ctx, "its volume cannot be removed", err)
		}
		return r.remove(ctx, s, p.on)
	case removeThem:
		return r.remove(ctx, s, p.on)
	case makeIt:
		return r.make(ctx, id, it, s, p.on)
	case startIt:
		return r.start(ctx, id, it, s, &p.on[0])
	case resizeIt:
		return r.resize(ctx, it, s, &p.on[0])
	case noteTheExit:
		ended := runOf(&p.on[0])
		if err := r.notes.change(id, func(n *note) { n.Exit = ended }); err != nil {
			return r.blame(ctx, "its end cannot be noted", err)
		}
	default:
		out := result{}
		if p.again > 0 {
			out.at = s.now.Add(p.again)
		}
		return out
	}
	return result{more: true}
}

// blame is for what did not work and is no failure of the container: it is tried again.
func (r *Runner) blame(ctx context.Context, what string, err error, hide ...veil) result {
	if ctx.Err() != nil {
		return result{}
	}
	text := words(err)
	for _, v := range hide {
		text = v.text(text)
	}
	if errors.Is(err, errOtherDaemon) {
		return result{failing: true, pause: time.Second}
	}
	if !silent(err) {
		r.log.Warn("a container has to wait", "why", what, "error", text)
	}
	return result{failing: true, pause: tryAgain, trouble: clip(what + ": " + text), silent: silent(err)}
}

// silent reports whether Docker did not answer.
func silent(err error) bool { return engine.IsUnreachable(err) || engine.IsTimeout(err) }

// words are an error's for people, without how the agent talks to Docker.
func words(err error) string {
	var e *engine.Error
	if silent(err) {
		return "Docker does not answer"
	}
	if errors.As(err, &e) {
		return e.Message
	}
	return err.Error()
}

// itsFault reports whether an error is a failure of the container, and not of Docker, which may be about to end.
func (r *Runner) itsFault(ctx context.Context, err error, daemon time.Time) bool {
	if ctx.Err() != nil || silent(err) {
		return false
	}
	var e *engine.Error
	if errors.As(err, &e) && (e.Status == 200 || e.Status >= 500) {
		if _, err := r.docker.Version(ctx); err != nil || !r.o.DaemonStart().Equal(daemon) {
			return false
		}
	}
	return ctx.Err() == nil
}

// fails notes that a generation failed. It is not tried again.
func (r *Runner) fails(ctx context.Context, id string, generation int64, reason string) result {
	return r.failsWith(ctx, id, generation, reason, false)
}

// pullFails notes that a generation failed while pulling or inspecting its image, before any old container was removed.
func (r *Runner) pullFails(ctx context.Context, id string, generation int64, reason string) result {
	return r.failsWith(ctx, id, generation, reason, true)
}

func (r *Runner) failsWith(ctx context.Context, id string, generation int64, reason string, pullFailed bool) result {
	if ctx.Err() != nil {
		return result{}
	}
	r.log.Warn("a container failed", "container", id, "generation", generation, "reason", reason)
	if err := r.notes.change(id, func(n *note) { n.Failed, n.Reason, n.PullFailed = generation, clip(reason), pullFailed }); err != nil {
		return r.blame(ctx, "it failed, and that cannot be noted", err)
	}
	return result{more: true}
}

func (r *Runner) stop(ctx context.Context, s *situation, d *engine.Details) error {
	timeout := 10 * time.Second
	if s.want != nil && s.want.Spec.StopTimeoutSeconds != nil {
		timeout = time.Duration(*s.want.Spec.StopTimeoutSeconds) * time.Second
	}
	_, err := r.docker.Stop(ctx, d.ID, timeout)
	if engine.IsNoContainer(err) {
		return nil
	}
	return err
}

// remove ends containers for good. Volumes with a name stay.
func (r *Runner) remove(ctx context.Context, s *situation, all []engine.Details) result {
	for _, d := range all {
		if d.State.Running {
			if err := r.stop(ctx, s, &d); err != nil && (silent(err) || ctx.Err() != nil) {
				return r.blame(ctx, "it cannot be stopped", err)
			}
		}
		err := r.docker.Remove(ctx, d.ID, engine.Removal{Force: true, AnonymousVolumes: true})
		switch {
		case engine.IsRemovalInProgress(err):
			return result{failing: true, pause: time.Second}
		case err != nil && !engine.IsNoContainer(err):
			return r.blame(ctx, "Docker does not remove the container", err)
		}
	}
	r.ask(false) // a volume may be free now
	return result{more: true}
}

func (r *Runner) resize(ctx context.Context, it *item, s *situation, d *engine.Details) result {
	want := bytesOf(s.want)
	if !s.held.raises(d, want) && !d.State.Restarting { // one that waits for its restart has nothing in memory
		if may, res := r.mayShrink(ctx, it, s, d); !may {
			return res
		}
	}
	r.mu.Lock()
	if it.sending = want; it.forced && s.held.known(d) && want > s.held.most {
		r.unknownLimit(it) // the list has another limit already
	}
	r.mu.Unlock()
	warnings, err := r.docker.UpdateMemory(ctx, d.ID, want, withSwap(s.want))
	r.mu.Lock()
	it.sending = 0
	r.mu.Unlock()
	if engine.IsNoContainer(err) {
		return result{more: true}
	}
	if err != nil && !r.itsFault(ctx, err, s.daemon) {
		r.mu.Lock()
		if it.held.container == d.ID { // else it stays unknown
			it.held.most, it.held.sure = max(it.held.most, want), false
		}
		it.refused = refusal{}
		r.unknownLimit(it)
		r.mu.Unlock()
		return r.blame(ctx, "its memory cannot be changed", err, secretsIn(d))
	}
	why := "Docker kept the old limit"
	if err != nil {
		why = secretsIn(d).text(words(err))
	}
	if err != nil || len(warnings) > 0 {
		r.log.Warn("the memory of a container", "container", s.want.ID, "mebibytes", s.want.MemoryMb, "error", why, "warnings", warnings)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		it.held = held{d.ID, want, true}
	}
	// After a success it does not count, unless the limit is not what it should be.
	it.refused = refusal{container: d.ID, bytes: want, until: s.now.Add(memoryAgain),
		text: clip(fmt.Sprintf("it runs on with the memory that it had: %d MiB could not be set: %s", s.want.MemoryMb, why))}
	return result{more: true}
}

// unknownLimit takes back what the reports say of the limit in force. The lock is held.
func (r *Runner) unknownLimit(it *item) {
	if it.shown == nil || it.shown.LimitMb == nil {
		return
	}
	shown := *it.shown // the old one was given away
	shown.LimitMb, shown.LimitChange = nil, nil
	it.shown = &shown
	r.host.Changed()
}

// start starts a container that is there. That it was made is noted by now.
func (r *Runner) start(ctx context.Context, id string, it *item, s *situation, d *engine.Details) result {
	if err := r.ownNetwork(ctx, s.want); err != nil {
		if r.itsFault(ctx, err, s.daemon) {
			r.noStart(s.want.Spec.Image, err, words(err))
			return r.fails(ctx, id, generation(d), words(err))
		}
		return r.blame(ctx, "its network is missing", err)
	}
	// Only a container of the wanted generation is started, so the directories are its own. They can be others than at the create.
	if err := checkDirectories(r.o.Lstat, s.want.Spec.Directories); err != nil {
		return r.fails(ctx, id, generation(d), err.Error())
	}
	if err := r.ensureDirectories(ctx, s.want, engine.Image{}, false); err != nil {
		return r.fails(ctx, id, generation(d), err.Error())
	}
	again := !d.State.StartedAt.IsZero()
	if again {
		r.log.Info("a container is started again: its machine or its Docker went down", "container", id, "ended", d.State.FinishedAt)
	}
	_, err := r.docker.Start(ctx, d.ID)
	switch {
	case engine.IsNoContainer(err):
		return result{more: true}
	case engine.IsConflict(err): // somebody removes it
		return result{failing: true, pause: time.Second}
	case err != nil && r.itsFault(ctx, err, s.daemon):
		r.noStart(s.want.Spec.Image, err, secretsIn(d).text(words(err)))
		return r.fails(ctx, id, generation(d), "the container could not be started: "+secretsIn(d).text(words(err)))
	case err != nil:
		return r.blame(ctx, "it cannot be started", err, secretsIn(d))
	}
	r.started()
	r.mu.Lock()
	it.held = held{d.ID, d.Memory, true}
	r.mu.Unlock()
	if again {
		// Only after it: a note without a start would leave it stopped.
		if err := r.notes.change(id, func(n *note) { n.Again = s.daemon }); err != nil {
			r.log.Warn("the start of a container cannot be noted", "container", id, "error", err)
		}
	}
	return result{more: true}
}

// make goes one step towards a container of a new generation: the image, the end of the old ones, or the container.
func (r *Runner) make(ctx context.Context, id string, it *item, s *situation, old []engine.Details) result {
	w := s.want
	secrets, err := r.host.Open(w)
	if err != nil {
		return r.fails(ctx, id, w.Generation, err.Error())
	}
	hide := veilOf(secrets)
	bad := func(what string, err error) result {
		if r.itsFault(ctx, err, s.daemon) {
			r.noStart(w.Spec.Image, err, hide.text(words(err)))
			return r.fails(ctx, id, w.Generation, what+": "+hide.text(words(err)))
		}
		return r.blame(ctx, what, err, hide)
	}
	im, err := r.docker.Image(ctx, w.Spec.Image)
	if engine.IsNotFound(err) {
		return r.fetch(ctx, id, it, s, secrets)
	} else if err != nil {
		if r.itsFault(ctx, err, s.daemon) {
			return r.pullFails(ctx, id, w.Generation, "the image cannot be used: "+hide.text(words(err)))
		}
		return r.blame(ctx, "the image cannot be used", err, hide)
	}
	if old != nil { // before the volumes: they are shared
		return r.remove(ctx, s, old)
	}

	r.mu.Lock()
	network, apparmor := r.list.Network.Name, r.apparmor
	r.mu.Unlock()
	spec, err := r.specOf(w, network, secrets.Values, apparmor)
	if err != nil {
		return bad("the container cannot be made", err)
	}
	if err := r.ownNetwork(ctx, w); err != nil {
		return bad("the network for containers is missing", err)
	}
	defer r.ask(false) // new volumes are reported
	for _, m := range w.Spec.Volumes {
		if waits, err := r.ownVolume(ctx, w, m); err != nil {
			return bad("the volume "+m.Name+" cannot be made", err)
		} else if waits {
			return result{failing: true, pause: tryAgain, trouble: "it waits until the volume " + m.DockerName + " of before is removed, which something still uses"}
		}
	}
	for _, m := range w.Spec.SharedVolumes {
		if err := r.sharedVolume(ctx, w, m); err != nil {
			return bad("the shared volume "+m.Name+" cannot be made", err)
		}
	}
	if err := checkDirectories(r.o.Lstat, w.Spec.Directories); err != nil {
		return r.fails(ctx, id, w.Generation, err.Error())
	}
	if err := r.ensureDirectories(ctx, w, im, true); err != nil {
		return r.fails(ctx, id, w.Generation, err.Error())
	}
	_, warnings, err := r.docker.Create(ctx, spec)
	if len(warnings) > 0 {
		r.log.Warn("Docker warns about a new container", "container", id, "warnings", warnings)
	}
	switch {
	case engine.IsConflict(err):
		return r.nameTaken(ctx, id, w, err)
	case engine.IsNotFound(err) && r.vanishes(it, w.Generation):
		return result{more: true}
	case err != nil:
		return bad("the container could not be made", err)
	}
	r.log.Info("a container is made", "container", id, "generation", w.Generation)
	// The next look notes that it was made, before anything starts it.
	return result{more: true}
}

// vanishes counts how often an image is gone that was there a moment ago, and reports whether that may still be chance.
func (r *Runner) vanishes(it *item, generation int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if it.vanishedG != generation {
		it.vanished, it.vanishedG = 0, generation
	}
	it.vanished++
	return it.vanished < 3
}

// nameTaken finds out who has the name of a container.
func (r *Runner) nameTaken(ctx context.Context, id string, w *control.WantedContainer, conflict error) result {
	d, err := r.docker.Inspect(ctx, containerName(id))
	switch {
	case engine.IsNoContainer(err): // no more
		return result{failing: true, pause: time.Second}
	case err != nil:
		return r.blame(ctx, "its name is taken", err)
	case d.Labels[labelID] == id: // a call that seemed lost has made it
		return result{more: true}
	case d.Name != containerName(id):
		return r.blame(ctx, "it cannot be made", conflict)
	}
	return r.fails(ctx, id, w.Generation, "the name "+containerName(id)+" is taken by a container that is not of this network; it is left alone")
}

var errTaken = errors.New("there is one of this name that is not of this network, or belongs to something else; it is left alone")

// ownVolume makes a volume of the container, or finds that it is there. waits: one of before has its name and is still to be removed.
func (r *Runner) ownVolume(ctx context.Context, w *control.WantedContainer, m control.Mount) (waits bool, err error) {
	defer r.holdName("volume " + m.DockerName)()
	v, err := r.docker.Volume(ctx, m.DockerName)
	if err == nil && v.Labels[labelID] != m.ID {
		r.mu.Lock()
		leaves := r.leaves(v.Labels[labelID])
		r.mu.Unlock()
		if !leaves {
			return false, errTaken
		}
		if err = r.docker.RemoveVolume(ctx, m.DockerName); engine.IsConflict(err) {
			return true, nil
		} else if err != nil && !engine.IsNotFound(err) {
			return false, err
		}
		r.log.Info("a volume is removed", "volume", m.DockerName)
	} else if err == nil {
		return false, nil
	} else if !engine.IsNotFound(err) {
		return false, err
	}
	// Docker answers with the old one when somebody was faster.
	v, err = r.docker.CreateVolume(ctx, m.DockerName, volumeLabels(w, m))
	if err == nil && v.Labels[labelID] != m.ID {
		err = errTaken
	}
	return false, err
}

func (r *Runner) sharedVolume(ctx context.Context, w *control.WantedContainer, m control.Mount) error {
	defer r.holdName("volume " + m.DockerName)()
	_, err := r.docker.Volume(ctx, m.DockerName)
	if engine.IsNotFound(err) {
		_, err = r.docker.CreateVolume(ctx, m.DockerName, volumeLabels(w, m))
	}
	return err
}

func volumeLabels(w *control.WantedContainer, m control.Mount) map[string]string {
	return map[string]string{labelID: m.ID, labelVolume: m.Name, labelConsumer: w.Consumer}
}

// ownNetwork sees to the node's own network, when the container is to be in that.
func (r *Runner) ownNetwork(ctx context.Context, w *control.WantedContainer) error {
	if w.Spec.Network != "" { // Docker says whether that is there. One of a swarm is not to be seen before.
		return nil
	}
	r.mu.Lock()
	n := r.list.Network
	r.mu.Unlock()
	return r.network(ctx, n)
}

func (r *Runner) network(ctx context.Context, n control.ContainerNetwork) error {
	defer r.holdName("network " + n.Name)()
	for try := 0; ; try++ {
		there, err := r.docker.Network(ctx, n.Name)
		if err == nil && there.Labels[labelID] == "" {
			return fmt.Errorf("the network %s: %w", n.Name, errTaken)
		}
		if !engine.IsNotFound(err) {
			return err
		}
		_, err = r.docker.CreateNetwork(ctx, engine.NetworkSpec{Name: n.Name, Driver: "bridge",
			Options: map[string]string{"com.docker.network.bridge.enable_icc": "false"}, Labels: map[string]string{labelID: n.ID}})
		if err == nil {
			r.log.Info("the network for containers is made", "network", n.Name)
		}
		if !engine.IsConflict(err) || try > 0 {
			return err
		}
	}
}

// removeVolumes removes what the list wants removed, as far as it is there. What is in use is tried again later.
func (r *Runner) removeVolumes(ctx context.Context, all []engine.Volume) {
	removed := false
	for _, v := range all {
		id := v.Labels[labelID]
		if err := r.removeVolume(ctx, v.Name, id); engine.IsConflict(err) {
			r.mu.Lock()
			if !r.inUse[v.Name] {
				r.inUse[v.Name] = true
				r.log.Warn("a volume cannot be removed yet, something uses it", "volume", v.Name, "id", id, "error", err)
			}
			for id, it := range r.items { // a stopped container of ours may hold it
				if slices.Contains(it.mounts, v.Name) {
					r.kick(id, false)
				}
			}
			r.mu.Unlock()
		} else if err != nil {
			if ctx.Err() == nil {
				r.log.Warn("a volume cannot be removed", "volume", v.Name, "id", id, "error", err)
			}
		} else {
			removed = true
			r.mu.Lock()
			delete(r.inUse, v.Name)
			r.mu.Unlock()
		}
	}
	if removed {
		r.ask(false)
	}
}

func (r *Runner) removeVolume(ctx context.Context, name, id string) error {
	defer r.holdName("volume " + name)()
	// By now the name may be that of a new one, and the list another.
	v, err := r.docker.Volume(ctx, name)
	if engine.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	r.mu.Lock()
	leaves := r.leaves(id)
	r.mu.Unlock()
	if v.Labels[labelID] != id || !leaves {
		return nil
	}
	if err := r.docker.RemoveVolume(ctx, name); err != nil && !engine.IsNotFound(err) {
		return err
	}
	r.log.Info("a volume is removed", "volume", name, "id", id)
	return nil
}
