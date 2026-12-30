package runner

import (
	"context"
	"slices"
	"strings"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// look lists what is there. A whole one also asks Docker for its state, and lets every worker look.
func (r *Runner) look(ctx context.Context, whole bool) {
	r.mu.Lock()
	whole = whole || r.engine == nil || r.silent
	l, removals := r.list, r.removals
	// Of what a worker still has in its hands, a listing says nothing.
	open := map[string]bool{}
	for id := range r.items {
		open[id] = true
	}
	r.mu.Unlock()

	if whole && !r.askEngine(ctx) {
		return
	}
	if l != nil && whole && wantsNetwork(l) {
		if err := r.network(ctx, l.Network); err != nil && ctx.Err() == nil {
			r.log.Warn("the network for containers is missing", "error", err)
		}
	}
	there, err := r.docker.Containers(ctx, labelID)
	var volumes []engine.Volume
	if err == nil {
		volumes, err = r.docker.Volumes(ctx, labelID)
	}
	if err != nil {
		r.down(ctx, err)
		return
	}
	there = slices.DeleteFunc(there, func(c engine.Container) bool { return c.Labels[labelID] == "" || c.Labels["qits.nodes.terminal"] != "" })
	volumes = slices.DeleteFunc(volumes, func(v engine.Volume) bool { return v.Labels[labelID] == "" })
	present, volumePresent := map[string]bool{}, map[string]bool{}
	for _, c := range there {
		present[c.Labels[labelID]] = true
	}
	for _, v := range volumes {
		volumePresent[v.Labels[labelID]] = true
	}
	slices.SortFunc(volumes, func(a, b engine.Volume) int { return strings.Compare(a.Name, b.Name) }) // Docker has them in any order
	settles := r.settle(l, present)
	daemon := r.o.DaemonStart()

	r.mu.Lock()
	defer r.mu.Unlock()
	back, wasNoNotes := r.silent, r.noNotes
	r.looks.Good(r.host.Now())
	r.answered = r.host.Now()
	r.silent, r.everUp, r.noNotes = false, true, l != nil && !settles
	if !slices.EqualFunc(r.volumes, volumes, func(a, b engine.Volume) bool { return a.Name == b.Name && a.Labels[labelID] == b.Labels[labelID] }) {
		r.host.Changed()
	}
	r.volumes = volumes
	// Of a newer list, Take has set the revision itself, or has asked for the look that sets it.
	if settles && r.list == l && done(l, func(id string) bool { return !present[id] && !open[id] }, func(id string) bool { return !volumePresent[id] }) && r.applied != l.Revision {
		r.applied = l.Revision
		r.host.Changed()
	}
	settledNow := settles && r.list == l && !r.settled
	if settledNow {
		r.settled, whole = true, true
		if !r.seen {
			for _, it := range r.items {
				it.tried = false
			}
		}
	}
	noNotesNow := !r.settled && !wasNoNotes && r.noNotes
	if noNotesNow {
		whole = true
	}
	r.kickAll(there, whole, back || settledNow || noNotesNow, daemon)
	r.lookedAtAll()
	if !r.clearing {
		leaving := slices.DeleteFunc(slices.Clone(volumes), func(v engine.Volume) bool {
			return !removals[control.Removal{Kind: control.RemoveVolume, ID: v.Labels[labelID]}] || isShared(v.Name)
		})
		if len(leaving) > 0 && r.settled {
			r.clearing = true
			r.spawn(func() {
				defer func() { r.mu.Lock(); r.clearing = false; r.mu.Unlock() }()
				r.guard("the removal of volumes", func() { r.removeVolumes(ctx, leaving) })
			})
		}
	}
	if whole && !r.listening {
		select {
		case r.listen <- struct{}{}:
		default:
		}
	}
}

// kickAll wakes the workers: in a whole look all, else those of what is new or has to end. forced is for a Docker that is
// back: nobody waits for the end of a pause then. That Docker was away may have been seen by a worker only, so a whole look
// also ends each pause that began with another daemon than the one that runs now. The lock is held.
func (r *Runner) kickAll(there []engine.Container, whole, forced bool, daemon time.Time) {
	for i := range there {
		c := &there[i]
		id := c.Labels[labelID]
		it := r.items[id]
		w := r.wanted[id]
		ends := w != nil && w.Wanted == control.WantedEnded || w == nil && r.removals[control.Removal{Kind: control.RemoveContainer, ID: id}]
		if it == nil {
			r.items[id] = &item{listed: c}
		}
		if it == nil || whole || ends {
			r.kick(id, forced)
		}
	}
	if !whole {
		return
	}
	for id, it := range r.items {
		r.kick(id, forced || it.failing && !it.daemon.IsZero() && !it.daemon.Equal(daemon))
	}
	for id, w := range r.wanted {
		if w.Wanted != control.WantedEnded {
			r.kick(id, forced)
		}
	}
}

func wantsNetwork(l *control.WantedList) bool {
	return slices.ContainsFunc(l.Containers, func(w control.WantedContainer) bool { return w.Wanted == control.WantedRunning && w.Spec.Network == "" })
}

// done reports whether everything of a list that has to go is gone.
func done(l *control.WantedList, container, volume func(id string) bool) bool {
	for _, w := range l.Containers {
		if w.Wanted == control.WantedEnded && !container(w.ID) {
			return false
		}
	}
	for _, m := range l.Removals {
		if m.Kind == control.RemoveContainer && !container(m.ID) || m.Kind == control.RemoveVolume && !volume(m.ID) {
			return false
		}
	}
	return true
}

// settle brings the notes up to a list, and reports whether they are.
func (r *Runner) settle(l *control.WantedList, present map[string]bool) bool {
	if l == nil {
		return false
	}
	wanted, listed := map[string]int64{}, map[string]bool{}
	for _, w := range l.Containers {
		listed[w.ID] = true
		if w.Wanted != control.WantedEnded {
			wanted[w.ID] = w.Generation
		}
	}
	err := r.notes.settle(present, wanted)
	if err == nil {
		err = r.notes.prune(func(id string) bool { return listed[id] || present[id] }, r.host.Now())
	}
	if err != nil {
		r.log.Error("the notes about the containers cannot be written: nothing new is started", "error", err)
		return false
	}
	return true
}

// askEngine asks Docker what it is.
func (r *Runner) askEngine(ctx context.Context) bool {
	v, err := r.docker.Version(ctx)
	if err != nil {
		r.down(ctx, err)
		return false
	}
	info, err := r.docker.Info(ctx)
	if err != nil {
		r.down(ctx, err)
		return false
	}
	_, hasKVM := r.o.Device(kvm)
	now := control.Docker{Version: v.Version, Swarm: info.SwarmRole(), KVM: hasKVM, Architecture: v.Arch}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.apparmor, r.root = info.AppArmor(), info.DockerRootDir
	if r.engine == nil {
		r.log.Info("Docker answers", "version", now.Version, "swarm", now.Swarm, "kvm", now.KVM)
	}
	if r.engine == nil || *r.engine != now {
		r.engine = &now
		r.host.Changed()
	}
	return true
}

// down notes that Docker does not answer as it should. What was known stays. One that only takes too long is there: so it is with a machine under load.
func (r *Runner) down(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if engine.IsTimeout(err) && r.host.Now().Sub(r.answered) < patience {
		// After a start of the agent nothing is known yet: until patience is over, nothing is said.
		r.untold = !r.seen && (!r.silent || r.untold)
		if !r.silent {
			r.log.Warn("Docker takes too long for an answer", "error", err)
		}
		r.silent = true
		r.looks.Failed(r.host.Now(), true)
		return
	}
	if r.engine != nil || !r.silent || r.untold {
		r.log.Warn("Docker does not answer; the containers are as they were last known", "error", err)
		r.host.Changed()
	}
	r.engine, r.silent, r.untold = nil, true, false
	r.looks.Failed(r.host.Now(), r.everUp) // one that was there is soon back, most of the time
}

// follow wakes the worker of each container of which Docker tells something.
func (r *Runner) follow(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.listen:
		}
		r.guard("the events of Docker", func() { r.followOnce(ctx) })
		r.mu.Lock()
		r.listening = false
		r.mu.Unlock()
		if !r.o.Sleep(ctx, time.Second) {
			return
		}
		r.ask(true) // which lets it follow again, when Docker is there
	}
}

func (r *Runner) followOnce(ctx context.Context) {
	stream, err := r.docker.Events(ctx, engine.EventFilter{Types: []string{"container"}, Labels: []string{labelID}, Since: r.host.Now().Add(-10 * time.Second),
		Actions: []string{"create", "start", "die", "stop", "oom", "destroy", "update", "pause", "unpause", "health_status"}})
	if err != nil {
		return
	}
	defer stream.Close()
	r.mu.Lock()
	r.listening = true
	r.askNow(true) // what happened before is in no event
	r.mu.Unlock()
	for {
		e, err := stream.Next()
		if err != nil {
			r.ask(true) // at once: Docker may have ended
			return
		}
		r.mu.Lock()
		r.kick(e.Attributes[labelID], false)
		r.mu.Unlock()
	}
}

// measure asks for the memory of what runs, and for the sizes of the volumes, when it is time and beside everything else.
func (r *Runner) measure(ctx context.Context) {
	now := r.host.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tellHealth() // a time may be over
	if r.engine == nil {
		return
	}
	if !r.disking && now.Sub(r.disked) >= lookEvery {
		r.disking, r.disked = true, now
		r.spawn(func() {
			defer func() { r.mu.Lock(); r.disking = false; r.mu.Unlock() }()
			r.guard("the room on the disk", func() { r.measureDisk(ctx) })
		})
	}
	if !r.measuring && now.Sub(r.measured) >= measureEvery {
		r.measuring, r.measured = true, now
		r.spawn(func() {
			defer func() { r.mu.Lock(); r.measuring = false; r.mu.Unlock() }()
			r.guard("the memory of the containers", func() { r.measureMemory(ctx) })
		})
	}
	if !r.sizing && now.Sub(r.sized) >= sizesEvery {
		r.sizing, r.sized = true, now
		r.spawn(func() {
			defer func() { r.mu.Lock(); r.sizing = false; r.mu.Unlock() }()
			r.guard("the sizes of the volumes", func() { r.measureVolumes(ctx) })
		})
	}
}

func (r *Runner) measureVolumes(ctx context.Context) {
	all, err := r.docker.VolumeSizes(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.log.Warn("the volumes cannot be measured", "error", err)
		}
		return
	}
	sizes := map[string]int64{}
	for _, v := range all {
		if v.Labels[labelID] != "" {
			sizes[v.Name] = v.Bytes
		}
	}
	r.mu.Lock()
	r.sizes = sizes
	r.mu.Unlock()
}
