package runner

import (
	"context"
	"maps"
	"sync"
	"time"

	"qits.wohlben.eu/nodes-control-goservice/internal/agent/control"
	"qits.wohlben.eu/nodes-control-goservice/internal/agent/engine"
)

const (
	// machineFor is how long a measurement of the machine counts while no newer one succeeds.
	machineFor = 2 * time.Minute
	// steady is how much the memory in use may change while the containers are measured, for both to count as of one moment.
	steady = 64 << 20
	// tellMemory is how much more or less the rest of the machine has to use for a report at once.
	tellMemory = 256 << 20
	measures   = 3 // tries for a steady one
)

// measureMemory measures each container that runs, and the machine right around it: what the rest of the machine uses is the difference, so both have to be
// of one moment. A container that starts or ends meanwhile would count for the rest, and one that grows would for a part: then it is measured again.
func (r *Runner) measureMemory(ctx context.Context) {
	var best *control.MachineMemory
	drift := int64(0)
	for range measures {
		all := r.running()
		before, err := r.o.Memory()
		stats, whole, answers := r.stats(ctx, all)
		after, err2 := r.o.Memory()
		if !answers || ctx.Err() != nil {
			break
		}
		own, same := r.measuredNow(all, stats)
		if err != nil || err2 != nil || !whole || !same {
			continue
		}
		if d := max(after-before, before-after); best == nil || d < drift {
			best, drift = &control.MachineMemory{UsedBytes: before + (after-before)/2, OwnBytes: own}, d
		}
		if drift <= steady {
			break
		}
	}
	if best == nil {
		return // the last one counts on for a while
	}
	r.mu.Lock()
	last := r.machine
	r.machine, r.machineAt = best, r.host.Now()
	r.mu.Unlock()
	if last == nil || moved(*last, *best) {
		r.host.Changed()
	}
}

func moved(a, b control.MachineMemory) bool {
	d := (a.UsedBytes - a.OwnBytes) - (b.UsedBytes - b.OwnBytes)
	return max(d, -d) >= tellMemory
}

// running are the containers that run, by their ID in Docker, and whether the control service counts their limits: those that are in no list are of the rest.
func (r *Runner) running() map[string]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	all := map[string]bool{}
	for id, it := range r.items {
		if it.running != "" {
			all[it.running] = r.wanted[id] != nil
		}
	}
	return all
}

// stats asks for all containers at once. whole says that each one was measured, and answers that Docker does.
func (r *Runner) stats(ctx context.Context, all map[string]bool) (out map[string]engine.Stats, whole, answers bool) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	out, whole, answers = map[string]engine.Stats{}, true, true
	atOnce := make(chan struct{}, readsAtOnce)
	for docker := range all {
		wg.Go(func() {
			atOnce <- struct{}{}
			defer func() { <-atOnce }()
			st, err := r.docker.Stats(ctx, docker)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				whole, answers = false, answers && !silent(err)
				return
			}
			whole = whole && st.Measured
			out[docker] = st
		})
	}
	wg.Wait()
	return out, whole, answers
}

// measuredNow keeps what each container uses, and gives the sum of those in the wanted list. same says that still the same ones run.
func (r *Runner) measuredNow(all map[string]bool, stats map[string]engine.Stats) (own int64, same bool) {
	r.mu.Lock()
	for _, it := range r.items {
		if st, ok := stats[it.running]; ok {
			it.used = nil
			if st.Measured {
				used := st.MemoryUsed
				it.used = &used
			}
		}
	}
	r.mu.Unlock()
	for docker, wanted := range all {
		if wanted {
			own += stats[docker].MemoryHeld
		}
	}
	return own, maps.Equal(all, r.running())
}
