package runner

import (
	"fmt"
	"slices"
	"strconv"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

// act is one step of a worker.
type act int

const (
	rest        act = iota // nothing to do now
	forget                 // it is not there, and nobody wants it
	stopThem               // stop the containers in on
	removeThem             // stop and remove them
	clearThem              // remove them, for a volume that has to go
	makeIt                 // pull, end the ones in on, create
	startIt                // start the one in on
	resizeIt               // change the memory of the one in on
	noteTheExit            // the exit of the one in on was its own
)

// situation is all that a decision depends on.
type situation struct {
	want   *control.WantedContainer // nil when no list has it
	remove bool                     // a list wants it removed
	there  []engine.Details         // what has the label, the newest generation first
	note   note
	// daemon is when the present daemon started, and outlived that the run in question went on over that (live-restore).
	daemon   time.Time
	outlived bool
	now      time.Time
	exitSeen time.Time // when the present exit was seen first
	// leaving are the names of volumes that have to be removed.
	leaving map[string]bool
	stage   int     // where the runner was in learning the list
	sure    bool    // it is known what is wanted, as far as there is a list
	held    held    // of the present container
	refused refusal // of the wanted memory, zero for none
}

// plan is a decision: a step, and what is to be told meanwhile.
type plan struct {
	act act
	on  []engine.Details
	// shown is the container that the report is about. It is nil when there is none of this generation.
	shown      *engine.Details
	generation int64
	state      string // "" when there is nothing to tell
	problem    string
	pullFailed bool
	again      time.Duration // when to look again, 0 for no time of its own
}

func generation(d *engine.Details) int64 {
	n, _ := strconv.ParseInt(d.Labels[labelGeneration], 10, 64)
	return max(n, 0)
}

func runOf(d *engine.Details) run { return run{d.ID, d.State.StartedAt} }

func bytesOf(w *control.WantedContainer) int64 { return w.MemoryMb << 20 }

// withSwap is the memory and the swap together, as Docker counts it.
func withSwap(w *control.WantedContainer) int64 { return (w.MemoryMb + w.Spec.SwapMb) << 20 }

// limited reports whether a container has the wanted limit. Docker writes -1 for the swap when the kernel has no limit for it.
func limited(d *engine.Details, w *control.WantedContainer) bool {
	return d.Memory == bytesOf(w) && (d.MemorySwap == withSwap(w) || d.MemorySwap == -1)
}

// decide says what comes next for one container.
func decide(s situation) plan {
	w := s.want
	if w == nil && !s.remove {
		if len(s.there) == 0 {
			return plan{act: forget}
		}
		return s.as(&s.there[0], natural(&s.there[0]))
	}
	if w == nil || w.Wanted == control.WantedEnded {
		if len(s.there) == 0 {
			return plan{act: forget}
		}
		p := s.as(&s.there[0], control.StateStopping)
		p.act, p.on = removeThem, s.there
		return p
	}
	if w.Wanted == control.WantedStopped {
		return s.stopped()
	}
	return s.running()
}

func (s *situation) as(d *engine.Details, state string) plan {
	return plan{shown: d, generation: generation(d), state: state}
}

// natural is the state of a container that nothing is wanted of.
func natural(d *engine.Details) string {
	switch d.State.Status {
	case engine.StateRunning, engine.StatePaused:
		return control.StateRunning
	case engine.StateRestarting:
		return control.StateRestarting
	case engine.StateRemoving:
		return control.StateStopping
	case engine.StateCreated:
		return control.StateStopped
	}
	return control.StateExited
}

func choose(all []engine.Details, which func(*engine.Details) bool) (out []engine.Details) {
	for i := range all {
		if which(&all[i]) {
			out = append(out, all[i])
		}
	}
	return out
}

func isRunning(d *engine.Details) bool { return d.State.Running }

// holds reports whether a container that does not run keeps a volume from its removal.
func (s *situation) holds(d *engine.Details) bool {
	return !d.State.Running && slices.ContainsFunc(d.Mounts, func(m engine.MountPoint) bool { return m.Type == "volume" && s.leaving[m.Name] })
}

func (s *situation) stopped() plan {
	g := s.want.Generation
	if len(s.there) == 0 {
		p := plan{generation: g, state: control.StateStopped}
		switch {
		case s.note.Failed == g:
			p.problem = s.note.Reason
		case s.note.Cleared == g:
		case s.note.Made >= g:
			p.state = control.StateGone
		default:
			return plan{} // it was stopped before it was ever made
		}
		return p
	}
	first := &s.there[0]
	p := s.as(first, control.StateStopped)
	if s.note.Failed == p.generation {
		p.problem = s.note.Reason
	}
	if on := choose(s.there, isRunning); on != nil {
		p.act, p.on, p.state = stopThem, on, control.StateStopping
	} else if on := choose(s.there, s.holds); on != nil {
		p.act, p.on = clearThem, on
	} else if first.State.Status == engine.StateRemoving {
		p.again = time.Second
	}
	return p
}

func (s *situation) running() plan {
	g := s.want.Generation
	var current *engine.Details
	for i := range s.there {
		if generation(&s.there[i]) == g {
			current = &s.there[i]
			break
		}
	}
	old := choose(s.there, func(d *engine.Details) bool { return generation(d) < g })
	if current != nil {
		p := s.current(current)
		if old != nil {
			p.act, p.on = removeThem, old
		}
		return p
	}
	if len(s.there) > len(old) {
		// The control service was set back to an older state. Ending what is newer could not be undone.
		p := s.as(&s.there[0], natural(&s.there[0]))
		p.problem = fmt.Sprintf("generation %d is here, which is newer than generation %d, the one that is requested: it is left as it is. Give the container up, or stop it", p.generation, g)
		return p
	}
	p := plan{generation: g}
	switch {
	case s.note.Failed == g:
		if s.want.Spec.KeepOnPullFailure && s.note.PullFailed {
			if running := choose(old, isRunning); len(running) > 0 {
				d := &running[0]
				p.shown, p.state, p.problem, p.pullFailed = d, natural(d), s.note.Reason, true
				if rest := choose(old, func(c *engine.Details) bool { return c.ID != d.ID }); len(rest) > 0 {
					p.act, p.on = removeThem, rest
				} else if !limited(d, s.want) || !s.held.is(d) {
					if p.again = s.refused.until.Sub(s.now); p.again <= 0 {
						p.act, p.on, p.again = resizeIt, []engine.Details{*d}, 0
					}
				}
				return p
			}
		}
		// Failed means that nothing of it runs. The old one stays, stopped, for its logs.
		p.state, p.problem = control.StateFailed, s.note.Reason
		if on := choose(old, isRunning); on != nil {
			p.act, p.on = stopThem, on
		} else if on := choose(old, s.holds); on != nil {
			p.act, p.on = removeThem, on
		}
	case s.note.Made >= g:
		p.state = control.StateGone
		if s.note.Unsure {
			p.problem = "the agent of the node has lost its notes, so nobody knows whether this ran already. Start it if it should run"
		}
		if old != nil {
			p.act, p.on = removeThem, old
		}
	default:
		p.act, p.on, p.state = makeIt, old, control.StateStarting
	}
	return p
}

// current decides about a container of the wanted generation.
func (s *situation) current(d *engine.Details) plan {
	p := s.as(d, natural(d))
	switch {
	case d.State.Status == engine.StateRemoving:
		p.again = time.Second
		return p
	case d.State.Running:
		if !limited(d, s.want) || !s.held.is(d) {
			p.problem = s.refused.text // also while it is tried again
			if p.again = s.refused.until.Sub(s.now); p.again <= 0 {
				p.act, p.on, p.again = resizeIt, []engine.Details{*d}, 0
			}
		}
		return p
	case s.note.Failed == p.generation:
		p.state, p.problem = control.StateFailed, s.note.Reason
		return p
	case d.State.StartedAt.IsZero() || s.machineEnded(d):
		p.act, p.on, p.state = startIt, []engine.Details{*d}, control.StateStarting
		return p
	}
	p.state = control.StateExited
	if s.note.Exit.is(runOf(d)) {
		return p
	}
	// With lost notes the daemon's start says nothing about this one.
	left := time.Duration(0)
	if !s.note.Unsure || !d.State.StartedAt.Before(s.daemon) {
		left = min(d.State.FinishedAt.Add(ownAfter).Sub(s.now), s.exitSeen.Add(ownAfter).Sub(s.now))
	}
	if left > 0 {
		p.again = left
		return p
	}
	p.act, p.on = noteTheExit, []engine.Details{*d}
	return p
}

// machineEnded reports whether the end of a container was that of its machine or its Docker daemon. FinishedAt does not
// tell: after a crash it is the time at which the next daemon found out.
func (s *situation) machineEnded(d *engine.Details) bool {
	switch {
	case d.State.Status == engine.StateDead, s.note.Exit.is(runOf(d)), s.outlived, !d.State.StartedAt.Before(s.daemon):
		return false
	case !s.note.Again.IsZero() && s.note.Again.Equal(s.daemon):
		// It was started after this daemon, and the clock was set back since: do not go round and round.
		return false
	case s.note.Unsure:
		// Nobody knows any more whether it ended by itself, unless the daemon found it only after its start.
		return !d.State.FinishedAt.Before(s.daemon)
	}
	return true
}
